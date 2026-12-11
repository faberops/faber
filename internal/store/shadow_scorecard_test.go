package store

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type shadowPayloadQueryRecorder struct {
	sqlBackend
	queries [][]any
}

func (b *shadowPayloadQueryRecorder) query(ctx context.Context, query string, args ...any) (sqlRows, error) {
	if strings.Contains(query, "output_json") {
		b.queries = append(b.queries, slices.Clone(args))
	}
	return b.sqlBackend.query(ctx, query, args...)
}

func TestSQLiteShadowScorecardReadsOnlyMatchingPayloads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := OpenSQLite(ctx, SQLiteOptions{Path: t.TempDir() + "/scorecard.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	cutoff := time.Date(2026, 1, 1, 12, 0, 0, 1, time.UTC)
	create := func(id, ns string, started time.Time) {
		t.Helper()
		if err := st.CreateRun(ctx, &Run{
			ID: id, Namespace: ns, Name: id, PolicyName: "health", Phase: "Succeeded",
			TrustDecision: "Observe", StartedAt: started,
			OutputJSON: `{"action":"notify","summary":"result"}`,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The older timestamp ends in Z where the cutoff contains a decimal.
	// Comparing the unpadded date strings would include the older run.
	create("too-old", "team-a", cutoff.Add(-time.Nanosecond))
	create("other-namespace", "team-b", cutoff)
	for i := 0; i <= shadowScorecardBatchSize; i++ {
		create("in-window-"+strconv.Itoa(i), "team-a", cutoff.Add(time.Duration(i)))
	}

	recorder := &shadowPayloadQueryRecorder{sqlBackend: st.backend()}
	reader := sqlStore{b: recorder}
	card, err := reader.GetShadowScorecard(ctx, cutoff, []string{"team-a"})
	if err != nil || card.TotalRuns != shadowScorecardBatchSize+1 {
		t.Fatalf("window total = %d, error = %v", card.TotalRuns, err)
	}
	if len(recorder.queries) != 2 || len(recorder.queries[0]) != shadowScorecardBatchSize || len(recorder.queries[1]) != 1 {
		t.Fatalf("expected two bounded ID batches, got %d payload queries", len(recorder.queries))
	}
	for _, batch := range recorder.queries {
		for _, arg := range batch {
			if arg == "too-old" || arg == "other-namespace" {
				t.Errorf("payload loaded for excluded run %s", arg)
			}
		}
	}

	card, err = reader.GetShadowScorecard(ctx, time.Time{}, nil)
	if err != nil || card.TotalRuns != shadowScorecardBatchSize+3 {
		t.Fatalf("full-history total = %d, error = %v", card.TotalRuns, err)
	}
}

func TestShadowScorecardWithoutCompletedBriefs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := OpenSQLite(ctx, SQLiteOptions{Path: t.TempDir() + "/scorecard.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	start := time.Now().UTC().Add(-time.Minute)
	finish := start.Add(5 * time.Second)
	for _, run := range []Run{
		{ID: "failed", Phase: "Failed", CostUSD: 0.1},
		{ID: "failed-with-output", Phase: "Failed", OutputJSON: `{"action":"notify","summary":"incomplete"}`},
		{ID: "healthy", Phase: "Succeeded", OutputJSON: `{"action":"noop","preCheckPassed":true}`},
	} {
		run.Name, run.Namespace, run.PolicyName = run.ID, "faber", "health"
		run.TrustDecision = "Observe"
		run.StartedAt, run.FinishedAt = start, &finish
		if err := st.CreateRun(ctx, &run); err != nil {
			t.Fatal(err)
		}
	}
	card, err := st.GetShadowScorecard(ctx, start.Add(-7*24*time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	if card.TotalRuns != 3 || card.PreCheckSkippedTriggers != 1 || card.ModelSpendUSD != 0.1 {
		t.Fatalf("want all triggers and actual spend recorded, got %+v", card)
	}
	if card.TimeSavedVsHumanSeconds != 0 || card.MedianTimeToBriefSeconds != 0 || card.EstimatedSavingsUSD != 0 || card.SaaSBenchmarkTotalUSD != 0 {
		t.Fatalf("non-brief runs must not feed comparisons: %+v", card)
	}
	if md := FormatShadowScorecardMarkdown(card); !strings.Contains(md, "| Median Time to Brief | n/a |") || strings.Contains(md, "faster than") {
		t.Fatalf("report must state that there is no brief timing: %s", md)
	}
}

func TestShadowScorecardV2MetricsAndMarkdown(t *testing.T) {
	t.Parallel()

	st, err := OpenSQLite(context.Background(), SQLiteOptions{Path: t.TempDir() + "/scorecard-v2.db"})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Verified merged PR run (took 40s, $0.05)
	f1 := now.Add(-2*time.Hour + 40*time.Second)
	if err := st.CreateRun(ctx, &Run{
		ID:         "v2-verified-pr",
		Namespace:  "faber",
		Name:       "run-1",
		PolicyName: "oomkill-rightsizer",
		RepoName:   "cluster-gitops",
		Phase:      "Succeeded",
		DryRun:     false,
		Steps:      3,
		CostUSD:    0.05,
		PRVerified: true,
		PRState:    "merged",
		OutputJSON: `{"action":"open_pr","summary":"proposed a fix"}`,
		StartedAt:  now.Add(-2 * time.Hour),
		FinishedAt: &f1,
		UpdatedAt:  f1,
	}); err != nil {
		t.Fatalf("CreateRun 1: %v", err)
	}

	// 2. Reverted PR run (took 80s, $0.07)
	f2 := now.Add(-90*time.Minute + 80*time.Second)
	if err := st.CreateRun(ctx, &Run{
		ID:         "v2-reverted-pr",
		Namespace:  "faber",
		Name:       "run-2",
		PolicyName: "flux-failure-fixer",
		RepoName:   "cluster-gitops",
		Phase:      "Succeeded",
		DryRun:     false,
		Steps:      4,
		CostUSD:    0.07,
		PRVerified: false,
		PRState:    "reverted",
		OutputJSON: `{"action":"open_pr","summary":"proposed a fix"}`,
		StartedAt:  now.Add(-90 * time.Minute),
		FinishedAt: &f2,
		UpdatedAt:  f2,
	}); err != nil {
		t.Fatalf("CreateRun 2: %v", err)
	}

	// 3. Shadow mode run (took 20s, $0.03, 2 proposed actions)
	f3 := now.Add(-60*time.Minute + 20*time.Second)
	if err := st.CreateRun(ctx, &Run{
		ID:         "v2-shadow",
		Namespace:  "faber",
		Name:       "run-3",
		PolicyName: "cert-watch",
		RepoName:   "",
		Phase:      "Succeeded",
		DryRun:     true,
		Steps:      2,
		CostUSD:    0.03,
		OutputJSON: `{"shadowMode":true,"proposedActions":["notify","open_pr"]}`,
		StartedAt:  now.Add(-60 * time.Minute),
		FinishedAt: &f3,
		UpdatedAt:  f3,
	}); err != nil {
		t.Fatalf("CreateRun 3: %v", err)
	}

	// 4. Deterministic $0 pre-check skipped run (took 1s, $0.00)
	f4 := now.Add(-30*time.Minute + 1*time.Second)
	if err := st.CreateRun(ctx, &Run{
		ID:         "v2-precheck-skip",
		Namespace:  "faber",
		Name:       "run-4",
		PolicyName: "cert-watch",
		RepoName:   "",
		Phase:      "Succeeded",
		DryRun:     false,
		Steps:      0,
		CostUSD:    0.00,
		StartedAt:  now.Add(-30 * time.Minute),
		FinishedAt: &f4,
		UpdatedAt:  f4,
	}); err != nil {
		t.Fatalf("CreateRun 4: %v", err)
	}
	if err := st.AppendStep(ctx, &RunStep{
		RunID:       "v2-precheck-skip",
		Seq:         1,
		Kind:        StepKindPreCheck,
		Name:        "precheck",
		PayloadJSON: `{"passed":true,"checkName":"deployment-ready"}`,
	}); err != nil {
		t.Fatalf("AppendStep precheck: %v", err)
	}

	card, err := st.GetShadowScorecard(ctx, now.Add(-7*24*time.Hour), nil)
	if err != nil {
		t.Fatalf("GetShadowScorecard: %v", err)
	}
	if card.TotalRuns != 4 {
		t.Fatalf("TotalRuns = %d, want 4", card.TotalRuns)
	}
	if card.VerifiedRuns != 2 || card.VerifiedOutcomes != 1 || math.Abs(card.VerifiedPrecision-0.5) > 1e-6 {
		t.Fatalf("unexpected verified precision: runs=%d outcomes=%d precision=%f", card.VerifiedRuns, card.VerifiedOutcomes, card.VerifiedPrecision)
	}
	// Completed non-skipped durations are [20s, 40s, 80s] -> median 40s.
	if math.Abs(card.MedianTimeToBriefSeconds-40.0) > 1e-6 {
		t.Fatalf("MedianTimeToBriefSeconds = %f, want 40.0", card.MedianTimeToBriefSeconds)
	}
	if math.Abs(card.TimeSavedVsHumanSeconds-860.0) > 1e-6 {
		t.Fatalf("TimeSavedVsHumanSeconds = %f, want 860.0", card.TimeSavedVsHumanSeconds)
	}
	if card.PreCheckSkippedTriggers != 1 || math.Abs(card.PreCheckSkipRate-0.25) > 1e-6 {
		t.Fatalf("unexpected pre-check skip rate: skipped=%d rate=%f", card.PreCheckSkippedTriggers, card.PreCheckSkipRate)
	}
	if math.Abs(card.ModelSpendUSD-0.15) > 1e-6 || math.Abs(card.CostPerRunUSD-0.0375) > 1e-6 {
		t.Fatalf("unexpected spend: model=%f perRun=%f", card.ModelSpendUSD, card.CostPerRunUSD)
	}
	// Only the 3 completed briefs contribute to the comparison.
	if math.Abs(card.SaaSBenchmarkTotalUSD-12.0) > 1e-6 || math.Abs(card.EstimatedSavingsUSD-11.85) > 1e-6 {
		t.Fatalf("unexpected SaaS savings: bench=%f savings=%f", card.SaaSBenchmarkTotalUSD, card.EstimatedSavingsUSD)
	}

	md := FormatShadowScorecardMarkdown(card)
	for _, want := range []string{
		"# Faber Shadow Scorecard (7-Day Executive Report)",
		"50.0% (1/2 verified)",
		"40.0s (vs 900s reference human acknowledgement baseline)",
		"25.0% (1/4 triggers skipped at $0)",
		"$0.1500 ($0.0375/run)",
		"$11.85",
		"`cert-watch`",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown report missing %q:\n%s", want, md)
		}
	}
}

func TestShadowScorecardCountsObserveActionSteps(t *testing.T) {
	t.Parallel()

	st, err := OpenSQLite(context.Background(), SQLiteOptions{Path: t.TempDir() + "/scorecard-observe.db"})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	fin := now.Add(-5*time.Minute + 12*time.Second)

	if err := st.CreateRun(ctx, &Run{
		ID:         "v2-observe-step",
		Namespace:  "faber",
		Name:       "run-observe",
		PolicyName: "shadow-restart",
		Phase:      "Succeeded",
		DryRun:     false,
		Steps:      2,
		CostUSD:    0.02,
		OutputJSON: `{"action":"k8s_action","summary":"would restart"}`,
		StartedAt:  now.Add(-5 * time.Minute),
		FinishedAt: &fin,
		UpdatedAt:  fin,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.AppendStep(ctx, &RunStep{
		RunID:       "v2-observe-step",
		Seq:         1,
		Kind:        StepKindAction,
		Name:        "shadow-restart",
		PayloadJSON: `{"routeName":"shadow-restart","kind":"k8s_action","status":"observe","observe":true}`,
	}); err != nil {
		t.Fatalf("AppendStep: %v", err)
	}

	card, err := st.GetShadowScorecard(ctx, now.Add(-7*24*time.Hour), nil)
	if err != nil {
		t.Fatalf("GetShadowScorecard: %v", err)
	}
	if card.ShadowRuns != 1 || card.ProposedActions != 1 {
		t.Fatalf("got ShadowRuns=%d ProposedActions=%d, want 1/1", card.ShadowRuns, card.ProposedActions)
	}
	if len(card.ByPolicy) != 1 || card.ByPolicy[0].PolicyName != "shadow-restart" || card.ByPolicy[0].ProposedActions != 1 {
		t.Fatalf("unexpected ByPolicy: %+v", card.ByPolicy)
	}
}

func TestShadowScorecardSignedRevertedPRCountsAsFailure(t *testing.T) {
	t.Parallel()

	st, err := OpenSQLite(context.Background(), SQLiteOptions{Path: t.TempDir() + "/scorecard-reverted.db"})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	})

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	fin := now.Add(-10 * time.Minute)

	// GitHub App commits always have PRVerified=true; reverted/closed PRs must
	// still count against VerifiedPrecision, and open PRs must not inflate it.
	runs := []*Run{
		{ID: "merged-signed", Namespace: "faber", Name: "r1", PolicyName: "p1", Phase: "Succeeded", PRVerified: true, PRState: "merged", StartedAt: now.Add(-30 * time.Minute), FinishedAt: &fin, UpdatedAt: fin},
		{ID: "reverted-signed", Namespace: "faber", Name: "r2", PolicyName: "p1", Phase: "Succeeded", PRVerified: true, PRState: "reverted", StartedAt: now.Add(-20 * time.Minute), FinishedAt: &fin, UpdatedAt: fin},
		{ID: "open-signed", Namespace: "faber", Name: "r3", PolicyName: "p1", Phase: "Succeeded", PRVerified: true, PRState: "open", StartedAt: now.Add(-15 * time.Minute), FinishedAt: &fin, UpdatedAt: fin},
	}
	for _, r := range runs {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}

	card, err := st.GetShadowScorecard(ctx, now.Add(-24*time.Hour), nil)
	if err != nil {
		t.Fatalf("GetShadowScorecard: %v", err)
	}
	if card.VerifiedRuns != 2 || card.VerifiedOutcomes != 1 || math.Abs(card.VerifiedPrecision-0.5) > 1e-6 {
		t.Fatalf("got VerifiedRuns=%d VerifiedOutcomes=%d Precision=%f, want 2/1/0.5", card.VerifiedRuns, card.VerifiedOutcomes, card.VerifiedPrecision)
	}
}

func TestShadowScorecardCountsObserveTrustRunsWithoutDoubleCounting(t *testing.T) {
	t.Parallel()

	st, err := OpenSQLite(context.Background(), SQLiteOptions{Path: t.TempDir() + "/scorecard-observe-trust.db"})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	})

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	fin := now.Add(-15 * time.Minute)

	runs := []*Run{
		{
			// Observe trust run with dryRun=false and no action steps (e.g. noop / brief-only run).
			ID:            "obs-trust-col",
			Namespace:     "faber",
			Name:          "obs-1",
			PolicyName:    "cert-watch",
			Phase:         "Succeeded",
			DryRun:        false,
			TrustDecision: "Observe",
			Steps:         2,
			CostUSD:       0.04,
			OutputJSON:    `{"action":"noop","summary":"certificates healthy"}`,
			StartedAt:     now.Add(-40 * time.Minute),
			FinishedAt:    &fin,
			UpdatedAt:     fin,
		},
		{
			// Observe trust run with dryRun=false, empty TrustDecision column (legacy row),
			// and an action step carrying effectiveTrust=Observe on a read-only notify route.
			ID:         "obs-step-trust",
			Namespace:  "faber",
			Name:       "obs-2",
			PolicyName: "cert-watch",
			Phase:      "Succeeded",
			DryRun:     false,
			Steps:      2,
			CostUSD:    0.03,
			OutputJSON: `{"action":"notify","summary":"sent digest"}`,
			StartedAt:  now.Add(-30 * time.Minute),
			FinishedAt: &fin,
			UpdatedAt:  fin,
		},
		{
			// Combined dryRun=true + TrustDecision="Observe" + shadowMode output + observe step:
			// must count exactly once (zero double-counting).
			ID:            "obs-combined-no-double",
			Namespace:     "faber",
			Name:          "obs-3",
			PolicyName:    "flux-drift",
			Phase:         "Succeeded",
			DryRun:        true,
			TrustDecision: "Observe",
			Steps:         3,
			CostUSD:       0.05,
			OutputJSON:    `{"shadowMode":true,"trustDecision":{"effective":"Observe"}}`,
			StartedAt:     now.Add(-20 * time.Minute),
			FinishedAt:    &fin,
			UpdatedAt:     fin,
		},
		{
			// Live HITL run with dryRun=false must NOT be counted in ShadowRuns or TotalCostUSD.
			ID:            "live-hitl",
			Namespace:     "faber",
			Name:          "live-1",
			PolicyName:    "pqc-migrator",
			Phase:         "Succeeded",
			DryRun:        false,
			TrustDecision: "HITL",
			Steps:         4,
			CostUSD:       0.10,
			OutputJSON:    `{"action":"open_pr","summary":"opened PR"}`,
			StartedAt:     now.Add(-10 * time.Minute),
			FinishedAt:    &fin,
			UpdatedAt:     fin,
		},
	}
	for _, r := range runs {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}

	if err := st.AppendStep(ctx, &RunStep{
		RunID:       "obs-step-trust",
		Seq:         1,
		Kind:        StepKindAction,
		Name:        "notify-brief",
		PayloadJSON: `{"routeName":"notify-brief","kind":"notify","status":"succeeded","observe":false,"effectiveTrust":"Observe"}`,
	}); err != nil {
		t.Fatalf("AppendStep obs-step-trust: %v", err)
	}
	if err := st.AppendStep(ctx, &RunStep{
		RunID:       "obs-combined-no-double",
		Seq:         1,
		Kind:        StepKindAction,
		Name:        "open-pr",
		PayloadJSON: `{"routeName":"open-pr","kind":"open_pr","status":"observe","observe":true,"effectiveTrust":"Observe"}`,
	}); err != nil {
		t.Fatalf("AppendStep obs-combined-no-double: %v", err)
	}

	// Verify TrustDecision round-trips through GetRun.
	gotRun, err := st.GetRun(ctx, "obs-trust-col")
	if err != nil {
		t.Fatalf("GetRun obs-trust-col: %v", err)
	}
	if gotRun.TrustDecision != "Observe" {
		t.Fatalf("GetRun TrustDecision = %q, want Observe", gotRun.TrustDecision)
	}

	card, err := st.GetShadowScorecard(ctx, now.Add(-24*time.Hour), nil)
	if err != nil {
		t.Fatalf("GetShadowScorecard: %v", err)
	}
	if card.TotalRuns != 4 {
		t.Fatalf("TotalRuns = %d, want 4", card.TotalRuns)
	}
	if card.ShadowRuns != 3 {
		t.Fatalf("ShadowRuns = %d, want 3", card.ShadowRuns)
	}
	if card.ProposedActions != 1 {
		t.Fatalf("ProposedActions = %d, want 1", card.ProposedActions)
	}
	// Shadow cost = 0.04 + 0.03 + 0.05 = 0.12; total model spend = 0.22.
	if math.Abs(card.TotalCostUSD-0.12) > 1e-6 {
		t.Fatalf("TotalCostUSD = %f, want 0.12", card.TotalCostUSD)
	}
	if math.Abs(card.ModelSpendUSD-0.22) > 1e-6 {
		t.Fatalf("ModelSpendUSD = %f, want 0.22", card.ModelSpendUSD)
	}
	if len(card.ByPolicy) != 2 {
		t.Fatalf("ByPolicy len = %d, want 2: %+v", len(card.ByPolicy), card.ByPolicy)
	}
	if card.ByPolicy[0].PolicyName != "cert-watch" || card.ByPolicy[0].Runs != 2 || card.ByPolicy[0].ProposedActions != 0 || math.Abs(card.ByPolicy[0].CostUSD-0.07) > 1e-6 {
		t.Fatalf("unexpected ByPolicy[0]: %+v", card.ByPolicy[0])
	}
	if card.ByPolicy[1].PolicyName != "flux-drift" || card.ByPolicy[1].Runs != 1 || card.ByPolicy[1].ProposedActions != 1 || math.Abs(card.ByPolicy[1].CostUSD-0.05) > 1e-6 {
		t.Fatalf("unexpected ByPolicy[1]: %+v", card.ByPolicy[1])
	}
}
