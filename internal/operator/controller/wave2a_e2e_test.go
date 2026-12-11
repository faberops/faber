package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector"
	"github.com/faberops/faber/internal/connector/slack"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/operator/ownership"
	"github.com/faberops/faber/internal/operator/trigger"
)

type stubHubbleClient struct {
	report connector.FlowHealthReport
	err    error
}

func (s *stubHubbleClient) QueryFlows(_ context.Context, _ connector.FlowFilter) ([]connector.FlowEvent, error) {
	return nil, s.err
}

func (s *stubHubbleClient) VerifyFlowHealth(_ context.Context, _ connector.FlowFilter) (connector.FlowHealthReport, error) {
	return s.report, s.err
}

func (s *stubHubbleClient) Close() error { return nil }

// TestWave2AEndToEndAlertmanagerToNormalizedBriefAndOwnership proves:
//  1. Alertmanager webhook ingests through WebhookHandler into a normalized AlertEnvelope AutomationRun.
//  2. Deterministic $0 Ownership resolver maps the alerted Deployment to its owning Repository
//     (even when Automation.spec.repositoryRefs is omitted) BEFORE any LLM call is invoked.
//  3. The normalized brief and ownership context are injected into the LLM prompt and the run succeeds.
func TestWave2AEndToEndAlertmanagerToNormalizedBriefAndOwnership(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "checkout-repo")
	repo.Spec.URL = "https://github.com/acme/checkout-repo"
	repo.Spec.Validator = nil
	repo.Spec.OwnershipOverrides = []faberv1beta1.OwnershipOverride{
		{
			WorkloadKind: "Deployment",
			WorkloadName: "checkout-api",
			Namespace:    "payments",
			DeployPath:   "apps/payments/checkout-api",
		},
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "alert-brief"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Produce a concise incident brief from the normalized alert.",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "alertmanager",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:  "/webhooks/alertmanager",
						Match: `event.source == "alertmanager" && event.status == "firing"`,
					},
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}
	// Note: RepositoryRefs intentionally omitted so the $0 Ownership resolver selects checkout-repo.
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "payments-triage"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelObserve,
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), repo, pb, auto)

	wh, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{
		K8sClient: cl,
		APIReader: cl,
		Store:     st,
		Now:       fixedClock(now),
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)

	amPayload := []byte(`{
		"version": "4",
		"status": "firing",
		"receiver": "faber-triage",
		"alerts": [{
			"status": "firing",
			"fingerprint": "am-checkout-oom-1",
			"labels": {
				"alertname": "KubePodOOMKilled",
				"namespace": "payments",
				"deployment": "checkout-api",
				"severity": "critical"
			},
			"annotations": {
				"summary": "checkout-api OOMKilled repeatedly",
				"description": "Container exceeded 512Mi memory limit"
			},
			"startsAt": "2026-12-01T15:58:00Z"
		}]
	}`)

	recHTTP := httptest.NewRecorder()
	wh.ServeHTTP(recHTTP, httptest.NewRequest(http.MethodPost, "/webhooks/alertmanager", bytes.NewReader(amPayload)))
	if recHTTP.Code != http.StatusCreated {
		t.Fatalf("alertmanager webhook HTTP %d: %s", recHTTP.Code, recHTTP.Body.String())
	}

	var runList faberv1beta1.AutomationRunList
	if err := cl.List(context.Background(), &runList, client.InNamespace(ns)); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runList.Items) != 1 {
		t.Fatalf("expected 1 AutomationRun, got %d", len(runList.Items))
	}
	createdRun := runList.Items[0]

	var capturedPrompt string
	llmStub := &scriptLLMClient{
		responses: []*llm.Response{{
			Content: `{"action":"noop","summary":"Normalized brief for checkout-api OOM in apps/payments/checkout-api"}`,
			Usage:   llm.Usage{InputTokens: 40, OutputTokens: 20},
		}},
		onCall: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			for _, m := range req.Messages {
				capturedPrompt += m.Content + "\n"
			}
			return &llm.Response{
				Content: `{"action":"noop","summary":"Normalized brief for checkout-api OOM in apps/payments/checkout-api"}`,
				Usage:   llm.Usage{InputTokens: 40, OutputTokens: 20},
			}, nil
		},
	}

	reconciler := &AutomationRunReconciler{
		Client:            cl,
		Scheme:            sc,
		Store:             st,
		OwnershipResolver: ownership.NewResolver(ownership.ResolverConfig{K8sReader: cl}),
		LLMClientFactory:  staticLLMFactory(llmStub),
		Now:               fixedClock(now),
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: ns, Name: createdRun.Name},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var gotRun faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: createdRun.Name}, &gotRun); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded phase, got %s (err=%s)", gotRun.Status.Phase, gotRun.Status.Error)
	}
	if !strings.Contains(capturedPrompt, "checkout-repo") || !strings.Contains(capturedPrompt, "apps/payments/checkout-api") {
		t.Fatalf("expected $0 ownership resolution context injected before LLM call, prompt was:\n%s", capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "am-checkout-oom-1") {
		t.Fatalf("expected normalized AlertEnvelope fingerprint in prompt, prompt was:\n%s", capturedPrompt)
	}

	storeRun, err := st.GetRunByNamespacedName(context.Background(), ns, createdRun.Name)
	if err != nil {
		t.Fatalf("GetRunByNamespacedName: %v", err)
	}
	if storeRun.RepoName != "checkout-repo" {
		t.Fatalf("expected store run repoName bound by ownership resolver to checkout-repo, got %q", storeRun.RepoName)
	}
}

