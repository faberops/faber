package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestControllerPRSettleDebounceRequeuesUntilDeadline(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	deadline := now.Add(15 * time.Minute)

	llmSecret := makeLLMKeySecret("faber", "llm-secret")
	llmConn := makeDefaultLLMConnector("faber")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR.",
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-auto", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "pr-reviewer"},
			Trust:       faberv1beta1.TrustLevelHITL,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-run-settle",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1beta1.AnnotationPRNumber:      "42",
				faberv1beta1.AnnotationPRHeadSHA:     "sha-debounce",
				faberv1beta1.AnnotationPRSettleUntil: deadline.Format(time.RFC3339Nano),
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "pr-review-auto"},
			TriggerSource: "webhook",
			DedupeKey:     "pr-42",
		},
	}

	k8sClient := newFakeClient(t, scheme, llmSecret, llmConn, pb, auto, run)
	rec := &AutomationRunReconciler{
		Client: k8sClient,
		Scheme: scheme,
		Now:    func() time.Time { return now },
	}

	res, err := rec.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pr-run-settle"},
	})
	if err != nil {
		t.Fatalf("Reconcile settling PR run: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected positive RequeueAfter during PR settle debounce, got %s", res.RequeueAfter)
	}

	var updated faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "pr-run-settle"}, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseSettling {
		t.Fatalf("phase = %q, want Settling", updated.Status.Phase)
	}
}

func TestControllerPreCheckShortCircuitPostsSkippedCommitStatus(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"skip":true}`)); err != nil {
			t.Errorf("write health response: %v", err)
		}
	}))
	defer healthSrv.Close()

	httpConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-filter", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type: faberv1beta1.ConnectorTypeWebhook,
			URL:  healthSrv.URL,
		},
	}
	llmSecret := makeLLMKeySecret("faber", "llm-secret")
	llmConn := makeDefaultLLMConnector("faber")
	repo := makeTestRepository("faber", "home-ops")
	forgeSecret := makeForgeSecret("faber")

	postSkipped := true
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR.",
			PreChecks: []faberv1beta1.PlaybookPreCheck{
				{
					Name: "skip-routine",
					Connector: &faberv1beta1.ConnectorPreCheck{
						ConnectorType: faberv1beta1.ConnectorTypeWebhook,
						ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: "pr-filter"},
						Query:         "/check",
						PassWhen:      "statusCode == 200",
					},
				},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "review",
					Kind:    faberv1beta1.ActionKindReviewPR,
					Ceiling: faberv1beta1.TrustLevelHITL,
					ReviewPR: &faberv1beta1.ReviewPRConfig{
						PostSkippedStatus:   &postSkipped,
						CommitStatusContext: "faber/review",
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-auto", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "pr-reviewer"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			ConnectorRefs:  []faberv1beta1.LocalObjectRef{{Name: "pr-filter"}, {Name: "default-llm"}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-run-precheck-skip",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1beta1.AnnotationPRNumber:  "88",
				faberv1beta1.AnnotationPRHeadSHA: "sha-precheck-88",
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "pr-review-auto"},
			TriggerSource: "webhook",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"prNumber":88,"headSHA":"sha-precheck-88"}`)},
		},
	}

	k8sClient := newFakeClient(t, scheme, httpConn, llmSecret, llmConn, repo, forgeSecret, pb, auto, run)
	fc := &fakeForgeClient{}
	llmStub := &scriptLLMClient{}

	rec := &AutomationRunReconciler{
		Client:     k8sClient,
		Scheme:     scheme,
		HTTPClient: healthSrv.Client(),
		Now:        func() time.Time { return now },
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return fc, nil
		},
		LLMClientFactory: staticLLMFactory(llmStub),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pr-run-precheck-skip"},
	}); err != nil {
		t.Fatalf("Reconcile precheck short-circuit: %v", err)
	}
	if llmStub.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls on preCheck short-circuit, got %d", llmStub.CallCount())
	}
	if len(fc.statusCalls) != 1 {
		t.Fatalf("expected 1 skipped commit status call, got %d", len(fc.statusCalls))
	}
	if fc.statusCalls[0].SHA != "sha-precheck-88" ||
		fc.statusCalls[0].Context != "faber/review" ||
		fc.statusCalls[0].State != forge.CommitStatusStateSuccess ||
		fc.statusCalls[0].Description != "skipped" {
		t.Fatalf("unexpected precheck skipped commit status: %+v", fc.statusCalls[0])
	}
}

