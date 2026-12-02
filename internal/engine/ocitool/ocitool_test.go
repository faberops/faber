package ocitool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestIsBlockedIP(t *testing.T) {
	t.Parallel()

	blocked := []string{
		"0.0.0.0",
		"127.0.0.1",
		"127.255.255.254",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.10",
		"100.64.0.1",
		"100.127.255.254",
		"169.254.169.254",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"fe80::1",
		"ff02::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.5",
		"::ffff:100.64.0.1",
		"64:ff9b::10.0.0.1",
	}
	for _, raw := range blocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse blocked test IP %q: %v", raw, err)
		}
		if !isBlockedIP(addr) {
			t.Errorf("expected IP %s to be blocked by SSRF guard", raw)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"140.82.121.34",
		"199.232.68.133",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}
	for _, raw := range allowed {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse allowed test IP %q: %v", raw, err)
		}
		if isBlockedIP(addr) {
			t.Errorf("expected public IP %s to be allowed", raw)
		}
	}
}

func TestConfigAllowlistAndWildcardRejection(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"*", "*.ghcr.io", "ghcr.*", ""} {
		_, err := NewClient(Config{AllowedRegistries: []string{bad}})
		if err == nil {
			t.Fatalf("expected error for AllowedRegistries entry %q", bad)
		}
		if strings.Contains(bad, "*") && !errors.Is(err, ErrWildcardNotAllowed) {
			t.Fatalf("expected ErrWildcardNotAllowed for %q, got %v", bad, err)
		}
	}

	// Empty allowlist fails closed on every operation.
	closedClient, err := NewClient(Config{})
	if err != nil {
		t.Fatalf("NewClient empty allowlist: %v", err)
	}
	if _, err := closedClient.ListTags(context.Background(), ListTagsRequest{Repository: "ghcr.io/faberops/faber"}); !errors.Is(err, ErrRegistryNotAllowed) {
		t.Fatalf("expected ErrRegistryNotAllowed on empty allowlist, got %v", err)
	}
	if _, err := closedClient.ResolveDigest(context.Background(), ResolveDigestRequest{Reference: "ghcr.io/faberops/faber:v1.3.1"}); !errors.Is(err, ErrRegistryNotAllowed) {
		t.Fatalf("expected ErrRegistryNotAllowed on empty allowlist, got %v", err)
	}

	// Non-allowlisted registry is rejected while allowlisted host is recognized.
	client, err := NewClient(Config{AllowedRegistries: []string{"ghcr.io"}})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.ListTags(context.Background(), ListTagsRequest{Repository: "quay.io/org/app"}); !errors.Is(err, ErrRegistryNotAllowed) {
		t.Fatalf("expected ErrRegistryNotAllowed for quay.io, got %v", err)
	}
}

func TestReferenceParsingAndDockerHubNormalization(t *testing.T) {
	t.Parallel()

	reg, repo, err := parseRepository("docker.io/nginx")
	if err != nil {
		t.Fatalf("parseRepository docker.io/nginx: %v", err)
	}
	if reg != "registry-1.docker.io" || repo != "library/nginx" {
		t.Fatalf("got %s/%s, want registry-1.docker.io/library/nginx", reg, repo)
	}

	reg, repo, ref, err := parseImageReference("index.docker.io/alpine:3.20")
	if err != nil {
		t.Fatalf("parseImageReference: %v", err)
	}
	if reg != "registry-1.docker.io" || repo != "library/alpine" || ref != "3.20" {
		t.Fatalf("got %s/%s:%s", reg, repo, ref)
	}

	digest := "sha256:" + strings.Repeat("a", 64)
	reg, repo, ref, err = parseImageReference("ghcr.io/faberops/faber:v1.3.1@" + digest)
	if err != nil {
		t.Fatalf("parseImageReference with tag+digest: %v", err)
	}
	if reg != "ghcr.io" || repo != "faberops/faber" || ref != digest {
		t.Fatalf("expected digest to win over tag, got %s/%s@%s", reg, repo, ref)
	}

	for _, badRepo := range []string{"", "nginx", "https://ghcr.io/org/app", "ghcr.io/org/app:v1", "ghcr.io/org/../secret"} {
		if _, _, err := parseRepository(badRepo); !errors.Is(err, ErrInvalidReference) {
			t.Errorf("expected ErrInvalidReference for repository %q, got %v", badRepo, err)
		}
	}
	for _, badRef := range []string{"", "ghcr.io/org/app", "ghcr.io/org/app:", "ghcr.io/org/app@bad", "ghcr.io/org/app:-invalid"} {
		if _, _, _, err := parseImageReference(badRef); !errors.Is(err, ErrInvalidReference) {
			t.Errorf("expected ErrInvalidReference for reference %q, got %v", badRef, err)
		}
	}
}

