package httptool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigValidationAndWildcardRejection(t *testing.T) {
	t.Parallel()

	if _, err := NewClient(Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for empty AllowedHosts, got %v", err)
	}

	wildcardCases := []string{
		"*",
		"*.example.com",
		"api.*.example.com",
		"api.github.com*",
		"*.github.com:443",
	}
	for _, raw := range wildcardCases {
		if _, err := NewClient(Config{AllowedHosts: []string{raw}}); !errors.Is(err, ErrWildcardNotAllowed) {
			t.Fatalf("expected ErrWildcardNotAllowed for %q, got %v", raw, err)
		}
	}

	invalidHostCases := []string{
		"",
		"   ",
		".example.com",
		"example.com.",
		"a..b.com",
		"-bad.example.com",
		"bad-.example.com",
		"https://api.github.com",
		"api.github.com/repos",
		"api.github.com?foo=bar",
		"user@api.github.com",
		"api.github.com:99999",
		"api.github.com:0",
		"api.github.com:abc",
		"fe80::1%eth0",
	}
	for _, raw := range invalidHostCases {
		if _, err := NewClient(Config{AllowedHosts: []string{raw}}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for host %q, got %v", raw, err)
		}
	}

	if _, err := NewClient(Config{AllowedHosts: []string{"api.github.com"}, MaxBytes: -1}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for negative MaxBytes, got %v", err)
	}
	if _, err := NewClient(Config{AllowedHosts: []string{"api.github.com"}, Timeout: -time.Second}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for negative Timeout, got %v", err)
	}
	if _, err := NewClient(Config{AllowedHosts: []string{"api.github.com"}, BearerToken: "bad\r\ntoken"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for CRLF BearerToken, got %v", err)
	}
	if _, err := NewClient(Config{AllowedHosts: []string{"api.github.com"}, Headers: map[string]string{"Bad Header": "v"}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid header name, got %v", err)
	}
	if _, err := NewClient(Config{AllowedHosts: []string{"api.github.com"}, Headers: map[string]string{"X-Test": "bad\nval"}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for CRLF header value, got %v", err)
	}

	// Hard cap clamp check.
	c, err := NewClient(Config{
		AllowedHosts: []string{"API.GitHub.com", "raw.githubusercontent.com"},
		MaxBytes:     10 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("NewClient valid config failed: %v", err)
	}
	if c.maxBytes != HardMaxBytes {
		t.Fatalf("expected MaxBytes clamped to %d, got %d", HardMaxBytes, c.maxBytes)
	}
}

func TestAllowlistAndSchemeEnforcement(t *testing.T) {
	t.Parallel()

	// Zero-value client fails closed.
	var zeroClient Client
	if _, err := zeroClient.Fetch(context.Background(), FetchRequest{URL: "https://api.github.com/zen"}); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("expected zero-value Client to fail closed with ErrHostNotAllowed, got %v", err)
	}

	c, err := NewClient(Config{
		AllowedHosts: []string{"api.github.com"},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Plain http:// must be rejected in production mode.
	if _, err := c.Fetch(context.Background(), FetchRequest{URL: "http://api.github.com/zen"}); !errors.Is(err, ErrSchemeNotAllowed) {
		t.Fatalf("expected ErrSchemeNotAllowed for plain http, got %v", err)
	}
	for _, badScheme := range []string{"file:///etc/passwd", "ftp://api.github.com/file", "gopher://api.github.com/", "api.github.com/zen"} {
		if _, err := c.Fetch(context.Background(), FetchRequest{URL: badScheme}); !errors.Is(err, ErrSchemeNotAllowed) {
			t.Fatalf("expected ErrSchemeNotAllowed for %q, got %v", badScheme, err)
		}
	}

	// Embedded userinfo must be rejected.
	if _, err := c.Fetch(context.Background(), FetchRequest{URL: "https://user:pass@api.github.com/zen"}); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for embedded userinfo, got %v", err)
	}

	// Unlisted host and subdomain must be rejected.
	for _, unlisted := range []string{
		"https://evil.example.com/data",
		"https://sub.api.github.com/data",
		"https://api.github.com.evil.com/data",
		"https://api.github.com:8443/data",
	} {
		if _, err := c.Fetch(context.Background(), FetchRequest{URL: unlisted}); !errors.Is(err, ErrHostNotAllowed) {
			t.Fatalf("expected ErrHostNotAllowed for %q, got %v", unlisted, err)
		}
	}
}

func TestSSRFBlockedIPsAndLoopbackProtection(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"10.0.0.1",
		"100.64.0.1",
		"127.0.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"192.0.0.1",
		"192.168.1.10",
		"198.18.0.1",
		"224.0.0.1",
		"240.0.0.1",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.5",
		"fc00::1",
		"fd12:3456::1",
		"fe80::1",
		"fe80::1%eth0",
		"ff02::1",
		"64:ff9b::1",
		"100::1",
	}
	for _, raw := range blocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !isBlockedIP(addr) {
			t.Errorf("expected IP %q to be blocked by SSRF guard", raw)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"140.82.121.6",
		"2606:4700:4700::1111",
	}
	for _, raw := range allowed {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if isBlockedIP(addr) {
			t.Errorf("expected public IP %q to be allowed", raw)
		}
	}

	// End-to-end TLS loopback test: even when 127.0.0.1:<port> is allowlisted
	// and HTTPS_PROXY is set, AllowPrivateNetworksForTesting=false MUST block dialing.
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse tls server url: %v", err)
	}

	t.Setenv("HTTPS_PROXY", srv.URL)
	t.Setenv("HTTP_PROXY", srv.URL)

	tr, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", srv.Client().Transport)
	}

	c, err := NewClient(Config{
		AllowedHosts:                   []string{u.Host},
		TLSConfig:                      tr.TLSClientConfig,
		AllowPrivateNetworksForTesting: false,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, fetchErr := c.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/metadata"})
	if !errors.Is(fetchErr, ErrPrivateNetworkBlocked) {
		t.Fatalf("expected ErrPrivateNetworkBlocked on loopback dial, got %v", fetchErr)
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server must never be reached when SSRF guard is active, got %d hits", hits.Load())
	}
}

func TestRedirectAllowlistAndCredentialStripping(t *testing.T) {
	t.Parallel()

	var (
		unlistedHits   atomic.Int32
		allowedBAuth   atomic.Value
		allowedBAPIKey atomic.Value
		sameHostAuth   atomic.Value
		sameHostAPIKey atomic.Value
		bounceBackAuth atomic.Value
		bounceBackKey  atomic.Value
	)

	unlistedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unlistedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer unlistedSrv.Close()

	var hostAURL string
	allowedBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/final":
			allowedBAuth.Store(r.Header.Get("Authorization"))
			allowedBAPIKey.Store(r.Header.Get("X-Api-Key"))
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"from":"hostB"}`)); err != nil {
				t.Errorf("write hostB response: %v", err)
			}
		case "/bounce-back":
			http.Redirect(w, r, hostAURL+"/after-bounce", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer allowedBSrv.Close()

	allowedASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-unlisted":
			http.Redirect(w, r, unlistedSrv.URL+"/steal", http.StatusFound)
		case "/to-allowed-b":
			http.Redirect(w, r, allowedBSrv.URL+"/final", http.StatusFound)
		case "/to-same":
			http.Redirect(w, r, "/same-target", http.StatusFound)
		case "/same-target":
			sameHostAuth.Store(r.Header.Get("Authorization"))
			sameHostAPIKey.Store(r.Header.Get("X-Api-Key"))
			w.Header().Set("Content-Type", "text/plain")
			if _, err := w.Write([]byte("same-host-ok")); err != nil {
				t.Errorf("write same-host response: %v", err)
			}
		case "/to-bounce":
			http.Redirect(w, r, allowedBSrv.URL+"/bounce-back", http.StatusFound)
		case "/after-bounce":
			bounceBackAuth.Store(r.Header.Get("Authorization"))
			bounceBackKey.Store(r.Header.Get("X-Api-Key"))
			w.Header().Set("Content-Type", "text/plain")
			if _, err := w.Write([]byte("bounce-ok")); err != nil {
				t.Errorf("write bounce response: %v", err)
			}
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer allowedASrv.Close()
	hostAURL = allowedASrv.URL

	uA, err := url.Parse(allowedASrv.URL)
	if err != nil {
		t.Fatalf("parse allowedA url: %v", err)
	}
	uB, err := url.Parse(allowedBSrv.URL)
	if err != nil {
		t.Fatalf("parse allowedB url: %v", err)
	}

	c, err := NewClient(Config{
		AllowedHosts:                   []string{uA.Host, uB.Host},
		BearerToken:                    "top-secret-bearer-token",
		Headers:                        map[string]string{"X-Api-Key": "top-secret-static-key"},
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1. Redirect to unlisted host must be rejected without touching the unlisted server.
	if _, err := c.Fetch(context.Background(), FetchRequest{URL: allowedASrv.URL + "/to-unlisted"}); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("expected ErrHostNotAllowed on redirect to unlisted host, got %v", err)
	}
	if unlistedHits.Load() != 0 {
		t.Fatalf("unlisted host should never have been contacted, got %d hits", unlistedHits.Load())
	}

	// 2. Cross-host redirect to another allowlisted host succeeds but strips Authorization and static headers.
	resB, err := c.Fetch(context.Background(), FetchRequest{URL: allowedASrv.URL + "/to-allowed-b"})
	if err != nil {
		t.Fatalf("expected cross-host allowlisted redirect to succeed, got %v", err)
	}
	if resB.StatusCode != http.StatusOK || resB.Body != `{"from":"hostB"}` {
		t.Fatalf("unexpected cross-host redirect result: %+v", resB)
	}
	if got := allowedBAuth.Load(); got != "" {
		t.Fatalf("Authorization header leaked across cross-host redirect: %q", got)
	}
	if got := allowedBAPIKey.Load(); got != "" {
		t.Fatalf("static X-Api-Key header leaked across cross-host redirect: %q", got)
	}

	// 3. Same-host redirect preserves Authorization and static headers.
	resSame, err := c.Fetch(context.Background(), FetchRequest{URL: allowedASrv.URL + "/to-same"})
	if err != nil {
		t.Fatalf("same-host redirect failed: %v", err)
	}
	if resSame.Body != "same-host-ok" {
		t.Fatalf("unexpected same-host body: %q", resSame.Body)
	}
	if got := sameHostAuth.Load(); got != "Bearer top-secret-bearer-token" {
		t.Fatalf("expected Authorization preserved on same-host redirect, got %q", got)
	}
	if got := sameHostAPIKey.Load(); got != "top-secret-static-key" {
		t.Fatalf("expected X-Api-Key preserved on same-host redirect, got %q", got)
	}

	// 4. A -> B -> A redirect chain must NOT re-attach credentials after crossing host boundary.
	if _, err := c.Fetch(context.Background(), FetchRequest{URL: allowedASrv.URL + "/to-bounce"}); err != nil {
		t.Fatalf("A->B->A redirect failed: %v", err)
	}
	if got := bounceBackAuth.Load(); got != "" {
		t.Fatalf("Authorization header re-attached on A->B->A redirect: %q", got)
	}
	if got := bounceBackKey.Load(); got != "" {
		t.Fatalf("X-Api-Key header re-attached on A->B->A redirect: %q", got)
	}

	// 5. Redirect loop hits MaxRedirects cap.
	if _, err := c.Fetch(context.Background(), FetchRequest{URL: allowedASrv.URL + "/loop"}); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("expected max redirect error, got %v", err)
	}
}

func TestRedirectHTTPSDowngradeRejected(t *testing.T) {
	t.Parallel()

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer plainSrv.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainSrv.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsSrv.Close()

	uTLS, err := url.Parse(tlsSrv.URL)
	if err != nil {
		t.Fatalf("parse tls url: %v", err)
	}
	uPlain, err := url.Parse(plainSrv.URL)
	if err != nil {
		t.Fatalf("parse plain url: %v", err)
	}
	tr, ok := tlsSrv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", tlsSrv.Client().Transport)
	}

	c, err := NewClient(Config{
		AllowedHosts:                   []string{uTLS.Host, uPlain.Host},
		TLSConfig:                      tr.TLSClientConfig,
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := c.Fetch(context.Background(), FetchRequest{URL: tlsSrv.URL + "/start"}); !errors.Is(err, ErrSchemeNotAllowed) {
		t.Fatalf("expected ErrSchemeNotAllowed on https->http downgrade, got %v", err)
	}
}

func TestETagAnd304Handling(t *testing.T) {
	t.Parallel()

	const wantETag = `"release-v1.4.0"`
	var sawMethod, sawAccept, sawIfNoneMatch string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawMethod = r.Method
		sawAccept = r.Header.Get("Accept")
		sawIfNoneMatch = r.Header.Get("If-None-Match")
		w.Header().Set("ETag", wantETag)
		if r.Header.Get("If-None-Match") == wantETag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if _, err := w.Write([]byte(`{"tag_name":"v1.4.0"}`)); err != nil {
			t.Errorf("write etag response: %v", err)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	c, err := NewClient(Config{
		AllowedHosts:                   []string{u.Host},
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	first, err := c.Fetch(context.Background(), FetchRequest{
		URL:    srv.URL + "/releases/latest",
		Accept: "application/vnd.github+json",
	})
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if sawMethod != http.MethodGet || sawAccept != "application/vnd.github+json" {
		t.Fatalf("unexpected request method=%q accept=%q", sawMethod, sawAccept)
	}
	if first.StatusCode != http.StatusOK || first.ETag != wantETag || first.Truncated || first.Body != `{"tag_name":"v1.4.0"}` {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if first.ContentType != "application/json; charset=utf-8" {
		t.Fatalf("unexpected contentType: %q", first.ContentType)
	}

	second, err := c.Fetch(context.Background(), FetchRequest{
		URL:         srv.URL + "/releases/latest",
		Accept:      "application/vnd.github+json",
		IfNoneMatch: first.ETag,
	})
	if err != nil {
		t.Fatalf("conditional fetch: %v", err)
	}
	if sawIfNoneMatch != wantETag {
		t.Fatalf("expected If-None-Match %q, got %q", wantETag, sawIfNoneMatch)
	}
	if second.StatusCode != http.StatusNotModified || second.ETag != wantETag || second.Truncated || second.Body != "" {
		t.Fatalf("unexpected 304 result: %+v", second)
	}
}

func TestBodyTruncationAndMaxBytesCap(t *testing.T) {
	t.Parallel()

	payload := strings.Repeat("A", 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if _, err := w.Write([]byte(payload)); err != nil {
			t.Errorf("write payload: %v", err)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	c, err := NewClient(Config{
		AllowedHosts:                   []string{u.Host},
		MaxBytes:                       256,
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Default uses Config.MaxBytes (256).
	res1, err := c.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/big"})
	if err != nil {
		t.Fatalf("fetch default cap: %v", err)
	}
	if !res1.Truncated || len(res1.Body) != 256 {
		t.Fatalf("expected truncated=true len=256, got truncated=%v len=%d", res1.Truncated, len(res1.Body))
	}

	// Smaller per-request maxBytes narrows cap further.
	res2, err := c.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/big", MaxBytes: 64})
	if err != nil {
		t.Fatalf("fetch narrow cap: %v", err)
	}
	if !res2.Truncated || len(res2.Body) != 64 {
		t.Fatalf("expected truncated=true len=64, got truncated=%v len=%d", res2.Truncated, len(res2.Body))
	}

	// Larger per-request maxBytes cannot exceed Config.MaxBytes (256).
	res3, err := c.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/big", MaxBytes: 4096})
	if err != nil {
		t.Fatalf("fetch oversized override: %v", err)
	}
	if !res3.Truncated || len(res3.Body) != 256 {
		t.Fatalf("expected cap at Config.MaxBytes=256, got truncated=%v len=%d", res3.Truncated, len(res3.Body))
	}

	// Exact boundary does not set truncated.
	cExact, err := NewClient(Config{
		AllowedHosts:                   []string{u.Host},
		MaxBytes:                       1024,
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewClient exact: %v", err)
	}
	resExact, err := cExact.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/big"})
	if err != nil {
		t.Fatalf("fetch exact boundary: %v", err)
	}
	if resExact.Truncated || len(resExact.Body) != 1024 {
		t.Fatalf("expected truncated=false len=1024, got truncated=%v len=%d", resExact.Truncated, len(resExact.Body))
	}
}

func TestSecretRedactionInErrors(t *testing.T) {
	t.Parallel()

	const (
		bearerSecret = "ghp_superSecretBearer987654"
		headerSecret = "sk_live_staticHeaderSecret4321"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect to an unlisted host with a path/query echoing both secrets.
		target := fmt.Sprintf("https://unlisted.example.com/leak?tok=%s&key=%s", bearerSecret, headerSecret)
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	c, err := NewClient(Config{
		AllowedHosts:                   []string{u.Host},
		BearerToken:                    bearerSecret,
		Headers:                        map[string]string{"X-Api-Key": headerSecret},
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, fetchErr := c.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/trigger"})
	if fetchErr == nil {
		t.Fatal("expected redirect error, got nil")
	}
	if !errors.Is(fetchErr, ErrHostNotAllowed) {
		t.Fatalf("expected ErrHostNotAllowed preserved after redaction, got %v", fetchErr)
	}
	msg := fetchErr.Error()
	if strings.Contains(msg, bearerSecret) {
		t.Fatalf("BearerToken leaked in error message: %s", msg)
	}
	if strings.Contains(msg, headerSecret) {
		t.Fatalf("static header secret leaked in error message: %s", msg)
	}
	if !strings.Contains(msg, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in sanitized error, got: %s", msg)
	}
}

func TestToolkitBindingsAndConcurrentSafety(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("If-None-Match") == `"cached"` {
			w.Header().Set("ETag", `"cached"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"etag-1"`)
		if _, err := fmt.Fprintf(w, `{"path":%q,"ok":true}`, r.URL.Path); err != nil {
			t.Errorf("write concurrent response: %v", err)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	tk, err := NewToolkit(Config{
		AllowedHosts:                   []string{u.Host},
		MaxBytes:                       128,
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	bindings := tk.Bindings()
	if len(bindings) != 1 || bindings[0].Definition.Name != ToolNameFetch {
		t.Fatalf("unexpected bindings: %+v", bindings)
	}
	binding := bindings[0]

	// Invalid JSON arguments fail cleanly.
	if _, err := binding.Execute(context.Background(), json.RawMessage(`{bad`)); err == nil {
		t.Fatal("expected decode error for malformed JSON args")
	}

	const workers = 24
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				args, marshalErr := json.Marshal(FetchRequest{
					URL:    fmt.Sprintf("%s/item/%d", srv.URL, idx),
					Accept: "application/json",
				})
				if marshalErr != nil {
					errCh <- fmt.Errorf("worker %d marshal: %w", idx, marshalErr)
					return
				}
				raw, execErr := binding.Execute(context.Background(), args)
				if execErr != nil {
					errCh <- fmt.Errorf("worker %d: %w", idx, execErr)
					return
				}
				var got FetchResult
				if unmErr := json.Unmarshal([]byte(raw), &got); unmErr != nil {
					errCh <- fmt.Errorf("worker %d unmarshal: %w", idx, unmErr)
					return
				}
				if got.StatusCode != http.StatusOK || got.ETag != `"etag-1"` || got.Truncated {
					errCh <- fmt.Errorf("worker %d unexpected result: %+v", idx, got)
				}
			case 1:
				args, marshalErr := json.Marshal(FetchRequest{
					URL:         fmt.Sprintf("%s/item/%d", srv.URL, idx),
					IfNoneMatch: `"cached"`,
				})
				if marshalErr != nil {
					errCh <- fmt.Errorf("worker %d 304 marshal: %w", idx, marshalErr)
					return
				}
				raw, execErr := binding.Execute(context.Background(), args)
				if execErr != nil {
					errCh <- fmt.Errorf("worker %d 304: %w", idx, execErr)
					return
				}
				var got FetchResult
				if unmErr := json.Unmarshal([]byte(raw), &got); unmErr != nil {
					errCh <- fmt.Errorf("worker %d 304 unmarshal: %w", idx, unmErr)
					return
				}
				if got.StatusCode != http.StatusNotModified || got.Body != "" {
					errCh <- fmt.Errorf("worker %d unexpected 304 result: %+v", idx, got)
				}
			case 2:
				args, marshalErr := json.Marshal(FetchRequest{
					URL: "https://unlisted.example.com/nope",
				})
				if marshalErr != nil {
					errCh <- fmt.Errorf("worker %d unlisted marshal: %w", idx, marshalErr)
					return
				}
				if _, execErr := binding.Execute(context.Background(), args); !errors.Is(execErr, ErrHostNotAllowed) {
					errCh <- fmt.Errorf("worker %d expected ErrHostNotAllowed, got %w", idx, execErr)
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	for e := range errCh {
		t.Fatal(e)
	}
}
