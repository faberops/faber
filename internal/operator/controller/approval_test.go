package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func TestWaitingApprovalPauseTeardownAndResumeWithoutSandboxOrLLM(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Propose a fix.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-hitl"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-hitl-1", UID: "uid-hitl-1"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
			DedupeKey:     "app-1",
		},
	}

	llmClient := &scriptLLMClient{
		responses: []*llm.Response{{
			Content: `{"action":"fix","title":"Fix replicas","summary":"bump replicas"}`,
			Usage:   llm.Usage{InputTokens: 120, OutputTokens: 40, CostUSD: 0.005},
		}},
	}
	sess := &fakeTier1Session{diff: validSampleDiff()}
	sbx := &fakeSandboxProvider{session: sess}
	fc := &fakeForgeClient{}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		SandboxProvider:  sbx,
		ForgeFactory:     func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	// Phase 1: pauses in WaitingApproval after sandbox teardown, with zero PR writes.
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("pause reconcile: %v", err)
	}
	if !sess.closed.Load() {
		t.Fatalf("expected sandbox session closed before pausing for approval")
	}
	if len(fc.prCalls) != 0 {
		t.Fatalf("expected 0 PR calls before human approval, got %d", len(fc.prCalls))
	}

	var paused faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &paused); err != nil {
		t.Fatalf("get paused run: %v", err)
	}
	if paused.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval, got %s", paused.Status.Phase)
	}
	if paused.Status.Evidence == nil || !strings.HasPrefix(paused.Status.Evidence.VerdictDigest, "sha256:") {
		t.Fatalf("expected sealed evidence digest before pausing, got %+v", paused.Status.Evidence)
	}

	// Phase 2: approve via annotation -> resumes WITHOUT calling LLM or acquiring sandbox again.
	paused.Annotations = map[string]string{
		faberv1beta1.AnnotationApprovalDecision: "approved",
		faberv1beta1.AnnotationApprovalActor:    "jan@example.com",
		faberv1beta1.AnnotationApprovalComment:  "LGTM",
	}
	if err := cl.Update(context.Background(), &paused); err != nil {
		t.Fatalf("annotate approval: %v", err)
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("resume reconcile: %v", err)
	}
	if llmClient.CallCount() != 1 || sbx.acquires.Load() != 1 {
		t.Fatalf("expected zero extra LLM or sandbox calls on resume, got llm=%d sbx=%d", llmClient.CallCount(), sbx.acquires.Load())
	}
	if len(fc.prCalls) != 1 {
		t.Fatalf("expected 1 PR opened after approval, got %d", len(fc.prCalls))
	}

	var done faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &done); err != nil {
		t.Fatalf("get completed run: %v", err)
	}
	if done.Status.Phase != faberv1beta1.RunPhaseSucceeded || done.Status.PR == nil || done.Status.PR.Number != 77 {
		t.Fatalf("expected Succeeded with PR #77, got phase=%s pr=%+v", done.Status.Phase, done.Status.PR)
	}
}

