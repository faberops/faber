package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/store"
)

// forbidClusterListReader wraps a client.Reader and returns 403 Forbidden on
// any cluster-scoped List (empty namespace) or List targeting an unwatched
// namespace, proving namespace-scoped mode never needs ClusterRole permissions.
type forbidClusterListReader struct {
	client.Reader
	allowed map[string]struct{}
	calls   []string
}

func (r *forbidClusterListReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var lo client.ListOptions
	for _, opt := range opts {
		opt.ApplyToList(&lo)
	}
	r.calls = append(r.calls, lo.Namespace)
	if lo.Namespace == "" {
		return apierrors.NewForbidden(schema.GroupResource{Group: "faberops.dev", Resource: "cluster-list"}, "", nil)
	}
	if _, ok := r.allowed[lo.Namespace]; !ok {
		return apierrors.NewForbidden(schema.GroupResource{Group: "faberops.dev", Resource: lo.Namespace}, "", nil)
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestProfileEndpointsExposeDefaultAndOpenAPISchemas(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	mpDefault := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-mp", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "deepseek-flash",
		},
	}
	mpOther := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "secondary-mp", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "minimax-flash",
		},
	}
	tpDefault := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-tp", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Default: true,
			MCP:     []faberv1alpha1.MCPServerConfig{{Name: "prom", URL: "http://prom:8080/mcp"}},
		},
	}
	npDefault := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-np", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Default: true,
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "ops", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://hooks.example/ops"},
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "zero-git-audit", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mpDefault, mpOther, tpDefault, npDefault, pol).
		Build()

	srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sReader = k8sClient
	})

	// 1. GET /api/v1/whoami exposes empty watchNamespaces array when cluster-wide.
	recWho := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recWho, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	if recWho.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/whoami = %d: %s", recWho.Code, recWho.Body.String())
	}
	var rawWho map[string]any
	if err := json.Unmarshal(recWho.Body.Bytes(), &rawWho); err != nil {
		t.Fatalf("unmarshal whoami: %v", err)
	}
	wn, ok := rawWho["watchNamespaces"].([]any)
	if !ok || len(wn) != 0 {
		t.Fatalf("expected empty watchNamespaces array in cluster-wide mode, got %#v", rawWho["watchNamespaces"])
	}

	// 2. GET /api/v1/modelprofiles exposes default bool for true and false profiles.
	recMP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMP, httptest.NewRequest(http.MethodGet, "/api/v1/modelprofiles", nil))
	if recMP.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/modelprofiles = %d: %s", recMP.Code, recMP.Body.String())
	}
	var mpResp struct {
		Items []ModelProfileView `json:"items"`
	}
	if err := json.Unmarshal(recMP.Body.Bytes(), &mpResp); err != nil {
		t.Fatalf("unmarshal modelprofiles: %v", err)
	}
	if len(mpResp.Items) != 2 || !mpResp.Items[0].Default || mpResp.Items[1].Default {
		t.Fatalf("unexpected modelprofiles default flags: %+v", mpResp.Items)
	}

	// 3. GET /api/v1/toolprofiles exposes default bool.
	recTP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recTP, httptest.NewRequest(http.MethodGet, "/api/v1/toolprofiles", nil))
	if recTP.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/toolprofiles = %d: %s", recTP.Code, recTP.Body.String())
	}
	var tpResp struct {
		Items []ToolProfileView `json:"items"`
	}
	if err := json.Unmarshal(recTP.Body.Bytes(), &tpResp); err != nil {
		t.Fatalf("unmarshal toolprofiles: %v", err)
	}
	if len(tpResp.Items) != 1 || !tpResp.Items[0].Default {
		t.Fatalf("unexpected toolprofiles default flags: %+v", tpResp.Items)
	}

	// 4. GET /api/v1/notificationprofiles exposes default bool.
	recNP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNP, httptest.NewRequest(http.MethodGet, "/api/v1/notificationprofiles", nil))
	if recNP.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/notificationprofiles = %d: %s", recNP.Code, recNP.Body.String())
	}
	var npResp struct {
		Items []NotificationProfileView `json:"items"`
	}
	if err := json.Unmarshal(recNP.Body.Bytes(), &npResp); err != nil {
		t.Fatalf("unmarshal notificationprofiles: %v", err)
	}
	if len(npResp.Items) != 1 || !npResp.Items[0].Default {
		t.Fatalf("unexpected notificationprofiles default flags: %+v", npResp.Items)
	}

	// 5. GET /api/v1/policies enriches PolicyView from namespace defaults.
	recPol := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPol, httptest.NewRequest(http.MethodGet, "/api/v1/policies", nil))
	if recPol.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/policies = %d: %s", recPol.Code, recPol.Body.String())
	}
	var polResp struct {
		Items []PolicyView `json:"items"`
	}
	if err := json.Unmarshal(recPol.Body.Bytes(), &polResp); err != nil {
		t.Fatalf("unmarshal policies: %v", err)
	}
	if len(polResp.Items) != 1 {
		t.Fatalf("policies count = %d, want 1", len(polResp.Items))
	}
	pv := polResp.Items[0]
	if pv.EffectiveModel == nil || pv.EffectiveModel.ProfileName != "default-mp" {
		t.Fatalf("expected default-mp on PolicyView, got %+v", pv.EffectiveModel)
	}
	if pv.EffectiveTools == nil || !slices.Equal(pv.EffectiveTools.ProfileNames, []string{"default-tp"}) {
		t.Fatalf("expected default-tp on PolicyView, got %+v", pv.EffectiveTools)
	}
	if len(pv.EffectiveNotifications) != 1 || pv.EffectiveNotifications[0].Name != "ops" {
		t.Fatalf("expected default-np target on PolicyView, got %+v", pv.EffectiveNotifications)
	}

	// 6. GET /openapi.json documents default on profile views and watchNamespaces on WhoAmIResponse.
	recSpec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSpec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if recSpec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d: %s", recSpec.Code, recSpec.Body.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(recSpec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal openapi.json: %v", err)
	}
	components, ok := doc["components"].(map[string]any)
	if !ok {
		t.Fatalf("openapi components missing or wrong type: %T", doc["components"])
	}
	schemas, ok := components["schemas"].(map[string]any)
	if !ok {
		t.Fatalf("openapi schemas missing or wrong type: %T", components["schemas"])
	}
	whoSchema, ok := schemas["WhoAmIResponse"].(map[string]any)
	if !ok {
		t.Fatalf("WhoAmIResponse schema missing: %+v", schemas)
	}
	whoProps, ok := whoSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("WhoAmIResponse properties missing: %+v", whoSchema)
	}
	if _, ok := whoProps["watchNamespaces"]; !ok {
		t.Fatalf("WhoAmIResponse schema missing watchNamespaces: %+v", whoProps)
	}
	for _, schemaName := range []string{"ModelProfileView", "ToolProfileView", "NotificationProfileView"} {
		viewSchema, ok := schemas[schemaName].(map[string]any)
		if !ok {
			t.Fatalf("%s schema missing", schemaName)
		}
		props, ok := viewSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s properties missing: %+v", schemaName, viewSchema)
		}
		if _, ok := props["default"]; !ok {
			t.Fatalf("%s schema missing default property: %+v", schemaName, props)
		}
	}
}

