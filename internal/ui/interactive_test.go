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
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	engineMCP "github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/store"
)

type stubCanceller struct {
	mu          sync.Mutex
	activeIDs   map[string]bool
	cancelledID []string
}

func (s *stubCanceller) Cancel(runID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelledID = append(s.cancelledID, runID)
	return s.activeIDs[runID]
}

func newFakeK8sClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(objs...).
		Build()
}

func samplePolicyWithSchemas(namespace, name string) []client.Object {
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pb", Namespace: namespace},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Inspect and remediate expired alert silences in home-ops.",
			Limits: &faberv1beta1.RunLimits{
				Timeout: &metav1.Duration{Duration: 2 * time.Minute},
			},
			InputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
				"type": "object",
				"required": ["target"],
				"additionalProperties": false,
				"properties": {
					"target": {"type": "string", "description": "Target path or workload"},
					"severity": {"type": "string", "enum": ["low", "high"]}
				}
			}`)},
			OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
				"type": "object",
				"required": ["action", "summary"],
				"properties": {
					"action": {"type": "string", "enum": ["noop", "open_pr"]},
					"summary": {"type": "string"},
					"notes": {"type": "string", "nullable": true}
				}
			}`)},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Trust:          faberv1beta1.TrustLevelHITL,
			Overrides: &faberv1beta1.AutomationOverrides{
				Model:         "opencode-go/deepseek-v4.1-flash",
				VerifierModel: "minimax/MiniMax-M3.1-Flash",
				DedupeKey:     `"target:" + input.target`,
				Limits: &faberv1beta1.RunLimits{
					Timeout: &metav1.Duration{Duration: 2 * time.Minute},
				},
			},
		},
	}
	return []client.Object{pb, auto}
}

