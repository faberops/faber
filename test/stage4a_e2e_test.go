package test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/engine/sandbox/sandboxtest"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/forge/github"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

var stage4aFluxKustomizationGVR = schema.GroupVersionResource{
	Group:    "kustomize.toolkit.fluxcd.io",
	Version:  "v1",
	Resource: "kustomizations",
}

type stage4aGitHubState struct {
	mu            sync.Mutex
	branches      map[string]string
	prNumber      int32
	prTitle       string
	prBody        string
	prDraft       bool
	prState       string
	prMerged      bool
	appliedLabels []string
	mutationCalls int
	archiveBytes  []byte
}

func newStage4aMockGitHub(t *testing.T, archive []byte) (*httptest.Server, *stage4aGitHubState) {
	t.Helper()
	st := &stage4aGitHubState{
		branches:     map[string]string{"main": "base4a0000000000000000000000000000000001"},
		prState:      "open",
		archiveBytes: archive,
	}

	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode stage4a github json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/67890/access_tokens":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_stage4a_e2e_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/tarball/"):
			w.Header().Set("Content-Type", "application/gzip")
			if _, err := w.Write(st.archiveBytes); err != nil {
				t.Errorf("write archive: %v", err)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/commits":
			writeJSON(w, []map[string]any{
				{
					"sha": "hist4a01",
					"commit": map[string]any{
						"message": "chore(observability): add temporary silence",
						"author":  map[string]string{"name": "Jan", "email": "jan@example.com", "date": "2026-11-02T09:00:00Z"},
					},
				},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/"):
			br := strings.TrimPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/")
			sha, ok := st.branches[br]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, map[string]any{"ref": "refs/heads/" + br, "object": map[string]string{"sha": sha}})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/git/refs":
			st.mutationCalls++
			var body struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.branches[strings.TrimPrefix(body.Ref, "refs/heads/")] = body.SHA
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"ref": body.Ref, "object": map[string]string{"sha": body.SHA}})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			st.mutationCalls++
			var gqlReq struct {
				Variables struct {
					Input struct {
						Branch struct {
							BranchName string `json:"branchName"`
						} `json:"branch"`
						ExpectedHeadOID string `json:"expectedHeadOid"`
					} `json:"input"`
				} `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			br := gqlReq.Variables.Input.Branch.BranchName
			if st.branches[br] != gqlReq.Variables.Input.ExpectedHeadOID {
				writeJSON(w, map[string]any{"errors": []map[string]string{{"message": "expectedHeadOid mismatch"}}})
				return
			}
			oid := "verified4a000000000000000000000000000001"
			st.branches[br] = oid
			writeJSON(w, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": oid,
							"url": "https://github.com/janpuc/home-ops/commit/" + oid,
							"signature": map[string]any{
								"isValid": true,
								"state":   "VALID",
							},
						},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			writeJSON(w, []any{})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			st.mutationCalls++
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Draft bool   `json:"draft"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.prNumber = 101
			st.prTitle = body.Title
			st.prBody = body.Body
			st.prDraft = body.Draft
			st.prState = "open"
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"number":   st.prNumber,
				"html_url": "https://github.com/janpuc/home-ops/pull/101",
				"state":    "open",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/issues/101/labels":
			st.mutationCalls++
			var body struct {
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.appliedLabels = append([]string(nil), body.Labels...)
			writeJSON(w, []map[string]any{{"name": "faber"}})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/101":
			resp := map[string]any{
				"number": 101,
				"state":  st.prState,
				"merged": st.prMerged,
			}
			if st.prMerged {
				resp["merged_at"] = "2026-11-28T20:00:00Z"
			}
			writeJSON(w, resp)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return srv, st
}

func llmJSONTurn(t *testing.T, model, content string) string {
	t.Helper()
	resp := map[string]any{
		"model": model,
		"choices": []map[string]any{
			{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     500,
			"completion_tokens": 60,
		},
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal llm json turn: %v", err)
	}
	return string(b)
}

func newStage4aDynamicClient(namespace string) *dynamicfake.FakeDynamicClient {
	dynScheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, map[schema.GroupVersionResource]string{
		sandbox.SandboxClaimGVR:     "SandboxClaimList",
		sandbox.SandboxGVR:          "SandboxList",
		stage4aFluxKustomizationGVR: "KustomizationList",
	})
	dyn.PrependReactor("create", "sandboxclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ca, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		rawObj, ok := ca.GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		obj := rawObj.DeepCopy()
		claimName := obj.GetName()
		sbName := claimName + "-sb"
		fqdn := sbName + "." + namespace + ".svc.cluster.local"
		if err := unstructured.SetNestedMap(obj.Object, map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			"sandbox": map[string]any{
				"name":        sbName,
				"serviceFQDN": fqdn,
			},
		}, "status"); err != nil {
			return true, nil, err
		}
		if err := dyn.Tracker().Create(sandbox.SandboxClaimGVR, obj, namespace); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
	return dyn
}

func TestStage4aEndToEndK8sWatchVerifierSignedPRLabelsAndFeedback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "stage4a-e2e.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	metrics := observability.NewMetrics()
	ghSrv, ghState := newStage4aMockGitHub(t, makeFixtureRepoTarGz(t))
	defer ghSrv.Close()

	// Primary model (3 turns) + independent verifier model (1 strict-JSON turn).
	llmSrv := makeScriptedLLMServer(t, []string{
		llmToolCallTurn(t, "s1", sandbox.ToolReadFile, map[string]any{"path": fixtureSilencesPath}),
		llmToolCallTurn(t, "s2", sandbox.ToolWriteFile, map[string]any{"path": fixtureSilencesPath, "content": fixtureSilencesAfter}),
		llmToolCallTurn(t, "s3", "submit_result", map[string]any{
			"action":        "open_pr",
			"prTitle":       "fix(observability): clean expired silence after flux failure",
			"summary":       "Removed expired renplay-backup-size-collapsed silence blocking reconciliation.",
			"rootCause":     "Expired silence entry caused Flux Kustomization failure.",
			"targetPath":    fixtureSilencesPath,
			"lesson":        "Check silences expiry before modifying alert routes.",
			"suggestedRule": "Always prune expired silences before Flux upgrade.",
		}),
		llmJSONTurn(t, "opencode-go/deepseek-v4-pro", `{"approved":true,"summary":"Verified minimal diff touching only expired silence with passing validation.","issues":[]}`),
	})
	defer llmSrv.Close()

	mockSB, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mockSB.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	llmConn, repo, pb, auto, tp := buildTier1Fixtures(llmSrv.URL, ghSrv.URL)
	pb.Name = "flux-failure-fixer"
	pb.Spec.Triggers = []faberv1beta1.PlaybookTrigger{
		{
			Name: "flux-ks-ready-false",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
				Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"kind": "Kustomization", "namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "path": "` + fixtureSilencesPath + `"}`,
			},
		},
	}
	pb.Spec.Actions = []faberv1beta1.PlaybookAction{
		{
			Name:    "open-verified-labeled-pr",
			Kind:    faberv1beta1.ActionKindOpenPR,
			Ceiling: faberv1beta1.TrustLevelAITL,
			Draft:   true,
			Labels:  []string{"faber", "flux-fix"},
		},
	}
	pb.Spec.Routes = []faberv1beta1.PlaybookRoute{
		{
			Name:   "open-verified-labeled-pr",
			When:   `output.action == "open_pr"`,
			Action: "open-verified-labeled-pr",
		},
	}
	auto.Name = "flux-failure-fixer"
	auto.Spec.PlaybookRef = &faberv1beta1.LocalObjectRef{Name: "flux-failure-fixer"}
	auto.Spec.Trust = faberv1beta1.TrustLevelAITL
	auto.Spec.Overrides.VerifierModel = "opencode-go/deepseek-v4-pro"
	auto.Spec.Overrides.DedupeKey = `input.kind + "/" + input.namespace + "/" + input.name`
	auto.Status.Trust = []faberv1beta1.ActionTrustStatus{
		{Action: "open-verified-labeled-pr", Earned: faberv1beta1.TrustLevelAITL},
	}
	tp.Spec.DefaultCeiling = faberv1beta1.TrustLevelAITL

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.Repository{}, &faberv1beta1.Playbook{}, &faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
				Data:       map[string][]byte{"privateKey": generateTestGitHubAppPEM(t)},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
			},
			llmConn, repo, pb, auto, tp,
		).
		Build()

	dynClient := newStage4aDynamicClient("faber")
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "kustomize.toolkit.fluxcd.io", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}, meta.RESTScopeNamespace)

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	watchMgr, err := trigger.NewK8sWatchManager(trigger.K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
		Store:         st,
		CEL:           celEval,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}

	autoRec := &controller.AutomationReconciler{
		Client:     k8sClient,
		Scheme:     scheme,
		RESTMapper: mapper,
		CEL:        celEval,
		K8sWatch:   watchMgr,
	}
	if _, err := autoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "flux-failure-fixer"}}); err != nil {
		t.Fatalf("reconcile Automation: %v", err)
	}

	watchDone := make(chan error, 1)
	go func() { watchDone <- watchMgr.Start(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if watchMgr.WaitForSync(ctx) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Healthy Kustomization added -> transitions to Ready=False -> K8sWatchTrigger creates RemediationRun.
	ks := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":      "observability-silences",
				"namespace": "flux-system",
				"uid":       "ks-uid-4a",
			},
			"status": map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			},
		},
	}
	if _, err := dynClient.Resource(stage4aFluxKustomizationGVR).Namespace("flux-system").Create(ctx, ks, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create healthy ks: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	ksFailing := ks.DeepCopy()
	if err := unstructured.SetNestedSlice(ksFailing.Object, []any{
		map[string]any{"type": "Ready", "status": "False", "message": "kustomize apply failed"},
	}, "status", "conditions"); err != nil {
		t.Fatalf("set failing condition: %v", err)
	}
	if _, err := dynClient.Resource(stage4aFluxKustomizationGVR).Namespace("flux-system").Update(ctx, ksFailing, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update ks Ready=False: %v", err)
	}

	var triggeredRun *faberv1beta1.AutomationRun
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		var list faberv1beta1.AutomationRunList
		if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(list.Items) == 1 {
			triggeredRun = list.Items[0].DeepCopy()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if triggeredRun == nil {
		t.Fatal("timed out waiting for K8sWatchManager to create AutomationRun")
	}
	if triggeredRun.Spec.TriggerSource != "kubernetes" || triggeredRun.Spec.DedupeKey != "Kustomization/flux-system/observability-silences" {
		t.Fatalf("unexpected triggered run spec: %+v", triggeredRun.Spec)
	}

	// 2. Reconcile triggered run through Tier 1 sandbox -> diff gate -> verifier -> signed draft PR with labels.
	runRec := &controller.AutomationRunReconciler{
		Client:                      k8sClient,
		Scheme:                      scheme,
		DynamicClient:               dynClient,
		Store:                       st,
		Metrics:                     metrics,
		CEL:                         celEval,
		DiffEvaluator:               policy.NewEvaluator(metrics),
		SandboxEndpointResolver:     mockSB.EndpointResolver(),
		AllowPrivateToolsForTesting: true,
		Assembler: &gitopscontext.Assembler{
			K8sReader: k8sClient,
			Store:     st,
		},
	}
	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: triggeredRun.Name}}); err != nil {
		t.Fatalf("reconcile AutomationRun: %v", err)
	}

	var completed faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: triggeredRun.Name}, &completed); err != nil {
		t.Fatalf("get completed run: %v", err)
	}
	if completed.Status.Phase != faberv1beta1.RunPhaseSucceeded || completed.Status.PR == nil {
		t.Fatalf("expected Succeeded run with PR, got phase=%q err=%q pr=%+v", completed.Status.Phase, completed.Status.Error, completed.Status.PR)
	}
	if completed.Status.PR.Number != 101 || !completed.Status.PR.Verified || completed.Status.PR.State != faberv1beta1.PullRequestStateOpen {
		t.Fatalf("unexpected PR status: %+v", completed.Status.PR)
	}

	ghState.mu.Lock()
	gotDraft := ghState.prDraft
	gotLabels := append([]string(nil), ghState.appliedLabels...)
	gotBody := ghState.prBody
	ghState.mu.Unlock()
	if !gotDraft {
		t.Fatal("expected draft=true on created PR")
	}
	if len(gotLabels) != 2 || gotLabels[0] != "faber" || gotLabels[1] != "flux-fix" {
		t.Fatalf("unexpected PR labels: %v", gotLabels)
	}
	if !strings.Contains(gotBody, "## Independent Verifier") || !strings.Contains(gotBody, "Verified minimal diff") {
		t.Fatalf("PR body missing Independent Verifier section:\n%s", gotBody)
	}

	storedRun, err := st.GetRun(ctx, completed.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if storedRun.ModelVerifier != "opencode-go/deepseek-v4-pro" {
		t.Fatalf("storedRun.ModelVerifier = %q, want opencode-go/deepseek-v4-pro", storedRun.ModelVerifier)
	}

	// 3. Simulate human closing PR #101 without merging, run PRFeedbackSyncer, verify store + CR + SSE + Layer 3 history.
	ghState.mu.Lock()
	ghState.prState = "closed"
	ghState.prMerged = false
	ghState.mu.Unlock()

	syncer, err := github.NewPRFeedbackSyncer(github.PRFeedbackSyncerConfig{
		Store:     st,
		K8sClient: k8sClient,
		Metrics:   metrics,
		Interval:  github.DefaultPRSyncInterval,
	})
	if err != nil {
		t.Fatalf("NewPRFeedbackSyncer: %v", err)
	}
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("PRFeedbackSyncer.SyncOnce: %v", err)
	}

	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: triggeredRun.Name}, &completed); err != nil {
		t.Fatalf("get synced run CR: %v", err)
	}
	if completed.Status.PR.State != faberv1beta1.PullRequestStateClosed {
		t.Fatalf("expected CR status.pr.state=closed after feedback sync, got %q", completed.Status.PR.State)
	}

	history, err := st.ListRecentByDedupeKey(ctx, "flux-failure-fixer", triggeredRun.Spec.DedupeKey, 5)
	if err != nil {
		t.Fatalf("ListRecentByDedupeKey: %v", err)
	}
	if len(history) != 1 || history[0].PRState != "closed" || history[0].PRNumber != 101 {
		t.Fatalf("expected Layer 3 history with prState=closed, got %+v", history)
	}

	asm := &gitopscontext.Assembler{K8sReader: k8sClient, Store: st}
	assembled, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Automation: auto,
		Playbook:   pb,
		Run: &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Name: "next-run", Namespace: "faber"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: "flux-failure-fixer"},
				TriggerSource: "kubernetes",
				DedupeKey:     triggeredRun.Spec.DedupeKey,
			},
		},
	})
	if err != nil {
		t.Fatalf("Assembler.Assemble: %v", err)
	}
	if !strings.Contains(assembled.UserMessage, "pr=#101(closed)") {
		t.Fatalf("Layer 3 context missing synced closed PR state:\n%s", assembled.UserMessage)
	}

	// Verify verifier + feedback SSE events and verifier token metrics.
	events, err := st.ListEvents(ctx, store.EventFilter{RunID: completed.Status.TranscriptRef})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	evTypes := map[string]bool{}
	for _, ev := range events {
		evTypes[ev.Type] = true
	}
	for _, want := range []string{"run.verifying", "verifier.completed", "pr.state_changed"} {
		if !evTypes[want] {
			t.Fatalf("missing expected SSE event %q", want)
		}
	}

	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	if v := counterValue(mfs, "faber_tokens_total", map[string]string{
		"policy": "flux-failure-fixer", "model": "opencode-go/deepseek-v4-pro", "kind": "input",
	}); v != 500 {
		t.Fatalf("verifier input tokens metric = %v, want 500", v)
	}

	cancel()
	if err := <-watchDone; err != nil {
		t.Fatalf("watchMgr.Start error: %v", err)
	}
}

