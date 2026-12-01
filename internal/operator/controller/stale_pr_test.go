package controller

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge/github"
	"github.com/faberops/faber/internal/store"
)

func generateStaleTestPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func TestStalePRAutoCleanupOnNoopAndDryRunProtection(t *testing.T) {
	ctx := context.Background()
	pemBytes := generateStaleTestPEM(t)

	var (
		mu             sync.Mutex
		postedComments []string
		closedPRs      []int
	)
	resetMock := func() {
		mu.Lock()
		defer mu.Unlock()
		postedComments = nil
		closedPRs = nil
	}
	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_stale_pr_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/issues/42/comments":
			var body struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			postedComments = append(postedComments, body.Body)
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": 1, "body": body.Body})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/janpuc/home-ops/pulls/42":
			var body struct {
				State string `json:"state"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if body.State == "closed" {
				closedPRs = append(closedPRs, 42)
			}
			writeJSON(w, map[string]any{"number": 42, "state": body.State})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runScenario := func(t *testing.T, closeStalePRs, dryRun bool, output string, diff *sandbox.DiffResult) (*store.SQLiteStore, *observability.Metrics, *faberv1alpha1.RemediationRun) {
		t.Helper()
		resetMock()
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "stale.db")})
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := st.Close(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		})

		finished := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
		if err := st.CreateRun(ctx, &store.Run{
			ID:         "prev-open-run",
			Namespace:  "faber",
			Name:       "prev-open-run",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			DedupeKey:  "observability/silences",
			Phase:      string(faberv1alpha1.RunPhaseSucceeded),
			PRNumber:   42,
			PRBranch:   "agent/ops-hygiene/observability-silences",
			PRURL:      "https://github.com/janpuc/home-ops/pull/42",
			PRState:    string(faberv1alpha1.PullRequestStateOpen),
			StartedAt:  finished.Add(-time.Minute),
			FinishedAt: &finished,
		}); err != nil {
			t.Fatalf("seed open PR run: %v", err)
		}

		scheme := newControllerScheme(t)
		llmSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "faber-llm", Namespace: "faber"},
			Data:       map[string][]byte{"apiKey": []byte("sk-test")},
		}
		ghSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "faber-gh", Namespace: "faber"},
			Data:       map[string][]byte{"pem": pemBytes},
		}
		repo := &faberv1alpha1.GitOpsRepository{
			ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
			Spec: faberv1alpha1.GitOpsRepositorySpec{
				GitHub: &faberv1alpha1.GitHubConfig{
					Owner:               "janpuc",
					Repo:                "home-ops",
					DefaultBranch:       "main",
					BranchPrefix:        "agent/",
					AppID:               12345,
					InstallationID:      999,
					PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-gh", Key: "pem"},
					APIBaseURL:          srv.URL,
				},
			},
		}
		pol := &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				Model: faberv1alpha1.ModelConfig{
					Primary: "deepseek",
					EndpointRef: &faberv1alpha1.ModelEndpointConfig{
						BaseURL:         "http://litellm",
						APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-llm", Key: "apiKey"},
					},
				},
				Policy: faberv1alpha1.ExecutionPolicy{
					CloseStalePRs: closeStalePRs,
				},
				SystemPrompt: "Check silences.",
			},
		}
		prevCR := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{Name: "prev-open-run", Namespace: "faber"},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "cron",
				DedupeKey:     "observability/silences",
			},
			Status: faberv1alpha1.RemediationRunStatus{
				Phase: faberv1alpha1.RunPhaseSucceeded,
				PR: &faberv1alpha1.PullRequestStatus{
					Number: 42,
					Branch: "agent/ops-hygiene/observability-silences",
					State:  faberv1alpha1.PullRequestStateOpen,
				},
			},
		}
		run := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{Name: "followup-noop", Namespace: "faber"},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "cron",
				DedupeKey:     "observability/silences",
				DryRun:        dryRun,
				Input:         &apiextensionsv1.JSON{Raw: []byte(`{"scope":"silences"}`)},
			},
		}

		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
			WithObjects(llmSecret, ghSecret, repo, pol, prevCR, run).
			Build()

		metrics := observability.NewMetrics()
		var sbProvider runner.SandboxProvider
		if diff != nil {
			sbProvider = &fakeTier1Provider{
				sess: &fakeTier1Session{
					diff: diff,
					val: &sandbox.ValidationResult{
						Passed:   true,
						Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform -strict", ExitCode: 0}},
					},
				},
			}
		}
		rec := &RemediationRunReconciler{
			Client:          k8sClient,
			Scheme:          scheme,
			Store:           st,
			Metrics:         metrics,
			SandboxProvider: sbProvider,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return &stubLLMClient{resp: &llm.Response{Content: output}}, nil
			},
			GitHubClientFactory: func(_ context.Context, r *faberv1alpha1.GitOpsRepository) (*github.Client, error) {
				return github.NewClient(github.ClientConfig{
					AppID:          r.Spec.GitHub.AppID,
					InstallationID: r.Spec.GitHub.InstallationID,
					PrivateKeyPEM:  pemBytes,
					APIBaseURL:     srv.URL,
					Metrics:        metrics,
				})
			},
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "followup-noop"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}

		var updatedPrev faberv1alpha1.RemediationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "prev-open-run"}, &updatedPrev); err != nil {
			t.Fatalf("get prev-open-run CR: %v", err)
		}
		return st, metrics, &updatedPrev
	}

	t.Run("dryRun never closes stale PR", func(t *testing.T) {
		st, _, prevCR := runScenario(t, true, true, `{"action":"noop","summary":"Nothing to change."}`, nil)
		mu.Lock()
		defer mu.Unlock()
		if len(postedComments) != 0 || len(closedPRs) != 0 {
			t.Fatalf("dryRun must never close PRs, got comments=%v closed=%v", postedComments, closedPRs)
		}
		got, err := st.GetRun(ctx, "prev-open-run")
		if err != nil || got.PRState != string(faberv1alpha1.PullRequestStateOpen) {
			t.Fatalf("dryRun must leave store pr_state=open, got %q (err=%v)", got.PRState, err)
		}
		if prevCR.Status.PR.State != faberv1alpha1.PullRequestStateOpen {
			t.Fatalf("dryRun must leave CR pr.state=open, got %q", prevCR.Status.PR.State)
		}
	})

	t.Run("disabled closeStalePRs does not close PR", func(t *testing.T) {
		st, _, _ := runScenario(t, false, false, `{"action":"noop","summary":"Nothing to change."}`, nil)
		mu.Lock()
		defer mu.Unlock()
		if len(postedComments) != 0 || len(closedPRs) != 0 {
			t.Fatalf("disabled closeStalePRs must not close PRs, got comments=%v closed=%v", postedComments, closedPRs)
		}
		got, err := st.GetRun(ctx, "prev-open-run")
		if err != nil || got.PRState != string(faberv1alpha1.PullRequestStateOpen) {
			t.Fatalf("expected pr_state=open, got %q (err=%v)", got.PRState, err)
		}
	})

	t.Run("non-empty diff does not close PR even if action is noop", func(t *testing.T) {
		nonEmptyDiff := &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("a: b\n")}},
		}
		st, _, _ := runScenario(t, true, false, `{"action":"noop","summary":"Unexpected diff."}`, nonEmptyDiff)
		mu.Lock()
		defer mu.Unlock()
		if len(postedComments) != 0 || len(closedPRs) != 0 {
			t.Fatalf("run with file changes must not close stale PR, got comments=%v closed=%v", postedComments, closedPRs)
		}
		got, err := st.GetRun(ctx, "prev-open-run")
		if err != nil || got.PRState != string(faberv1alpha1.PullRequestStateOpen) {
			t.Fatalf("expected pr_state=open, got %q (err=%v)", got.PRState, err)
		}
	})

	t.Run("non-dry noop with zero diff closes stale PR and updates store SSE and metrics", func(t *testing.T) {
		st, metrics, prevCR := runScenario(t, true, false, `{"action":"noop","summary":"Issue already self-healed."}`, nil)

		mu.Lock()
		gotComments := append([]string(nil), postedComments...)
		gotClosed := append([]int(nil), closedPRs...)
		mu.Unlock()

		if len(gotComments) != 1 || gotComments[0] != stalePRCloseComment {
			t.Fatalf("postedComments = %v, want [%q]", gotComments, stalePRCloseComment)
		}
		if len(gotClosed) != 1 || gotClosed[0] != 42 {
			t.Fatalf("closedPRs = %v, want [42]", gotClosed)
		}

		got, err := st.GetRun(ctx, "prev-open-run")
		if err != nil || got.PRState != string(faberv1alpha1.PullRequestStateClosed) {
			t.Fatalf("store pr_state = %q (err=%v), want closed", got.PRState, err)
		}
		if prevCR.Status.PR == nil || prevCR.Status.PR.State != faberv1alpha1.PullRequestStateClosed {
			t.Fatalf("prev CR status.pr.state = %+v, want closed", prevCR.Status.PR)
		}

		events, err := st.ListEvents(ctx, store.EventFilter{RunID: "prev-open-run"})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		foundChanged := false
		for _, ev := range events {
			if ev.Type == "pr.state_changed" {
				var p map[string]any
				if err := json.Unmarshal([]byte(ev.PayloadJSON), &p); err != nil {
					t.Fatalf("unmarshal pr.state_changed: %v", err)
				}
				if p["state"] == "closed" && p["previousState"] == "open" {
					foundChanged = true
				}
			}
		}
		if !foundChanged {
			t.Fatalf("expected pr.state_changed event transitioning open->closed, got %+v", events)
		}

		mfs, err := metrics.Registry().Gather()
		if err != nil {
			t.Fatalf("gather metrics: %v", err)
		}
		assertControllerPRMetric(t, mfs, "ops-hygiene", "closed", "false", 1)
	})
}

func TestExtractPRFeedbackBranchAndHistoryPaths(t *testing.T) {
	repo := &faberv1alpha1.GitOpsRepository{
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
			},
		},
	}
	fbRun := &faberv1alpha1.RemediationRun{
		Spec: faberv1alpha1.RemediationRunSpec{
			TriggerSource: faberv1alpha1.TriggerSourcePRFeedback,
		},
	}
	input := []byte(`{
		"prNumber": 42,
		"branch": "agent/ops-hygiene/observability-silences",
		"reviewFeedback": [
			{"reviewId": 1, "path": "kubernetes/apps/observability/silences.yaml"},
			{"reviewId": 2, "path": "kubernetes/apps/observability/silences.yaml"},
			{"reviewId": 3, "path": "kubernetes/apps/observability/kustomization.yaml"}
		]
	}`)

	if got := extractPRFeedbackBranch(repo, fbRun, input); got != "agent/ops-hygiene/observability-silences" {
		t.Fatalf("extractPRFeedbackBranch = %q, want agent/ops-hygiene/observability-silences", got)
	}
	if got := extractPRFeedbackBranch(repo, fbRun, []byte(`{"branch":"main"}`)); got != "" {
		t.Fatalf("extractPRFeedbackBranch must refuse default branch, got %q", got)
	}
	if got := extractPRFeedbackBranch(repo, fbRun, []byte(`{"branch":"feature/other"}`)); got != "" {
		t.Fatalf("extractPRFeedbackBranch must refuse non-agent branch, got %q", got)
	}

	paths := extractHistoryPaths(input)
	if len(paths) != 2 || paths[0] != "kubernetes/apps/observability/silences.yaml" || paths[1] != "kubernetes/apps/observability/kustomization.yaml" {
		t.Fatalf("extractHistoryPaths = %v, want 2 deduplicated review paths", paths)
	}
}

func assertControllerPRMetric(t *testing.T, mfs []*dto.MetricFamily, policyName, action, verified string, want float64) {
	t.Helper()
	for _, mf := range mfs {
		if mf.GetName() != "faber_prs_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if got["policy"] == policyName && got["action"] == action && got["verified"] == verified {
				if m.GetCounter().GetValue() != want {
					t.Fatalf("faber_prs_total{%s,%s,%s} = %v, want %v", policyName, action, verified, m.GetCounter().GetValue(), want)
				}
				return
			}
		}
	}
	t.Fatalf("missing faber_prs_total{%s,%s,%s}", policyName, action, verified)
}
