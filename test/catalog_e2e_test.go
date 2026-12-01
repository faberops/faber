package test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/cli"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

type e2eMockOCIRegistry struct {
	mu           sync.RWMutex
	blobs        map[string][]byte
	manifests    map[string][]byte
	expectedUser string
	expectedPass string
	issuedToken  string
	uploadSeq    atomic.Int64
	server       *httptest.Server
}

func newE2EMockOCIRegistry(t *testing.T, user, pass string) *e2eMockOCIRegistry {
	t.Helper()
	m := &e2eMockOCIRegistry{
		blobs:        make(map[string][]byte),
		manifests:    make(map[string][]byte),
		expectedUser: user,
		expectedPass: pass,
		issuedToken:  "e2e-mock-oci-jwt-token",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.server.Close)
	return m
}

func (m *e2eMockOCIRegistry) host(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(m.server.URL)
	if err != nil {
		t.Fatalf("parse mock OCI registry URL: %v", err)
	}
	return u.Host
}

func sha256DigestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (m *e2eMockOCIRegistry) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		user, pass, ok := r.BasicAuth()
		if !ok || user != m.expectedUser || pass != m.expectedPass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"token": m.issuedToken}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	if r.Header.Get("Authorization") != "Bearer "+m.issuedToken {
		w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="e2e-oci",scope="repository:*:pull,push"`, m.server.URL))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	if !strings.HasPrefix(r.URL.Path, "/v2/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v2/")

	// Initiate blob upload: POST /v2/<repo>/blobs/uploads/
	if r.Method == http.MethodPost && strings.HasSuffix(rest, "/blobs/uploads/") {
		repo := strings.TrimSuffix(rest, "/blobs/uploads/")
		uploadID := fmt.Sprintf("upload-%d", m.uploadSeq.Add(1))
		w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%s", repo, uploadID))
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// Complete blob upload: PUT /v2/<repo>/blobs/uploads/<id>?digest=sha256:...
	if r.Method == http.MethodPut && strings.Contains(rest, "/blobs/uploads/") {
		digest := r.URL.Query().Get("digest")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if sha256DigestHex(body) != digest {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.blobs[digest] = body
		m.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)
		return
	}

	// Blob HEAD / GET: /v2/<repo>/blobs/<digest>
	if idx := strings.Index(rest, "/blobs/"); idx >= 0 {
		digest := rest[idx+len("/blobs/"):]
		m.mu.RLock()
		data, ok := m.blobs[digest]
		m.mu.RUnlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(data); err != nil {
			return
		}
		return
	}

	// Manifest PUT / GET: /v2/<repo>/manifests/<ref>
	if idx := strings.Index(rest, "/manifests/"); idx >= 0 {
		repo := rest[:idx]
		ref := rest[idx+len("/manifests/"):]
		key := repo + ":" + ref
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			digest := sha256DigestHex(body)
			m.mu.Lock()
			m.manifests[key] = body
			m.manifests[repo+":"+digest] = body
			m.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
			return
		case http.MethodGet:
			m.mu.RLock()
			body, ok := m.manifests[key]
			m.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", catalog.MediaTypeOCIManifest)
			w.Header().Set("Docker-Content-Digest", sha256DigestHex(body))
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(body); err != nil {
				return
			}
			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

func runCatalogCLICmd(t *testing.T, ctx context.Context, args []string, token string, ociOpts *catalog.OCIOptions) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := cli.Run(ctx, args, cli.Options{
		Stdout:         &stdout,
		Stderr:         &stderr,
		CatalogOCIOpts: ociOpts,
		EnvLookup: func(key string) (string, bool) {
			if key == "FABER_CATALOG_TOKEN" && token != "" {
				return token, true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("faberctl %s failed: %v\nstdout:\n%s\nstderr:\n%s",
			strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String(), stderr.String()
}

func httpJSONRequest(t *testing.T, client *http.Client, method, endpoint string, headers map[string]string, body string, out any) int {
	t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, endpoint, bodyReader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, endpoint, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, endpoint, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Errorf("close response body for %s %s: %v", method, endpoint, closeErr)
		}
	}()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, endpoint, err)
	}
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("unmarshal response from %s %s: %v\nbody: %s", method, endpoint, err, string(raw))
		}
	}
	return resp.StatusCode
}

func TestCatalogFullLifecycleE2E(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	regUser := "catalog-publisher"
	regPass := "catalog-e2e-secret"
	regToken := regUser + ":" + regPass
	reg := newE2EMockOCIRegistry(t, regUser, regPass)

	ociOpts := &catalog.OCIOptions{
		AllowLoopback:  true,
		AllowPlainHTTP: true,
	}

	// 1. faberctl catalog init -> validate -> test -> build -> publish (v1.0.0).
	repoDir := filepath.Join(t.TempDir(), "acme-catalog")
	initOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "init", repoDir, "--name", "acme-catalog"}, regToken, ociOpts)
	if !strings.Contains(initOut, "acme-catalog") {
		t.Fatalf("unexpected catalog init output:\n%s", initOut)
	}

	// Set initial release version to 1.0.0 so the later upgrade cleanly advances 1.0.0 -> 1.1.0.
	packYAMLPath := filepath.Join(repoDir, "recipes", "sample-health-watch", "pack.yaml")
	rawPack, err := os.ReadFile(packYAMLPath)
	if err != nil {
		t.Fatalf("read scaffolded pack.yaml: %v", err)
	}
	v100Pack := strings.Replace(string(rawPack), "version: 0.1.0", "version: 1.0.0", 1)
	if err := os.WriteFile(packYAMLPath, []byte(v100Pack), 0o600); err != nil {
		t.Fatalf("write v1.0.0 pack.yaml: %v", err)
	}

	valOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "validate", repoDir}, regToken, ociOpts)
	if !strings.Contains(valOut, "is valid") {
		t.Fatalf("unexpected catalog validate output:\n%s", valOut)
	}

	testOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "test", repoDir}, regToken, ociOpts)
	if !strings.Contains(testOut, "sample-health-watch-healthy-noop") || !strings.Contains(testOut, "PASS") {
		t.Fatalf("expected passing catalog eval output, got:\n%s", testOut)
	}

	buildOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "build", repoDir, "--name", "acme-catalog", "--version", "1.0.0"}, regToken, ociOpts)
	if !strings.Contains(buildOut, "Built catalog index") {
		t.Fatalf("unexpected catalog build output:\n%s", buildOut)
	}

	ociRefV100 := fmt.Sprintf("oci://%s/faberops/acme-catalog:v1.0.0", reg.host(t))
	pubV100JSON, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "publish", repoDir, ociRefV100, "--json"}, regToken, ociOpts)
	var pushV100 catalog.PushResult
	if err := json.Unmarshal([]byte(pubV100JSON), &pushV100); err != nil {
		t.Fatalf("decode v1.0.0 publish JSON: %v\nraw:\n%s", err, pubV100JSON)
	}
	if pushV100.PackCount != 1 || !strings.HasPrefix(pushV100.Digest, "sha256:") {
		t.Fatalf("unexpected v1.0.0 publish result: %+v", pushV100)
	}

	// 2. CatalogManager sync against embedded + OCI registry + Prometheus metrics verification.
	promReg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(promReg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	catalogMgr, err := catalog.NewCatalogManager(catalog.ManagerOptions{
		Sources: []catalog.SourceConfig{
			{
				URL:            ociRefV100,
				Auth:           catalog.RegistryAuth{Username: regUser, Password: regPass},
				AllowLoopback:  true,
				AllowPlainHTTP: true,
			},
		},
		OCIOptions: *ociOpts,
		Metrics:    metrics,
	})
	if err != nil {
		t.Fatalf("NewCatalogManager: %v", err)
	}
	if err := catalogMgr.Sync(ctx); err != nil {
		t.Fatalf("CatalogManager.Sync: %v", err)
	}

	if got := testutil.ToFloat64(metrics.CatalogSyncTotal.WithLabelValues(catalog.EmbeddedSourceName, "ok")); got != 1 {
		t.Fatalf("faber_catalog_sync_total{source=embedded,result=ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.CatalogSyncTotal.WithLabelValues(ociRefV100, "ok")); got != 1 {
		t.Fatalf("faber_catalog_sync_total{source=%s,result=ok} = %v, want 1", ociRefV100, got)
	}
	for _, cat := range catalog.AllCategories() {
		if got := testutil.ToFloat64(metrics.CatalogPacksLoaded.WithLabelValues(string(cat))); got < 1 {
			t.Fatalf("faber_catalog_packs_loaded{category=%s} = %v, want >= 1", cat, got)
		}
	}
	// Embedded has 5 recipes + 1 OCI recipe (recipes/sample-health-watch) = at least 6.
	if got := testutil.ToFloat64(metrics.CatalogPacksLoaded.WithLabelValues(string(catalog.CategoryRecipes))); got < 6 {
		t.Fatalf("faber_catalog_packs_loaded{category=recipes} = %v, want >= 6", got)
	}

	families, err := promReg.Gather()
	if err != nil {
		t.Fatalf("gather prometheus registry: %v", err)
	}
	seenMetrics := make(map[string]bool, len(families))
	for _, fam := range families {
		seenMetrics[fam.GetName()] = true
	}
	for _, metricName := range []string{"faber_catalog_sync_total", "faber_catalog_packs_loaded"} {
		if !seenMetrics[metricName] {
			t.Fatalf("expected Prometheus metric %s to be gathered, got %v", metricName, seenMetrics)
		}
	}

	// 3. Live ui.Server HTTP verification (normal mode + uiReadOnly mode with X-Faber-Origin: ui).
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "catalog-e2e.db")})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	})

	normalSrv, err := ui.NewServer(ui.ServerConfig{
		Store:          st,
		CatalogManager: catalogMgr,
		CatalogSources: []string{ociRefV100},
		Metrics:        metrics,
		WebFS:          fstest.MapFS{"index.html": {Data: []byte("<!doctype html><html><body>Faber Catalog</body></html>")}},
	})
	if err != nil {
		t.Fatalf("NewServer(normal): %v", err)
	}
	normalHTTP := httptest.NewServer(normalSrv.Handler())
	t.Cleanup(normalHTTP.Close)

	roSrv, err := ui.NewServer(ui.ServerConfig{
		Store:          st,
		CatalogManager: catalogMgr,
		CatalogSources: []string{ociRefV100},
		Metrics:        metrics,
		UIReadOnly:     true,
		WebFS:          fstest.MapFS{"index.html": {Data: []byte("<!doctype html><html><body>Faber Catalog</body></html>")}},
	})
	if err != nil {
		t.Fatalf("NewServer(uiReadOnly): %v", err)
	}
	roHTTP := httptest.NewServer(roSrv.Handler())
	t.Cleanup(roHTTP.Close)

	httpClient := normalHTTP.Client()

	// 3a. GET /api/v1/whoami exposes catalogSources.
	var whoami ui.WhoAmIResponse
	if code := httpJSONRequest(t, httpClient, http.MethodGet, normalHTTP.URL+"/api/v1/whoami", nil, "", &whoami); code != http.StatusOK {
		t.Fatalf("GET /api/v1/whoami = %d, want 200", code)
	}
	if len(whoami.CatalogSources) != 1 || whoami.CatalogSources[0] != ociRefV100 {
		t.Fatalf("whoami.catalogSources = %v, want [%s]", whoami.CatalogSources, ociRefV100)
	}

	// 3b. GET /api/v1/catalog lists all 4 categories including OCI sample-health-watch.
	var listResp ui.CatalogListResponse
	if code := httpJSONRequest(t, httpClient, http.MethodGet, normalHTTP.URL+"/api/v1/catalog", nil, "", &listResp); code != http.StatusOK {
		t.Fatalf("GET /api/v1/catalog = %d, want 200", code)
	}
	if listResp.Count == 0 || len(listResp.Items) != listResp.Count {
		t.Fatalf("unexpected catalog list count=%d len=%d", listResp.Count, len(listResp.Items))
	}
	if len(listResp.Sources) != 2 {
		t.Fatalf("expected 2 catalog sources (embedded + OCI), got %d: %+v", len(listResp.Sources), listResp.Sources)
	}
	foundOCISourceDigest := false
	for _, src := range listResp.Sources {
		if src.Kind == catalog.SourceKindOCI && src.Digest == pushV100.Digest {
			foundOCISourceDigest = true
		}
	}
	if !foundOCISourceDigest {
		t.Fatalf("expected OCI source in GET /api/v1/catalog to report manifest digest %q, got %+v", pushV100.Digest, listResp.Sources)
	}
	categoriesSeen := make(map[catalog.Category]int)
	foundOCIPack := false
	for _, item := range listResp.Items {
		categoriesSeen[item.Category]++
		if item.ID == "recipes/sample-health-watch" && item.Version == "1.0.0" {
			foundOCIPack = true
		}
	}
	for _, cat := range catalog.AllCategories() {
		if categoriesSeen[cat] == 0 {
			t.Fatalf("GET /api/v1/catalog missing category %s (seen=%v)", cat, categoriesSeen)
		}
	}
	if !foundOCIPack {
		t.Fatalf("GET /api/v1/catalog missing published OCI pack recipes/sample-health-watch@1.0.0")
	}

	// 3c. GET /api/v1/catalog/{category}/{name} returns full detail and RBACDelta.
	var detail ui.CatalogPackDetailResponse
	if code := httpJSONRequest(t, httpClient, http.MethodGet, normalHTTP.URL+"/api/v1/catalog/recipes/sample-health-watch", nil, "", &detail); code != http.StatusOK {
		t.Fatalf("GET /api/v1/catalog/recipes/sample-health-watch = %d, want 200", code)
	}
	if detail.ID != "recipes/sample-health-watch" || detail.Version != "1.0.0" || !strings.HasPrefix(detail.Digest, "sha256:") {
		t.Fatalf("unexpected pack detail: id=%q version=%q digest=%q", detail.ID, detail.Version, detail.Digest)
	}
	packDigestV100 := detail.Digest
	if len(detail.RBACDelta.Read) == 0 || detail.RBACDelta.HelmRBACValues == "" {
		t.Fatalf("expected non-empty RBACDelta on pack detail, got %+v", detail.RBACDelta)
	}

	// 3d. POST /api/v1/catalog/render in normal mode.
	renderPayload := `{"category":"recipes","name":"sample-health-watch","namespace":"ops","params":{"targetNamespace":"payments","appLabel":"checkout"}}`
	var normalRender ui.CatalogRenderResponse
	if code := httpJSONRequest(t, httpClient, http.MethodPost, normalHTTP.URL+"/api/v1/catalog/render", nil, renderPayload, &normalRender); code != http.StatusOK {
		t.Fatalf("POST /api/v1/catalog/render (normal) = %d, want 200", code)
	}
	assertRenderedPackResponse(t, normalRender, packDigestV100)

	// 3e. POST /api/v1/catalog/render in uiReadOnly mode with X-Faber-Origin: ui still succeeds,
	// while mutating POST endpoints remain blocked with HTTP 403.
	uiHeaders := map[string]string{ui.HeaderFaberOrigin: "ui"}
	var roRender ui.CatalogRenderResponse
	if code := httpJSONRequest(t, roHTTP.Client(), http.MethodPost, roHTTP.URL+"/api/v1/catalog/render", uiHeaders, renderPayload, &roRender); code != http.StatusOK {
		t.Fatalf("POST /api/v1/catalog/render (uiReadOnly) = %d, want 200", code)
	}
	assertRenderedPackResponse(t, roRender, packDigestV100)

	if code := httpJSONRequest(t, roHTTP.Client(), http.MethodPost, roHTTP.URL+"/api/v1/system/pause", uiHeaders, `{"paused":true}`, nil); code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/system/pause (uiReadOnly with X-Faber-Origin: ui) = %d, want 403", code)
	}

	// 3f. Concurrent read/render stress under -race.
	var wg sync.WaitGroup
	for i := range 9 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				var out ui.CatalogListResponse
				if code := httpJSONRequest(t, httpClient, http.MethodGet, normalHTTP.URL+"/api/v1/catalog", nil, "", &out); code != http.StatusOK {
					t.Errorf("concurrent list = %d", code)
				}
			case 1:
				var out ui.CatalogPackDetailResponse
				if code := httpJSONRequest(t, httpClient, http.MethodGet, normalHTTP.URL+"/api/v1/catalog/recipes/sample-health-watch", nil, "", &out); code != http.StatusOK {
					t.Errorf("concurrent detail = %d", code)
				}
			case 2:
				var out ui.CatalogRenderResponse
				if code := httpJSONRequest(t, roHTTP.Client(), http.MethodPost, roHTTP.URL+"/api/v1/catalog/render", uiHeaders, renderPayload, &out); code != http.StatusOK {
					t.Errorf("concurrent uiReadOnly render = %d", code)
				}
			}
		}(i)
	}
	wg.Wait()

	// 4. faberctl catalog install -> diff -> publish v1.1.0 -> diff -> upgrade.
	installDir := t.TempDir()
	installOut, _ := runCatalogCLICmd(t, ctx, []string{
		"catalog", "install", "recipes/sample-health-watch",
		"--source", ociRefV100,
		"--out-dir", installDir,
		"--namespace", "ops",
		"--set", "targetNamespace=payments",
		"--set", "appLabel=checkout",
	}, regToken, ociOpts)
	if !strings.Contains(installOut, "RBAC Delta:") || !strings.Contains(installOut, "recipes-sample-health-watch.yaml") {
		t.Fatalf("unexpected catalog install output:\n%s", installOut)
	}
	installedFile := filepath.Join(installDir, "recipes-sample-health-watch.yaml")
	installedV100Bytes, err := os.ReadFile(installedFile)
	if err != nil {
		t.Fatalf("read installed YAML: %v", err)
	}
	installedV100 := string(installedV100Bytes)
	if !strings.HasPrefix(installedV100, catalog.CatalogHeaderPrefix) {
		t.Fatalf("installed YAML missing # faber-catalog header:\n%s", installedV100)
	}
	if !strings.Contains(installedV100, packDigestV100) || !strings.Contains(installedV100, "app: checkout") {
		t.Fatalf("installed YAML missing pinned digest or substituted params:\n%s", installedV100)
	}

	// diff against v1.0.0 reports up to date.
	diffCleanOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "diff", installDir, "--source", ociRefV100}, regToken, ociOpts)
	if !strings.Contains(diffCleanOut, "up to date") {
		t.Fatalf("expected up to date before v1.1.0 publish, got:\n%s", diffCleanOut)
	}

	// Bump pack to 1.1.0, adjust cron schedule in template.yaml, validate, test, build, and publish v1.1.0.
	v110Pack := strings.Replace(v100Pack, "version: 1.0.0", "version: 1.1.0", 1)
	if err := os.WriteFile(packYAMLPath, []byte(v110Pack), 0o600); err != nil {
		t.Fatalf("write v1.1.0 pack.yaml: %v", err)
	}
	tmplPath := filepath.Join(repoDir, "recipes", "sample-health-watch", "template.yaml")
	rawTmpl, err := os.ReadFile(tmplPath)
	if err != nil {
		t.Fatalf("read template.yaml: %v", err)
	}
	v110Tmpl := strings.Replace(string(rawTmpl), `schedule: "*/15 * * * *"`, `schedule: "*/10 * * * *"`, 1)
	if v110Tmpl == string(rawTmpl) {
		t.Fatal("expected template.yaml schedule replacement to take effect")
	}
	if err := os.WriteFile(tmplPath, []byte(v110Tmpl), 0o600); err != nil {
		t.Fatalf("write v1.1.0 template.yaml: %v", err)
	}

	runCatalogCLICmd(t, ctx, []string{"catalog", "validate", repoDir}, regToken, ociOpts)
	runCatalogCLICmd(t, ctx, []string{"catalog", "test", repoDir}, regToken, ociOpts)
	runCatalogCLICmd(t, ctx, []string{"catalog", "build", repoDir, "--name", "acme-catalog", "--version", "1.1.0"}, regToken, ociOpts)

	ociRefV110 := fmt.Sprintf("oci://%s/faberops/acme-catalog:v1.1.0", reg.host(t))
	pubV110JSON, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "publish", repoDir, ociRefV110, "--json"}, regToken, ociOpts)
	var pushV110 catalog.PushResult
	if err := json.Unmarshal([]byte(pubV110JSON), &pushV110); err != nil {
		t.Fatalf("decode v1.1.0 publish JSON: %v\nraw:\n%s", err, pubV110JSON)
	}
	if pushV110.Digest == "" || pushV110.Digest == pushV100.Digest {
		t.Fatalf("expected distinct OCI digest for v1.1.0, got v1.0.0=%q v1.1.0=%q", pushV100.Digest, pushV110.Digest)
	}

	// diff against v1.1.0 detects upgrade and renders unified diff.
	diffV110Out, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "diff", installDir, "--source", ociRefV110}, regToken, ociOpts)
	if !strings.Contains(diffV110Out, "upgrade available 1.0.0 -> 1.1.0") || !strings.Contains(diffV110Out, "*/10 * * * *") {
		t.Fatalf("expected v1.0.0 -> v1.1.0 upgrade diff, got:\n%s", diffV110Out)
	}

	// upgrade --dry-run previews without touching disk.
	dryUpgradeOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "upgrade", installDir, "--source", ociRefV110, "--dry-run"}, regToken, ociOpts)
	if !strings.Contains(dryUpgradeOut, "would upgrade 1.0.0 -> 1.1.0") {
		t.Fatalf("unexpected dry-run upgrade output:\n%s", dryUpgradeOut)
	}
	afterDryBytes, err := os.ReadFile(installedFile)
	if err != nil {
		t.Fatalf("read installedFile after dry-run: %v", err)
	}
	if string(afterDryBytes) != installedV100 {
		t.Fatal("catalog upgrade --dry-run modified file on disk")
	}

	// upgrade rewrites installed file to v1.1.0 while preserving operator parameters.
	upgradeOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "upgrade", installDir, "--source", ociRefV110}, regToken, ociOpts)
	if !strings.Contains(upgradeOut, "upgraded 1.0.0 -> 1.1.0") {
		t.Fatalf("unexpected catalog upgrade output:\n%s", upgradeOut)
	}
	upgradedBytes, err := os.ReadFile(installedFile)
	if err != nil {
		t.Fatalf("read upgraded YAML: %v", err)
	}
	upgraded := string(upgradedBytes)
	if !strings.HasPrefix(upgraded, catalog.CatalogHeaderPrefix) {
		t.Fatalf("upgraded YAML missing provenance header:\n%s", upgraded)
	}
	upgradedProv, err := catalog.ParseProvenance(upgraded)
	if err != nil {
		t.Fatalf("ParseProvenance(upgraded): %v", err)
	}
	if upgradedProv.Version != "1.1.0" || !strings.HasPrefix(upgradedProv.Digest, "sha256:") || upgradedProv.Digest == packDigestV100 {
		t.Fatalf("unexpected upgraded provenance: %+v (old digest %q)", upgradedProv, packDigestV100)
	}
	for _, want := range []string{"faberops.dev/catalog-version: 1.1.0", "*/10 * * * *", "namespace: ops", "namespace: payments", "app: checkout"} {
		if !strings.Contains(upgraded, want) {
			t.Fatalf("upgraded YAML missing %q:\n%s", want, upgraded)
		}
	}

	// Subsequent diff against v1.1.0 reports up to date.
	diffAfterOut, _ := runCatalogCLICmd(t, ctx, []string{"catalog", "diff", installDir, "--source", ociRefV110}, regToken, ociOpts)
	if !strings.Contains(diffAfterOut, "up to date") {
		t.Fatalf("expected up to date after upgrade, got:\n%s", diffAfterOut)
	}
}

func assertRenderedPackResponse(t *testing.T, resp ui.CatalogRenderResponse, wantDigest string) {
	t.Helper()
	if resp.PackID != "recipes/sample-health-watch" || resp.Version != "1.0.0" {
		t.Fatalf("unexpected render pack metadata: id=%q version=%q", resp.PackID, resp.Version)
	}
	if resp.Digest != wantDigest {
		t.Fatalf("render digest = %q, want %q", resp.Digest, wantDigest)
	}
	if !strings.HasPrefix(resp.YAML, catalog.CatalogHeaderPrefix) {
		t.Fatalf("rendered YAML missing # faber-catalog: header:\n%s", resp.YAML)
	}
	for _, want := range []string{"faberops.dev/catalog-source", "namespace: ops", "namespace: payments", "app: checkout"} {
		if !strings.Contains(resp.YAML, want) {
			t.Fatalf("rendered YAML missing %q:\n%s", want, resp.YAML)
		}
	}
	if len(resp.RBACDelta.Read) == 0 || resp.RBACDelta.HelmRBACValues == "" {
		t.Fatalf("expected non-empty RBACDelta on render response, got %+v", resp.RBACDelta)
	}
}
