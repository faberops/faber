package httptool

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/faberops/faber/internal/engine/llm"
)

const (
	// ToolNameFetch is the runner tool name for allowlisted read-only HTTP GET fetches.
	ToolNameFetch = "http_fetch"

	// DefaultMaxBytes is the default response body cap (512 KiB).
	DefaultMaxBytes = 512 * 1024
	// HardMaxBytes is the hard upper bound for response body reads (2 MiB).
	HardMaxBytes = 2 * 1024 * 1024
	// DefaultTimeout is the default timeout for outbound HTTP GET requests.
	DefaultTimeout = 15 * time.Second
	// MaxRedirects bounds the number of redirect hops followed on a single fetch.
	MaxRedirects = 5

	userAgent = "faber-httptool/1.0"
)

var (
	// ErrInvalidConfig is returned when Config or request parameters fail validation.
	ErrInvalidConfig = errors.New("httptool: invalid configuration")
	// ErrWildcardNotAllowed is returned when AllowedHosts contains a wildcard entry.
	ErrWildcardNotAllowed = errors.New("httptool: wildcard entries are forbidden in AllowedHosts")
	// ErrHostNotAllowed is returned when a target or redirect host is not explicitly allowlisted.
	ErrHostNotAllowed = errors.New("httptool: host is not in AllowedHosts")
	// ErrInvalidURL is returned when a requested or redirected URL is malformed.
	ErrInvalidURL = errors.New("httptool: invalid URL")
	// ErrSchemeNotAllowed is returned when a URL uses a disallowed scheme.
	ErrSchemeNotAllowed = errors.New("httptool: URL scheme not allowed")
)

// Config configures the operator-side read-only HTTP fetch Client and Toolkit.
type Config struct {
	// AllowedHosts is the required exact host allowlist (for example
	// "api.github.com", "raw.githubusercontent.com", "artifacthub.io",
	// "api.osv.dev"). Empty lists fail closed and wildcards such as "*" or
	// "*.example.com" are rejected.
	AllowedHosts []string
	// MaxBytes caps response body reads (defaults to DefaultMaxBytes = 512 KiB,
	// hard capped at HardMaxBytes = 2 MiB).
	MaxBytes int
	// Timeout bounds outbound HTTP requests (defaults to DefaultTimeout = 15s).
	Timeout time.Duration
	// BearerToken optionally sends an Authorization: Bearer header on requests
	// to the initial allowlisted host. It is never forwarded across cross-host
	// redirects and never leaked in errors.
	BearerToken string
	// Headers optionally supplies static request headers sent to the initial
	// allowlisted host. Static headers are stripped on cross-host redirects and
	// redacted from errors.
	Headers map[string]string
	// TLSConfig optionally overrides the TLS client configuration (for example
	// in local TLS unit tests).
	TLSConfig *tls.Config
	// AllowPrivateNetworksForTesting disables SSRF private/loopback IP blocking
	// and permits http:// URLs for local unit tests against httptest servers.
	AllowPrivateNetworksForTesting bool
}

// FetchRequest specifies parameters for http_fetch.
type FetchRequest struct {
	URL         string `json:"url"`
	Accept      string `json:"accept,omitempty"`
	IfNoneMatch string `json:"ifNoneMatch,omitempty"`
	MaxBytes    int    `json:"maxBytes,omitempty"`
}

// FetchResult is the compact structured JSON response returned by http_fetch.
type FetchResult struct {
	StatusCode  int    `json:"statusCode"`
	ContentType string `json:"contentType"`
	ETag        string `json:"etag"`
	Truncated   bool   `json:"truncated"`
	Body        string `json:"body"`
}

// ToolBinding exposes an HTTP fetch tool definition and executor for
// registration inside internal/engine/runner, mirroring k8stool and ocitool.
type ToolBinding struct {
	Definition llm.ToolDefinition
	Execute    func(ctx context.Context, args json.RawMessage) (string, error)
}

// Client executes read-only HTTP GET requests against explicitly allowlisted
// hosts under SSRF, redirect, header-stripping, and response-size guards.
type Client struct {
	allowedHosts           map[string]struct{}
	headers                map[string]string
	bearerToken            string
	redactedSecrets        []string
	httpClient             *http.Client
	maxBytes               int
	allowPrivateForTesting bool
}

// Toolkit wraps a guarded read-only HTTP Client and exposes runner-ready ToolBindings.
type Toolkit struct {
	client *Client
}