func TestTriggerPolicyRunAPI(t *testing.T) {
	now := time.Date(2026, 11, 28, 19, 30, 0, 0, time.UTC)
	var objs []client.Object
	objs = append(objs, samplePolicyWithSchemas("faber", "ops-hygiene")...)
	objs = append(objs, samplePolicyWithSchemas("faber", "shared-policy")...)
	objs = append(objs, samplePolicyWithSchemas("staging", "shared-policy")...)
	k8sCl := newFakeK8sClient(t, objs...)

	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Now = func() time.Time { return now }
	})

	// 1. Valid trigger creates Pending SQLite row, CR with run-id annotation and returns 201.
	evCh, unsub := st.Subscribe(context.Background(), store.EventFilter{PolicyName: "ops-hygiene"})
	defer unsub()

	body := `{"input":{"target":"silences.yaml","severity":"high"},"dryRun":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/policies/ops-hygiene/runs", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/policies/ops-hygiene/runs status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var trigResp TriggerRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &trigResp); err != nil {
		t.Fatalf("decode trigger response: %v", err)
	}
	if trigResp.RunID == "" || trigResp.Phase != "Pending" || !trigResp.DryRun {
		t.Fatalf("unexpected trigger response: %+v", trigResp)
	}
	if trigResp.DedupeKey != "target:silences.yaml" {
		t.Fatalf("dedupeKey = %q, want target:silences.yaml", trigResp.DedupeKey)
	}

	// Zero 404 race: immediate GET /api/v1/runs/{runId} succeeds right away.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+trigResp.RunID, nil)
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("immediate GET /api/v1/runs/%s status = %d, want 200", trigResp.RunID, getRec.Code)
	}

	// CR exists with pre-assigned run-id annotation and triggerSource=gui.
	var cr faberv1beta1.AutomationRun
	if err := k8sCl.Get(context.Background(), types.NamespacedName{Namespace: trigResp.Namespace, Name: trigResp.Name}, &cr); err != nil {
		t.Fatalf("Get created CR: %v", err)
	}
	if cr.Annotations[faberv1beta1.AnnotationRunID] != trigResp.RunID {
		t.Fatalf("CR annotation run-id = %q, want %q", cr.Annotations[faberv1beta1.AnnotationRunID], trigResp.RunID)
	}
	if cr.Spec.TriggerSource != "gui" || !cr.Spec.DryRun {
		t.Fatalf("CR spec mismatch: triggerSource=%q dryRun=%v", cr.Spec.TriggerSource, cr.Spec.DryRun)
	}

	// run.created SSE event emitted.
	select {
	case ev := <-evCh:
		if ev.Type != "run.created" || ev.RunID != trigResp.RunID {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for run.created SSE event")
	}

	// 2. Invalid input against inputSchema returns 400.
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/policies/ops-hygiene/runs", strings.NewReader(`{"input":{"severity":"invalid"}}`))
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid input status = %d, want 400 (body=%s)", badRec.Code, badRec.Body.String())
	}

	// 3. Missing policy returns 404.
	missingReq := httptest.NewRequest(http.MethodPost, "/api/v1/policies/no-such-policy/runs", strings.NewReader(`{}`))
	missingRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("missing policy status = %d, want 404", missingRec.Code)
	}

	// 4. Ambiguous policy without namespace returns 409, with namespace returns 201.
	ambReq := httptest.NewRequest(http.MethodPost, "/api/v1/policies/shared-policy/runs", strings.NewReader(`{"input":{"target":"app.yaml"}}`))
	ambRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ambRec, ambReq)
	if ambRec.Code != http.StatusConflict {
		t.Fatalf("ambiguous policy status = %d, want 409 (body=%s)", ambRec.Code, ambRec.Body.String())
	}

	nsReq := httptest.NewRequest(http.MethodPost, "/api/v1/policies/shared-policy/runs", strings.NewReader(`{"namespace":"staging","input":{"target":"app.yaml"}}`))
	nsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(nsRec, nsReq)
	if nsRec.Code != http.StatusCreated {
		t.Fatalf("disambiguated policy status = %d, want 201 (body=%s)", nsRec.Code, nsRec.Body.String())
	}
}

func TestCancelRunAPI(t *testing.T) {
	now := time.Date(2026, 11, 28, 19, 45, 0, 0, time.UTC)
	pendingCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-pending", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "gui"},
	}
	runningCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-running", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "gui"},
	}

	k8sCl := newFakeK8sClient(t, pendingCR, runningCR)
	canceller := &stubCanceller{activeIDs: map[string]bool{"id-running": true}}
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Canceller = canceller
		cfg.Now = func() time.Time { return now }
	})

	finished := now.Add(-time.Minute)
	for _, r := range []*store.Run{
		{ID: "id-pending", Namespace: "faber", Name: "run-pending", PolicyName: "ops-hygiene", RepoName: "home-ops", Phase: "Pending", StartedAt: now},
		{ID: "id-running", Namespace: "faber", Name: "run-running", PolicyName: "ops-hygiene", RepoName: "home-ops", Phase: "Running", StartedAt: now},
		{ID: "id-done", Namespace: "faber", Name: "run-done", PolicyName: "ops-hygiene", RepoName: "home-ops", Phase: "Succeeded", StartedAt: now.Add(-2 * time.Minute), FinishedAt: &finished},
	} {
		if err := st.CreateRun(context.Background(), r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}

	// Cancel Pending run marks store Cancelled immediately and patches CR.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/id-pending/cancel", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel Pending status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var pendingResp CancelRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pendingResp); err != nil {
		t.Fatalf("decode cancel response: %v", err)
	}
	if !pendingResp.CancelRequested || pendingResp.Phase != "Cancelled" {
		t.Fatalf("unexpected pending cancel response: %+v", pendingResp)
	}
	var patchedPending faberv1beta1.AutomationRun
	if err := k8sCl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "run-pending"}, &patchedPending); err != nil {
		t.Fatalf("Get patched Pending CR: %v", err)
	}
	if patchedPending.Annotations[faberv1beta1.AnnotationCancelRequested] != "true" {
		t.Fatalf("expected cancel-requested annotation on Pending CR, got %v", patchedPending.Annotations)
	}

	// Cancel active Running run dispatches to Canceller and patches CR.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/id-running/cancel", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel Running status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Cancel terminal run returns 409 Conflict.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/id-done/cancel", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel terminal run status = %d, want 409", rec.Code)
	}

	// Missing run returns 404.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/missing-id/cancel", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cancel missing run status = %d, want 404", rec.Code)
	}
}

func TestSyncInvokeEndpoint(t *testing.T) {
	k8sCl := newFakeK8sClient(t, samplePolicyWithSchemas("faber", "ops-hygiene")...)
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
	})

	// 1. Invalid input returns 400 immediately.
	req := httptest.NewRequest(http.MethodPost, "/v1/invoke/ops-hygiene", strings.NewReader(`{"input":{}}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid invoke input status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// 2. Sync completion via SSE event returns 200 with structured output, PR and usage.
	evCh, unsub := st.Subscribe(context.Background(), store.EventFilter{PolicyName: "ops-hygiene"})
	defer unsub()

	go func() {
		ev := <-evCh
		if ev.Type != "run.created" {
			return
		}
		time.Sleep(30 * time.Millisecond)
		run, err := st.GetRun(context.Background(), ev.RunID)
		if err != nil {
			return
		}
		fin := run.StartedAt.Add(150 * time.Millisecond)
		run.Phase = "Succeeded"
		run.Steps = 3
		run.OutputJSON = `{"action":"open_pr","summary":"Removed expired silence"}`
		run.InputTokens = 1200
		run.CachedTokens = 800
		run.OutputTokens = 200
		run.CostUSD = 0.0042
		run.PRNumber = 77
		run.PRURL = "https://github.com/janpuc/home-ops/pull/77"
		run.PRBranch = "agent/ops-hygiene/target-silences"
		run.PRState = "open"
		run.PRVerified = true
		run.SuggestedRule = "Always annotate silences with expiry date."
		run.FinishedAt = &fin
		if err := st.UpdateRun(context.Background(), run); err != nil {
			t.Errorf("UpdateRun: %v", err)
			return
		}
		if _, err := st.Publish(context.Background(), store.RunEvent{
			RunID:       run.ID,
			PolicyName:  run.PolicyName,
			Type:        "run.updated",
			PayloadJSON: `{"phase":"Succeeded"}`,
		}); err != nil {
			t.Errorf("Publish: %v", err)
		}
	}()

	req = httptest.NewRequest(http.MethodPost, "/v1/invoke/ops-hygiene", strings.NewReader(`{"input":{"target":"silences.yaml"},"dryRun":false,"timeoutSeconds":5}`))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/invoke/ops-hygiene status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var invResp InvokeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &invResp); err != nil {
		t.Fatalf("decode invoke response: %v", err)
	}
	if invResp.Phase != "Succeeded" || invResp.Steps != 3 || invResp.PR == nil || invResp.PR.Number != 77 || !invResp.PR.Verified {
		t.Fatalf("unexpected invoke response: %+v", invResp)
	}
	if !strings.Contains(string(invResp.Output), "Removed expired silence") {
		t.Fatalf("unexpected invoke output: %s", string(invResp.Output))
	}
	if invResp.Usage.InputTokens != 1200 || invResp.DurationMs != 150 {
		t.Fatalf("unexpected usage/duration: usage=%+v dur=%d", invResp.Usage, invResp.DurationMs)
	}

	// 3. Timeout returns 504 Gateway Timeout with runId and runName.
	toReq := httptest.NewRequest(http.MethodPost, "/v1/invoke/ops-hygiene", strings.NewReader(`{"input":{"target":"slow.yaml"},"timeoutSeconds":1}`))
	toRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(toRec, toReq)
	if toRec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timed out invoke status = %d, want 504 (body=%s)", toRec.Code, toRec.Body.String())
	}
	var timeoutBody map[string]any
	if err := json.Unmarshal(toRec.Body.Bytes(), &timeoutBody); err != nil {
		t.Fatalf("decode timeout body: %v", err)
	}
	if timeoutBody["runId"] == "" || timeoutBody["runName"] == "" {
		t.Fatalf("504 body missing runId/runName: %+v", timeoutBody)
	}
}

