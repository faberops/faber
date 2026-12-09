package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "faber.db")
	st, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	})
	return st
}

func TestSQLitePragmasAndIdempotentMigrations(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pragmas.db")

	st, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath, BusyTimeout: 6 * time.Second})
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}

	var journalMode string
	if err := st.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var foreignKeys int
	if err := st.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Errorf("foreign_keys = %d, want 1", foreignKeys)
	}

	var busyTimeout int
	if err := st.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if busyTimeout != 6000 {
		t.Errorf("busy_timeout = %d, want 6000", busyTimeout)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("first close failed: %v", err)
	}

	// Reopening the same database must be idempotent across migrations.
	st2, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("reopen OpenSQLite failed: %v", err)
	}
	defer func() {
		if err := st2.Close(); err != nil {
			t.Errorf("second close failed: %v", err)
		}
	}()

	if err := st2.Ping(ctx); err != nil {
		t.Fatalf("Ping after reopen failed: %v", err)
	}
}

func TestRunCRUDAndFiltering(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	t1 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)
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

	// Update r1 to completed with PR metadata and usage.
	r1.Phase = "Succeeded"
	r1.Steps = 5
	r1.InputTokens = 4200
	r1.CachedTokens = 3100
	r1.OutputTokens = 650
	r1.ReasoningTokens = 210
	r1.CostUSD = 0.0145
	r1.RootCause = "Expired silence renplay-backup-size-collapsed"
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

	got, err := st.GetRun(ctx, "run-1")
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.Phase != "Succeeded" || !got.PRVerified || got.PRNumber != 42 || got.CostUSD != 0.0145 {
		t.Fatalf("unexpected GetRun result: %+v", got)
	}
	if got.FinishedAt == nil || !got.FinishedAt.Equal(done1) {
		t.Fatalf("FinishedAt = %v, want %v", got.FinishedAt, done1)
	}

	byNS, err := st.GetRunByNamespacedName(ctx, "faber", "ops-hygiene-001")
	if err != nil || byNS.ID != "run-1" {
		t.Fatalf("GetRunByNamespacedName got (%+v, %v)", byNS, err)
	}

	if _, err := st.GetRun(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	tier1 := 1
	filtered, err := st.ListRuns(ctx, RunFilter{
		PolicyName: "ops-hygiene",
		Phase:      "Succeeded",
		Tier:       &tier1,
		PRState:    "open",
	})
	if err != nil {
		t.Fatalf("ListRuns filtered: %v", err)
	}
	if len(filtered) != 1 || filtered[0].ID != "run-1" {
		t.Fatalf("filtered runs = %+v, want [run-1]", filtered)
	}

	all, err := st.ListRuns(ctx, RunFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListRuns all: %v", err)
	}
	if len(all) != 2 || all[0].ID != "run-2" || all[1].ID != "run-1" {
		t.Fatalf("expected newest-first ordering [run-2, run-1], got %+v", all)
	}
}

func TestListRecentByDedupeKey(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	base := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 5; i++ {
		fin := base.Add(time.Duration(i) * time.Hour)
		run := &Run{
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
		}
		if err := st.CreateRun(ctx, run); err != nil {
			t.Fatalf("CreateRun %d: %v", i, err)
		}
	}

	// Active (unfinished) run with same dedupe key must NOT appear in history.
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
}

func TestStepsAndZstdArtifacts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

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

	// Confirm the stored blob is actually zstd-compressed smaller than raw size.
	var storedLen int
	if err := st.db.QueryRowContext(ctx, `SELECT length(body) FROM artifacts WHERE id = ?`, art.ID).Scan(&storedLen); err != nil {
		t.Fatalf("query stored blob length: %v", err)
	}
	if storedLen >= len(rawBody)/4 {
		t.Fatalf("expected zstd compression of repetitive diff, stored %d vs raw %d", storedLen, len(rawBody))
	}

	loaded, err := st.GetArtifact(ctx, art.ID)
	if err != nil {
		t.Fatalf("GetArtifact: %v", err)
	}
	if !bytes.Equal(loaded.Body, rawBody) {
		t.Fatalf("decompressed artifact body mismatch")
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
	if len(listed) != 2 || listed[0].Seq != 1 || listed[1].Seq != 2 || !listed[1].Truncated || listed[1].RawBlobID != art.ID {
		t.Fatalf("unexpected listed steps: %+v", listed)
	}
}

