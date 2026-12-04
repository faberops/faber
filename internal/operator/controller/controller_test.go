package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestReconcilersForAllV1Beta1CRDs(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	conn := makeDefaultLLMConnector(ns)
	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "flux-fix"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix Flux failure.",
			Requires: &faberv1beta1.PlaybookRequirements{
				K8sReadScopes: []faberv1beta1.K8sReadScope{
					{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
				},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "default-trust"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelHITL,
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-flux"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeForgeSecret(ns), conn, repo, pb, tp, auto)

	// 1. ConnectorReconciler
	connRec := &ConnectorReconciler{Client: cl, Scheme: sc, Now: fixedClock(now)}
	if _, err := connRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: conn.Name}}); err != nil {
		t.Fatalf("reconcile connector: %v", err)
	}
	var gotConn faberv1beta1.Connector
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: conn.Name}, &gotConn); err != nil {
		t.Fatalf("get connector: %v", err)
	}
	if !gotConn.Status.Ready || gotConn.Status.ResolvedHost != "litellm.local:4000" {
		t.Fatalf("expected connector ready with resolvedHost, got %+v", gotConn.Status)
	}

	// 2. RepositoryReconciler
	repoRec := &RepositoryReconciler{Client: cl, Scheme: sc, Now: fixedClock(now)}
	if _, err := repoRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: repo.Name}}); err != nil {
		t.Fatalf("reconcile repo: %v", err)
	}
	var gotRepo faberv1beta1.Repository
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: repo.Name}, &gotRepo); err != nil {
		t.Fatalf("get repo: %v", err)
	}
	if !gotRepo.Status.Ready {
		t.Fatalf("expected repo ready, got %+v", gotRepo.Status)
	}

	// 3. PlaybookReconciler
	pbRec := &PlaybookReconciler{Client: cl, Scheme: sc}
	if _, err := pbRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: pb.Name}}); err != nil {
		t.Fatalf("reconcile playbook: %v", err)
	}
	var gotPB faberv1beta1.Playbook
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pb.Name}, &gotPB); err != nil {
		t.Fatalf("get playbook: %v", err)
	}
	if gotPB.Status.VerificationState != faberv1beta1.PlaybookVerificationUnverified {
		t.Fatalf("expected default Unverified verificationState, got %s", gotPB.Status.VerificationState)
	}

	// 4. TrustPolicyReconciler
	tpRec := &TrustPolicyReconciler{Client: cl, Scheme: sc, Now: fixedClock(now)}
	if _, err := tpRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: tp.Name}}); err != nil {
		t.Fatalf("reconcile trustpolicy: %v", err)
	}
	var gotTP faberv1beta1.TrustPolicy
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: tp.Name}, &gotTP); err != nil {
		t.Fatalf("get trustpolicy: %v", err)
	}
	if gotTP.Status.MatchedAutomations != 1 {
		t.Fatalf("expected matchedAutomations=1, got %d", gotTP.Status.MatchedAutomations)
	}

	// 5. AutomationReconciler with RBACChecker allowed
	autoRec := &AutomationReconciler{
		Client:      cl,
		Scheme:      sc,
		RBACChecker: &stubRBACChecker{allowed: true},
		Now:         fixedClock(now),
	}
	if _, err := autoRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: auto.Name}}); err != nil {
		t.Fatalf("reconcile automation: %v", err)
	}
	var gotAuto faberv1beta1.Automation
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get automation: %v", err)
	}
	if !gotAuto.Status.Ready || gotAuto.Status.TrustDecision == "" {
		t.Fatalf("expected automation ready with trustDecision, got %+v", gotAuto.Status)
	}

	// 6. RBAC denied marks Automation not ready with MissingRBAC
	autoRecDenied := &AutomationReconciler{
		Client:      cl,
		Scheme:      sc,
		RBACChecker: &stubRBACChecker{allowed: false, reason: "forbidden"},
		Now:         fixedClock(now),
	}
	if _, err := autoRecDenied.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: auto.Name}}); err != nil {
		t.Fatalf("reconcile automation rbac denied: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get automation after rbac denial: %v", err)
	}
	cond := meta.FindStatusCondition(gotAuto.Status.Conditions, conditionTypeReady)
	if gotAuto.Status.Ready || cond == nil || cond.Reason != reasonMissingRBAC {
		t.Fatalf("expected MissingRBAC condition, got ready=%v cond=%+v", gotAuto.Status.Ready, cond)
	}
}

