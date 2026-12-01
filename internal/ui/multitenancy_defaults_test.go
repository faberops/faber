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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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

func TestV1Beta1EndpointsExposeDefaultsAndOpenAPISchemas(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	llmDefault := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeLLM,
			URL:       "https://api.example/v1",
			Default:   true,
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			Config: map[string]string{
				"protocol":     "openai",
				"defaultModel": "deepseek-flash",
			},
		},
		Status: faberv1beta1.ConnectorStatus{Ready: true},
	}
	webhookConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-webhook", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeWebhook,
			URL:          "https://hooks.example/ops",
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityNotify},
		},
		Status: faberv1beta1.ConnectorStatus{Ready: true},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "zero-git-pb", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Audit certificates.",
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "zero-git-audit", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelObserve,
			Notify:      []faberv1beta1.LocalObjectRef{{Name: webhookConn.Name}},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(llmDefault, webhookConn, pb, auto).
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

	// 2. GET /api/v1/connectors exposes default bool for true and false connectors.
	recConn := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recConn, httptest.NewRequest(http.MethodGet, "/api/v1/connectors", nil))
	if recConn.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/connectors = %d: %s", recConn.Code, recConn.Body.String())
	}
	var connResp struct {
		Items []ConnectorView `json:"items"`
	}
	if err := json.Unmarshal(recConn.Body.Bytes(), &connResp); err != nil {
		t.Fatalf("unmarshal connectors: %v", err)
	}
	if len(connResp.Items) != 2 || !connResp.Items[0].Default || connResp.Items[1].Default {
		t.Fatalf("unexpected connectors default flags: %+v", connResp.Items)
	}

	// 3. GET /api/v1/playbooks returns the playbook.
	recPB := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPB, httptest.NewRequest(http.MethodGet, "/api/v1/playbooks", nil))
	if recPB.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/playbooks = %d: %s", recPB.Code, recPB.Body.String())
	}
	var pbResp struct {
		Items []PlaybookView `json:"items"`
	}
	if err := json.Unmarshal(recPB.Body.Bytes(), &pbResp); err != nil {
		t.Fatalf("unmarshal playbooks: %v", err)
	}
	if len(pbResp.Items) != 1 || pbResp.Items[0].Name != "zero-git-pb" {
		t.Fatalf("unexpected playbooks: %+v", pbResp.Items)
	}

	// 4. GET /api/v1/policies enriches PolicyView from default LLM Connector and Notify refs.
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
	if pv.EffectiveModel != "deepseek-flash" {
		t.Fatalf("expected EffectiveModel=deepseek-flash on PolicyView, got %q", pv.EffectiveModel)
	}
	if len(pv.EffectiveNotifications) != 1 || pv.EffectiveNotifications[0].Name != "ops-webhook" {
		t.Fatalf("expected ops-webhook target on PolicyView, got %+v", pv.EffectiveNotifications)
	}

	// 5. GET /openapi.json documents ConnectorView, PlaybookView, TrustPolicyView and watchNamespaces.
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
	for _, schemaName := range []string{"ConnectorView", "PlaybookView", "TrustPolicyView"} {
		if _, ok := schemas[schemaName].(map[string]any); !ok {
			t.Fatalf("%s schema missing", schemaName)
		}
	}
}

func TestWatchNamespaceModeScopesAllUIListHandlers(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	makeObjects := func(ns string) []client.Object {
		return []client.Object{
			&faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo-" + ns, Namespace: ns},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider: faberv1beta1.ForgeProviderGitHub,
						Owner:    "org",
						Repo:     "repo-" + ns,
					},
				},
			},
			&faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Name: "llm-" + ns, Namespace: ns},
				Spec: faberv1beta1.ConnectorSpec{
					Type:    faberv1beta1.ConnectorTypeLLM,
					URL:     "https://api.example/v1",
					Default: true,
					Config:  map[string]string{"defaultModel": "model-" + ns},
				},
			},
			&faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Name: "pb-" + ns, Namespace: ns},
				Spec:       faberv1beta1.PlaybookSpec{Prompt: "Prompt " + ns},
			},
			&faberv1beta1.TrustPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "tp-" + ns, Namespace: ns},
				Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelHITL},
			},
			&faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Name: "auto-" + ns, Namespace: ns},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "pb-" + ns},
					Trust:       faberv1beta1.TrustLevelObserve,
				},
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
			PolicyName: "auto-" + ns,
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
		"/api/v1/automations",
		"/api/v1/repositories",
		"/api/v1/connectors",
		"/api/v1/playbooks",
		"/api/v1/trustpolicies",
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
			t.Fatalf("unexpected cluster-scoped or unwatched namespace List call: %q", ns)
		}
	}
}