func TestEventHubPublishSubscribeAndReplay(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	for _, id := range []string{"run-a", "run-b"} {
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

	chA, unsubA := st.Subscribe(subCtx, EventFilter{RunID: "run-a"})
	defer unsubA()

	chAll, unsubAll := st.Subscribe(subCtx, EventFilter{PolicyName: "ops-hygiene"})
	defer unsubAll()

	ev1, err := st.Publish(ctx, RunEvent{
		RunID:       "run-a",
		PolicyName:  "ops-hygiene",
		Type:        "run.started",
		PayloadJSON: `{"phase":"Running"}`,
	})
	if err != nil {
		t.Fatalf("Publish ev1: %v", err)
	}
	ev2, err := st.Publish(ctx, RunEvent{
		RunID:       "run-b",
		PolicyName:  "ops-hygiene",
		Type:        "run.started",
		PayloadJSON: `{"phase":"Running"}`,
	})
	if err != nil {
		t.Fatalf("Publish ev2: %v", err)
	}

	select {
	case got := <-chA:
		if got.ID != ev1.ID || got.RunID != "run-a" {
			t.Fatalf("chA got %+v, want %+v", got, ev1)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for event on chA")
	}

	for _, want := range []int64{ev1.ID, ev2.ID} {
		select {
		case got := <-chAll:
			if got.ID != want {
				t.Fatalf("chAll got ID %d, want %d", got.ID, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for event %d on chAll", want)
		}
	}

	// Verify replay after ev1.ID returns only ev2.
	replayed, err := st.ListEvents(ctx, EventFilter{PolicyName: "ops-hygiene", AfterID: ev1.ID})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(replayed) != 1 || replayed[0].ID != ev2.ID {
		t.Fatalf("replayed = %+v, want [%d]", replayed, ev2.ID)
	}
}

func TestSQLiteStoreConcurrencyRace(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	const workers = 6
	const stepsPerRun = 5

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	eventsCh, unsub := st.Subscribe(subCtx, EventFilter{})
	defer unsub()

	var received int
	var recvMu sync.Mutex
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for range eventsCh {
			recvMu.Lock()
			received++
			recvMu.Unlock()
		}
	}()

	var wg sync.WaitGroup
	errCh := make(chan error, workers*4)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runID := fmt.Sprintf("race-run-%d", idx)
			if err := st.CreateRun(ctx, &Run{
				ID:         runID,
				Namespace:  "faber",
				Name:       runID,
				PolicyName: "ops-hygiene",
				RepoName:   "home-ops",
				DedupeKey:  "race-key",
				Phase:      "Running",
			}); err != nil {
				errCh <- err
				return
			}
			for s := 1; s <= stepsPerRun; s++ {
				if err := st.AppendStep(ctx, &RunStep{
					RunID: runID,
					Seq:   s,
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
					PayloadJSON: fmt.Sprintf(`{"seq":%d}`, s),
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
			if _, err := st.ListRuns(ctx, RunFilter{PolicyName: "ops-hygiene"}); err != nil {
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

	unsub()
	<-drainDone

	events, err := st.ListEvents(ctx, EventFilter{Limit: 100})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != workers*stepsPerRun {
		t.Fatalf("persisted events = %d, want %d", len(events), workers*stepsPerRun)
	}
	recvMu.Lock()
	if received == 0 {
		t.Fatalf("expected live subscriber to receive events")
	}
	recvMu.Unlock()
}

func TestSQLiteV140StateSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")

	st, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite initial: %v", err)
	}
	t0 := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	if err := st.UpsertTriggerCursor(ctx, TriggerCursor{
		Key:       "httppoll:faber/cve-watch/osv",
		Cursor:    "GHSA-1234",
		ETag:      `"etag-1"`,
		UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("UpsertTriggerCursor: %v", err)
	}
	if err := st.SetSystemPauseState(ctx, SystemPauseState{
		Paused:    true,
		Reason:    "maintenance window",
		Actor:     "ops@faberops.dev",
		Origin:    "cli",
		UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("SetSystemPauseState: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close initial store: %v", err)
	}

	reopened, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite reopen: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close reopened store: %v", err)
		}
	})

	cur, err := reopened.GetTriggerCursor(ctx, "httppoll:faber/cve-watch/osv")
	if err != nil {
		t.Fatalf("GetTriggerCursor after reopen: %v", err)
	}
	if cur == nil || cur.Cursor != "GHSA-1234" || cur.ETag != `"etag-1"` || !cur.UpdatedAt.Equal(t0) {
		t.Fatalf("unexpected cursor after reopen: %+v", cur)
	}

	pause, err := reopened.GetSystemPauseState(ctx)
	if err != nil {
		t.Fatalf("GetSystemPauseState after reopen: %v", err)
	}
	if !pause.Paused || pause.Reason != "maintenance window" || pause.Actor != "ops@faberops.dev" || pause.Origin != "cli" || !pause.UpdatedAt.Equal(t0) {
		t.Fatalf("unexpected pause state after reopen: %+v", pause)
	}
}

func TestSQLiteV150LearningSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "learning.db")

	st, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite initial: %v", err)
	}

	t0 := time.Date(2026, 11, 30, 19, 30, 0, 500000000, time.UTC)
	t1 := t0.Add(5 * time.Minute)
	created, err := st.RecordLearningSignal(ctx, &LearningSignal{
		ID:            "sig-reopen-1",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		PolicyName:    "ops-hygiene",
		RunID:         "run-99",
		Source:        LearningSignalSourcePRReview,
		PRNumber:      310,
		Actor:         "janpuc",
		Summary:       "Keep helm chart versions pinned",
		RuleCandidate: "Never replace explicit chart versions with ranges.",
		Fingerprint:   "reopen-fp-1",
		CreatedAt:     t0,
	})
	if err != nil || !created {
		t.Fatalf("RecordLearningSignal initial: created=%v err=%v", created, err)
	}
	created, err = st.RecordLearningSignal(ctx, &LearningSignal{
		ID:            "sig-reopen-2",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		PolicyName:    "ops-hygiene",
		Source:        LearningSignalSourceHITLRejection,
		Actor:         "janpuc",
		Summary:       "Do not restart database during maintenance",
		Fingerprint:   "reopen-fp-2",
		CreatedAt:     t1,
	})
	if err != nil || !created {
		t.Fatalf("RecordLearningSignal second: created=%v err=%v", created, err)
	}

	propTime := t1.Add(2 * time.Minute)
	if err := st.CreateLearningProposal(ctx, &LearningProposal{
		ID:            "prop-reopen-1",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		RulesFile:     ".faber/rules.md",
		RulesMarkdown: "# Repo Rules\n- Keep helm chart versions pinned.\n",
		SignalIDs:     []string{"sig-reopen-1"},
		Status:        LearningProposalStatusPROpened,
		PRNumber:      311,
		PRURL:         "https://github.com/faberops/home-ops/pull/311",
		CreatedAt:     propTime,
	}); err != nil {
		t.Fatalf("CreateLearningProposal: %v", err)
	}
	if err := st.MarkSignalsConsumed(ctx, []string{"sig-reopen-1"}, "prop-reopen-1"); err != nil {
		t.Fatalf("MarkSignalsConsumed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close initial store: %v", err)
	}

	reopened, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite reopen: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close reopened store: %v", err)
		}
	})

	// Fingerprint idempotency persists across reopen.
	dupCreated, err := reopened.RecordLearningSignal(ctx, &LearningSignal{
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		Source:        LearningSignalSourcePRReview,
		Fingerprint:   "reopen-fp-1",
	})
	if err != nil || dupCreated {
		t.Fatalf("duplicate signal after reopen: created=%v err=%v, want false, nil", dupCreated, err)
	}

	unconsumed, err := reopened.ListLearningSignals(ctx, LearningSignalFilter{
		RepoNamespace:  "faber",
		RepoName:       "home-ops",
		UnconsumedOnly: true,
	})
	if err != nil {
		t.Fatalf("ListLearningSignals unconsumed after reopen: %v", err)
	}
	if len(unconsumed) != 1 || unconsumed[0].ID != "sig-reopen-2" || !unconsumed[0].CreatedAt.Equal(t1) {
		t.Fatalf("unexpected unconsumed signals after reopen: %+v", unconsumed)
	}

	allSigs, err := reopened.ListLearningSignals(ctx, LearningSignalFilter{
		RepoNamespace: "faber",
		RepoName:      "home-ops",
	})
	if err != nil {
		t.Fatalf("ListLearningSignals all after reopen: %v", err)
	}
	if len(allSigs) != 2 || allSigs[1].ConsumedByProposalID != "prop-reopen-1" || !allSigs[1].CreatedAt.Equal(t0) {
		t.Fatalf("unexpected all signals after reopen: %+v", allSigs)
	}

	props, err := reopened.ListLearningProposals(ctx, LearningProposalFilter{
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		Status:        LearningProposalStatusPROpened,
	})
	if err != nil {
		t.Fatalf("ListLearningProposals after reopen: %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("proposals len after reopen = %d, want 1", len(props))
	}
	if props[0].ID != "prop-reopen-1" || props[0].PRNumber != 311 || props[0].PRURL != "https://github.com/faberops/home-ops/pull/311" || len(props[0].SignalIDs) != 1 || props[0].SignalIDs[0] != "sig-reopen-1" || !props[0].CreatedAt.Equal(propTime) {
		t.Fatalf("unexpected proposal after reopen: %+v", props[0])
	}

	lastTime, err := reopened.LastLearningProposalTime(ctx, "faber", "home-ops")
	if err != nil {
		t.Fatalf("LastLearningProposalTime after reopen: %v", err)
	}
	if lastTime == nil || !lastTime.Equal(propTime) {
		t.Fatalf("LastLearningProposalTime after reopen = %v, want %v", lastTime, propTime)
	}
}