// TestWave2AEndToEndSlackApprovalToMergeToVerified proves:
//  1. A HITL AutomationRun validates in sandbox and pauses in WaitingApproval.
//  2. Signed Slack interactive approval arrives at POST /webhooks/slack/interactive,
//     resolves Slack email -> OIDC subject, passes TrustPolicy approvers, records
//     atomic vote via Store.RecordApprovalVote, and annotates AutomationRun.
//  3. AutomationRunReconciler resumes and opens the PR.
//  4. Once the PR merges, PostMergeVerifier tracks Pending -> Verified over the
//     verification window (checking Deployment rollout + Cilium Hubble flow health)
//     and feeds Verified outcomes into Automation.status.trust[] via internal/operator/trust.
func TestWave2AEndToEndSlackApprovalToMergeToVerified(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	t0 := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	currentTime := t0
	clock := func() time.Time { return currentTime }

	repo := makeTestRepository(ns, "home-ops")
	repo.Spec.Forge.TokenSecretRef = nil
	hubbleConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hubble-relay"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:    faberv1beta1.ConnectorTypeHubble,
			URL:     "grpc://hubble-relay.kube-system.svc:4245",
			Default: true,
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-oom"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Bump memory limit for checkout-api.",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{
					Required: boolPtr(true),
				},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "open-pr",
					Kind:    faberv1beta1.ActionKindOpenPR,
					Ceiling: faberv1beta1.TrustLevelAITL,
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{
					Name:   "pr-route",
					When:   `output.action == "fix"`,
					Action: "open-pr",
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "prod-trust"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAITL,
			Approvers: &faberv1beta1.TrustPolicyApprovers{
				MinVotes:      1,
				AllowedActors: []string{"oidc|alice"},
			},
			Promotion: &faberv1beta1.PromotionCriteria{
				MinVerified:  1,
				MaxReverted:  0,
				MinPrecision: "0.95",
				WindowDays:   30,
				AutoPromote:  true,
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "oom-fixer"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
			Parameters:     map[string]string{"verificationWindow": "10m"},
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "open-pr", Earned: faberv1beta1.TrustLevelHITL},
			},
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "oom-fixer-run-1",
			UID:       "uid-slack-e2e-1",
			Annotations: map[string]string{
				faberv1beta1.AnnotationSourceKind:      "Deployment",
				faberv1beta1.AnnotationSourceNamespace: "payments",
				faberv1beta1.AnnotationSourceName:      "checkout-api",
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "alertmanager",
			DedupeKey:     "payments/checkout-api",
		},
	}

	replicas := int32(2)
	healthyDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "checkout-api", Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration:  2,
			UpdatedReplicas:     2,
			AvailableReplicas:   2,
			UnavailableReplicas: 0,
		},
	}
	cs := fake.NewSimpleClientset(healthyDeploy)
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), hubbleConn, repo, pb, tp, auto, run)

	sbx := &fakeSandboxProvider{
		session: &fakeTier1Session{
			diff: &sandbox.DiffResult{
				UnifiedDiff:  "--- a/kubernetes/apps/checkout/deploy.yaml\n+++ b/kubernetes/apps/checkout/deploy.yaml\n@@ -1 +1 @@\n-memory: 512Mi\n+memory: 1Gi\n",
				Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/checkout/deploy.yaml", Content: []byte("memory: 1Gi\n")}},
				ChangedFiles: 1,
				ChangedLines: 2,
			},
			validation: &sandbox.ValidationResult{
				Passed: true,
				Log:    "ok",
				Commands: []sandbox.ValidationCommandResult{
					{Command: "kubeconform -strict", ExitCode: 0},
				},
			},
		},
	}
	prSink := &fakePRSink{
		status: &faberv1beta1.PullRequestStatus{
			URL:       "https://github.com/acme/home-ops/pull/101",
			Number:    101,
			Branch:    "agent/oom-fixer/payments-checkout-api",
			CommitSHA: "deadbeef1234567890",
			Verified:  true,
			State:     faberv1beta1.PullRequestStateOpen,
		},
	}

	type slackMessage struct {
		Blocks []struct {
			Type     string            `json:"type"`
			Elements []json.RawMessage `json:"elements"`
		} `json:"blocks"`
	}
	approvalCards := make(chan slackMessage, 1)
	slackSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var card slackMessage
		if err := json.NewDecoder(r.Body).Decode(&card); err != nil {
			t.Errorf("decode Slack notification: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(card.Blocks) > 0 {
			select {
			case approvalCards <- card:
			default:
				t.Error("unexpected second approval card")
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slackSink.Close()
	if err := cl.Create(t.Context(), &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "slack-approvals", Namespace: ns},
		Spec:       faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeSlack, Default: true, URL: slackSink.URL},
	}); err != nil {
		t.Fatal(err)
	}
	router, err := notify.NewRouter(notify.RouterConfig{K8sReader: cl})
	if err != nil {
		t.Fatal(err)
	}
	reconciler := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Clientset:       cs,
		Store:           st,
		Notifier:        router,
		SandboxProvider: sbx,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{
				Content: `{"action":"fix","title":"Increase checkout-api memory","summary":"Raise memory limit to 1Gi"}`,
				Usage:   llm.Usage{InputTokens: 60, OutputTokens: 30},
			}},
		}),
		RouteExecutor: &RouteExecutor{PRSink: prSink},
		Now:           clock,
	}

	// Step 1: First reconcile validates in sandbox and pauses in WaitingApproval.
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name},
	}); err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}

	var pausedRun faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &pausedRun); err != nil {
		t.Fatalf("get paused run: %v", err)
	}
	if pausedRun.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval, got %s (err=%s)", pausedRun.Status.Phase, pausedRun.Status.Error)
	}
	if prSink.CallCount() != 0 {
		t.Fatalf("expected 0 PR calls before Slack approval, got %d", prSink.CallCount())
	}

	// Step 2: Approve via signed Slack interactive webhook routed through WebhookHandler.
	signingSecret := []byte("slack-e2e-signing-secret")
	slackHandler, err := slack.NewInteractiveHandler(slack.InteractiveHandlerConfig{
		K8sClient:     cl,
		APIReader:     cl,
		Store:         st,
		SigningSecret: signingSecret,
		SubjectResolver: &slack.StaticSubjectResolver{
			ByEmail: map[string]slack.SubjectMapping{
				"alice@acme.dev": {Subject: "oidc|alice"},
			},
		},
		Now: clock,
	})
	if err != nil {
		t.Fatalf("NewInteractiveHandler: %v", err)
	}
	wh, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{
		K8sClient:               cl,
		SlackInteractiveHandler: slackHandler,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	var card slackMessage
	select {
	case card = <-approvalCards:
	default:
		t.Fatal("no Slack approval notification")
	}
	var action json.RawMessage
	for _, block := range card.Blocks {
		if block.Type != "actions" {
			continue
		}
		for _, element := range block.Elements {
			var button struct {
				ID string `json:"action_id"`
			}
			if err := json.Unmarshal(element, &button); err == nil && button.ID == slack.ActionIDApprove {
				action = element
			}
		}
	}
	if action == nil {
		t.Fatal("Slack approval message has no Approve button")
	}
	payloadJSON, err := json.Marshal(map[string]any{
		"type":    "block_actions",
		"user":    slack.User{ID: "U_ALICE", Email: "alice@acme.dev"},
		"actions": []json.RawMessage{action},
	})
	if err != nil {
		t.Fatalf("marshal slack payload: %v", err)
	}
	formBody := url.Values{"payload": {string(payloadJSON)}}.Encode()
	slackReq := httptest.NewRequest(http.MethodPost, trigger.SlackInteractiveWebhookPath, bytes.NewBufferString(formBody))
	slackReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tsH, sigH := slack.SignRequest(signingSecret, currentTime.Unix(), []byte(formBody))
	slackReq.Header.Set(slack.HeaderSlackRequestTimestamp, tsH)
	slackReq.Header.Set(slack.HeaderSlackSignature, sigH)

	recHTTP := httptest.NewRecorder()
	wh.ServeHTTP(recHTTP, slackReq)
	if recHTTP.Code != http.StatusOK {
		t.Fatalf("Slack interactive approval HTTP %d: %s", recHTTP.Code, recHTTP.Body.String())
	}

	// Step 3: Reconcile resumes after Slack approval and opens PR #101.
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name},
	}); err != nil {
		t.Fatalf("resume Reconcile: %v", err)
	}
	var afterResume faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &afterResume); err != nil {
		t.Fatalf("get resumed run: %v", err)
	}
	if prSink.CallCount() != 1 {
		t.Fatalf("expected 1 PR created after Slack approval, got %d (phase=%s err=%s actions=%+v)", prSink.CallCount(), afterResume.Status.Phase, afterResume.Status.Error, afterResume.Status.ActionResults)
	}

	// Step 4: PR merges -> PostMergeVerifier transitions Pending -> Verified over window.
	var completedRun faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &completedRun); err != nil {
		t.Fatalf("get completed run: %v", err)
	}
	completedRun.Status.PR.State = faberv1beta1.PullRequestStateMerged
	if err := cl.Status().Update(context.Background(), &completedRun); err != nil {
		t.Fatalf("update PR merged state: %v", err)
	}

	verifier, err := NewPostMergeVerifier(PostMergeVerifierConfig{
		K8sClient:          cl,
		APIReader:          cl,
		Clientset:          cs,
		Store:              st,
		VerificationWindow: 10 * time.Minute,
		HubbleClientFactory: func(_ context.Context, _ *faberv1beta1.Connector, _ string) (connector.HubbleClient, error) {
			return &stubHubbleClient{
				report: connector.FlowHealthReport{Healthy: true, TotalFlows: 42, Summary: "all flows healthy"},
			}, nil
		},
		Now: clock,
	})
	if err != nil {
		t.Fatalf("NewPostMergeVerifier: %v", err)
	}

	// 2m into 10m window: should be Pending.
	currentTime = t0.Add(2 * time.Minute)
	if err := verifier.VerifyOnce(context.Background()); err != nil {
		t.Fatalf("VerifyOnce (2m): %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &completedRun); err != nil {
		t.Fatalf("get run after 2m: %v", err)
	}
	if completedRun.Status.Verification == nil || completedRun.Status.Verification.State != faberv1beta1.VerificationStatePending {
		t.Fatalf("expected Pending verification at 2m, got %+v", completedRun.Status.Verification)
	}

	// 12m after merge (past 10m window): should transition to Verified and auto-promote HITL -> AITL.
	currentTime = t0.Add(12 * time.Minute)
	if err := verifier.VerifyOnce(context.Background()); err != nil {
		t.Fatalf("VerifyOnce (12m): %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &completedRun); err != nil {
		t.Fatalf("get run after 12m: %v", err)
	}
	if completedRun.Status.Verification == nil || completedRun.Status.Verification.State != faberv1beta1.VerificationStateVerified {
		t.Fatalf("expected Verified at 12m, got %+v", completedRun.Status.Verification)
	}

	var updatedAuto faberv1beta1.Automation
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &updatedAuto); err != nil {
		t.Fatalf("get updated automation: %v", err)
	}
	if len(updatedAuto.Status.Trust) != 1 || updatedAuto.Status.Trust[0].Earned != faberv1beta1.TrustLevelAITL {
		t.Fatalf("expected earned trust auto-promoted from HITL to AITL after Verified, got %+v", updatedAuto.Status.Trust)
	}
	if updatedAuto.Status.Trust[0].VerifiedCount != 1 {
		t.Fatalf("expected verifiedCount=1, got %+v", updatedAuto.Status.Trust[0])
	}
}

