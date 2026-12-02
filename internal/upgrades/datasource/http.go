package datasource

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultHTTPTimeout bounds outbound datasource requests.
	DefaultHTTPTimeout = 15 * time.Second
	// DefaultMaxResponseBytes caps upstream datasource responses at 4 MiB.
	DefaultMaxResponseBytes int64 = 4 * 1024 * 1024
	maxRedirects                  = 5
	defaultUserAgent              = "faber-upgrades/1.0"
)

var (
	// ErrHostNotAllowed is returned when an initial or redirect target host is outside AllowedHosts.
	ErrHostNotAllowed = errors.New("datasource: host is not allowed")
	// ErrPrivateNetworkBlocked is returned when an outbound connection resolves to a non-public IP address.
	ErrPrivateNetworkBlocked = errors.New("datasource: private or non-public network address blocked")
	// ErrResponseTooLarge is returned when an upstream response exceeds MaxResponseBytes.
	ErrResponseTooLarge = errors.New("datasource: response exceeded maximum byte limit")
)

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

// HTTPConfig configures the SSRF-safe, redirect-hardened, ETag-cached HTTP fetcher.
type HTTPConfig struct {
	// AllowedHosts restricts initial and redirected hosts. Empty fails closed on every request.
	AllowedHosts []string
	// Timeout bounds outbound HTTP requests (defaults to DefaultHTTPTimeout).
	Timeout time.Duration
	// MaxResponseBytes caps response body reads (defaults to DefaultMaxResponseBytes).
	MaxResponseBytes int64
	// Cache optionally backs ETag / If-None-Match 304 caching via store.UpgradeStore.
	Cache store.UpgradeStore
	// Token optionally sends an Authorization: Bearer header to the initial origin only.
	Token string
	// TLSConfig optionally overrides TLS settings (for TLS unit tests).
	TLSConfig *tls.Config
	// Now optionally overrides the clock for deterministic cache timestamps.
	Now func() time.Time
	// AllowPrivateNetworksForTesting disables SSRF private/loopback IP blocking for local httptest servers.
	AllowPrivateNetworksForTesting bool
	// UsePlainHTTPForTesting permits http:// requests for local httptest servers.
	UsePlainHTTPForTesting bool
}

// SafeFetcher executes read-only GET requests with SSRF IP filtering, redirect host allowlisting,
// HTTPS downgrade refusal, cross-origin credential stripping, and persistent ETag caching.
type SafeFetcher struct {
	client           *http.Client
	allowedHosts     []string
	maxResponseBytes int64
	cache            store.UpgradeStore
	token            string
	allowPlainHTTP   bool
	nowFn            func() time.Time
}

// NewSafeFetcher validates cfg and builds a hardened SafeFetcher.
func NewSafeFetcher(cfg HTTPConfig) (*SafeFetcher, error) {
	if cfg.Timeout < 0 {
		return nil, errors.New("datasource: timeout must not be negative")
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultHTTPTimeout
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes <= 0 || maxBytes > DefaultMaxResponseBytes*4 {
		maxBytes = DefaultMaxResponseBytes
	}
	allowed := make([]string, 0, len(cfg.AllowedHosts))
	for _, h := range cfg.AllowedHosts {
		trimmed := strings.ToLower(strings.TrimSpace(h))
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "*") {
			return nil, fmt.Errorf("datasource: wildcard host %q is forbidden", h)
		}
		allowed = append(allowed, trimmed)
	}

	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}
	var clonedTLS *tls.Config
	if cfg.TLSConfig != nil {
		clonedTLS = cfg.TLSConfig.Clone()
	} else {
		clonedTLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never allow ambient HTTP_PROXY to bypass SSRF dial checks.
		DialContext:           guardedDialContext(dialer, cfg.AllowPrivateNetworksForTesting),
		TLSClientConfig:       clonedTLS,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}

	hc := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("datasource: stopped after %d redirects", maxRedirects)
			}
			if req.URL == nil || strings.TrimSpace(req.URL.Host) == "" {
				return fmt.Errorf("%w: redirect target has empty host", ErrHostNotAllowed)
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "https" && (!cfg.UsePlainHTTPForTesting || scheme != "http") {
				return fmt.Errorf("%w: redirect to disallowed scheme %q", ErrHostNotAllowed, req.URL.Scheme)
			}
			if !HostAllowed(req.URL.Host, allowed) {
				return fmt.Errorf("%w: redirect target %q is not in %v", ErrHostNotAllowed, req.URL.Host, allowed)
			}
			if len(via) > 0 && via[0].URL != nil {
				orig := via[0].URL
				if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
					return fmt.Errorf("%w: refusing https downgrade redirect to %q", ErrHostNotAllowed, req.URL.Scheme)
				}
				sameOrigin := strings.EqualFold(orig.Scheme, req.URL.Scheme) && strings.EqualFold(orig.Host, req.URL.Host)
				if !sameOrigin {
					req.Header.Del("Authorization")
					req.Header.Del("Cookie")
					req.Header.Del("Proxy-Authorization")
				}
			}
			return nil
		},
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &SafeFetcher{
		client:           hc,
		allowedHosts:     allowed,
		maxResponseBytes: maxBytes,
		cache:            cfg.Cache,
		token:            strings.TrimSpace(cfg.Token),
		allowPlainHTTP:   cfg.UsePlainHTTPForTesting,
		nowFn:            nowFn,
	}, nil
}