func TestSQLiteV160FleetAndMultiApprovalSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fleet.db")

	st, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite initial: %v", err)
	}

	t0 := time.Date(2026, 11, 30, 20, 0, 0, 250000000, time.UTC)
	if err := st.CreateRun(ctx, &Run{
		ID:         "reopen-vote-run",
		Namespace:  "faber",
		Name:       "reopen-vote-run",
		PolicyName: "prod-rollout",
		RepoName:   "home-ops",
		Phase:      "WaitingApproval",
		Tier:       1,
		StartedAt:  t0,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &RunCheckpoint{
		RunID:             "reopen-vote-run",
		PolicyNamespace:   "faber",
		PolicyName:        "prod-rollout",
		RepoName:          "home-ops",
		CheckpointBlob:    []byte(`{"diff":"+replicas: 3"}`),
		RequiredApprovals: 2,
		ExpiresAt:         t0.Add(12 * time.Hour),
		CreatedAt:         t0,
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	_, completed, err := st.RecordApprovalVote(ctx, "reopen-vote-run", ApprovalVote{
		Actor:     "alice@faberops.dev",
		DecidedAt: t0.Add(1 * time.Minute),
		Comment:   "first sign-off",
	}, 2)
	if err != nil || completed {
		t.Fatalf("RecordApprovalVote 1: completed=%v err=%v", completed, err)
	}

	if err := st.UpsertFleetCluster(ctx, &FleetCluster{
		ClusterID:       "sovereign-de-1",
		DisplayName:     "Sovereign DE 1",
		Region:          "eu-central-1",
		Version:         "v1.6.0",
		Status:          FleetClusterStatusOnline,
		SummaryJSON:     `{"activeRuns":1,"pendingApprovals":1}`,
		LastHeartbeatAt: t0,
		CreatedAt:       t0,
		UpdatedAt:       t0,
	}); err != nil {
		t.Fatalf("UpsertFleetCluster: %v", err)
	}
	if err := st.UpsertFleetRunSummaries(ctx, "sovereign-de-1", []FleetRunSummary{
		{
			RunID:         "de-run-1",
			Namespace:     "core",
			PolicyName:    "flux-fixer",
			Phase:         "WaitingApproval",
			Tier:          1,
			CostUSD:       0.019,
			ApprovalState: "pending",
			SummaryJSON:   `{"files":2}`,
			StartedAt:     t0,
			UpdatedAt:     t0.Add(30 * time.Second),
		},
	}); err != nil {
		t.Fatalf("UpsertFleetRunSummaries: %v", err)
	}
	if err := st.EnqueueFleetCommand(ctx, &FleetCommand{
		ID:         "de-cmd-1",
		ClusterID:  "sovereign-de-1",
		RunID:      "de-run-1",
		Action:     FleetCommandActionApprove,
		Actor:      "jan@faberops.dev",
		GroupsJSON: `["sre"]`,
		Comment:    "go ahead",
		CreatedAt:  t0.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("EnqueueFleetCommand: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close initial store: %v", err)
	}

	reopened, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite reopen: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close reopened store: %v", err)
		}
	})

	// Multi-approval vote state and duplicate protection survive reopen.
	cp, err := reopened.GetCheckpoint(ctx, "reopen-vote-run")
	if err != nil {
		t.Fatalf("GetCheckpoint after reopen: %v", err)
	}
	if cp.Decision != ApprovalDecisionPending || cp.RequiredApprovals != 2 || len(cp.Approvals) != 1 || cp.Approvals[0].Actor != "alice@faberops.dev" {
		t.Fatalf("unexpected checkpoint after reopen: %+v", cp)
	}
	if _, _, err := reopened.RecordApprovalVote(ctx, "reopen-vote-run", ApprovalVote{
		Actor:     "alice@faberops.dev",
		DecidedAt: t0.Add(3 * time.Minute),
	}, 2); !errors.Is(err, ErrAlreadyVoted) {
		t.Fatalf("duplicate vote after reopen err = %v, want ErrAlreadyVoted", err)
	}
	cpDone, done, err := reopened.RecordApprovalVote(ctx, "reopen-vote-run", ApprovalVote{
		Actor:     "bob@faberops.dev",
		DecidedAt: t0.Add(4 * time.Minute),
		Comment:   "second sign-off",
	}, 2)
	if err != nil || !done || cpDone.Decision != ApprovalDecisionApproved || len(cpDone.Approvals) != 2 {
		t.Fatalf("second vote after reopen: done=%v err=%v cp=%+v", done, err, cpDone)
	}

	// Fleet cluster, run summaries and pending commands survive reopen.
	clusters, err := reopened.ListFleetClusters(ctx)
	if err != nil {
		t.Fatalf("ListFleetClusters after reopen: %v", err)
	}
	if len(clusters) != 1 || clusters[0].ClusterID != "sovereign-de-1" || clusters[0].DisplayName != "Sovereign DE 1" || !clusters[0].LastHeartbeatAt.Equal(t0) {
		t.Fatalf("unexpected clusters after reopen: %+v", clusters)
	}

	runs, err := reopened.ListFleetRuns(ctx, FleetRunFilter{ClusterID: "sovereign-de-1", ApprovalState: "pending"})
	if err != nil {
		t.Fatalf("ListFleetRuns after reopen: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != "de-run-1" || runs[0].PolicyName != "flux-fixer" || !runs[0].StartedAt.Equal(t0) {
		t.Fatalf("unexpected fleet runs after reopen: %+v", runs)
	}

	cmds, err := reopened.ListPendingFleetCommands(ctx, "sovereign-de-1", 10)
	if err != nil {
		t.Fatalf("ListPendingFleetCommands after reopen: %v", err)
	}
	if len(cmds) != 1 || cmds[0].ID != "de-cmd-1" || cmds[0].Actor != "jan@faberops.dev" || cmds[0].GroupsJSON != `["sre"]` {
		t.Fatalf("unexpected fleet commands after reopen: %+v", cmds)
	}
}

func TestSQLiteListExpiredCheckpointsForFinalizationQueryPlan(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "first page",
			query: listExpiredCheckpointsFirstPageSQL,
			args:  []any{string(ApprovalDecisionExpired), 100},
		},
		{
			name:  "after cursor",
			query: listExpiredCheckpointsAfterCursorSQL,
			args:  []any{string(ApprovalDecisionExpired), formatSortableTime(now), "run-1", 100},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
			}
			defer func() {
				if err := rows.Close(); err != nil {
					t.Errorf("close query plan rows: %v", err)
				}
			}()

			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan query plan row: %v", err)
				}
				details = append(details, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("iterate query plan rows: %v", err)
			}
			plan := strings.Join(details, "\n")
			if !strings.Contains(plan, "idx_run_checkpoints_decision_expires_run") {
				t.Fatalf("expected plan to use idx_run_checkpoints_decision_expires_run, got:\n%s", plan)
			}
			if !strings.Contains(plan, "SEARCH runs EXISTS USING INDEX sqlite_autoindex_runs_1") {
				t.Fatalf("expected plan to probe runs by primary key index, got:\n%s", plan)
			}
			if tc.name == "after cursor" && !strings.Contains(plan, "(expires_at,run_id)>(?,?)") {
				t.Fatalf("expected cursor seek on (expires_at,run_id) in plan, got:\n%s", plan)
			}
			if strings.Contains(plan, "SCAN ") {
				t.Fatalf("expected no full table scan in plan, got:\n%s", plan)
			}
			if strings.Contains(plan, "USE TEMP B-TREE") {
				t.Fatalf("expected no temp B-tree sort in plan, got:\n%s", plan)
			}
		})
	}
}

