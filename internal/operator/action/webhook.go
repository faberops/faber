package action

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultWebhookTimeout bounds outbound webhook and CloudEvent action HTTP calls.
	DefaultWebhookTimeout = 15 * time.Second
	// DefaultWebhookHMACHeader is the default HTTP header carrying the HMAC-SHA256 signature.
	DefaultWebhookHMACHeader = "X-Faber-Signature-256"
	// DefaultCloudEventSource is the default CloudEvents source URI when none is specified.
	DefaultCloudEventSource = "https://faberops.dev/faber"

	maxWebhookDrainBytes = 64 * 1024
	maxWebhookRedirects  = 5
	webhookUserAgent     = "faber-action-router"
)

// WebhookActionConfig configures an outbound webhook or CloudEvent action destination
// resolved from a webhook Connector.
type WebhookActionConfig struct {
	Enabled        bool
	URL            string
	Method         string
	CloudEventType string
	HMACHeader     string
	Headers        map[string]string
}

// ErrPrivateNetworkBlocked is returned when an outbound webhook or probe resolves
// to a loopback, private, CGNAT, link-local, or otherwise non-public IP address.
var ErrPrivateNetworkBlocked = errors.New("action: connection to private or non-public network address blocked")

var blockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// WebhookExecutorConfig configures a WebhookExecutor.
type WebhookExecutorConfig struct {
	Timeout                        time.Duration
	AllowPrivateNetworksForTesting bool
	TLSConfig                      *tls.Config
	Now                            func() time.Time
}

// WebhookActionRequest carries the payload, metadata and optional HMAC signing
// secret for one outbound webhook or CloudEvent action dispatch.
type WebhookActionRequest struct {
	EventID       string
	Source        string
	Subject       string
	Payload       any
	SigningSecret string
}

// WebhookActionResult summarizes a completed webhook or CloudEvent delivery.
type WebhookActionResult struct {
	StatusCode     int
	RedactedTarget string
	EventID        string
	CloudEventType string
}

// WebhookExecutor dispatches signed outbound HTTP webhooks and CloudEvents 1.0
// envelopes with SSRF dial guards, bounded timeouts and secret-redacted errors.
type WebhookExecutor struct {
	timeout      time.Duration
	allowPrivate bool
	httpClient   *http.Client
	now          func() time.Time
}

// NewWebhookExecutor constructs a WebhookExecutor with SSRF protection enabled
// unless AllowPrivateNetworksForTesting is true.
func NewWebhookExecutor(cfg WebhookExecutorConfig) *WebhookExecutor {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &WebhookExecutor{
		timeout:      timeout,
		allowPrivate: cfg.AllowPrivateNetworksForTesting,
		httpClient:   newSSRFGuardedHTTPClient(timeout, cfg.AllowPrivateNetworksForTesting, cfg.TLSConfig),
		now:          nowFn,
	}
}

// ComputeHMACSHA256 computes the sha256=<hex> HMAC-SHA256 signature over payload.
func ComputeHMACSHA256(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMACSHA256 verifies a sha256=<hex> HMAC-SHA256 signature in constant time.
func VerifyHMACSHA256(secret string, payload []byte, signature string) bool {
	if secret == "" || strings.TrimSpace(signature) == "" {
		return false
	}
	expected := ComputeHMACSHA256(secret, payload)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(signature)))
}

