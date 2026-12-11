package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testPostgresDSNEnv = "FABER_TEST_POSTGRES_DSN"

func TestStoreContract_SQLite(t *testing.T) {
	runStoreContractSuite(t, func(t *testing.T) Store {
		t.Helper()
		ctx := context.Background()
		dbPath := filepath.Join(t.TempDir(), "contract.db")
		st, err := Open(ctx, Config{
			Driver:     DriverSQLite,
			SQLitePath: dbPath,
		})
		if err != nil {
			t.Fatalf("Open(sqlite) failed: %v", err)
		}
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Errorf("close sqlite store: %v", err)
			}
		})
		return st
	})
}

func TestStoreContract_Postgres(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(testPostgresDSNEnv))
	if baseDSN == "" {
		t.Skipf("skipping PostgreSQL contract tests: %s is unset", testPostgresDSNEnv)
	}

	runStoreContractSuite(t, func(t *testing.T) Store {
		t.Helper()
		dsn, _ := newIsolatedPostgresSchema(t, baseDSN)
		st, err := Open(context.Background(), Config{
			Driver:      DriverPostgres,
			PostgresDSN: dsn,
		})
		if err != nil {
			t.Fatalf("Open(postgres) failed: %v", err)
		}
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Errorf("close postgres store: %v", err)
			}
		})
		return st
	})
}