func TestWaitingApprovalRejectRecordsLayer3LessonAndExpirySweeper(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-reject"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	runReject := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-reject", UID: "uid-reject"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual", DedupeKey: "k-rej"},
	}
	runExpire := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-expire", UID: "uid-expire"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual", DedupeKey: "k-exp"},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, runReject, runExpire)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		LearningEnabled: true,
		Assembler: &gitopscontext.Assembler{
			K8sReader:       cl,
			Store:           st,
			LearningEnabled: true,
			RulesFetcher:    func(context.Context, *faberv1beta1.Repository, string) (string, error) { return "", nil },
		},
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}},
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"fix","title":"Fix","summary":"patch"}`}},
		}),
		Now: fixedClock(now),
	}

	// Pause both runs.
	for _, name := range []string{runReject.Name, runExpire.Name} {
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}); err != nil {
			t.Fatalf("pause %s: %v", name, err)
		}
	}

	// Reject first run with comment -> records Layer 3 lesson and learning signal.
	var rej faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runReject.Name}, &rej); err != nil {
		t.Fatalf("get rej: %v", err)
	}
	rej.Annotations = map[string]string{
		faberv1beta1.AnnotationApprovalDecision: "rejected",
		faberv1beta1.AnnotationApprovalActor:    "ops@example.com",
		faberv1beta1.AnnotationApprovalComment:  "Do not touch replicas on stateful workload",
	}
	if err := cl.Update(context.Background(), &rej); err != nil {
		t.Fatalf("update rej: %v", err)
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runReject.Name}}); err != nil {
		t.Fatalf("reconcile rej: %v", err)
	}
	stRej, err := st.GetRun(context.Background(), rej.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("get store run rej: %v", err)
	}
	if stRej.Phase != string(faberv1beta1.RunPhaseCancelled) || !strings.Contains(stRej.Lesson, "Do not touch replicas") {
		t.Fatalf("expected Cancelled with rejection lesson, got phase=%s lesson=%q", stRej.Phase, stRej.Lesson)
	}
	sigs, err := st.ListLearningSignals(context.Background(), store.LearningSignalFilter{RepoNamespace: ns, RepoName: repo.Name})
	if err != nil || len(sigs) != 1 {
		t.Fatalf("expected 1 HITL rejection learning signal, got %d (err=%v)", len(sigs), err)
	}

	// Expire second run via ApprovalExpirySweeper after 25h.
	sweeper, err := NewApprovalExpirySweeper(ApprovalExpirySweeperConfig{
		Store:      st,
		K8sClient:  cl,
		Reconciler: rec,
		Now:        fixedClock(now.Add(25 * time.Hour)),
	})
	if err != nil {
		t.Fatalf("new sweeper: %v", err)
	}
	// Simulate the pause reconcile still holding its execution key after persisting WaitingApproval.
	// The expiry sweep must finalize the run without skipping it.
	execKey := runExecutionKey(runExpire, "")
	if !rec.tryClaimExecution(execKey) {
		t.Fatal("could not claim expiration run")
	}
	defer rec.releaseExecution(execKey)
	if got, err := sweeper.SweepOnce(context.Background()); err != nil || got != 1 {
		t.Fatalf("sweep while execution claimed: expected 1 newly expired checkpoint, got %d (err=%v)", got, err)
	}
	var exp faberv1beta1.AutomationRun
	expKey := types.NamespacedName{Namespace: ns, Name: runExpire.Name}
	if err := cl.Get(context.Background(), expKey, &exp); err != nil {
		t.Fatalf("get expired run: %v", err)
	}
	if exp.Status.Phase != faberv1beta1.RunPhaseCancelled || exp.Status.Approval == nil || exp.Status.Approval.State != faberv1beta1.ApprovalStateExpired {
		t.Fatalf("expected Cancelled/Expired while execution is claimed, got phase=%s approval=%+v", exp.Status.Phase, exp.Status.Approval)
	}
	if got, err := sweeper.SweepOnce(context.Background()); err != nil || got != 0 {
		t.Fatalf("repeat sweep: expected no newly expired checkpoints, got %d (err=%v)", got, err)
	}
}

func TestApprovalExpirySweeperRetriesStoreFailureWithoutCR(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart bool
	}{{"next tick", false}, {"after restart", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			st := &failApprovalRunFinalizeStore{Store: newTestStore(t), failNextFinalize: true}
			seedApprovalExpiry(t, st, now, "missing-cr")
			audit := newApprovalExpiryAudit(t)
			cfg := ApprovalExpirySweeperConfig{
				Store: st, Audit: audit, Now: fixedClock(now), K8sClient: newFakeClient(t, newTestScheme(t)),
			}
			sweeper := newTestApprovalExpirySweeper(t, cfg)
			if got, err := sweeper.SweepOnce(ctx); err != nil || got != 1 {
				t.Fatalf("first sweep = (%d, %v), want (1, nil)", got, err)
			}
			stRun, err := st.GetRun(ctx, "expiring")
			if err != nil || stRun.Phase != string(faberv1beta1.RunPhaseWaitingApproval) {
				t.Fatalf("store run after failed finalization = (%+v, %v), want WaitingApproval", stRun, err)
			}
			if tc.restart {
				sweeper = newTestApprovalExpirySweeper(t, cfg)
			}
			for range 2 {
				if got, err := sweeper.SweepOnce(ctx); err != nil || got != 0 {
					t.Fatalf("retry sweep = (%d, %v), want (0, nil)", got, err)
				}
			}
			assertApprovalExpiryFinalized(t, st, audit)
		})
	}
}

type failApprovalRunFinalizeStore struct {
	store.Store
	failNextFinalize bool
	alwaysFailIDs    map[string]bool
}

func (s *failApprovalRunFinalizeStore) FinalizeRun(ctx context.Context, run *store.Run, step *store.RunStep, events ...store.RunEvent) (bool, error) {
	if s.alwaysFailIDs[run.ID] {
		return false, errors.New("injected persistent store finalize failure")
	}
	if s.failNextFinalize {
		s.failNextFinalize = false
		return false, errors.New("injected store finalize failure")
	}
	return s.Store.FinalizeRun(ctx, run, step, events...)
}

type approvalRunFinalizeHookStore struct {
	store.Store
	beforeFinalize func()
}

func (s *approvalRunFinalizeHookStore) FinalizeRun(ctx context.Context, run *store.Run, step *store.RunStep, events ...store.RunEvent) (bool, error) {
	if s.beforeFinalize != nil {
		hook := s.beforeFinalize
		s.beforeFinalize = nil
		hook()
	}
	return s.Store.FinalizeRun(ctx, run, step, events...)
}

type failReloadAfterFinalizeStore struct {
	store.Store
	beforeFinalize              func(context.Context) error
	failNextGetRunAfterFinalize bool
	sawNonTransitionFinalize    bool
}

func (s *failReloadAfterFinalizeStore) FinalizeRun(ctx context.Context, run *store.Run, step *store.RunStep, events ...store.RunEvent) (bool, error) {
	if s.beforeFinalize != nil {
		hook := s.beforeFinalize
		s.beforeFinalize = nil
		if err := hook(ctx); err != nil {
			return false, err
		}
	}
	transitioned, err := s.Store.FinalizeRun(ctx, run, step, events...)
	if err == nil && !transitioned {
		s.sawNonTransitionFinalize = true
	}
	return transitioned, err
}

func (s *failReloadAfterFinalizeStore) GetRun(ctx context.Context, id string) (*store.Run, error) {
	if s.sawNonTransitionFinalize && s.failNextGetRunAfterFinalize {
		s.failNextGetRunAfterFinalize = false
		return nil, errors.New("injected GetRun failure after lost finalize race")
	}
	return s.Store.GetRun(ctx, id)
}

func TestApprovalExpiryConcurrentFinalizeEmitsLifecycleEventOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	st := &approvalRunFinalizeHookStore{Store: newTestStore(t)}
	seedApprovalExpiry(t, st, now, "run-cr")
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "run-cr", UID: "run-cr-uid"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval, TranscriptRef: "expiring",
			Approval: &faberv1beta1.ApprovalStatus{State: faberv1beta1.ApprovalStatePending},
		},
	}
	failStatus := true
	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(run).WithObjects(run).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, cl client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if name == "status" && failStatus {
				failStatus = false
				return errors.New("injected CR status write failure")
			}
			return cl.SubResource(name).Update(ctx, obj, opts...)
		},
	}).Build()
	audit := newApprovalExpiryAudit(t)
	rec := &AutomationRunReconciler{Client: cl, Store: st, Now: fixedClock(now), Audit: audit}
	key := client.ObjectKeyFromObject(run)
	var reconcileErr error
	st.beforeFinalize = func() {
		// Simulate reconcileWaitingApproval racing into FinalizeRun before the sweeper writes.
		_, reconcileErr = rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	}
	sweeper := newTestApprovalExpirySweeper(t, ApprovalExpirySweeperConfig{Store: st, K8sClient: cl, Reconciler: rec, Now: rec.Now})
	if got, err := sweeper.SweepOnce(ctx); err != nil || got != 1 {
		t.Fatalf("first sweep = (%d, %v), want (1, nil)", got, err)
	}
	if reconcileErr == nil {
		t.Fatal("expected racing reconcile to see injected CR status write failure")
	}

	var got faberv1beta1.AutomationRun
	if err := cl.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	approval := got.Status.Approval
	if got.Status.Phase != faberv1beta1.RunPhaseCancelled || approval == nil ||
		approval.State != faberv1beta1.ApprovalStateExpired || approval.DecidedBy != "system" ||
		approval.DecidedAt == nil || !approval.DecidedAt.Time.Equal(now) {
		t.Fatalf("final CR phase = %s, approval = %+v, want Cancelled/Expired by system at %s", got.Status.Phase, approval, now)
	}
	assertApprovalExpiryFinalized(t, st, audit)

	steps, err := st.ListSteps(ctx, "expiring")
	if err != nil {
		t.Fatal(err)
	}
	expiredSteps := 0
	for _, step := range steps {
		if step.Name == "approval_expired" {
			expiredSteps++
		}
	}
	if expiredSteps != 1 {
		t.Fatalf("approval_expired steps = %d, want 1", expiredSteps)
	}

	// A follow-up reconcile on the terminal run must remain a no-op with no extra events.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("follow-up reconcile of terminal store run: %v", err)
	}
	assertApprovalExpiryFinalized(t, st, audit)
}

func TestApprovalExpirySweeperBatchCursorAdvancesPastFailingRows(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	st := &failApprovalRunFinalizeStore{
		Store: newTestStore(t),
		alwaysFailIDs: map[string]bool{
			"fail-1": true,
			"fail-2": true,
		},
	}
	for _, tc := range []struct {
		id      string
		expires time.Time
	}{
		{"fail-1", now.Add(-3 * time.Minute)},
		{"fail-2", now.Add(-2 * time.Minute)},
		{"succeed-3", now.Add(-2 * time.Minute)},
	} {
		if err := st.CreateRun(ctx, &store.Run{
			ID: tc.id, Namespace: "ops", Name: tc.id, PolicyName: "approval",
			Phase: string(faberv1beta1.RunPhaseWaitingApproval), StartedAt: now.Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
			RunID: tc.id, PolicyNamespace: "ops", PolicyName: "approval",
			ExpiresAt: tc.expires, CreatedAt: now.Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}

	audit := newApprovalExpiryAudit(t)
	sweeper := newTestApprovalExpirySweeper(t, ApprovalExpirySweeperConfig{
		Store:     st,
		Audit:     audit,
		Now:       fixedClock(now),
		K8sClient: newFakeClient(t, newTestScheme(t)),
	})
	sweeper.finalizationBatchSize = 2

	if got, err := sweeper.SweepOnce(ctx); err != nil || got != 3 {
		t.Fatalf("SweepOnce = (%d, %v), want (3, nil)", got, err)
	}
	for _, failID := range []string{"fail-1", "fail-2"} {
		stRun, err := st.GetRun(ctx, failID)
		if err != nil || stRun.Phase != string(faberv1beta1.RunPhaseWaitingApproval) {
			t.Fatalf("failing run %q = (%+v, %v), want WaitingApproval", failID, stRun, err)
		}
	}
	stOK, err := st.GetRun(ctx, "succeed-3")
	if err != nil || stOK.Phase != string(faberv1beta1.RunPhaseCancelled) {
		t.Fatalf("succeed-3 run = (%+v, %v), want Cancelled", stOK, err)
	}
}

func seedApprovalExpiry(t *testing.T, st store.Store, now time.Time, crName string) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateRun(ctx, &store.Run{
		ID: "expiring", Namespace: "ops", Name: crName, PolicyName: "approval",
		Phase: string(faberv1beta1.RunPhaseWaitingApproval), StartedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID: "expiring", PolicyNamespace: "ops", PolicyName: "approval",
		ExpiresAt: now.Add(-time.Minute), CreatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
}

func newTestApprovalExpirySweeper(t *testing.T, cfg ApprovalExpirySweeperConfig) *ApprovalExpirySweeper {
	t.Helper()
	sweeper, err := NewApprovalExpirySweeper(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return sweeper
}

func newApprovalExpiryAudit(t *testing.T) *observability.AuditLogger {
	t.Helper()
	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return audit
}

func assertApprovalExpiryFinalized(t *testing.T, st store.Store, audit *observability.AuditLogger) {
	t.Helper()
	ctx := context.Background()
	run, err := st.GetRun(ctx, "expiring")
	if err != nil || run.Phase != string(faberv1beta1.RunPhaseCancelled) {
		t.Fatalf("finalized store run = (%+v, %v), want Cancelled", run, err)
	}
	audits, err := audit.Query(observability.AuditQuery{EventType: observability.AuditEventApprovalDecided})
	if err != nil || len(audits) != 1 || audits[0].Outcome != string(store.ApprovalDecisionExpired) {
		t.Fatalf("approval decision audits = (%+v, %v), want one expiration", audits, err)
	}
	events, err := st.ListEvents(ctx, store.EventFilter{RunID: "expiring"})
	if err != nil {
		t.Fatal(err)
	}
	expired := 0
	for _, event := range events {
		if event.Type == store.EventRunApprovalExpired {
			expired++
		}
	}
	if expired != 1 {
		t.Fatalf("expiry lifecycle events = %d, want 1", expired)
	}
}

func TestApprovalFinalizeReturnsGetRunErrorWhenAnotherWriterWon(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	baseStore := newTestStore(t)
	seedApprovalExpiry(t, baseStore, now, "run-cr")

	expired, err := baseStore.ExpirePendingCheckpoints(ctx, now)
	if err != nil || len(expired) != 1 {
		t.Fatalf("ExpirePendingCheckpoints = (%d, %v), want (1, nil)", len(expired), err)
	}

	// Simulate another writer finalizing the run as Succeeded right before
	// FinalizeExpiredCheckpoint calls FinalizeRun.
	doneAt := now.Add(-5 * time.Second)
	st := &failReloadAfterFinalizeStore{
		Store:                       baseStore,
		failNextGetRunAfterFinalize: true,
		beforeFinalize: func(hookCtx context.Context) error {
			transitioned, err := baseStore.FinalizeRun(hookCtx, &store.Run{
				ID:         "expiring",
				Namespace:  "ops",
				Name:       "run-cr",
				PolicyName: "auto",
				Phase:      string(faberv1beta1.RunPhaseSucceeded),
				FinishedAt: &doneAt,
			}, nil)
			if err != nil || !transitioned {
				return errors.New("expected competing Succeeded finalize to succeed")
			}
			return nil
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "run-cr", UID: "run-cr-uid"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseWaitingApproval,
			TranscriptRef: "expiring",
			Approval:      &faberv1beta1.ApprovalStatus{State: faberv1beta1.ApprovalStatePending},
		},
	}
	cl := newFakeClient(t, newTestScheme(t), run)
	rec := &AutomationRunReconciler{Client: cl, Store: st, Now: fixedClock(now)}
	key := client.ObjectKeyFromObject(run)

	// First attempt: GetRun fails after FinalizeRun returns (false, nil).
	// Must return error and leave the CR untouched (not overwritten to Cancelled).
	if err := rec.FinalizeExpiredCheckpoint(ctx, run.DeepCopy(), &expired[0], now); err == nil {
		t.Fatal("expected FinalizeExpiredCheckpoint to return GetRun reload error")
	}
	var afterFail faberv1beta1.AutomationRun
	if err := cl.Get(ctx, key, &afterFail); err != nil {
		t.Fatal(err)
	}
	if afterFail.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("CR phase after GetRun failure = %s, want WaitingApproval (must not overwrite with Cancelled)", afterFail.Status.Phase)
	}

	// Retry once GetRun succeeds: must sync the confirmed stored phase (Succeeded), not Cancelled.
	if err := rec.FinalizeExpiredCheckpoint(ctx, &afterFail, &expired[0], now); err != nil {
		t.Fatalf("FinalizeExpiredCheckpoint retry: %v", err)
	}
	var afterRetry faberv1beta1.AutomationRun
	if err := cl.Get(ctx, key, &afterRetry); err != nil {
		t.Fatal(err)
	}
	if afterRetry.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("CR phase after retry = %s, want Succeeded", afterRetry.Status.Phase)
	}
	events, err := baseStore.ListEvents(ctx, store.EventFilter{RunID: "expiring"})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	for _, ev := range events {
		if ev.Type == store.EventRunApprovalExpired {
			t.Fatalf("unexpected %q event when another writer won FinalizeRun: %+v", store.EventRunApprovalExpired, ev)
		}
	}
}

type blockAppendStepStore struct {
	store.Store
	releaseCh <-chan struct{}
}

func (s *blockAppendStepStore) AppendStep(ctx context.Context, step *store.RunStep) error {
	if s.releaseCh != nil {
		select {
		case <-s.releaseCh:
		case <-time.After(2 * time.Second):
		}
	}
	return s.Store.AppendStep(ctx, step)
}

func TestApprovalFinalizeSubscriberSeesStepBeforeTerminalEvent(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	baseStore := newTestStore(t)
	seedApprovalExpiry(t, baseStore, now, "run-cr")

	expired, err := baseStore.ExpirePendingCheckpoints(ctx, now)
	if err != nil || len(expired) != 1 {
		t.Fatalf("ExpirePendingCheckpoints = (%d, %v), want (1, nil)", len(expired), err)
	}

	subCh, unsub := baseStore.Subscribe(ctx, store.EventFilter{RunID: "expiring"})
	defer unsub()

	type observedResult struct {
		eventTypes []string
		steps      []store.RunStep
		err        error
	}
	checkedCh := make(chan struct{})
	resultCh := make(chan observedResult, 1)
	go func() {
		defer close(checkedCh)
		var res observedResult
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev, ok := <-subCh:
				if !ok {
					res.err = errors.New("subscription closed before terminal event")
					resultCh <- res
					return
				}
				res.eventTypes = append(res.eventTypes, ev.Type)
				if ev.Type == store.EventRunApprovalExpired {
					res.steps, res.err = baseStore.ListSteps(ctx, "expiring")
					resultCh <- res
					return
				}
			case <-timeout:
				res.err = errors.New("timed out waiting for terminal lifecycle event")
				resultCh <- res
				return
			}
		}
	}()

	st := &blockAppendStepStore{Store: baseStore, releaseCh: checkedCh}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "run-cr", UID: "run-cr-uid"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseWaitingApproval,
			TranscriptRef: "expiring",
			Approval:      &faberv1beta1.ApprovalStatus{State: faberv1beta1.ApprovalStatePending},
		},
	}
	cl := newFakeClient(t, newTestScheme(t), run)
	rec := &AutomationRunReconciler{Client: cl, Store: st, Now: fixedClock(now)}

	if err := rec.FinalizeExpiredCheckpoint(ctx, run, &expired[0], now); err != nil {
		t.Fatalf("FinalizeExpiredCheckpoint: %v", err)
	}

	got := <-resultCh
	if got.err != nil {
		t.Fatalf("subscriber check: %v", got.err)
	}
	if len(got.eventTypes) < 2 || got.eventTypes[0] != "run.step" || got.eventTypes[1] != store.EventRunApprovalExpired {
		t.Fatalf("subscriber event order = %v, want [run.step %s]", got.eventTypes, store.EventRunApprovalExpired)
	}
	foundApprovalStep := false
	for _, step := range got.steps {
		if step.Kind == store.StepKindApproval && step.Name == "approval_expired" {
			foundApprovalStep = true
			break
		}
	}
	if !foundApprovalStep {
		t.Fatalf("transcript read upon receiving %s is missing approval_expired step: %+v", store.EventRunApprovalExpired, got.steps)
	}

	persistedEvents, err := baseStore.ListEvents(ctx, store.EventFilter{RunID: "expiring"})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	stepIdx, terminalIdx := -1, -1
	for i, ev := range persistedEvents {
		if ev.Type == "run.step" && stepIdx == -1 {
			stepIdx = i
		}
		if ev.Type == store.EventRunApprovalExpired && terminalIdx == -1 {
			terminalIdx = i
		}
	}
	if stepIdx == -1 || terminalIdx == -1 || stepIdx >= terminalIdx {
		t.Fatalf("persisted events order invalid (stepIdx=%d, terminalIdx=%d): %+v", stepIdx, terminalIdx, persistedEvents)
	}
}

func TestAnnotationApprovalRespectsTrustPolicyApproverACLAndMultiVoteQuorum(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "quorum-tp"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelHITL,
			Approvers: &faberv1beta1.TrustPolicyApprovers{
				MinVotes:                2,
				AllowedActors:           []string{"alice@example.com", "bob@example.com", "carol@example.com"},
				RequireDistinctApprover: true,
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-quorum"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-quorum", UID: "uid-quorum"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
			Actor:         "alice@example.com",
		},
	}

	fc := &fakeForgeClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, tp, auto, run)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}},
		ForgeFactory:    func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"fix","title":"Fix","summary":"patch"}`}},
		}),
		Now: fixedClock(now),
	}

	// Pause for approval.
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("pause reconcile: %v", err)
	}

	annotate := func(actor string) {
		var cur faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &cur); err != nil {
			t.Fatalf("get cur: %v", err)
		}
		cur.Annotations = map[string]string{
			faberv1beta1.AnnotationApprovalDecision: "approved",
			faberv1beta1.AnnotationApprovalActor:    actor,
		}
		if err := cl.Update(context.Background(), &cur); err != nil {
			t.Fatalf("update cur: %v", err)
		}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile actor %s: %v", actor, err)
		}
	}

	// 1. Unauthorized actor -> denied, still waiting.
	annotate("mallory@example.com")
	// 2. Same actor who triggered the run (alice) -> denied by RequireDistinctApprover.
	annotate("alice@example.com")
	// 3. First valid vote (bob) -> 1/2 votes, still waiting.
	annotate("bob@example.com")
	var mid faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &mid); err != nil {
		t.Fatalf("get mid: %v", err)
	}
	if mid.Status.Phase != faberv1beta1.RunPhaseWaitingApproval || len(mid.Status.Approval.Approvals) != 1 {
		t.Fatalf("expected still WaitingApproval with 1 vote, got phase=%s approval=%+v", mid.Status.Phase, mid.Status.Approval)
	}

	// 4. Second distinct vote (carol) -> quorum met (2/2), PR opened and run succeeds.
	annotate("carol@example.com")
	var done faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &done); err != nil {
		t.Fatalf("get done: %v", err)
	}
	if done.Status.Phase != faberv1beta1.RunPhaseSucceeded || len(fc.prCalls) != 1 {
		t.Fatalf("expected Succeeded with 1 PR after quorum, got phase=%s prCalls=%d", done.Status.Phase, len(fc.prCalls))
	}
}

