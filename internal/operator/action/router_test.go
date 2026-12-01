package action

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
)

type stubForgeClient struct {
	syncCalls      atomic.Int32
	issueCalls     atomic.Int32
	commentCalls   atomic.Int32
	pushCalls      atomic.Int32
	autoMergeCalls atomic.Int32
	lastPushReq    forge.PushToPRRequest
}

func (s *stubForgeClient) Provider() faberv1alpha1.ForgeProvider {
	return faberv1alpha1.ForgeProviderGitHub
}

func (s *stubForgeClient) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return nil, nil
}

func (s *stubForgeClient) SyncPullRequest(context.Context, forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	s.syncCalls.Add(1)
	return &forge.SyncPRResult{
		Status: &faberv1alpha1.PullRequestStatus{
			URL:       "https://github.com/faberops/demo/pull/88",
			Number:    88,
			Branch:    "agent/pol/key",
			CommitSHA: "abc123",
			Verified:  true,
			State:     faberv1alpha1.PullRequestStateOpen,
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

func TestActionRouterShadowModeFreezeAndK8sRollback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps", Labels: map[string]string{"app": "api"}},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: 0}, // stays unhealthy to trigger rollback
	}
	cs := fake.NewClientset(dep)
	allowAllSSAR(t, cs)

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
	var demotedCount atomic.Int32
	var revertPRCalls atomic.Int32

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if encErr := json.NewEncoder(w).Encode(map[string]any{"ok": true}); encErr != nil {
			t.Errorf("encode webhook resp: %v", encErr)
		}
	}))
	defer whSrv.Close()

	router := NewRouter(RouterConfig{
		Forge:           forgeStub,
		K8sExecutor:     k8sExec,
		WebhookExecutor: NewWebhookExecutor(WebhookExecutorConfig{AllowPrivateNetworksForTesting: true}),
		PostCheck:       pcRunner,
		RevertPR: func(context.Context, int, string) error {
			revertPRCalls.Add(1)
			return nil
		},
		OnDemote: func(context.Context, *PostCheckOutcome) error {
			demotedCount.Add(1)
			return nil
		},
		Notifier: func(context.Context, NotifyActionRequest) error {
			return nil
		},
		Now: func() time.Time {
			// Friday 2026-11-27 23:00 UTC (inside weekend/Friday-night freeze).
			return time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC)
		},
	})

	profile := &faberv1alpha1.ResolvedActionProfile{
		TrustMode: faberv1alpha1.TrustModeAITL,
		K8sAction: &faberv1alpha1.K8sActionConfig{
			Enabled:           true,
			AllowedOperations: []faberv1alpha1.K8sActionOperation{faberv1alpha1.K8sActionOperationScale},
			AllowedNamespaces: []string{"apps"},
			AllowedKinds:      []string{"Deployment"},
			MaxTargets:        1,
			MinReplicas:       int32Ptr(1),
			MaxReplicas:       int32Ptr(5),
		},
		OpenPR: &faberv1alpha1.OpenPRActionConfig{
			AutoMerge:   true,
			CommentOnPR: true,
			PushToPR: &faberv1alpha1.PushToPRActionConfig{
				Enabled:        true,
				AllowedAuthors: []string{"renovate[bot]"},
			},
		},
		CreateIssue: &faberv1alpha1.CreateIssueActionConfig{
			Enabled:       true,
			Labels:        []string{"automated"},
			DedupeByTitle: true,
		},
		Webhook: &faberv1alpha1.WebhookActionConfig{
			Enabled: true,
			URL:     whSrv.URL + "/hook",
		},
		PostCheck: &faberv1alpha1.PostCheckConfig{
			Enabled: true,
			Timeout: &metav1.Duration{Duration: 40 * time.Millisecond},
			Kubernetes: &faberv1alpha1.K8sPreCheck{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Namespace:  "apps",
				PassWhen:   `items.all(d, d.status.readyReplicas >= 4)`,
			},
			OnFailure: faberv1alpha1.PostCheckFailureRollbackAndDemote,
		},
	}

	// 1. Observe / Shadow Mode: produces ShadowPlan with zero K8s or forge writes.
	shadowRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName:  "scale-api",
		Action:     faberv1alpha1.RouteActionK8sAction,
		Summary:    "Scale api from 2 to 4 replicas",
		ShadowMode: true,
		Profile:    profile,
		K8sAction: &K8sActionRequest{
			Operation: faberv1alpha1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(4),
		},
	})
	if err != nil {
		t.Fatalf("Dispatch(shadow): %v", err)
	}
	if shadowRes.Status.Status != "shadow" || shadowRes.ShadowPlan == nil || len(shadowRes.ShadowPlan.Targets) != 1 {
		t.Fatalf("unexpected shadow result: %+v", shadowRes)
	}
	gotDep, err := cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after shadow: %v", err)
	}
	if *gotDep.Spec.Replicas != 2 {
		t.Fatalf("shadow mode mutated Deployment replicas to %d", *gotDep.Spec.Replicas)
	}

	// 2. Change Freeze downgrades AITL to HITL (pending_approval, zero mutations).
	frozenProfile := *profile
	frozenProfile.ChangeFreeze = &faberv1alpha1.ChangeFreezeConfig{
		Windows: []faberv1alpha1.ChangeFreezeWindow{
			{
				Name:       "friday-night",
				DaysOfWeek: []string{"Fri"},
				StartHour:  22,
				EndHour:    6,
				Timezone:   "UTC",
				Mode:       faberv1alpha1.ChangeFreezeModeDowngradeToHITL,
			},
		},
	}
	freezeRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName:        "scale-api",
		Action:           faberv1alpha1.RouteActionK8sAction,
		Profile:          &frozenProfile,
		VerifierRan:      true,
		VerifierApproved: true,
		K8sAction: &K8sActionRequest{
			Operation: faberv1alpha1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(4),
		},
	})
	if err != nil {
		t.Fatalf("Dispatch(freeze): %v", err)
	}
	if !freezeRes.NeedsApproval || freezeRes.Status.Status != "pending_approval" || freezeRes.TrustDecision.FreezeWindow != "friday-night" {
		t.Fatalf("expected freeze downgrade to HITL pending_approval, got %+v", freezeRes)
	}

	// 3. AITL scale execution -> postCheck regression -> auto-rollback restores replicas=2 AND DemotedToHITL=true!
	k8sRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName:        "scale-api",
		Action:           faberv1alpha1.RouteActionK8sAction,
		Profile:          profile,
		VerifierRan:      true,
		VerifierApproved: true,
		K8sAction: &K8sActionRequest{
			Operation: faberv1alpha1.K8sActionOperationScale,
			Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
			Replicas:  int32Ptr(4),
		},
	})
	if err != nil {
		t.Fatalf("Dispatch(k8s_action): %v", err)
	}
	if k8sRes.PostCheck == nil || k8sRes.PostCheck.Passed || !k8sRes.PostCheck.RolledBack || !k8sRes.PostCheck.DemotedToHITL {
		t.Fatalf("expected failed postCheck with RolledBack=true DemotedToHITL=true, got %+v", k8sRes.PostCheck)
	}
	if demotedCount.Load() != 1 {
		t.Fatalf("expected OnDemote callback once, got %d", demotedCount.Load())
	}
	gotDep, err = cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after rollback: %v", err)
	}
	if *gotDep.Spec.Replicas != 2 {
		t.Fatalf("expected automatic rollback to restore 2 replicas, got %d", *gotDep.Spec.Replicas)
	}

	// 4. OpenPR with AutoMerge enabled under Auto -> enables auto-merge AND triggers RevertPR on postCheck failure.
	autoProfile := *profile
	autoProfile.TrustMode = faberv1alpha1.TrustModeAuto
	prRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName: "open-pr",
		Action:    "open_pr",
		Profile:   &autoProfile,
		OpenPR:    &forge.SyncPRRequest{PolicyName: "pol", DedupeKey: "k1"},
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

	// 5. comment_on_pr, push_to_pr, create_issue, webhook, notify, noop.
	noPostCheckProfile := autoProfile
	noPostCheckProfile.PostCheck = nil

	if _, err := router.Dispatch(ctx, DispatchRequest{
		RouteName:   "comment",
		Action:      faberv1alpha1.RouteActionCommentOnPR,
		Profile:     &noPostCheckProfile,
		CommentOnPR: &forge.CommentOnPRRequest{PRNumber: 88, Body: "Audit ok"},
	}); err != nil || forgeStub.commentCalls.Load() != 1 {
		t.Fatalf("comment_on_pr failed: %v", err)
	}

	if _, err := router.Dispatch(ctx, DispatchRequest{
		RouteName: "push",
		Action:    faberv1alpha1.RouteActionPushToPR,
		Profile:   &noPostCheckProfile,
		PushToPR:  &forge.PushToPRRequest{PRNumber: 88, Headline: "fix"},
	}); err != nil || forgeStub.pushCalls.Load() != 1 || len(forgeStub.lastPushReq.AllowedAuthors) != 1 || forgeStub.lastPushReq.AllowedAuthors[0] != "renovate[bot]" {
		t.Fatalf("push_to_pr failed: err=%v req=%+v", err, forgeStub.lastPushReq)
	}

	if _, err := router.Dispatch(ctx, DispatchRequest{
		RouteName:   "issue",
		Action:      faberv1alpha1.RouteActionCreateIssue,
		Profile:     &noPostCheckProfile,
		CreateIssue: &forge.CreateIssueRequest{Title: "Drift alert"},
	}); err != nil || forgeStub.issueCalls.Load() != 1 {
		t.Fatalf("create_issue failed: %v", err)
	}

	whRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName: "webhook",
		Action:    faberv1alpha1.RouteActionWebhook,
		Profile:   &noPostCheckProfile,
		Webhook:   &WebhookActionRequest{Payload: map[string]any{"event": "ok"}},
	})
	if err != nil || whRes.WebhookResult == nil || whRes.WebhookResult.StatusCode != http.StatusOK {
		t.Fatalf("webhook failed: err=%v res=%+v", err, whRes)
	}

	notifyRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName: "notify",
		Action:    "notify",
		Summary:   "All clear",
	})
	if err != nil || notifyRes.Status.Status != "succeeded" {
		t.Fatalf("notify failed: err=%v res=%+v", err, notifyRes)
	}

	noopRes, err := router.Dispatch(ctx, DispatchRequest{
		RouteName: "noop",
		Action:    RouteActionNoop,
	})
	if err != nil || noopRes.Status.Status != "skipped" {
		t.Fatalf("noop failed: err=%v res=%+v", err, noopRes)
	}
}
