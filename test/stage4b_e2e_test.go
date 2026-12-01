package test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	engineMCP "github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

type stage4bLLMStub struct {
	mu           sync.Mutex
	blockOnInput string
	blocked      chan struct{}
}

func (s *stage4bLLMStub) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	s.mu.Lock()
	blockMarker := s.blockOnInput
	blockedCh := s.blocked
	s.mu.Unlock()

	if blockMarker != "" && len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, blockMarker) {
		if blockedCh != nil {
			select {
			case blockedCh <- struct{}{}:
			default:
			}
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	return &llm.Response{
		Model:        req.Model,
		Content:      `{"action":"noop","summary":"Cluster silences audited cleanly"}`,
		FinishReason: "stop",
		Usage: llm.Usage{
			InputTokens:  500,
			CachedTokens: 350,
			OutputTokens: 80,
			CostUSD:      0.0012,
		},
	}, nil
}

type stage4bCancelSandboxSession struct {
	closed atomic.Bool
}

func (s *stage4bCancelSandboxSession) ClaimName() string    { return "stage4b-sandbox-claim" }
func (s *stage4bCancelSandboxSession) Tools() []runner.Tool { return nil }
func (s *stage4bCancelSandboxSession) Close(_ context.Context) error {
	s.closed.Store(true)
	return nil
}

type stage4bSandboxProvider struct {
	mu       sync.Mutex
	sessions []*stage4bCancelSandboxSession
}

func (p *stage4bSandboxProvider) Acquire(_ context.Context, _ string) (runner.SandboxSession, error) {
	sess := &stage4bCancelSandboxSession{}
	p.mu.Lock()
	p.sessions = append(p.sessions, sess)
	p.mu.Unlock()
	return sess, nil
}

func (p *stage4bSandboxProvider) latestSession() *stage4bCancelSandboxSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sessions) == 0 {
		return nil
	}
	return p.sessions[len(p.sessions)-1]
}