func TestSQLiteFinalizeRunRollsBackWhenEventInsertFails(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	if err := st.CreateRun(ctx, &Run{
		ID:         "tx-rollback-run",
		Namespace:  "faber",
		Name:       "tx-rollback-run",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "WaitingApproval",
		StartedAt:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &Checkpoint{
		RunID:           "tx-rollback-run",
		PolicyNamespace: "faber",
		PolicyName:      "ops-hygiene",
		RepoName:        "home-ops",
		Decision:        ApprovalDecisionExpired,
		ExpiresAt:       now.Add(-time.Minute),
		CheckpointBlob:  []byte(`{}`),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	if _, err := st.db.ExecContext(ctx, `
CREATE TEMP TRIGGER fail_run_events_insert
BEFORE INSERT ON run_events
BEGIN
	SELECT RAISE(ABORT, 'simulated event insert failure');
END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	finRun := &Run{
		ID:         "tx-rollback-run",
		Namespace:  "faber",
		Name:       "tx-rollback-run",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Cancelled",
		Error:      "approval expired without human decision",
		FinishedAt: &now,
	}
	finStep := &RunStep{
		RunID:       "tx-rollback-run",
		Kind:        StepKindApproval,
		Name:        "approval_expired",
		PayloadJSON: `{"state":"expired"}`,
	}
	stepEv := RunEvent{
		RunID:       "tx-rollback-run",
		PolicyName:  "ops-hygiene",
		Type:        "run.step",
		PayloadJSON: `{"state":"expired"}`,
	}
	ev := RunEvent{
		RunID:       "tx-rollback-run",
		PolicyName:  "ops-hygiene",
		Type:        EventRunApprovalExpired,
		PayloadJSON: `{"phase":"Cancelled","decision":"expired"}`,
	}

	if transitioned, err := st.FinalizeRun(ctx, finRun, finStep, stepEv, ev); transitioned || err == nil {
		t.Fatalf("FinalizeRun with failing event insert = (%v, %v), want (false, error)", transitioned, err)
	}

	gotRun, err := st.GetRun(ctx, "tx-rollback-run")
	if err != nil {
		t.Fatalf("GetRun after rollback: %v", err)
	}
	if gotRun.Phase != "WaitingApproval" {
		t.Fatalf("run phase after failed event insert = %q, want WaitingApproval (rolled back)", gotRun.Phase)
	}
	steps, err := st.ListSteps(ctx, "tx-rollback-run")
	if err != nil {
		t.Fatalf("ListSteps after rollback: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("expected 0 steps after rollback, got %+v", steps)
	}
	events, err := st.ListEvents(ctx, EventFilter{RunID: "tx-rollback-run"})
	if err != nil {
		t.Fatalf("ListEvents after rollback: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 events after rollback, got %+v", events)
	}
	pending, err := st.ListExpiredCheckpointsForFinalization(ctx, nil, 10)
	if err != nil {
		t.Fatalf("ListExpiredCheckpointsForFinalization after rollback: %v", err)
	}
	if len(pending) != 1 || pending[0].RunID != "tx-rollback-run" {
		t.Fatalf("expected checkpoint to remain eligible for retry after rollback, got %+v", pending)
	}

	// Recovery: once event persistence succeeds, retry finalizes run, step, and events atomically.
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER fail_run_events_insert`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if transitioned, err := st.FinalizeRun(ctx, finRun, finStep, stepEv, ev); !transitioned || err != nil {
		t.Fatalf("FinalizeRun retry = (%v, %v), want (true, nil)", transitioned, err)
	}
	gotRun, err = st.GetRun(ctx, "tx-rollback-run")
	if err != nil {
		t.Fatalf("GetRun after recovery: %v", err)
	}
	if gotRun.Phase != "Cancelled" {
		t.Fatalf("run phase after recovery = %q, want Cancelled", gotRun.Phase)
	}
	steps, err = st.ListSteps(ctx, "tx-rollback-run")
	if err != nil {
		t.Fatalf("ListSteps after recovery: %v", err)
	}
	if len(steps) != 1 || steps[0].Name != "approval_expired" {
		t.Fatalf("expected 1 approval_expired step after recovery, got %+v", steps)
	}
	events, err = st.ListEvents(ctx, EventFilter{RunID: "tx-rollback-run"})
	if err != nil {
		t.Fatalf("ListEvents after recovery: %v", err)
	}
	if len(events) != 2 || events[0].Type != "run.step" || events[1].Type != EventRunApprovalExpired {
		t.Fatalf("expected [run.step, %q] after recovery, got %+v", EventRunApprovalExpired, events)
	}
	pending, err = st.ListExpiredCheckpointsForFinalization(ctx, nil, 10)
	if err != nil {
		t.Fatalf("ListExpiredCheckpointsForFinalization after recovery: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending checkpoints after recovery, got %+v", pending)
	}
}

func TestSQLiteReviewAnswerDedupDurableAndAtomic(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "dedup.db")
	st, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	const key = "repo-a-pr-42-sha-1"
	now := time.Now()
	until := now.Add(time.Minute)

	const workers = 12
	winners := make(chan string, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			token := fmt.Sprint(i)
			marker, delivered, err := st.ClaimReviewAnswer(ctx, key, token, now, until)
			if err != nil || delivered {
				t.Errorf("pending claim: marker=%q delivered=%v err=%v", marker, delivered, err)
				return
			}
			if marker != "" {
				winners <- marker
			}
		})
	}
	close(start)
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("concurrent claim winners = %d, want 1", len(winners))
	}
	original := <-winners
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLite(ctx, SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	marker, delivered, err := reopened.ClaimReviewAnswer(ctx, key, "recovery", now, until)
	if err != nil || delivered || marker != "" {
		t.Fatalf("live lease after restart: marker=%q delivered=%v err=%v", marker, delivered, err)
	}
	marker, delivered, err = reopened.ClaimReviewAnswer(ctx, key, "recovery", until, until.Add(time.Minute))
	if err != nil || delivered || marker != original {
		t.Fatalf("expired lease recovery: marker=%q delivered=%v err=%v", marker, delivered, err)
	}
	if err := reopened.FinishReviewAnswer(ctx, key, original, true); err == nil {
		t.Fatal("old writer confirmed another worker's lease")
	}
	if err := reopened.FinishReviewAnswer(ctx, key, "recovery", true); err != nil {
		t.Fatal(err)
	}
	marker, delivered, err = reopened.ClaimReviewAnswer(ctx, key, "third", until, until.Add(time.Minute))
	if err != nil || !delivered || marker != "" {
		t.Fatalf("confirmed answer: marker=%q delivered=%v err=%v", marker, delivered, err)
	}
}