func TestStage4aVerifierRejectionBlocksPRMutation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "stage4a-rej.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	metrics := observability.NewMetrics()
	ghSrv, ghState := newStage4aMockGitHub(t, makeFixtureRepoTarGz(t))
	defer ghSrv.Close()

	llmSrv := makeScriptedLLMServer(t, []string{
		llmToolCallTurn(t, "r1", sandbox.ToolWriteFile, map[string]any{"path": fixtureSilencesPath, "content": fixtureSilencesAfter}),
		llmToolCallTurn(t, "r2", "submit_result", map[string]any{"action": "open_pr", "summary": "Cleanup silences"}),
		llmJSONTurn(t, "opencode-go/deepseek-v4-pro", `{"approved":false,"summary":"Diff omits rationale comment.","issues":["missing inline Note comment"]}`),
	})
	defer llmSrv.Close()

	mockSB, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mockSB.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	llmConn, repo, pb, auto, tp := buildTier1Fixtures(llmSrv.URL, ghSrv.URL)
	pb.Spec.Actions[0].Ceiling = faberv1beta1.TrustLevelAITL
	auto.Spec.Trust = faberv1beta1.TrustLevelAITL
	auto.Spec.Overrides.VerifierModel = "opencode-go/deepseek-v4-pro"
	auto.Status.Trust = []faberv1beta1.ActionTrustStatus{
		{Action: "open-pr", Earned: faberv1beta1.TrustLevelAITL},
	}
	tp.Spec.DefaultCeiling = faberv1beta1.TrustLevelAITL

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "rej-run", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "manual",
			DedupeKey:     "observability/silences",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"path":"` + fixtureSilencesPath + `"}`)},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
				Data:       map[string][]byte{"privateKey": generateTestGitHubAppPEM(t)},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
			},
			llmConn, repo, pb, auto, tp, run,
		).
		Build()

	rec := &controller.AutomationRunReconciler{
		Client:                      k8sClient,
		Scheme:                      scheme,
		DynamicClient:               newStage4aDynamicClient("faber"),
		Store:                       st,
		Metrics:                     metrics,
		DiffEvaluator:               policy.NewEvaluator(metrics),
		SandboxEndpointResolver:     mockSB.EndpointResolver(),
		AllowPrivateToolsForTesting: true,
		Assembler:                   &gitopscontext.Assembler{K8sReader: k8sClient, Store: st},
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "rej-run"}}); err != nil {
		t.Fatalf("reconcile rejected run: %v", err)
	}

	var got faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "rej-run"}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseFailed || got.Status.PR != nil {
		t.Fatalf("expected Failed run with nil PR, got phase=%q pr=%+v", got.Status.Phase, got.Status.PR)
	}
	if !strings.Contains(got.Status.Error, "missing inline Note comment") {
		t.Fatalf("expected verifier issues in run error, got %q", got.Status.Error)
	}

	ghState.mu.Lock()
	mutations := ghState.mutationCalls
	ghState.mu.Unlock()
	if mutations != 0 {
		t.Fatalf("expected 0 GitHub mutations when verifier rejects, got %d", mutations)
	}

	if cond := meta.FindStatusCondition(got.Status.Conditions, "Ready"); cond == nil || cond.Reason != "VerifierRejected" {
		t.Fatalf("expected Ready condition Reason=VerifierRejected, got %+v", cond)
	}
	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	if v := counterValue(mfs, "faber_runs_total", map[string]string{
		"policy": "ops-hygiene", "phase": "Failed",
	}); v != 1 {
		t.Fatalf("faber_runs_total{phase=Failed} = %v, want 1", v)
	}
}

func TestStage4aCRDsPoliciesAndRBACManifests(t *testing.T) {
	// 1. Verify config/crd/bases/, deploy/home-ops/faber/crds/, and charts/faber/crds/ are identical and strictly faberops.dev.
	crdFiles := []string{
		"faberops.dev_automationruns.yaml",
		"faberops.dev_automations.yaml",
		"faberops.dev_connectors.yaml",
		"faberops.dev_playbooks.yaml",
		"faberops.dev_repositories.yaml",
		"faberops.dev_targetclusters.yaml",
		"faberops.dev_trustpolicies.yaml",
	}
	for _, f := range crdFiles {
		src, err := os.ReadFile(filepath.Join("..", "config", "crd", "bases", f))
		if err != nil {
			t.Fatalf("read config CRD %s: %v", f, err)
		}
		dst, err := os.ReadFile(filepath.Join("..", "deploy", "home-ops", "faber", "crds", f))
		if err != nil {
			t.Fatalf("read deploy CRD %s: %v", f, err)
		}
		if !bytes.Equal(src, dst) {
			t.Fatalf("CRD %s differs between config/crd/bases and deploy/home-ops/faber/crds", f)
		}
		chartDst, err := os.ReadFile(filepath.Join("..", "charts", "faber", "crds", f))
		if err != nil {
			t.Fatalf("read chart CRD %s: %v", f, err)
		}
		if !bytes.Equal(src, chartDst) {
			t.Fatalf("CRD %s differs between config/crd/bases and charts/faber/crds", f)
		}
		if !strings.Contains(string(src), "group: faberops.dev") || strings.Contains(string(src), "faber.home-operations.com") {
			t.Fatalf("CRD %s must belong strictly to group faberops.dev", f)
		}
	}

	llmRaw, err := os.ReadFile(filepath.Join("..", "config", "samples", "connector-llm.yaml"))
	if err != nil {
		t.Fatalf("read connector-llm.yaml: %v", err)
	}
	var defaultLLM faberv1beta1.Connector
	if err := sigsyaml.UnmarshalStrict(llmRaw, &defaultLLM); err != nil {
		t.Fatalf("unmarshal connector-llm.yaml: %v", err)
	}
	if defaultLLM.Spec.Config["verifierModel"] != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("default-llm verifierModel = %q, want minimax/MiniMax-M3.1-Flash", defaultLLM.Spec.Config["verifierModel"])
	}

	// 2. Verify policies match samples, are suspended: true, and all CEL expressions compile.
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	policyPairs := [][2]string{
		{"../deploy/home-ops/faber/policies/flux-failure-fixer.yaml", "../config/samples/flux-failure-fixer-policy.yaml"},
		{"../deploy/home-ops/faber/policies/renovate-cochange-fixer.yaml", "../config/samples/renovate-cochange-fixer-policy.yaml"},
	}
	for _, pair := range policyPairs {
		deployBytes, err := os.ReadFile(pair[0])
		if err != nil {
			t.Fatalf("read %s: %v", pair[0], err)
		}
		sampleBytes, err := os.ReadFile(pair[1])
		if err != nil {
			t.Fatalf("read %s: %v", pair[1], err)
		}
		if !bytes.Equal(deployBytes, sampleBytes) {
			t.Fatalf("policy mismatch between %s and %s", pair[0], pair[1])
		}
		if strings.Contains(string(deployBytes), "faber.home-operations.com") {
			t.Fatalf("%s references forbidden domain faber.home-operations.com", pair[0])
		}

		docs, err := splitYAMLDocuments(deployBytes)
		if err != nil {
			t.Fatalf("split YAML %s: %v", pair[0], err)
		}
		var (
			pb   *faberv1beta1.Playbook
			auto *faberv1beta1.Automation
		)
		for _, doc := range docs {
			var hdr struct {
				Kind string `json:"kind"`
			}
			if err := sigsyaml.Unmarshal(doc, &hdr); err != nil {
				t.Fatalf("unmarshal hdr %s: %v", pair[0], err)
			}
			switch hdr.Kind {
			case "Playbook":
				var p faberv1beta1.Playbook
				if err := sigsyaml.UnmarshalStrict(doc, &p); err != nil {
					t.Fatalf("unmarshal Playbook %s: %v", pair[0], err)
				}
				pb = &p
			case "Automation":
				var a faberv1beta1.Automation
				if err := sigsyaml.UnmarshalStrict(doc, &a); err != nil {
					t.Fatalf("unmarshal Automation %s: %v", pair[0], err)
				}
				auto = &a
			}
		}
		if pb == nil || auto == nil {
			t.Fatalf("%s must contain both Playbook and Automation", pair[0])
		}
		if !auto.Spec.Suspended {
			t.Fatalf("%s Automation must default to suspended: true", pair[0])
		}
		if auto.Spec.Overrides != nil && auto.Spec.Overrides.DedupeKey != "" {
			if err := celEval.ValidateDedupeKey(auto.Spec.Overrides.DedupeKey); err != nil {
				t.Fatalf("%s invalid dedupeKey CEL: %v", pair[0], err)
			}
		}
		for i, trig := range pb.Spec.Triggers {
			if trig.Kubernetes != nil {
				if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, nil, celEval); err != nil {
					t.Fatalf("%s trigger[%d] invalid: %v", pair[0], i, err)
				}
			}
			if trig.Webhook != nil {
				if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
					t.Fatalf("%s webhook[%d] match invalid: %v", pair[0], i, err)
				}
				if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
					t.Fatalf("%s webhook[%d] input invalid: %v", pair[0], i, err)
				}
			}
		}
		for i, route := range pb.Spec.Routes {
			if err := celEval.ValidateRouteWhen(route.When); err != nil {
				t.Fatalf("%s route[%d] when invalid: %v", pair[0], i, err)
			}
		}
	}

	// 3. Verify RBAC manifests include least-privilege Flux watch rules and never grant cluster-wide Secrets.
	for _, rbacPath := range []string{"../config/rbac/role.yaml", "../deploy/home-ops/faber/rbac.yaml"} {
		raw, err := os.ReadFile(rbacPath)
		if err != nil {
			t.Fatalf("read %s: %v", rbacPath, err)
		}
		text := string(raw)
		for _, want := range []string{"kustomize.toolkit.fluxcd.io", "kustomizations", "helm.toolkit.fluxcd.io", "helmreleases"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s missing required Flux RBAC entry %q", rbacPath, want)
			}
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				break
			}
			if doc["kind"] == "ClusterRole" {
				rules, ok := doc["rules"].([]any)
				if !ok {
					continue
				}
				for _, r := range rules {
					rm, ok := r.(map[string]any)
					if !ok {
						continue
					}
					resources, ok := rm["resources"].([]any)
					if !ok {
						continue
					}
					for _, res := range resources {
						if res == "secrets" || res == "configmaps" {
							t.Fatalf("%s ClusterRole must never grant cluster-wide access to %v", rbacPath, res)
						}
					}
				}
			}
		}
	}
}
