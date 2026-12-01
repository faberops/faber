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

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/forge/github"
	"github.com/faberops/faber/internal/store"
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
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
		Data:       map[string][]byte{"privateKey": pemBytes},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BaseURL:       srv.URL,
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          12345,
					InstallationID: 999,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
		},
	}
	runCRMerged := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-merged", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseSucceeded,
			PR:    &faberv1beta1.PullRequestStatus{Number: 10, State: faberv1beta1.PullRequestStateOpen},
		},
	}
	// Note: run-closed intentionally has no CR in k8s to verify best-effort CR patching when a CR was garbage-collected.
	runCROpen := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-open", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseSucceeded,
			PR:    &faberv1beta1.PullRequestStatus{Number: 12, State: faberv1beta1.PullRequestStateOpen},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(ghSecret, repo, auto, runCRMerged, runCROpen).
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
	if err != nil || gotMerged.PRState != string(faberv1beta1.PullRequestStateMerged) {
		t.Fatalf("id-merged pr_state = %q (err=%v), want merged", gotMerged.PRState, err)
	}
	gotClosed, err := st.GetRun(ctx, "id-closed")
	if err != nil || gotClosed.PRState != string(faberv1beta1.PullRequestStateClosed) {
		t.Fatalf("id-closed pr_state = %q (err=%v), want closed", gotClosed.PRState, err)
	}
	gotOpen, err := st.GetRun(ctx, "id-open")
	if err != nil || gotOpen.PRState != string(faberv1beta1.PullRequestStateOpen) {
		t.Fatalf("id-open pr_state = %q (err=%v), want open", gotOpen.PRState, err)
	}

	// Verify CR status patched best-effort for existing CR.
	var patchedCR faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-merged"}, &patchedCR); err != nil {
		t.Fatalf("get patched run CR: %v", err)
	}
	if patchedCR.Status.PR == nil || patchedCR.Status.PR.State != faberv1beta1.PullRequestStateMerged {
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
	nextRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-next", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "cron",
			DedupeKey:     "media/plex-limits",
		},
	}
	assembled, err := asm.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Automation: auto,
		Run:        nextRun,
	})
	if err != nil {
		t.Fatalf("Assembler.Assemble: %v", err)
	}
	if !strings.Contains(assembled.UserMessage, "pr=#11(closed)") {
		t.Fatalf("Layer 3 user message missing closed PR state:\n%s", assembled.UserMessage)
	}
}

