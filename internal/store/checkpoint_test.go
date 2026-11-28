package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSQLiteCheckpointRoundTripCASAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, SQLiteOptions{Path: filepath.Join(t.TempDir(), "checkpoints.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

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

	createRun("run-1", "flux-fixer")
	createRun("run-2", "flux-fixer")
	createRun("run-3", "ops-hygiene")

	blob := bytes.Repeat([]byte(`{"diff":"+memory: 512Mi\n","route":"open-pr"}`), 50)
	cp1 := &Checkpoint{
		RunID:           "run-1",
		PolicyNamespace: "faber",
		PolicyName:      "flux-fixer",
		RepoName:        "home-ops",
		CheckpointBlob:  blob,
		Decision:        ApprovalDecisionPending,
		ExpiresAt:       baseTime.Add(24 * time.Hour),
		CreatedAt:       baseTime,
		UpdatedAt:       baseTime,
	}
	if err := st.SaveCheckpoint(ctx, cp1); err != nil {
		t.Fatalf("SaveCheckpoint run-1: %v", err)
	}

	// Verify zstd compression on disk (raw blob is smaller than uncompressed JSON).
	var rawSize int
	if err := st.db.QueryRowContext(ctx, `SELECT length(checkpoint_blob) FROM run_checkpoints WHERE run_id = ?`, "run-1").Scan(&rawSize); err != nil {
		t.Fatalf("query stored blob size: %v", err)
	}
	if rawSize >= len(blob) {
		t.Fatalf("expected zstd-compressed blob < %d bytes, got %d", len(blob), rawSize)
	}

	got, err := st.GetCheckpoint(ctx, "run-1")
	if err != nil {
		t.Fatalf("GetCheckpoint run-1: %v", err)
	}
	if !bytes.Equal(got.CheckpointBlob, blob) {
		t.Fatalf("decompressed checkpoint blob mismatch")
	}
	if got.Decision != ApprovalDecisionPending || got.PolicyName != "flux-fixer" || !got.ExpiresAt.Equal(baseTime.Add(24*time.Hour)) {
		t.Fatalf("unexpected checkpoint metadata: %+v", got)
	}

	// Missing checkpoint returns ErrNotFound.
	if _, err := st.GetCheckpoint(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetCheckpoint(missing) err = %v, want ErrNotFound", err)
	}
	if _, err := st.DecideCheckpoint(ctx, "missing", ApprovalDecisionApproved, "jan", "", baseTime); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DecideCheckpoint(missing) err = %v, want ErrNotFound", err)
	}

	// Save two more checkpoints with distinct expiry timestamps to test ListPendingApprovals & ExpirePendingCheckpoints.
	if err := st.SaveCheckpoint(ctx, &Checkpoint{
		RunID:           "run-2",
		PolicyNamespace: "faber",
		PolicyName:      "flux-fixer",
		RepoName:        "home-ops",
		CheckpointBlob:  []byte(`{"step":2}`),
		ExpiresAt:       baseTime.Add(1 * time.Hour),
		CreatedAt:       baseTime,
	}); err != nil {
		t.Fatalf("SaveCheckpoint run-2: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &Checkpoint{
		RunID:           "run-3",
		PolicyNamespace: "faber",
		PolicyName:      "ops-hygiene",
		RepoName:        "home-ops",
		CheckpointBlob:  []byte(`{"step":3}`),
		ExpiresAt:       baseTime.Add(2 * time.Hour),
		CreatedAt:       baseTime,
	}); err != nil {
		t.Fatalf("SaveCheckpoint run-3: %v", err)
	}

	allPending, err := st.ListPendingApprovals(ctx, "")
	if err != nil {
		t.Fatalf("ListPendingApprovals(all): %v", err)
	}
	if len(allPending) != 3 || allPending[0].RunID != "run-2" || allPending[1].RunID != "run-3" || allPending[2].RunID != "run-1" {
		t.Fatalf("unexpected pending order: %+v", allPending)
	}
	filtered, err := st.ListPendingApprovals(ctx, "flux-fixer")
	if err != nil {
		t.Fatalf("ListPendingApprovals(flux-fixer): %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("filtered pending count = %d, want 2", len(filtered))
	}

	// Concurrent atomic CAS on run-1: exactly one goroutine wins, all others get ErrConflict.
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
			_, decErr := st.DecideCheckpoint(ctx, "run-1", dec, "jan", "lgtm", decidedAt)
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

	decidedCP, err := st.GetCheckpoint(ctx, "run-1")
	if err != nil {
		t.Fatalf("GetCheckpoint after CAS: %v", err)
	}
	if decidedCP.DecidedAt == nil || !decidedCP.DecidedAt.Equal(decidedAt) || decidedCP.DecidedBy != "jan" || decidedCP.Comment != "lgtm" {
		t.Fatalf("unexpected decided checkpoint: %+v", decidedCP)
	}

	// ExpirePendingCheckpoints at +90m expires only run-2 (not run-3 at +2h and not already-decided run-1).
	expired, err := st.ExpirePendingCheckpoints(ctx, baseTime.Add(90*time.Minute))
	if err != nil {
		t.Fatalf("ExpirePendingCheckpoints: %v", err)
	}
	if len(expired) != 1 || expired[0].RunID != "run-2" || expired[0].Decision != ApprovalDecisionExpired {
		t.Fatalf("unexpected expired checkpoints: %+v", expired)
	}

	// Subsequent DecideCheckpoint on expired run-2 must return ErrConflict.
	if _, err := st.DecideCheckpoint(ctx, "run-2", ApprovalDecisionApproved, "jan", "", baseTime.Add(91*time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("DecideCheckpoint on expired checkpoint err = %v, want ErrConflict", err)
	}

	// Only run-3 remains pending.
	remaining, err := st.ListPendingApprovals(ctx, "")
	if err != nil {
		t.Fatalf("ListPendingApprovals remaining: %v", err)
	}
	if len(remaining) != 1 || remaining[0].RunID != "run-3" {
		t.Fatalf("remaining pending = %+v, want [run-3]", remaining)
	}
}