func TestAutomationRunSettleConcurrencyRoutesAndEtcdCap(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "triage"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Triage alert.",
			Limits: &faberv1beta1.RunLimits{
				SettleWindow: &metav1.Duration{Duration: 30 * time.Second},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "notify-team", Kind: faberv1beta1.ActionKindNotify, Ceiling: faberv1beta1.TrustLevelAuto},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "notify-route", When: `output.action == "notify"`, Action: "notify-team"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-triage"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelObserve,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              "run-settle",
			UID:               "uid-settle",
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "webhook",
		},
	}

	notifier := &fakeEventNotifier{}
	// Return oversized output (>64 KiB) to verify etcd 64 KiB compaction guard.
	hugeText := strings.Repeat("x", 70*1024)
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, run)

	currentNow := now
	rec := &AutomationRunReconciler{
		Client:   cl,
		Scheme:   sc,
		Store:    st,
		Notifier: notifier,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{
				Content: `{"action":"notify","summary":"` + hugeText + `"}`,
				Usage:   llm.Usage{InputTokens: 100, OutputTokens: 50, CostUSD: 0.002},
			}},
		}),
		Now: func() time.Time { return currentNow },
	}

	// First reconcile during settleWindow -> Settling.
	res, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}})
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected positive RequeueAfter during settleWindow, got %v", res.RequeueAfter)
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get run settling: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSettling {
		t.Fatalf("expected Settling phase, got %s", got.Status.Phase)
	}

	// Advance clock past settleWindow -> executes, compacts oversized status output < 64 KiB, dispatches notify route.
	currentNow = now.Add(31 * time.Second)
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get run completed: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded phase, got %s (err=%q)", got.Status.Phase, got.Status.Error)
	}
	if err := faberv1beta1.ValidateAutomationRunStatusSize(&got.Status); err != nil {
		t.Fatalf("expected compacted status under 64 KiB etcd cap: %v", err)
	}
	if len(notifier.Routes()) != 1 {
		t.Fatalf("expected 1 notify route dispatch, got %d", len(notifier.Routes()))
	}
}