// NewClient validates cfg and constructs a guarded read-only HTTP Client.
func NewClient(cfg Config) (*Client, error) {
	if len(cfg.AllowedHosts) == 0 {
		return nil, fmt.Errorf("%w: allowedHosts must contain at least one host", ErrInvalidConfig)
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("%w: timeout must not be negative", ErrInvalidConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}

	if cfg.MaxBytes < 0 {
		return nil, fmt.Errorf("%w: maxBytes must not be negative", ErrInvalidConfig)
	}
	maxBytes := cfg.MaxBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxBytes
	}
	if maxBytes > HardMaxBytes {
		maxBytes = HardMaxBytes
	}

	if containsCRLF(cfg.BearerToken) {
		return nil, fmt.Errorf("%w: bearerToken must not contain CR or LF", ErrInvalidConfig)
	}

	allowed := make(map[string]struct{}, len(cfg.AllowedHosts))
	for _, rawHost := range cfg.AllowedHosts {
		host, err := normalizeAllowedHost(rawHost)
		if err != nil {
			return nil, err
		}
		allowed[host] = struct{}{}
	}

	headers := make(map[string]string, len(cfg.Headers))
	staticHeaderKeys := make([]string, 0, len(cfg.Headers))
	secretSet := make(map[string]struct{})
	if tok := strings.TrimSpace(cfg.BearerToken); tok != "" {
		secretSet[tok] = struct{}{}
	}
	if cfg.BearerToken != "" {
		secretSet[cfg.BearerToken] = struct{}{}
	}

	for rawKey, val := range cfg.Headers {
		key := strings.TrimSpace(rawKey)
		if !isValidHeaderName(key) {
			return nil, fmt.Errorf("%w: invalid header name %q", ErrInvalidConfig, rawKey)
		}
		if containsCRLF(val) {
			return nil, fmt.Errorf("%w: header %q value must not contain CR or LF", ErrInvalidConfig, key)
		}
		canonicalKey := http.CanonicalHeaderKey(key)
		headers[canonicalKey] = val
		staticHeaderKeys = append(staticHeaderKeys, canonicalKey)
		collectHeaderSecrets(secretSet, canonicalKey, val)
	}
	sort.Strings(staticHeaderKeys)

	secrets := make([]string, 0, len(secretSet))
	for s := range secretSet {
		secrets = append(secrets, s)
	}
	// Redact longer secrets first so partial substrings do not leave fragments.
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})

	client := &Client{
		allowedHosts:           allowed,
		headers:                headers,
		bearerToken:            cfg.BearerToken,
		redactedSecrets:        secrets,
		maxBytes:               maxBytes,
		allowPrivateForTesting: cfg.AllowPrivateNetworksForTesting,
	}
	client.httpClient = newGuardedHTTPClient(
		timeout,
		cfg.AllowPrivateNetworksForTesting,
		cfg.TLSConfig,
		client.checkAllowedURL,
		staticHeaderKeys,
	)

	return client, nil
}

// NewToolkit constructs a Toolkit backed by a guarded read-only HTTP Client.
func NewToolkit(cfg Config) (*Toolkit, error) {
	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Toolkit{client: client}, nil
}

// Client returns the underlying guarded HTTP Client.
func (t *Toolkit) Client() *Client {
	if t == nil {
		return nil
	}
	return t.client
}

// Fetch performs a read-only allowlisted HTTP GET via the underlying Client.
func (t *Toolkit) Fetch(ctx context.Context, req FetchRequest) (FetchResult, error) {
	if t == nil || t.client == nil {
		return FetchResult{}, fmt.Errorf("%w: toolkit is nil", ErrInvalidConfig)
	}
	return t.client.Fetch(ctx, req)
}

// Bindings returns runner-compatible ToolBinding entries for http_fetch.
func (t *Toolkit) Bindings() []ToolBinding {
	if t == nil || t.client == nil {
		return nil
	}
	return []ToolBinding{
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNameFetch,
				Description: "Perform a read-only HTTP GET against an explicitly allowlisted host with SSRF IP blocking, redirect allowlist enforcement, optional ETag conditional fetch, and bounded response body.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["url"],
					"additionalProperties": false,
					"properties": {
						"url": {"type": "string", "description": "Full target URL on an allowlisted host (https:// required in production)."},
						"accept": {"type": "string", "description": "Optional Accept header value, e.g. application/vnd.github+json."},
						"ifNoneMatch": {"type": "string", "description": "Optional ETag sent as If-None-Match for conditional GET (returns statusCode 304 when unchanged)."},
						"maxBytes": {"type": "integer", "description": "Optional response body byte cap, bounded by the configured toolkit maximum."}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var req FetchRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return "", fmt.Errorf("httptool: decode %s args: %w", ToolNameFetch, err)
				}
				res, err := t.client.Fetch(ctx, req)
				if err != nil {
					return "", err
				}
				encoded, err := json.Marshal(res)
				if err != nil {
					return "", fmt.Errorf("httptool: encode %s result: %w", ToolNameFetch, err)
				}
				return string(encoded), nil
			},
		},
	}
}