func TestControllerReviewPRWithReleaseNotesMountAndFaberFixHITLPushToPR(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := newTestScheme(t)
	st := newTestStore(t)
	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)

	llmSecret := makeLLMKeySecret("faber", "llm-secret")
	llmConn := makeDefaultLLMConnector("faber")
	llmConn.Spec.Config["verifierModel"] = "openai/gpt-6.2-sol"
	repo := makeTestRepository("faber", "home-ops")
	repo.Spec.Validator.SandboxTemplateRef = &faberv1beta1.ObjectRef{Name: "faber-validator-gitops"}
	forgeSecret := makeForgeSecret("faber")

	allowApprove := true
	maxRisk := int32(1)
	reqVal := true
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR or fix issues.",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{
					Required: &reqVal,
					Variant:  "gitops",
				},
			},
			Evidence: &faberv1beta1.EvidenceFetchConfig{
				FetchReleaseNotes: true,
				AllowedHosts:      []string{"api.github.com"},
				MaxBytes:          65536,
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "route-review", When: `output.action == "review_pr"`, Action: "review-action"},
				{Name: "route-fix", When: `output.action == "push_to_pr"`, Action: "fix-action"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "review-action",
					Kind:    faberv1beta1.ActionKindReviewPR,
					Ceiling: faberv1beta1.TrustLevelHITL,
					ReviewPR: &faberv1beta1.ReviewPRConfig{
						CommitStatusContext:    "faber/review",
						AllowApprove:           &allowApprove,
						MaxRiskScoreForApprove: &maxRisk,
					},
				},
				{
					Name:           "fix-action",
					Kind:           faberv1beta1.ActionKindPushToPR,
					Ceiling:        faberv1beta1.TrustLevelHITL,
					AllowedAuthors: []string{"renovate[bot]", "janpuc"},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-auto", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "pr-reviewer"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	reviewRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-review-run-1",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1beta1.AnnotationPRNumber:  "42",
				faberv1beta1.AnnotationPRHeadSHA: "sha-review-42",
				faberv1beta1.AnnotationPRHeadRef: "renovate/cert-manager-1.17.0",
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "pr-review-auto"},
			TriggerSource: "webhook",
			Input: &apiextensionsv1.JSON{
				Raw: []byte(`{"prNumber":42,"headSHA":"sha-review-42","headRef":"renovate/cert-manager-1.17.0","releaseNotes":{"owner":"cert-manager","repo":"cert-manager","fromTag":"v1.16.0","toTag":"v1.17.0"}}`),
			},
		},
	}

	fixRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-fix-run-1",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1beta1.AnnotationPRNumber:       "42",
				faberv1beta1.AnnotationPRHeadSHA:      "sha-review-42",
				faberv1beta1.AnnotationPRHeadRef:      "renovate/cert-manager-1.17.0",
				faberv1beta1.AnnotationPRCommand:      "@faberops-bot fix",
				faberv1beta1.AnnotationPRCommandActor: "janpuc",
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "pr-review-auto"},
			TriggerSource: "webhook",
			Input: &apiextensionsv1.JSON{
				Raw: []byte(`{"prNumber":42,"headSHA":"sha-review-42","headRef":"renovate/cert-manager-1.17.0","branch":"renovate/cert-manager-1.17.0","mode":"fix","requestedAction":"push_to_pr"}`),
			},
		},
	}

	k8sClient := newFakeClient(t, scheme, llmSecret, llmConn, repo, forgeSecret, pb, auto, reviewRun, fixRun)
	fc := &fakeForgeClient{}
	var capturedBundle *sandbox.RepoBundle

	// Run 1: review_pr mounts release notes read-only, runs cross-vendor verifier, and posts COMMENT + commit status under HITL.
	reviewLLM := &scriptLLMClient{
		responses: []*llm.Response{
			{
				Model:   "deepseek-v4.1-flash",
				Content: `{"action":"review_pr","verdict":"APPROVE","riskScore":1,"summary":"Rendered flate diff is clean.","comments":[{"path":"kubernetes/apps/cert-manager/helmrelease.yaml","line":14,"body":"Chart version bump matches upstream release notes."}]}`,
			},
			{
				Model:   "openai/gpt-6.2-sol",
				Content: `{"approved":true,"summary":"Cross-vendor verifier agrees: no breaking changes.","issues":[]}`,
			},
		},
	}

	recReview := &AutomationRunReconciler{
		Client: k8sClient,
		Scheme: scheme,
		Store:  st,
		Now:    func() time.Time { return now },
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return fc, nil
		},
		ReleaseNotesFetcher: func(_ context.Context, req forge.ReleaseNotesRequest) (*forge.ReleaseNotes, error) {
			return &forge.ReleaseNotes{
				Owner:   req.Owner,
				Repo:    req.Repo,
				FromTag: req.FromTag,
				ToTag:   req.ToTag,
				Releases: []forge.ReleaseNote{
					{Tag: "v1.17.0", Name: "v1.17.0", Body: "No breaking helm value changes."},
				},
			}, nil
		},
		SandboxFactory: func(_ context.Context, req SandboxBuildRequest) (runner.SandboxProvider, error) {
			capturedBundle = req.RepoBundle
			return &fakeSandboxProvider{
				session: &fakeTier1Session{
					claimName: "claim-review-1",
					diff:      &sandbox.DiffResult{},
					validation: &sandbox.ValidationResult{
						Passed: true,
						Log:    "flate + kubeconform ok",
					},
				},
			}, nil
		},
		LLMClientFactory: staticLLMFactory(reviewLLM),
	}

	if _, err := recReview.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pr-review-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile review_pr run: %v", err)
	}

	if capturedBundle == nil || len(capturedBundle.ReadOnlyContextFiles["release-notes.md"]) == 0 {
		t.Fatalf("expected release-notes.md mounted on SandboxBuildRequest.RepoBundle, got %+v", capturedBundle)
	}
	if !strings.Contains(string(capturedBundle.ReadOnlyContextFiles["release-notes.md"]), "No breaking helm value changes.") {
		t.Fatalf("unexpected mounted release-notes.md content:\n%s", string(capturedBundle.ReadOnlyContextFiles["release-notes.md"]))
	}
	if len(fc.fetchedRefs) == 0 || fc.fetchedRefs[0] != "renovate/cert-manager-1.17.0" {
		t.Fatalf("expected PR headRef checked out into sandbox, got refs=%v", fc.fetchedRefs)
	}
	if len(fc.reviewCalls) != 1 {
		t.Fatalf("expected 1 PR review posted, got %d", len(fc.reviewCalls))
	}
	if fc.reviewCalls[0].Event != forge.ReviewEventComment {
		t.Fatalf("HITL must downgrade APPROVE to COMMENT, got %q", fc.reviewCalls[0].Event)
	}
	if len(fc.reviewCalls[0].Comments) != 1 || fc.reviewCalls[0].Comments[0].Line != 14 {
		t.Fatalf("expected inline diff comment preserved, got %+v", fc.reviewCalls[0].Comments)
	}
	if len(fc.statusCalls) != 1 || fc.statusCalls[0].Context != "faber/review" || fc.statusCalls[0].State != forge.CommitStatusStateSuccess {
		t.Fatalf("expected faber/review success commit status, got %+v", fc.statusCalls)
	}

	// Run 2: @faberops-bot fix produces a validated diff and pauses in WaitingApproval under HITL before push_to_pr.
	fixLLM := &scriptLLMClient{
		responses: []*llm.Response{
			{
				Model:   "deepseek-v4.1-flash",
				Content: `{"action":"push_to_pr","title":"Fix deprecated Helm value","summary":"Migrated deprecated value key for cert-manager v1.17.0."}`,
			},
			{
				Model:   "openai/gpt-6.2-sol",
				Content: `{"approved":true,"summary":"Validated fix diff is minimal and safe.","issues":[]}`,
			},
		},
	}
	recFix := &AutomationRunReconciler{
		Client: k8sClient,
		Scheme: scheme,
		Store:  st,
		Now:    func() time.Time { return now },
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return fc, nil
		},
		SandboxFactory: func(_ context.Context, _ SandboxBuildRequest) (runner.SandboxProvider, error) {
			return &fakeSandboxProvider{
				session: &fakeTier1Session{
					claimName: "claim-fix-1",
					diff: &sandbox.DiffResult{
						ChangedFiles: 1,
						ChangedLines: 2,
						Additions: []sandbox.FileChange{
							{Path: "kubernetes/apps/cert-manager/helmrelease.yaml", Content: []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\n")},
						},
						UnifiedDiff: "--- a/kubernetes/apps/cert-manager/helmrelease.yaml\n+++ b/kubernetes/apps/cert-manager/helmrelease.yaml\n@@ -1 +1 @@\n-old: true\n+new: true\n",
					},
					validation: &sandbox.ValidationResult{
						Passed: true,
						Commands: []sandbox.ValidationCommandResult{
							{Command: "kubeconform -strict .", ExitCode: 0},
						},
						Log: "kubeconform passed",
					},
				},
			}, nil
		},
		LLMClientFactory: staticLLMFactory(fixLLM),
	}

	if _, err := recFix.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pr-fix-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile @faberops-bot fix run: %v", err)
	}

	var fixUpdated faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pr-fix-run-1"}, &fixUpdated); err != nil {
		t.Fatalf("get fix run: %v", err)
	}
	if fixUpdated.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("@faberops-bot fix phase = %q, want WaitingApproval under HITL (err=%q)", fixUpdated.Status.Phase, fixUpdated.Status.Error)
	}
	if len(fc.pushCalls) != 0 {
		t.Fatalf("push_to_pr must not execute before human approval, got %d call(s)", len(fc.pushCalls))
	}

	// Approve @faberops-bot fix under HITL -> push_to_pr executes!
	fixUpdated.Annotations[faberv1beta1.AnnotationApprovalDecision] = "approved"
	fixUpdated.Annotations[faberv1beta1.AnnotationApprovalActor] = "janpuc"
	if err := k8sClient.Update(ctx, &fixUpdated); err != nil {
		t.Fatalf("approve fix run: %v", err)
	}
	if _, err := recFix.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pr-fix-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile approved @faberops-bot fix run: %v", err)
	}
	if len(fc.pushCalls) != 1 || fc.pushCalls[0].PRNumber != 42 {
		t.Fatalf("expected 1 push_to_pr call on PR #42 after HITL approval, got %+v", fc.pushCalls)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pr-fix-run-1"}, &fixUpdated); err != nil {
		t.Fatalf("get finalized fix run: %v", err)
	}
	if fixUpdated.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("approved @faberops-bot fix final phase = %q, want Succeeded (err=%q)", fixUpdated.Status.Phase, fixUpdated.Status.Error)
	}
}
