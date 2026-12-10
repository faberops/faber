package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func newPRReviewAnswerTestSetup(
	t *testing.T,
	reviewCfg *faberv1beta1.ReviewPRConfig,
	trustLevel faberv1beta1.TrustLevel,
	policyCeiling faberv1beta1.TrustLevel,
	llmClient llm.Client,
	runs ...*faberv1beta1.AutomationRun,
) (*AutomationRunReconciler, *fakeForgeClient) {
	t.Helper()

	const ns = "faber"
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme(t)
	st := newTestStore(t)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: ns},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review the pull request.",
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "route-review", When: `output.action == "review_pr"`, Action: "review-action"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:     "review-action",
					Kind:     faberv1beta1.ActionKindReviewPR,
					Ceiling:  faberv1beta1.TrustLevelAuto,
					ReviewPR: reviewCfg,
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "review-policy", Namespace: ns},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: policyCeiling},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-auto", Namespace: ns},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "demo-repo"}},
			Trust:          trustLevel,
		},
	}
	auto.Status.Trust = []faberv1beta1.ActionTrustStatus{
		{Action: "review-action", Earned: trustLevel},
	}

	repo := makeTestRepository(ns, "demo-repo")
	repo.Spec.Validator = nil

	k8sObjs := make([]client.Object, 0, 7+len(runs))
	k8sObjs = append(k8sObjs,
		makeLLMKeySecret(ns, "llm-secret"),
		makeDefaultLLMConnector(ns),
		repo,
		makeForgeSecret(ns),
		pb,
		tp,
		auto,
	)
	for _, r := range runs {
		k8sObjs = append(k8sObjs, r)
	}

	cl := newFakeClient(t, scheme, k8sObjs...)
	fc := &fakeForgeClient{}
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           scheme,
		Store:            st,
		Now:              fixedClock(now),
		LLMClientFactory: staticLLMFactory(llmClient),
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return fc, nil
		},
	}
	return rec, fc
}

func makePRReviewRun(name, sha string, fromComment bool) *faberv1beta1.AutomationRun {
	ann := map[string]string{
		faberv1beta1.AnnotationPRNumber:  "42",
		faberv1beta1.AnnotationPRHeadSHA: sha,
	}
	if fromComment {
		ann[faberv1beta1.AnnotationPRCommand] = "@faberops-bot review"
		ann[faberv1beta1.AnnotationPRCommandActor] = "maintainer"
	}
	return &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "faber",
			Annotations: ann,
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "pr-review-auto"},
			TriggerSource: "webhook",
			Input: &apiextensionsv1.JSON{
				Raw: []byte(`{"prNumber":42,"headSHA":"` + sha + `"}`),
			},
		},
	}
}