func TestOpenAPI31Endpoint(t *testing.T) {
	k8sCl := newFakeK8sClient(t, samplePolicyWithSchemas("faber", "ops-hygiene")...)
	srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Version = "0.2.0-test"
		cfg.K8sClient = k8sCl
	})

	req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json status = %d, want 200", rec.Code)
	}
	rawBody := rec.Body.String()
	if strings.Contains(rawBody, "faber.home-operations.com") {
		t.Fatal("openapi.json must never contain faber.home-operations.com")
	}
	if !strings.Contains(rawBody, "https://faber.example.com") {
		t.Fatal("openapi.json should reference https://faber.example.com")
	}

	var doc struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}
	if doc.OpenAPI != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", doc.OpenAPI)
	}

	for _, wantPath := range []string{
		"/api/v1/health",
		"/api/v1/policies/{name}/runs",
		"/api/v1/connectors",
		"/api/v1/playbooks",
		"/api/v1/trustpolicies",
		"/api/v1/runs/{id}/cancel",
		"/v1/invoke/{policy}",
		"/v1/invoke/ops-hygiene",
		"/mcp",
	} {
		if _, ok := doc.Paths[wantPath]; !ok {
			t.Fatalf("openapi.json missing expected path %q", wantPath)
		}
	}

	// Verify live inputSchema and outputSchema (with OpenAPI 3.1 nullable union) are embedded.
	policyPathRaw, err := json.Marshal(doc.Paths["/v1/invoke/ops-hygiene"])
	if err != nil {
		t.Fatalf("marshal policy OpenAPI path: %v", err)
	}
	if !strings.Contains(string(policyPathRaw), `"silences"`) && !strings.Contains(string(policyPathRaw), `"Target path or workload"`) {
		t.Fatalf("per-policy OpenAPI path missing inputSchema description: %s", string(policyPathRaw))
	}
	if !strings.Contains(string(policyPathRaw), `["string","null"]`) {
		t.Fatalf("per-policy OpenAPI 3.1 outputSchema missing normalized nullable union: %s", string(policyPathRaw))
	}
}

