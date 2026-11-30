package ocitool

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/faberops/faber/internal/engine/llm"
)

const (
	// ToolNameListTags is the tool name for listing OCI repository tags.
	ToolNameListTags = "oci_list_tags"
	// ToolNameResolveDigest is the tool name for resolving an OCI tag or reference to its digest.
	ToolNameResolveDigest = "oci_resolve_digest"

	// DefaultMaxTags is the default tag limit returned by oci_list_tags.
	DefaultMaxTags = 50
	// MaxTagsLimit is the hard upper bound on tags returned by oci_list_tags.
	MaxTagsLimit = 200
	// DefaultHTTPTimeout is the default timeout for registry and token HTTP calls.
	DefaultHTTPTimeout = 15 * time.Second
	// MaxResponseBodyBytes caps every HTTP response body read from a registry or token server (2 MiB).
	MaxResponseBodyBytes int64 = 2 * 1024 * 1024

	maxTagPages = 20
	userAgent   = "faber-ocitool/1.0"

	mediaTypeOCIImageIndex      = "application/vnd.oci.image.index.v1+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaTypeOCIImageManifest   = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeDockerManifestV2   = "application/vnd.docker.distribution.manifest.v2+json"

	manifestAcceptHeader = mediaTypeOCIImageIndex + ", " +
		mediaTypeDockerManifestList + ", " +
		mediaTypeOCIImageManifest + ", " +
		mediaTypeDockerManifestV2
)

var (
	// ErrInvalidConfig is returned when Config fails validation.
	ErrInvalidConfig = errors.New("ocitool: invalid configuration")
	// ErrWildcardNotAllowed is returned when AllowedRegistries contains a wildcard entry.
	ErrWildcardNotAllowed = errors.New("ocitool: wildcard entries are forbidden in AllowedRegistries")
	// ErrRegistryNotAllowed is returned when a target registry is not explicitly allowlisted.
	ErrRegistryNotAllowed = errors.New("ocitool: registry is not in AllowedRegistries")
	// ErrInvalidReference is returned when an OCI repository or image reference is malformed.
	ErrInvalidReference = errors.New("ocitool: invalid OCI reference")
	// ErrResponseTooLarge is returned when an HTTP response exceeds MaxResponseBodyBytes.
	ErrResponseTooLarge = errors.New("ocitool: registry response exceeded maximum byte cap")
	// ErrNotFound is returned when the requested repository, tag, or manifest does not exist.
	ErrNotFound = errors.New("ocitool: repository or manifest not found")
)

// RegistryCredentials holds optional static credentials for a single registry host.
type RegistryCredentials struct {
	Username    string
	Password    string
	BearerToken string
}

// Config configures the operator-side read-only OCI registry Client and Toolkit.
type Config struct {
	// AllowedRegistries is the explicit host allowlist (for example "ghcr.io",
	// "docker.io", "quay.io", "registry.k8s.io"). Empty fails closed on every call.
	// Wildcards such as "*" are rejected.
	AllowedRegistries []string
	// Credentials optionally supplies static Basic or Bearer credentials keyed by registry host.
	Credentials map[string]RegistryCredentials
	// Timeout bounds outbound HTTP requests (defaults to DefaultHTTPTimeout).
	Timeout time.Duration
	// MaxResponseBytes caps response body reads (defaults to and cannot exceed MaxResponseBodyBytes).
	MaxResponseBytes int64
	// TLSConfig optionally overrides the TLS client configuration (for example in TLS tests).
	TLSConfig *tls.Config
	// AllowPrivateNetworksForTesting disables SSRF private/loopback IP blocking.
	// Intended strictly for unit tests against local httptest servers.
	AllowPrivateNetworksForTesting bool
	// UsePlainHTTPForTesting uses http:// instead of https:// for registry and Bearer realm URLs.
	// Intended strictly for unit tests against local httptest servers.
	UsePlainHTTPForTesting bool
}

// ListTagsRequest specifies parameters for oci_list_tags.
type ListTagsRequest struct {
	Repository string `json:"repository"`
	Prefix     string `json:"prefix,omitempty"`
	SemverOnly bool   `json:"semverOnly,omitempty"`
	MaxTags    int    `json:"maxTags,omitempty"`
}

