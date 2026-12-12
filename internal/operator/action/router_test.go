package action

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/trust"
)

type stubForgeClient struct {
	syncCalls      atomic.Int32
	issueCalls     atomic.Int32
	commentCalls   atomic.Int32
	pushCalls      atomic.Int32
	autoMergeCalls atomic.Int32
	lastPushReq    forge.PushToPRRequest
}

func (s *stubForgeClient) Provider() faberv1beta1.ForgeProvider {
	return faberv1beta1.ForgeProviderGitHub
}

func (s *stubForgeClient) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return nil, nil
}

func (s *stubForgeClient) SyncPullRequest(context.Context, forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	s.syncCalls.Add(1)
	return &forge.SyncPRResult{
		Status: &faberv1beta1.PullRequestStatus{
			URL:       "https://github.com/faberops/demo/pull/88",
			Number:    88,
			Branch:    "agent/pol/key",
			CommitSHA: "abc123",
			Verified:  true,
			State:     faberv1beta1.PullRequestStateOpen,
		},
		Action: observability.PRActionOpened,
	}, nil
}

func (s *stubForgeClient) GetPullRequestInfo(context.Context, int) (*forge.PRInfo, error) {
	return nil, nil
}

func (s *stubForgeClient) ListPullRequestReviews(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (s *stubForgeClient) ListPullRequestReviewComments(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (s *stubForgeClient) ClosePullRequestWithComment(context.Context, int, string) error {
	return nil
}

func (s *stubForgeClient) CreateIssue(_ context.Context, req forge.CreateIssueRequest) (*forge.IssueResult, error) {
	s.issueCalls.Add(1)
	return &forge.IssueResult{
		Number: 15,
		URL:    "https://github.com/faberops/demo/issues/15",
	}, nil
}

func (s *stubForgeClient) CommentOnPR(_ context.Context, req forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	s.commentCalls.Add(1)
	return &forge.CommentResult{
		ID:  701,
		URL: "https://github.com/faberops/demo/pull/88#issuecomment-701",
	}, nil
}

func (s *stubForgeClient) PushToPR(_ context.Context, req forge.PushToPRRequest) (*forge.PRResult, error) {
	s.pushCalls.Add(1)
	s.lastPushReq = req
	return &forge.PRResult{
		Number:    int32(req.PRNumber),
		URL:       "https://github.com/faberops/demo/pull/88",
		Branch:    "renovate/nginx",
		CommitSHA: "def456",
		Verified:  true,
		Author:    "renovate[bot]",
	}, nil
}

func (s *stubForgeClient) EnableAutoMerge(_ context.Context, req forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	s.autoMergeCalls.Add(1)
	return &forge.AutoMergeResult{
		PRNumber:    int32(req.PRNumber),
		Enabled:     true,
		Merged:      false,
		MergeMethod: forge.MergeMethodSquash,
	}, nil
}

func (s *stubForgeClient) MergePR(_ context.Context, req forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	return &forge.AutoMergeResult{
		PRNumber: int32(req.PRNumber),
		Merged:   true,
	}, nil
}

func (s *stubForgeClient) CreatePRReview(_ context.Context, req forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	return &forge.PRReviewResult{
		ID:    801,
		URL:   "https://github.com/faberops/demo/pull/88#pullrequestreview-801",
		Event: req.Event,
	}, nil
}

func (s *stubForgeClient) SetCommitStatus(_ context.Context, req forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	return &forge.CommitStatusResult{
		ID:    901,
		State: req.State,
	}, nil
}

func (s *stubForgeClient) CheckCollaboratorPermission(_ context.Context, _ string) (forge.CollaboratorPermission, error) {
	return forge.CollaboratorPermissionNone, nil
}

func (s *stubForgeClient) GetPRChecks(_ context.Context, prNumber int, headSHA string) (*forge.PRChecksResult, error) {
	return &forge.PRChecksResult{
		PRNumber: int32(prNumber), // #nosec G115 -- test PR number
		HeadSHA:  headSHA,
		State:    forge.PRCheckStatePassing,
	}, nil
}

func (s *stubForgeClient) CreateRevertPR(_ context.Context, req forge.RevertPRRequest) (*forge.RevertPRResult, error) {
	return &forge.RevertPRResult{
		Number: int32(req.PRNumber) + 100, // #nosec G115 -- test PR number
		URL:    "https://github.com/faberops/demo/pull/188",
		Branch: "faber/revert/pr-88",
	}, nil
}

func boolPtr(v bool) *bool { return &v }

func passingEvidence() (*faberv1beta1.EvidenceStatus, *effective.EvidenceInput) {
	evIn := &effective.EvidenceInput{
		InputsDigest:      "sha256:1111",
		ModelDigest:       "sha256:2222",
		SandboxClaimName:  "sbx-claim-1",
		SandboxClass:      "gvisor",
		ValidatorCommand:  "kustomize build",
		ValidatorExitCode: 0,
		DiffFiles:         1,
		DiffLines:         4,
		SecretScanPassed:  true,
		DiffDigest:        "sha256:3333",
	}
	zero := int32(0)
	ev := &faberv1beta1.EvidenceStatus{
		VerdictDigest:     effective.ComputeVerdictDigest(*evIn),
		InputsDigest:      evIn.InputsDigest,
		ModelDigest:       evIn.ModelDigest,
		SandboxClaimName:  evIn.SandboxClaimName,
		SandboxClass:      evIn.SandboxClass,
		ValidatorCommand:  evIn.ValidatorCommand,
		ValidatorExitCode: &zero,
		DiffFiles:         evIn.DiffFiles,
		DiffLines:         evIn.DiffLines,
		SecretScanPassed:  boolPtr(true),
	}
	return ev, evIn
}

func TestActionRouterEvidenceVerdictGateBlocksWrites(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
	}
	cs := fake.NewClientset(dep)
	allowAllSSAR(t, cs)
	supportServerSideDryRun(t, cs, nil)

	k8sExec, err := NewK8sActionExecutor(K8sActionExecutorConfig{Clientset: cs})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor: %v", err)
	}
	forgeStub := &stubForgeClient{}
	var webhookHits atomic.Int32
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	router := NewRouter(RouterConfig{
		Forge:           forgeStub,
		K8sExecutor:     k8sExec,
		WebhookExecutor: NewWebhookExecutor(WebhookExecutorConfig{AllowPrivateNetworksForTesting: true}),
	})

	autoPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-trust"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}

	// 1. OpenPR blocked when Evidence is nil (missing verdictDigest).
	res, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "open-pr",
		Action:           &faberv1beta1.PlaybookAction{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		OpenPR:           &forge.SyncPRRequest{PolicyName: "pol", DedupeKey: "k1"},
	})
	if !errors.Is(err, effective.ErrMissingVerdictDigest) || res.Status.Status != "blocked" {
		t.Fatalf("expected ErrMissingVerdictDigest block, got res=%+v err=%v", res, err)
	}
	if forgeStub.syncCalls.Load() != 0 {
		t.Fatalf("forge SyncPullRequest must not run when evidence is missing")
	}

	// 2. Webhook blocked when secret scan failed.
	badEv, _ := passingEvidence()
	badEv.SecretScanPassed = boolPtr(false)
	res, err = router.Dispatch(ctx, DispatchRequest{
		ActionName:       "notify-hook",
		Action:           &faberv1beta1.PlaybookAction{Name: "notify-hook", Kind: faberv1beta1.ActionKindWebhook, Ceiling: faberv1beta1.TrustLevelAuto},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         badEv,
		WebhookConfig:    &WebhookActionConfig{Enabled: true, URL: whSrv.URL + "/hook"},
		Webhook:          &WebhookActionRequest{Payload: map[string]any{"x": 1}},
	})
	if !errors.Is(err, effective.ErrSecretScanFailed) || res.Status.Status != "blocked" {
		t.Fatalf("expected ErrSecretScanFailed block, got res=%+v err=%v", res, err)
	}
	if webhookHits.Load() != 0 {
		t.Fatalf("webhook must not run when secret scan failed")
	}

	// 3. K8sAction blocked when server-side dryRun=All fails, recording dryRunPassed=false.
	csDryFail := fake.NewClientset(dep.DeepCopy())
	allowAllSSAR(t, csDryFail)
	supportServerSideDryRun(t, csDryFail, errors.New("admission rejected dry-run"))
	k8sExecFail, err := NewK8sActionExecutor(K8sActionExecutorConfig{Clientset: csDryFail})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor(fail): %v", err)
	}
	routerFail := NewRouter(RouterConfig{K8sExecutor: k8sExecFail})
	evOK, evIn := passingEvidence()
	k8sAct := &faberv1beta1.PlaybookAction{
		Name:          "scale-api",
		Kind:          faberv1beta1.ActionKindK8sAction,
		Ceiling:       faberv1beta1.TrustLevelAuto,
		K8sOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationScale},
		BlastRadius:   &faberv1beta1.BlastRadius{Kinds: []string{"Deployment"}, Namespaces: []string{"apps"}, MaxObjects: 1},
	}
	res, err = routerFail.Dispatch(ctx, DispatchRequest{
		ActionName:       "scale-api",
		Action:           k8sAct,
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         evOK,
		EvidenceInput:    evIn,
		K8sAction: &K8sActionRequest{
			Operation: faberv1beta1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(3),
		},
	})
	if err == nil || res.Status.Status != "blocked" {
		t.Fatalf("expected dryRun=All block, got res=%+v err=%v", res, err)
	}
	if res.Evidence == nil || res.Evidence.DryRunPassed == nil || *res.Evidence.DryRunPassed {
		t.Fatalf("expected Evidence.DryRunPassed=false recorded, got %+v", res.Evidence)
	}
	gotDep, err := csDryFail.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil || *gotDep.Spec.Replicas != 2 {
		t.Fatalf("expected deployment untouched after dryRun failure, err=%v replicas=%v", err, gotDep.Spec.Replicas)
	}
}

