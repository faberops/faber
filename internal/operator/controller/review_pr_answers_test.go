package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/forge"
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
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Trust:          trustLevel,
		},
	}
	auto.Status.Trust = []faberv1beta1.ActionTrustStatus{
		{Action: "review-action", Earned: trustLevel},
	}

	repo := makeTestRepository(ns, "home-ops")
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
		ann[faberv1beta1.AnnotationPRCommand] = "@faber review"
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