// ListTagsResult is the compact JSON response returned by oci_list_tags.
type ListTagsResult struct {
	Registry   string   `json:"registry"`
	Repository string   `json:"repository"`
	Tags       []string `json:"tags"`
	TotalSeen  int      `json:"totalSeen"`
	Truncated  bool     `json:"truncated"`
}

// ResolveDigestRequest specifies parameters for oci_resolve_digest.
type ResolveDigestRequest struct {
	Reference string `json:"reference"`
}

// PlatformInfo describes one platform entry inside an OCI image index or Docker manifest list.
type PlatformInfo struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
	Digest       string `json:"digest,omitempty"`
	MediaType    string `json:"mediaType,omitempty"`
}

// ResolveDigestResult is the compact JSON response returned by oci_resolve_digest.
type ResolveDigestResult struct {
	Registry   string         `json:"registry"`
	Repository string         `json:"repository"`
	Reference  string         `json:"reference"`
	Digest     string         `json:"digest"`
	MediaType  string         `json:"mediaType"`
	Platforms  []PlatformInfo `json:"platforms,omitempty"`
}

// ToolBinding exposes an OCI tool definition and executor for registration
// inside internal/engine/runner, mirroring internal/engine/k8stool.ToolBinding.
type ToolBinding struct {
	Definition llm.ToolDefinition
	Execute    func(ctx context.Context, args json.RawMessage) (string, error)
}

// Client performs read-only OCI Distribution Spec v2 tag listing and manifest
// digest resolution under strict registry allowlist and SSRF controls.
type Client struct {
	allowedRegistries map[string]struct{}
	credentials       map[string]RegistryCredentials
	httpClient        *http.Client
	maxResponseBytes  int64
	usePlainHTTP      bool
}

// Toolkit wraps a read-only OCI Client and exposes runner-ready ToolBindings.
type Toolkit struct {
	client *Client
}

