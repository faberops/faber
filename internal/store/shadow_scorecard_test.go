package store

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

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
	// 4 runs * $4.00 = $16.00 benchmark, savings = $15.85.
	if math.Abs(card.SaaSBenchmarkTotalUSD-16.0) > 1e-6 || math.Abs(card.EstimatedSavingsUSD-15.85) > 1e-6 {
		t.Fatalf("unexpected SaaS savings: bench=%f savings=%f", card.SaaSBenchmarkTotalUSD, card.EstimatedSavingsUSD)
	}

	md := FormatShadowScorecardMarkdown(card)
	for _, want := range []string{
		"# Faber Shadow Scorecard (7-Day Executive Report)",
		"50.0% (1/2 verified)",
		"40.0s (860.0s faster than 900s human ack baseline)",
		"25.0% (1/4 triggers skipped at $0)",
		"$0.1500 ($0.0375/run)",
		"$15.85",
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
