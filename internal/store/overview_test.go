package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteGetOverviewStats(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "overview.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	t2d := now.Add(-48 * time.Hour)
	t10d := now.Add(-10 * 24 * time.Hour)
	t40d := now.Add(-40 * 24 * time.Hour)
	fin2d := t2d.Add(30 * time.Second)
	fin10d := t10d.Add(45 * time.Second)
	fin40d := t40d.Add(20 * time.Second)

	runs := []*Run{
		{
			ID:           "r-active",
			Namespace:    "faber",
			Name:         "ops-hygiene-active",
			PolicyName:   "ops-hygiene",
			RepoName:     "home-ops",
			Phase:        "Running",
			Tier:         1,
			InputTokens:  1000,
			CachedTokens: 600,
			CostUSD:      0.01,
			StartedAt:    now.Add(-5 * time.Minute),
		},
		{
			ID:           "r-7d-merged",
			Namespace:    "faber",
			Name:         "ops-hygiene-1",
			PolicyName:   "ops-hygiene",
			RepoName:     "home-ops",
			Phase:        "Succeeded",
			Tier:         1,
			InputTokens:  2000,
			CachedTokens: 1500,
			OutputTokens: 300,
			CostUSD:      0.03,
			PRURL:        "https://github.com/janpuc/home-ops/pull/101",
			PRNumber:     101,
			PRVerified:   true,
			PRState:      "merged",
			StartedAt:    t2d,
			FinishedAt:   &fin2d,
		},
		{
			ID:           "r-10d-failed",
			Namespace:    "faber",
			Name:         "ops-hygiene-2",
			PolicyName:   "ops-hygiene",
			RepoName:     "home-ops",
			Phase:        "Failed",
			Tier:         1,
			InputTokens:  1000,
			CachedTokens: 500,
			OutputTokens: 100,
			CostUSD:      0.02,
			PRState:      "skipped",
			StartedAt:    t10d,
			FinishedAt:   &fin10d,
		},
		{
			ID:           "r-40d-closed",
			Namespace:    "faber",
			Name:         "flux-fix-1",
			PolicyName:   "flux-fix",
			RepoName:     "home-ops",
			Phase:        "Succeeded",
			Tier:         0,
			InputTokens:  1000,
			CachedTokens: 400,
			OutputTokens: 200,
			CostUSD:      0.04,
			PRURL:        "https://github.com/janpuc/home-ops/pull/88",
			PRNumber:     88,
			PRVerified:   false,
			PRState:      "closed",
			StartedAt:    t40d,
			FinishedAt:   &fin40d,
		},
	}

	for _, r := range runs {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}

	// Record a denied diff_gate step with two violations and one allowed diff_gate step.
	if err := st.AppendStep(ctx, &RunStep{
		RunID:       "r-10d-failed",
		Kind:        StepKindDiffGate,
		Name:        "diff_policy_gate",
		PayloadJSON: `{"allowed":false,"violations":[{"reason":"denied_path","path":"talos/machine.yaml"},{"reason":"gpu_pod_protected","path":"kubernetes/apps/ai/llmkube/hr.yaml"}]}`,
	}); err != nil {
		t.Fatalf("AppendStep denied: %v", err)
	}
	if err := st.AppendStep(ctx, &RunStep{
		RunID:       "r-7d-merged",
		Kind:        StepKindDiffGate,
		Name:        "diff_policy_gate",
		PayloadJSON: `{"allowed":true,"violations":[]}`,
	}); err != nil {
		t.Fatalf("AppendStep allowed: %v", err)
	}

	stats, err := st.GetOverviewStats(ctx, now)
	if err != nil {
		t.Fatalf("GetOverviewStats: %v", err)
	}

	if stats.ActiveRuns != 1 || stats.ActiveByTier["1"] != 1 {
		t.Fatalf("active runs = %d (byTier=%v), want 1 in tier 1", stats.ActiveRuns, stats.ActiveByTier)
	}
	if stats.Runs7d.Total != 2 || stats.Runs7d.ByPhase["Running"] != 1 || stats.Runs7d.ByPhase["Succeeded"] != 1 {
		t.Fatalf("unexpected 7d window: %+v", stats.Runs7d)
	}
	if stats.Runs30d.Total != 3 || stats.Runs30d.ByPhase["Failed"] != 1 {
		t.Fatalf("unexpected 30d window: %+v", stats.Runs30d)
	}
	if stats.TotalRuns != 4 {
		t.Fatalf("TotalRuns = %d, want 4", stats.TotalRuns)
	}
	if math.Abs(stats.TotalCostUSD-0.10) > 1e-9 {
		t.Fatalf("TotalCostUSD = %f, want 0.10", stats.TotalCostUSD)
	}
	// Total input=5000, cached=3000 => 0.6
	if math.Abs(stats.CacheHitRatio-0.6) > 1e-9 {
		t.Fatalf("CacheHitRatio = %f, want 0.6", stats.CacheHitRatio)
	}
	if stats.PRs.Opened != 2 || stats.PRs.Merged != 1 || stats.PRs.Closed != 1 || stats.PRs.Verified != 1 || stats.PRs.Skipped != 1 {
		t.Fatalf("unexpected PR stats: %+v", stats.PRs)
	}
	if stats.PolicyDenialsTotal != 2 || stats.PolicyDenials["denied_path"] != 1 || stats.PolicyDenials["gpu_pod_protected"] != 1 {
		t.Fatalf("unexpected policy denials: total=%d map=%v", stats.PolicyDenialsTotal, stats.PolicyDenials)
	}
	if len(stats.Policies) != 2 {
		t.Fatalf("len(Policies) = %d, want 2", len(stats.Policies))
	}
	if stats.Policies[0].PolicyName != "flux-fix" || stats.Policies[1].PolicyName != "ops-hygiene" {
		t.Fatalf("policies not sorted: %+v", stats.Policies)
	}
	if stats.Policies[1].PolicyDenials != 2 || stats.Policies[1].PRsVerified != 1 {
		t.Fatalf("unexpected ops-hygiene summary: %+v", stats.Policies[1])
	}
}
