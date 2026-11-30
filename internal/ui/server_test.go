package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func newTestServerWithConfig(t *testing.T, mutate func(*ServerConfig)) (*Server, *store.SQLiteStore) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "ui.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store failed: %v", err)
		}
	})

	cfg := ServerConfig{
		Version: "0.1.0-test",
		Store:   st,
	}
	if mutate != nil {
		mutate(&cfg)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, st
}

func newTestServer(t *testing.T) (*Server, *store.SQLiteStore) {
	t.Helper()
	return newTestServerWithConfig(t, nil)
}

func newFakeK8sReader(t *testing.T, objs ...client.Object) client.Reader {
	t.Helper()
	sc := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build()
}

func TestAPIHealthAndRuns(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Now = func() time.Time { return now }
	})

	// Health endpoint.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/health status = %d, want 200", rec.Code)
	}

	// Empty runs list returns [] rather than null.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("expected empty items array, got: %s", rec.Body.String())
	}

	// Seed two runs at different ages.
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-ui-1",
		Namespace:  "faber",
		Name:       "ops-hygiene-ui-1",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Succeeded",
		Tier:       1,
		StartedAt:  now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-ui-old",
		Namespace:  "faber",
		Name:       "ops-hygiene-old",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Succeeded",
		Tier:       1,
		StartedAt:  now.Add(-15 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateRun old: %v", err)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs?policy=ops-hygiene&tier=1&since=7d", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs filtered status = %d", rec.Code)
	}
	var listResp struct {
		Items []store.Run `json:"items"`
		Count int         `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if listResp.Count != 1 || len(listResp.Items) != 1 || listResp.Items[0].ID != "run-ui-1" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// Invalid query parameters return 400.
	for _, badQuery := range []string{"?tier=abc", "?since=invalid", "?limit=0", "?offset=-1"} {
		req = httptest.NewRequest(http.MethodGet, "/api/v1/runs"+badQuery, nil)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET /api/v1/runs%s status = %d, want 400", badQuery, rec.Code)
		}
	}

	// Run detail and 404.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs/run-ui-1", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs/run-ui-1 status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs/does-not-exist", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/runs/does-not-exist status = %d, want 404", rec.Code)
	}
}

func TestAPIOverviewEndpoint(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	metrics := observability.NewMetrics()
	metrics.IncPolicyDenial("ops-hygiene", observability.DenialReasonSecretDetected)

	k8sReader := newFakeK8sReader(t,
		&faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				SystemPrompt:  "Check expired silences.",
			},
		},
		&faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "idle-policy", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				SystemPrompt:  "Idle policy with zero runs.",
			},
		},
	)

	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sReader = k8sReader
		cfg.Metrics = metrics
		cfg.Now = func() time.Time { return now }
	})

	finished := now.Add(-1 * time.Hour)
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:           "ov-1",
		Namespace:    "faber",
		Name:         "ops-hygiene-1",
		PolicyName:   "ops-hygiene",
		RepoName:     "home-ops",
		Phase:        "Succeeded",
		Tier:         1,
		InputTokens:  4000,
		CachedTokens: 3000,
		OutputTokens: 400,
		CostUSD:      0.045,
		PRNumber:     42,
		PRURL:        "https://github.com/janpuc/home-ops/pull/42",
		PRState:      "open",
		PRVerified:   true,
		StartedAt:    now.Add(-2 * time.Hour),
		FinishedAt:   &finished,
	}); err != nil {
		t.Fatalf("CreateRun ov-1: %v", err)
	}
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "ov-2",
		Namespace:  "faber",
		Name:       "ops-hygiene-2",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Running",
		Tier:       0,
		StartedAt:  now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun ov-2: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/overview status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var stats store.OverviewStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode overview response: %v", err)
	}
	if stats.ActiveRuns != 1 || stats.ActiveByTier["0"] != 1 {
		t.Fatalf("activeRuns = %d (%v), want 1 tier 0", stats.ActiveRuns, stats.ActiveByTier)
	}
	if stats.Runs7d.Total != 2 || stats.Runs30d.Total != 2 {
		t.Fatalf("window totals 7d=%d 30d=%d, want 2/2", stats.Runs7d.Total, stats.Runs30d.Total)
	}
	if stats.PRs.Opened != 1 || stats.PRs.Open != 1 || stats.PRs.Verified != 1 {
		t.Fatalf("unexpected PRs: %+v", stats.PRs)
	}
	if math.Abs(stats.TotalCostUSD-0.045) > 1e-9 {
		t.Fatalf("TotalCostUSD = %f, want 0.045", stats.TotalCostUSD)
	}
	if math.Abs(stats.CacheHitRatio-0.75) > 1e-9 {
		t.Fatalf("CacheHitRatio = %f, want 0.75", stats.CacheHitRatio)
	}
	if stats.PolicyDenialsTotal != 1 || stats.PolicyDenials["secret_detected"] != 1 {
		t.Fatalf("policy denials = %d (%v), want 1 secret_detected", stats.PolicyDenialsTotal, stats.PolicyDenials)
	}
	if len(stats.Policies) != 2 {
		t.Fatalf("len(policies) = %d, want 2 (idle-policy + ops-hygiene)", len(stats.Policies))
	}
	if stats.Policies[0].PolicyName != "idle-policy" || stats.Policies[1].PolicyName != "ops-hygiene" {
		t.Fatalf("unexpected policy summaries: %+v", stats.Policies)
	}
	for _, pol := range stats.Policies {
		if pol.Configured == nil || !*pol.Configured {
			t.Fatalf("policy %q Configured = %v, want true", pol.PolicyName, pol.Configured)
		}
	}
}

func TestAPIOverviewMarksRetiredAndSuspendedPolicies(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	k8sReader := newFakeK8sClient(t,
		&faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				SystemPrompt:  "Hygiene audit.",
			},
		},
		&faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "paused-policy", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				Suspended:     true,
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				SystemPrompt:  "Suspended policy.",
			},
		},
	)
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sReader = k8sReader
		cfg.Now = func() time.Time { return now }
	})
	ctx := context.Background()

	if err := st.CreateRun(ctx, &store.Run{
		ID:         "retired-run-1",
		Namespace:  "faber",
		Name:       "smoke-pr-1",
		PolicyName: "smoke-pr",
		RepoName:   "home-ops",
		Phase:      "Succeeded",
		Tier:       1,
		StartedAt:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("CreateRun retired: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/overview status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var stats store.OverviewStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode overview response: %v", err)
	}
	byName := map[string]store.PolicySummary{}
	for _, p := range stats.Policies {
		byName[p.PolicyName] = p
	}
	smoke, ok := byName["smoke-pr"]
	if !ok {
		t.Fatalf("expected smoke-pr in overview policies, got %+v", stats.Policies)
	}
	if smoke.Configured == nil || *smoke.Configured {
		t.Fatalf("smoke-pr Configured = %v, want false", smoke.Configured)
	}
	live, ok := byName["ops-hygiene"]
	if !ok || live.Configured == nil || !*live.Configured || live.Suspended {
		t.Fatalf("ops-hygiene = %+v, want configured=true suspended=false", live)
	}
	paused, ok := byName["paused-policy"]
	if !ok || paused.Configured == nil || !*paused.Configured || !paused.Suspended {
		t.Fatalf("paused-policy = %+v, want configured=true suspended=true", paused)
	}
}

func TestAPIArtifactEndpoint(t *testing.T) {
	srv, st := newTestServer(t)

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-art",
		Namespace:  "faber",
		Name:       "run-art",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Succeeded",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	fixtures := []struct {
		id          string
		kind        store.ArtifactKind
		contentType string
		body        string
	}{
		{
			id:          "art-diff",
			kind:        store.ArtifactKindGitDiff,
			contentType: "text/x-diff",
			body:        "diff --git a/a.yaml b/a.yaml\n--- a/a.yaml\n+++ b/a.yaml\n@@ -1 +1 @@\n-old\n+new\n",
		},
		{
			id:          "art-val",
			kind:        store.ArtifactKindValidationLog,
			contentType: "text/plain",
			body:        "$ kubeconform -strict silences.yaml\nSummary: 1 resource found - Valid: 1\n",
		},
		{
			id:          "art-tool",
			kind:        store.ArtifactKindToolStdout,
			contentType: "application/json",
			body:        `{"status":"success","data":{"result":[]}}`,
		},
	}

	for _, f := range fixtures {
		if err := st.PutArtifact(context.Background(), &store.Artifact{
			ID:          f.id,
			RunID:       "run-art",
			Kind:        f.kind,
			ContentType: f.contentType,
			Body:        []byte(f.body),
		}); err != nil {
			t.Fatalf("PutArtifact %s: %v", f.id, err)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+f.id, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/artifacts/%s status = %d, want 200", f.id, rec.Code)
		}
		if gotCT := rec.Header().Get("Content-Type"); gotCT != f.contentType {
			t.Fatalf("artifact %s Content-Type = %q, want %q", f.id, gotCT, f.contentType)
		}
		if gotKind := rec.Header().Get("X-Faber-Artifact-Kind"); gotKind != string(f.kind) {
			t.Fatalf("artifact %s X-Faber-Artifact-Kind = %q, want %q", f.id, gotKind, f.kind)
		}
		if rec.Body.String() != f.body {
			t.Fatalf("artifact %s body mismatch: got %q, want %q", f.id, rec.Body.String(), f.body)
		}
	}

	// Download flag sets Content-Disposition attachment.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-diff?download=1", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `attachment; filename="art-diff.diff"`) {
		t.Fatalf("Content-Disposition = %q, want attachment diff filename", cd)
	}

	// Active HTML MIME types are downgraded to text/plain with sandbox CSP.
	if err := st.PutArtifact(context.Background(), &store.Artifact{
		ID:          "art-html",
		RunID:       "run-art",
		Kind:        store.ArtifactKindToolStdout,
		ContentType: "text/html",
		Body:        []byte("<script>alert(1)</script>"),
	}); err != nil {
		t.Fatalf("PutArtifact html: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/art-html", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/artifacts/art-html status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("HTML artifact Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("HTML artifact Content-Security-Policy = %q, want sandbox", csp)
	}

	// Missing artifact returns 404.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/missing-id", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/artifacts/missing-id status = %d, want 404", rec.Code)
	}
}

func TestAPIPoliciesAndRepositories(t *testing.T) {
	// Without K8sReader configured, both endpoints return 503.
	noK8sSrv, _ := newTestServer(t)
	for _, path := range []string{"/api/v1/policies", "/api/v1/repositories"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		noK8sSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s without K8sReader status = %d, want 503", path, rec.Code)
		}
	}

	// With fake K8sReader populated across two namespaces.
	reader := newFakeK8sReader(t,
		&faberv1alpha1.GitOpsRepository{
			ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
			Spec: faberv1alpha1.GitOpsRepositorySpec{
				GitHub: &faberv1alpha1.GitHubConfig{
					Owner:          "janpuc",
					Repo:           "home-ops",
					DefaultBranch:  "main",
					AppID:          100,
					InstallationID: 200,
					PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{
						Name: "faber-github-app",
						Key:  "privateKey",
					},
				},
				Guardrails: faberv1alpha1.RepoGuardrails{
					DenyPaths: []string{"secrets/**"},
				},
			},
			Status: faberv1alpha1.GitOpsRepositoryStatus{Ready: true},
		},
		&faberv1alpha1.GitOpsRepository{
			ObjectMeta: metav1.ObjectMeta{Name: "staging", Namespace: "other"},
			Spec: faberv1alpha1.GitOpsRepositorySpec{
				Forge: &faberv1alpha1.ForgeConfig{
					Provider:       faberv1alpha1.ForgeProviderGitLab,
					BaseURL:        "https://gitlab.example.com",
					Owner:          "platform/ops",
					Repo:           "staging",
					DefaultBranch:  "main",
					BranchPrefix:   "agent/",
					TokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "staging-gitlab", Key: "token"},
				},
			},
		},
		&faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				Model: faberv1alpha1.ModelConfig{
					Primary: "opencode-go/deepseek-v4.1-flash",
					EndpointRef: &faberv1alpha1.ModelEndpointConfig{
						BaseURL: "http://litellm.ai.svc.cluster.local:4000/v1",
						APIKeySecretRef: faberv1alpha1.SecretKeyRef{
							Name: "faber-litellm",
							Key:  "apiKey",
						},
					},
				},
				SystemPrompt: "Audit silences.",
			},
			Status: faberv1alpha1.MaintenancePolicyStatus{Ready: true},
		},
		&faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "other-pol", Namespace: "other"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "staging"},
				SystemPrompt:  "Other.",
			},
		},
	)

	srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sReader = reader
	})

	// List all policies.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/policies", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policies status = %d", rec.Code)
	}
	var polResp struct {
		Items []PolicyView `json:"items"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &polResp); err != nil {
		t.Fatalf("decode policies: %v", err)
	}
	if polResp.Count != 2 || polResp.Items[0].Name != "ops-hygiene" || polResp.Items[1].Name != "other-pol" {
		t.Fatalf("unexpected policies response: %+v", polResp)
	}

	// Filter policies by namespace.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/policies?namespace=faber", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policies?namespace=faber status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &polResp); err != nil {
		t.Fatalf("decode filtered policies: %v", err)
	}
	if polResp.Count != 1 || polResp.Items[0].Namespace != "faber" {
		t.Fatalf("unexpected filtered policies: %+v", polResp)
	}

	// List repositories and verify effectiveDenyPaths merges hardcoded defaults.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/repositories?namespace=faber", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/repositories status = %d", rec.Code)
	}
	var repoResp struct {
		Items []RepositoryView `json:"items"`
		Count int              `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &repoResp); err != nil {
		t.Fatalf("decode repositories: %v", err)
	}
	if repoResp.Count != 1 || repoResp.Items[0].Name != "home-ops" {
		t.Fatalf("unexpected repositories: %+v", repoResp)
	}
	if repoResp.Items[0].Forge.Provider != faberv1alpha1.ForgeProviderGitHub || repoResp.Items[0].Forge.WebURL != "https://github.com/janpuc/home-ops" {
		t.Fatalf("unexpected legacy github resolved forge: %+v", repoResp.Items[0].Forge)
	}
	denyJoined := strings.Join(repoResp.Items[0].EffectiveDenyPaths, ",")
	for _, want := range []string{"talos/**", ".github/workflows/**", "flux/**", "secrets/**"} {
		if !strings.Contains(denyJoined, want) {
			t.Fatalf("effectiveDenyPaths %v missing %q", repoResp.Items[0].EffectiveDenyPaths, want)
		}
	}

	// Verify GitLab repository exposes resolved forge provider and webUrl.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/repositories?namespace=other", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/repositories?namespace=other status = %d", rec.Code)
	}
	repoResp.Items = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &repoResp); err != nil {
		t.Fatalf("decode other repositories: %v", err)
	}
	if repoResp.Count != 1 || repoResp.Items[0].Forge.Provider != faberv1alpha1.ForgeProviderGitLab || repoResp.Items[0].Forge.WebURL != "https://gitlab.example.com/platform/ops/staging" {
		t.Fatalf("unexpected gitlab resolved forge: %+v", repoResp.Items)
	}
}

func TestEmbeddedSPAServingAndFallback(t *testing.T) {
	srv, _ := newTestServer(t)

	// Root serves embedded index.html.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET / Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), `<div id="root"></div>`) {
		t.Fatalf("GET / missing SPA root element")
	}

	// Client-side SPA history routes fall back to index.html.
	for _, route := range []string{"/runs", "/runs/run-123", "/policies", "/repositories"} {
		req = httptest.NewRequest(http.MethodGet, route, nil)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", route, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `<div id="root"></div>`) {
			t.Fatalf("GET %s did not return SPA index.html", route)
		}
	}

	// Embedded static assets (favicon, theme bootstrap, licenses, and hashed Vite JS/CSS/WOFF2 bundles) serve cleanly.
	req = httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<svg") {
		t.Fatalf("GET /favicon.svg status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/theme.js", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("GET /theme.js status = %d ct = %q", rec.Code, rec.Header().Get("Content-Type"))
	}

	req = httptest.NewRequest(http.MethodGet, "/licenses/Geist-OFL.txt", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "SIL OPEN FONT LICENSE") {
		t.Fatalf("GET /licenses/Geist-OFL.txt status = %d", rec.Code)
	}

	distSub, err := defaultWebFS()
	if err != nil {
		t.Fatalf("defaultWebFS: %v", err)
	}
	assetEntries, err := fs.ReadDir(distSub, "assets")
	if err != nil || len(assetEntries) == 0 {
		t.Fatalf("expected built static files under dist/assets, err=%v count=%d", err, len(assetEntries))
	}
	woff2Found := false
	for _, entry := range assetEntries {
		assetPath := "/assets/" + entry.Name()
		req = httptest.NewRequest(http.MethodGet, assetPath, nil)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", assetPath, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("GET %s Cache-Control = %q, want immutable", assetPath, cc)
		}
		if strings.HasSuffix(entry.Name(), ".woff2") {
			woff2Found = true
			if ct := rec.Header().Get("Content-Type"); ct != "font/woff2" {
				t.Fatalf("GET %s Content-Type = %q, want font/woff2", assetPath, ct)
			}
		}
	}
	if !woff2Found {
		t.Fatalf("expected bundled .woff2 fonts under dist/assets")
	}

	// Missing static asset returns 404 rather than HTML.
	req = httptest.NewRequest(http.MethodGet, "/assets/does-not-exist.js", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /assets/does-not-exist.js status = %d, want 404", rec.Code)
	}

	// Unknown /api/* and /webhooks/* return 404 JSON, never SPA index.html.
	for _, p := range []string{"/api/v1/unknown", "/webhooks/unknown"} {
		req = httptest.NewRequest(http.MethodGet, p, nil)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", p, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("GET %s Content-Type = %q, want application/json", p, rec.Header().Get("Content-Type"))
		}
	}

	// Non-GET/HEAD on SPA route returns 405.
	req = httptest.NewRequest(http.MethodPost, "/runs", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /runs status = %d, want 405", rec.Code)
	}
}

func TestAPIEventsSSEStream(t *testing.T) {
	srv, st := newTestServer(t)

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-sse",
		Namespace:  "faber",
		Name:       "run-sse",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Running",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	reqCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/events?runId=run-sse", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	// Publish a live event after the stream is connected.
	pubErrCh := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, err := st.Publish(context.Background(), store.RunEvent{
			RunID:       "run-sse",
			PolicyName:  "ops-hygiene",
			Type:        "run.step",
			PayloadJSON: `{"seq":1}`,
		})
		pubErrCh <- err
	}()

	scanner := bufio.NewScanner(resp.Body)
	var lines []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan SSE stream: %v", err)
	}
	if err := <-pubErrCh; err != nil {
		t.Fatalf("Publish SSE event: %v", err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "event: run.step") || !strings.Contains(joined, `"runId":"run-sse"`) {
		t.Fatalf("unexpected SSE frame:\n%s", joined)
	}
}

func TestProfileEndpointsAndResolvedPolicyView(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	}()

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai:4000/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary:  "opencode-go/deepseek-v4.1-flash",
			Verifier: "minimax/MiniMax-M3.1-Flash",
			DefaultLimits: &faberv1alpha1.RunLimits{
				MaxSteps:   30,
				MaxCostUSD: "0.20",
			},
		},
		Status: faberv1alpha1.ModelProfileStatus{Ready: true},
	}
	tp := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "obs-readonly", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			MCP: []faberv1alpha1.MCPServerConfig{
				{Name: "prometheus", URL: "http://prometheus-mcp.ai:8080/mcp"},
			},
		},
		Status: faberv1alpha1.ToolProfileStatus{Ready: true, MCPCount: 1},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub:                 &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"},
			DefaultModelProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-flash"},
			DefaultToolProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "obs-readonly"}},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal-policy", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "Fix Flux errors.",
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
		},
		Status: faberv1alpha1.MaintenancePolicyStatus{
			Ready:             true,
			EffectiveModel:    "opencode-go/deepseek-v4.1-flash",
			EffectiveVerifier: "minimax/MiniMax-M3.1-Flash",
			ModelProfile:      "default-flash",
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mp, tp, repo, pol).Build()
	srv, err := NewServer(ServerConfig{Store: st, K8sReader: k8sClient})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. /api/v1/policies returns resolved effectiveModel, effectiveLimits, effectiveTools, effectiveRoutes.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/policies?namespace=faber", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policies = %d: %s", rec.Code, rec.Body.String())
	}
	var polResp struct {
		Items []PolicyView `json:"items"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &polResp); err != nil {
		t.Fatalf("unmarshal policies: %v", err)
	}
	if polResp.Count != 1 || polResp.Items[0].EffectiveModel == nil || polResp.Items[0].EffectiveModel.Primary != "opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("unexpected policies response: %+v", polResp)
	}
	if polResp.Items[0].EffectiveTools == nil || len(polResp.Items[0].EffectiveTools.MCP) != 1 {
		t.Fatalf("expected resolved MCP tools on PolicyView: %+v", polResp.Items[0].EffectiveTools)
	}
	if len(polResp.Items[0].EffectiveRoutes) != 1 || polResp.Items[0].EffectiveRoutes[0].Name != "default-open-pr" {
		t.Fatalf("expected default-open-pr effectiveRoute on PolicyView: %+v", polResp.Items[0].EffectiveRoutes)
	}

	// 2. /api/v1/modelprofiles and /api/v1/toolprofiles list profiles cleanly.
	recMP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMP, httptest.NewRequest(http.MethodGet, "/api/v1/modelprofiles?namespace=faber", nil))
	if recMP.Code != http.StatusOK || !strings.Contains(recMP.Body.String(), `"default-flash"`) {
		t.Fatalf("GET /api/v1/modelprofiles = %d: %s", recMP.Code, recMP.Body.String())
	}

	recTP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recTP, httptest.NewRequest(http.MethodGet, "/api/v1/toolprofiles?namespace=faber", nil))
	if recTP.Code != http.StatusOK || !strings.Contains(recTP.Body.String(), `"obs-readonly"`) {
		t.Fatalf("GET /api/v1/toolprofiles = %d: %s", recTP.Code, recTP.Body.String())
	}
}