func TestDryRunSkipsApprovalPauseAndDefenseInDepthDiffGateOnResume(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-dry"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	dryRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-dry", UID: "uid-dry"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
			DryRun:        true,
		},
	}

	fc := &fakeForgeClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, dryRun)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}},
		ForgeFactory:    func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"fix","title":"Fix","summary":"patch"}`}},
		}),
		Now: fixedClock(now),
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: dryRun.Name}}); err != nil {
		t.Fatalf("dryrun reconcile: %v", err)
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: dryRun.Name}, &got); err != nil {
		t.Fatalf("get dryrun: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSucceeded || len(fc.prCalls) != 0 {
		t.Fatalf("expected Succeeded without pause or PR write in dryRun, got phase=%s prCalls=%d", got.Status.Phase, len(fc.prCalls))
	}

	// Defense-in-depth diff gate re-evaluated on resume blocks denied path (talos/**).
	badRunID := "run-bad-diff-resume"
	badRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "run-bad-diff",
			UID:       "uid-bad-diff",
			Annotations: map[string]string{
				faberv1beta1.AnnotationRunID:            badRunID,
				faberv1beta1.AnnotationApprovalDecision: "approved",
				faberv1beta1.AnnotationApprovalActor:    "ops@example.com",
			},
		},
		Spec:   faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
		Status: faberv1beta1.AutomationRunStatus{Phase: faberv1beta1.RunPhaseWaitingApproval, TranscriptRef: badRunID},
	}
	if err := cl.Create(context.Background(), badRun); err != nil {
		t.Fatalf("create badRun: %v", err)
	}
	blob := makeRawJSON(t, RunCheckpoint{
		Output:            []byte(`{"action":"fix","title":"Bad","summary":"patch"}`),
		MatchedRouteNames: []string{"pr"},
		Diff: &sandbox.DiffResult{
			Additions:    []sandbox.FileChange{{Path: "talos/controlplane.yaml", Content: []byte("foo: bar\n")}},
			ChangedFiles: 1,
			ChangedLines: 1,
		},
		StartedAt: now,
	})
	if err := st.CreateRun(context.Background(), &store.Run{ID: badRunID, Namespace: ns, Name: badRun.Name, PolicyName: auto.Name, Phase: string(faberv1beta1.RunPhaseWaitingApproval), StartedAt: now}); err != nil {
		t.Fatalf("create badRun store record: %v", err)
	}
	if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{RunID: badRunID, PolicyNamespace: ns, PolicyName: auto.Name, RepoName: repo.Name, CheckpointBlob: blob, Decision: store.ApprovalDecisionPending, RequiredApprovals: 1, ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("save badRun checkpoint: %v", err)
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: badRun.Name}}); err != nil {
		t.Fatalf("reconcile badRun: %v", err)
	}
	var gotBad faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: badRun.Name}, &gotBad); err != nil {
		t.Fatalf("get badRun: %v", err)
	}
	if gotBad.Status.Phase != faberv1beta1.RunPhaseFailed || len(fc.prCalls) != 0 {
		t.Fatalf("expected Failed and 0 PR calls when resume diff gate denies talos/**, got phase=%s prCalls=%d", gotBad.Status.Phase, len(fc.prCalls))
	}
}

func TestSyncPendingApprovalStatusPromotesStaleVerifyingToWaitingApproval(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	now := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stale-verifying-run",
			Namespace: "faber",
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "e2e-manifest-fix"},
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseVerifying,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&faberv1beta1.AutomationRun{}).WithObjects(run).Build()
	rec := &AutomationRunReconciler{Client: cl}
	cp := &store.Checkpoint{
		RunID:             "run-stale-verifying",
		PolicyNamespace:   "faber",
		PolicyName:        "e2e-manifest-fix",
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: 1,
		ExpiresAt:         now.Add(24 * time.Hour),
	}

	rec.syncPendingApprovalStatus(context.Background(), run, cp)

	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "stale-verifying-run"}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("phase = %s, want WaitingApproval", got.Status.Phase)
	}
	if got.Status.Approval == nil || got.Status.Approval.State != faberv1beta1.ApprovalStatePending {
		t.Fatalf("unexpected approval status: %+v", got.Status.Approval)
	}
}

func TestSyncPendingApprovalStatusHydratesFromCheckpoint(t *testing.T) {
	scheme := newTestScheme(t)
	now := time.Date(2026, 12, 3, 19, 42, 31, 0, time.UTC)
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "raced-pending-run", Namespace: "faber", Generation: 1},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "e2e-v140-k8s-action-rollback"},
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseRunning,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&faberv1beta1.AutomationRun{}).WithObjects(run).Build()
	rec := &AutomationRunReconciler{Client: cl}
	blob, err := json.Marshal(RunCheckpoint{
		Steps:  2,
		Output: json.RawMessage(`{"action":"k8s_action","summary":"restart error-app"}`),
		Usage: CheckpointUsage{
			InputTokens:  120,
			OutputTokens: 35,
			CostUSD:      0.0012,
		},
		Evidence: &faberv1beta1.EvidenceStatus{VerdictDigest: "sha256:deadbeef"},
	})
	if err != nil {
		t.Fatalf("marshal checkpoint: %v", err)
	}
	cp := &store.Checkpoint{
		RunID:             "run-raced-pending",
		PolicyNamespace:   "faber",
		PolicyName:        "e2e-v140-k8s-action-rollback",
		CheckpointBlob:    blob,
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: 1,
		ExpiresAt:         now.Add(24 * time.Hour),
	}

	rec.syncPendingApprovalStatus(context.Background(), run, cp)

	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "raced-pending-run"}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("phase = %s, want WaitingApproval", got.Status.Phase)
	}
	if got.Status.Steps != 2 {
		t.Fatalf("steps = %d, want 2", got.Status.Steps)
	}
	if got.Status.Usage == nil || got.Status.Usage.CostUSD == "" || got.Status.Usage.InputTokens != 120 {
		t.Fatalf("expected hydrated usage, got %+v", got.Status.Usage)
	}
	if got.Status.Output == nil || !strings.Contains(string(got.Status.Output.Raw), "restart error-app") {
		t.Fatalf("expected hydrated output, got %+v", got.Status.Output)
	}
	if got.Status.Evidence == nil || got.Status.Evidence.VerdictDigest != "sha256:deadbeef" {
		t.Fatalf("expected hydrated evidence, got %+v", got.Status.Evidence)
	}
}