// NewClient validates cfg and constructs a guarded read-only OCI Client.
func NewClient(cfg Config) (*Client, error) {
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("%w: timeout must not be negative", ErrInvalidConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultHTTPTimeout
	}

	if cfg.MaxResponseBytes < 0 {
		return nil, fmt.Errorf("%w: maxResponseBytes must not be negative", ErrInvalidConfig)
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes == 0 || maxBytes > MaxResponseBodyBytes {
		maxBytes = MaxResponseBodyBytes
	}

	allowed := make(map[string]struct{}, len(cfg.AllowedRegistries))
	for _, rawHost := range cfg.AllowedRegistries {
		host, err := normalizeRegistryHost(rawHost)
		if err != nil {
			return nil, err
		}
		allowed[host] = struct{}{}
	}

	creds := make(map[string]RegistryCredentials, len(cfg.Credentials))
	for rawHost, cred := range cfg.Credentials {
		host, err := normalizeRegistryHost(rawHost)
		if err != nil {
			return nil, fmt.Errorf("%w: credentials key %q: %w", ErrInvalidConfig, rawHost, err)
		}
		creds[host] = cred
	}

	hc := newGuardedHTTPClient(
		timeout,
		cfg.AllowPrivateNetworksForTesting,
		cfg.UsePlainHTTPForTesting,
		cfg.TLSConfig,
	)

	return &Client{
		allowedRegistries: allowed,
		credentials:       creds,
		httpClient:        hc,
		maxResponseBytes:  maxBytes,
		usePlainHTTP:      cfg.UsePlainHTTPForTesting,
	}, nil
}

// NewToolkit constructs a Toolkit backed by a guarded read-only OCI Client.
func NewToolkit(cfg Config) (*Toolkit, error) {
	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Toolkit{client: client}, nil
}

// Client returns the underlying OCI Client.
func (t *Toolkit) Client() *Client {
	if t == nil {
		return nil
	}
	return t.client
}

// ListTags lists repository tags via the underlying OCI Client.
func (t *Toolkit) ListTags(ctx context.Context, req ListTagsRequest) (ListTagsResult, error) {
	if t == nil || t.client == nil {
		return ListTagsResult{}, fmt.Errorf("%w: toolkit is nil", ErrInvalidConfig)
	}
	return t.client.ListTags(ctx, req)
}

// ResolveDigest resolves a tag or reference via the underlying OCI Client.
func (t *Toolkit) ResolveDigest(ctx context.Context, req ResolveDigestRequest) (ResolveDigestResult, error) {
	if t == nil || t.client == nil {
		return ResolveDigestResult{}, fmt.Errorf("%w: toolkit is nil", ErrInvalidConfig)
	}
	return t.client.ResolveDigest(ctx, req)
}

// Bindings returns both read-only OCI tools ready for registration in runner.
func (t *Toolkit) Bindings() []ToolBinding {
	return []ToolBinding{
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNameListTags,
				Description: "List tags for an allowlisted OCI container repository (read-only) with optional prefix or semver filtering and a hard maxTags cap (default 50, max 200).",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["repository"],
					"properties": {
						"repository": {"type": "string", "description": "Full OCI repository including registry host, e.g. ghcr.io/faberops/faber-controller or registry.k8s.io/coredns/coredns."},
						"prefix": {"type": "string", "description": "Optional tag prefix filter, e.g. v1.4."},
						"semverOnly": {"type": "boolean", "description": "When true, keep only semantic version tags and sort highest version first."},
						"maxTags": {"type": "integer", "description": "Maximum number of tags to return (default 50, max 200)."}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var req ListTagsRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return "", fmt.Errorf("ocitool: decode %s args: %w", ToolNameListTags, err)
				}
				res, err := t.client.ListTags(ctx, req)
				if err != nil {
					return "", err
				}
				encoded, err := json.Marshal(res)
				if err != nil {
					return "", fmt.Errorf("ocitool: encode %s result: %w", ToolNameListTags, err)
				}
				return string(encoded), nil
			},
		},
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNameResolveDigest,
				Description: "Resolve an OCI image tag or digest on an allowlisted registry via Distribution Spec v2 HEAD/GET manifest lookup, returning content digest, mediaType, and multi-arch platforms without pulling blobs.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["reference"],
					"properties": {
						"reference": {"type": "string", "description": "Full OCI image reference with registry host and tag or digest, e.g. ghcr.io/faberops/faber-controller:v1.3.1."}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var req ResolveDigestRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return "", fmt.Errorf("ocitool: decode %s args: %w", ToolNameResolveDigest, err)
				}
				res, err := t.client.ResolveDigest(ctx, req)
				if err != nil {
					return "", err
				}
				encoded, err := json.Marshal(res)
				if err != nil {
					return "", fmt.Errorf("ocitool: encode %s result: %w", ToolNameResolveDigest, err)
				}
				return string(encoded), nil
			},
		},
	}
}