// Fetch executes a strict read-only HTTP GET against an allowlisted host,
// validating redirects, blocking private/non-public IPs, and capping the body.
func (c *Client) Fetch(ctx context.Context, req FetchRequest) (res FetchResult, err error) {
	if c == nil {
		return FetchResult{}, fmt.Errorf("%w: client is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		return FetchResult{}, fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}
	if req.MaxBytes < 0 {
		return FetchResult{}, fmt.Errorf("%w: maxBytes must not be negative", ErrInvalidConfig)
	}
	if containsCRLF(req.Accept) {
		return FetchResult{}, fmt.Errorf("%w: accept header must not contain CR or LF", ErrInvalidConfig)
	}
	if containsCRLF(req.IfNoneMatch) {
		return FetchResult{}, fmt.Errorf("%w: ifNoneMatch header must not contain CR or LF", ErrInvalidConfig)
	}

	parsedURL, err := c.validateRequestURL(req.URL)
	if err != nil {
		return FetchResult{}, sanitizeErr(err, c.redactedSecrets...)
	}

	limit := c.maxBytes
	if req.MaxBytes > 0 && req.MaxBytes < limit {
		limit = req.MaxBytes
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return FetchResult{}, sanitizeErr(fmt.Errorf("httptool: build request: %w", err), c.redactedSecrets...)
	}

	httpReq.Header.Set("User-Agent", userAgent)
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	if c.bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if accept := strings.TrimSpace(req.Accept); accept != "" {
		httpReq.Header.Set("Accept", accept)
	}
	if etag := strings.TrimSpace(req.IfNoneMatch); etag != "" {
		httpReq.Header.Set("If-None-Match", etag)
	}

	// #nosec G704 -- httpClient enforces guardedDialContext SSRF IP checks, AllowedHosts on initial and redirect hops, and HTTPS scheme
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return FetchResult{}, sanitizeErr(fmt.Errorf("httptool: fetch failed: %w", err), c.redactedSecrets...)
	}
	defer func() {
		closeErr := resp.Body.Close()
		if err == nil && closeErr != nil {
			err = sanitizeErr(fmt.Errorf("httptool: close response body: %w", closeErr), c.redactedSecrets...)
		}
	}()

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if readErr != nil {
		return FetchResult{}, sanitizeErr(fmt.Errorf("httptool: read response body: %w", readErr), c.redactedSecrets...)
	}

	truncated := false
	if len(data) > limit {
		truncated = true
		data = data[:limit]
	}

	return FetchResult{
		StatusCode:  resp.StatusCode,
		ContentType: strings.TrimSpace(resp.Header.Get("Content-Type")),
		ETag:        strings.TrimSpace(resp.Header.Get("ETag")),
		Truncated:   truncated,
		Body:        string(data),
	}, nil
}

func (c *Client) validateRequestURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: url is required", ErrInvalidURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" {
		return nil, fmt.Errorf("%w: URL scheme is required", ErrSchemeNotAllowed)
	}
	if scheme != "https" && (!c.allowPrivateForTesting || scheme != "http") {
		return nil, fmt.Errorf("%w: %q", ErrSchemeNotAllowed, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URL must not contain userinfo", ErrInvalidURL)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: URL host is required", ErrInvalidURL)
	}
	if portStr := u.Port(); portStr != "" {
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("%w: invalid port %q", ErrInvalidURL, portStr)
		}
	}
	if err := c.checkAllowedURL(u); err != nil {
		return nil, err
	}
	return u, nil
}

func (c *Client) checkAllowedURL(u *url.URL) error {
	if u == nil || u.Hostname() == "" {
		return fmt.Errorf("%w: empty host", ErrInvalidURL)
	}
	if len(c.allowedHosts) == 0 {
		return fmt.Errorf("%w: %q", ErrHostNotAllowed, u.Host)
	}

	hostname := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(hostname); err == nil {
		hostname = ip.Unmap().String()
	}
	port := u.Port()
	defaultPort := ""
	switch strings.ToLower(u.Scheme) {
	case "https":
		defaultPort = "443"
	case "http":
		defaultPort = "80"
	}

	if port == "" || port == defaultPort {
		if _, ok := c.allowedHosts[hostname]; ok {
			return nil
		}
		if defaultPort != "" {
			if _, ok := c.allowedHosts[net.JoinHostPort(hostname, defaultPort)]; ok {
				return nil
			}
		}
		return fmt.Errorf("%w: %q", ErrHostNotAllowed, u.Host)
	}

	if _, ok := c.allowedHosts[net.JoinHostPort(hostname, port)]; ok {
		return nil
	}
	return fmt.Errorf("%w: %q", ErrHostNotAllowed, u.Host)
}

func normalizeAllowedHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if host == "" {
		return "", fmt.Errorf("%w: allowed host must not be empty", ErrInvalidConfig)
	}
	if strings.Contains(host, "*") {
		return "", fmt.Errorf("%w: %q", ErrWildcardNotAllowed, raw)
	}
	if strings.Contains(host, "://") || strings.ContainsAny(host, "/?#@ \t\r\n\\") {
		return "", fmt.Errorf("%w: invalid allowed host %q", ErrInvalidConfig, raw)
	}

	// Plain IP literal without port (IPv4 or IPv6).
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", fmt.Errorf("%w: zoned IP address not allowed in %q", ErrInvalidConfig, raw)
		}
		return ip.Unmap().String(), nil
	}

	// Host with explicit port (e.g. 127.0.0.1:8080, [::1]:8080, host.example:8443).
	if strings.Contains(host, ":") {
		h, portStr, err := net.SplitHostPort(host)
		if err != nil || h == "" {
			return "", fmt.Errorf("%w: invalid allowed host:port %q", ErrInvalidConfig, raw)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("%w: invalid port in allowed host %q", ErrInvalidConfig, raw)
		}
		if ip, parseErr := netip.ParseAddr(h); parseErr == nil {
			if ip.Zone() != "" {
				return "", fmt.Errorf("%w: zoned IP address not allowed in %q", ErrInvalidConfig, raw)
			}
			return net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(port)), nil
		}
		if !isValidHostname(h) {
			return "", fmt.Errorf("%w: invalid hostname in allowed host %q", ErrInvalidConfig, raw)
		}
		return net.JoinHostPort(h, strconv.Itoa(port)), nil
	}

	if !isValidHostname(host) {
		return "", fmt.Errorf("%w: invalid allowed host %q", ErrInvalidConfig, raw)
	}
	return host, nil
}

func isValidHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			valid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
			if !valid {
				return false
			}
		}
	}
	return true
}

func isValidHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isTokenPunct := c == '-' || c == '_' || c == '.'
		if !isAlpha && !isDigit && !isTokenPunct {
			return false
		}
	}
	return true
}

func containsCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func collectHeaderSecrets(dst map[string]struct{}, canonicalKey, val string) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return
	}
	lowerKey := strings.ToLower(canonicalKey)
	sensitiveKey := strings.Contains(lowerKey, "auth") ||
		strings.Contains(lowerKey, "token") ||
		strings.Contains(lowerKey, "key") ||
		strings.Contains(lowerKey, "secret") ||
		strings.Contains(lowerKey, "cookie") ||
		strings.Contains(lowerKey, "pass") ||
		strings.Contains(lowerKey, "cred") ||
		strings.Contains(lowerKey, "sig")

	if sensitiveKey || len(trimmed) >= 8 {
		dst[val] = struct{}{}
		dst[trimmed] = struct{}{}
		if _, after, ok := strings.Cut(trimmed, " "); ok {
			if tok := strings.TrimSpace(after); tok != "" && (sensitiveKey || len(tok) >= 8) {
				dst[tok] = struct{}{}
			}
		}
	}
}

func sanitizeErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	replaced := false
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
			replaced = true
		}
	}
	if !replaced {
		return err
	}
	// Preserve sentinel matching for known typed errors without leaking secrets.
	switch {
	case errors.Is(err, ErrPrivateNetworkBlocked):
		return fmt.Errorf("%w: %s", ErrPrivateNetworkBlocked, msg)
	case errors.Is(err, ErrHostNotAllowed):
		return fmt.Errorf("%w: %s", ErrHostNotAllowed, msg)
	case errors.Is(err, ErrSchemeNotAllowed):
		return fmt.Errorf("%w: %s", ErrSchemeNotAllowed, msg)
	case errors.Is(err, ErrInvalidURL):
		return fmt.Errorf("%w: %s", ErrInvalidURL, msg)
	case errors.Is(err, ErrInvalidConfig):
		return fmt.Errorf("%w: %s", ErrInvalidConfig, msg)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %s", context.DeadlineExceeded, msg)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %s", context.Canceled, msg)
	default:
		return errors.New(msg)
	}
}
