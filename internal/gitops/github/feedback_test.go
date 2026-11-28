package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	gitopscontext "github.com/janpuc/faber/internal/gitops/context"
	"github.com/janpuc/faber/internal/gitops/github"
	"github.com/janpuc/faber/internal/store"
)

func TestPRFeedbackSyncerUpdatesStoreCRSSEAndLayer3Context(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "feedback.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	var (
		mu             sync.Mutex
		tokenExchanges int
		prFetches      = map[string]int{}
	)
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
			tokenExchanges++
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_feedback_sync_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/10":
			prFetches["10"]++
			writeJSON(w, map[string]any{"number": 10, "state": "closed", "merged": true, "merged_at": "2026-11-28T18:30:00Z"})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/11":
			prFetches["11"]++
			writeJSON(w, map[string]any{"number": 11, "state": "closed", "merged": false, "merged_at": nil})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/12":
			prFetches["12"]++
			writeJSON(w, map[string]any{"number": 12, "state": "open", "merged": false})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1alpha1: %v", err)
	}

	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
		Data:       map[string][]byte{"privateKey": pemBytes},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				DefaultBranch:       "main",
				AppID:               12345,
				InstallationID:      999,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
				APIBaseURL:          srv.URL,
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "Keep manifests clean.",
		},
	}
	runCRMerged := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-merged", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase: faberv1alpha1.RunPhaseSucceeded,
			PR:    &faberv1alpha1.PullRequestStatus{Number: 10, State: faberv1alpha1.PullRequestStateOpen},
		},
	}
	// Note: run-closed intentionally has no CR in k8s to verify best-effort CR patching when a CR was garbage-collected.
	runCROpen := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-open", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase: faberv1alpha1.RunPhaseSucceeded,
			PR:    &faberv1alpha1.PullRequestStatus{Number: 12, State: faberv1alpha1.PullRequestStateOpen},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(ghSecret, repo, pol, runCRMerged, runCROpen).
		Build()

	finishedAt := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	seedRuns := []*store.Run{
		{
			ID: "id-merged", Namespace: "faber", Name: "run-merged", PolicyName: "ops-hygiene", RepoName: "home-ops",
			DedupeKey: "observability/silences", Phase: "Succeeded", PRNumber: 10, PRState: "open",
			PRURL: "https://github.com/janpuc/home-ops/pull/10", FinishedAt: &finishedAt,
		},
		{
			ID: "id-closed", Namespace: "faber", Name: "run-closed", PolicyName: "ops-hygiene", RepoName: "home-ops",
			DedupeKey: "media/plex-limits", Phase: "Succeeded", PRNumber: 11, PRState: "open",
			PRURL: "https://github.com/janpuc/home-ops/pull/11", Lesson: "Do not tweak plex limits.", FinishedAt: &finishedAt,
		},
		{
			ID: "id-open", Namespace: "faber", Name: "run-open", PolicyName: "ops-hygiene", RepoName: "home-ops",
			DedupeKey: "network/dns", Phase: "Succeeded", PRNumber: 12, PRState: "open",
			PRURL: "https://github.com/janpuc/home-ops/pull/12", FinishedAt: &finishedAt,
		},
	}
	for _, r := range seedRuns {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("seed run %s: %v", r.ID, err)
		}
	}

	syncer, err := github.NewPRFeedbackSyncer(github.PRFeedbackSyncerConfig{
		Store:     st,
		K8sClient: k8sClient,
		Interval:  github.DefaultPRSyncInterval,
	})
	if err != nil {
		t.Fatalf("NewPRFeedbackSyncer: %v", err)
	}

	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	// Only 1 installation token minted for all 3 PRs in the same repo.
	mu.Lock()
	if tokenExchanges != 1 {
		t.Fatalf("tokenExchanges = %d, want 1 per repo per tick", tokenExchanges)
	}
	mu.Unlock()

	// Verify SQLite updates.
	gotMerged, err := st.GetRun(ctx, "id-merged")
	if err != nil || gotMerged.PRState != string(faberv1alpha1.PullRequestStateMerged) {
		t.Fatalf("id-merged pr_state = %q (err=%v), want merged", gotMerged.PRState, err)
	}
	gotClosed, err := st.GetRun(ctx, "id-closed")
	if err != nil || gotClosed.PRState != string(faberv1alpha1.PullRequestStateClosed) {
		t.Fatalf("id-closed pr_state = %q (err=%v), want closed", gotClosed.PRState, err)
	}
	gotOpen, err := st.GetRun(ctx, "id-open")
	if err != nil || gotOpen.PRState != string(faberv1alpha1.PullRequestStateOpen) {
		t.Fatalf("id-open pr_state = %q (err=%v), want open", gotOpen.PRState, err)
	}

	// Verify CR status patched best-effort for existing CR.
	var patchedCR faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-merged"}, &patchedCR); err != nil {
		t.Fatalf("get patched run CR: %v", err)
	}
	if patchedCR.Status.PR == nil || patchedCR.Status.PR.State != faberv1alpha1.PullRequestStateMerged {
		t.Fatalf("expected CR status.pr.state=merged, got %+v", patchedCR.Status.PR)
	}

	// Verify pr.state_changed SSE events emitted for merged and closed (and not for unchanged open).
	events, err := st.ListEvents(ctx, store.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	changedByRun := map[string]string{}
	for _, ev := range events {
		if ev.Type == "pr.state_changed" {
			var p map[string]any
			if err := json.Unmarshal([]byte(ev.PayloadJSON), &p); err != nil {
				t.Fatalf("unmarshal event payload: %v", err)
			}
			if stateStr, ok := p["state"].(string); ok {
				changedByRun[ev.RunID] = stateStr
			}
		}
	}
	if changedByRun["id-merged"] != "merged" || changedByRun["id-closed"] != "closed" {
		t.Fatalf("unexpected pr.state_changed events: %+v", changedByRun)
	}
	if _, ok := changedByRun["id-open"]; ok {
		t.Fatalf("unchanged open PR must not emit pr.state_changed")
	}

	// Verify Layer 3 ListRecentByDedupeKey immediately surfaces prState=closed and Assembler injects it!
	history, err := st.ListRecentByDedupeKey(ctx, "ops-hygiene", "media/plex-limits", 5)
	if err != nil {
		t.Fatalf("ListRecentByDedupeKey: %v", err)
	}
	if len(history) != 1 || history[0].PRState != "closed" || history[0].PRNumber != 11 {
		t.Fatalf("expected closed PR #11 in Layer 3 history, got %+v", history)
	}

	asm := &gitopscontext.Assembler{K8sReader: k8sClient, Store: st}
	nextRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-next", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "cron",
			DedupeKey:     "media/plex-limits",
		},
	}
	assembled, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Policy:     pol,
		Run:        nextRun,
	})
	if err != nil {
		t.Fatalf("Assembler.Assemble: %v", err)
	}
	if !strings.Contains(assembled.UserMessage, "pr=#11(closed)") {
		t.Fatalf("Layer 3 user message missing closed PR state:\n%s", assembled.UserMessage)
	}
}