func TestAutomationRunVerifierApprovedAndRejected(t *testing.T) {
	for _, approved := range []bool{true, false} {
		name := "approved"
		if !approved {
			name = "rejected"
		}
		t.Run(name, func(t *testing.T) {
			sc := newTestScheme(t)
			ns := "ops"
			st := newTestStore(t)
			now := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)

			llmConn := makeDefaultLLMConnector(ns)
			llmConn.Spec.Config["verifierModel"] = "gpt-verifier"
			repo := makeTestRepository(ns, "home-ops")
			pb := &faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
				Spec: faberv1beta1.PlaybookSpec{
					Prompt: "Fix issue.",
					Actions: []faberv1beta1.PlaybookAction{
						{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
					},
					Routes: []faberv1beta1.PlaybookRoute{
						{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
					},
				},
				Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
			}
			tp := &faberv1beta1.TrustPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "allow-auto"},
				Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
			}
			auto := &faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-verify"},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
					RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
					Trust:          faberv1beta1.TrustLevelAuto,
				},
				Status: faberv1beta1.AutomationStatus{
					Trust: []faberv1beta1.ActionTrustStatus{{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto}},
				},
			}
			run := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-ver-" + name, UID: types.UID("uid-ver-" + name)},
				Spec: faberv1beta1.AutomationRunSpec{
					AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
					TriggerSource: "manual",
					DedupeKey:     "app-ver",
				},
			}

			verText := `{"approved":true,"summary":"looks safe","issues":[]}`
			if !approved {
				verText = `{"approved":false,"summary":"unsafe change","issues":["breaks selector"]}`
			}
			llmClient := &scriptLLMClient{
				responses: []*llm.Response{
					{Content: `{"action":"fix","title":"Fix","summary":"patch"}`, Usage: llm.Usage{InputTokens: 50, OutputTokens: 20}},
					{Content: verText, Usage: llm.Usage{InputTokens: 30, OutputTokens: 15}},
				},
			}
			sbx := &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}}
			fc := &fakeForgeClient{}
			metrics := observability.NewMetrics()

			cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), llmConn, makeForgeSecret(ns), repo, pb, tp, auto, run)
			rec := &AutomationRunReconciler{
				Client:           cl,
				Scheme:           sc,
				Store:            st,
				Metrics:          metrics,
				SandboxProvider:  sbx,
				ForgeFactory:     func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
				LLMClientFactory: staticLLMFactory(llmClient),
				Now:              fixedClock(now),
			}

			if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			var got faberv1beta1.AutomationRun
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
				t.Fatalf("get run: %v", err)
			}
			if approved {
				if got.Status.Phase != faberv1beta1.RunPhaseSucceeded || got.Status.PR == nil || got.Status.PR.Number != 77 {
					t.Fatalf("expected Succeeded with PR #77, got phase=%s pr=%+v err=%q", got.Status.Phase, got.Status.PR, got.Status.Error)
				}
				if got.Status.Evidence == nil || !strings.HasPrefix(got.Status.Evidence.VerdictDigest, "sha256:") {
					t.Fatalf("expected sealed status.evidence.verdictDigest, got %+v", got.Status.Evidence)
				}
			} else if got.Status.Phase != faberv1beta1.RunPhaseFailed || len(fc.prCalls) != 0 {
				t.Fatalf("expected Failed with 0 PR calls on verifier rejection, got phase=%s prCalls=%d", got.Status.Phase, len(fc.prCalls))
			}
		})
	}
}

func TestResolveValidationCommandsProfilesAndInvalidRejection(t *testing.T) {
	pb := &faberv1beta1.Playbook{
		Spec: faberv1beta1.PlaybookSpec{
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{
					Profiles: []faberv1beta1.ValidatorProfile{faberv1beta1.ValidatorProfileKubeconform},
				},
			},
		},
	}
	repo := &faberv1beta1.Repository{
		Spec: faberv1beta1.RepositorySpec{
			Validator: &faberv1beta1.RepositoryValidator{
				Profiles: []faberv1beta1.ValidatorProfile{
					faberv1beta1.ValidatorProfileKubeconform,
					faberv1beta1.ValidatorProfileHelmTemplate,
				},
				Command: []string{"helm template .", "kustomize build kubernetes/"},
			},
		},
	}

	cmds := ResolveValidationCommands(repo, pb)
	if len(cmds) != 3 {
		t.Fatalf("expected 3 deduplicated validation commands, got %v", cmds)
	}
	if _, ok := ExpandValidatorProfile("bogus-profile"); ok {
		t.Fatalf("expected unknown validator profile to be rejected")
	}
}

func TestResolveValidationCommandsRepoCommandOverridesPlaybookProfiles(t *testing.T) {
	pb := &faberv1beta1.Playbook{
		Spec: faberv1beta1.PlaybookSpec{
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{
					Profiles: []faberv1beta1.ValidatorProfile{faberv1beta1.ValidatorProfileKubeconform},
				},
			},
			Limits: &faberv1beta1.RunLimits{
				Timeout: &metav1.Duration{Duration: 8 * time.Minute},
			},
		},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Validator: &faberv1beta1.RepositoryValidator{
				Command: []string{"kubeconform -strict -ignore-missing-schemas kubernetes/apps"},
			},
		},
	}

	cmds := ResolveValidationCommands(repo, pb)
	if len(cmds) != 1 || cmds[0] != "kubeconform -strict -ignore-missing-schemas kubernetes/apps" {
		t.Fatalf("expected repo validator command to override playbook profile, got %v", cmds)
	}

	cfg := resolveTier1Config(repo, nil, pb)
	if cfg.timeout != 10*time.Minute {
		t.Fatalf("resolveTier1Config timeout = %s, want 10m (8m limit + 2m grace)", cfg.timeout)
	}
}