type tagsListPayload struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// ListTags queries GET /v2/<repo>/tags/list with pagination, optional prefix
// and semver filtering, and a hard cap on returned tags.
func (c *Client) ListTags(ctx context.Context, req ListTagsRequest) (ListTagsResult, error) {
	if ctx == nil {
		return ListTagsResult{}, fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}
	registry, repo, err := parseRepository(req.Repository)
	if err != nil {
		return ListTagsResult{}, err
	}
	if err := c.checkAllowed(registry); err != nil {
		return ListTagsResult{}, err
	}
	if req.MaxTags < 0 {
		return ListTagsResult{}, fmt.Errorf("%w: maxTags must not be negative", ErrInvalidConfig)
	}
	maxTags := req.MaxTags
	if maxTags == 0 {
		maxTags = DefaultMaxTags
	}
	if maxTags > MaxTagsLimit {
		maxTags = MaxTagsLimit
	}

	scheme := c.scheme()
	pageSize := max(maxTags, 100)
	if pageSize > MaxTagsLimit {
		pageSize = MaxTagsLimit
	}

	nextURL := fmt.Sprintf("%s://%s/v2/%s/tags/list?n=%d", scheme, registry, repo, pageSize)
	creds := c.credentials[registry]

	visited := make(map[string]struct{})
	seenTags := make(map[string]struct{})
	var matched []string
	var matchedSemver []parsedSemver
	totalSeen := 0
	truncated := false

	for page := 0; page < maxTagPages && nextURL != ""; page++ {
		if _, dup := visited[nextURL]; dup {
			break
		}
		visited[nextURL] = struct{}{}

		status, headers, body, reqErr := c.doRegistryRequest(ctx, http.MethodGet, nextURL, "application/json", creds)
		if reqErr != nil {
			return ListTagsResult{}, reqErr
		}
		if status == http.StatusNotFound {
			return ListTagsResult{}, fmt.Errorf("%w: %s/%s", ErrNotFound, registry, repo)
		}
		if status != http.StatusOK {
			return ListTagsResult{}, fmt.Errorf("ocitool: list tags for %s/%s returned HTTP %d", registry, repo, status)
		}

		var payload tagsListPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			return ListTagsResult{}, fmt.Errorf("ocitool: decode tag list for %s/%s: %w", registry, repo, err)
		}

		for _, tag := range payload.Tags {
			if _, exists := seenTags[tag]; exists {
				continue
			}
			seenTags[tag] = struct{}{}
			totalSeen++

			if req.Prefix != "" && !strings.HasPrefix(tag, req.Prefix) {
				continue
			}
			if req.SemverOnly {
				sv, ok := parseSemverTag(tag)
				if !ok {
					continue
				}
				matchedSemver = append(matchedSemver, sv)
			} else {
				matched = append(matched, tag)
			}
		}

		curURL, parseErr := url.Parse(nextURL)
		if parseErr != nil {
			return ListTagsResult{}, fmt.Errorf("ocitool: parse current tag page URL: %w", parseErr)
		}
		linkNext, linkErr := parseNextLink(headers.Get("Link"), curURL, registry, scheme)
		if linkErr != nil {
			return ListTagsResult{}, linkErr
		}

		if !req.SemverOnly && len(matched) > maxTags {
			truncated = true
			break
		}
		if !req.SemverOnly && len(matched) == maxTags && linkNext != "" {
			// Keep scanning if prefix filter might skip remaining entries,
			// otherwise stop once another page is known to exist.
			if req.Prefix == "" {
				truncated = true
				break
			}
		}

		if linkNext != "" && page == maxTagPages-1 {
			truncated = true
		}
		nextURL = linkNext
	}

	var resultTags []string
	if req.SemverOnly {
		slices.SortFunc(matchedSemver, func(a, b parsedSemver) int {
			// Sort highest semantic version first, breaking ties by raw tag descending.
			if c := compareSemver(b, a); c != 0 {
				return c
			}
			return strings.Compare(b.raw, a.raw)
		})
		if len(matchedSemver) > maxTags {
			truncated = true
			matchedSemver = matchedSemver[:maxTags]
		}
		resultTags = make([]string, 0, len(matchedSemver))
		for _, sv := range matchedSemver {
			resultTags = append(resultTags, sv.raw)
		}
	} else {
		if len(matched) > maxTags {
			truncated = true
			matched = matched[:maxTags]
		}
		resultTags = make([]string, len(matched))
		copy(resultTags, matched)
	}

	return ListTagsResult{
		Registry:   registry,
		Repository: repo,
		Tags:       resultTags,
		TotalSeen:  totalSeen,
		Truncated:  truncated,
	}, nil
}

type manifestDocument struct {
	MediaType string `json:"mediaType"`
	Manifests []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Platform  *struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant"`
		} `json:"platform"`
	} `json:"manifests"`
}