func TestSSRFBlocksLoopbackByDefault(t *testing.T) {
	t.Parallel()

	var hit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	client, err := NewClient(Config{
		AllowedRegistries:              []string{host},
		UsePlainHTTPForTesting:         true,
		AllowPrivateNetworksForTesting: false, // Default SSRF guard active!
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.ListTags(context.Background(), ListTagsRequest{Repository: host + "/org/app"})
	if !errors.Is(err, ErrPrivateNetworkBlocked) {
		t.Fatalf("expected ErrPrivateNetworkBlocked, got %v", err)
	}
	if hit.Load() != 0 {
		t.Fatalf("SSRF guard allowed request to reach loopback server (%d hits)", hit.Load())
	}
}

func TestBearerAuthChallengeAndResolveDigestMultiArch(t *testing.T) {
	t.Parallel()

	const (
		expectedUser   = "pull-user"
		expectedPass   = "super-secret-password-999"
		expectedToken  = "ephemeral-bearer-token-abc"
		expectedDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	)

	var (
		mu              sync.Mutex
		tokenCalls      int
		gotTokenBasicOK bool
		gotScope        string
		headCalls       int
		getCalls        int
		blobCalls       int
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			mu.Lock()
			blobCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}

		if r.URL.Path == "/token" {
			u, p, ok := r.BasicAuth()
			mu.Lock()
			tokenCalls++
			gotTokenBasicOK = ok && u == expectedUser && p == expectedPass
			gotScope = r.URL.Query().Get("scope")
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			mustWriteTest(t, w, fmt.Sprintf(`{"token":%q}`, expectedToken))
			return
		}

		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			realm := srv.URL + "/token"
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="mock.oci",scope="repository:faberops/faber:pull"`, realm))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		if r.URL.Path == "/v2/faberops/faber/manifests/v1.3.1" {
			w.Header().Set("Content-Type", mediaTypeOCIImageIndex)
			w.Header().Set("Docker-Content-Digest", expectedDigest)
			if r.Method == http.MethodHead {
				mu.Lock()
				headCalls++
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			mu.Lock()
			getCalls++
			mu.Unlock()
			mustWriteTest(t, w, `{
				"schemaVersion": 2,
				"mediaType": "application/vnd.oci.image.index.v1+json",
				"manifests": [
					{
						"mediaType": "application/vnd.oci.image.manifest.v1+json",
						"digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						"platform": {"os": "linux", "architecture": "amd64"}
					},
					{
						"mediaType": "application/vnd.oci.image.manifest.v1+json",
						"digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
						"platform": {"os": "linux", "architecture": "arm64", "variant": "v8"}
					},
					{
						"mediaType": "application/vnd.oci.image.manifest.v1+json",
						"digest": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
						"platform": {"os": "unknown", "architecture": "unknown"}
					}
				]
			}`)
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	tk, err := NewToolkit(Config{
		AllowedRegistries: []string{host},
		Credentials: map[string]RegistryCredentials{
			host: {Username: expectedUser, Password: expectedPass},
		},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	// Exercise via runner ToolBinding JSON interface.
	bindings := tk.Bindings()
	if len(bindings) != 2 {
		t.Fatalf("expected 2 bindings, got %d", len(bindings))
	}
	var resolveBinding ToolBinding
	for _, b := range bindings {
		if b.Definition.Name == ToolNameResolveDigest {
			resolveBinding = b
		}
	}
	if resolveBinding.Execute == nil {
		t.Fatal("missing oci_resolve_digest binding")
	}

	rawOut, err := resolveBinding.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"reference":%q}`, host+"/faberops/faber:v1.3.1")))
	if err != nil {
		t.Fatalf("Execute oci_resolve_digest: %v", err)
	}

	var res ResolveDigestResult
	if err := json.Unmarshal([]byte(rawOut), &res); err != nil {
		t.Fatalf("unmarshal ResolveDigestResult: %v", err)
	}
	if res.Digest != expectedDigest {
		t.Fatalf("expected digest %s, got %s", expectedDigest, res.Digest)
	}
	if res.MediaType != mediaTypeOCIImageIndex {
		t.Fatalf("expected mediaType %s, got %s", mediaTypeOCIImageIndex, res.MediaType)
	}
	if len(res.Platforms) != 2 {
		t.Fatalf("expected 2 real platforms (excluding unknown/unknown), got %+v", res.Platforms)
	}
	if res.Platforms[0].OS != "linux" || res.Platforms[0].Architecture != "amd64" {
		t.Fatalf("unexpected first platform: %+v", res.Platforms[0])
	}
	if res.Platforms[1].Architecture != "arm64" || res.Platforms[1].Variant != "v8" {
		t.Fatalf("unexpected second platform: %+v", res.Platforms[1])
	}

	mu.Lock()
	defer mu.Unlock()
	if tokenCalls == 0 || !gotTokenBasicOK {
		t.Fatalf("expected authenticated Bearer token exchange, tokenCalls=%d basicOK=%v", tokenCalls, gotTokenBasicOK)
	}
	if gotScope != "repository:faberops/faber:pull" {
		t.Fatalf("unexpected token scope: %q", gotScope)
	}
	if headCalls != 1 || getCalls != 1 {
		t.Fatalf("expected 1 HEAD and 1 GET for image index, got head=%d get=%d", headCalls, getCalls)
	}
	if blobCalls != 0 {
		t.Fatalf("expected zero blob pulls, got %d", blobCalls)
	}
}