func TestWatchNamespaceModeScopesAllUIListHandlers(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	makeObjects := func(ns string) []client.Object {
		return []client.Object{
			&faberv1alpha1.GitOpsRepository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo-" + ns, Namespace: ns},
			},
			&faberv1alpha1.ModelProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "mp-" + ns, Namespace: ns},
				Spec: faberv1alpha1.ModelProfileSpec{
					Default: true,
					Endpoint: faberv1alpha1.ModelEndpointConfig{
						BaseURL:         "https://api.example/v1",
						APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "k", Key: "k"},
					},
					Primary: "model-" + ns,
				},
			},
			&faberv1alpha1.ToolProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "tp-" + ns, Namespace: ns},
				Spec:       faberv1alpha1.ToolProfileSpec{Default: true},
			},
			&faberv1alpha1.NotificationProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "np-" + ns, Namespace: ns},
				Spec: faberv1alpha1.NotificationProfileSpec{
					Default: true,
					Targets: []faberv1alpha1.NotificationTarget{
						{Name: "hook-" + ns, Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://hooks.example/" + ns},
					},
				},
			},
			&faberv1alpha1.PolicyTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "tmpl-" + ns, Namespace: ns},
				Spec:       faberv1alpha1.PolicyTemplateSpec{SystemPrompt: "Prompt " + ns},
			},
			&faberv1alpha1.MaintenancePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "pol-" + ns, Namespace: ns},
				Spec:       faberv1alpha1.MaintenancePolicySpec{SystemPrompt: "Audit " + ns},
			},
		}
	}

	var objs []client.Object
	objs = append(objs, makeObjects("team-a")...)
	objs = append(objs, makeObjects("team-b")...)
	objs = append(objs, makeObjects("team-c")...)

	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	scopedReader := &forbidClusterListReader{
		Reader: baseClient,
		allowed: map[string]struct{}{
			"team-a": {},
			"team-b": {},
		},
	}

	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sReader = scopedReader
		cfg.WatchNamespaces = []string{"team-a", "team-b"}
	})

	now := time.Now().UTC()
	for _, ns := range []string{"team-a", "team-b", "team-c"} {
		if err := st.CreateRun(ctx, &store.Run{
			ID:         "run-" + ns,
			Name:       "run-" + ns,
			Namespace:  ns,
			PolicyName: "pol-" + ns,
			Phase:      "Succeeded",
			StartedAt:  now,
		}); err != nil {
			t.Fatalf("CreateRun(%s): %v", ns, err)
		}
	}

	// 1. GET /api/v1/whoami reports watchNamespaces.
	recWho := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recWho, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	if recWho.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/whoami = %d: %s", recWho.Code, recWho.Body.String())
	}
	var who WhoAmIResponse
	if err := json.Unmarshal(recWho.Body.Bytes(), &who); err != nil {
		t.Fatalf("unmarshal whoami: %v", err)
	}
	if !slices.Equal(who.WatchNamespaces, []string{"team-a", "team-b"}) {
		t.Fatalf("whoami watchNamespaces = %v, want [team-a team-b]", who.WatchNamespaces)
	}

	// 2. All list endpoints succeed without any cluster-scoped List and return only team-a + team-b items.
	endpoints := []string{
		"/api/v1/policies",
		"/api/v1/repositories",
		"/api/v1/modelprofiles",
		"/api/v1/toolprofiles",
		"/api/v1/notificationprofiles",
		"/api/v1/policytemplates",
		"/api/v1/runs",
	}
	for _, ep := range endpoints {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", ep, rec.Code, rec.Body.String())
		}
		var resp struct {
			Items []struct {
				Namespace string `json:"namespace"`
			} `json:"items"`
			Count int `json:"count"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal %s: %v", ep, err)
		}
		if resp.Count != 2 {
			t.Fatalf("GET %s count = %d, want 2 (body=%s)", ep, resp.Count, rec.Body.String())
		}
		var namespaces []string
		for _, item := range resp.Items {
			namespaces = append(namespaces, item.Namespace)
		}
		slices.Sort(namespaces)
		if !slices.Equal(namespaces, []string{"team-a", "team-b"}) {
			t.Fatalf("GET %s namespaces = %v, want [team-a team-b]", ep, namespaces)
		}

		// Requesting an unwatched namespace returns 0 items without touching K8s.
		recUnwatched := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recUnwatched, httptest.NewRequest(http.MethodGet, ep+"?namespace=team-c", nil))
		if recUnwatched.Code != http.StatusOK {
			t.Fatalf("GET %s?namespace=team-c = %d: %s", ep, recUnwatched.Code, recUnwatched.Body.String())
		}
		var emptyResp struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal(recUnwatched.Body.Bytes(), &emptyResp); err != nil {
			t.Fatalf("unmarshal %s unwatched: %v", ep, err)
		}
		if emptyResp.Count != 0 {
			t.Fatalf("GET %s?namespace=team-c count = %d, want 0", ep, emptyResp.Count)
		}
	}

	// 3. Overview and /openapi.json also issue only namespaced List calls.
	for _, ep := range []string{"/api/v1/overview", "/openapi.json"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", ep, rec.Code, rec.Body.String())
		}
	}

	// 4. Verify zero cluster-scoped List calls were issued across all requests.
	if len(scopedReader.calls) == 0 {
		t.Fatal("expected namespaced List calls to be recorded")
	}
	for _, ns := range scopedReader.calls {
		if ns == "" || ns == "team-c" {
			t.Fatalf("unexpected List call for namespace %q", ns)
		}
	}
}