func TestActionRouterObserveFreezeRollbackAndAutoDemotion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps", Labels: map[string]string{"app": "api"}},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: 0}, // unhealthy to trigger rollback + demotion
	}
	cs := fake.NewClientset(dep)
	allowAllSSAR(t, cs)
	supportServerSideDryRun(t, cs, nil)

	k8sExec, err := NewK8sActionExecutor(K8sActionExecutorConfig{Clientset: cs})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor: %v", err)
	}
	pcRunner, err := NewPostCheckRunner(PostCheckRunnerConfig{
		Clientset:                      cs,
		AllowPrivateNetworksForTesting: true,
		PollInterval:                   10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPostCheckRunner: %v", err)
	}

	forgeStub := &stubForgeClient{}
	autoObj := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "scale-auto", Namespace: "faber"},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "scale-api", Earned: faberv1beta1.TrustLevelAITL, Effective: faberv1beta1.TrustLevelAITL},
			},
		},
	}
	var revertPRCalls atomic.Int32

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if encErr := json.NewEncoder(w).Encode(map[string]any{"ok": true}); encErr != nil {
			t.Errorf("encode webhook resp: %v", encErr)
		}
	}))
	defer whSrv.Close()

	now := time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC) // Friday 23:00 UTC
	router := NewRouter(RouterConfig{
		Forge:           forgeStub,
		K8sExecutor:     k8sExec,
		WebhookExecutor: NewWebhookExecutor(WebhookExecutorConfig{AllowPrivateNetworksForTesting: true}),
		PostCheck:       pcRunner,
		RevertPR: func(context.Context, int, string) error {
			revertPRCalls.Add(1)
			return nil
		},
		OnDemote: func(_ context.Context, outcome *PostCheckOutcome) error {
			res := trust.EvaluateDemotion(trust.DemotionInput{
				CurrentEarned: autoObj.Status.Trust[0].Earned,
				Trigger:       trust.DemotionTriggerPostCheckFailure,
				Now:           now,
				Detail:        outcome.Message,
			})
			if res.Demoted {
				autoObj.Status.Trust[0].Earned = res.NewLevel
			}
			return nil
		},
		Notifier: func(context.Context, NotifyActionRequest) error {
			return nil
		},
		Now: func() time.Time { return now },
	})

	autoPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-trust"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}

	scaleAct := &faberv1beta1.PlaybookAction{
		Name:          "scale-api",
		Kind:          faberv1beta1.ActionKindK8sAction,
		Ceiling:       faberv1beta1.TrustLevelAITL,
		K8sOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationScale},
		BlastRadius: &faberv1beta1.BlastRadius{
			Kinds:       []string{"Deployment"},
			Namespaces:  []string{"apps"},
			MaxObjects:  1,
			MinReplicas: int32Ptr(1),
			MaxReplicas: int32Ptr(5),
		},
	}
	postCheckCfg := &PostCheckConfig{
		Enabled: true,
		Timeout: 40 * time.Millisecond,
		Kubernetes: &faberv1beta1.K8sPreCheck{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
			Namespace:  "apps",
			PassWhen:   `items.all(d, d.status.readyReplicas >= 4)`,
		},
		OnFailure: faberv1beta1.PostCheckFailureRollbackAndDemote,
	}

	// 1. DryRun / Observe: produces ObservePlan with zero K8s writes.
	obsRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "scale-api",
		Action:           scaleAct,
		Summary:          "Scale api from 2 to 4 replicas",
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAITL,
		DryRun:           true,
		K8sAction: &K8sActionRequest{
			Operation: faberv1beta1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(4),
		},
	})
	if err != nil {
		t.Fatalf("Dispatch(observe): %v", err)
	}
	if obsRes.Status.Status != "observe" || obsRes.ObservePlan == nil || len(obsRes.ObservePlan.Targets) != 1 {
		t.Fatalf("unexpected observe result: %+v", obsRes)
	}

	// 2. Change Freeze caps AITL strictly to Observe with zero writes.
	freezePolicy := autoPolicy.DeepCopy()
	freezePolicy.Spec.ChangeFreeze = []faberv1beta1.ChangeFreezeWindow{
		{
			Name:       "friday-night",
			DaysOfWeek: []string{"Fri"},
			StartHour:  22,
			EndHour:    6,
			Timezone:   "UTC",
		},
	}
	freezeRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "scale-api",
		Action:           scaleAct,
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		TrustPolicy:      freezePolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAITL,
		VerifierRan:      true,
		VerifierApproved: true,
		K8sAction: &K8sActionRequest{
			Operation: faberv1beta1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(4),
		},
	})
	if err != nil {
		t.Fatalf("Dispatch(freeze): %v", err)
	}
	if freezeRes.Status.Status != "observe" || !freezeRes.TrustDecision.Formula.FreezeActive || freezeRes.TrustDecision.Formula.FreezeWindow != "friday-night" {
		t.Fatalf("expected freeze cap to Observe, got %+v", freezeRes)
	}

	// 3. AITL scale with valid evidence -> dryRun=All passes -> postCheck fails -> rollback + demotion on Automation.status.trust[].
	evOK, evIn := passingEvidence()
	k8sRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "scale-api",
		Action:           scaleAct,
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      autoObj.Status.Trust[0].Earned,
		VerifierRan:      true,
		VerifierApproved: true,
		Evidence:         evOK,
		EvidenceInput:    evIn,
		PostCheck:        postCheckCfg,
		K8sAction: &K8sActionRequest{
			Operation: faberv1beta1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(4),
		},
	})
	if err != nil {
		t.Fatalf("Dispatch(k8s_action): %v", err)
	}
	if k8sRes.Evidence == nil || k8sRes.Evidence.DryRunPassed == nil || !*k8sRes.Evidence.DryRunPassed {
		t.Fatalf("expected DryRunPassed=true recorded in Evidence, got %+v", k8sRes.Evidence)
	}
	if k8sRes.PostCheck == nil || k8sRes.PostCheck.Passed || !k8sRes.PostCheck.RolledBack || !k8sRes.PostCheck.DemotedToHITL {
		t.Fatalf("expected failed postCheck with rollback and demotion, got %+v", k8sRes.PostCheck)
	}
	if autoObj.Status.Trust[0].Earned != faberv1beta1.TrustLevelHITL {
		t.Fatalf("expected Automation.status.trust[] immediately demoted to HITL, got %+v", autoObj.Status.Trust)
	}
	gotDep, err := cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil || *gotDep.Spec.Replicas != 2 {
		t.Fatalf("expected automatic rollback to restore 2 replicas, err=%v replicas=%v", err, gotDep.Spec.Replicas)
	}

	// 4. OpenPR with AutoMerge under Auto + valid evidence -> auto-merge + RevertPR on postCheck failure.
	evPR, _ := passingEvidence()
	prRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "open-pr",
		Action:           &faberv1beta1.PlaybookAction{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto, AutoMerge: true},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         evPR,
		PostCheck:        postCheckCfg,
		OpenPR:           &forge.SyncPRRequest{PolicyName: "pol", DedupeKey: "k1"},
	})
	if err != nil {
		t.Fatalf("Dispatch(open_pr): %v", err)
	}
	if prRes.AutoMergeResult == nil || !prRes.AutoMergeResult.Enabled || forgeStub.autoMergeCalls.Load() != 1 {
		t.Fatalf("expected EnableAutoMerge call, got %+v", prRes.AutoMergeResult)
	}
	if revertPRCalls.Load() != 1 {
		t.Fatalf("expected RevertPR rollback on postCheck failure, got %d", revertPRCalls.Load())
	}

	// 4b. open_pr without AutoMerge must NOT run synchronous PostCheck (unmerged PR
	// is verified asynchronously by PostMergeVerifier after merge).
	unmergedRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "open-pr-hitl",
		Action:           &faberv1beta1.PlaybookAction{Name: "open-pr-hitl", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL, AutoMerge: false},
		RequestedTrust:   faberv1beta1.TrustLevelHITL,
		HumanApproved:    true,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelHITL,
		Evidence:         evPR,
		PostCheck:        postCheckCfg,
		OpenPR:           &forge.SyncPRRequest{PolicyName: "pol", DedupeKey: "k-hitl"},
	})
	if err != nil {
		t.Fatalf("Dispatch(open_pr HITL): %v", err)
	}
	if unmergedRes.PostCheck != nil {
		t.Fatalf("expected nil PostCheck for unmerged HITL open_pr, got %+v", unmergedRes.PostCheck)
	}
	if revertPRCalls.Load() != 1 {
		t.Fatalf("expected no extra RevertPR call for unmerged HITL open_pr, got %d", revertPRCalls.Load())
	}

	// 5. comment_on_pr, push_to_pr, create_issue, webhook, notify, noop.
	evCommon, _ := passingEvidence()
	if _, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "comment",
		Action:           &faberv1beta1.PlaybookAction{Name: "comment", Kind: faberv1beta1.ActionKindCommentOnPR, Ceiling: faberv1beta1.TrustLevelAuto},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         evCommon,
		CommentOnPR:      &forge.CommentOnPRRequest{PRNumber: 88, Body: "Audit ok"},
	}); err != nil || forgeStub.commentCalls.Load() != 1 {
		t.Fatalf("comment_on_pr failed: %v", err)
	}

	if _, err := router.Dispatch(ctx, DispatchRequest{
		ActionName: "push",
		Action: &faberv1beta1.PlaybookAction{
			Name:           "push",
			Kind:           faberv1beta1.ActionKindPushToPR,
			Ceiling:        faberv1beta1.TrustLevelAuto,
			AllowedAuthors: []string{"renovate[bot]"},
		},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         evCommon,
		PushToPR:         &forge.PushToPRRequest{PRNumber: 88, Headline: "fix"},
	}); err != nil || forgeStub.pushCalls.Load() != 1 || len(forgeStub.lastPushReq.AllowedAuthors) != 1 || forgeStub.lastPushReq.AllowedAuthors[0] != "renovate[bot]" {
		t.Fatalf("push_to_pr failed: err=%v req=%+v", err, forgeStub.lastPushReq)
	}

	if _, err := router.Dispatch(ctx, DispatchRequest{
		ActionName: "issue",
		Action: &faberv1beta1.PlaybookAction{
			Name:          "issue",
			Kind:          faberv1beta1.ActionKindCreateIssue,
			Ceiling:       faberv1beta1.TrustLevelAuto,
			Labels:        []string{"automated"},
			DedupeByTitle: true,
		},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         evCommon,
		CreateIssue:      &forge.CreateIssueRequest{Title: "Drift alert"},
	}); err != nil || forgeStub.issueCalls.Load() != 1 {
		t.Fatalf("create_issue failed: %v", err)
	}

	whRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName:       "webhook",
		Action:           &faberv1beta1.PlaybookAction{Name: "webhook", Kind: faberv1beta1.ActionKindWebhook, Ceiling: faberv1beta1.TrustLevelAuto},
		RequestedTrust:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedTrust:      faberv1beta1.TrustLevelAuto,
		Evidence:         evCommon,
		WebhookConfig:    &WebhookActionConfig{Enabled: true, URL: whSrv.URL + "/hook"},
		Webhook:          &WebhookActionRequest{Payload: map[string]any{"event": "ok"}},
	})
	if err != nil || whRes.WebhookResult == nil || whRes.WebhookResult.StatusCode != http.StatusOK {
		t.Fatalf("webhook failed: err=%v res=%+v", err, whRes)
	}

	notifyRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName: "notify",
		ActionKind: faberv1beta1.ActionKindNotify,
		Summary:    "All clear",
	})
	if err != nil || notifyRes.Status.Status != "succeeded" {
		t.Fatalf("notify failed: err=%v res=%+v", err, notifyRes)
	}

	noopRes, err := router.Dispatch(ctx, DispatchRequest{
		ActionName: "noop",
		ActionKind: ActionKindNoop,
	})
	if err != nil || noopRes.Status.Status != "skipped" {
		t.Fatalf("noop failed: err=%v res=%+v", err, noopRes)
	}
}
