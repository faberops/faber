package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/store"
)

func openTestUpgradeStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), store.Config{
		Driver:     store.DriverSQLite,
		SQLitePath: filepath.Join(t.TempDir(), "ds-cache.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})
	return st
}

func mustWrite(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write mock response: %v", err)
	}
}

func mustEncodeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode mock json: %v", err)
	}
}

func TestSafeFetcherETag304AndSecurityGuards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestUpgradeStore(t)

	// 1. ETag 304 Not Modified caching.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"v1-etag"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1-etag"`)
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `["v1.8.0","v1.9.1"]`)
	}))
	defer srv.Close()

	srvHost := mustURLHost(t, srv.URL)
	client, err := NewTalosFactoryClient(srv.URL, HTTPConfig{
		AllowedHosts:                   []string{srvHost},
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewTalosFactoryClient: %v", err)
	}

	first, err := client.ListReleases(ctx, PackageQuery{})
	if err != nil || len(first) != 2 || first[1].Version != "v1.9.1" {
		t.Fatalf("first ListReleases = (%+v, %v)", first, err)
	}
	second, err := client.ListReleases(ctx, PackageQuery{})
	if err != nil || len(second) != 2 || second[1].Version != "v1.9.1" {
		t.Fatalf("second ListReleases (304 cache hit) = (%+v, %v)", second, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 conditional requests (200 + 304), got %d", hits.Load())
	}

	// 2. SSRF blocks loopback when AllowPrivateNetworksForTesting is false.
	ssrfFetcher, err := NewSafeFetcher(HTTPConfig{
		AllowedHosts:           []string{srvHost},
		UsePlainHTTPForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewSafeFetcher ssrf: %v", err)
	}
	if _, _, err := ssrfFetcher.FetchCached(ctx, "k", srv.URL+"/versions", "application/json"); !errors.Is(err, ErrPrivateNetworkBlocked) {
		t.Fatalf("expected ErrPrivateNetworkBlocked, got %v", err)
	}

	// 3. Redirect to disallowed host is refused.
	disallowedTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mustWrite(t, w, `secret`)
	}))
	defer disallowedTarget.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, disallowedTarget.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()
	redirHost := mustURLHost(t, redirector.URL)

	redirFetcher, err := NewSafeFetcher(HTTPConfig{
		AllowedHosts:                   []string{redirHost},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewSafeFetcher redirect: %v", err)
	}
	if _, _, err := redirFetcher.FetchCached(ctx, "", redirector.URL+"/start", ""); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("expected ErrHostNotAllowed on disallowed redirect, got %v", err)
	}

	// 4. Cross-origin redirect to an allowed second host strips Authorization header.
	var receivedAuth string
	secondHostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		mustWrite(t, w, `ok`)
	}))
	defer secondHostSrv.Close()
	secondHost := mustURLHost(t, secondHostSrv.URL)

	crossOriginOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secondHostSrv.URL+"/final", http.StatusFound)
	}))
	defer crossOriginOrigin.Close()
	originHost := mustURLHost(t, crossOriginOrigin.URL)

	crossFetcher, err := NewSafeFetcher(HTTPConfig{
		AllowedHosts:                   []string{originHost, secondHost},
		Token:                          "super-secret-token",
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewSafeFetcher cross-origin: %v", err)
	}
	body, _, err := crossFetcher.FetchCached(ctx, "", crossOriginOrigin.URL+"/start", "")
	if err != nil || string(body) != "ok" {
		t.Fatalf("cross-origin allowed redirect failed: body=%q err=%v", string(body), err)
	}
	if receivedAuth != "" {
		t.Fatalf("expected Authorization header stripped on cross-origin redirect, got %q", receivedAuth)
	}

	// 5. HTTPS to HTTP downgrade redirect is refused.
	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secondHostSrv.URL+"/downgrade", http.StatusFound)
	}))
	defer tlsOrigin.Close()
	tlsHost := mustURLHost(t, tlsOrigin.URL)
	tlsTransport, ok := tlsOrigin.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport on httptest TLS client, got %T", tlsOrigin.Client().Transport)
	}

	downgradeFetcher, err := NewSafeFetcher(HTTPConfig{
		AllowedHosts:                   []string{tlsHost, secondHost},
		TLSConfig:                      tlsTransport.TLSClientConfig,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewSafeFetcher downgrade: %v", err)
	}
	if _, _, err := downgradeFetcher.FetchCached(ctx, "", tlsOrigin.URL+"/start", ""); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("expected ErrHostNotAllowed on HTTPS->HTTP downgrade, got %v", err)
	}
}