func TestControllerReviewPRNoopAndFailureDefaults(t *testing.T) {
	t.Parallel()

	t.Run("comment command noop posts COMMENT review and success status and deduplicates repeats", func(t *testing.T) {
		t.Parallel()
		const sha = "abcdef1234567890"
		r1 := makePRReviewRun("run-cmd-noop-1", sha, true)
		r2 := makePRReviewRun("run-cmd-noop-2", sha, true)
		llmClient := &scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","summary":"No policy or manifest issues found."}`},
				{Content: `{"action":"noop","summary":"No policy or manifest issues found."}`},
			},
		}
		rec, fc := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, r1, r2)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: r1.Name}}); err != nil {
			t.Fatalf("Reconcile r1: %v", err)
		}
		if len(fc.reviewCalls) != 1 {
			t.Fatalf("expected 1 review call after r1, got %d", len(fc.reviewCalls))
		}
		if fc.reviewCalls[0].Event != forge.ReviewEventComment {
			t.Fatalf("review event = %q, want COMMENT", fc.reviewCalls[0].Event)
		}
		if !strings.Contains(fc.reviewCalls[0].Body, "No findings at abcdef1") {
			t.Fatalf("review body missing short SHA header: %q", fc.reviewCalls[0].Body)
		}
		if !strings.Contains(fc.reviewCalls[0].Body, "No policy or manifest issues found.") {
			t.Fatalf("review body missing reason: %q", fc.reviewCalls[0].Body)
		}
		if len(fc.statusCalls) != 1 || fc.statusCalls[0].Context != "faber/review" || fc.statusCalls[0].State != forge.CommitStatusStateSuccess {
			t.Fatalf("unexpected status calls: %+v", fc.statusCalls)
		}

		// Repeat at the same head SHA: no second identical comment.
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: r2.Name}}); err != nil {
			t.Fatalf("Reconcile r2: %v", err)
		}
		if len(fc.reviewCalls) != 1 {
			t.Fatalf("expected no second identical review comment at same SHA, got %d", len(fc.reviewCalls))
		}
	})

	t.Run("automatic PR event noop posts only success status", func(t *testing.T) {
		t.Parallel()
		const sha = "1234567890abcdef"
		run := makePRReviewRun("run-auto-noop", sha, false)
		llmClient := &scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","summary":"Routine update looks clean."}`},
			},
		}
		rec, fc := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, run)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(fc.reviewCalls) != 0 || len(fc.commentCalls) != 0 {
			t.Fatalf("expected no review or comment for automatic PR event noop, got reviews=%d comments=%d", len(fc.reviewCalls), len(fc.commentCalls))
		}
		if len(fc.statusCalls) != 1 || fc.statusCalls[0].Context != "faber/review" || fc.statusCalls[0].State != forge.CommitStatusStateSuccess || fc.statusCalls[0].Description != "No findings" {
			t.Fatalf("unexpected status calls: %+v", fc.statusCalls)
		}
	})

	t.Run("failed PR event run posts error status with context deadline exceeded and no comment", func(t *testing.T) {
		t.Parallel()
		const sha = "deadbeef12345678"
		run := makePRReviewRun("run-auto-fail", sha, false)
		llmClient := &scriptLLMClient{
			onCall: func(context.Context, llm.Request) (*llm.Response, error) {
				return nil, context.DeadlineExceeded
			},
		}
		rec, fc := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, run)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(fc.statusCalls) != 1 || fc.statusCalls[0].Context != "faber/review" || fc.statusCalls[0].State != forge.CommitStatusStateError || !strings.Contains(fc.statusCalls[0].Description, "context deadline exceeded") {
			t.Fatalf("unexpected status calls on failure: %+v", fc.statusCalls)
		}
		if len(fc.commentCalls) != 0 || len(fc.reviewCalls) != 0 {
			t.Fatalf("expected no comments on automatic PR event failure, got comments=%d reviews=%d", len(fc.commentCalls), len(fc.reviewCalls))
		}
	})

	t.Run("failed comment command run posts error status and short comment with context deadline exceeded", func(t *testing.T) {
		t.Parallel()
		const sha = "deadbeef12345678"
		r1 := makePRReviewRun("run-cmd-fail-1", sha, true)
		r2 := makePRReviewRun("run-cmd-fail-2", sha, true)
		llmClient := &scriptLLMClient{
			onCall: func(context.Context, llm.Request) (*llm.Response, error) {
				return nil, context.DeadlineExceeded
			},
		}
		rec, fc := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, r1, r2)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: r1.Name}}); err != nil {
			t.Fatalf("Reconcile r1: %v", err)
		}
		if len(fc.statusCalls) != 1 || fc.statusCalls[0].State != forge.CommitStatusStateError || !strings.Contains(fc.statusCalls[0].Description, "context deadline exceeded") {
			t.Fatalf("unexpected status calls on failure: %+v", fc.statusCalls)
		}
		if len(fc.commentCalls) != 1 || !strings.Contains(fc.commentCalls[0].Body, "context deadline exceeded") {
			t.Fatalf("expected 1 failure comment with reason, got %+v", fc.commentCalls)
		}

		// Repeat at same head SHA: no second identical failure comment.
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: r2.Name}}); err != nil {
			t.Fatalf("Reconcile r2: %v", err)
		}
		if len(fc.commentCalls) != 1 {
			t.Fatalf("expected no second identical failure comment at same SHA, got %d", len(fc.commentCalls))
		}
	})

	t.Run("run with findings stays unchanged", func(t *testing.T) {
		t.Parallel()
		const sha = "feedface12345678"
		run := makePRReviewRun("run-findings", sha, true)
		llmClient := &scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"review_pr","verdict":"COMMENT","riskScore":2,"summary":"Missing resource limits.","comments":[{"path":"apps/web/deploy.yaml","line":10,"body":"Add memory limits."}]}`},
			},
		}
		rec, fc := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, run)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(fc.reviewCalls) != 1 || fc.reviewCalls[0].Event != forge.ReviewEventComment || len(fc.reviewCalls[0].Comments) != 1 {
			t.Fatalf("expected structured review with inline comment, got %+v", fc.reviewCalls)
		}
		if len(fc.statusCalls) != 1 || !strings.Contains(fc.statusCalls[0].Description, "risk 2/5") {
			t.Fatalf("unexpected status calls: %+v", fc.statusCalls)
		}
	})
}

func TestControllerReviewPROnNoFindingsConfig(t *testing.T) {
	t.Parallel()

	allowTrue := true
	allowFalse := false
	maxRisk1 := int32(1)

	t.Run("onNoFindings approve submits APPROVE when allowed", func(t *testing.T) {
		t.Parallel()
		run := makePRReviewRun("run-approve-ok", "aaaaaaa1234567", false)
		llmClient := &scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","riskScore":0,"summary":"Low risk patch."}`},
			},
		}
		cfg := &faberv1beta1.ReviewPRConfig{
			OnNoFindings:           faberv1beta1.ReviewPROnNoFindingsApprove,
			AllowApprove:           &allowTrue,
			MaxRiskScoreForApprove: &maxRisk1,
		}
		rec, fc := newPRReviewAnswerTestSetup(t, cfg, faberv1beta1.TrustLevelAuto, faberv1beta1.TrustLevelAuto, llmClient, run)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(fc.reviewCalls) != 1 || fc.reviewCalls[0].Event != forge.ReviewEventApprove {
			t.Fatalf("expected APPROVE review, got %+v", fc.reviewCalls)
		}
		if len(fc.statusCalls) != 1 || fc.statusCalls[0].State != forge.CommitStatusStateSuccess {
			t.Fatalf("expected success commit status, got %+v", fc.statusCalls)
		}
	})

	t.Run("onNoFindings approve falls back to COMMENT when allowApprove is false", func(t *testing.T) {
		t.Parallel()
		run := makePRReviewRun("run-approve-fallback", "bbbbbbb1234567", false)
		llmClient := &scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","riskScore":0,"summary":"Low risk patch."}`},
			},
		}
		cfg := &faberv1beta1.ReviewPRConfig{
			OnNoFindings:           faberv1beta1.ReviewPROnNoFindingsApprove,
			AllowApprove:           &allowFalse,
			MaxRiskScoreForApprove: &maxRisk1,
		}
		rec, fc := newPRReviewAnswerTestSetup(t, cfg, faberv1beta1.TrustLevelAuto, faberv1beta1.TrustLevelAuto, llmClient, run)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(fc.reviewCalls) != 1 || fc.reviewCalls[0].Event != forge.ReviewEventComment {
			t.Fatalf("expected fallback to COMMENT review, got %+v", fc.reviewCalls)
		}
	})

	t.Run("onNoFindings none posts nothing", func(t *testing.T) {
		t.Parallel()
		run := makePRReviewRun("run-none", "ccccccc1234567", true)
		llmClient := &scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","summary":"Clean."}`},
			},
		}
		cfg := &faberv1beta1.ReviewPRConfig{
			OnNoFindings: faberv1beta1.ReviewPROnNoFindingsNone,
		}
		rec, fc := newPRReviewAnswerTestSetup(t, cfg, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, run)

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(fc.reviewCalls) != 0 || len(fc.statusCalls) != 0 || len(fc.commentCalls) != 0 {
			t.Fatalf("expected nothing posted, got reviews=%d statuses=%d comments=%d", len(fc.reviewCalls), len(fc.statusCalls), len(fc.commentCalls))
		}
	})
}

