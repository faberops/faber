package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/store"
)

func TestPresetsEndpointOpenAPIAndPolicyResolution(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ui-presets.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-model", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.openai.com/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary:  "gpt-5-mini",
			Verifier: "gpt-5-verifier",
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-model"},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mp, pol).Build()

	srv, err := NewServer(ServerConfig{
		Store:     st,
		K8sReader: cl,
		K8sClient: cl,
		Version:   "1.3.0-test",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/presets returns all 5 built-in presets with sample YAML and RBAC metadata.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/presets", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/presets status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var presetResp struct {
		Items []presets.CatalogEntry `json:"items"`
		Count int                    `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &presetResp); err != nil {
		t.Fatalf("unmarshal /api/v1/presets: %v", err)
	}
	if presetResp.Count != 5 || len(presetResp.Items) != 5 {
		t.Fatalf("presets count = %d/%d, want 5", presetResp.Count, len(presetResp.Items))
	}
	if presetResp.Items[0].Name != faberv1alpha1.PolicyPresetCertAndSecretWatch || presetResp.Items[0].SampleYAML == "" || len(presetResp.Items[0].RBACRules) == 0 {
		t.Fatalf("unexpected first preset entry: %+v", presetResp.Items[0])
	}

	// 2. GET /openapi.json documents /api/v1/presets.
	oaReq := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	oaRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(oaRec, oaReq)
	if oaRec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json status = %d, want 200", oaRec.Code)
	}
	var oaDoc map[string]any
	if err := json.Unmarshal(oaRec.Body.Bytes(), &oaDoc); err != nil {
		t.Fatalf("unmarshal /openapi.json: %v", err)
	}
	paths, ok := oaDoc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("expected paths map in /openapi.json, got %T", oaDoc["paths"])
	}
	if _, ok := paths["/api/v1/presets"]; !ok {
		t.Fatal("expected /api/v1/presets in /openapi.json paths")
	}

	// 3. GET /api/v1/policies resolves effectiveModel, effectiveLimits, effectiveTools, effectiveRoutes, effectiveTriggers.
	polReq := httptest.NewRequest(http.MethodGet, "/api/v1/policies", nil)
	polRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(polRec, polReq)
	if polRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policies status = %d, want 200: %s", polRec.Code, polRec.Body.String())
	}
	var polResp struct {
		Items []PolicyView `json:"items"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(polRec.Body.Bytes(), &polResp); err != nil {
		t.Fatalf("unmarshal /api/v1/policies: %v", err)
	}
	if len(polResp.Items) != 1 {
		t.Fatalf("policies count = %d, want 1", len(polResp.Items))
	}
	v := polResp.Items[0]
	if v.EffectiveModel == nil || v.EffectiveModel.Primary != "gpt-5-mini" || v.EffectiveModel.Verifier != "" {
		t.Fatalf("unexpected EffectiveModel: %+v", v.EffectiveModel)
	}
	if v.EffectiveLimits == nil || v.EffectiveLimits.MaxSteps != 15 {
		t.Fatalf("unexpected EffectiveLimits: %+v", v.EffectiveLimits)
	}
	if v.EffectiveTools == nil || len(v.EffectiveTools.Kubernetes) != 3 {
		t.Fatalf("unexpected EffectiveTools: %+v", v.EffectiveTools)
	}
	if len(v.EffectiveRoutes) != 1 || v.EffectiveRoutes[0].Action != faberv1alpha1.RouteActionNotify {
		t.Fatalf("unexpected EffectiveRoutes: %+v", v.EffectiveRoutes)
	}
	if len(v.EffectiveTriggers) != 1 || v.EffectiveTriggers[0].Cron == nil {
		t.Fatalf("unexpected EffectiveTriggers: %+v", v.EffectiveTriggers)
	}
}