func TestGitHubHelmGrafanaAndOCIDatasources(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestUpgradeStore(t)
	pubTime := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

	// GitHub mock (releases, tags, compare).
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/example/app/releases"):
			mustEncodeJSON(t, w, []map[string]any{
				{"tag_name": "v2.1.0", "name": "Release 2.1.0", "body": "Added feature", "published_at": pubTime.Format(time.RFC3339), "html_url": "https://github.com/example/app/releases/tag/v2.1.0"},
				{"tag_name": "v2.2.0-draft", "draft": true},
			})
		case strings.HasPrefix(r.URL.Path, "/repos/example/app/tags"):
			mustEncodeJSON(t, w, []map[string]any{
				{"name": "v2.1.0", "commit": map[string]any{"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			})
		case strings.HasPrefix(r.URL.Path, "/repos/example/app/compare/v2.0.0...v2.1.0"):
			mustEncodeJSON(t, w, map[string]any{
				"ahead_by":      2,
				"total_commits": 2,
				"commits": []map[string]any{
					{"sha": "deadbeef1234", "commit": map[string]any{"message": "feat: rename APP_PORT env var"}},
				},
				"files": []map[string]any{
					{"filename": "config/env.go", "status": "modified", "patch": "-APP_PORT\n+APP_LISTEN_PORT"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()
	ghHost := mustURLHost(t, ghSrv.URL)

	ghRel, err := NewGitHubReleasesClient(ghSrv.URL, HTTPConfig{
		AllowedHosts:                   []string{ghHost},
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewGitHubReleasesClient: %v", err)
	}
	rels, err := ghRel.ListReleases(ctx, PackageQuery{PackageName: "example/app"})
	if err != nil || len(rels) != 1 || rels[0].Version != "v2.1.0" || rels[0].PublishedAt == nil {
		t.Fatalf("GitHub releases = (%+v, %v)", rels, err)
	}

	ghTags, err := NewGitHubTagsClient(ghSrv.URL, HTTPConfig{
		AllowedHosts:                   []string{ghHost},
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewGitHubTagsClient: %v", err)
	}
	tags, err := ghTags.ListReleases(ctx, PackageQuery{PackageName: "example/app"})
	if err != nil || len(tags) != 1 || tags[0].Digest != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("GitHub tags = (%+v, %v)", tags, err)
	}

	cmpRes, err := ghRel.Compare(ctx, "example", "app", "v2.0.0", "v2.1.0")
	if err != nil || cmpRes.AheadBy != 2 || len(cmpRes.Files) != 1 || cmpRes.HeadSHA != "deadbeef1234" {
		t.Fatalf("GitHub compare = (%+v, %v)", cmpRes, err)
	}

	// Helm index.yaml mock.
	helmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/charts/index.yaml" {
			http.NotFound(w, r)
			return
		}
		mustWrite(t, w, `apiVersion: v1
entries:
  demo-chart:
    - version: 1.4.0
      appVersion: 2.1.0
      digest: deadbeef
      created: "2026-12-01T08:00:00Z"
      sources:
        - https://github.com/example/app
    - version: 1.3.0
      deprecated: true
`)
	}))
	defer helmSrv.Close()
	helmHost := mustURLHost(t, helmSrv.URL)

	helmClient, err := NewHelmIndexClient(HTTPConfig{
		AllowedHosts:                   []string{helmHost},
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewHelmIndexClient: %v", err)
	}
	helmRels, err := helmClient.ListReleases(ctx, PackageQuery{
		PackageName: "demo-chart",
		RegistryURL: helmSrv.URL + "/charts",
	})
	if err != nil || len(helmRels) != 1 || helmRels[0].Version != "1.4.0" || helmRels[0].SourceURL != "https://github.com/example/app" {
		t.Fatalf("Helm releases = (%+v, %v)", helmRels, err)
	}

	// Grafana dashboards mock.
	grafSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dashboards/1860/revisions" {
			http.NotFound(w, r)
			return
		}
		mustWrite(t, w, `{"items":[{"revision":37,"createdAt":"2026-11-01T00:00:00Z"},{"revision":38,"createdAt":"2026-12-01T00:00:00Z"}]}`)
	}))
	defer grafSrv.Close()
	grafClient, err := NewGrafanaDashboardsClient(grafSrv.URL, HTTPConfig{
		AllowedHosts:                   []string{mustURLHost(t, grafSrv.URL)},
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewGrafanaDashboardsClient: %v", err)
	}
	grafRels, err := grafClient.ListReleases(ctx, PackageQuery{PackageName: "1860"})
	if err != nil || len(grafRels) != 2 || grafRels[1].Version != "38" {
		t.Fatalf("Grafana releases = (%+v, %v)", grafRels, err)
	}

	// OCI mock (tags + multi-arch index + image config blob).
	cfgDigest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	amd64Digest := "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	ociSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/app/tags/list":
			mustWrite(t, w, `{"name":"org/app","tags":["v1.0.0","v1.1.0"]}`)
		case "/v2/org/app/manifests/v1.1.0":
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
			mustWrite(t, w, `{
				"mediaType":"application/vnd.oci.image.index.v1+json",
				"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"`+amd64Digest+`","platform":{"os":"linux","architecture":"amd64"}}]
			}`)
		case "/v2/org/app/manifests/" + amd64Digest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			mustWrite(t, w, `{
				"mediaType":"application/vnd.oci.image.manifest.v1+json",
				"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"`+cfgDigest+`","size":128}
			}`)
		case "/v2/org/app/blobs/" + cfgDigest:
			mustWrite(t, w, `{
				"created":"2026-12-01T10:00:00Z",
				"config":{
					"Env":["PATH=/usr/bin","APP_PORT=8080"],
					"Cmd":["--serve"],
					"Entrypoint":["/bin/app"],
					"ExposedPorts":{"8080/tcp":{}},
					"User":"65532",
					"Volumes":{"/data":{}},
					"Labels":{"org.opencontainers.image.source":"https://github.com/example/app"}
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ociSrv.Close()
	ociHost := mustURLHost(t, ociSrv.URL)

	rawOCI, err := ocitool.NewClient(ocitool.Config{
		AllowedRegistries:              []string{ociHost},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("ocitool.NewClient: %v", err)
	}
	ociDS, err := NewOCIClient(rawOCI)
	if err != nil {
		t.Fatalf("NewOCIClient: %v", err)
	}
	ociRels, err := ociDS.ListReleases(ctx, PackageQuery{PackageName: ociHost + "/org/app"})
	if err != nil || len(ociRels) != 2 {
		t.Fatalf("OCI ListReleases = (%+v, %v)", ociRels, err)
	}
	cfgRes, err := ociDS.FetchImageConfig(ctx, ociHost+"/org/app:v1.1.0")
	if err != nil {
		t.Fatalf("FetchImageConfig: %v", err)
	}
	if cfgRes.SourceURL != "https://github.com/example/app" || cfgRes.User != "65532" || len(cfgRes.ExposedPorts) != 1 || cfgRes.ExposedPorts[0] != "8080/tcp" {
		t.Fatalf("unexpected ImageConfigResult: %+v", cfgRes)
	}
}

func mustURLHost(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	return u.Host
}

func TestGitHubReleasesResponseTooLargeFallbackAndPyPIClient(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestUpgradeStore(t)
	pubTime := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	// 1. Test per_page=25 default, per_page=10 retry, and /releases/latest + tags?per_page=30 fallback.
	var seenQueries []string
	oversized := `[{"tag_name":"v1.0.0","body":"` + strings.Repeat("A", 4096) + `"}]`

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/heavy/retry10/releases":
			if r.URL.Query().Get("per_page") == "25" {
				mustWrite(t, w, oversized)
				return
			}
			mustEncodeJSON(t, w, []map[string]any{
				{"tag_name": "v4.45.1", "name": "v4.45.1", "published_at": pubTime.Format(time.RFC3339), "html_url": "https://github.com/heavy/retry10/releases/tag/v4.45.1"},
			})
		case "/repos/heavy/latest/releases":
			// Both per_page=25 and per_page=10 exceed MaxResponseBytes.
			mustWrite(t, w, oversized)
		case "/repos/heavy/latest/releases/latest":
			mustEncodeJSON(t, w, map[string]any{
				"tag_name":     "v4.46.0",
				"name":         "Release 4.46.0",
				"body":         "Compact release notes",
				"published_at": pubTime.Format(time.RFC3339),
				"html_url":     "https://github.com/heavy/latest/releases/tag/v4.46.0",
			})
		case "/repos/heavy/latest/tags":
			mustEncodeJSON(t, w, []map[string]any{
				{"name": "v4.46.0", "commit": map[string]any{"sha": "1111111111111111111111111111111111111111"}},
				{"name": "v4.45.9", "commit": map[string]any{"sha": "2222222222222222222222222222222222222222"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	ghCli, err := NewGitHubReleasesClient(ghSrv.URL, HTTPConfig{
		AllowedHosts:                   []string{mustURLHost(t, ghSrv.URL)},
		MaxResponseBytes:               1024, // force ErrResponseTooLarge on 4 KiB payloads
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewGitHubReleasesClient: %v", err)
	}

	rels10, err := ghCli.ListReleases(ctx, PackageQuery{PackageName: "heavy/retry10"})
	if err != nil || len(rels10) != 1 || rels10[0].Version != "v4.45.1" {
		t.Fatalf("retry per_page=10 failed: rels=%+v err=%v", rels10, err)
	}

	relsLatest, err := ghCli.ListReleases(ctx, PackageQuery{PackageName: "heavy/latest"})
	if err != nil || len(relsLatest) != 2 || relsLatest[0].Version != "v4.46.0" || relsLatest[0].PublishedAt == nil || relsLatest[1].Version != "v4.45.9" {
		t.Fatalf("fallback /releases/latest + tags failed: rels=%+v err=%v", relsLatest, err)
	}

	wantOrder := []string{
		"/repos/heavy/retry10/releases?per_page=25",
		"/repos/heavy/retry10/releases?per_page=10",
		"/repos/heavy/latest/releases?per_page=25",
		"/repos/heavy/latest/releases?per_page=10",
		"/repos/heavy/latest/releases/latest",
		"/repos/heavy/latest/tags?per_page=30",
	}
	if len(seenQueries) != len(wantOrder) {
		t.Fatalf("unexpected GitHub fallback request sequence:\ngot:  %v\nwant: %v", seenQueries, wantOrder)
	}
	for i := range wantOrder {
		if seenQueries[i] != wantOrder[i] {
			t.Fatalf("request[%d] = %q, want %q (all=%v)", i, seenQueries[i], wantOrder[i], seenQueries)
		}
	}

	// 2. Test lightweight read-only PyPI client (ETag caching + yanked filtering).
	var pypiHits atomic.Int32
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pypiHits.Add(1)
		if r.URL.Path != "/pypi/requests/json" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("If-None-Match") == `"pypi-etag"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"pypi-etag"`)
		w.Header().Set("Content-Type", "application/json")
		mustWrite(t, w, `{
			"info": {
				"version": "2.32.3",
				"project_urls": {"Source": "https://github.com/psf/requests"}
			},
			"releases": {
				"2.32.2": [{"upload_time_iso_8601": "2026-11-01T10:00:00Z", "yanked": false}],
				"2.32.3": [{"upload_time_iso_8601": "2026-12-01T10:00:00Z", "yanked": false}],
				"2.32.4": [{"upload_time_iso_8601": "2026-12-02T10:00:00Z", "yanked": true}]
			}
		}`)
	}))
	defer pypiSrv.Close()

	pypiCli, err := NewPyPIClient(pypiSrv.URL, HTTPConfig{
		AllowedHosts:                   []string{mustURLHost(t, pypiSrv.URL)},
		Cache:                          st,
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewPyPIClient: %v", err)
	}
	pypiRels, err := pypiCli.ListReleases(ctx, PackageQuery{PackageName: "requests"})
	if err != nil || len(pypiRels) != 2 || pypiRels[1].Version != "2.32.3" || pypiRels[1].SourceURL != "https://github.com/psf/requests" || pypiRels[1].PublishedAt == nil {
		t.Fatalf("PyPI ListReleases = (%+v, %v)", pypiRels, err)
	}
	pypiRels2, err := pypiCli.ListReleases(ctx, PackageQuery{PackageName: "requests"})
	if err != nil || len(pypiRels2) != 2 || pypiHits.Load() != 2 {
		t.Fatalf("PyPI ETag 304 cache hit failed: rels=%+v err=%v hits=%d", pypiRels2, err, pypiHits.Load())
	}
}