type stubRBACChecker struct {
	allowed bool
	reason  string
}

func (s *stubRBACChecker) Check(_ context.Context, _ RBACCheckRequest) (bool, string, error) {
	return s.allowed, s.reason, nil
}

var _ = apiextensionsv1.JSON{}

func TestConnectorReconcilerDatasourceValidation(t *testing.T) {
	sc := newTestScheme(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ns := "faber-ds-test"

	validConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "github-releases", Namespace: ns, Generation: 1},
		Spec: faberv1beta1.ConnectorSpec{
			Type:   faberv1beta1.ConnectorTypeDatasource,
			URL:    "https://api.github.com",
			Config: map[string]string{"kind": "github-releases"},
		},
	}
	badKindConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-kind", Namespace: ns, Generation: 1},
		Spec: faberv1beta1.ConnectorSpec{
			Type:   faberv1beta1.ConnectorTypeDatasource,
			URL:    "https://api.github.com",
			Config: map[string]string{"kind": "unsupported-ds"},
		},
	}
	badSchemeConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-scheme", Namespace: ns, Generation: 1},
		Spec: faberv1beta1.ConnectorSpec{
			Type: faberv1beta1.ConnectorTypeDatasource,
			URL:  "grpc://factory.talos.dev:443",
		},
	}

	cl := newFakeClient(t, sc, validConn, badKindConn, badSchemeConn)
	rec := &ConnectorReconciler{Client: cl, Scheme: sc, Now: fixedClock(now)}

	for _, name := range []string{validConn.Name, badKindConn.Name, badSchemeConn.Name} {
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: ns, Name: name},
		}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
	}

	var gotValid, gotBadKind, gotBadScheme faberv1beta1.Connector
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: validConn.Name}, &gotValid); err != nil {
		t.Fatalf("get validConn: %v", err)
	}
	if !gotValid.Status.Ready || gotValid.Status.ResolvedHost != "api.github.com" {
		t.Fatalf("expected valid datasource connector ready, got %+v", gotValid.Status)
	}

	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: badKindConn.Name}, &gotBadKind); err != nil {
		t.Fatalf("get badKindConn: %v", err)
	}
	if gotBadKind.Status.Ready {
		t.Fatalf("expected datasource connector with unsupported kind to be not ready")
	}

	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: badSchemeConn.Name}, &gotBadScheme); err != nil {
		t.Fatalf("get badSchemeConn: %v", err)
	}
	if gotBadScheme.Status.Ready {
		t.Fatalf("expected datasource connector with grpc:// URL to be not ready")
	}
}