// Execute marshals the webhook or CloudEvent payload, signs it with HMAC-SHA256
// when req.SigningSecret is provided, and delivers it via the SSRF-guarded HTTP client.
func (e *WebhookExecutor) Execute(
	ctx context.Context,
	cfg *WebhookActionConfig,
	req WebhookActionRequest,
) (res *WebhookActionResult, retErr error) {
	if cfg == nil || !cfg.Enabled {
		return nil, errors.New("action: webhook action is disabled")
	}

	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, errors.New("action: webhook url is required")
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return nil, errors.New("action: webhook url must be a valid http or https URL")
	}
	if parsedURL.User != nil {
		return nil, errors.New("action: webhook url must not contain embedded credentials")
	}

	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodPost
	}
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return nil, fmt.Errorf("action: unsupported webhook HTTP method %q", method)
	}

	secretsToRedact := make([]string, 0, 2+len(cfg.Headers))
	if s := strings.TrimSpace(req.SigningSecret); s != "" {
		secretsToRedact = append(secretsToRedact, s)
	}
	for k, v := range cfg.Headers {
		lowerK := strings.ToLower(strings.TrimSpace(k))
		if strings.Contains(lowerK, "auth") || strings.Contains(lowerK, "token") || strings.Contains(lowerK, "secret") || strings.Contains(lowerK, "key") {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				secretsToRedact = append(secretsToRedact, trimmed)
			}
		}
	}

	ceType := strings.TrimSpace(cfg.CloudEventType)
	eventID := strings.TrimSpace(req.EventID)
	if eventID == "" {
		eventID = uuid.NewString()
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = DefaultCloudEventSource
	}
	eventTime := e.now().UTC().Format(time.RFC3339)

	var (
		body        []byte
		contentType = "application/json"
	)
	if ceType != "" {
		contentType = "application/cloudevents+json"
		envelope := map[string]any{
			"specversion":     "1.0",
			"id":              eventID,
			"source":          source,
			"type":            ceType,
			"time":            eventTime,
			"datacontenttype": "application/json",
			"data":            req.Payload,
		}
		if subj := strings.TrimSpace(req.Subject); subj != "" {
			envelope["subject"] = subj
		}
		body, err = json.Marshal(envelope)
	} else {
		payload := req.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		body, err = json.Marshal(payload)
	}
	if err != nil {
		return nil, sanitizeActionError(fmt.Errorf("action: marshal webhook payload: %w", err), secretsToRedact...)
	}

	reqCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, sanitizeActionError(fmt.Errorf("action: build webhook request: %w", err), secretsToRedact...)
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("User-Agent", webhookUserAgent)

	for k, v := range cfg.Headers {
		key := strings.TrimSpace(k)
		if key == "" || strings.EqualFold(key, "host") {
			continue
		}
		httpReq.Header.Set(key, v)
	}

	if ceType != "" {
		httpReq.Header.Set("ce-specversion", "1.0")
		httpReq.Header.Set("ce-id", eventID)
		httpReq.Header.Set("ce-source", source)
		httpReq.Header.Set("ce-type", ceType)
		httpReq.Header.Set("ce-time", eventTime)
		if subj := strings.TrimSpace(req.Subject); subj != "" {
			httpReq.Header.Set("ce-subject", subj)
		}
	}

	if secret := strings.TrimSpace(req.SigningSecret); secret != "" {
		sigHeader := strings.TrimSpace(cfg.HMACHeader)
		if sigHeader == "" {
			sigHeader = DefaultWebhookHMACHeader
		}
		httpReq.Header.Set(sigHeader, ComputeHMACSHA256(secret, body))
	}

	// #nosec G704 -- destination is explicitly configured via Connector and dial-time SSRF guarded
	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		return nil, sanitizeActionError(fmt.Errorf("action: dispatch webhook %s: %w", redactWebhookURL(rawURL), err), secretsToRedact...)
	}
	defer func() {
		_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookDrainBytes))
		closeErr := resp.Body.Close()
		if retErr == nil {
			if drainErr != nil {
				retErr = sanitizeActionError(fmt.Errorf("action: drain webhook response: %w", drainErr), secretsToRedact...)
			} else if closeErr != nil {
				retErr = sanitizeActionError(fmt.Errorf("action: close webhook response: %w", closeErr), secretsToRedact...)
			}
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, sanitizeActionError(fmt.Errorf("action: webhook %s returned HTTP %d", redactWebhookURL(rawURL), resp.StatusCode), secretsToRedact...)
	}

	return &WebhookActionResult{
		StatusCode:     resp.StatusCode,
		RedactedTarget: redactWebhookURL(rawURL),
		EventID:        eventID,
		CloudEventType: ceType,
	}, nil
}

func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	for _, pfx := range blockedIPPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func newSSRFGuardedHTTPClient(timeout time.Duration, allowPrivate bool, tlsCfg *tls.Config) *http.Client {
	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}
	var clonedTLS *tls.Config
	if tlsCfg != nil {
		clonedTLS = tlsCfg.Clone()
	} else {
		clonedTLS = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never allow ambient HTTP_PROXY to bypass SSRF dial checks.
		DialContext:           guardedDialContext(dialer, allowPrivate),
		TLSClientConfig:       clonedTLS,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxWebhookRedirects {
				return fmt.Errorf("action: stopped after %d redirects", maxWebhookRedirects)
			}
			if req.URL == nil || req.URL.User != nil {
				return errors.New("action: redirect URL must not contain userinfo")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "https" && scheme != "http" {
				return fmt.Errorf("action: redirect scheme %q not allowed", req.URL.Scheme)
			}
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && scheme != "https" {
				return fmt.Errorf("action: refusing HTTPS to %q redirect downgrade", req.URL.Scheme)
			}
			if crossedHost(req.URL, via) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Cookie2")
				req.Header.Del(DefaultWebhookHMACHeader)
			}
			return nil
		},
	}
}

func guardedDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("action: invalid dial address %q: %w", address, err)
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if !allowPrivate && isBlockedIP(ip) {
				return nil, fmt.Errorf("%w: %s", ErrPrivateNetworkBlocked, ip.Unmap().String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, fmt.Errorf("action: resolve host %q: %w", host, lookupErr)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("action: host %q resolved to no IP addresses", host)
		}
		if !allowPrivate {
			for _, ip := range ips {
				if isBlockedIP(ip) {
					return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrPrivateNetworkBlocked, host, ip.Unmap().String())
				}
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func crossedHost(next *url.URL, via []*http.Request) bool {
	nextOrigin := canonicalOrigin(next)
	for _, prev := range via {
		if prev == nil || prev.URL == nil {
			continue
		}
		if canonicalOrigin(prev.URL) != nextOrigin {
			return true
		}
	}
	return false
}

func canonicalOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func redactWebhookURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[REDACTED_URL]"
	}
	return fmt.Sprintf("%s://%s/[REDACTED]", u.Scheme, u.Host)
}

func sanitizeActionError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := redactWebhookURL(urlErr.URL)
		inner := redactSecrets(urlErr.Err.Error(), secrets...)
		return fmt.Errorf("%s %s: %s", urlErr.Op, safeURL, inner)
	}
	return errors.New(redactSecrets(err.Error(), secrets...))
}

func redactSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	return out
}