// ResolveDigest resolves a tagged or digested OCI image reference via
// HEAD/GET /v2/<repo>/manifests/<ref> without pulling any image blobs.
func (c *Client) ResolveDigest(ctx context.Context, req ResolveDigestRequest) (ResolveDigestResult, error) {
	if ctx == nil {
		return ResolveDigestResult{}, fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}
	registry, repo, ref, err := parseImageReference(req.Reference)
	if err != nil {
		return ResolveDigestResult{}, err
	}
	if err := c.checkAllowed(registry); err != nil {
		return ResolveDigestResult{}, err
	}

	manifestURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", c.scheme(), registry, repo, url.PathEscape(ref))
	creds := c.credentials[registry]

	headStatus, headHeaders, _, headErr := c.doRegistryRequest(ctx, http.MethodHead, manifestURL, manifestAcceptHeader, creds)
	if headErr != nil {
		return ResolveDigestResult{}, headErr
	}
	if headStatus == http.StatusNotFound {
		return ResolveDigestResult{}, fmt.Errorf("%w: %s/%s:%s", ErrNotFound, registry, repo, ref)
	}

	if headStatus == http.StatusOK {
		digest := strings.TrimSpace(headHeaders.Get("Docker-Content-Digest"))
		mediaType := parseMediaType(headHeaders.Get("Content-Type"))
		if digest != "" && !isIndexMediaType(mediaType) {
			return ResolveDigestResult{
				Registry:   registry,
				Repository: repo,
				Reference:  ref,
				Digest:     digest,
				MediaType:  mediaType,
			}, nil
		}
	} else if headStatus != http.StatusMethodNotAllowed {
		return ResolveDigestResult{}, fmt.Errorf("ocitool: resolve digest HEAD %s/%s returned HTTP %d", registry, repo, headStatus)
	}

	getStatus, getHeaders, body, getErr := c.doRegistryRequest(ctx, http.MethodGet, manifestURL, manifestAcceptHeader, creds)
	if getErr != nil {
		return ResolveDigestResult{}, getErr
	}
	if getStatus == http.StatusNotFound {
		return ResolveDigestResult{}, fmt.Errorf("%w: %s/%s:%s", ErrNotFound, registry, repo, ref)
	}
	if getStatus != http.StatusOK {
		return ResolveDigestResult{}, fmt.Errorf("ocitool: resolve digest GET %s/%s returned HTTP %d", registry, repo, getStatus)
	}

	digest := strings.TrimSpace(getHeaders.Get("Docker-Content-Digest"))
	if digest == "" {
		sum := sha256.Sum256(body)
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}

	mediaType := parseMediaType(getHeaders.Get("Content-Type"))
	var doc manifestDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return ResolveDigestResult{}, fmt.Errorf("ocitool: decode manifest for %s/%s: %w", registry, repo, err)
	}
	if mediaType == "" {
		mediaType = strings.TrimSpace(doc.MediaType)
	}

	var platforms []PlatformInfo
	if isIndexMediaType(mediaType) || len(doc.Manifests) > 0 {
		for _, m := range doc.Manifests {
			if m.Platform == nil {
				continue
			}
			osName := strings.TrimSpace(m.Platform.OS)
			arch := strings.TrimSpace(m.Platform.Architecture)
			if osName == "" && arch == "" {
				continue
			}
			if osName == "unknown" && arch == "unknown" {
				continue
			}
			platforms = append(platforms, PlatformInfo{
				OS:           osName,
				Architecture: arch,
				Variant:      strings.TrimSpace(m.Platform.Variant),
				Digest:       strings.TrimSpace(m.Digest),
				MediaType:    strings.TrimSpace(m.MediaType),
			})
		}
	}

	return ResolveDigestResult{
		Registry:   registry,
		Repository: repo,
		Reference:  ref,
		Digest:     digest,
		MediaType:  mediaType,
		Platforms:  platforms,
	}, nil
}

func (c *Client) doRegistryRequest(
	ctx context.Context,
	method string,
	reqURL string,
	accept string,
	creds RegistryCredentials,
) (int, http.Header, []byte, error) {
	initialAuth := ""
	if creds.BearerToken != "" {
		initialAuth = "Bearer " + creds.BearerToken
	}

	status, headers, body, err := c.doSingleRequest(ctx, method, reqURL, accept, initialAuth, RegistryCredentials{}, creds.Password, creds.BearerToken)
	if err != nil {
		return 0, nil, nil, err
	}
	if status != http.StatusUnauthorized {
		return status, headers, body, nil
	}

	challenges := parseWWWAuthenticate(headers.Values("Www-Authenticate"))
	for _, ch := range challenges {
		if ch.scheme == "bearer" && ch.params["realm"] != "" {
			tok, tokErr := c.exchangeBearerToken(ctx, ch, creds)
			if tokErr != nil {
				return 0, nil, nil, tokErr
			}
			return c.doSingleRequest(ctx, method, reqURL, accept, "Bearer "+tok, RegistryCredentials{}, creds.Password, creds.BearerToken, tok)
		}
	}
	for _, ch := range challenges {
		if ch.scheme == "basic" && creds.Username != "" && creds.Password != "" {
			return c.doSingleRequest(ctx, method, reqURL, accept, "", creds, creds.Password, creds.BearerToken)
		}
	}

	return status, headers, body, nil
}