type flakyReviewForge struct {
	*fakeForgeClient
	mu         sync.Mutex
	statusErr  error
	reviewErr  error
	commentErr error
}

func (f *flakyReviewForge) SetCommitStatus(ctx context.Context, req forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	f.mu.Lock()
	err := f.statusErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.fakeForgeClient.SetCommitStatus(ctx, req)
}

func (f *flakyReviewForge) CreatePRReview(ctx context.Context, req forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	f.mu.Lock()
	err := f.reviewErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.fakeForgeClient.CreatePRReview(ctx, req)
}

func (f *flakyReviewForge) FindPRAnswer(context.Context, int, string, bool) (bool, error) {
	// This fake fails before it writes, so recovery will not find an answer.
	return false, nil
}

func (f *flakyReviewForge) CommentOnPR(ctx context.Context, req forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	f.mu.Lock()
	err := f.commentErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.fakeForgeClient.CommentOnPR(ctx, req)
}

func TestControllerReviewPRUnmatchedRouteDoesNotPostNoFindings(t *testing.T) {
	t.Parallel()

	allowTrue := true
	maxRisk := int32(1)
	run := makePRReviewRun("run-unmatched-route", "9999aaaabbbbcccc", true)
	// Output action "escalate" matches neither review_pr nor noop.
	llmClient := &scriptLLMClient{
		responses: []*llm.Response{
			{Content: `{"action":"escalate","riskScore":0,"summary":"Needs human triage."}`},
		},
	}
	cfg := &faberv1beta1.ReviewPRConfig{
		AllowApprove:           &allowTrue,
		MaxRiskScoreForApprove: &maxRisk,
		OnNoFindings:           faberv1beta1.ReviewPROnNoFindingsApprove,
	}
	rec, fc := newPRReviewAnswerTestSetup(t, cfg, faberv1beta1.TrustLevelAuto, faberv1beta1.TrustLevelAuto, llmClient, run)

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(fc.reviewCalls) != 0 || len(fc.statusCalls) != 0 || len(fc.commentCalls) != 0 {
		t.Fatalf("unmatched non-noop route must not post no-findings status or approval, got reviews=%d statuses=%d comments=%d",
			len(fc.reviewCalls), len(fc.statusCalls), len(fc.commentCalls))
	}
}