func TestOpenAPIProfilesAndPublicURL(t *testing.T) {
	srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Version = "1.2.2-test"
		cfg.PublicURL = "https://faber.janpuc.com/"
	})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json status = %d, want 200", rec.Code)
	}

	var doc struct {
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Paths      map[string]map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}
	if len(doc.Servers) == 0 || doc.Servers[0].URL != "https://faber.janpuc.com" {
		t.Fatalf("servers[0].url = %+v, want https://faber.janpuc.com", doc.Servers)
	}
	if strings.Contains(rec.Body.String(), openAPIDefaultServerURL) {
		t.Fatalf("openapi.json should not contain default server URL when PublicURL is configured")
	}

	for _, tc := range []struct {
		path   string
		opID   string
		schema string
	}{
		{path: "/api/v1/connectors", opID: "listConnectors", schema: "ConnectorListResponse"},
		{path: "/api/v1/playbooks", opID: "listPlaybooks", schema: "PlaybookListResponse"},
		{path: "/api/v1/trustpolicies", opID: "listTrustPolicies", schema: "TrustPolicyListResponse"},
	} {
		pathObj, ok := doc.Paths[tc.path]
		if !ok {
			t.Fatalf("openapi.json missing path %q", tc.path)
		}
		getOp, ok := pathObj["get"].(map[string]any)
		if !ok {
			t.Fatalf("openapi.json path %q missing get operation", tc.path)
		}
		if getOp["operationId"] != tc.opID {
			t.Fatalf("path %q operationId = %v, want %q", tc.path, getOp["operationId"], tc.opID)
		}
		rawOp, err := json.Marshal(getOp)
		if err != nil {
			t.Fatalf("marshal operation for %q: %v", tc.path, err)
		}
		if !strings.Contains(string(rawOp), "#/components/schemas/"+tc.schema) {
			t.Fatalf("path %q response does not reference %s: %s", tc.path, tc.schema, string(rawOp))
		}
		if _, ok := doc.Components.Schemas[tc.schema]; !ok {
			t.Fatalf("openapi.json missing component schema %q", tc.schema)
		}
	}
}