// FetchCached executes a read-only GET request with conditional ETag / If-Modified-Since
// headers when a cached entry exists in UpgradeStore. On HTTP 304 Not Modified it returns
// the cached payload with fromCache=true and refreshes fetched_at.
func (f *SafeFetcher) FetchCached(ctx context.Context, cacheKey, rawURL, accept string) (body []byte, fromCache bool, err error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return nil, false, fmt.Errorf("datasource: invalid url %q", rawURL)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && (!f.allowPlainHTTP || scheme != "http") {
		return nil, false, fmt.Errorf("%w: disallowed scheme %q", ErrHostNotAllowed, parsed.Scheme)
	}
	if !HostAllowed(parsed.Host, f.allowedHosts) {
		return nil, false, fmt.Errorf("%w: %q is not in %v", ErrHostNotAllowed, parsed.Host, f.allowedHosts)
	}

	var cached *store.DatasourceCacheEntry
	if f.cache != nil && strings.TrimSpace(cacheKey) != "" {
		entry, cacheErr := f.cache.GetDatasourceCache(ctx, cacheKey)
		if cacheErr == nil {
			cached = entry
		} else if !errors.Is(cacheErr, store.ErrNotFound) {
			return nil, false, fmt.Errorf("datasource: read cache %q: %w", cacheKey, cacheErr)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, false, fmt.Errorf("datasource: build request: %w", err)
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if f.token != "" {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	if cached != nil {
		if cached.ETag != "" {
			req.Header.Set("If-None-Match", cached.ETag)
		}
		if cached.LastModified != "" {
			req.Header.Set("If-Modified-Since", cached.LastModified)
		}
	}

	// #nosec G704 -- f.client enforces guardedDialContext SSRF checks, redirect host allowlist, and HTTPS scheme.
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("datasource: request %s failed: %w", parsed.Host, err)
	}
	defer func() {
		_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, f.maxResponseBytes))
		closeErr := resp.Body.Close()
		if err == nil {
			if drainErr != nil {
				err = fmt.Errorf("datasource: drain response body: %w", drainErr)
			} else if closeErr != nil {
				err = fmt.Errorf("datasource: close response body: %w", closeErr)
			}
		}
	}()

	now := f.nowFn().UTC()
	if resp.StatusCode == http.StatusNotModified && cached != nil {
		if f.cache != nil {
			updated := *cached
			updated.FetchedAt = now
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				updated.ETag = etag
			}
			if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
				updated.LastModified = lm
			}
			if putErr := f.cache.PutDatasourceCache(ctx, &updated); putErr != nil {
				return nil, false, fmt.Errorf("datasource: refresh cache %q: %w", cacheKey, putErr)
			}
		}
		return []byte(cached.BodyJSON), true, nil
	}

	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("datasource: upstream %s returned HTTP %d", parsed.Host, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, f.maxResponseBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("datasource: read response body: %w", err)
	}
	if int64(len(data)) > f.maxResponseBytes {
		return nil, false, fmt.Errorf("%w: limit %d bytes", ErrResponseTooLarge, f.maxResponseBytes)
	}

	if f.cache != nil && strings.TrimSpace(cacheKey) != "" {
		entry := &store.DatasourceCacheEntry{
			CacheKey:     cacheKey,
			ETag:         strings.TrimSpace(resp.Header.Get("ETag")),
			LastModified: strings.TrimSpace(resp.Header.Get("Last-Modified")),
			BodyJSON:     string(data),
			FetchedAt:    now,
		}
		if putErr := f.cache.PutDatasourceCache(ctx, entry); putErr != nil {
			return nil, false, fmt.Errorf("datasource: write cache %q: %w", cacheKey, putErr)
		}
	}
	return data, false, nil
}

// HostAllowed reports whether host matches one entry in allowed.
// An entry with an explicit port matches only that exact host:port.
// A bare hostname entry matches that hostname on any port.
func HostAllowed(host string, allowed []string) bool {
	normalizedHost := strings.ToLower(strings.TrimSpace(host))
	if normalizedHost == "" {
		return false
	}
	normalizedHostname := normalizedHost
	if h, _, err := net.SplitHostPort(normalizedHost); err == nil {
		normalizedHostname = h
	}
	for _, raw := range allowed {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if entry == normalizedHost {
			return true
		}
		if _, _, err := net.SplitHostPort(entry); err == nil {
			continue
		}
		if entry == normalizedHostname {
			return true
		}
	}
	return false
}

func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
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

func guardedDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("datasource: invalid dial address %q: %w", address, err)
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if !allowPrivate && isBlockedIP(ip) {
				return nil, fmt.Errorf("%w: %s", ErrPrivateNetworkBlocked, ip.Unmap().String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, fmt.Errorf("datasource: resolve host %q: %w", host, lookupErr)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("datasource: host %q resolved to no IP addresses", host)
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