// TestWave2APostMergeFailureAutoDemotion proves that when post-merge verification
// detects either a Cilium Hubble flow regression (DROPPED/5xx), an unhealthy
// rollout, or a PR revert, AutomationRun.status.verification transitions to Failed
// or Reverted and automatically demotes earned trust on Automation.status.trust[].
func TestWave2APostMergeFailureAutoDemotion(t *testing.T) {
	t.Run("hubble flow regression fails verification and auto-demotes Auto to HITL", func(t *testing.T) {
		sc := newTestScheme(t)
		ns := "ops"
		now := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)

		hubbleConn := &faberv1beta1.Connector{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hubble-relay"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:    faberv1beta1.ConnectorTypeHubble,
				URL:     "grpc://hubble-relay.kube-system.svc:4245",
				Default: true,
			},
		}
		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-net"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Update ingress route.",
				Actions: []faberv1beta1.PlaybookAction{
					{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
				},
			},
			Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "strict-demote"},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelAuto,
				Demotion: &faberv1beta1.DemotionPolicy{
					TargetLevel: faberv1beta1.TrustLevelHITL,
				},
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "net-auto"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
				Trust:       faberv1beta1.TrustLevelAuto,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto, Effective: faberv1beta1.TrustLevelAuto},
				},
			},
		}
		finishedAt := metav1.NewTime(now.Add(-2 * time.Minute))
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
				Name:      "net-auto-run-9",
				Annotations: map[string]string{
					faberv1beta1.AnnotationSourceKind:      "Deployment",
					faberv1beta1.AnnotationSourceNamespace: "payments",
					faberv1beta1.AnnotationSourceName:      "checkout-api",
				},
			},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "alertmanager",
			},
			Status: faberv1beta1.AutomationRunStatus{
				Phase:      faberv1beta1.RunPhaseSucceeded,
				FinishedAt: &finishedAt,
				PR: &faberv1beta1.PullRequestStatus{
					Number:    88,
					State:     faberv1beta1.PullRequestStateMerged,
					CommitSHA: "badcafe999",
				},
				ActionResults: []faberv1beta1.ActionResultStatus{
					{ActionName: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Status: "succeeded"},
				},
			},
		}

		replicas := int32(2)
		cs := fake.NewSimpleClientset(&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "checkout-api", Generation: 1},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
			Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, AvailableReplicas: 2},
		})
		cl := newFakeClient(t, sc, hubbleConn, pb, tp, auto, run)
		audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: fixedClock(now)})
		if err != nil {
			t.Fatalf("NewAuditLogger: %v", err)
		}

		verifier, err := NewPostMergeVerifier(PostMergeVerifierConfig{
			K8sClient: cl,
			APIReader: cl,
			Clientset: cs,
			Audit:     audit,
			HubbleClientFactory: func(_ context.Context, _ *faberv1beta1.Connector, _ string) (connector.HubbleClient, error) {
				return &stubHubbleClient{
					report: connector.FlowHealthReport{
						Healthy:      false,
						TotalFlows:   10,
						DroppedCount: 4,
						Summary:      "hubble flow health failed across 10 flows: dropped=4 (max 0)",
					},
				}, nil
			},
			Now: fixedClock(now),
		})
		if err != nil {
			t.Fatalf("NewPostMergeVerifier: %v", err)
		}

		if err := verifier.VerifyOnce(context.Background()); err != nil {
			t.Fatalf("VerifyOnce: %v", err)
		}

		var gotRun faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStateFailed {
			t.Fatalf("expected VerificationStateFailed on Hubble drops, got %+v", gotRun.Status.Verification)
		}

		var gotAuto faberv1beta1.Automation
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
			t.Fatalf("get auto: %v", err)
		}
		if len(gotAuto.Status.Trust) != 1 || gotAuto.Status.Trust[0].Earned != faberv1beta1.TrustLevelHITL {
			t.Fatalf("expected earned trust auto-demoted from Auto to HITL, got %+v", gotAuto.Status.Trust)
		}
	})

	t.Run("reverted PR transitions verification to Reverted and auto-demotes to Observe", func(t *testing.T) {
		sc := newTestScheme(t)
		ns := "ops"
		now := time.Date(2026, 12, 1, 17, 30, 0, 0, time.UTC)

		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-deploy"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Fix deploy.",
				Actions: []faberv1beta1.PlaybookAction{
					{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
				},
			},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "demote-observe"},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelAuto,
				Demotion: &faberv1beta1.DemotionPolicy{
					TargetLevel: faberv1beta1.TrustLevelObserve,
				},
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "deploy-auto"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
				Trust:       faberv1beta1.TrustLevelAuto,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "open-pr", Earned: faberv1beta1.TrustLevelAITL, Effective: faberv1beta1.TrustLevelAITL},
				},
			},
		}
		finishedAt := metav1.NewTime(now.Add(-5 * time.Minute))
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "deploy-auto-run-3"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "alertmanager",
			},
			Status: faberv1beta1.AutomationRunStatus{
				Phase:      faberv1beta1.RunPhaseSucceeded,
				FinishedAt: &finishedAt,
				PR: &faberv1beta1.PullRequestStatus{
					Number:    77,
					State:     faberv1beta1.PullRequestStateMerged,
					CommitSHA: "rev777",
				},
				ActionResults: []faberv1beta1.ActionResultStatus{
					{ActionName: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Status: "succeeded"},
				},
			},
		}
		cl := newFakeClient(t, sc, pb, tp, auto, run)

		verifier, err := NewPostMergeVerifier(PostMergeVerifierConfig{
			K8sClient: cl,
			RevertChecker: func(_ context.Context, _ *faberv1beta1.AutomationRun, _ *faberv1beta1.Automation) (bool, string, error) {
				return true, "PR #77 reverted by commit abc999", nil
			},
			Now: fixedClock(now),
		})
		if err != nil {
			t.Fatalf("NewPostMergeVerifier: %v", err)
		}

		if err := verifier.VerifyOnce(context.Background()); err != nil {
			t.Fatalf("VerifyOnce: %v", err)
		}

		var gotRun faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStateReverted {
			t.Fatalf("expected VerificationStateReverted, got %+v", gotRun.Status.Verification)
		}

		var gotAuto faberv1beta1.Automation
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
			t.Fatalf("get auto: %v", err)
		}
		if len(gotAuto.Status.Trust) != 1 || gotAuto.Status.Trust[0].Earned != faberv1beta1.TrustLevelObserve {
			t.Fatalf("expected earned trust auto-demoted to Observe on revert, got %+v", gotAuto.Status.Trust)
		}
	})
}

