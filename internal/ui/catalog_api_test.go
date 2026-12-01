package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func newCatalogTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: t.TempDir() + "/catalog-api.db"})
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

type fakeCatalogK8sAuth struct {
	allowRead   bool
	allowMutate bool
}

func (f fakeCatalogK8sAuth) ReviewToken(_ context.Context, token string) (*authenticationv1.TokenReviewStatus, error) {
	if token != "valid-k8s-token" {
		return &authenticationv1.TokenReviewStatus{Authenticated: false}, nil
	}
	return &authenticationv1.TokenReviewStatus{
		Authenticated: true,
		User: authenticationv1.UserInfo{
			Username: "alice@example.com",
			Groups:   []string{"platform-readers"},
		},
	}, nil
}

func (f fakeCatalogK8sAuth) CheckAccess(_ context.Context, spec authorizationv1.SubjectAccessReviewSpec) (bool, string, error) {
	if spec.ResourceAttributes != nil && (spec.ResourceAttributes.Verb == "list" || spec.ResourceAttributes.Verb == "get") {
		return f.allowRead, "read policy", nil
	}
	return f.allowMutate, "mutate policy", nil
}

func TestCatalogAPIListDetailRenderAndOpenAPI(t *testing.T) {
	st := newCatalogTestStore(t)

	localCatalogDir := t.TempDir()
	if err := catalog.InitCatalogRepo(localCatalogDir, "acme-catalog"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	sourceURL := "dir://" + localCatalogDir
	catalogMgr, err := catalog.NewCatalogManager(catalog.ManagerOptions{
		Sources: []catalog.SourceConfig{{URL: sourceURL}},
		Metrics: observability.NewMetrics(),
	})
	if err != nil {
		t.Fatalf("NewCatalogManager: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store:          st,
		CatalogManager: catalogMgr,
		CatalogSources: []string{sourceURL},
		WebFS:          fstest.MapFS{"index.html": {Data: []byte("<html></html>")}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/whoami reports configured catalogSources.
	recWho := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recWho, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	if recWho.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/whoami = %d: %s", recWho.Code, recWho.Body.String())
	}
	var who WhoAmIResponse
	if err := json.Unmarshal(recWho.Body.Bytes(), &who); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if len(who.CatalogSources) != 1 || who.CatalogSources[0] != sourceURL {
		t.Fatalf("unexpected whoami.catalogSources: %v", who.CatalogSources)
	}

	// 2. GET /api/v1/catalog returns merged embedded + local packs and sources metadata.
	recList := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recList, httptest.NewRequest(http.MethodGet, "/api/v1/catalog?refresh=true", nil))
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/catalog = %d: %s", recList.Code, recList.Body.String())
	}
	var listResp CatalogListResponse
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode catalog list: %v", err)
	}
	if listResp.Count == 0 || len(listResp.Items) != listResp.Count {
		t.Fatalf("unexpected catalog list count=%d items=%d", listResp.Count, len(listResp.Items))
	}
	if len(listResp.Sources) != 2 {
		t.Fatalf("expected 2 catalog sources (embedded + local), got %d: %+v", len(listResp.Sources), listResp.Sources)
	}

	// Filter by category, tier, query, tag, and source.
	recFilter := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recFilter, httptest.NewRequest(http.MethodGet, "/api/v1/catalog?category=recipes&tier=readonly&q=sample-health&source="+sourceURL, nil))
	if recFilter.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/catalog filtered = %d: %s", recFilter.Code, recFilter.Body.String())
	}
	var filteredResp CatalogListResponse
	if err := json.Unmarshal(recFilter.Body.Bytes(), &filteredResp); err != nil {
		t.Fatalf("decode filtered catalog: %v", err)
	}
	if filteredResp.Count != 1 || filteredResp.Items[0].ID != "recipes/sample-health-watch" {
		t.Fatalf("expected only recipes/sample-health-watch, got %+v", filteredResp.Items)
	}

	// Invalid filter query parameters return HTTP 400.
	for _, badQuery := range []string{"?category=bogus", "?tier=bogus", "?refresh=notabool"} {
		recBad := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/api/v1/catalog"+badQuery, nil))
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("GET /api/v1/catalog%s = %d, want 400", badQuery, recBad.Code)
		}
	}

	// 3. GET /api/v1/catalog/{category}/{name} returns full pack detail.
	recDetail := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDetail, httptest.NewRequest(http.MethodGet, "/api/v1/catalog/recipes/sample-health-watch", nil))
	if recDetail.Code != http.StatusOK {
		t.Fatalf("GET pack detail = %d: %s", recDetail.Code, recDetail.Body.String())
	}
	var detail CatalogPackDetailResponse
	if err := json.Unmarshal(recDetail.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode pack detail: %v", err)
	}
	if detail.ID != "recipes/sample-health-watch" || len(detail.Parameters) == 0 || detail.TemplateYAML == "" {
		t.Fatalf("incomplete pack detail: %+v", detail)
	}
	if len(detail.RequiredRBAC.Read) == 0 || detail.RBACDelta.HelmRBACValues == "" {
		t.Fatalf("expected RBAC rules and Helm RBAC delta in pack detail: %+v", detail.RBACDelta)
	}

	// Unknown pack returns 404; invalid category returns 400.
	recNotFound := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNotFound, httptest.NewRequest(http.MethodGet, "/api/v1/catalog/recipes/does-not-exist", nil))
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("GET unknown pack = %d, want 404", recNotFound.Code)
	}
	recBadCat := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBadCat, httptest.NewRequest(http.MethodGet, "/api/v1/catalog/invalidcat/foo", nil))
	if recBadCat.Code != http.StatusBadRequest {
		t.Fatalf("GET invalid category = %d, want 400", recBadCat.Code)
	}

	// 4. POST /api/v1/catalog/render renders provenance-pinned GitOps YAML + RBACDelta.
	renderBody := `{"category":"recipes","name":"sample-health-watch","namespace":"ops-ns","params":{"targetNamespace":"billing","appLabel":"invoicer"}}`
	recRender := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recRender, httptest.NewRequest(http.MethodPost, "/api/v1/catalog/render", strings.NewReader(renderBody)))
	if recRender.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/catalog/render = %d: %s", recRender.Code, recRender.Body.String())
	}
	var renderResp CatalogRenderResponse
	if err := json.Unmarshal(recRender.Body.Bytes(), &renderResp); err != nil {
		t.Fatalf("decode render response: %v", err)
	}
	if renderResp.PackID != "recipes/sample-health-watch" {
		t.Fatalf("unexpected render packId: %q", renderResp.PackID)
	}
	if !strings.HasPrefix(renderResp.YAML, catalog.CatalogHeaderPrefix) {
		t.Fatalf("rendered YAML missing provenance header:\n%s", renderResp.YAML)
	}
	if !strings.Contains(renderResp.YAML, "namespace: ops-ns") || !strings.Contains(renderResp.YAML, "namespace: billing") || !strings.Contains(renderResp.YAML, "app: invoicer") {
		t.Fatalf("rendered YAML missing expected substituted params:\n%s", renderResp.YAML)
	}
	if len(renderResp.RBACDelta.Read) == 0 || renderResp.RBACDelta.HelmRBACValues == "" {
		t.Fatalf("expected non-empty RBACDelta, got %+v", renderResp.RBACDelta)
	}

	// Unknown parameter returns HTTP 400.
	recBadParam := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBadParam, httptest.NewRequest(http.MethodPost, "/api/v1/catalog/render", strings.NewReader(`{"category":"recipes","name":"sample-health-watch","params":{"nonexistent":"x"}}`)))
	if recBadParam.Code != http.StatusBadRequest {
		t.Fatalf("POST render unknown param = %d, want 400", recBadParam.Code)
	}

	// Unconfigured source filter returns HTTP 404 (never reaches arbitrary URL).
	recBadSrc := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBadSrc, httptest.NewRequest(http.MethodPost, "/api/v1/catalog/render", strings.NewReader(`{"category":"recipes","name":"sample-health-watch","source":"oci://evil.invalid/cat:v1"}`)))
	if recBadSrc.Code != http.StatusNotFound {
		t.Fatalf("POST render unconfigured source = %d, want 404", recBadSrc.Code)
	}

	// 5. GET /openapi.json exposes all catalog paths, schemas, and WhoAmIResponse.catalogSources.
	recOAPI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOAPI, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if recOAPI.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d", recOAPI.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(recOAPI.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}
	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("openapi.json missing paths object")
	}
	for _, p := range []string{"/api/v1/catalog", "/api/v1/catalog/{category}/{name}", "/api/v1/catalog/render"} {
		if _, exists := paths[p]; !exists {
			t.Fatalf("openapi.json missing path %s", p)
		}
	}
	components, ok := spec["components"].(map[string]any)
	if !ok {
		t.Fatal("openapi.json missing components object")
	}
	schemas, ok := components["schemas"].(map[string]any)
	if !ok {
		t.Fatal("openapi.json missing schemas object")
	}
	for _, sName := range []string{"CatalogListResponse", "CatalogPackDetailResponse", "CatalogRenderRequest", "CatalogRenderResponse", "CatalogRBACDelta"} {
		if _, exists := schemas[sName]; !exists {
			t.Fatalf("openapi.json missing schema %s", sName)
		}
	}
	whoSchema, ok := schemas["WhoAmIResponse"].(map[string]any)
	if !ok {
		t.Fatal("openapi.json missing WhoAmIResponse schema")
	}
	whoProps, ok := whoSchema["properties"].(map[string]any)
	if !ok {
		t.Fatal("openapi.json WhoAmIResponse missing properties")
	}
	if _, exists := whoProps["catalogSources"]; !exists {
		t.Fatal("openapi.json WhoAmIResponse missing catalogSources property")
	}
}