func TestControllerReviewPRKillSwitchBlocksFailureReporting(t *testing.T) {
	t.Parallel()

	run := makePRReviewRun("run-kill-switch-fail", "deadbeef12345678", true)
	llmClient := &scriptLLMClient{
		onCall: func(context.Context, llm.Request) (*llm.Response, error) {
			return nil, context.DeadlineExceeded
		},
	}
	rec, fc := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, run)

	// Activate global kill switch right before failure reporting executes by
	// triggering it directly in the store and reconciling the failed run.
	if err := rec.Store.SetSystemPauseState(context.Background(), store.SystemPauseState{
		Paused: true,
		Reason: "emergency freeze",
	}); err != nil {
		t.Fatalf("SetSystemPauseState: %v", err)
	}

	run.Status.Phase = faberv1beta1.RunPhaseFailed
	run.Status.ReviewAnswer = &faberv1beta1.ReviewAnswerStatus{}
	if err := rec.reconcileReviewAnswer(context.Background(), run); err != nil {
		t.Fatalf("report failure under kill switch: %v", err)
	}
	if len(fc.statusCalls) != 0 || len(fc.commentCalls) != 0 || len(fc.reviewCalls) != 0 {
		t.Fatalf("expected zero forge writes under global kill switch, got statuses=%d comments=%d reviews=%d",
			len(fc.statusCalls), len(fc.commentCalls), len(fc.reviewCalls))
	}
}

func TestControllerReviewPRMultipleActionsResolution(t *testing.T) {
	t.Parallel()

	const ns = "faber"
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme(t)
	st := newTestStore(t)

	allowFalse := false
	allowTrue := true
	maxRisk := int32(1)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-review", Namespace: ns},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR.",
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "route-style", When: `output.action == "review_style"`, Action: "review-style"},
				{Name: "route-security", When: `output.action == "review_security"`, Action: "review-security"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "review-style",
					Kind:    faberv1beta1.ActionKindReviewPR,
					Ceiling: faberv1beta1.TrustLevelHITL,
					ReviewPR: &faberv1beta1.ReviewPRConfig{
						CommitStatusContext: "faber/style",
						AllowApprove:        &allowFalse,
						OnNoFindings:        faberv1beta1.ReviewPROnNoFindingsNone,
					},
				},
				{
					Name:    "review-security",
					Kind:    faberv1beta1.ActionKindReviewPR,
					Ceiling: faberv1beta1.TrustLevelAuto,
					ReviewPR: &faberv1beta1.ReviewPRConfig{
						CommitStatusContext:    "faber/security",
						AllowApprove:           &allowTrue,
						MaxRiskScoreForApprove: &maxRisk,
						OnNoFindings:           faberv1beta1.ReviewPROnNoFindingsComment,
					},
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-policy", Namespace: ns},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-auto", Namespace: ns},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "demo-repo"}},
			Trust:          faberv1beta1.TrustLevelAuto,
			Parameters: map[string]string{
				"reviewAction": "review-security",
			},
		},
	}
	auto.Status.Trust = []faberv1beta1.ActionTrustStatus{
		{Action: "review-style", Earned: faberv1beta1.TrustLevelHITL},
		{Action: "review-security", Earned: faberv1beta1.TrustLevelAuto},
	}
	repo := makeTestRepository(ns, "demo-repo")
	repo.Spec.Validator = nil

	noopRun := makePRReviewRun("run-multi-noop", "1111aaaa2222bbbb", false)
	noopRun.Spec.AutomationRef.Name = auto.Name
	failRun := makePRReviewRun("run-multi-fail", "3333cccc4444dddd", true)
	failRun.Spec.AutomationRef.Name = auto.Name

	ambiguousRun := makePRReviewRun("run-multi-ambiguous", "5555eeee6666ffff", true)
	ambiguousRun.Spec.AutomationRef.Name = auto.Name
	cl := newFakeClient(t, scheme,
		makeLLMKeySecret(ns, "llm-secret"),
		makeDefaultLLMConnector(ns),
		repo,
		makeForgeSecret(ns),
		pb,
		tp,
		auto,
		noopRun,
		failRun,
		ambiguousRun,
	)
	fc := &fakeForgeClient{}
	llmCallIdx := 0
	llmClient := &scriptLLMClient{
		onCall: func(context.Context, llm.Request) (*llm.Response, error) {
			llmCallIdx++
			if llmCallIdx == 1 {
				return &llm.Response{Content: `{"action":"noop","reviewAction":"review-style","summary":"No security issues."}`}, nil
			}
			return nil, context.DeadlineExceeded
		},
	}
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           scheme,
		Store:            st,
		Now:              fixedClock(now),
		LLMClientFactory: staticLLMFactory(llmClient),
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return fc, nil
		},
	}

	// The Automation's selection beats the conflicting model output and stays
	// bound to the run even if an operator changes the setting before a retry.
	ctx := t.Context()
	noopReq := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(noopRun)}
	factory := rec.ForgeFactory
	forgeErr := errors.New("temporary forge outage")
	rec.ForgeFactory = func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return nil, forgeErr }
	if _, err := rec.Reconcile(ctx, noopReq); !errors.Is(err, forgeErr) {
		t.Fatalf("expected retryable forge error, got %v", err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(auto), auto); err != nil {
		t.Fatal(err)
	}
	auto.Spec.Parameters["reviewAction"] = "review-style"
	if err := cl.Update(ctx, auto); err != nil {
		t.Fatal(err)
	}
	rec.ForgeFactory = factory
	if _, err := rec.Reconcile(ctx, noopReq); err != nil {
		t.Fatalf("Reconcile noop: %v", err)
	}
	auto.Spec.Parameters["reviewAction"] = "review-security"
	if err := cl.Update(ctx, auto); err != nil {
		t.Fatal(err)
	}
	if len(fc.reviewCalls) != 1 || fc.reviewCalls[0].Event != forge.ReviewEventComment {
		t.Fatalf("expected COMMENT review from review-security action, got %+v", fc.reviewCalls)
	}
	if len(fc.statusCalls) != 1 || fc.statusCalls[0].Context != "faber/security" || fc.statusCalls[0].State != forge.CommitStatusStateSuccess {
		t.Fatalf("expected faber/security success status, got %+v", fc.statusCalls)
	}

	// 2. Failed run must also report under faber/security, NOT faber/style.
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: failRun.Name}}); err != nil {
		t.Fatalf("Reconcile fail: %v", err)
	}
	if len(fc.statusCalls) != 2 || fc.statusCalls[1].Context != "faber/security" || fc.statusCalls[1].State != forge.CommitStatusStateError {
		t.Fatalf("expected faber/security error status, got %+v", fc.statusCalls)
	}
	if len(fc.commentCalls) != 1 || !strings.Contains(fc.commentCalls[0].Body, "context deadline exceeded") {
		t.Fatalf("expected failure comment, got %+v", fc.commentCalls)
	}

	// With two routed actions and no authoritative selection, do not report
	// against an arbitrary branch-protection context.
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(auto), auto); err != nil {
		t.Fatal(err)
	}
	delete(auto.Spec.Parameters, "reviewAction")
	if err := cl.Update(context.Background(), auto); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ambiguousRun)}); err != nil {
		t.Fatal(err)
	}
	if len(fc.statusCalls) != 2 || len(fc.commentCalls) != 1 {
		t.Fatalf("ambiguous run posted against an arbitrary action: %+v", fc.statusCalls)
	}

}