// TestWave2AControllerK8sActorImpersonationAuditAndEvidence proves that when
// K8sImpersonation is enabled on AutomationRunReconciler, K8s writes send
// Impersonate-User: faber-actor-<automation> headers and record the impersonated
// actor in both AuditLogger and AutomationRun.status.evidence.
func TestWave2AControllerK8sActorImpersonationAuditAndEvidence(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		impersonateHdr string
	)
	replicas := int32(2)
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "checkout-api"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Impersonate-User"); h != "" {
			mu.Lock()
			impersonateHdr = h
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
			if encErr := json.NewEncoder(w).Encode(&authorizationv1.SelfSubjectAccessReview{
				TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectAccessReview"},
				Status:   authorizationv1.SubjectAccessReviewStatus{Allowed: true},
			}); encErr != nil {
				t.Errorf("encode SSAR: %v", encErr)
			}
		case strings.HasSuffix(r.URL.Path, "/deployments/checkout-api"):
			if encErr := json.NewEncoder(w).Encode(dep); encErr != nil {
				t.Errorf("encode deployment: %v", encErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "scale-pb"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Scale checkout-api when overloaded.",
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:          "scale-deploy",
					Kind:          faberv1beta1.ActionKindK8sAction,
					Ceiling:       faberv1beta1.TrustLevelAuto,
					K8sOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationScale},
					BlastRadius: &faberv1beta1.BlastRadius{
						Kinds:      []string{"Deployment"},
						Namespaces: []string{"payments"},
						MaxObjects: 1,
					},
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{
					Name:   "scale-route",
					When:   `output.action == "scale"`,
					Action: "scale-deploy",
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "allow-auto"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "checkout-autoscaler"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelAuto,
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "scale-deploy", Earned: faberv1beta1.TrustLevelAuto},
			},
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "checkout-autoscaler-run-1", UID: "uid-imp-1"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "alertmanager",
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, tp, auto, run)
	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: fixedClock(now)})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	reconciler := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		RESTConfig:       &rest.Config{Host: apiSrv.URL},
		K8sImpersonation: action.ImpersonationConfig{Enabled: true},
		Store:            st,
		Audit:            audit,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{
				Content: `{"action":"scale","k8sAction":{"operation":"scale","replicas":3,"targets":[{"kind":"Deployment","namespace":"payments","name":"checkout-api"}]}}`,
				Usage:   llm.Usage{InputTokens: 50, OutputTokens: 30},
			}},
		}),
		Now: fixedClock(now),
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	mu.Lock()
	gotHeader := impersonateHdr
	mu.Unlock()
	if gotHeader != "faber-actor-checkout-autoscaler" {
		t.Fatalf("expected Impersonate-User header faber-actor-checkout-autoscaler, got %q", gotHeader)
	}

	var gotRun faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded, got %s (err=%s)", gotRun.Status.Phase, gotRun.Status.Error)
	}
	if gotRun.Status.Evidence == nil || !strings.Contains(gotRun.Status.Evidence.ValidatorCommand, "faber-actor-checkout-autoscaler") || gotRun.Status.Evidence.BundleDigest == "" {
		t.Fatalf("expected impersonated actor recorded in status.evidence, got %+v", gotRun.Status.Evidence)
	}

	events, err := audit.Query(observability.AuditQuery{EventType: "k8s_action.executed"})
	if err != nil {
		t.Fatalf("audit.Query: %v", err)
	}
	if len(events) != 1 || events[0].Actor != "faber-actor-checkout-autoscaler" {
		t.Fatalf("expected k8s_action.executed audit event with Actor=faber-actor-checkout-autoscaler, got %+v", events)
	}
}
