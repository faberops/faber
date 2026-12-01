package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryStoreContract_SQLite(t *testing.T) {
	t.Parallel()
	runMemoryStoreContractTests(t, func(t *testing.T) Store {
		t.Helper()
		ctx := context.Background()
		st, err := Open(ctx, Config{
			Driver:     DriverSQLite,
			SQLitePath: filepath.Join(t.TempDir(), "memory-contract.db"),
		})
		if err != nil {
			t.Fatalf("Open(sqlite): %v", err)
		}
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Errorf("close sqlite store: %v", err)
			}
		})
		return st
	})
}

func TestMemoryStoreContract_Postgres(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(testPostgresDSNEnv))
	if baseDSN == "" {
		t.Skipf("skipping PostgreSQL memory contract tests: %s is unset", testPostgresDSNEnv)
	}
	runMemoryStoreContractTests(t, func(t *testing.T) Store {
		t.Helper()
		dsn, _ := newIsolatedPostgresSchema(t, baseDSN)
		st, err := Open(context.Background(), Config{
			Driver:      DriverPostgres,
			PostgresDSN: dsn,
		})
		if err != nil {
			t.Fatalf("Open(postgres): %v", err)
		}
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Errorf("close postgres store: %v", err)
			}
		})
		return st
	})
}