func TestCatalogRenderAllowedInUIReadOnlyAndProtectedByAuth(t *testing.T) {
	st := newCatalogTestStore(t)

	// UIReadOnly mode still permits pure read-only POST /api/v1/catalog/render from X-Faber-Origin: ui,
	// while still rejecting mutating POST endpoints with HTTP 403.
	roSrv, err := NewServer(ServerConfig{
		Store:      st,
		UIReadOnly: true,
		WebFS:      fstest.MapFS{"index.html": {Data: []byte("<html></html>")}},
	})
	if err != nil {
		t.Fatalf("NewServer(uiReadOnly): %v", err)
	}

	reqRender := httptest.NewRequest(http.MethodPost, "/api/v1/catalog/render", strings.NewReader(`{"category":"recipes","name":"flux-failure-fixer","namespace":"faber"}`))
	reqRender.Header.Set(HeaderFaberOrigin, "ui")
	recRender := httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(recRender, reqRender)
	if recRender.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/catalog/render in uiReadOnly mode = %d, want 200: %s", recRender.Code, recRender.Body.String())
	}

	reqPause := httptest.NewRequest(http.MethodPost, "/api/v1/system/pause", strings.NewReader(`{"paused":true}`))
	reqPause.Header.Set(HeaderFaberOrigin, "ui")
	recPause := httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(recPause, reqPause)
	if recPause.Code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/system/pause in uiReadOnly mode = %d, want 403", recPause.Code)
	}

	// AuthModeK8s protects all three catalog endpoints, requiring only read permission (not mutation).
	authSrv, err := NewServer(ServerConfig{
		Store: st,
		Auth: AuthConfig{
			Mode:             AuthModeK8s,
			K8sAuthenticator: fakeCatalogK8sAuth{allowRead: true, allowMutate: false},
		},
		WebFS: fstest.MapFS{"index.html": {Data: []byte("<html></html>")}},
	})
	if err != nil {
		t.Fatalf("NewServer(k8s auth): %v", err)
	}

	// Unauthenticated requests are rejected with 401.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/catalog", ""},
		{http.MethodGet, "/api/v1/catalog/recipes/flux-failure-fixer", ""},
		{http.MethodPost, "/api/v1/catalog/render", `{"category":"recipes","name":"flux-failure-fixer"}`},
	} {
		rec := httptest.NewRecorder()
		authSrv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Authenticated reader succeeds on all three catalog endpoints even with allowMutate=false.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/catalog", ""},
		{http.MethodGet, "/api/v1/catalog/recipes/flux-failure-fixer", ""},
		{http.MethodPost, "/api/v1/catalog/render", `{"category":"recipes","name":"flux-failure-fixer"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer valid-k8s-token")
		rec := httptest.NewRecorder()
		authSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("authenticated reader %s %s = %d, want 200: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestCatalogAPIConcurrentRaceSafety(t *testing.T) {
	st := newCatalogTestStore(t)
	srv, err := NewServer(ServerConfig{
		Store: st,
		WebFS: fstest.MapFS{"index.html": {Data: []byte("<html></html>")}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/catalog?refresh=true", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent list = %d", rec.Code)
				}
			case 1:
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/catalog/recipes/flux-failure-fixer", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent detail = %d", rec.Code)
				}
			case 2:
				body := bytes.NewBufferString(`{"category":"recipes","name":"flux-failure-fixer","namespace":"faber"}`)
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/catalog/render", body))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent render = %d: %s", rec.Code, rec.Body.String())
				}
			}
		}(i)
	}
	wg.Wait()
}