func TestStage4bOfflineEndToEndInteractiveSyncMCPAndCancel(t *testing.T) {
	ctx, cancelAll := context.WithCancel(context.Background())
	defer cancelAll()

	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-stage4b-offline")},
	}
	llmConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeLLM,
			URL:          "http://litellm.local/v1",
			Default:      true,
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
			SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			Config: map[string]string{
				"protocol": "openai",
				"model":    "opencode-go/deepseek-v4.1-flash",
			},
		},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/janpuc/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          1,
					InstallationID: 2,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "gh", Key: "pem"},
				},
			},
			Context: &faberv1beta1.RepoContextConfig{
				Inline: "Keep manifests Flux-compatible and never touch talos/.",
			},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.0.0",
			Prompt:  "Audit alert silences and report hygiene summary.",
			InputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
				"type": "object",
				"required": ["target"],
				"additionalProperties": false,
				"properties": {
					"target": {"type": "string", "description": "Audit target"}
				}
			}`)},
			OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
				"type": "object",
				"required": ["action", "summary"],
				"properties": {
					"action": {"type": "string"},
					"summary": {"type": "string"}
				}
			}`)},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Trust:          faberv1beta1.TrustLevelObserve,
			Overrides: &faberv1beta1.AutomationOverrides{
				DedupeKey: `"ops:" + input.target`,
			},
		},
	}

	k8sCl := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(llmSecret, llmConn, repo, pb, auto).
		Build()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "stage4b.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	metrics := observability.NewMetrics()
	cancelReg := controller.NewCancelRegistry()
	llmStub := &stage4bLLMStub{
		blockOnInput: "cancel-me-target",
		blocked:      make(chan struct{}, 2),
	}
	sbProvider := &stage4bSandboxProvider{}

	reconciler := &controller.AutomationRunReconciler{
		Client:          k8sCl,
		Scheme:          sc,
		Store:           st,
		Metrics:         metrics,
		CEL:             celEval,
		CancelRegistry:  cancelReg,
		SandboxProvider: sbProvider,
		DiffEvaluator:   policy.NewEvaluator(metrics),
		Assembler:       &gitopscontext.Assembler{K8sReader: k8sCl, Store: st},
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
	}

	apiSrv, err := ui.NewServer(ui.ServerConfig{
		Version:   "0.2.0-e2e",
		Store:     st,
		K8sReader: k8sCl,
		K8sClient: k8sCl,
		Canceller: cancelReg,
		CEL:       celEval,
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("ui.NewServer: %v", err)
	}

	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	createdCh, unsubCreated := st.Subscribe(ctx, store.EventFilter{})
	defer unsubCreated()

	var recWG sync.WaitGroup
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-createdCh:
				if !ok {
					return
				}
				if ev.Type != "run.created" {
					continue
				}
				var payload struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				}
				if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil || payload.Name == "" {
					continue
				}
				recWG.Add(1)
				go func(ns, name string) {
					defer recWG.Done()
					for range 5 {
						res, err := reconciler.Reconcile(ctx, ctrl.Request{
							NamespacedName: types.NamespacedName{Namespace: ns, Name: name},
						})
						if err != nil {
							if ctx.Err() == nil {
								t.Errorf("Reconcile %s/%s: %v", ns, name, err)
							}
							return
						}
						if res.RequeueAfter == 0 {
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}(payload.Namespace, payload.Name)
			}
		}
	}()
	defer func() {
		cancelAll()
		recWG.Wait()
	}()

	// Scenario 1: Interactive GUI dry-run trigger completes.
	trigResp, err := http.Post(ts.URL+"/api/v1/policies/ops-hygiene/runs", "application/json",
		bytes.NewBufferString(`{"input":{"target":"silences.yaml"},"dryRun":true}`))
	if err != nil {
		t.Fatalf("POST trigger run: %v", err)
	}
	var triggered ui.TriggerRunResponse
	if err := json.NewDecoder(trigResp.Body).Decode(&triggered); err != nil {
		t.Fatalf("decode trigger resp: %v", err)
	}
	if err := trigResp.Body.Close(); err != nil {
		t.Fatalf("close trigger resp body: %v", err)
	}
	if trigResp.StatusCode != http.StatusCreated {
		t.Fatalf("trigger status = %d, want 201", trigResp.StatusCode)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		detResp, err := http.Get(ts.URL + "/api/v1/runs/" + triggered.RunID)
		if err != nil {
			t.Fatalf("GET run detail: %v", err)
		}
		var detail struct {
			Run store.Run `json:"run"`
		}
		if err := json.NewDecoder(detResp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode run detail: %v", err)
		}
		if err := detResp.Body.Close(); err != nil {
			t.Fatalf("close detail resp body: %v", err)
		}
		if detail.Run.Phase == "Succeeded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for interactive GUI run to succeed, last phase=%q", detail.Run.Phase)
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Scenario 2: Sync POST /v1/invoke/ops-hygiene returns complete structured JSON.
	invHTTP, err := http.Post(ts.URL+"/v1/invoke/ops-hygiene", "application/json",
		bytes.NewBufferString(`{"input":{"target":"sync-target"},"dryRun":true,"timeoutSeconds":5}`))
	if err != nil {
		t.Fatalf("POST /v1/invoke/ops-hygiene: %v", err)
	}
	var invBody ui.InvokeResponse
	if err := json.NewDecoder(invHTTP.Body).Decode(&invBody); err != nil {
		t.Fatalf("decode invoke body: %v", err)
	}
	if err := invHTTP.Body.Close(); err != nil {
		t.Fatalf("close invoke resp body: %v", err)
	}
	if invHTTP.StatusCode != http.StatusOK || invBody.Phase != "Succeeded" {
		t.Fatalf("sync invoke failed: status=%d resp=%+v", invHTTP.StatusCode, invBody)
	}
	if !strings.Contains(string(invBody.Output), "Cluster silences audited cleanly") {
		t.Fatalf("unexpected sync invoke output: %s", string(invBody.Output))
	}

	// Scenario 3: Mid-running cancellation via POST /api/v1/runs/{id}/cancel tears down sandbox.
	cancelEvCh, unsubCancel := st.Subscribe(ctx, store.EventFilter{})
	defer unsubCancel()

	blockTrigHTTP, err := http.Post(ts.URL+"/api/v1/policies/ops-hygiene/runs", "application/json",
		bytes.NewBufferString(`{"input":{"target":"cancel-me-target"},"dryRun":true}`))
	if err != nil {
		t.Fatalf("POST blocking run: %v", err)
	}
	var blockTrig ui.TriggerRunResponse
	if err := json.NewDecoder(blockTrigHTTP.Body).Decode(&blockTrig); err != nil {
		t.Fatalf("decode blocking trigger: %v", err)
	}
	if err := blockTrigHTTP.Body.Close(); err != nil {
		t.Fatalf("close blocking trigger body: %v", err)
	}

	select {
	case <-llmStub.blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocking run to enter LLM turn")
	}

	cancelHTTP, err := http.Post(ts.URL+"/api/v1/runs/"+blockTrig.RunID+"/cancel", "application/json", nil)
	if err != nil {
		t.Fatalf("POST cancel: %v", err)
	}
	if err := cancelHTTP.Body.Close(); err != nil {
		t.Fatalf("close cancel body: %v", err)
	}
	if cancelHTTP.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200", cancelHTTP.StatusCode)
	}

	cancelDeadline := time.After(4 * time.Second)
	for {
		select {
		case ev := <-cancelEvCh:
			if ev.RunID == blockTrig.RunID && (ev.Type == "run.cancelled" || (ev.Type == "run.updated" && strings.Contains(ev.PayloadJSON, `"Cancelled"`))) {
				goto cancelObserved
			}
		case <-cancelDeadline:
			t.Fatal("timed out waiting for Cancelled SSE event")
		}
	}