func TestControllerReviewPRCrossRepoAndDurableRestartDedup(t *testing.T) {
	t.Parallel()

	const ns = "faber"
	const sha = "abcd1234ef567890"
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dbPath := filepath.Join(t.TempDir(), "review-dedup.db")

	st1, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	scheme := newTestScheme(t)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: ns},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "review-action", Kind: faberv1beta1.ActionKindReviewPR, Ceiling: faberv1beta1.TrustLevelHITL, ReviewPR: &faberv1beta1.ReviewPRConfig{}},
			},
		},
		Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "review-policy", Namespace: ns},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelHITL},
	}

	repoA := makeTestRepository(ns, "repo-a")
	repoA.Spec.Forge.Repo = "repo-a"
	repoA.Spec.Validator = nil
	repoB := makeTestRepository(ns, "repo-b")
	repoB.Spec.Forge.Repo = "repo-b"
	repoB.Spec.Validator = nil

	autoA := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "auto-a", Namespace: ns},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repoA.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	autoB := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "auto-b", Namespace: ns},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repoB.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	runA1 := makePRReviewRun("run-a-1", sha, true)
	runA1.Spec.AutomationRef.Name = autoA.Name
	runB1 := makePRReviewRun("run-b-1", sha, true)
	runB1.Spec.AutomationRef.Name = autoB.Name
	runA2 := makePRReviewRun("run-a-2", sha, true)
	runA2.Spec.AutomationRef.Name = autoA.Name

	cl := newFakeClient(t, scheme,
		makeLLMKeySecret(ns, "llm-secret"),
		makeDefaultLLMConnector(ns),
		repoA, repoB,
		makeForgeSecret(ns),
		pb, tp, autoA, autoB,
		runA1, runB1, runA2,
	)

	fcA := &fakeForgeClient{}
	fcB := &fakeForgeClient{}
	forgeFactory := func(_ context.Context, r *faberv1beta1.Repository) (forge.Forge, error) {
		if r.Name == repoB.Name {
			return fcB, nil
		}
		return fcA, nil
	}

	rec1 := &AutomationRunReconciler{
		Client: cl,
		Scheme: scheme,
		Store:  st1,
		Now:    fixedClock(now),
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","summary":"Clean."}`},
				{Content: `{"action":"noop","summary":"Clean."}`},
			},
		}),
		ForgeFactory: forgeFactory,
	}

	// Same PR #42, same SHA, same summary on repo-a and repo-b: BOTH must post.
	if _, err := rec1.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runA1.Name}}); err != nil {
		t.Fatalf("Reconcile runA1: %v", err)
	}
	if _, err := rec1.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runB1.Name}}); err != nil {
		t.Fatalf("Reconcile runB1: %v", err)
	}
	if len(fcA.reviewCalls) != 1 || len(fcB.reviewCalls) != 1 {
		t.Fatalf("expected 1 review per repo, got repoA=%d repoB=%d", len(fcA.reviewCalls), len(fcB.reviewCalls))
	}

	// Simulate controller restart by closing and reopening SQLite + constructing a new reconciler.
	if err := st1.Close(); err != nil {
		t.Fatalf("Close st1: %v", err)
	}
	st2, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: dbPath})
	if err != nil {
		t.Fatalf("Reopen SQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st2.Close(); err != nil {
			t.Error(err)
		}
	})

	rec2 := &AutomationRunReconciler{
		Client: cl,
		Scheme: scheme,
		Store:  st2,
		Now:    fixedClock(now),
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{
				{Content: `{"action":"noop","summary":"Clean."}`},
			},
		}),
		ForgeFactory: forgeFactory,
	}
	if _, err := rec2.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runA2.Name}}); err != nil {
		t.Fatalf("Reconcile runA2 after restart: %v", err)
	}
	if len(fcA.reviewCalls) != 1 {
		t.Fatalf("expected no duplicate comment on repo-a after controller restart, got %d", len(fcA.reviewCalls))
	}
}