func runStoreContractSuite(t *testing.T, newStore func(t *testing.T) Store) {
	t.Run("Ping", func(t *testing.T) {
		st := newStore(t)
		if err := st.Ping(context.Background()); err != nil {
			t.Fatalf("Ping failed: %v", err)
		}
	})

	t.Run("RunsCRUDAndFiltering", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		t1 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(10 * time.Minute)
		t3 := t1.Add(20 * time.Minute)
		done1 := t1.Add(2 * time.Minute)

		r1 := &Run{
			ID:            "run-1",
			Namespace:     "faber",
			Name:          "ops-hygiene-001",
			PolicyName:    "ops-hygiene",
			RepoName:      "home-ops",
			DedupeKey:     "silences.yaml",
			TargetPath:    "kubernetes/apps/observability/silence-operator/silences/silences.yaml",
			TriggerSource: "cron",
			Phase:         "Running",
			Tier:          1,
			DryRun:        false,
			InputJSON:     `{"scope":"silences"}`,
			ModelPrimary:  "opencode-go/deepseek-v4.1-flash",
			StartedAt:     t1,
		}
		if err := st.CreateRun(ctx, r1); err != nil {
			t.Fatalf("CreateRun r1: %v", err)
		}

		r2 := &Run{
			ID:            "run-2",
			Namespace:     "faber",
			Name:          "ops-hygiene-002",
			PolicyName:    "ops-hygiene",
			RepoName:      "home-ops",
			DedupeKey:     "memory-check",
			TriggerSource: "manual",
			Phase:         "Pending",
			Tier:          0,
			DryRun:        true,
			StartedAt:     t2,
		}
		if err := st.CreateRun(ctx, r2); err != nil {
			t.Fatalf("CreateRun r2: %v", err)
		}

		r3 := &Run{
			ID:            "run-3",
			Namespace:     "faber",
			Name:          "flux-fix-001",
			PolicyName:    "flux-fix",
			RepoName:      "home-ops",
			DedupeKey:     "helm/plex",
			TriggerSource: "k8swatch",
			Phase:         "Failed",
			Tier:          1,
			Error:         "validation failed",
			StartedAt:     t3,
		}
		if err := st.CreateRun(ctx, r3); err != nil {
			t.Fatalf("CreateRun r3: %v", err)
		}

		r1.Phase = "Succeeded"
		r1.Steps = 5
		r1.InputTokens = 4200
		r1.CachedTokens = 3100
		r1.OutputTokens = 650
		r1.ReasoningTokens = 210
		r1.CostUSD = 0.0145
		r1.RootCause = "Expired silence"
		r1.OutputJSON = `{"summary":"removed expired silence"}`
		r1.ModelVerifier = "minimax/MiniMax-M3.1-Flash"
		r1.PRURL = "https://github.com/janpuc/home-ops/pull/42"
		r1.PRNumber = 42
		r1.PRBranch = "agent/ops-hygiene/silences"
		r1.PRCommitSHA = "deadbeef"
		r1.PRVerified = true
		r1.PRState = "open"
		r1.Lesson = "Check expiry date before removing silence"
		r1.SuggestedRule = "Keep silences sorted alphabetically"
		r1.FinishedAt = &done1
		if err := st.UpdateRun(ctx, r1); err != nil {
			t.Fatalf("UpdateRun r1: %v", err)
		}

		if err := st.UpdateRun(ctx, &Run{ID: "missing-run", Phase: "Failed"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("UpdateRun(missing) err = %v, want ErrNotFound", err)
		}

		// FinalizeRun atomically transitions non-terminal runs once and persists
		// the optional final step and supplied events in order in the same transaction.
		finSubCh, finSubCancel := st.Subscribe(ctx, EventFilter{RunID: "run-2"})
		defer finSubCancel()

		finStep := &RunStep{
			RunID:       "run-2",
			Kind:        StepKindApproval,
			Name:        "approval_expired",
			PayloadJSON: `{"state":"expired"}`,
		}
		finStepEvent := RunEvent{
			RunID:       "run-2",
			PolicyName:  "ops-hygiene",
			Type:        "run.step",
			PayloadJSON: `{"state":"expired"}`,
		}
		finEvent := RunEvent{
			RunID:       "run-2",
			PolicyName:  "ops-hygiene",
			Type:        EventRunApprovalExpired,
			PayloadJSON: `{"phase":"Cancelled","decision":"expired"}`,
		}
		if transitioned, err := st.FinalizeRun(ctx, &Run{ID: "missing-run", Phase: "Cancelled"}, nil, RunEvent{RunID: "missing-run", Type: EventRunApprovalExpired}); transitioned || !errors.Is(err, ErrNotFound) {
			t.Fatalf("FinalizeRun(missing) = (%v, %v), want (false, ErrNotFound)", transitioned, err)
		}
		if transitioned, err := st.FinalizeRun(ctx, &Run{ID: "run-2", Phase: "Running"}, finStep, finStepEvent, finEvent); transitioned || err == nil {
			t.Fatalf("FinalizeRun(nonterminal) = (%v, %v), want (false, error)", transitioned, err)
		}
		r2Fin := &Run{
			ID: "run-2", Namespace: "faber", Name: "ops-hygiene-002", PolicyName: "ops-hygiene",
			Phase: "Cancelled", Error: "first terminal write", FinishedAt: &done1,
		}
		if transitioned, err := st.FinalizeRun(ctx, r2Fin, finStep, finStepEvent, finEvent); !transitioned || err != nil {
			t.Fatalf("first FinalizeRun(run-2) = (%v, %v), want (true, nil)", transitioned, err)
		}
		wantTypes := []string{"run.step", EventRunApprovalExpired}
		for _, wantType := range wantTypes {
			select {
			case gotEv := <-finSubCh:
				if gotEv.Type != wantType || gotEv.RunID != "run-2" || gotEv.ID <= 0 {
					t.Fatalf("unexpected finalized live event: %+v, want type %q", gotEv, wantType)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for FinalizeRun live event %q", wantType)
			}
		}
		r2Dup := &Run{
			ID: "run-2", Namespace: "faber", Name: "ops-hygiene-002", PolicyName: "ops-hygiene",
			Phase: "Failed", Error: "second terminal write", FinishedAt: &done1,
		}
		if transitioned, err := st.FinalizeRun(ctx, r2Dup, &RunStep{RunID: "run-2", Kind: StepKindApproval, Name: "approval_expired"}, finStepEvent, finEvent); transitioned || err != nil {
			t.Fatalf("duplicate FinalizeRun(run-2) = (%v, %v), want (false, nil)", transitioned, err)
		}
		gotR2, err := st.GetRun(ctx, "run-2")
		if err != nil {
			t.Fatalf("GetRun(run-2): %v", err)
		}
		if gotR2.Phase != "Cancelled" || gotR2.Error != "first terminal write" {
			t.Fatalf("duplicate FinalizeRun overwrote run-2: %+v", gotR2)
		}
		r2Steps, err := st.ListSteps(ctx, "run-2")
		if err != nil {
			t.Fatalf("ListSteps(run-2): %v", err)
		}
		if len(r2Steps) != 1 || r2Steps[0].Name != "approval_expired" || r2Steps[0].Seq != 1 {
			t.Fatalf("ListSteps(run-2) = %+v, want 1 approval_expired step with seq 1", r2Steps)
		}
		r2Events, err := st.ListEvents(ctx, EventFilter{RunID: "run-2"})
		if err != nil {
			t.Fatalf("ListEvents(run-2): %v", err)
		}
		if len(r2Events) != 2 || r2Events[0].Type != "run.step" || r2Events[1].Type != EventRunApprovalExpired {
			t.Fatalf("ListEvents(run-2) = %+v, want [run.step, %q]", r2Events, EventRunApprovalExpired)
		}

		got, err := st.GetRun(ctx, "run-1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.Phase != "Succeeded" || !got.PRVerified || got.PRNumber != 42 || got.CostUSD != 0.0145 || got.ModelVerifier != "minimax/MiniMax-M3.1-Flash" {
			t.Fatalf("unexpected GetRun result: %+v", got)
		}
		if got.FinishedAt == nil || !got.FinishedAt.Equal(done1) {
			t.Fatalf("FinishedAt = %v, want %v", got.FinishedAt, done1)
		}

		byNS, err := st.GetRunByNamespacedName(ctx, "faber", "ops-hygiene-001")
		if err != nil || byNS.ID != "run-1" {
			t.Fatalf("GetRunByNamespacedName got (%+v, %v)", byNS, err)
		}
		if _, err := st.GetRunByNamespacedName(ctx, "faber", "does-not-exist"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRunByNamespacedName(missing) err = %v, want ErrNotFound", err)
		}
		if _, err := st.GetRun(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRun(missing) err = %v, want ErrNotFound", err)
		}

		tier1 := 1
		filtered, err := st.ListRuns(ctx, RunFilter{
			PolicyName: "ops-hygiene",
			Phase:      "Succeeded",
			DedupeKey:  "silences.yaml",
			Tier:       &tier1,
			PRState:    "open",
		})
		if err != nil {
			t.Fatalf("ListRuns filtered: %v", err)
		}
		if len(filtered) != 1 || filtered[0].ID != "run-1" {
			t.Fatalf("filtered runs = %+v, want [run-1]", filtered)
		}

		since := t2
		recent, err := st.ListRuns(ctx, RunFilter{Since: &since, Limit: 10})
		if err != nil {
			t.Fatalf("ListRuns since: %v", err)
		}
		if len(recent) != 2 || recent[0].ID != "run-3" || recent[1].ID != "run-2" {
			t.Fatalf("recent runs = %+v, want [run-3, run-2]", recent)
		}

		paged, err := st.ListRuns(ctx, RunFilter{Limit: 1, Offset: 1})
		if err != nil {
			t.Fatalf("ListRuns paged: %v", err)
		}
		if len(paged) != 1 || paged[0].ID != "run-2" {
			t.Fatalf("paged runs = %+v, want [run-2]", paged)
		}
	})

	t.Run("ListRecentByDedupeKey", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		empty, err := st.ListRecentByDedupeKey(ctx, "", "app/plex", 3)
		if err != nil || len(empty) != 0 {
			t.Fatalf("empty policy query = (%+v, %v), want nil", empty, err)
		}

		base := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
		for i := 1; i <= 5; i++ {
			fin := base.Add(time.Duration(i) * time.Hour)
			if err := st.CreateRun(ctx, &Run{
				ID:            fmt.Sprintf("hist-%d", i),
				Namespace:     "faber",
				Name:          fmt.Sprintf("hist-%d", i),
				PolicyName:    "ops-hygiene",
				RepoName:      "home-ops",
				DedupeKey:     "app/plex",
				TargetPath:    "kubernetes/apps/media/plex/app/helmrelease.yaml",
				Phase:         "Succeeded",
				RootCause:     fmt.Sprintf("cause-%d", i),
				PRNumber:      100 + i,
				PRState:       "closed",
				Lesson:        fmt.Sprintf("do not shrink plex #%d", i),
				SuggestedRule: "Protect plex GPU pod memory",
				StartedAt:     fin.Add(-2 * time.Minute),
				FinishedAt:    &fin,
			}); err != nil {
				t.Fatalf("CreateRun %d: %v", i, err)
			}
		}

		// Active (unfinished) run with same dedupe key must NOT appear.
		if err := st.CreateRun(ctx, &Run{
			ID:         "hist-active",
			Namespace:  "faber",
			Name:       "hist-active",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			DedupeKey:  "app/plex",
			Phase:      "Running",
			StartedAt:  base.Add(10 * time.Hour),
		}); err != nil {
			t.Fatalf("CreateRun active: %v", err)
		}

		// Completed run with different dedupe key must NOT appear.
		otherFin := base.Add(12 * time.Hour)
		if err := st.CreateRun(ctx, &Run{
			ID:         "hist-other",
			Namespace:  "faber",
			Name:       "hist-other",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			DedupeKey:  "app/other",
			Phase:      "Succeeded",
			StartedAt:  otherFin.Add(-time.Minute),
			FinishedAt: &otherFin,
		}); err != nil {
			t.Fatalf("CreateRun other: %v", err)
		}

		history, err := st.ListRecentByDedupeKey(ctx, "ops-hygiene", "app/plex", 3)
		if err != nil {
			t.Fatalf("ListRecentByDedupeKey: %v", err)
		}
		if len(history) != 3 {
			t.Fatalf("len(history) = %d, want 3", len(history))
		}
		wantIDs := []string{"hist-5", "hist-4", "hist-3"}
		for i, want := range wantIDs {
			if history[i].RunID != want {
				t.Errorf("history[%d].RunID = %q, want %q", i, history[i].RunID, want)
			}
			if history[i].PRState != "closed" {
				t.Errorf("history[%d].PRState = %q, want closed", i, history[i].PRState)
			}
		}
	})

	t.Run("StepsAndZstdArtifacts", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		if err := st.CreateRun(ctx, &Run{
			ID:         "run-art",
			Namespace:  "faber",
			Name:       "run-art",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			Phase:      "Running",
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		// Foreign key enforcement must reject orphan steps.
		if err := st.AppendStep(ctx, &RunStep{
			RunID: "missing-run",
			Seq:   1,
			Kind:  StepKindLLMTurn,
		}); err == nil {
			t.Fatalf("expected foreign key error for orphan step")
		}

		rawBody := bytes.Repeat([]byte("diff --git a/kubernetes/apps/foo.yaml b/kubernetes/apps/foo.yaml\n+memory: 256Mi\n"), 500)
		art := &Artifact{
			ID:          "art-diff-1",
			RunID:       "run-art",
			Kind:        ArtifactKindGitDiff,
			ContentType: "text/x-diff",
			Body:        rawBody,
		}
		if err := st.PutArtifact(ctx, art); err != nil {
			t.Fatalf("PutArtifact: %v", err)
		}
		if art.SizeBytes != int64(len(rawBody)) {
			t.Fatalf("SizeBytes = %d, want %d", art.SizeBytes, len(rawBody))
		}

		loaded, err := st.GetArtifact(ctx, art.ID)
		if err != nil {
			t.Fatalf("GetArtifact: %v", err)
		}
		if !bytes.Equal(loaded.Body, rawBody) || loaded.Kind != ArtifactKindGitDiff || loaded.ContentType != "text/x-diff" {
			t.Fatalf("decompressed artifact mismatch")
		}
		if _, err := st.GetArtifact(ctx, "missing-art"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetArtifact(missing) err = %v, want ErrNotFound", err)
		}

		metas, err := st.ListArtifacts(ctx, "run-art")
		if err != nil {
			t.Fatalf("ListArtifacts: %v", err)
		}
		if len(metas) != 1 || metas[0].ID != art.ID || metas[0].SizeBytes != int64(len(rawBody)) {
			t.Fatalf("unexpected artifact metas: %+v", metas)
		}

		steps := []*RunStep{
			{RunID: "run-art", Seq: 2, Kind: StepKindToolResult, Name: "prom_query", Truncated: true, RawBlobID: art.ID, DurationMs: 120},
			{RunID: "run-art", Seq: 1, Kind: StepKindLLMTurn, Model: "deepseek", InputTokens: 500, OutputTokens: 80, CostUSD: 0.001},
			{RunID: "run-art", Kind: StepKindApproval, Name: "approval_gate", PayloadJSON: `{"state":"waiting"}`},
		}
		for _, s := range steps {
			if err := st.AppendStep(ctx, s); err != nil {
				t.Fatalf("AppendStep seq=%d: %v", s.Seq, err)
			}
		}

		listed, err := st.ListSteps(ctx, "run-art")
		if err != nil {
			t.Fatalf("ListSteps: %v", err)
		}
		if len(listed) != 3 || listed[0].Seq != 1 || listed[1].Seq != 2 || listed[2].Seq != 3 {
			t.Fatalf("unexpected step sequences: %+v", listed)
		}
		if !listed[1].Truncated || listed[1].RawBlobID != art.ID {
			t.Fatalf("unexpected step[1]: %+v", listed[1])
		}
	})

	t.Run("CheckpointsSaveCASListAndExpire", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		baseTime := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)
		createRun := func(id, policy string) {
			t.Helper()
			if err := st.CreateRun(ctx, &Run{
				ID:         id,
				Namespace:  "faber",
				Name:       "run-" + id,
				PolicyName: policy,
				RepoName:   "home-ops",
				Phase:      "WaitingApproval",
				Tier:       1,
				StartedAt:  baseTime,
			}); err != nil {
				t.Fatalf("CreateRun %s: %v", id, err)
			}
		}

		createRun("cp-run-1", "flux-fixer")
		createRun("cp-run-2", "flux-fixer")
		createRun("cp-run-3", "ops-hygiene")

		blob := bytes.Repeat([]byte(`{"diff":"+memory: 512Mi\n","route":"open-pr"}`), 50)
		if err := st.SaveCheckpoint(ctx, &Checkpoint{
			RunID:           "cp-run-1",
			PolicyNamespace: "faber",
			PolicyName:      "flux-fixer",
			RepoName:        "home-ops",
			CheckpointBlob:  blob,
			Decision:        ApprovalDecisionPending,
			ExpiresAt:       baseTime.Add(24 * time.Hour),
			CreatedAt:       baseTime,
			UpdatedAt:       baseTime,
		}); err != nil {
			t.Fatalf("SaveCheckpoint cp-run-1: %v", err)
		}

		got, err := st.GetCheckpoint(ctx, "cp-run-1")
		if err != nil {
			t.Fatalf("GetCheckpoint cp-run-1: %v", err)
		}
		if !bytes.Equal(got.CheckpointBlob, blob) {
			t.Fatalf("decompressed checkpoint blob mismatch")
		}
		if got.Decision != ApprovalDecisionPending || !got.ExpiresAt.Equal(baseTime.Add(24*time.Hour)) {
			t.Fatalf("unexpected checkpoint metadata: %+v", got)
		}

		if _, err := st.GetCheckpoint(ctx, "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetCheckpoint(missing) err = %v, want ErrNotFound", err)
		}
		if _, err := st.DecideCheckpoint(ctx, "missing", ApprovalDecisionApproved, "jan", "", baseTime); !errors.Is(err, ErrNotFound) {
			t.Fatalf("DecideCheckpoint(missing) err = %v, want ErrNotFound", err)
		}

		if err := st.SaveCheckpoint(ctx, &Checkpoint{
			RunID:           "cp-run-2",
			PolicyNamespace: "faber",
			PolicyName:      "flux-fixer",
			RepoName:        "home-ops",
			CheckpointBlob:  []byte(`{"step":2}`),
			ExpiresAt:       baseTime.Add(1 * time.Hour),
			CreatedAt:       baseTime,
		}); err != nil {
			t.Fatalf("SaveCheckpoint cp-run-2: %v", err)
		}
		if err := st.SaveCheckpoint(ctx, &Checkpoint{
			RunID:           "cp-run-3",
			PolicyNamespace: "faber",
			PolicyName:      "ops-hygiene",
			RepoName:        "home-ops",
			CheckpointBlob:  []byte(`{"step":3}`),
			ExpiresAt:       baseTime.Add(2 * time.Hour),
			CreatedAt:       baseTime,
		}); err != nil {
			t.Fatalf("SaveCheckpoint cp-run-3: %v", err)
		}

		allPending, err := st.ListPendingApprovals(ctx, "")
		if err != nil {
			t.Fatalf("ListPendingApprovals(all): %v", err)
		}
		if len(allPending) != 3 || allPending[0].RunID != "cp-run-2" || allPending[1].RunID != "cp-run-3" || allPending[2].RunID != "cp-run-1" {
			t.Fatalf("unexpected pending order: %+v", allPending)
		}
		filtered, err := st.ListPendingApprovals(ctx, "flux-fixer")
		if err != nil {
			t.Fatalf("ListPendingApprovals(flux-fixer): %v", err)
		}
		if len(filtered) != 2 {
			t.Fatalf("filtered pending count = %d, want 2", len(filtered))
		}

		const contenders = 8
		var (
			wg        sync.WaitGroup
			wins      int
			conflicts int
			mu        sync.Mutex
		)
		decidedAt := baseTime.Add(5 * time.Minute)
		for i := 0; i < contenders; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				dec := ApprovalDecisionApproved
				if idx%2 == 1 {
					dec = ApprovalDecisionRejected
				}
				_, decErr := st.DecideCheckpoint(ctx, "cp-run-1", dec, "jan", "lgtm", decidedAt)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case decErr == nil:
					wins++
				case errors.Is(decErr, ErrConflict):
					conflicts++
				default:
					t.Errorf("unexpected DecideCheckpoint error: %v", decErr)
				}
			}(i)
		}
		wg.Wait()
		if wins != 1 || conflicts != contenders-1 {
			t.Fatalf("atomic CAS results: wins=%d conflicts=%d, want 1 and %d", wins, conflicts, contenders-1)
		}

		decidedCP, err := st.GetCheckpoint(ctx, "cp-run-1")
		if err != nil {
			t.Fatalf("GetCheckpoint after CAS: %v", err)
		}
		if decidedCP.DecidedAt == nil || !decidedCP.DecidedAt.Equal(decidedAt) || decidedCP.DecidedBy != "jan" || decidedCP.Comment != "lgtm" {
			t.Fatalf("unexpected decided checkpoint: %+v", decidedCP)
		}

		expired, err := st.ExpirePendingCheckpoints(ctx, baseTime.Add(90*time.Minute))
		if err != nil {
			t.Fatalf("ExpirePendingCheckpoints: %v", err)
		}
		if len(expired) != 1 || expired[0].RunID != "cp-run-2" || expired[0].Decision != ApprovalDecisionExpired {
			t.Fatalf("unexpected expired checkpoints: %+v", expired)
		}

		if _, err := st.DecideCheckpoint(ctx, "cp-run-2", ApprovalDecisionApproved, "jan", "", baseTime.Add(91*time.Minute)); !errors.Is(err, ErrConflict) {
			t.Fatalf("DecideCheckpoint on expired checkpoint err = %v, want ErrConflict", err)
		}

		remaining, err := st.ListPendingApprovals(ctx, "")
		if err != nil {
			t.Fatalf("ListPendingApprovals remaining: %v", err)
		}
		if len(remaining) != 1 || remaining[0].RunID != "cp-run-3" {
			t.Fatalf("remaining pending = %+v, want [cp-run-3]", remaining)
		}
	})

	t.Run("ListExpiredCheckpointsForFinalization", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			id, phase string
			decision  ApprovalDecision
			expires   time.Time
		}{
			{"pending", "WaitingApproval", ApprovalDecisionPending, now},
			{"rejected", "WaitingApproval", ApprovalDecisionRejected, now},
			{"succeeded", "Succeeded", ApprovalDecisionExpired, now},
			{"failed", "Failed", ApprovalDecisionExpired, now},
			{"skipped", "Skipped", ApprovalDecisionExpired, now},
			{"cancelled", "Cancelled", ApprovalDecisionExpired, now},
			{"older", "WaitingApproval", ApprovalDecisionExpired, now.Add(time.Minute)},
			{"a-tied", "WaitingApproval", ApprovalDecisionExpired, now.Add(2 * time.Minute)},
			{"b-tied", "Running", ApprovalDecisionExpired, now.Add(2 * time.Minute)},
		} {
			if err := st.CreateRun(ctx, &Run{
				ID: tc.id, Namespace: "ops", Name: tc.id, PolicyName: "approval", Phase: tc.phase, StartedAt: now,
			}); err != nil {
				t.Fatalf("CreateRun(%q): %v", tc.id, err)
			}
			if err := st.SaveCheckpoint(ctx, &Checkpoint{
				RunID: tc.id, PolicyNamespace: "ops", PolicyName: "approval", Decision: tc.decision, ExpiresAt: tc.expires,
				CheckpointBlob: []byte(`{"step":1}`),
			}); err != nil {
				t.Fatalf("SaveCheckpoint(%q): %v", tc.id, err)
			}
		}

		for _, limit := range []int{2, 10} {
			got, err := st.ListExpiredCheckpointsForFinalization(ctx, nil, limit)
			if err != nil {
				t.Fatalf("ListExpiredCheckpointsForFinalization(%d): %v", limit, err)
			}
			want := []string{"older", "a-tied", "b-tied"}[:min(limit, 3)]
			if len(got) != len(want) {
				t.Fatalf("ListExpiredCheckpointsForFinalization(%d) returned %d rows, want %d", limit, len(got), len(want))
			}
			for i, cp := range got {
				if cp.RunID != want[i] || cp.Decision != ApprovalDecisionExpired || string(cp.CheckpointBlob) != `{"step":1}` {
					t.Fatalf("checkpoint %d = %+v, want expired %q with payload", i, cp, want[i])
				}
			}
		}

		// Cursor pagination walks past tied expires_at rows without skipping or repeating.
		var walked []string
		var cursor *ExpiredCheckpointCursor
		for {
			page, err := st.ListExpiredCheckpointsForFinalization(ctx, cursor, 1)
			if err != nil {
				t.Fatalf("cursor page after %+v: %v", cursor, err)
			}
			if len(page) == 0 {
				break
			}
			walked = append(walked, page[0].RunID)
			cursor = &ExpiredCheckpointCursor{
				ExpiresAt: page[0].ExpiresAt,
				RunID:     page[0].RunID,
			}
		}
		wantWalked := []string{"older", "a-tied", "b-tied"}
		if len(walked) != len(wantWalked) {
			t.Fatalf("cursor walked %v, want %v", walked, wantWalked)
		}
		for i := range wantWalked {
			if walked[i] != wantWalked[i] {
				t.Fatalf("cursor walked %v, want %v", walked, wantWalked)
			}
		}
	})

	t.Run("OverviewStats", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		t2d := now.Add(-48 * time.Hour)
		t10d := now.Add(-10 * 24 * time.Hour)
		t40d := now.Add(-40 * 24 * time.Hour)
		fin2d := t2d.Add(30 * time.Second)
		fin10d := t10d.Add(45 * time.Second)
		fin40d := t40d.Add(20 * time.Second)

		runs := []*Run{
			{
				ID:           "ov-active",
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
				ID:           "ov-7d-merged",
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
				ID:           "ov-10d-failed",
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
				ID:           "ov-40d-closed",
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

		if err := st.AppendStep(ctx, &RunStep{
			RunID:       "ov-10d-failed",
			Kind:        StepKindDiffGate,
			Name:        "diff_policy_gate",
			PayloadJSON: `{"allowed":false,"violations":[{"reason":"denied_path","path":"talos/machine.yaml"},{"reason":"gpu_pod_protected","path":"kubernetes/apps/ai/llmkube/hr.yaml"}]}`,
		}); err != nil {
			t.Fatalf("AppendStep denied: %v", err)
		}
		if err := st.AppendStep(ctx, &RunStep{
			RunID:       "ov-7d-merged",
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
		if stats.TotalRuns != 4 || math.Abs(stats.TotalCostUSD-0.10) > 1e-9 || math.Abs(stats.CacheHitRatio-0.6) > 1e-9 {
			t.Fatalf("unexpected totals: runs=%d cost=%f cache=%f", stats.TotalRuns, stats.TotalCostUSD, stats.CacheHitRatio)
		}
		if stats.PRs.Opened != 2 || stats.PRs.Merged != 1 || stats.PRs.Closed != 1 || stats.PRs.Verified != 1 || stats.PRs.Skipped != 1 {
			t.Fatalf("unexpected PR stats: %+v", stats.PRs)
		}
		if stats.PolicyDenialsTotal != 2 || stats.PolicyDenials["denied_path"] != 1 || stats.PolicyDenials["gpu_pod_protected"] != 1 {
			t.Fatalf("unexpected policy denials: total=%d map=%v", stats.PolicyDenialsTotal, stats.PolicyDenials)
		}
		if len(stats.Policies) != 2 || stats.Policies[0].PolicyName != "flux-fix" || stats.Policies[1].PolicyName != "ops-hygiene" {
			t.Fatalf("unexpected policy summaries: %+v", stats.Policies)
		}
	})

	t.Run("OverviewStatsDeduplicatesSamePR", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		now := time.Now().UTC().Truncate(time.Second)

		runs := []*Run{
			{
				ID:          "pr-dup-1",
				Namespace:   "faber",
				Name:        "flux-failure-fixer-aa",
				PolicyName:  "flux-failure-fixer",
				RepoName:    "home-ops",
				Phase:       "Succeeded",
				Tier:        1,
				PRNumber:    1999,
				PRURL:       "https://github.com/janpuc/home-ops/pull/1999",
				PRState:     "open",
				PRCommitSHA: "e79c6648",
				PRVerified:  true,
				StartedAt:   now.Add(-20 * time.Minute),
			},
			{
				ID:          "pr-dup-2",
				Namespace:   "faber",
				Name:        "flux-failure-fixer-ed",
				PolicyName:  "flux-failure-fixer",
				RepoName:    "home-ops",
				Phase:       "Succeeded",
				Tier:        1,
				PRNumber:    1999,
				PRURL:       "https://github.com/janpuc/home-ops/pull/1999",
				PRState:     "merged",
				PRCommitSHA: "6fd1e0ad",
				PRVerified:  true,
				StartedAt:   now.Add(-10 * time.Minute),
			},
			{
				ID:          "pr-other-repo",
				Namespace:   "faber",
				Name:        "other-policy-1",
				PolicyName:  "other-policy",
				RepoName:    "other-repo",
				Phase:       "Succeeded",
				Tier:        1,
				PRNumber:    1999,
				PRURL:       "https://github.com/janpuc/other-repo/pull/1999",
				PRState:     "closed",
				PRCommitSHA: "12345678",
				PRVerified:  false,
				StartedAt:   now.Add(-5 * time.Minute),
			},
		}
		for _, r := range runs {
			if err := st.CreateRun(ctx, r); err != nil {
				t.Fatalf("CreateRun %s: %v", r.ID, err)
			}
		}

		stats, err := st.GetOverviewStats(ctx, now)
		if err != nil {
			t.Fatalf("GetOverviewStats: %v", err)
		}
		if stats.PRs.Opened != 2 || stats.PRs.Open != 0 || stats.PRs.Merged != 1 || stats.PRs.Closed != 1 || stats.PRs.Verified != 1 {
			t.Fatalf("unexpected deduped global PR stats: %+v", stats.PRs)
		}
		var fluxPol *PolicySummary
		for i := range stats.Policies {
			if stats.Policies[i].PolicyName == "flux-failure-fixer" {
				fluxPol = &stats.Policies[i]
				break
			}
		}
		if fluxPol == nil {
			t.Fatalf("missing flux-failure-fixer policy summary")
		}
		if fluxPol.PRsOpened != 1 || fluxPol.PRsMerged != 1 || fluxPol.PRsClosed != 0 || fluxPol.PRsVerified != 1 {
			t.Fatalf("unexpected deduped per-policy PR stats: %+v", *fluxPol)
		}
	})

	t.Run("EventsReplayAndSingleInstanceDedupe", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		for _, id := range []string{"ev-run-a", "ev-run-b"} {
			if err := st.CreateRun(ctx, &Run{
				ID:         id,
				Namespace:  "faber",
				Name:       id,
				PolicyName: "ops-hygiene",
				RepoName:   "home-ops",
				Phase:      "Running",
			}); err != nil {
				t.Fatalf("CreateRun %s: %v", id, err)
			}
		}

		subCtx, cancelSub := context.WithCancel(ctx)
		defer cancelSub()

		chA, unsubA := st.Subscribe(subCtx, EventFilter{RunID: "ev-run-a"})
		defer unsubA()
		chAll, unsubAll := st.Subscribe(subCtx, EventFilter{PolicyName: "ops-hygiene"})
		defer unsubAll()

		ev1, err := st.Publish(ctx, RunEvent{
			RunID:       "ev-run-a",
			PolicyName:  "ops-hygiene",
			Type:        "run.started",
			PayloadJSON: `{"phase":"Running"}`,
		})
		if err != nil {
			t.Fatalf("Publish ev1: %v", err)
		}
		ev2, err := st.Publish(ctx, RunEvent{
			RunID:       "ev-run-b",
			PolicyName:  "ops-hygiene",
			Type:        EventRunWaitingApproval,
			PayloadJSON: `{"phase":"WaitingApproval"}`,
		})
		if err != nil {
			t.Fatalf("Publish ev2: %v", err)
		}

		select {
		case got := <-chA:
			if got.ID != ev1.ID || got.RunID != "ev-run-a" {
				t.Fatalf("chA got %+v, want %+v", got, ev1)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for event on chA")
		}

		for _, want := range []int64{ev1.ID, ev2.ID} {
			select {
			case got := <-chAll:
				if got.ID != want {
					t.Fatalf("chAll got ID %d, want %d", got.ID, want)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for event %d on chAll", want)
			}
		}

		// Ensure a single store instance does NOT deliver duplicate events via LISTEN/NOTIFY echo.
		select {
		case dup := <-chA:
			t.Fatalf("unexpected duplicate event delivered on single instance: %+v", dup)
		case dup := <-chAll:
			t.Fatalf("unexpected duplicate event delivered on single instance: %+v", dup)
		case <-time.After(150 * time.Millisecond):
		}

		replayed, err := st.ListEvents(ctx, EventFilter{PolicyName: "ops-hygiene", AfterID: ev1.ID})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		if len(replayed) != 1 || replayed[0].ID != ev2.ID || replayed[0].Type != EventRunWaitingApproval {
			t.Fatalf("replayed = %+v, want [%d]", replayed, ev2.ID)
		}
	})

	t.Run("ConcurrentWorkload", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		const workers = 6
		const stepsPerRun = 4

		var wg sync.WaitGroup
		errCh := make(chan error, workers*4)

		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				runID := fmt.Sprintf("conc-run-%d", idx)
				if err := st.CreateRun(ctx, &Run{
					ID:         runID,
					Namespace:  "faber",
					Name:       runID,
					PolicyName: "ops-hygiene",
					RepoName:   "home-ops",
					Phase:      "Running",
				}); err != nil {
					errCh <- err
					return
				}
				for s := 0; s < stepsPerRun; s++ {
					if err := st.AppendStep(ctx, &RunStep{
						RunID: runID,
						Kind:  StepKindToolCall,
						Name:  "k8s_get",
					}); err != nil {
						errCh <- err
						return
					}
					if _, err := st.Publish(ctx, RunEvent{
						RunID:       runID,
						PolicyName:  "ops-hygiene",
						Type:        "step.appended",
						PayloadJSON: fmt.Sprintf(`{"idx":%d}`, s),
					}); err != nil {
						errCh <- err
						return
					}
				}
				if err := st.PutArtifact(ctx, &Artifact{
					RunID:       runID,
					Kind:        ArtifactKindToolStdout,
					ContentType: "text/plain",
					Body:        []byte(fmt.Sprintf("stdout for worker %d", idx)),
				}); err != nil {
					errCh <- err
					return
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent store error: %v", err)
		}

		events, err := st.ListEvents(ctx, EventFilter{Limit: 100})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		if len(events) != workers*stepsPerRun {
			t.Fatalf("persisted events = %d, want %d", len(events), workers*stepsPerRun)
		}
	})

	t.Run("SumCostSince", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		now := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
		runs := []*Run{
			{
				ID:         "cost-old",
				Namespace:  "faber",
				Name:       "cost-old",
				PolicyName: "ops-hygiene",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				CostUSD:    1.25,
				StartedAt:  now.Add(-25 * time.Hour),
			},
			{
				ID:         "cost-boundary",
				Namespace:  "faber",
				Name:       "cost-boundary",
				PolicyName: "ops-hygiene",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				CostUSD:    0.40,
				StartedAt:  now.Add(-24 * time.Hour),
			},
			{
				ID:         "cost-recent-a",
				Namespace:  "faber",
				Name:       "cost-recent-a",
				PolicyName: "flux-fixer",
				RepoName:   "home-ops",
				Phase:      "Failed",
				CostUSD:    0.35,
				StartedAt:  now.Add(-2 * time.Hour),
			},
			{
				ID:         "cost-recent-b",
				Namespace:  "faber",
				Name:       "cost-recent-b",
				PolicyName: "flux-fixer",
				RepoName:   "home-ops",
				Phase:      "Running",
				CostUSD:    0.10,
				StartedAt:  now.Add(-5 * time.Minute),
			},
		}
		for _, r := range runs {
			if err := st.CreateRun(ctx, r); err != nil {
				t.Fatalf("CreateRun %s: %v", r.ID, err)
			}
		}

		got24h, err := st.SumCostSince(ctx, now.Add(-24*time.Hour))
		if err != nil {
			t.Fatalf("SumCostSince(24h): %v", err)
		}
		if math.Abs(got24h-0.85) > 1e-9 {
			t.Fatalf("SumCostSince(24h) = %.6f, want 0.85", got24h)
		}

		gotAll, err := st.SumCostSince(ctx, time.Time{})
		if err != nil {
			t.Fatalf("SumCostSince(zero): %v", err)
		}
		if math.Abs(gotAll-2.10) > 1e-9 {
			t.Fatalf("SumCostSince(zero) = %.6f, want 2.10", gotAll)
		}
	})

	t.Run("SumCostSinceByNamespace", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		now := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
		runs := []*Run{
			{
				ID:         "ns-a-old",
				Namespace:  "team-a",
				Name:       "ns-a-old",
				PolicyName: "p-a",
				RepoName:   "repo-a",
				Phase:      "Succeeded",
				CostUSD:    2.00,
				StartedAt:  now.Add(-26 * time.Hour),
			},
			{
				ID:         "ns-a-recent-1",
				Namespace:  "team-a",
				Name:       "ns-a-recent-1",
				PolicyName: "p-a",
				RepoName:   "repo-a",
				Phase:      "Succeeded",
				CostUSD:    0.60,
				StartedAt:  now.Add(-24 * time.Hour),
			},
			{
				ID:         "ns-a-recent-2",
				Namespace:  "team-a",
				Name:       "ns-a-recent-2",
				PolicyName: "p-a-2",
				RepoName:   "repo-a",
				Phase:      "Failed",
				CostUSD:    0.25,
				StartedAt:  now.Add(-1 * time.Hour),
			},
			{
				ID:         "ns-b-recent",
				Namespace:  "team-b",
				Name:       "ns-b-recent",
				PolicyName: "p-b",
				RepoName:   "repo-b",
				Phase:      "Succeeded",
				CostUSD:    4.50,
				StartedAt:  now.Add(-30 * time.Minute),
			},
		}
		for _, r := range runs {
			if err := st.CreateRun(ctx, r); err != nil {
				t.Fatalf("CreateRun %s: %v", r.ID, err)
			}
		}

		gotA24h, err := st.SumCostSinceByNamespace(ctx, "team-a", now.Add(-24*time.Hour))
		if err != nil {
			t.Fatalf("SumCostSinceByNamespace(team-a, 24h): %v", err)
		}
		if math.Abs(gotA24h-0.85) > 1e-9 {
			t.Fatalf("team-a 24h cost = %.6f, want 0.85", gotA24h)
		}

		gotAAll, err := st.SumCostSinceByNamespace(ctx, "team-a", time.Time{})
		if err != nil {
			t.Fatalf("SumCostSinceByNamespace(team-a, zero): %v", err)
		}
		if math.Abs(gotAAll-2.85) > 1e-9 {
			t.Fatalf("team-a total cost = %.6f, want 2.85", gotAAll)
		}

		gotB24h, err := st.SumCostSinceByNamespace(ctx, "team-b", now.Add(-24*time.Hour))
		if err != nil {
			t.Fatalf("SumCostSinceByNamespace(team-b, 24h): %v", err)
		}
		if math.Abs(gotB24h-4.50) > 1e-9 {
			t.Fatalf("team-b 24h cost = %.6f, want 4.50", gotB24h)
		}

		gotEmpty, err := st.SumCostSinceByNamespace(ctx, "team-c", now.Add(-24*time.Hour))
		if err != nil {
			t.Fatalf("SumCostSinceByNamespace(team-c, 24h): %v", err)
		}
		if gotEmpty != 0 {
			t.Fatalf("team-c 24h cost = %.6f, want 0", gotEmpty)
		}
	})

	t.Run("PruneExpiredDataAndCompact", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		cutoff := now.Add(-90 * 24 * time.Hour)
		oldFin := cutoff.Add(-48 * time.Hour)
		recentFin := cutoff.Add(48 * time.Hour)

		seedWithChildren := func(id, phase string, startedAt time.Time, finishedAt *time.Time, withCheckpoint bool) {
			t.Helper()
			if err := st.CreateRun(ctx, &Run{
				ID:         id,
				Namespace:  "faber",
				Name:       id,
				PolicyName: "ops-hygiene",
				RepoName:   "home-ops",
				Phase:      phase,
				StartedAt:  startedAt,
				FinishedAt: finishedAt,
			}); err != nil {
				t.Fatalf("CreateRun %s: %v", id, err)
			}
			if err := st.AppendStep(ctx, &RunStep{
				RunID: id,
				Seq:   1,
				Kind:  StepKindLLMTurn,
				Name:  "turn-1",
			}); err != nil {
				t.Fatalf("AppendStep %s: %v", id, err)
			}
			if err := st.PutArtifact(ctx, &Artifact{
				ID:          "art-" + id,
				RunID:       id,
				Kind:        ArtifactKindGitDiff,
				ContentType: "text/x-diff",
				Body:        []byte("+line\n"),
			}); err != nil {
				t.Fatalf("PutArtifact %s: %v", id, err)
			}
			if _, err := st.Publish(ctx, RunEvent{
				RunID:       id,
				PolicyName:  "ops-hygiene",
				Type:        "run.updated",
				PayloadJSON: `{"phase":"` + phase + `"}`,
			}); err != nil {
				t.Fatalf("Publish %s: %v", id, err)
			}
			if withCheckpoint {
				if err := st.SaveCheckpoint(ctx, &Checkpoint{
					RunID:           id,
					PolicyNamespace: "faber",
					PolicyName:      "ops-hygiene",
					RepoName:        "home-ops",
					CheckpointBlob:  []byte(`{"ok":true}`),
					Decision:        ApprovalDecisionApproved,
					ExpiresAt:       now.Add(time.Hour),
				}); err != nil {
					t.Fatalf("SaveCheckpoint %s: %v", id, err)
				}
			}
		}

		seedWithChildren("old-succeeded", "Succeeded", oldFin.Add(-time.Minute), &oldFin, true)
		seedWithChildren("old-failed", "Failed", oldFin.Add(-2*time.Minute), &oldFin, false)
		seedWithChildren("old-running", "Running", oldFin.Add(-3*time.Minute), nil, false)
		seedWithChildren("old-waiting", "WaitingApproval", oldFin.Add(-4*time.Minute), nil, true)
		seedWithChildren("recent-succeeded", "Succeeded", recentFin.Add(-time.Minute), &recentFin, true)

		stats, err := st.PruneExpiredData(ctx, cutoff)
		if err != nil {
			t.Fatalf("PruneExpiredData: %v", err)
		}
		if stats.RunsDeleted != 2 {
			t.Fatalf("RunsDeleted = %d, want 2", stats.RunsDeleted)
		}
		if stats.StepsDeleted != 2 || stats.ArtifactsDeleted != 2 || stats.EventsDeleted != 2 || stats.CheckpointsDeleted != 1 {
			t.Fatalf("unexpected cascaded prune stats: %+v", stats)
		}

		// Expired runs and all cascaded children must be gone.
		for _, goneID := range []string{"old-succeeded", "old-failed"} {
			if _, err := st.GetRun(ctx, goneID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected run %s to be pruned, err=%v", goneID, err)
			}
			if _, err := st.GetArtifact(ctx, "art-"+goneID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected artifact for %s to cascade delete, err=%v", goneID, err)
			}
			steps, err := st.ListSteps(ctx, goneID)
			if err != nil || len(steps) != 0 {
				t.Fatalf("expected 0 steps for %s, got %d (err=%v)", goneID, len(steps), err)
			}
			evs, err := st.ListEvents(ctx, EventFilter{RunID: goneID})
			if err != nil || len(evs) != 0 {
				t.Fatalf("expected 0 events for %s, got %d (err=%v)", goneID, len(evs), err)
			}
			if _, err := st.GetCheckpoint(ctx, goneID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected checkpoint for %s to be gone, err=%v", goneID, err)
			}
		}

		// Active, WaitingApproval and recent terminal runs must be preserved intact.
		for _, keepID := range []string{"old-running", "old-waiting", "recent-succeeded"} {
			if _, err := st.GetRun(ctx, keepID); err != nil {
				t.Fatalf("expected run %s to be preserved: %v", keepID, err)
			}
			if _, err := st.GetArtifact(ctx, "art-"+keepID); err != nil {
				t.Fatalf("expected artifact for %s to be preserved: %v", keepID, err)
			}
		}

		if err := st.Compact(ctx); err != nil {
			t.Fatalf("Compact: %v", err)
		}
	})

	t.Run("TriggerCursors", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		// Empty key must fail validation.
		if _, err := st.GetTriggerCursor(ctx, "   "); err == nil {
			t.Fatal("expected error for empty trigger cursor key on Get")
		}
		if err := st.UpsertTriggerCursor(ctx, TriggerCursor{Key: ""}); err == nil {
			t.Fatal("expected error for empty trigger cursor key on Upsert")
		}

		// Missing key returns (nil, nil).
		missing, err := st.GetTriggerCursor(ctx, "httppoll:faber/cve-watch/feed")
		if err != nil {
			t.Fatalf("GetTriggerCursor missing: %v", err)
		}
		if missing != nil {
			t.Fatalf("expected nil cursor for missing key, got %+v", missing)
		}

		t1 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		if err := st.UpsertTriggerCursor(ctx, TriggerCursor{
			Key:       "httppoll:faber/cve-watch/feed",
			Cursor:    "CVE-2026-1001",
			ETag:      `W/"abc123"`,
			UpdatedAt: t1,
		}); err != nil {
			t.Fatalf("UpsertTriggerCursor insert: %v", err)
		}

		got, err := st.GetTriggerCursor(ctx, "httppoll:faber/cve-watch/feed")
		if err != nil {
			t.Fatalf("GetTriggerCursor after insert: %v", err)
		}
		if got == nil {
			t.Fatal("expected non-nil cursor after insert")
		}
		if got.Key != "httppoll:faber/cve-watch/feed" || got.Cursor != "CVE-2026-1001" || got.ETag != `W/"abc123"` {
			t.Fatalf("unexpected cursor after insert: %+v", got)
		}
		if !got.UpdatedAt.Equal(t1) {
			t.Fatalf("UpdatedAt = %v, want %v", got.UpdatedAt, t1)
		}

		// Update existing cursor.
		t2 := t1.Add(5 * time.Minute)
		if err := st.UpsertTriggerCursor(ctx, TriggerCursor{
			Key:       "httppoll:faber/cve-watch/feed",
			Cursor:    "CVE-2026-1002",
			ETag:      `"def456"`,
			UpdatedAt: t2,
		}); err != nil {
			t.Fatalf("UpsertTriggerCursor update: %v", err)
		}
		updated, err := st.GetTriggerCursor(ctx, "httppoll:faber/cve-watch/feed")
		if err != nil {
			t.Fatalf("GetTriggerCursor after update: %v", err)
		}
		if updated == nil || updated.Cursor != "CVE-2026-1002" || updated.ETag != `"def456"` || !updated.UpdatedAt.Equal(t2) {
			t.Fatalf("unexpected cursor after update: %+v", updated)
		}
	})

	t.Run("SystemPauseState", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		// Default state when unset is unpaused.
		initial, err := st.GetSystemPauseState(ctx)
		if err != nil {
			t.Fatalf("GetSystemPauseState initial: %v", err)
		}
		if initial.Paused || initial.Reason != "" || initial.Actor != "" || initial.Origin != "" {
			t.Fatalf("expected zero unpaused initial state, got %+v", initial)
		}

		t1 := time.Date(2026, 11, 30, 14, 30, 0, 0, time.UTC)
		wantPaused := SystemPauseState{
			Paused:    true,
			Reason:    "incident bridge active",
			Actor:     "jan@faberops.dev",
			Origin:    "cli",
			UpdatedAt: t1,
		}
		if err := st.SetSystemPauseState(ctx, wantPaused); err != nil {
			t.Fatalf("SetSystemPauseState pause: %v", err)
		}

		got, err := st.GetSystemPauseState(ctx)
		if err != nil {
			t.Fatalf("GetSystemPauseState after pause: %v", err)
		}
		if !got.Paused || got.Reason != wantPaused.Reason || got.Actor != wantPaused.Actor || got.Origin != wantPaused.Origin || !got.UpdatedAt.Equal(t1) {
			t.Fatalf("got pause state %+v, want %+v", got, wantPaused)
		}

		// Resume overwrites the singleton row cleanly.
		t2 := t1.Add(15 * time.Minute)
		wantResumed := SystemPauseState{
			Paused:    false,
			Reason:    "incident resolved",
			Actor:     "jan@faberops.dev",
			Origin:    "ui",
			UpdatedAt: t2,
		}
		if err := st.SetSystemPauseState(ctx, wantResumed); err != nil {
			t.Fatalf("SetSystemPauseState resume: %v", err)
		}
		got2, err := st.GetSystemPauseState(ctx)
		if err != nil {
			t.Fatalf("GetSystemPauseState after resume: %v", err)
		}
		if got2.Paused || got2.Reason != wantResumed.Reason || got2.Origin != wantResumed.Origin || !got2.UpdatedAt.Equal(t2) {
			t.Fatalf("got resumed state %+v, want %+v", got2, wantResumed)
		}
	})

	t.Run("ShadowScorecard", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		now := time.Now().UTC().Truncate(time.Second)
		since7d := now.Add(-7 * 24 * time.Hour)
		oldTime := now.Add(-14 * 24 * time.Hour)

		// Empty store returns empty ByPolicy slice (not nil).
		emptyCard, err := st.GetShadowScorecard(ctx, since7d, nil)
		if err != nil {
			t.Fatalf("GetShadowScorecard empty: %v", err)
		}
		if emptyCard.WindowDays != 7 || emptyCard.TotalRuns != 0 || emptyCard.ShadowRuns != 0 || emptyCard.ByPolicy == nil || len(emptyCard.ByPolicy) != 0 {
			t.Fatalf("unexpected empty scorecard: %+v", emptyCard)
		}

		runs := []*Run{
			{
				ID:         "sc-old-shadow",
				Namespace:  "faber",
				Name:       "old-shadow",
				PolicyName: "db-healer",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				DryRun:     true,
				OutputJSON: `{"shadowPlan":{"wouldExecute":["k8sAction"],"summary":"would restart"}}`,
				CostUSD:    0.50,
				StartedAt:  oldTime,
			},
			{
				ID:         "sc-live-1",
				Namespace:  "faber",
				Name:       "live-1",
				PolicyName: "db-healer",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				DryRun:     false,
				OutputJSON: `{"summary":"ok"}`,
				CostUSD:    0.20,
				StartedAt:  now.Add(-2 * time.Hour),
			},
			{
				ID:         "sc-shadow-1",
				Namespace:  "faber",
				Name:       "shadow-1",
				PolicyName: "db-healer",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				DryRun:     true,
				OutputJSON: `{"shadowPlan":{"wouldExecute":["k8sAction","openPR"],"targets":["deploy/api"]}}`,
				CostUSD:    0.12,
				StartedAt:  now.Add(-90 * time.Minute),
			},
			{
				ID:         "sc-shadow-2",
				Namespace:  "faber",
				Name:       "shadow-2",
				PolicyName: "db-healer",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				DryRun:     true,
				OutputJSON: `{"summary":"healthy"}`,
				CostUSD:    0.05,
				StartedAt:  now.Add(-60 * time.Minute),
			},
			{
				ID:         "sc-shadow-step",
				Namespace:  "team-a",
				Name:       "shadow-step",
				PolicyName: "cert-watch",
				RepoName:   "home-ops",
				Phase:      "Succeeded",
				DryRun:     false,
				OutputJSON: `{"shadowMode":true}`,
				CostUSD:    0.08,
				StartedAt:  now.Add(-30 * time.Minute),
			},
		}
		for _, r := range runs {
			if err := st.CreateRun(ctx, r); err != nil {
				t.Fatalf("CreateRun %s: %v", r.ID, err)
			}
		}
		if err := st.AppendStep(ctx, &RunStep{
			RunID:       "sc-shadow-step",
			Seq:         1,
			Kind:        StepKindAction,
			Name:        "restart-deployment",
			PayloadJSON: `{"status":"shadow","action":"k8sAction"}`,
		}); err != nil {
			t.Fatalf("AppendStep shadow action: %v", err)
		}

		// All namespaces within 7d window.
		card, err := st.GetShadowScorecard(ctx, since7d, nil)
		if err != nil {
			t.Fatalf("GetShadowScorecard all: %v", err)
		}
		if card.WindowDays != 7 {
			t.Fatalf("WindowDays = %d, want 7", card.WindowDays)
		}
		if card.TotalRuns != 4 {
			t.Fatalf("TotalRuns = %d, want 4", card.TotalRuns)
		}
		if card.ShadowRuns != 3 {
			t.Fatalf("ShadowRuns = %d, want 3", card.ShadowRuns)
		}
		if card.ProposedActions != 3 {
			t.Fatalf("ProposedActions = %d, want 3", card.ProposedActions)
		}
		if math.Abs(card.TotalCostUSD-0.25) > 1e-6 {
			t.Fatalf("TotalCostUSD = %f, want 0.25", card.TotalCostUSD)
		}
		if len(card.ByPolicy) != 2 {
			t.Fatalf("ByPolicy len = %d, want 2: %+v", len(card.ByPolicy), card.ByPolicy)
		}
		if card.ByPolicy[0].Namespace != "faber" || card.ByPolicy[0].PolicyName != "db-healer" || card.ByPolicy[0].Runs != 2 || card.ByPolicy[0].ProposedActions != 2 || math.Abs(card.ByPolicy[0].CostUSD-0.17) > 1e-6 {
			t.Fatalf("unexpected ByPolicy[0]: %+v", card.ByPolicy[0])
		}
		if card.ByPolicy[1].Namespace != "team-a" || card.ByPolicy[1].PolicyName != "cert-watch" || card.ByPolicy[1].Runs != 1 || card.ByPolicy[1].ProposedActions != 1 || math.Abs(card.ByPolicy[1].CostUSD-0.08) > 1e-6 {
			t.Fatalf("unexpected ByPolicy[1]: %+v", card.ByPolicy[1])
		}

		// Namespace-filtered scorecard.
		nsCard, err := st.GetShadowScorecard(ctx, since7d, []string{"team-a"})
		if err != nil {
			t.Fatalf("GetShadowScorecard team-a: %v", err)
		}
		if nsCard.TotalRuns != 1 || nsCard.ShadowRuns != 1 || nsCard.ProposedActions != 1 || len(nsCard.ByPolicy) != 1 {
			t.Fatalf("unexpected namespace scorecard: %+v", nsCard)
		}
	})

	t.Run("LearningSignalsAndProposals", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		// Validation errors.
		if _, err := st.RecordLearningSignal(ctx, nil); err == nil {
			t.Fatalf("expected error for nil signal")
		}
		if _, err := st.RecordLearningSignal(ctx, &LearningSignal{RepoNamespace: "faber", RepoName: "home-ops", Source: LearningSignalSourcePRReview}); err == nil {
			t.Fatalf("expected error for empty fingerprint")
		}
		if err := st.CreateLearningProposal(ctx, nil); err == nil {
			t.Fatalf("expected error for nil proposal")
		}
		if err := st.MarkSignalsConsumed(ctx, []string{"sig-1"}, ""); err == nil {
			t.Fatalf("expected error for empty proposal id")
		}
		if err := st.MarkSignalsConsumed(ctx, nil, "prop-1"); err != nil {
			t.Fatalf("MarkSignalsConsumed empty slice should be no-op: %v", err)
		}

		// LastLearningProposalTime returns nil when no proposals exist.
		lastBefore, err := st.LastLearningProposalTime(ctx, "faber", "home-ops")
		if err != nil {
			t.Fatalf("LastLearningProposalTime empty: %v", err)
		}
		if lastBefore != nil {
			t.Fatalf("expected nil LastLearningProposalTime when empty, got %v", lastBefore)
		}

		t0 := time.Date(2026, 11, 30, 12, 0, 0, 123000000, time.UTC)
		signals := []*LearningSignal{
			{
				ID:            "sig-1",
				RepoNamespace: "faber",
				RepoName:      "home-ops",
				PolicyName:    "ops-hygiene",
				RunID:         "run-1",
				Source:        LearningSignalSourcePRReview,
				PRNumber:      101,
				Actor:         "janpuc",
				Summary:       "Never edit gpu pod resource limits",
				RuleCandidate: "Do not modify CPU or memory limits on GPU workloads.",
				Fingerprint:   "fp-1",
				CreatedAt:     t0,
			},
			{
				ID:            "sig-2",
				RepoNamespace: "faber",
				RepoName:      "home-ops",
				PolicyName:    "ops-hygiene",
				RunID:         "run-2",
				Source:        LearningSignalSourcePRClosed,
				PRNumber:      102,
				Actor:         "janpuc",
				Summary:       "Closed unmerged because flux kustomization handles it",
				RuleCandidate: "Leave Flux-managed annotations untouched.",
				Fingerprint:   "fp-2",
				CreatedAt:     t0.Add(1 * time.Minute),
			},
			{
				// Empty ID should be auto-populated.
				RepoNamespace: "faber",
				RepoName:      "home-ops",
				PolicyName:    "db-healer",
				RunID:         "run-3",
				Source:        LearningSignalSourcePRHumanEdit,
				PRNumber:      103,
				Actor:         "janpuc",
				Summary:       "Human pinned chart digest before merge",
				RuleCandidate: "Always preserve pinned image digests.",
				Fingerprint:   "fp-3",
				CreatedAt:     t0.Add(2 * time.Minute),
			},
			{
				ID:            "sig-4",
				RepoNamespace: "faber",
				RepoName:      "home-ops",
				PolicyName:    "db-healer",
				RunID:         "run-4",
				Source:        LearningSignalSourceHITLRejection,
				Actor:         "janpuc",
				Summary:       "Rejected restart during backup window",
				RuleCandidate: "Avoid restarting Postgres during 02:00-03:00 UTC backup window.",
				Fingerprint:   "fp-4",
				CreatedAt:     t0.Add(3 * time.Minute),
			},
			{
				ID:            "sig-5",
				RepoNamespace: "team-a",
				RepoName:      "platform-gitops",
				PolicyName:    "cert-watch",
				RunID:         "run-5",
				Source:        LearningSignalSourceSuggestedRule,
				Summary:       "Use staging issuer for preview namespaces",
				RuleCandidate: "Use letsencrypt-staging for preview-* namespaces.",
				Fingerprint:   "fp-5",
				CreatedAt:     t0.Add(4 * time.Minute),
			},
		}

		for _, s := range signals {
			created, recErr := st.RecordLearningSignal(ctx, s)
			if recErr != nil {
				t.Fatalf("RecordLearningSignal(%s): %v", s.Fingerprint, recErr)
			}
			if !created {
				t.Fatalf("RecordLearningSignal(%s) created = false, want true", s.Fingerprint)
			}
			if s.ID == "" {
				t.Fatalf("expected non-empty ID after RecordLearningSignal(%s)", s.Fingerprint)
			}
		}

		// Duplicate fingerprint is idempotent and returns (false, nil).
		dup := &LearningSignal{
			RepoNamespace: "faber",
			RepoName:      "home-ops",
			Source:        LearningSignalSourcePRReview,
			Summary:       "Should not overwrite",
			Fingerprint:   "fp-1",
		}
		createdDup, err := st.RecordLearningSignal(ctx, dup)
		if err != nil {
			t.Fatalf("RecordLearningSignal duplicate: %v", err)
		}
		if createdDup {
			t.Fatalf("expected created=false for duplicate fingerprint")
		}

		// List signals for faber/home-ops ordered newest first.
		homeOpsSignals, err := st.ListLearningSignals(ctx, LearningSignalFilter{
			RepoNamespace:  "faber",
			RepoName:       "home-ops",
			UnconsumedOnly: true,
		})
		if err != nil {
			t.Fatalf("ListLearningSignals home-ops: %v", err)
		}
		if len(homeOpsSignals) != 4 {
			t.Fatalf("home-ops signals len = %d, want 4", len(homeOpsSignals))
		}
		if homeOpsSignals[0].ID != "sig-4" || homeOpsSignals[3].ID != "sig-1" {
			t.Fatalf("unexpected signal order: first=%s last=%s", homeOpsSignals[0].ID, homeOpsSignals[3].ID)
		}
		if homeOpsSignals[3].Summary != "Never edit gpu pod resource limits" {
			t.Fatalf("duplicate fingerprint overwrote summary: %q", homeOpsSignals[3].Summary)
		}

		// Limit filtering.
		limitedSignals, err := st.ListLearningSignals(ctx, LearningSignalFilter{
			RepoNamespace: "faber",
			RepoName:      "home-ops",
			Limit:         2,
		})
		if err != nil {
			t.Fatalf("ListLearningSignals limit: %v", err)
		}
		if len(limitedSignals) != 2 || limitedSignals[0].ID != "sig-4" {
			t.Fatalf("unexpected limited signals: %+v", limitedSignals)
		}

		// Create first proposal (empty status defaults to pending).
		p1Time := t0.Add(10 * time.Minute)
		p1 := &LearningProposal{
			ID:            "prop-1",
			RepoNamespace: "faber",
			RepoName:      "home-ops",
			RulesFile:     ".faber/rules.md",
			RulesMarkdown: "# Rules\n- Do not modify GPU pod limits.\n",
			SignalIDs:     []string{"sig-1", "sig-2"},
			CreatedAt:     p1Time,
		}
		if err := st.CreateLearningProposal(ctx, p1); err != nil {
			t.Fatalf("CreateLearningProposal p1: %v", err)
		}
		if p1.Status != LearningProposalStatusPending {
			t.Fatalf("default proposal status = %q, want %q", p1.Status, LearningProposalStatusPending)
		}

		// Mark sig-1 and sig-2 consumed by prop-1.
		if err := st.MarkSignalsConsumed(ctx, []string{"sig-1", "sig-2"}, p1.ID); err != nil {
			t.Fatalf("MarkSignalsConsumed: %v", err)
		}
		// Calling again with a different proposal ID must not overwrite already-consumed signals.
		if err := st.MarkSignalsConsumed(ctx, []string{"sig-1"}, "prop-other"); err != nil {
			t.Fatalf("MarkSignalsConsumed second proposal: %v", err)
		}

		unconsumed, err := st.ListLearningSignals(ctx, LearningSignalFilter{
			RepoNamespace:  "faber",
			RepoName:       "home-ops",
			UnconsumedOnly: true,
		})
		if err != nil {
			t.Fatalf("ListLearningSignals unconsumed: %v", err)
		}
		if len(unconsumed) != 2 {
			t.Fatalf("unconsumed len = %d, want 2", len(unconsumed))
		}

		allHomeOps, err := st.ListLearningSignals(ctx, LearningSignalFilter{
			RepoNamespace: "faber",
			RepoName:      "home-ops",
		})
		if err != nil {
			t.Fatalf("ListLearningSignals all: %v", err)
		}
		if len(allHomeOps) != 4 {
			t.Fatalf("allHomeOps len = %d, want 4", len(allHomeOps))
		}
		if allHomeOps[3].ConsumedByProposalID != "prop-1" {
			t.Fatalf("sig-1 ConsumedByProposalID = %q, want prop-1", allHomeOps[3].ConsumedByProposalID)
		}

		// Create second proposal for same repo and one for another repo.
		p2Time := t0.Add(20 * time.Minute)
		p2 := &LearningProposal{
			RepoNamespace: "faber",
			RepoName:      "home-ops",
			RulesFile:     ".faber/rules.md",
			RulesMarkdown: "# Rules\n- Updated.\n",
			SignalIDs:     []string{"sig-4"},
			Status:        LearningProposalStatusSuperseded,
			PRNumber:      202,
			PRURL:         "https://github.com/faberops/home-ops/pull/202",
			CreatedAt:     p2Time,
		}
		if err := st.CreateLearningProposal(ctx, p2); err != nil {
			t.Fatalf("CreateLearningProposal p2: %v", err)
		}
		if p2.ID == "" {
			t.Fatalf("expected auto-generated proposal ID for p2")
		}

		pOther := &LearningProposal{
			ID:            "prop-team-a",
			RepoNamespace: "team-a",
			RepoName:      "platform-gitops",
			RulesFile:     ".faber/rules.md",
			RulesMarkdown: "# Team A Rules\n",
			Status:        LearningProposalStatusRejected,
			CreatedAt:     t0.Add(30 * time.Minute),
		}
		if err := st.CreateLearningProposal(ctx, pOther); err != nil {
			t.Fatalf("CreateLearningProposal pOther: %v", err)
		}

		// ListLearningProposals with filters.
		homeOpsProposals, err := st.ListLearningProposals(ctx, LearningProposalFilter{
			RepoNamespace: "faber",
			RepoName:      "home-ops",
		})
		if err != nil {
			t.Fatalf("ListLearningProposals home-ops: %v", err)
		}
		if len(homeOpsProposals) != 2 {
			t.Fatalf("homeOpsProposals len = %d, want 2", len(homeOpsProposals))
		}
		if homeOpsProposals[0].ID != p2.ID || homeOpsProposals[1].ID != p1.ID {
			t.Fatalf("unexpected proposal order: %+v", homeOpsProposals)
		}
		gotP1 := homeOpsProposals[1]
		if gotP1.Status != LearningProposalStatusPending {
			t.Fatalf("unexpected p1: %+v", gotP1)
		}
		if len(gotP1.SignalIDs) != 2 || gotP1.SignalIDs[0] != "sig-1" || gotP1.SignalIDs[1] != "sig-2" {
			t.Fatalf("unexpected p1 SignalIDs: %+v", gotP1.SignalIDs)
		}

		supersededOnly, err := st.ListLearningProposals(ctx, LearningProposalFilter{
			Status: LearningProposalStatusSuperseded,
		})
		if err != nil {
			t.Fatalf("ListLearningProposals superseded: %v", err)
		}
		if len(supersededOnly) != 1 || supersededOnly[0].ID != p2.ID || supersededOnly[0].PRNumber != 202 {
			t.Fatalf("unexpected supersededOnly proposals: %+v", supersededOnly)
		}

		limitedProposals, err := st.ListLearningProposals(ctx, LearningProposalFilter{
			RepoNamespace: "faber",
			RepoName:      "home-ops",
			Limit:         1,
		})
		if err != nil {
			t.Fatalf("ListLearningProposals limit: %v", err)
		}
		if len(limitedProposals) != 1 || limitedProposals[0].ID != p2.ID {
			t.Fatalf("unexpected limitedProposals: %+v", limitedProposals)
		}

		// LastLearningProposalTime returns newest proposal per repository.
		lastHomeOps, err := st.LastLearningProposalTime(ctx, "faber", "home-ops")
		if err != nil {
			t.Fatalf("LastLearningProposalTime home-ops: %v", err)
		}
		if lastHomeOps == nil || !lastHomeOps.Equal(p2Time) {
			t.Fatalf("LastLearningProposalTime home-ops = %v, want %v", lastHomeOps, p2Time)
		}
		lastTeamA, err := st.LastLearningProposalTime(ctx, "team-a", "platform-gitops")
		if err != nil {
			t.Fatalf("LastLearningProposalTime team-a: %v", err)
		}
		if lastTeamA == nil || !lastTeamA.Equal(pOther.CreatedAt) {
			t.Fatalf("LastLearningProposalTime team-a = %v, want %v", lastTeamA, pOther.CreatedAt)
		}
	})

	t.Run("MultiApprovalCheckpointVotes", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		base := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
		createWaitingRun := func(id string) {
			t.Helper()
			if err := st.CreateRun(ctx, &Run{
				ID:         id,
				Namespace:  "faber",
				Name:       id,
				PolicyName: "prod-rollout",
				RepoName:   "home-ops",
				Phase:      "WaitingApproval",
				Tier:       1,
				StartedAt:  base,
			}); err != nil {
				t.Fatalf("CreateRun(%s): %v", id, err)
			}
		}

		createWaitingRun("vote-run-1")
		createWaitingRun("vote-run-race")

		if err := st.SaveCheckpoint(ctx, &RunCheckpoint{
			RunID:             "vote-run-1",
			PolicyNamespace:   "faber",
			PolicyName:        "prod-rollout",
			RepoName:          "home-ops",
			CheckpointBlob:    []byte(`{"step":"ready"}`),
			RequiredApprovals: 2,
			ExpiresAt:         base.Add(6 * time.Hour),
			CreatedAt:         base,
		}); err != nil {
			t.Fatalf("SaveCheckpoint vote-run-1: %v", err)
		}

		// Missing run returns ErrNotFound.
		if _, _, err := st.RecordApprovalVote(ctx, "missing-run", ApprovalVote{Actor: "alice", DecidedAt: base}, 2); !errors.Is(err, ErrNotFound) {
			t.Fatalf("RecordApprovalVote(missing) err = %v, want ErrNotFound", err)
		}

		// First vote succeeds but does not reach quorum=2.
		t1 := base.Add(1 * time.Minute)
		cp1, completed1, err := st.RecordApprovalVote(ctx, "vote-run-1", ApprovalVote{
			Actor:     "alice@faberops.dev",
			DecidedAt: t1,
			Comment:   "checked diff",
		}, 2)
		if err != nil {
			t.Fatalf("first RecordApprovalVote: %v", err)
		}
		if completed1 {
			t.Fatalf("expected completed=false after 1/2 votes")
		}
		if cp1.Decision != ApprovalDecisionPending {
			t.Fatalf("decision after 1/2 votes = %q, want pending", cp1.Decision)
		}
		if cp1.RequiredApprovals != 2 || len(cp1.Approvals) != 1 || cp1.Approvals[0].Actor != "alice@faberops.dev" {
			t.Fatalf("unexpected checkpoint after vote 1: %+v", cp1)
		}

		// JSON compatibility check: RunCheckpoint round-trips cleanly.
		rawJSON, err := json.Marshal(cp1)
		if err != nil {
			t.Fatalf("marshal checkpoint: %v", err)
		}
		var decoded RunCheckpoint
		if err := json.Unmarshal(rawJSON, &decoded); err != nil {
			t.Fatalf("unmarshal checkpoint: %v", err)
		}
		if decoded.RequiredApprovals != 2 || len(decoded.Approvals) != 1 || decoded.Approvals[0].Comment != "checked diff" {
			t.Fatalf("JSON round-trip mismatch: %+v", decoded)
		}

		// Duplicate vote from same actor (case-insensitive) is rejected with ErrAlreadyVoted.
		if _, _, err := st.RecordApprovalVote(ctx, "vote-run-1", ApprovalVote{
			Actor:     "ALICE@faberops.dev",
			DecidedAt: base.Add(2 * time.Minute),
			Comment:   "second attempt",
		}, 2); !errors.Is(err, ErrAlreadyVoted) {
			t.Fatalf("duplicate vote err = %v, want ErrAlreadyVoted", err)
		}

		// Second distinct actor completes quorum and atomically transitions Decision to approved.
		t2 := base.Add(3 * time.Minute)
		cp2, completed2, err := st.RecordApprovalVote(ctx, "vote-run-1", ApprovalVote{
			Actor:     "bob@faberops.dev",
			DecidedAt: t2,
			Comment:   "lgtm",
		}, 2)
		if err != nil {
			t.Fatalf("second RecordApprovalVote: %v", err)
		}
		if !completed2 {
			t.Fatalf("expected completed=true after 2/2 votes")
		}
		if cp2.Decision != ApprovalDecisionApproved || cp2.DecidedBy != "bob@faberops.dev" || cp2.DecidedAt == nil || !cp2.DecidedAt.Equal(t2) {
			t.Fatalf("unexpected approved checkpoint: %+v", cp2)
		}
		if len(cp2.Approvals) != 2 || cp2.Approvals[1].Actor != "bob@faberops.dev" {
			t.Fatalf("unexpected approvals list after quorum: %+v", cp2.Approvals)
		}

		// Any further vote after approval returns ErrConflict.
		if _, _, err := st.RecordApprovalVote(ctx, "vote-run-1", ApprovalVote{
			Actor:     "carol@faberops.dev",
			DecidedAt: base.Add(4 * time.Minute),
		}, 2); !errors.Is(err, ErrConflict) {
			t.Fatalf("vote after approval err = %v, want ErrConflict", err)
		}

		// Concurrent multi-approval CAS test: 8 distinct actors racing for quorum=2.
		if err := st.SaveCheckpoint(ctx, &RunCheckpoint{
			RunID:             "vote-run-race",
			PolicyNamespace:   "faber",
			PolicyName:        "prod-rollout",
			RepoName:          "home-ops",
			CheckpointBlob:    []byte(`{"step":"race"}`),
			RequiredApprovals: 2,
			ExpiresAt:         base.Add(6 * time.Hour),
			CreatedAt:         base,
		}); err != nil {
			t.Fatalf("SaveCheckpoint vote-run-race: %v", err)
		}

		const voters = 8
		var (
			wg             sync.WaitGroup
			mu             sync.Mutex
			partialWins    int
			completedWins  int
			conflictErrors int
		)
		for i := 0; i < voters; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, done, voteErr := st.RecordApprovalVote(ctx, "vote-run-race", ApprovalVote{
					Actor:     fmt.Sprintf("approver-%d@faberops.dev", idx),
					DecidedAt: base.Add(time.Duration(idx+1) * time.Second),
					Comment:   "concurrent vote",
				}, 2)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case voteErr == nil && done:
					completedWins++
				case voteErr == nil && !done:
					partialWins++
				case errors.Is(voteErr, ErrConflict):
					conflictErrors++
				default:
					t.Errorf("unexpected concurrent vote error: %v", voteErr)
				}
			}(i)
		}
		wg.Wait()
		if partialWins != 1 || completedWins != 1 || conflictErrors != voters-2 {
			t.Fatalf("concurrent 2-of-%d votes: partial=%d completed=%d conflicts=%d, want 1/1/%d",
				voters, partialWins, completedWins, conflictErrors, voters-2)
		}
		finalRace, err := st.GetCheckpoint(ctx, "vote-run-race")
		if err != nil {
			t.Fatalf("GetCheckpoint vote-run-race: %v", err)
		}
		if finalRace.Decision != ApprovalDecisionApproved || len(finalRace.Approvals) != 2 {
			t.Fatalf("unexpected final race checkpoint: decision=%s votes=%d", finalRace.Decision, len(finalRace.Approvals))
		}
	})

	t.Run("FleetStore", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)

		t0 := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)

		// Empty lists return non-nil empty slices.
		emptyClusters, err := st.ListFleetClusters(ctx)
		if err != nil || len(emptyClusters) != 0 {
			t.Fatalf("ListFleetClusters empty = (%v, %v), want empty", emptyClusters, err)
		}
		emptyRuns, err := st.ListFleetRuns(ctx, FleetRunFilter{})
		if err != nil || len(emptyRuns) != 0 {
			t.Fatalf("ListFleetRuns empty = (%v, %v), want empty", emptyRuns, err)
		}

		// Upsert two clusters and update the first while preserving CreatedAt.
		if err := st.UpsertFleetCluster(ctx, &FleetCluster{
			ClusterID:       "eu-west-prod",
			DisplayName:     "EU West Prod",
			Region:          "eu-west-1",
			Version:         "v1.6.0",
			Status:          FleetClusterStatusOnline,
			SummaryJSON:     `{"activeRuns":1}`,
			LastHeartbeatAt: t0,
			CreatedAt:       t0,
			UpdatedAt:       t0,
		}); err != nil {
			t.Fatalf("UpsertFleetCluster eu-west-prod: %v", err)
		}
		if err := st.UpsertFleetCluster(ctx, &FleetCluster{
			ClusterID:       "us-east-edge",
			DisplayName:     "US East Edge",
			Region:          "us-east-1",
			Version:         "v1.6.0",
			Status:          FleetClusterStatusOnline,
			SummaryJSON:     `{"activeRuns":0}`,
			LastHeartbeatAt: t0.Add(30 * time.Second),
			CreatedAt:       t0.Add(30 * time.Second),
			UpdatedAt:       t0.Add(30 * time.Second),
		}); err != nil {
			t.Fatalf("UpsertFleetCluster us-east-edge: %v", err)
		}
		// Heartbeat update preserves CreatedAt and metadata when omitted.
		if err := st.UpsertFleetCluster(ctx, &FleetCluster{
			ClusterID:       "eu-west-prod",
			Status:          FleetClusterStatusOnline,
			SummaryJSON:     `{"activeRuns":2,"pendingApprovals":1}`,
			LastHeartbeatAt: t0.Add(2 * time.Minute),
			CreatedAt:       t0.Add(2 * time.Minute),
			UpdatedAt:       t0.Add(2 * time.Minute),
		}); err != nil {
			t.Fatalf("UpsertFleetCluster update: %v", err)
		}

		clusters, err := st.ListFleetClusters(ctx)
		if err != nil {
			t.Fatalf("ListFleetClusters: %v", err)
		}
		if len(clusters) != 2 || clusters[0].ClusterID != "eu-west-prod" || clusters[1].ClusterID != "us-east-edge" {
			t.Fatalf("unexpected clusters: %+v", clusters)
		}
		if clusters[0].DisplayName != "EU West Prod" || clusters[0].Region != "eu-west-1" || !clusters[0].CreatedAt.Equal(t0) || !clusters[0].LastHeartbeatAt.Equal(t0.Add(2*time.Minute)) {
			t.Fatalf("unexpected updated cluster metadata: %+v", clusters[0])
		}

		// Upsert run summaries across clusters and verify mismatch protection.
		if err := st.UpsertFleetRunSummaries(ctx, "eu-west-prod", []FleetRunSummary{
			{ClusterID: "us-east-edge", RunID: "bad-run"},
		}); err == nil {
			t.Fatalf("expected error on mismatched cluster_id in UpsertFleetRunSummaries")
		}

		if err := st.UpsertFleetRunSummaries(ctx, "eu-west-prod", []FleetRunSummary{
			{
				RunID:         "run-eu-1",
				Namespace:     "payments",
				PolicyName:    "db-healer",
				Phase:         "WaitingApproval",
				Tier:          1,
				CostUSD:       0.025,
				ApprovalState: "pending",
				SummaryJSON:   `{"diffLines":12}`,
				StartedAt:     t0,
				UpdatedAt:     t0.Add(1 * time.Minute),
			},
			{
				RunID:      "run-eu-2",
				Namespace:  "payments",
				PolicyName: "ops-hygiene",
				Phase:      "Succeeded",
				Tier:       0,
				CostUSD:    0.004,
				PRURL:      "https://github.com/faberops/home-ops/pull/77",
				StartedAt:  t0.Add(5 * time.Minute),
				UpdatedAt:  t0.Add(6 * time.Minute),
			},
		}); err != nil {
			t.Fatalf("UpsertFleetRunSummaries eu-west-prod: %v", err)
		}
		if err := st.UpsertFleetRunSummaries(ctx, "us-east-edge", []FleetRunSummary{
			{
				RunID:         "run-us-1",
				Namespace:     "edge",
				PolicyName:    "cert-watch",
				Phase:         "WaitingApproval",
				Tier:          1,
				CostUSD:       0.011,
				ApprovalState: "pending",
				StartedAt:     t0.Add(3 * time.Minute),
				UpdatedAt:     t0.Add(4 * time.Minute),
			},
		}); err != nil {
			t.Fatalf("UpsertFleetRunSummaries us-east-edge: %v", err)
		}

		// Update run-eu-1 approval state via upsert.
		if err := st.UpsertFleetRunSummaries(ctx, "eu-west-prod", []FleetRunSummary{
			{
				RunID:         "run-eu-1",
				Namespace:     "payments",
				PolicyName:    "db-healer",
				Phase:         "Succeeded",
				Tier:          1,
				CostUSD:       0.025,
				PRURL:         "https://github.com/faberops/home-ops/pull/78",
				ApprovalState: "approved",
				StartedAt:     t0,
				UpdatedAt:     t0.Add(7 * time.Minute),
			},
		}); err != nil {
			t.Fatalf("UpsertFleetRunSummaries update run-eu-1: %v", err)
		}

		allRuns, err := st.ListFleetRuns(ctx, FleetRunFilter{})
		if err != nil {
			t.Fatalf("ListFleetRuns all: %v", err)
		}
		if len(allRuns) != 3 || allRuns[0].RunID != "run-eu-2" || allRuns[1].RunID != "run-us-1" || allRuns[2].RunID != "run-eu-1" {
			t.Fatalf("unexpected fleet runs order: %+v", allRuns)
		}
		if allRuns[2].ApprovalState != "approved" || allRuns[2].PRURL != "https://github.com/faberops/home-ops/pull/78" {
			t.Fatalf("unexpected updated run-eu-1: %+v", allRuns[2])
		}

		pendingRuns, err := st.ListFleetRuns(ctx, FleetRunFilter{ApprovalState: "pending"})
		if err != nil {
			t.Fatalf("ListFleetRuns pending: %v", err)
		}
		if len(pendingRuns) != 1 || pendingRuns[0].RunID != "run-us-1" || pendingRuns[0].ClusterID != "us-east-edge" {
			t.Fatalf("unexpected pending fleet runs: %+v", pendingRuns)
		}

		limitedEU, err := st.ListFleetRuns(ctx, FleetRunFilter{ClusterID: "eu-west-prod", Phase: "Succeeded", Limit: 1})
		if err != nil {
			t.Fatalf("ListFleetRuns filtered+limit: %v", err)
		}
		if len(limitedEU) != 1 || limitedEU[0].RunID != "run-eu-2" {
			t.Fatalf("unexpected filtered+limit EU runs: %+v", limitedEU)
		}

		// Enqueue commands and verify FIFO ordering, cluster isolation and atomic Ack.
		cmd1 := &FleetCommand{
			ID:         "cmd-1",
			ClusterID:  "us-east-edge",
			RunID:      "run-us-1",
			Action:     FleetCommandActionApprove,
			Actor:      "jan@faberops.dev",
			GroupsJSON: `["platform-admins"]`,
			Comment:    "approved from hub",
			CreatedAt:  t0.Add(10 * time.Minute),
		}
		cmd2 := &FleetCommand{
			ClusterID: "us-east-edge",
			Action:    FleetCommandActionPause,
			Actor:     "jan@faberops.dev",
			Reason:    "upgrade window",
			CreatedAt: t0.Add(11 * time.Minute),
		}
		cmdOther := &FleetCommand{
			ID:        "cmd-eu",
			ClusterID: "eu-west-prod",
			Action:    FleetCommandActionResume,
			Actor:     "jan@faberops.dev",
			CreatedAt: t0.Add(12 * time.Minute),
		}
		for _, c := range []*FleetCommand{cmd1, cmd2, cmdOther} {
			if err := st.EnqueueFleetCommand(ctx, c); err != nil {
				t.Fatalf("EnqueueFleetCommand(%s): %v", c.Action, err)
			}
			if c.ID == "" {
				t.Fatalf("expected non-empty command ID after EnqueueFleetCommand")
			}
		}

		pendingUS, err := st.ListPendingFleetCommands(ctx, "us-east-edge", 10)
		if err != nil {
			t.Fatalf("ListPendingFleetCommands: %v", err)
		}
		if len(pendingUS) != 2 || pendingUS[0].ID != "cmd-1" || pendingUS[1].ID != cmd2.ID {
			t.Fatalf("unexpected pending US commands FIFO: %+v", pendingUS)
		}

		// Cross-cluster ack attempt MUST fail with ErrNotFound.
		if err := st.AckFleetCommand(ctx, "cmd-1", "eu-west-prod", FleetCommandStatusAcked, "hijack"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cross-cluster AckFleetCommand err = %v, want ErrNotFound", err)
		}

		// Legitimate ack succeeds; duplicate ack fails with ErrConflict.
		if err := st.AckFleetCommand(ctx, "cmd-1", "us-east-edge", FleetCommandStatusAcked, "approved run-us-1"); err != nil {
			t.Fatalf("AckFleetCommand cmd-1: %v", err)
		}
		if err := st.AckFleetCommand(ctx, "cmd-1", "us-east-edge", FleetCommandStatusAcked, "dup"); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate AckFleetCommand err = %v, want ErrConflict", err)
		}

		// Failed ack on cmd2 also transitions out of pending.
		if err := st.AckFleetCommand(ctx, cmd2.ID, "us-east-edge", FleetCommandStatusFailed, "already paused"); err != nil {
			t.Fatalf("AckFleetCommand cmd2 failed: %v", err)
		}

		remainingUS, err := st.ListPendingFleetCommands(ctx, "us-east-edge", 10)
		if err != nil {
			t.Fatalf("ListPendingFleetCommands after ack: %v", err)
		}
		if len(remainingUS) != 0 {
			t.Fatalf("expected 0 remaining US commands, got %+v", remainingUS)
		}
		remainingEU, err := st.ListPendingFleetCommands(ctx, "eu-west-prod", 10)
		if err != nil {
			t.Fatalf("ListPendingFleetCommands EU: %v", err)
		}
		if len(remainingEU) != 1 || remainingEU[0].ID != "cmd-eu" {
			t.Fatalf("expected cmd-eu untouched, got %+v", remainingEU)
		}
	})
}