func TestPRFeedbackSyncerTriggersFollowUpDeduplicatesAndRespectsBudget(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "feedback-loop.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	var (
		mu       sync.Mutex
		reviews  = []map[string]any{}
		comments = []map[string]any{}
	)
	reviews = append(reviews, map[string]any{
		"id":           501,
		"user":         map[string]any{"login": "kritika[bot]"},
		"state":        "CHANGES_REQUESTED",
		"body":         "Please preserve permanent alert silences.",
		"submitted_at": "2026-11-28T18:10:00Z",
		"commit_id":    "headsha111",
	})
	comments = append(comments, map[string]any{
		"id":                     901,
		"pull_request_review_id": 501,
		"user":                   map[string]any{"login": "kritika[bot]"},
		"path":                   "kubernetes/apps/observability/silences.yaml",
		"line":                   42,
		"body":                   "Keep silence marked permanent.",
		"commit_id":              "headsha111",
		"created_at":             "2026-11-28T18:10:01Z",
	})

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
				"token":      "ghs_review_loop_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/42":
			writeJSON(w, map[string]any{
				"number":   42,
				"state":    "open",
				"merged":   false,
				"html_url": "https://github.com/janpuc/home-ops/pull/42",
				"head": map[string]any{
					"sha": "headsha111",
					"ref": "agent/ops-hygiene/observability-silences",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/42/reviews":
			writeJSON(w, reviews)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/42/comments":
			writeJSON(w, comments)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	now := time.Date(2026, 11, 28, 18, 15, 0, 0, time.UTC)
	nowMu := sync.Mutex{}
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	setNow := func(t time.Time) {
		nowMu.Lock()
		defer nowMu.Unlock()
		now = t
	}

	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
		Data:       map[string][]byte{"privateKey": pemBytes},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
				BaseURL:       srv.URL,
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          12345,
					InstallationID: 999,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Parameters:     map[string]string{"respondToPRFeedback": "true"},
			Overrides: &faberv1beta1.AutomationOverrides{
				Limits: &faberv1beta1.RunLimits{
					MaxConcurrent: 1,
					Cooldown:      &metav1.Duration{Duration: time.Hour},
				},
			},
		},
	}

	initialFinished := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	if err := st.CreateRun(ctx, &store.Run{
		ID:          "run-open-42",
		Namespace:   "faber",
		Name:        "ops-hygiene-initial",
		PolicyName:  "ops-hygiene",
		RepoName:    "home-ops",
		DedupeKey:   "observability/silences",
		Phase:       string(faberv1beta1.RunPhaseSucceeded),
		PRNumber:    42,
		PRBranch:    "agent/ops-hygiene/observability-silences",
		PRCommitSHA: "headsha111",
		PRState:     string(faberv1beta1.PullRequestStateOpen),
		PRURL:       "https://github.com/janpuc/home-ops/pull/42",
		StartedAt:   initialFinished.Add(-time.Minute),
		FinishedAt:  &initialFinished,
	}); err != nil {
		t.Fatalf("seed open PR run: %v", err)
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(ghSecret, repo, auto).
		Build()

	metrics := observability.NewMetrics()
	syncer, err := github.NewPRFeedbackSyncer(github.PRFeedbackSyncerConfig{
		Store:     st,
		K8sClient: k8sClient,
		Metrics:   metrics,
		Interval:  github.DefaultPRSyncInterval,
		Now:       getNow,
	})
	if err != nil {
		t.Fatalf("NewPRFeedbackSyncer: %v", err)
	}

	// Poll 1: triggers bounded follow-up AutomationRun and stores feedback step.
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce poll 1: %v", err)
	}

	var runList faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &runList, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after poll 1: %v", err)
	}
	if len(runList.Items) != 1 {
		t.Fatalf("expected 1 follow-up AutomationRun after poll 1, got %d", len(runList.Items))
	}
	followUp := runList.Items[0]
	if followUp.Spec.TriggerSource != faberv1beta1.TriggerSourcePRFeedback {
		t.Fatalf("TriggerSource = %q, want %q", followUp.Spec.TriggerSource, faberv1beta1.TriggerSourcePRFeedback)
	}
	if followUp.Spec.DedupeKey != "observability/silences" {
		t.Fatalf("DedupeKey = %q, want observability/silences", followUp.Spec.DedupeKey)
	}
	if followUp.Annotations[faberv1beta1.AnnotationPRNumber] != "42" || followUp.Annotations[faberv1beta1.AnnotationPRFeedbackWatermark] == "" {
		t.Fatalf("missing PR feedback annotations: %+v", followUp.Annotations)
	}

	var parsedInput github.PRFeedbackInput
	if err := json.Unmarshal(followUp.Spec.Input.Raw, &parsedInput); err != nil {
		t.Fatalf("unmarshal follow-up input: %v", err)
	}
	if parsedInput.PRNumber != 42 || parsedInput.Branch != "agent/ops-hygiene/observability-silences" || parsedInput.HeadCommitSHA != "headsha111" {
		t.Fatalf("unexpected follow-up input metadata: %+v", parsedInput)
	}
	if len(parsedInput.ReviewFeedback) != 2 {
		t.Fatalf("expected 2 feedback items (review + inline comment), got %d: %+v", len(parsedInput.ReviewFeedback), parsedInput.ReviewFeedback)
	}

	steps, err := st.ListSteps(ctx, "run-open-42")
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != store.StepKindPRFeedback {
		t.Fatalf("expected 1 StepKindPRFeedback step in store, got %+v", steps)
	}

	// Poll 2: same reviewId + commentId must be deduplicated without creating another CR.
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce poll 2: %v", err)
	}
	if err := k8sClient.List(ctx, &runList, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after poll 2: %v", err)
	}
	if len(runList.Items) != 1 {
		t.Fatalf("poll 2 must deduplicate same review, got %d runs", len(runList.Items))
	}

	// Poll 3: new review arrives while followUp CR is still non-terminal (active concurrency guard).
	mu.Lock()
	reviews = append(reviews, map[string]any{
		"id":           502,
		"user":         map[string]any{"login": "janpuc"},
		"state":        "CHANGES_REQUESTED",
		"body":         "Also trim trailing spaces.",
		"submitted_at": "2026-11-28T18:16:00Z",
		"commit_id":    "headsha111",
	})
	mu.Unlock()
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce poll 3: %v", err)
	}
	if err := k8sClient.List(ctx, &runList, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after poll 3: %v", err)
	}
	if len(runList.Items) != 1 {
		t.Fatalf("poll 3 must respect active run concurrency, got %d runs", len(runList.Items))
	}

	// Poll 4: complete followUp CR inside the 1h cooldown.
	finished2 := time.Date(2026, 11, 28, 18, 17, 0, 0, time.UTC)
	finishedMeta := metav1.NewTime(finished2)
	followUp.Status.Phase = faberv1beta1.RunPhaseSucceeded
	followUp.Status.FinishedAt = &finishedMeta
	if err := k8sClient.Status().Update(ctx, &followUp); err != nil {
		t.Fatalf("complete followUp CR: %v", err)
	}
	if err := st.CreateRun(ctx, &store.Run{
		ID:            "run-followup-1",
		Namespace:     "faber",
		Name:          followUp.Name,
		PolicyName:    "ops-hygiene",
		RepoName:      "home-ops",
		DedupeKey:     "observability/silences",
		TriggerSource: faberv1beta1.TriggerSourcePRFeedback,
		Phase:         string(faberv1beta1.RunPhaseSucceeded),
		StartedAt:     finished2.Add(-time.Minute),
		FinishedAt:    &finished2,
	}); err != nil {
		t.Fatalf("persist completed follow-up run: %v", err)
	}
	setNow(time.Date(2026, 11, 28, 18, 20, 0, 0, time.UTC))
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce poll 4: %v", err)
	}
	if err := k8sClient.List(ctx, &runList, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after poll 4: %v", err)
	}
	if len(runList.Items) != 1 {
		t.Fatalf("poll 4 must respect maxRunsPerKey/cooldown, got %d runs", len(runList.Items))
	}

	// Poll 5: advance clock past cooldown window -> review 502 now triggers a second follow-up CR.
	setNow(time.Date(2026, 11, 28, 19, 30, 0, 0, time.UTC))
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce poll 5: %v", err)
	}
	if err := k8sClient.List(ctx, &runList, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after poll 5: %v", err)
	}
	if len(runList.Items) != 2 {
		t.Fatalf("poll 5 after cooldown should create 2nd follow-up CR, got %d runs", len(runList.Items))
	}

	// Verify Prometheus faber_pr_feedback_runs_total counts.
	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	checkPRFeedbackMetric(t, mfs, "ops-hygiene", observability.PRFeedbackOutcomeTriggered, 2)
	checkPRFeedbackMetric(t, mfs, "ops-hygiene", observability.PRFeedbackOutcomeSkippedDuplicate, 1)
	checkPRFeedbackMetric(t, mfs, "ops-hygiene", observability.PRFeedbackOutcomeSkippedBudget, 2)
}