cancelObserved:

	if sess := sbProvider.latestSession(); sess == nil || !sess.closed.Load() {
		t.Fatal("expected sandbox session to be closed on mid-run cancellation")
	}
	var cancelledCR faberv1beta1.AutomationRun
	crDeadline := time.Now().Add(2 * time.Second)
	for {
		if err := k8sCl.Get(ctx, types.NamespacedName{Namespace: blockTrig.Namespace, Name: blockTrig.Name}, &cancelledCR); err != nil {
			t.Fatalf("Get cancelled CR: %v", err)
		}
		if cancelledCR.Status.Phase == faberv1beta1.RunPhaseCancelled {
			break
		}
		if time.Now().After(crDeadline) {
			t.Fatalf("cancelled CR phase = %q, want Cancelled", cancelledCR.Status.Phase)
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelledMetric := testutil.ToFloat64(metrics.RunsTotal.WithLabelValues("ops-hygiene", "Cancelled", "1", "gui")) +
		testutil.ToFloat64(metrics.RunsTotal.WithLabelValues("ops-hygiene", "Cancelled", "0", "gui"))
	if cancelledMetric != 1 {
		t.Fatalf("cancelled metric = %v, want 1", cancelledMetric)
	}

	// Scenario 4: OpenAPI 3.1 + Streamable HTTP MCP tools/call end-to-end.
	oaResp, err := http.Get(ts.URL + "/openapi.json")
	if err != nil {
		t.Fatalf("GET /openapi.json: %v", err)
	}
	var oaDoc map[string]any
	if err := json.NewDecoder(oaResp.Body).Decode(&oaDoc); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}
	if err := oaResp.Body.Close(); err != nil {
		t.Fatalf("close openapi body: %v", err)
	}
	if oaDoc["openapi"] != "3.1.0" {
		t.Fatalf("openapi version = %v, want 3.1.0", oaDoc["openapi"])
	}

	mc, err := engineMCP.NewClient(engineMCP.Config{Name: "faber", URL: ts.URL + "/mcp"})
	if err != nil {
		t.Fatalf("mcp.NewClient: %v", err)
	}
	if err := mc.Initialize(ctx); err != nil {
		t.Fatalf("mcp.Initialize: %v", err)
	}
	tools, err := mc.ListTools(ctx)
	if err != nil {
		t.Fatalf("mcp.ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "faber_invoke_ops_hygiene" {
		t.Fatalf("unexpected MCP tool list: %+v", tools)
	}
	callRes, err := mc.CallTool(ctx, "faber_invoke_ops_hygiene", json.RawMessage(`{"target":"mcp-target","dryRun":true}`))
	if err != nil {
		t.Fatalf("mcp.CallTool: %v", err)
	}
	if callRes.IsError || !strings.Contains(callRes.Content, "Cluster silences audited cleanly") {
		t.Fatalf("unexpected MCP CallTool result: %+v", callRes)
	}

	var runList faberv1beta1.AutomationRunList
	if err := k8sCl.List(ctx, &runList, client.InNamespace("faber")); err != nil {
		t.Fatalf("List AutomationRuns: %v", err)
	}
	if len(runList.Items) != 4 {
		t.Fatalf("created AutomationRuns = %d, want 4", len(runList.Items))
	}
}