func runMemoryStoreContractTests(t *testing.T, newStore func(t *testing.T) Store) {
	t.Run("PutGetSearchTenantIsolationAndBronzeQuarantine", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

		// Reject empty tenant_namespace fail-closed.
		if _, err := st.SearchMemory(ctx, MemorySearchFilter{Query: "oomkill"}); err == nil {
			t.Fatal("expected error when searching without tenant_namespace")
		}
		if err := st.PutMemoryEntry(ctx, &MemoryEntry{
			Tier:    MemoryTierGold,
			Source:  "pinned",
			Summary: "missing tenant",
		}); err == nil {
			t.Fatal("expected error when writing without tenant_namespace")
		}

		entries := []*MemoryEntry{
			{
				ID:              "mem-gold",
				TenantNamespace: "team-a",
				AutomationName:  "oomkill-rightsizer",
				Tier:            MemoryTierGold,
				Source:          "hitl_rejection",
				Summary:         "Keep flaresolverr memory limits pinned",
				Content:         "Human reviewer rejected lowering flaresolverr memory limits below 1Gi",
				VerifiedRunID:   "run-1",
				CreatedAt:       base,
				UpdatedAt:       base,
			},
			{
				ID:              "mem-silver",
				TenantNamespace: "team-a",
				AutomationName:  "oomkill-rightsizer",
				Tier:            MemoryTierSilver,
				Source:          "auto_verified",
				Summary:         "Flaresolverr OOMKill resolved at 1536Mi",
				Content:         "Increasing memory limit for flaresolverr resolved OOMKilled restarts",
				VerifiedRunID:   "run-2",
				CreatedAt:       base.Add(time.Minute),
				UpdatedAt:       base.Add(time.Minute),
			},
			{
				ID:              "mem-bronze-q",
				TenantNamespace: "team-a",
				AutomationName:  "oomkill-rightsizer",
				Tier:            MemoryTierBronze,
				Source:          "learned_fact",
				Summary:         "Flaresolverr dead-end hypothesis",
				Content:         "Unverified model observation about flaresolverr chromium flags",
				OriginRunID:     "run-3",
				Fingerprint:     "fp-flaresolverr-flags",
				CreatedAt:       base.Add(2 * time.Minute),
				UpdatedAt:       base.Add(2 * time.Minute),
			},
			{
				ID:              "mem-other-tenant",
				TenantNamespace: "team-b",
				AutomationName:  "oomkill-rightsizer",
				Tier:            MemoryTierGold,
				Source:          "pinned",
				Summary:         "Team B flaresolverr secret note",
				Content:         "Team B owns flaresolverr in another tenant namespace",
				VerifiedRunID:   "run-99",
				CreatedAt:       base.Add(3 * time.Minute),
				UpdatedAt:       base.Add(3 * time.Minute),
			},
		}
		for _, e := range entries {
			if err := st.PutMemoryEntry(ctx, e); err != nil {
				t.Fatalf("PutMemoryEntry(%s): %v", e.ID, err)
			}
		}

		got, err := st.GetMemoryEntry(ctx, "mem-gold")
		if err != nil {
			t.Fatalf("GetMemoryEntry(mem-gold): %v", err)
		}
		if got.TenantNamespace != "team-a" || got.Tier != MemoryTierGold || got.ReinforcementCount != 1 {
			t.Fatalf("unexpected GetMemoryEntry result: %+v", got)
		}

		// Default search excludes quarantined Bronze and never leaks team-b.
		hits, err := st.SearchMemory(ctx, MemorySearchFilter{
			TenantNamespace: "team-a",
			Query:           "flaresolverr",
		})
		if err != nil {
			t.Fatalf("SearchMemory default: %v", err)
		}
		if len(hits) != 2 {
			t.Fatalf("expected 2 hits (gold + silver), got %d: %+v", len(hits), hits)
		}
		if hits[0].ID != "mem-gold" || hits[1].ID != "mem-silver" {
			t.Fatalf("expected gold before silver, got %s then %s", hits[0].ID, hits[1].ID)
		}

		// Explicit IncludeQuarantinedBronze returns Bronze too, still isolated to team-a.
		withBronze, err := st.SearchMemory(ctx, MemorySearchFilter{
			TenantNamespace:          "team-a",
			Query:                    "flaresolverr chromium",
			IncludeQuarantinedBronze: true,
		})
		if err != nil {
			t.Fatalf("SearchMemory with bronze: %v", err)
		}
		if len(withBronze) != 3 {
			t.Fatalf("expected 3 hits with bronze, got %d", len(withBronze))
		}
		for _, h := range withBronze {
			if h.TenantNamespace != "team-a" {
				t.Fatalf("cross-tenant leak: got %q", h.TenantNamespace)
			}
		}

		// Punctuation and FTS operators in query must never error.
		if _, err := st.SearchMemory(ctx, MemorySearchFilter{
			TenantNamespace: "team-a",
			Query:           `oom-kill: "flaresolverr" (NOT *foo*) /bar:baz`,
		}); err != nil {
			t.Fatalf("SearchMemory with special chars failed: %v", err)
		}

		// Same run reinforcing Bronze again is idempotent (still quarantined at count 1).
		sameRun, err := st.ReinforceMemoryEntry(ctx, "mem-bronze-q", "run-3", base.Add(4*time.Minute))
		if err != nil {
			t.Fatalf("ReinforceMemoryEntry same run: %v", err)
		}
		if sameRun.ReinforcementCount != 1 {
			t.Fatalf("expected same-run reinforce to stay at 1, got %d", sameRun.ReinforcementCount)
		}

		// Second independent run reinforces Bronze to 2 -> leaves quarantine.
		secondRun, err := st.ReinforceMemoryEntry(ctx, "mem-bronze-q", "run-4", base.Add(5*time.Minute))
		if err != nil {
			t.Fatalf("ReinforceMemoryEntry second run: %v", err)
		}
		if secondRun.ReinforcementCount != 2 || secondRun.VerifiedRunID != "run-4" {
			t.Fatalf("expected count=2 verifiedRunID=run-4, got %+v", secondRun)
		}

		afterReinforce, err := st.SearchMemory(ctx, MemorySearchFilter{
			TenantNamespace: "team-a",
			Query:           "chromium",
		})
		if err != nil {
			t.Fatalf("SearchMemory after reinforce: %v", err)
		}
		if len(afterReinforce) != 1 || afterReinforce[0].ID != "mem-bronze-q" {
			t.Fatalf("expected reinforced bronze to be returned, got %+v", afterReinforce)
		}

		// Promote Silver -> Gold.
		promoted, err := st.PromoteMemoryEntry(ctx, "mem-silver", MemoryTierGold, base.Add(6*time.Minute))
		if err != nil {
			t.Fatalf("PromoteMemoryEntry: %v", err)
		}
		if promoted.Tier != MemoryTierGold {
			t.Fatalf("expected gold tier after promote, got %s", promoted.Tier)
		}

		// ListMemoryEntries filters by namespace and tier.
		listed, err := st.ListMemoryEntries(ctx, MemoryListFilter{
			TenantNamespace: "team-a",
			Tier:            MemoryTierGold,
		})
		if err != nil {
			t.Fatalf("ListMemoryEntries: %v", err)
		}
		if len(listed) != 2 {
			t.Fatalf("expected 2 gold entries in team-a, got %d", len(listed))
		}
	})

	t.Run("CascadingForgetPurgesChildrenReinforcementsAndFTS", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		now := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)

		parent := &MemoryEntry{
			ID:              "mem-parent",
			TenantNamespace: "team-a",
			Tier:            MemoryTierGold,
			Source:          "pinned",
			Summary:         "CascadingParentUniqueToken",
			Content:         "Parent memory with unique token CascadingParentUniqueToken",
			VerifiedRunID:   "run-10",
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := st.PutMemoryEntry(ctx, parent); err != nil {
			t.Fatalf("PutMemoryEntry parent: %v", err)
		}
		if _, err := st.ReinforceMemoryEntry(ctx, "mem-parent", "run-11", now.Add(time.Minute)); err != nil {
			t.Fatalf("ReinforceMemoryEntry parent: %v", err)
		}

		child := &MemoryEntry{
			ID:              "mem-child",
			TenantNamespace: "team-a",
			Tier:            MemoryTierSilver,
			Source:          "auto_verified",
			Summary:         "CascadingChildUniqueToken",
			Content:         "Derived child entry with CascadingChildUniqueToken",
			ParentID:        "mem-parent",
			VerifiedRunID:   "run-12",
			CreatedAt:       now.Add(2 * time.Minute),
			UpdatedAt:       now.Add(2 * time.Minute),
		}
		if err := st.PutMemoryEntry(ctx, child); err != nil {
			t.Fatalf("PutMemoryEntry child: %v", err)
		}

		if err := st.ForgetMemoryEntry(ctx, "mem-parent"); err != nil {
			t.Fatalf("ForgetMemoryEntry: %v", err)
		}
		if err := st.ForgetMemoryEntry(ctx, "mem-parent"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound on second forget, got %v", err)
		}
		if _, err := st.GetMemoryEntry(ctx, "mem-parent"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected parent deleted, got %v", err)
		}
		if _, err := st.GetMemoryEntry(ctx, "mem-child"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected child cascade-deleted, got %v", err)
		}

		// Verify FTS index is completely purged for both parent and child tokens.
		hitsParent, err := st.SearchMemory(ctx, MemorySearchFilter{
			TenantNamespace:          "team-a",
			Query:                    "CascadingParentUniqueToken",
			IncludeQuarantinedBronze: true,
		})
		if err != nil {
			t.Fatalf("SearchMemory parent token after forget: %v", err)
		}
		if len(hitsParent) != 0 {
			t.Fatalf("expected 0 FTS hits for forgotten parent, got %+v", hitsParent)
		}

		hitsChild, err := st.SearchMemory(ctx, MemorySearchFilter{
			TenantNamespace:          "team-a",
			Query:                    "CascadingChildUniqueToken",
			IncludeQuarantinedBronze: true,
		})
		if err != nil {
			t.Fatalf("SearchMemory child token after forget: %v", err)
		}
		if len(hitsChild) != 0 {
			t.Fatalf("expected 0 FTS hits for cascade-forgotten child, got %+v", hitsChild)
		}
	})
}