func (c *Client) doSingleRequest(
	ctx context.Context,
	method string,
	reqURL string,
	accept string,
	authHeader string,
	basicCreds RegistryCredentials,
	secrets ...string,
) (status int, headers http.Header, body []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, method, reqURL, nil)
	if err != nil {
		return 0, nil, nil, sanitizeErr(fmt.Errorf("ocitool: build request: %w", err), secrets...)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	req.Header.Set("User-Agent", userAgent)
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	} else if basicCreds.Username != "" && basicCreds.Password != "" {
		req.SetBasicAuth(basicCreds.Username, basicCreds.Password)
	}

	// #nosec G704 -- httpClient enforces guardedDialContext SSRF IP checks, allowlisted registry host, and HTTPS scheme
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, sanitizeErr(fmt.Errorf("ocitool: registry request failed: %w", err), secrets...)
	}
	defer func() {
		_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, c.maxResponseBytes))
		closeErr := resp.Body.Close()
		if err == nil {
			if copyErr != nil {
				err = fmt.Errorf("ocitool: drain response body: %w", copyErr)
			} else if closeErr != nil {
				err = fmt.Errorf("ocitool: close response body: %w", closeErr)
			}
		}
	}()

	var data []byte
	if method != http.MethodHead {
		data, err = readBoundedBody(resp.Body, c.maxResponseBytes)
		if err != nil {
			return 0, nil, nil, sanitizeErr(err, secrets...)
		}
	}
	return resp.StatusCode, resp.Header.Clone(), data, nil
}

func (c *Client) checkAllowed(registry string) error {
	if _, ok := c.allowedRegistries[registry]; !ok {
		return fmt.Errorf("%w: %q", ErrRegistryNotAllowed, registry)
	}
	return nil
}

func (c *Client) scheme() string {
	if c.usePlainHTTP {
		return "http"
	}
	return "https"
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("ocitool: read response body: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: limit %d bytes", ErrResponseTooLarge, limit)
	}
	return data, nil
}

func normalizeRegistryHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if host == "" {
		return "", fmt.Errorf("%w: registry host must not be empty", ErrInvalidConfig)
	}
	if strings.Contains(host, "*") {
		return "", fmt.Errorf("%w: %q", ErrWildcardNotAllowed, raw)
	}
	if strings.ContainsAny(host, "/?#@ \t\r\n\\") {
		return "", fmt.Errorf("%w: invalid registry host %q", ErrInvalidConfig, raw)
	}
	if strings.Contains(host, ":") {
		h, portStr, err := net.SplitHostPort(host)
		if err != nil || h == "" {
			return "", fmt.Errorf("%w: invalid registry host:port %q", ErrInvalidConfig, raw)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("%w: invalid registry port in %q", ErrInvalidConfig, raw)
		}
	}
	switch host {
	case "docker.io", "index.docker.io":
		return "registry-1.docker.io", nil
	default:
		return host, nil
	}
}

func parseRepository(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: repository is required", ErrInvalidReference)
	}
	if strings.Contains(trimmed, "://") {
		return "", "", fmt.Errorf("%w: repository must not include a URL scheme", ErrInvalidReference)
	}
	rawRegistry, repo, ok := strings.Cut(trimmed, "/")
	if !ok || rawRegistry == "" || repo == "" {
		return "", "", fmt.Errorf("%w: repository must include registry host and path, e.g. ghcr.io/org/app", ErrInvalidReference)
	}
	registry, err := normalizeRegistryHost(rawRegistry)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrInvalidReference, err)
	}
	if strings.ContainsAny(repo, ":@") {
		return "", "", fmt.Errorf("%w: repository must not include a tag or digest", ErrInvalidReference)
	}
	repo, err = validateRepoPath(registry, repo)
	if err != nil {
		return "", "", err
	}
	return registry, repo, nil
}