func TestControllerReviewPRDeliveryRetryAndSanitizedFailure(t *testing.T) {
	t.Parallel()

	const ns = "faber"
	const sha = "feedface12345678"
	run := makePRReviewRun("run-transient-fail", sha, true)
	rawErr := errors.New("Post https://internal-llm.corp.local/v1: Bearer sk-secret-token-999 failed")
	llmClient := &scriptLLMClient{
		onCall: func(context.Context, llm.Request) (*llm.Response, error) {
			return nil, rawErr
		},
	}
	rec, baseFC := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, llmClient, run)

	flaky := &flakyReviewForge{fakeForgeClient: baseFC}
	forgeInitErr := errors.New("temporary forge init failure")
	rec.ForgeFactory = func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
		if forgeInitErr != nil {
			return nil, forgeInitErr
		}
		return flaky, nil
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}

	// Attempt 1: forge init fails. Run MUST still be in terminal Failed phase,
	// with raw error kept in run.Status.Error, and Reconcile returns an error to retry.
	if _, err := rec.Reconcile(context.Background(), req); err == nil {
		t.Fatalf("expected error on attempt 1 when forge init fails")
	}
	var got faberv1beta1.AutomationRun
	if err := rec.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("Get run after attempt 1: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if !strings.Contains(got.Status.Error, "internal-llm.corp.local") {
		t.Fatalf("expected detailed error retained in AutomationRun.status.error, got %q", got.Status.Error)
	}
	if got.Status.ReviewAnswer == nil || got.Status.ReviewAnswer.Complete {
		t.Fatalf("expected pending delivery status after forge init failure")
	}

	// Attempt 2: forge init succeeds, status succeeds, but comment fails.
	forgeInitErr = nil
	flaky.commentErr = errors.New("temporary comment 502")
	if _, err := rec.Reconcile(context.Background(), req); err == nil {
		t.Fatalf("expected error on attempt 2 when comment fails")
	}
	if len(baseFC.statusCalls) != 1 || len(baseFC.commentCalls) != 0 {
		t.Fatalf("expected 1 status and 0 comments after attempt 2, got statuses=%d comments=%d", len(baseFC.statusCalls), len(baseFC.commentCalls))
	}

	// Attempt 3: comment succeeds; status must NOT be re-posted, and pending annotation is cleared.
	flaky.commentErr = nil
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile attempt 3: %v", err)
	}
	if len(baseFC.statusCalls) != 1 {
		t.Fatalf("expected status NOT re-posted on retry, got %d status calls", len(baseFC.statusCalls))
	}
	if len(baseFC.commentCalls) != 1 {
		t.Fatalf("expected 1 failure comment after retry, got %d", len(baseFC.commentCalls))
	}
	if strings.Contains(baseFC.statusCalls[0].Description, "sk-secret") || strings.Contains(baseFC.commentCalls[0].Body, "sk-secret") {
		t.Fatalf("raw secret/URL leaked to forge: status=%q comment=%q", baseFC.statusCalls[0].Description, baseFC.commentCalls[0].Body)
	}
	if err := rec.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("Get run after attempt 3: %v", err)
	}
	if got.Status.ReviewAnswer == nil || !got.Status.ReviewAnswer.Complete {
		t.Fatalf("expected completed delivery, got %+v", got.Status.ReviewAnswer)
	}

	// Also verify no-findings delivery retries only the missing part while keeping RunPhaseSucceeded.
	noopRun := makePRReviewRun("run-transient-noop", "cafebabe12345678", true)
	noopLLM := &scriptLLMClient{
		responses: []*llm.Response{
			{Content: `{"action":"noop","summary":"No issues found."}`},
		},
	}
	noopRec, noopBaseFC := newPRReviewAnswerTestSetup(t, &faberv1beta1.ReviewPRConfig{}, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, noopLLM, noopRun)
	noopFlaky := &flakyReviewForge{fakeForgeClient: noopBaseFC, reviewErr: errors.New("temporary review 503")}
	noopRec.ForgeFactory = func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
		return noopFlaky, nil
	}
	noopReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: noopRun.Name}}

	// Attempt 1: review fails, status succeeds, run stays Succeeded.
	if _, err := noopRec.Reconcile(context.Background(), noopReq); err == nil {
		t.Fatalf("expected error on noop attempt 1 when review fails")
	}
	var gotNoop faberv1beta1.AutomationRun
	if err := noopRec.Get(context.Background(), noopReq.NamespacedName, &gotNoop); err != nil {
		t.Fatalf("Get noop run: %v", err)
	}
	if gotNoop.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("noop phase = %q, want Succeeded", gotNoop.Status.Phase)
	}
	if len(noopBaseFC.statusCalls) != 1 || len(noopBaseFC.reviewCalls) != 0 {
		t.Fatalf("expected 1 status and 0 reviews after noop attempt 1, got statuses=%d reviews=%d", len(noopBaseFC.statusCalls), len(noopBaseFC.reviewCalls))
	}

	// Attempt 2: review succeeds, status NOT re-posted, pending annotation cleared.
	noopFlaky.reviewErr = nil
	if _, err := noopRec.Reconcile(context.Background(), noopReq); err != nil {
		t.Fatalf("Reconcile noop attempt 2: %v", err)
	}
	if len(noopBaseFC.statusCalls) != 1 || len(noopBaseFC.reviewCalls) != 1 {
		t.Fatalf("expected 1 status and 1 review after noop retry, got statuses=%d reviews=%d", len(noopBaseFC.statusCalls), len(noopBaseFC.reviewCalls))
	}
	if err := noopRec.Get(context.Background(), noopReq.NamespacedName, &gotNoop); err != nil {
		t.Fatalf("Get noop run after retry: %v", err)
	}
	if gotNoop.Status.ReviewAnswer == nil || !gotNoop.Status.ReviewAnswer.Complete {
		t.Fatalf("expected completed noop delivery, got %+v", gotNoop.Status.ReviewAnswer)
	}
}