func TestResolveDigestSingleArchHeadOnlyAndFallbackDigest(t *testing.T) {
	t.Parallel()

	singleDigest := "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	fallbackBody := `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json"}`
	sum := sha256.Sum256([]byte(fallbackBody))
	computedDigest := "sha256:" + hex.EncodeToString(sum[:])

	var singleGets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/single/manifests/v1.0.0":
			if r.Method == http.MethodGet {
				singleGets.Add(1)
			}
			w.Header().Set("Content-Type", mediaTypeOCIImageManifest)
			w.Header().Set("Docker-Content-Digest", singleDigest)
			w.WriteHeader(http.StatusOK)
		case "/v2/org/nohead/manifests/v2.0.0":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", mediaTypeDockerManifestV2)
			mustWriteTest(t, w, fallbackBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	client, err := NewClient(Config{
		AllowedRegistries:              []string{host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.ResolveDigest(context.Background(), ResolveDigestRequest{Reference: host + "/org/single:v1.0.0"})
	if err != nil {
		t.Fatalf("ResolveDigest single-arch: %v", err)
	}
	if res.Digest != singleDigest || len(res.Platforms) != 0 {
		t.Fatalf("unexpected single-arch result: %+v", res)
	}
	if singleGets.Load() != 0 {
		t.Fatalf("expected HEAD-only resolution for single-arch manifest, got %d GETs", singleGets.Load())
	}

	fallbackRes, err := client.ResolveDigest(context.Background(), ResolveDigestRequest{Reference: host + "/org/nohead:v2.0.0"})
	if err != nil {
		t.Fatalf("ResolveDigest fallback: %v", err)
	}
	if fallbackRes.Digest != computedDigest || fallbackRes.MediaType != mediaTypeDockerManifestV2 {
		t.Fatalf("unexpected fallback result: %+v (want digest %s)", fallbackRes, computedDigest)
	}

	if _, err := client.ResolveDigest(context.Background(), ResolveDigestRequest{Reference: host + "/org/missing:v0.0.1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestListTagsPaginationPrefixSemverAndMaxCap(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/faberops/faber/tags/list" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		last := r.URL.Query().Get("last")
		w.Header().Set("Content-Type", "application/json")
		switch last {
		case "":
			w.Header().Set("Link", `</v2/faberops/faber/tags/list?last=v1.4.0-rc.2&n=100>; rel="next"`)
			mustWriteTest(t, w, `{"name":"faberops/faber","tags":["latest","main","v1.3.0","v1.4.0-rc.1","v1.4.0-rc.2"]}`)
		case "v1.4.0-rc.2":
			w.Header().Set("Link", `</v2/faberops/faber/tags/list?last=v2.0.0&n=100>; rel="next"`)
			mustWriteTest(t, w, `{"name":"faberops/faber","tags":["v1.4.0","v1.4.1","v1.10.0","v2.0.0"]}`)
		case "v2.0.0":
			mustWriteTest(t, w, `{"name":"faberops/faber","tags":["v1.4.2","sha-deadbeef"]}`)
		default:
			mustWriteTest(t, w, `{"name":"faberops/faber","tags":[]}`)
		}
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	tk, err := NewToolkit(Config{
		AllowedRegistries:              []string{host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	// Prefix filter across all pages with limit truncation.
	res, err := tk.ListTags(context.Background(), ListTagsRequest{
		Repository: host + "/faberops/faber",
		Prefix:     "v1.4.",
		MaxTags:    3,
	})
	if err != nil {
		t.Fatalf("ListTags prefix: %v", err)
	}
	wantPrefix := []string{"v1.4.0-rc.1", "v1.4.0-rc.2", "v1.4.0"}
	if !slices.Equal(res.Tags, wantPrefix) || !res.Truncated {
		t.Fatalf("got tags=%v truncated=%v, want tags=%v truncated=true", res.Tags, res.Truncated, wantPrefix)
	}

	// Semver-only descending sort across all pages.
	svRes, err := tk.ListTags(context.Background(), ListTagsRequest{
		Repository: host + "/faberops/faber",
		SemverOnly: true,
		MaxTags:    5,
	})
	if err != nil {
		t.Fatalf("ListTags semverOnly: %v", err)
	}
	wantSemver := []string{"v2.0.0", "v1.10.0", "v1.4.2", "v1.4.1", "v1.4.0"}
	if !slices.Equal(svRes.Tags, wantSemver) || !svRes.Truncated {
		t.Fatalf("got semver tags=%v truncated=%v, want %v truncated=true", svRes.Tags, svRes.Truncated, wantSemver)
	}

	// Hard MaxTagsLimit cap (requesting 500 must cap at 200).
	manyTags := make([]string, 250)
	for i := range manyTags {
		manyTags[i] = fmt.Sprintf("v1.0.%d", i)
	}
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encoded, encodeErr := json.Marshal(tagsListPayload{Name: "org/many", Tags: manyTags})
		if encodeErr != nil {
			t.Errorf("marshal big tags: %v", encodeErr)
			return
		}
		mustWriteTest(t, w, string(encoded))
	}))
	defer bigSrv.Close()

	bigHost := mustHost(t, bigSrv.URL)
	bigClient, err := NewClient(Config{
		AllowedRegistries:              []string{bigHost},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewClient big: %v", err)
	}
	capped, err := bigClient.ListTags(context.Background(), ListTagsRequest{
		Repository: bigHost + "/org/many",
		MaxTags:    500,
	})
	if err != nil {
		t.Fatalf("ListTags capped: %v", err)
	}
	if len(capped.Tags) != MaxTagsLimit || !capped.Truncated {
		t.Fatalf("expected hard cap at %d with truncated=true, got len=%d truncated=%v", MaxTagsLimit, len(capped.Tags), capped.Truncated)
	}
}

func TestOversizedResponseCrossHostLinkAndSecretRedaction(t *testing.T) {
	t.Parallel()

	// 1. Oversized response rejected with ErrResponseTooLarge.
	bigBody := `{"name":"org/huge","tags":["` + strings.Repeat("a", 4096) + `"]}`
	oversizeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mustWriteTest(t, w, bigBody)
	}))
	defer oversizeSrv.Close()

	oversizeHost := mustHost(t, oversizeSrv.URL)
	smallCapClient, err := NewClient(Config{
		AllowedRegistries:              []string{oversizeHost},
		MaxResponseBytes:               1024,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewClient small cap: %v", err)
	}
	if _, err := smallCapClient.ListTags(context.Background(), ListTagsRequest{Repository: oversizeHost + "/org/huge"}); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}

	// 2. Cross-host pagination Link header rejected with ErrRegistryNotAllowed.
	evilLinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", `<http://evil.example.com/v2/org/app/tags/list?last=v1>; rel="next"`)
		mustWriteTest(t, w, `{"name":"org/app","tags":["v1"]}`)
	}))
	defer evilLinkSrv.Close()

	evilHost := mustHost(t, evilLinkSrv.URL)
	evilClient, err := NewClient(Config{
		AllowedRegistries:              []string{evilHost},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewClient evilLink: %v", err)
	}
	if _, err := evilClient.ListTags(context.Background(), ListTagsRequest{Repository: evilHost + "/org/app"}); !errors.Is(err, ErrRegistryNotAllowed) {
		t.Fatalf("expected ErrRegistryNotAllowed for cross-host Link, got %v", err)
	}

	// 3. Disallowed http:// Bearer realm rejected when UsePlainHTTPForTesting is false (HTTPS registry).
	const secretToken = "top-secret-static-bearer-999"
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="http://169.254.169.254/latest/meta-data/",service="evil"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer tlsSrv.Close()

	tlsHost := mustHost(t, tlsSrv.URL)
	tr, ok := tlsSrv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("expected *http.Transport from httptest TLS client")
	}
	tlsClient, err := NewClient(Config{
		AllowedRegistries: []string{tlsHost},
		Credentials: map[string]RegistryCredentials{
			tlsHost: {BearerToken: secretToken},
		},
		TLSConfig:                      tr.TLSClientConfig,
		AllowPrivateNetworksForTesting: true,  // allow connecting to local tlsSrv
		UsePlainHTTPForTesting:         false, // disallow http:// Bearer realm
	})
	if err != nil {
		t.Fatalf("NewClient TLS: %v", err)
	}
	_, realmErr := tlsClient.ListTags(context.Background(), ListTagsRequest{Repository: tlsHost + "/org/app"})
	if realmErr == nil {
		t.Fatal("expected error for disallowed http:// Bearer realm")
	}
	if strings.Contains(realmErr.Error(), secretToken) {
		t.Fatalf("error leaked static bearer token: %v", realmErr)
	}

	// 4. Direct HTTPS Bearer realm pointing at cloud metadata IP is blocked by SSRF dialer.
	prodClient, err := NewClient(Config{
		AllowedRegistries: []string{"ghcr.io"},
	})
	if err != nil {
		t.Fatalf("NewClient prod: %v", err)
	}
	_, ssrfRealmErr := prodClient.exchangeBearerToken(context.Background(), authChallenge{
		scheme: "bearer",
		params: map[string]string{
			"realm":   "https://169.254.169.254/latest/meta-data/",
			"service": "metadata",
		},
	}, RegistryCredentials{})
	if !errors.Is(ssrfRealmErr, ErrPrivateNetworkBlocked) {
		t.Fatalf("expected ErrPrivateNetworkBlocked for metadata Bearer realm, got %v", ssrfRealmErr)
	}
}