func TestConnectorReconcilerBedrockProtocolAndBuildLLMClientRegion(t *testing.T) {
	sc := newTestScheme(t)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ns := "faber-bedrock-test"

	conns := []*faberv1beta1.Connector{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bedrock-native", Namespace: ns, Generation: 1},
			Spec: faberv1beta1.ConnectorSpec{
				Type:   faberv1beta1.ConnectorTypeLLM,
				URL:    "https://bedrock-runtime.eu-central-1.amazonaws.com",
				Config: map[string]string{"protocol": "bedrock", "region": "eu-central-1"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bedrock-alias-1", Namespace: ns, Generation: 1},
			Spec: faberv1beta1.ConnectorSpec{
				Type:   faberv1beta1.ConnectorTypeLLM,
				URL:    "https://bedrock-runtime.us-east-1.amazonaws.com",
				Config: map[string]string{"protocol": "aws-bedrock", "awsRegion": "us-east-1"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bedrock-alias-2", Namespace: ns, Generation: 1},
			Spec: faberv1beta1.ConnectorSpec{
				Type:   faberv1beta1.ConnectorTypeLLM,
				URL:    "https://bedrock-runtime.us-west-2.amazonaws.com",
				Config: map[string]string{"protocol": "bedrock-converse", "region": "us-west-2"},
			},
		},
	}

	cl := newFakeClient(t, sc, conns[0], conns[1], conns[2])
	connRec := &ConnectorReconciler{Client: cl, Scheme: sc, Now: fixedClock(now)}

	for _, c := range conns {
		if _, err := connRec.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: ns, Name: c.Name},
		}); err != nil {
			t.Fatalf("reconcile %s: %v", c.Name, err)
		}
		var got faberv1beta1.Connector
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: c.Name}, &got); err != nil {
			t.Fatalf("get %s: %v", c.Name, err)
		}
		if !got.Status.Ready {
			t.Fatalf("expected Bedrock connector %s to be Ready, got %+v", c.Name, got.Status)
		}
	}

	// Verify buildLLMClient passes AWSRegion from config["region"] and config["awsRegion"].
	var captured []llm.ClientConfig
	runRec := &AutomationRunReconciler{
		Client: cl,
		LLMClientFactory: func(cfg llm.ClientConfig) (llm.Client, error) {
			captured = append(captured, cfg)
			return llm.NewClient(cfg)
		},
	}
	if _, err := runRec.buildLLMClient(context.Background(), ns, conns[0]); err != nil {
		t.Fatalf("buildLLMClient region: %v", err)
	}
	if _, err := runRec.buildLLMClient(context.Background(), ns, conns[1]); err != nil {
		t.Fatalf("buildLLMClient awsRegion: %v", err)
	}
	if len(captured) != 2 {
		t.Fatalf("expected 2 client configs, got %d", len(captured))
	}
	if captured[0].Protocol != llm.ProtocolBedrock || captured[0].AWSRegion != "eu-central-1" {
		t.Errorf("unexpected config[0]: %+v", captured[0])
	}
	if captured[1].Protocol != llm.Protocol("aws-bedrock") || captured[1].AWSRegion != "us-east-1" {
		t.Errorf("unexpected config[1]: %+v", captured[1])
	}
}

func TestExtractModelVendorAmazonBedrock(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{"amazon.nova-pro-v1:0", "amazon"},
		{"eu.amazon.nova-lite-v1:0", "amazon"},
		{"us.amazon.nova-micro-v1:0", "amazon"},
		{"amazon.titan-text-premier-v1:0", "amazon"},
		{"bedrock/amazon.nova-pro-v1:0", "amazon"},
		{"amazon/nova-pro", "amazon"},
		{"us.amazon.future-model-v1:0", "amazon"},
		{"eu.anthropic.claude-sonnet-4-20250514-v1:0", "anthropic"},
		{"us.meta.llama3-3-70b-instruct-v1:0", "meta"},
		{"us.deepseek.r1-v1:0", "deepseek"},
		{"nvidia.nemotron-super-3-120b", "nvidia"},
		{"mistral.devstral-2-123b", "mistral"},
		{"devstral-2-123b", "mistral"},
		{"qwen.qwen3-coder-30b-a3b-v1:0", "alibaba"},
		{"qwen.qwen3-235b-a22b-2507-v1:0", "alibaba"},
		{"openai.gpt-oss-120b-1:0", "openai"},
		{"zai.glm-4.7-flash", "zhipu"},
		{"minimax.minimax-m2.5", "minimax"},
	}
	for _, tc := range cases {
		if got := ExtractModelVendor(tc.model); got != tc.want {
			t.Errorf("ExtractModelVendor(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}