func TestNotificationProfilesPolicyTemplatesAndEffectiveNotificationsAPI(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	}()

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	repoNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-notifs", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{
					Name:      "ops",
					Type:      faberv1alpha1.NotificationTargetWebhook,
					URL:       "https://user:pass@repo.example/ops?token=leaked",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "super-secret-repo-name", Key: "hmac"},
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventFailed},
				},
				{
					Name: "chat",
					Type: faberv1alpha1.NotificationTargetSlack,
					URL:  "https://hooks.slack.com/services/T000/B000/SECRETTOKEN",
				},
			},
		},
		Status: faberv1alpha1.NotificationProfileStatus{Ready: true, TargetCount: 2},
	}
	policyNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-notifs", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{
					Name:      "ops",
					Type:      faberv1alpha1.NotificationTargetMatrix,
					URL:       "https://matrix.example.com",
					RoomID:    "!ops:example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "super-secret-matrix-name", Key: "accessToken"},
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventWaitingApproval},
				},
			},
		},
		Status: faberv1alpha1.NotificationProfileStatus{Ready: true, TargetCount: 1},
	}
	tmpl := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "org-audit", Namespace: "faber"},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			Description:  "Org audit template",
			SystemPrompt: "Audit cluster state.",
			Triggers: []faberv1alpha1.TriggerSpec{
				{Name: "daily", Cron: &faberv1alpha1.CronTrigger{Schedule: "0 8 * * *"}},
			},
		},
		Status: faberv1alpha1.PolicyTemplateStatus{Ready: true},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "faberops",
				Repo:                "home-ops",
				AppID:               1,
				InstallationID:      2,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "gh-key", Key: "pem"},
			},
			DefaultNotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "repo-notifs"}},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-policy", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			TemplateRef:             &faberv1alpha1.LocalObjectRef{Name: "org-audit"},
			RepositoryRef:           faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "policy-notifs"}},
		},
		Status: faberv1alpha1.MaintenancePolicyStatus{
			Ready:          true,
			ActiveTemplate: "org-audit",
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repoNP, policyNP, tmpl, repo, pol).Build()
	srv, err := NewServer(ServerConfig{Store: st, K8sReader: k8sClient})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/notificationprofiles
	recNP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNP, httptest.NewRequest(http.MethodGet, "/api/v1/notificationprofiles?namespace=faber", nil))
	if recNP.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/notificationprofiles = %d: %s", recNP.Code, recNP.Body.String())
	}
	var npResp struct {
		Items []NotificationProfileView `json:"items"`
		Count int                       `json:"count"`
	}
	if err := json.Unmarshal(recNP.Body.Bytes(), &npResp); err != nil {
		t.Fatalf("unmarshal notificationprofiles: %v", err)
	}
	if npResp.Count != 2 || npResp.Items[0].Name != "policy-notifs" || npResp.Items[1].Name != "repo-notifs" {
		t.Fatalf("unexpected notificationprofiles response: %+v", npResp)
	}

	// 2. GET /api/v1/policytemplates
	recPT := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPT, httptest.NewRequest(http.MethodGet, "/api/v1/policytemplates?namespace=faber", nil))
	if recPT.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policytemplates = %d: %s", recPT.Code, recPT.Body.String())
	}
	var ptResp struct {
		Items []PolicyTemplateView `json:"items"`
		Count int                  `json:"count"`
	}
	if err := json.Unmarshal(recPT.Body.Bytes(), &ptResp); err != nil {
		t.Fatalf("unmarshal policytemplates: %v", err)
	}
	if ptResp.Count != 1 || ptResp.Items[0].Name != "org-audit" {
		t.Fatalf("unexpected policytemplates response: %+v", ptResp)
	}

	// 3. GET /api/v1/policies returns template triggers + effectiveNotifications with redacted secret refs and URLs.
	recPol := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPol, httptest.NewRequest(http.MethodGet, "/api/v1/policies?namespace=faber", nil))
	if recPol.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policies = %d: %s", recPol.Code, recPol.Body.String())
	}
	body := recPol.Body.String()
	if strings.Contains(body, "super-secret-matrix-name") || strings.Contains(body, "super-secret-repo-name") || strings.Contains(body, "SECRETTOKEN") {
		t.Fatalf("effectiveNotifications leaked secret name or webhook token in /api/v1/policies: %s", body)
	}
	var polResp struct {
		Items []PolicyView `json:"items"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(recPol.Body.Bytes(), &polResp); err != nil {
		t.Fatalf("unmarshal policies: %v", err)
	}
	if polResp.Count != 1 {
		t.Fatalf("policies count = %d, want 1", polResp.Count)
	}
	pv := polResp.Items[0]
	if len(pv.EffectiveTriggers) != 1 || pv.EffectiveTriggers[0].Name != "daily" {
		t.Fatalf("expected PolicyTemplate trigger on PolicyView, got %+v", pv.EffectiveTriggers)
	}
	if len(pv.EffectiveNotifications) != 2 {
		t.Fatalf("expected 2 effectiveNotifications, got %+v", pv.EffectiveNotifications)
	}
	byName := make(map[string]EffectiveNotificationView, len(pv.EffectiveNotifications))
	for _, n := range pv.EffectiveNotifications {
		byName[n.Name] = n
	}
	if byName["ops"].Type != faberv1alpha1.NotificationTargetMatrix || !byName["ops"].HasSecretRef || byName["ops"].RoomID != "!ops:example.com" {
		t.Fatalf("expected policy-notifs to override ops target safely, got %+v", byName["ops"])
	}
	if byName["chat"].URL != "https://hooks.slack.com/[REDACTED]" {
		t.Fatalf("expected redacted Slack webhook URL, got %q", byName["chat"].URL)
	}
}