func TestStreamableHTTPMCPServer(t *testing.T) {
	k8sCl := newFakeK8sClient(t, samplePolicyWithSchemas("faber", "ops-hygiene")...)
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Version = "0.2.0"
		cfg.K8sClient = k8sCl
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// GET /mcp returns 405 Method Not Allowed (not SPA HTML).
	getResp, err := http.Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	if err := getResp.Body.Close(); err != nil {
		t.Fatalf("close GET /mcp body: %v", err)
	}
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", getResp.StatusCode)
	}

	// Test ping over raw JSON-RPC 2.0.
	pingResp, err := http.Post(ts.URL+"/mcp", "application/json", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatalf("POST /mcp ping: %v", err)
	}
	defer func() {
		if err := pingResp.Body.Close(); err != nil {
			t.Errorf("close ping body: %v", err)
		}
	}()
	if pingResp.StatusCode != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", pingResp.StatusCode)
	}

	// Exercise full Initialize -> ListTools -> CallTool via faber's own Streamable HTTP MCP client!
	mc, err := engineMCP.NewClient(engineMCP.Config{
		Name: "faber-self",
		URL:  ts.URL + "/mcp",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := mc.Initialize(context.Background()); err != nil {
		t.Fatalf("MCP Initialize failed: %v", err)
	}

	tools, err := mc.ListTools(context.Background())
	if err != nil {
		t.Fatalf("MCP ListTools failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "faber_invoke_ops_hygiene" {
		t.Fatalf("unexpected MCP tools: %+v", tools)
	}
	schemaStr := string(tools[0].InputSchema)
	for _, wantField := range []string{`"target"`, `"dryRun"`, `"dedupeKey"`} {
		if !strings.Contains(schemaStr, wantField) {
			t.Fatalf("MCP tool inputSchema missing %s: %s", wantField, schemaStr)
		}
	}

	// Subscribe and complete the next two MCP-triggered runs (1 Succeeded, 1 Failed).
	evCh, unsub := st.Subscribe(context.Background(), store.EventFilter{PolicyName: "ops-hygiene"})
	defer unsub()

	go func() {
		for i := 0; i < 2; i++ {
			ev := <-evCh
			for ev.Type != "run.created" {
				ev = <-evCh
			}
			run, err := st.GetRun(context.Background(), ev.RunID)
			if err != nil {
				return
			}
			fin := run.StartedAt.Add(50 * time.Millisecond)
			if i == 0 {
				run.Phase = "Succeeded"
				run.OutputJSON = `{"action":"noop","summary":"All clean"}`
			} else {
				run.Phase = "Failed"
				run.Error = "diff gate rejected"
			}
			run.FinishedAt = &fin
			if err := st.UpdateRun(context.Background(), run); err != nil {
				t.Errorf("UpdateRun: %v", err)
				return
			}
			if _, err := st.Publish(context.Background(), store.RunEvent{
				RunID:       run.ID,
				PolicyName:  run.PolicyName,
				Type:        "run.updated",
				PayloadJSON: `{"phase":"` + run.Phase + `"}`,
			}); err != nil {
				t.Errorf("Publish: %v", err)
			}
		}
	}()

	// Succeeded call (passing dryRun & dedupeKey even though policy inputSchema sets additionalProperties: false).
	okRes, err := mc.CallTool(context.Background(), "faber_invoke_ops_hygiene", json.RawMessage(`{"target":"silences.yaml","dryRun":true,"dedupeKey":"mcp-key-1"}`))
	if err != nil {
		t.Fatalf("MCP CallTool (succeeded) failed: %v", err)
	}
	if okRes.IsError {
		t.Fatalf("expected isError=false for Succeeded run, got true: %s", okRes.Content)
	}
	if !strings.Contains(okRes.Content, "All clean") {
		t.Fatalf("expected structured output in MCP content, got: %s", okRes.Content)
	}

	// Failed call returns isError=true.
	failRes, err := mc.CallTool(context.Background(), "faber_invoke_ops_hygiene", json.RawMessage(`{"target":"bad.yaml","dryRun":true}`))
	if err != nil {
		t.Fatalf("MCP CallTool (failed) failed: %v", err)
	}
	if !failRes.IsError {
		t.Fatalf("expected isError=true for Failed run, got false: %s", failRes.Content)
	}
}

func TestRetryRunAPI(t *testing.T) {
	now := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)
	k8sCl := newFakeK8sClient(t, samplePolicyWithSchemas("faber", "ops-hygiene")...)
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Now = func() time.Time { return now }
	})

	finished := now.Add(-time.Minute)
	for _, r := range []*store.Run{
		{
			ID:            "run-failed",
			Namespace:     "faber",
			Name:          "ops-hygiene-failed",
			PolicyName:    "ops-hygiene",
			RepoName:      "home-ops",
			DedupeKey:     "dedupe-orig",
			TriggerSource: "webhook",
			Phase:         "Failed",
			DryRun:        true,
			InputJSON:     `{"target":"silences.yaml"}`,
			StartedAt:     now.Add(-2 * time.Minute),
			FinishedAt:    &finished,
		},
		{
			ID:            "run-active",
			Namespace:     "faber",
			Name:          "ops-hygiene-active",
			PolicyName:    "ops-hygiene",
			RepoName:      "home-ops",
			TriggerSource: "gui",
			Phase:         "Running",
			StartedAt:     now,
		},
	} {
		if err := st.CreateRun(context.Background(), r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}

	// 1. Retrying a failed run creates a new run with same automation, trigger source, dryRun, and input.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-failed/retry", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry failed run status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp TriggerRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode retry response: %v", err)
	}
	if resp.RunID == "" || resp.RunID == "run-failed" {
		t.Fatalf("expected new runId, got %+v", resp)
	}
	if resp.RetriedFromRunID != "run-failed" || resp.PolicyName != "ops-hygiene" || !resp.DryRun {
		t.Fatalf("unexpected retry response: %+v", resp)
	}
	createdRun, err := st.GetRun(context.Background(), resp.RunID)
	if err != nil {
		t.Fatalf("GetRun created retry: %v", err)
	}
	if createdRun.TriggerSource != "webhook" || createdRun.InputJSON != `{"target":"silences.yaml"}` {
		t.Fatalf("retried run lost original trigger/input: %+v", createdRun)
	}

	// 2. Retrying an active run returns 409 Conflict.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-active/retry", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("retry active run status = %d, want 409", rec.Code)
	}

	// 3. UI read-only mode blocks retry from the UI origin with 403.
	roSrv, roSt := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.UIReadOnly = true
		cfg.Now = func() time.Time { return now }
	})
	if err := roSt.CreateRun(context.Background(), &store.Run{
		ID:         "run-failed-ro",
		Namespace:  "faber",
		Name:       "ops-hygiene-failed-ro",
		PolicyName: "ops-hygiene",
		Phase:      "Failed",
		InputJSON:  `{"target":"silences.yaml"}`,
		StartedAt:  now.Add(-time.Minute),
		FinishedAt: &finished,
	}); err != nil {
		t.Fatalf("CreateRun ro: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-failed-ro/retry", nil)
	req.Header.Set("X-Faber-Origin", "ui")
	rec = httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("retry in ui-read-only status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// 4. TrustPolicy owner ACL blocks unauthorized retry with 403 and allows an authorized actor with 201.
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "restricted-owners", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			Selector: &faberv1beta1.TrustPolicySelector{
				MatchAutomations: []string{"acl-policy"},
			},
			Approvers: &faberv1beta1.TrustPolicyApprovers{
				AllowedActors: []string{"alice@example.com"},
			},
		},
	}
	auto := samplePolicyWithSchemas("faber", "acl-policy")
	aclClient := newFakeK8sClient(t, append(auto, tp)...)
	aclSrv, aclSt := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = aclClient
		cfg.Auth = AuthConfig{
			Mode:                   AuthModeNone,
			TrustedProxyUserHeader: "X-Remote-User",
		}
		cfg.Now = func() time.Time { return now }
	})
	if err := aclSt.CreateRun(context.Background(), &store.Run{
		ID:         "run-acl-failed",
		Namespace:  "faber",
		Name:       "acl-policy-failed",
		PolicyName: "acl-policy",
		Phase:      "Failed",
		InputJSON:  `{"target":"silences.yaml"}`,
		StartedAt:  now.Add(-time.Minute),
		FinishedAt: &finished,
	}); err != nil {
		t.Fatalf("CreateRun acl: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-acl-failed/retry", nil)
	req.Header.Set("X-Remote-User", "bob@example.com")
	rec = httptest.NewRecorder()
	aclSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("retry denied by TrustPolicy owner ACL status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-acl-failed/retry", nil)
	req.Header.Set("X-Remote-User", "alice@example.com")
	rec = httptest.NewRecorder()
	aclSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry allowed by TrustPolicy owner ACL status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
}