func parseImageReference(raw string) (string, string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", fmt.Errorf("%w: image reference is required", ErrInvalidReference)
	}
	if strings.Contains(trimmed, "://") {
		return "", "", "", fmt.Errorf("%w: image reference must not include a URL scheme", ErrInvalidReference)
	}
	rawRegistry, rest, ok := strings.Cut(trimmed, "/")
	if !ok || rawRegistry == "" || rest == "" {
		return "", "", "", fmt.Errorf("%w: image reference must include registry host, repository, and tag or digest", ErrInvalidReference)
	}
	registry, err := normalizeRegistryHost(rawRegistry)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %w", ErrInvalidReference, err)
	}

	var repoPart, refPart string
	if beforeAt, digest, hasDigest := strings.Cut(rest, "@"); hasDigest {
		if !isValidDigest(digest) {
			return "", "", "", fmt.Errorf("%w: malformed digest %q", ErrInvalidReference, digest)
		}
		if r, _, hasTag := strings.Cut(beforeAt, ":"); hasTag {
			repoPart = r
		} else {
			repoPart = beforeAt
		}
		refPart = digest
	} else if r, tag, hasTag := strings.Cut(rest, ":"); hasTag {
		if !isValidTag(tag) {
			return "", "", "", fmt.Errorf("%w: malformed tag %q", ErrInvalidReference, tag)
		}
		repoPart = r
		refPart = tag
	} else {
		return "", "", "", fmt.Errorf("%w: image reference must specify an explicit tag or digest", ErrInvalidReference)
	}

	repo, err := validateRepoPath(registry, repoPart)
	if err != nil {
		return "", "", "", err
	}
	return registry, repo, refPart, nil
}

func validateRepoPath(registry, repo string) (string, error) {
	if repo == "" || strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") {
		return "", fmt.Errorf("%w: invalid repository path %q", ErrInvalidReference, repo)
	}
	if strings.ContainsAny(repo, "?#\\ \t\r\n") {
		return "", fmt.Errorf("%w: repository path contains invalid characters", ErrInvalidReference)
	}
	segments := strings.Split(repo, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: invalid repository segment %q", ErrInvalidReference, seg)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			valid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
			if !valid {
				return "", fmt.Errorf("%w: invalid character in repository path %q", ErrInvalidReference, repo)
			}
		}
	}
	if registry == "registry-1.docker.io" && len(segments) == 1 {
		return "library/" + repo, nil
	}
	return repo, nil
}

func isValidTag(tag string) bool {
	if len(tag) == 0 || len(tag) > 128 {
		return false
	}
	first := tag[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') && (first < '0' || first > '9') && first != '_' {
		return false
	}
	for i := 1; i < len(tag); i++ {
		c := tag[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
		if !valid {
			return false
		}
	}
	return true
}

func isValidDigest(d string) bool {
	algo, hexPart, ok := strings.Cut(d, ":")
	if !ok || algo == "" || len(hexPart) < 32 {
		return false
	}
	for i := 0; i < len(algo); i++ {
		c := algo[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '+' && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func parseNextLink(linkHeader string, currentURL *url.URL, expectedHost, expectedScheme string) (string, error) {
	if strings.TrimSpace(linkHeader) == "" {
		return "", nil
	}
	for _, entry := range strings.Split(linkHeader, ",") {
		parts := strings.Split(strings.TrimSpace(entry), ";")
		if len(parts) < 2 {
			continue
		}
		target := strings.TrimSpace(parts[0])
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}
		isNext := false
		for _, param := range parts[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(k), "rel") {
				val := strings.Trim(strings.TrimSpace(v), `"`)
				if strings.EqualFold(val, "next") {
					isNext = true
					break
				}
			}
		}
		if !isNext {
			continue
		}
		rawTarget := strings.TrimSpace(target[1 : len(target)-1])
		parsed, err := url.Parse(rawTarget)
		if err != nil {
			return "", fmt.Errorf("ocitool: invalid Link next URL: %w", err)
		}
		resolved := currentURL.ResolveReference(parsed)
		if !strings.EqualFold(resolved.Scheme, expectedScheme) || !strings.EqualFold(resolved.Host, expectedHost) {
			return "", fmt.Errorf("%w: pagination Link redirected to %q", ErrRegistryNotAllowed, resolved.Host)
		}
		if !strings.HasPrefix(resolved.Path, "/v2/") {
			return "", fmt.Errorf("ocitool: pagination Link path %q is outside /v2/", resolved.Path)
		}
		return resolved.String(), nil
	}
	return "", nil
}

func parseMediaType(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return trimmed
	}
	return mt
}

func isIndexMediaType(mt string) bool {
	return mt == mediaTypeOCIImageIndex || mt == mediaTypeDockerManifestList
}
