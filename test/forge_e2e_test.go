package test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/engine/sandbox/sandboxtest"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

func TestTier1EndToEndGitLabAndForgejoWithoutGitHub(t *testing.T) {
	t.Parallel()

	archive := makeFixtureRepoTarGz(t)

	writeJSON := func(t *testing.T, w http.ResponseWriter, v any) {
		t.Helper()
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	t.Run("gitlab tier1 diff to merge request", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "gitlab-e2e.db")})
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := st.Close(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		})

		const glToken = "glpat-e2e-tier1-token"
		var (
			mu         sync.Mutex
			branches   = map[string]string{"main": "glbase1111111111111111111111111111111111"}
			commits    int
			mrCreates  int
			gotLabels  string
			gotMRTitle string
		)
		glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Header.Get("PRIVATE-TOKEN") != glToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			esc := r.URL.EscapedPath()
			const prefix = "/api/v4/projects/platform%2Fhome-ops"
			if !strings.HasPrefix(esc, prefix) {
				http.Error(w, "unexpected path: "+esc, http.StatusNotFound)
				return
			}
			sub := strings.TrimPrefix(esc, prefix)
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(sub, "/repository/branches/"):
				br := strings.ReplaceAll(strings.TrimPrefix(sub, "/repository/branches/"), "%2F", "/")
				sha, ok := branches[br]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSON(t, w, map[string]any{"name": br, "commit": map[string]string{"id": sha}})
			case r.Method == http.MethodPost && sub == "/repository/branches":
				var body struct {
					Branch string `json:"branch"`
					Ref    string `json:"ref"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				branches[body.Branch] = branches[body.Ref]
				w.WriteHeader(http.StatusCreated)
				writeJSON(t, w, map[string]any{"name": body.Branch})
			case r.Method == http.MethodGet && sub == "/repository/archive.tar.gz":
				w.Header().Set("Content-Type", "application/gzip")
				if _, err := w.Write(archive); err != nil {
					t.Errorf("write archive: %v", err)
				}
			case r.Method == http.MethodGet && sub == "/repository/commits":
				writeJSON(t, w, []map[string]any{{
					"id":           "glbase1111111111111111111111111111111111",
					"message":      "chore: initial silences",
					"author_name":  "Jan",
					"author_email": "jan@example.com",
					"created_at":   "2026-11-28T09:00:00Z",
				}})
			case r.Method == http.MethodPost && sub == "/repository/commits":
				commits++
				w.WriteHeader(http.StatusCreated)
				writeJSON(t, w, map[string]string{"id": "glcommit00000000000000000000000000000001"})
			case r.Method == http.MethodGet && sub == "/merge_requests":
				writeJSON(t, w, []any{})
			case r.Method == http.MethodPost && sub == "/merge_requests":
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mrCreates++
				if v, ok := body["labels"].(string); ok {
					gotLabels = v
				}
				if v, ok := body["title"].(string); ok {
					gotMRTitle = v
				}
				w.WriteHeader(http.StatusCreated)
				writeJSON(t, w, map[string]any{
					"iid":     9,
					"web_url": "https://gitlab.example.com/platform/home-ops/-/merge_requests/9",
					"state":   "opened",
				})
			default:
				http.Error(w, "unhandled: "+r.Method+" "+sub, http.StatusNotFound)
			}
		}))
		t.Cleanup(glSrv.Close)

		llmSrv := makeScriptedLLMServer(t, []string{
			llmToolCallTurn(t, "c1", sandbox.ToolReadFile, map[string]any{"path": fixtureSilencesPath}),
			llmToolCallTurn(t, "c2", sandbox.ToolWriteFile, map[string]any{"path": fixtureSilencesPath, "content": fixtureSilencesAfter}),
			llmToolCallTurn(t, "c3", "submit_result", map[string]any{
				"action":     "open_pr",
				"prTitle":    "chore(observability): remove expired silence",
				"summary":    "Removed expired Alertmanager silence.",
				"rootCause":  "Silence expired on 2026-11-09T12:00:00Z.",
				"targetPath": fixtureSilencesPath,
			}),
		})
		t.Cleanup(llmSrv.Close)
		mockSB, err := sandboxtest.NewMockSandboxd(t.TempDir())
		if err != nil {
			t.Fatalf("NewMockSandboxd: %v", err)
		}
		t.Cleanup(mockSB.Close)
		metrics := observability.NewMetrics()

		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatalf("add corev1: %v", err)
		}
		if err := faberv1beta1.AddToScheme(scheme); err != nil {
			t.Fatalf("add faberv1beta1: %v", err)
		}

		llmConn, _, pb, auto, tp := buildTier1Fixtures(llmSrv.URL, glSrv.URL)
		auto.Spec.RepositoryRefs = []faberv1beta1.LocalObjectRef{{Name: "gitlab-home-ops"}}
		pb.Spec.Actions[0].Draft = true
		pb.Spec.Actions[0].Labels = []string{"type/automation", "faber"}

		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Name: "gitlab-home-ops", Namespace: "faber", Generation: 1},
			Spec: faberv1beta1.RepositorySpec{
				Kind: faberv1beta1.RepositoryKindGitOps,
				URL:  "https://gitlab.example.com/platform/home-ops",
				Forge: faberv1beta1.ForgeConfig{
					Provider:       faberv1beta1.ForgeProviderGitLab,
					BaseURL:        glSrv.URL,
					Owner:          "platform",
					Repo:           "home-ops",
					DefaultBranch:  "main",
					BranchPrefix:   "agent/",
					TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "gitlab-pat", Key: "token"},
				},
				Validator: &faberv1beta1.RepositoryValidator{
					Mode:               faberv1beta1.ValidatorModeImage,
					SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator"},
					Command:            []string{"test -f " + fixtureSilencesPath},
				},
			},
		}
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Name: "gitlab-run-1", Namespace: "faber"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "cron",
				DedupeKey:     "observability/silences",
				Input:         &apiextensionsv1.JSON{Raw: []byte(`{"path":"` + fixtureSilencesPath + `"}`)},
			},
		}

		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&faberv1beta1.Repository{}, &faberv1beta1.Playbook{}, &faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
			WithObjects(
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "gitlab-pat", Namespace: "faber"},
					Data:       map[string][]byte{"token": []byte(glToken)},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
					Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
				},
				llmConn, repo, pb, auto, tp, run,
			).
			Build()

		repoRec := &controller.RepositoryReconciler{Client: k8sClient, Scheme: scheme}
		if _, err := repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "gitlab-home-ops"}}); err != nil {
			t.Fatalf("RepositoryReconciler: %v", err)
		}
		var gotRepo faberv1beta1.Repository
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "gitlab-home-ops"}, &gotRepo); err != nil {
			t.Fatalf("get repo: %v", err)
		}
		if !gotRepo.Status.Ready {
			t.Fatalf("expected GitLab Repository Ready=true, got %+v", gotRepo.Status)
		}

		celEval, err := trigger.NewCELEvaluator()
		if err != nil {
			t.Fatalf("NewCELEvaluator: %v", err)
		}
		rec := &controller.AutomationRunReconciler{
			Client:                      k8sClient,
			Scheme:                      scheme,
			DynamicClient:               newDynamicWithSandboxReady("faber"),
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
		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "gitlab-run-1"}}); err != nil {
			t.Fatalf("reconcile gitlab run: %v", err)
		}

		var gotRun faberv1beta1.AutomationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "gitlab-run-1"}, &gotRun); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
			t.Fatalf("run phase=%q err=%q", gotRun.Status.Phase, gotRun.Status.Error)
		}
		if gotRun.Status.PR == nil || gotRun.Status.PR.Number != 9 || gotRun.Status.PR.State != faberv1beta1.PullRequestStateOpen {
			t.Fatalf("unexpected GitLab MR status: %+v", gotRun.Status.PR)
		}
		if gotRun.Status.PR.Branch != "agent/ops-hygiene/observability-silences" {
			t.Fatalf("unexpected MR branch: %q", gotRun.Status.PR.Branch)
		}
		mu.Lock()
		if commits != 1 || mrCreates != 1 || gotLabels != "type/automation,faber" || !strings.HasPrefix(gotMRTitle, "Draft: ") {
			t.Fatalf("unexpected GitLab calls: commits=%d creates=%d labels=%q title=%q", commits, mrCreates, gotLabels, gotMRTitle)
		}
		mu.Unlock()
	})

	t.Run("forgejo tier1 diff to pull request", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "forgejo-e2e.db")})
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := st.Close(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		})

		const fjToken = "fj-e2e-tier1-token"
		var (
			mu        sync.Mutex
			branches  = map[string]string{"main": "fjbase1111111111111111111111111111111111"}
			commits   int
			prCreates int
		)
		fjSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Header.Get("Authorization") != "token "+fjToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			const prefix = "/api/v1/repos/homelab/home-ops"
			if !strings.HasPrefix(r.URL.Path, prefix) {
				http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
				return
			}
			sub := strings.TrimPrefix(r.URL.Path, prefix)
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(sub, "/branches/"):
				br := strings.TrimPrefix(sub, "/branches/")
				sha, ok := branches[br]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSON(t, w, map[string]any{"name": br, "commit": map[string]string{"id": sha}})
			case r.Method == http.MethodPost && sub == "/branches":
				var body struct {
					NewBranchName string `json:"new_branch_name"`
					OldBranchName string `json:"old_branch_name"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				branches[body.NewBranchName] = branches[body.OldBranchName]
				w.WriteHeader(http.StatusCreated)
				writeJSON(t, w, map[string]any{"name": body.NewBranchName})
			case r.Method == http.MethodGet && strings.HasPrefix(sub, "/archive/"):
				w.Header().Set("Content-Type", "application/gzip")
				if _, err := w.Write(archive); err != nil {
					t.Errorf("write archive: %v", err)
				}
			case r.Method == http.MethodGet && sub == "/commits":
				writeJSON(t, w, []map[string]any{})
			case r.Method == http.MethodGet && strings.HasPrefix(sub, "/contents/"):
				writeJSON(t, w, map[string]string{"sha": "existing-blob-sha"})
			case r.Method == http.MethodPost && sub == "/contents":
				commits++
				w.WriteHeader(http.StatusCreated)
				writeJSON(t, w, map[string]any{"commit": map[string]string{"sha": "fjcommit00000000000000000000000000000001"}})
			case r.Method == http.MethodGet && sub == "/pulls":
				writeJSON(t, w, []any{})
			case r.Method == http.MethodPost && sub == "/pulls":
				prCreates++
				w.WriteHeader(http.StatusCreated)
				writeJSON(t, w, map[string]any{
					"number":   14,
					"html_url": "https://git.internal.example/homelab/home-ops/pulls/14",
					"state":    "open",
				})
			default:
				http.Error(w, "unhandled: "+r.Method+" "+sub, http.StatusNotFound)
			}
		}))
		t.Cleanup(fjSrv.Close)

		llmSrv := makeScriptedLLMServer(t, []string{
			llmToolCallTurn(t, "c1", sandbox.ToolReadFile, map[string]any{"path": fixtureSilencesPath}),
			llmToolCallTurn(t, "c2", sandbox.ToolWriteFile, map[string]any{"path": fixtureSilencesPath, "content": fixtureSilencesAfter}),
			llmToolCallTurn(t, "c3", "submit_result", map[string]any{
				"action":     "open_pr",
				"prTitle":    "chore(observability): remove expired silence",
				"summary":    "Removed expired Alertmanager silence.",
				"rootCause":  "Silence expired on 2026-11-09T12:00:00Z.",
				"targetPath": fixtureSilencesPath,
			}),
		})
		t.Cleanup(llmSrv.Close)
		mockSB, err := sandboxtest.NewMockSandboxd(t.TempDir())
		if err != nil {
			t.Fatalf("NewMockSandboxd: %v", err)
		}
		t.Cleanup(mockSB.Close)
		metrics := observability.NewMetrics()

		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatalf("add corev1: %v", err)
		}
		if err := faberv1beta1.AddToScheme(scheme); err != nil {
			t.Fatalf("add faberv1beta1: %v", err)
		}

		llmConn, _, pb, auto, tp := buildTier1Fixtures(llmSrv.URL, fjSrv.URL)
		auto.Spec.RepositoryRefs = []faberv1beta1.LocalObjectRef{{Name: "forgejo-home-ops"}}

		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Name: "forgejo-home-ops", Namespace: "faber", Generation: 1},
			Spec: faberv1beta1.RepositorySpec{
				Kind: faberv1beta1.RepositoryKindGitOps,
				URL:  "https://git.internal.example/homelab/home-ops",
				Forge: faberv1beta1.ForgeConfig{
					Provider:       faberv1beta1.ForgeProviderForgejo,
					BaseURL:        fjSrv.URL,
					Owner:          "homelab",
					Repo:           "home-ops",
					DefaultBranch:  "main",
					BranchPrefix:   "agent/",
					TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "forgejo-pat", Key: "token"},
				},
				Validator: &faberv1beta1.RepositoryValidator{
					Mode:               faberv1beta1.ValidatorModeImage,
					SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator"},
					Command:            []string{"test -f " + fixtureSilencesPath},
				},
			},
		}
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Name: "forgejo-run-1", Namespace: "faber"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "cron",
				DedupeKey:     "observability/silences",
				Input:         &apiextensionsv1.JSON{Raw: []byte(`{"path":"` + fixtureSilencesPath + `"}`)},
			},
		}

		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&faberv1beta1.Repository{}, &faberv1beta1.Playbook{}, &faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
			WithObjects(
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "forgejo-pat", Namespace: "faber"},
					Data:       map[string][]byte{"token": []byte(fjToken)},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
					Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
				},
				llmConn, repo, pb, auto, tp, run,
			).
			Build()

		repoRec := &controller.RepositoryReconciler{Client: k8sClient, Scheme: scheme}
		if _, err := repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "forgejo-home-ops"}}); err != nil {
			t.Fatalf("RepositoryReconciler: %v", err)
		}
		var gotRepo faberv1beta1.Repository
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "forgejo-home-ops"}, &gotRepo); err != nil {
			t.Fatalf("get repo: %v", err)
		}
		if !gotRepo.Status.Ready {
			t.Fatalf("expected Forgejo Repository Ready=true, got %+v", gotRepo.Status)
		}

		celEval, err := trigger.NewCELEvaluator()
		if err != nil {
			t.Fatalf("NewCELEvaluator: %v", err)
		}
		rec := &controller.AutomationRunReconciler{
			Client:                      k8sClient,
			Scheme:                      scheme,
			DynamicClient:               newDynamicWithSandboxReady("faber"),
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
		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "forgejo-run-1"}}); err != nil {
			t.Fatalf("reconcile forgejo run: %v", err)
		}

		var gotRun faberv1beta1.AutomationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "forgejo-run-1"}, &gotRun); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
			t.Fatalf("run phase=%q err=%q", gotRun.Status.Phase, gotRun.Status.Error)
		}
		if gotRun.Status.PR == nil || gotRun.Status.PR.Number != 14 || gotRun.Status.PR.State != faberv1beta1.PullRequestStateOpen {
			t.Fatalf("unexpected Forgejo PR status: %+v", gotRun.Status.PR)
		}
		mu.Lock()
		if commits != 1 || prCreates != 1 {
			t.Fatalf("unexpected Forgejo calls: commits=%d creates=%d", commits, prCreates)
		}
		mu.Unlock()
	})
}