func TestPRFeedbackSyncerSkipsDisabledPolicyAndNonAgentBranch(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "feedback-skip.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	var (
		mu            sync.Mutex
		reviewFetches int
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
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_skip_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/61":
			writeJSON(w, map[string]any{
				"number": 61, "state": "open", "merged": false,
				"head": map[string]any{"sha": "sha61", "ref": "agent/disabled-pol/key"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/62":
			writeJSON(w, map[string]any{
				"number": 62, "state": "open", "merged": false,
				"head": map[string]any{"sha": "sha62", "ref": "feature/human-branch"},
			})
		case strings.HasSuffix(r.URL.Path, "/reviews") || strings.HasSuffix(r.URL.Path, "/comments"):
			reviewFetches++
			writeJSON(w, []any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
		Data:       map[string][]byte{"privateKey": pemBytes},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
				BaseURL:       srv.URL,
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          12345,
					InstallationID: 999,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
				},
			},
		},
	}
	disabledAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "disabled-pol", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "disabled-pol"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
		},
	}
	enabledAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "enabled-pol", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "enabled-pol"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Parameters:     map[string]string{"respondToPRFeedback": "true"},
		},
	}

	finished := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	for _, r := range []*store.Run{
		{ID: "r61", Namespace: "faber", Name: "r61", PolicyName: "disabled-pol", RepoName: "home-ops", DedupeKey: "k1", Phase: "Succeeded", PRNumber: 61, PRState: "open", FinishedAt: &finished},
		{ID: "r62", Namespace: "faber", Name: "r62", PolicyName: "enabled-pol", RepoName: "home-ops", DedupeKey: "k2", Phase: "Succeeded", PRNumber: 62, PRState: "open", FinishedAt: &finished},
	} {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("seed run %s: %v", r.ID, err)
		}
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(ghSecret, repo, disabledAuto, enabledAuto).
		Build()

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

	mu.Lock()
	defer mu.Unlock()
	if reviewFetches != 0 {
		t.Fatalf("expected 0 review API calls for disabled policy and non-agent branch, got %d", reviewFetches)
	}
}

func checkPRFeedbackMetric(t *testing.T, mfs []*dto.MetricFamily, policyName, outcome string, want float64) {
	t.Helper()
	for _, mf := range mfs {
		if mf.GetName() != "faber_pr_feedback_runs_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if got["policy"] == policyName && got["outcome"] == outcome {
				if m.GetCounter().GetValue() != want {
					t.Fatalf("faber_pr_feedback_runs_total{%s,%s} = %v, want %v", policyName, outcome, m.GetCounter().GetValue(), want)
				}
				return
			}
		}
	}
	t.Fatalf("missing faber_pr_feedback_runs_total{%s,%s}", policyName, outcome)
}