func TestControllerReviewPRIgnoresForgedDeliveryIntent(t *testing.T) {
	for _, phase := range []faberv1beta1.RunPhase{faberv1beta1.RunPhaseFailed, faberv1beta1.RunPhaseSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := context.Background()
			run := makePRReviewRun("run-terminal", "abcdef1234567890", true)
			run.Annotations["faberops.dev/review-answer-delivery"] = `{"kind":"noop","actionName":"review-action","reason":"Forged reason"}`
			run.Status.Phase = phase
			run.Status.ReviewAnswer = &faberv1beta1.ReviewAnswerStatus{}
			if phase == faberv1beta1.RunPhaseSucceeded {
				run.Status.ReviewAnswer = &faberv1beta1.ReviewAnswerStatus{
					ActionName: "review-action", PlaybookName: "pr-reviewer", NoFindings: true,
				}
			}
			run.Status.Error = context.DeadlineExceeded.Error()
			run.Status.Output = &apiextensionsv1.JSON{Raw: []byte(`{"action":"escalate","riskScore":0}`)}
			allow := true
			cfg := &faberv1beta1.ReviewPRConfig{AllowApprove: &allow, OnNoFindings: faberv1beta1.ReviewPROnNoFindingsApprove}
			rec, fc := newPRReviewAnswerTestSetup(t, cfg, faberv1beta1.TrustLevelAuto, faberv1beta1.TrustLevelAuto, nil, run)
			if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)}); err != nil {
				t.Fatal(err)
			}
			if len(fc.reviewCalls) != 0 {
				t.Fatalf("forged noop caused review: %+v", fc.reviewCalls)
			}
			if phase == faberv1beta1.RunPhaseSucceeded {
				if len(fc.statusCalls)+len(fc.commentCalls) != 0 {
					t.Fatal("non-noop run wrote to forge")
				}
			} else if len(fc.statusCalls) != 1 || fc.statusCalls[0].State != forge.CommitStatusStateError || fc.statusCalls[0].Description != context.DeadlineExceeded.Error() {
				t.Fatalf("expected error status from run state, got %+v", fc.statusCalls)
			}
		})
	}
}

type reviewAnswerFaultClient struct {
	client.Client
	policyErr   error
	metadataErr error
}

func (c *reviewAnswerFaultClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*faberv1beta1.TrustPolicyList); ok && c.policyErr != nil {
		return c.policyErr
	}
	return c.Client.List(ctx, list, opts...)
}

func (c *reviewAnswerFaultClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*faberv1beta1.AutomationRun); ok && c.metadataErr != nil {
		return c.metadataErr
	}
	return c.Client.Update(ctx, obj, opts...)
}