func TestPostgresIdempotentMigrationsAndZstdStorage(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(testPostgresDSNEnv))
	if baseDSN == "" {
		t.Skipf("skipping PostgreSQL test: %s is unset", testPostgresDSNEnv)
	}

	ctx := context.Background()
	dsn, _ := newIsolatedPostgresSchema(t, baseDSN)

	st1, err := OpenPostgres(ctx, PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("first OpenPostgres: %v", err)
	}

	if err := st1.CreateRun(ctx, &Run{
		ID:         "pg-zstd-run",
		Namespace:  "faber",
		Name:       "pg-zstd-run",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "WaitingApproval",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	rawDiff := bytes.Repeat([]byte("+memory: 512Mi\n-memory: 256Mi\n"), 400)
	art := &Artifact{
		ID:          "pg-zstd-art",
		RunID:       "pg-zstd-run",
		Kind:        ArtifactKindGitDiff,
		ContentType: "text/x-diff",
		Body:        rawDiff,
	}
	if err := st1.PutArtifact(ctx, art); err != nil {
		t.Fatalf("PutArtifact: %v", err)
	}
	if err := st1.SaveCheckpoint(ctx, &Checkpoint{
		RunID:           "pg-zstd-run",
		PolicyNamespace: "faber",
		PolicyName:      "ops-hygiene",
		RepoName:        "home-ops",
		CheckpointBlob:  rawDiff,
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	var artLen, cpLen int
	if err := st1.pool.QueryRow(ctx, `SELECT octet_length(body) FROM artifacts WHERE id = $1`, art.ID).Scan(&artLen); err != nil {
		t.Fatalf("query artifact bytea length: %v", err)
	}
	if artLen >= len(rawDiff)/4 {
		t.Fatalf("expected zstd-compressed artifact bytea < %d, got %d", len(rawDiff)/4, artLen)
	}
	if err := st1.pool.QueryRow(ctx, `SELECT octet_length(checkpoint_blob) FROM run_checkpoints WHERE run_id = $1`, "pg-zstd-run").Scan(&cpLen); err != nil {
		t.Fatalf("query checkpoint bytea length: %v", err)
	}
	if cpLen >= len(rawDiff)/4 {
		t.Fatalf("expected zstd-compressed checkpoint bytea < %d, got %d", len(rawDiff)/4, cpLen)
	}

	if err := st1.Close(); err != nil {
		t.Fatalf("close st1: %v", err)
	}

	// Reopening the same schema must skip already-applied migrations cleanly.
	st2, err := OpenPostgres(ctx, PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("reopen OpenPostgres: %v", err)
	}
	defer func() {
		if err := st2.Close(); err != nil {
			t.Errorf("close st2: %v", err)
		}
	}()

	gotArt, err := st2.GetArtifact(ctx, art.ID)
	if err != nil {
		t.Fatalf("GetArtifact after reopen: %v", err)
	}
	if !bytes.Equal(gotArt.Body, rawDiff) {
		t.Fatalf("artifact body mismatch after reopen")
	}
	gotCP, err := st2.GetCheckpoint(ctx, "pg-zstd-run")
	if err != nil {
		t.Fatalf("GetCheckpoint after reopen: %v", err)
	}
	if !bytes.Equal(gotCP.CheckpointBlob, rawDiff) {
		t.Fatalf("checkpoint blob mismatch after reopen")
	}
}

func TestPostgresCrossReplicaListenNotify(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(testPostgresDSNEnv))
	if baseDSN == "" {
		t.Skipf("skipping PostgreSQL LISTEN/NOTIFY test: %s is unset", testPostgresDSNEnv)
	}

	ctx := context.Background()
	dsn, _ := newIsolatedPostgresSchema(t, baseDSN)

	replicaA, err := OpenPostgres(ctx, PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("OpenPostgres replicaA: %v", err)
	}
	t.Cleanup(func() {
		if err := replicaA.Close(); err != nil {
			t.Errorf("close replicaA: %v", err)
		}
	})

	replicaB, err := OpenPostgres(ctx, PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("OpenPostgres replicaB: %v", err)
	}
	t.Cleanup(func() {
		if err := replicaB.Close(); err != nil {
			t.Errorf("close replicaB: %v", err)
		}
	})

	runID := "ha-run-" + uuid.NewString()[:8]
	if err := replicaA.CreateRun(ctx, &Run{
		ID:         runID,
		Namespace:  "faber",
		Name:       runID,
		PolicyName: "ha-policy",
		RepoName:   "home-ops",
		Phase:      "Running",
	}); err != nil {
		t.Fatalf("CreateRun on replicaA: %v", err)
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	filter := EventFilter{RunID: runID, Namespaces: []string{"faber"}}
	chA, unsubA := replicaA.Subscribe(subCtx, filter)
	defer unsubA()
	chB, unsubB := replicaB.Subscribe(subCtx, filter)
	defer unsubB()

	// 1. Standard compact JSON NOTIFY payload fans out from replica A to replica B.
	published, err := replicaA.Publish(ctx, RunEvent{
		RunID:       runID,
		PolicyName:  "ha-policy",
		Type:        "run.started",
		PayloadJSON: `{"replica":"A","phase":"Running"}`,
	})
	if err != nil {
		t.Fatalf("replicaA.Publish: %v", err)
	}

	select {
	case gotB := <-chB:
		if gotB.ID != published.ID || gotB.RunID != runID || gotB.Type != "run.started" || gotB.PayloadJSON != published.PayloadJSON {
			t.Fatalf("replicaB received %+v, want %+v", gotB, published)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for cross-replica LISTEN/NOTIFY event on replicaB")
	}

	// replicaA receives the event locally once, with no duplicate echo from NOTIFY.
	select {
	case gotA := <-chA:
		if gotA.ID != published.ID {
			t.Fatalf("replicaA received ID %d, want %d", gotA.ID, published.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for local event on replicaA")
	}
	select {
	case dup := <-chA:
		t.Fatalf("replicaA received duplicate event: %+v", dup)
	case <-time.After(150 * time.Millisecond):
	}

	// 2. Large payload (> 8000 bytes) uses the ID-only pg_notify fallback and
	// still delivers the full event payload to replica B.
	largePayload := fmt.Sprintf(`{"blob":"%s"}`, strings.Repeat("x", 9000))
	largeEvent, err := replicaA.Publish(ctx, RunEvent{
		RunID:       runID,
		PolicyName:  "ha-policy",
		Type:        "step.large",
		PayloadJSON: largePayload,
	})
	if err != nil {
		t.Fatalf("replicaA.Publish large: %v", err)
	}

	select {
	case gotB := <-chB:
		if gotB.ID != largeEvent.ID || gotB.PayloadJSON != largePayload {
			t.Fatalf("replicaB large event mismatch: id=%d len=%d want id=%d len=%d", gotB.ID, len(gotB.PayloadJSON), largeEvent.ID, len(largePayload))
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for large cross-replica event on replicaB")
	}
	<-chA

	// 3. Listener auto-reconnect: terminate all active LISTEN backends, then verify
	// replica B automatically reconnects and receives subsequent events.
	if _, err := replicaA.pool.Exec(ctx, `
SELECT pg_terminate_backend(pid)
FROM pg_stat_activity
WHERE pid <> pg_backend_pid()
  AND datname = current_database()
  AND query LIKE 'LISTEN %'`); err != nil {
		t.Fatalf("terminate listener backends: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var recovered bool
	for time.Now().Before(deadline) {
		ev, pubErr := replicaA.Publish(ctx, RunEvent{
			RunID:       runID,
			PolicyName:  "ha-policy",
			Type:        "run.reconnected",
			PayloadJSON: `{"after":"reconnect"}`,
		})
		if pubErr != nil {
			t.Fatalf("Publish after listener drop: %v", pubErr)
		}
		<-chA

		select {
		case gotB := <-chB:
			if gotB.ID == ev.ID && gotB.Type == "run.reconnected" {
				recovered = true
			}
		case <-time.After(300 * time.Millisecond):
		}
		if recovered {
			break
		}
	}
	if !recovered {
		t.Fatalf("replicaB listener did not recover after backend connection drop")
	}
}

func TestOpenFactoryAndRedactDSN(t *testing.T) {
	ctx := context.Background()

	// Default driver is sqlite.
	st, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "factory.db")})
	if err != nil {
		t.Fatalf("Open default sqlite: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close default sqlite: %v", err)
	}

	// Unsupported driver fails clearly.
	if _, err := Open(ctx, Config{Driver: "mysql"}); err == nil {
		t.Fatalf("expected error for unsupported driver")
	}

	// Postgres without DSN fails clearly.
	if _, err := Open(ctx, Config{Driver: DriverPostgres}); err == nil {
		t.Fatalf("expected error for postgres without DSN")
	}

	cases := []struct {
		name      string
		in        string
		wantSub   string
		forbidSub string
	}{
		{
			name:      "url with password",
			in:        "postgres://faber:s3cr3t-pass@db.internal:5432/faber?sslmode=require",
			wantSub:   "postgres://faber:REDACTED@db.internal:5432/faber?sslmode=require",
			forbidSub: "s3cr3t-pass",
		},
		{
			name:      "url with password query param",
			in:        "postgresql://faber@db.internal:5432/faber?password=topsecret&sslmode=disable",
			wantSub:   "password=REDACTED",
			forbidSub: "topsecret",
		},
		{
			name:    "url without password",
			in:      "postgres://faber@db.internal:5432/faber?sslmode=disable",
			wantSub: "postgres://faber@db.internal:5432/faber?sslmode=disable",
		},
		{
			name:      "keyword value unquoted password",
			in:        "host=127.0.0.1 port=5432 user=faber password=supersecret dbname=faber sslmode=disable",
			wantSub:   "password=REDACTED",
			forbidSub: "supersecret",
		},
		{
			name:      "keyword value quoted password with spaces",
			in:        "host=127.0.0.1 user=faber password='my secret pass' dbname=faber",
			wantSub:   "password=REDACTED",
			forbidSub: "my secret pass",
		},
		{
			name:    "empty",
			in:      "",
			wantSub: "",
		},
		{
			name:      "malformed fails closed",
			in:        "not a valid dsn with secret123",
			wantSub:   "<redacted>",
			forbidSub: "secret123",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactDSN(tc.in)
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Errorf("RedactDSN(%q) = %q, want substring %q", tc.in, got, tc.wantSub)
			}
			if tc.wantSub == "" && got != "" {
				t.Errorf("RedactDSN(%q) = %q, want empty", tc.in, got)
			}
			if tc.forbidSub != "" && strings.Contains(got, tc.forbidSub) {
				t.Errorf("RedactDSN leaked secret %q in %q", tc.forbidSub, got)
			}
		})
	}
}

func TestPostgresListExpiredCheckpointsForFinalizationQueryPlan(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(testPostgresDSNEnv))
	if baseDSN == "" {
		t.Skipf("skipping PostgreSQL test: %s is unset", testPostgresDSNEnv)
	}

	ctx := context.Background()
	dsn, _ := newIsolatedPostgresSchema(t, baseDSN)

	st, err := OpenPostgres(ctx, PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close postgres store: %v", err)
		}
	}()

	base := time.Date(2026, 4, 21, 10, 0, 0, 0, time.UTC)
	for i := range 32 {
		runID := fmt.Sprintf("pg-plan-run-%02d", i)
		if err := st.CreateRun(ctx, &Run{
			ID:         runID,
			Namespace:  "faber",
			Name:       runID,
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			Phase:      "WaitingApproval",
		}); err != nil {
			t.Fatalf("CreateRun(%s): %v", runID, err)
		}
		if err := st.SaveCheckpoint(ctx, &Checkpoint{
			RunID:           runID,
			PolicyNamespace: "faber",
			PolicyName:      "ops-hygiene",
			RepoName:        "home-ops",
			Decision:        ApprovalDecisionExpired,
			ExpiresAt:       base.Add(time.Duration(i/2) * time.Minute),
			CheckpointBlob:  []byte(`{}`),
		}); err != nil {
			t.Fatalf("SaveCheckpoint(%s): %v", runID, err)
		}
	}
	if _, err := st.pool.Exec(ctx, `ANALYZE run_checkpoints; ANALYZE runs;`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	explain := func(name, query string, args ...any) string {
		t.Helper()
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("%s begin tx: %v", name, err)
		}
		defer func() {
			if rbErr := rollbackPG(ctx, tx); rbErr != nil {
				t.Errorf("%s rollback tx: %v", name, rbErr)
			}
		}()
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatalf("%s disable seqscan: %v", name, err)
		}
		rows, err := tx.Query(ctx, "EXPLAIN (COSTS OFF) "+rebindPostgresSQL(query), args...)
		if err != nil {
			t.Fatalf("%s EXPLAIN: %v", name, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("%s scan EXPLAIN: %v", name, err)
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s iterate EXPLAIN: %v", name, err)
		}
		plan := strings.Join(lines, "\n")
		t.Logf("%s PostgreSQL EXPLAIN:\n%s", name, plan)
		return plan
	}

	firstPlan := explain("first-page", listExpiredCheckpointsFirstPageSQL, string(ApprovalDecisionExpired), 10)
	if !strings.Contains(firstPlan, "idx_run_checkpoints_decision_expires_run") {
		t.Fatalf("first-page plan did not use idx_run_checkpoints_decision_expires_run:\n%s", firstPlan)
	}
	if strings.Contains(firstPlan, "Sort") {
		t.Fatalf("first-page plan unexpectedly required Sort:\n%s", firstPlan)
	}

	cursorPlan := explain("cursor-page", listExpiredCheckpointsAfterCursorSQL, string(ApprovalDecisionExpired), base.Add(2*time.Minute), "pg-plan-run-04", 10)
	if !strings.Contains(cursorPlan, "idx_run_checkpoints_decision_expires_run") {
		t.Fatalf("cursor-page plan did not use idx_run_checkpoints_decision_expires_run:\n%s", cursorPlan)
	}
	if strings.Contains(cursorPlan, "Sort") {
		t.Fatalf("cursor-page plan unexpectedly required Sort:\n%s", cursorPlan)
	}
}

func newIsolatedPostgresSchema(t *testing.T, baseDSN string) (string, string) {
	t.Helper()
	ctx := context.Background()

	pool, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect admin postgres pool: %v", err)
	}
	t.Cleanup(pool.Close)

	schema := "faber_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(dropCtx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema %s: %v", schema, err)
		}
	})

	return withPostgresSearchPath(t, baseDSN, schema), schema
}

func withPostgresSearchPath(t *testing.T, baseDSN, schema string) string {
	t.Helper()
	trimmed := strings.TrimSpace(baseDSN)
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			t.Fatalf("parse postgres test DSN: %v", err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return trimmed + " search_path=" + schema
}