func TestConcurrentAccessTokenFlowRaceFree(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			mustWriteTest(t, w, `{"access_token":"anon-access-token"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer anon-access-token" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="mock",scope="repository:org/app:pull"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v2/org/app/tags/list" {
			w.Header().Set("Content-Type", "application/json")
			mustWriteTest(t, w, `{"name":"org/app","tags":["v1.0.0","v1.1.0"]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	tk, err := NewToolkit(Config{
		AllowedRegistries:              []string{host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	var listBinding ToolBinding
	for _, b := range tk.Bindings() {
		if b.Definition.Name == ToolNameListTags {
			listBinding = b
		}
	}

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, callErr := listBinding.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"repository":%q}`, host+"/org/app")))
			if callErr != nil {
				t.Errorf("concurrent ListTags failed: %v", callErr)
				return
			}
			var res ListTagsResult
			if unmarshalErr := json.Unmarshal([]byte(raw), &res); unmarshalErr != nil {
				t.Errorf("unmarshal ListTagsResult: %v", unmarshalErr)
				return
			}
			if len(res.Tags) != 2 {
				t.Errorf("expected 2 tags, got %v", res.Tags)
			}
		}()
	}
	wg.Wait()
}

func mustHost(t *testing.T, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse server URL %q: %v", rawURL, err)
	}
	return parsed.Host
}

func mustWriteTest(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write mock response: %v", err)
	}
}

func TestFetchImageConfigMultiArchAndAllowlist(t *testing.T) {
	t.Parallel()

	armDigest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	cfgDigest := "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/svc/manifests/v2.0.0":
			w.Header().Set("Content-Type", mediaTypeOCIImageIndex)
			w.Header().Set("Docker-Content-Digest", "sha256:3333333333333333333333333333333333333333333333333333333333333333")
			mustWriteTest(t, w, `{
				"mediaType":"application/vnd.oci.image.index.v1+json",
				"annotations":{"org.opencontainers.image.source":"https://github.com/org/svc"},
				"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"`+armDigest+`","platform":{"os":"linux","architecture":"arm64"}}]
			}`)
		case "/v2/org/svc/manifests/" + armDigest:
			w.Header().Set("Content-Type", mediaTypeOCIImageManifest)
			mustWriteTest(t, w, `{
				"mediaType":"application/vnd.oci.image.manifest.v1+json",
				"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"`+cfgDigest+`","size":100}
			}`)
		case "/v2/org/svc/blobs/" + cfgDigest:
			mustWriteTest(t, w, `{
				"created":"2026-12-01T12:00:00Z",
				"config":{
					"Env":["MODE=prod"],
					"Cmd":["serve"],
					"Entrypoint":["/usr/local/bin/svc"],
					"ExposedPorts":{"8080/tcp":{}},
					"User":"65532",
					"Volumes":{"/var/lib/svc":{}}
				}
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	cl, err := NewClient(Config{
		AllowedRegistries:              []string{host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	got, err := cl.FetchImageConfig(context.Background(), FetchImageConfigRequest{
		Reference:    host + "/org/svc:v2.0.0",
		OS:           "linux",
		Architecture: "arm64",
	})
	if err != nil {
		t.Fatalf("FetchImageConfig: %v", err)
	}
	if got.SourceURL != "https://github.com/org/svc" || got.User != "65532" || len(got.Env) != 1 || got.Env[0] != "MODE=prod" {
		t.Fatalf("unexpected ImageConfigResult: %+v", got)
	}
	if _, err := cl.FetchImageConfig(context.Background(), FetchImageConfigRequest{Reference: "unlisted.example.com/org/svc:v1"}); !errors.Is(err, ErrRegistryNotAllowed) {
		t.Fatalf("expected ErrRegistryNotAllowed, got %v", err)
	}
}