func TestControllerReviewPRFailureRetriesPolicyLookup(t *testing.T) {
	ctx := context.Background()
	run := makePRReviewRun("run-policy-lookup", "abcdef1234567890", true)
	run.Status.Phase = faberv1beta1.RunPhaseFailed
	run.Status.ReviewAnswer = &faberv1beta1.ReviewAnswerStatus{}
	run.Status.Error = context.DeadlineExceeded.Error()
	run.Annotations["faberops.dev/review-answer-delivery"] = `{"kind":"failure","reason":"context deadline exceeded"}`
	rec, fc := newPRReviewAnswerTestSetup(t, nil, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, nil, run)
	lookupErr := errors.New("temporary TrustPolicy list error")
	cl := &reviewAnswerFaultClient{Client: rec.Client, policyErr: lookupErr}
	rec.Client = cl
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)}
	_, err := rec.Reconcile(ctx, req)
	if len(fc.statusCalls)+len(fc.commentCalls) != 0 || !errors.Is(err, lookupErr) {
		t.Fatalf("unknown policy must block writes and retry, got statuses=%d comments=%d err=%v", len(fc.statusCalls), len(fc.commentCalls), err)
	}
	cl.policyErr = nil
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if len(fc.statusCalls) != 1 || len(fc.commentCalls) != 1 {
		t.Fatalf("expected failure answer after policy recovery, got statuses=%d comments=%d", len(fc.statusCalls), len(fc.commentCalls))
	}
}

func TestControllerReviewPRDeliverySurvivesUnavailableMetadataUpdate(t *testing.T) {
	ctx := context.Background()
	run := makePRReviewRun("run-metadata-conflict", "abcdef1234567890", true)
	model := &scriptLLMClient{onCall: func(context.Context, llm.Request) (*llm.Response, error) {
		return nil, context.DeadlineExceeded
	}}
	rec, fc := newPRReviewAnswerTestSetup(t, nil, faberv1beta1.TrustLevelHITL, faberv1beta1.TrustLevelHITL, model, run)
	rec.Client = &reviewAnswerFaultClient{Client: rec.Client, metadataErr: errors.New("AutomationRun metadata update unavailable")}
	forgeErr := errors.New("forge temporarily unavailable")
	factory := rec.ForgeFactory
	rec.ForgeFactory = func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return nil, forgeErr }
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)}
	if _, err := rec.Reconcile(ctx, req); !errors.Is(err, forgeErr) {
		t.Fatalf("expected retryable forge error, got %v", err)
	}
	if err := rec.Get(ctx, req.NamespacedName, run); err != nil || run.Status.Phase != faberv1beta1.RunPhaseFailed {
		t.Fatalf("expected terminal failure, got %q, err=%v", run.Status.Phase, err)
	}
	rec.ForgeFactory = factory
	for range 2 {
		if _, err := rec.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if len(fc.statusCalls) != 1 || len(fc.commentCalls) != 1 {
		t.Fatalf("expected exactly one answer without metadata writes, got statuses=%d comments=%d", len(fc.statusCalls), len(fc.commentCalls))
	}
}

func TestControllerReviewPRNoFindingsRetryPreservesExecutionVeto(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	run := makePRReviewRun("run-noop-veto", "abcdef1234567890", true)
	run.Status.Phase = faberv1beta1.RunPhaseSucceeded
	run.Status.Output = &apiextensionsv1.JSON{Raw: []byte(`{"action":"noop","riskScore":0,"summary":"Clean."}`)}
	allow := true
	cfg := &faberv1beta1.ReviewPRConfig{AllowApprove: &allow, OnNoFindings: faberv1beta1.ReviewPROnNoFindingsApprove}
	rec, fc := newPRReviewAnswerTestSetup(t, cfg, faberv1beta1.TrustLevelAuto, faberv1beta1.TrustLevelAuto, nil, run)
	var auto faberv1beta1.Automation
	if err := rec.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AutomationRef.Name}, &auto); err != nil {
		t.Fatal(err)
	}
	pb, err := loadAutomationPlaybook(ctx, rec.Client, &auto)
	if err != nil {
		t.Fatal(err)
	}
	_, run.Status.Evidence = buildTier0Evidence("inputs", "model", nil, false, run.Status.Output.Raw, rec.Now())
	bindNoFindingsAnswer(routeDispatchOptions{
		Run:      run,
		Resolved: &ResolvedAutomation{Automation: &auto, Playbook: pb},
		Output:   run.Status.Output.Raw,
		Tier1:    &Tier1ExecutionResult{Diff: &sandbox.DiffResult{UnifiedDiff: "+kind: CustomResourceDefinition"}},
	})
	if err := rec.Status().Update(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)}); err != nil {
		t.Fatal(err)
	}
	if len(fc.reviewCalls) != 1 || fc.reviewCalls[0].Event != forge.ReviewEventComment {
		t.Fatalf("execution veto must survive when only terminal status is available, got %+v", fc.reviewCalls)
	}
}
