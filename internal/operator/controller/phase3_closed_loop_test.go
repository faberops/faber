package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
	"github.com/faberops/faber/internal/upgrades/datasource"
)

type recordingLLMClient struct {
	mu       sync.Mutex
	requests []llm.Request
	respond  func(req llm.Request) (*llm.Response, error)
}

func (c *recordingLLMClient) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	fn := c.respond
	c.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return &llm.Response{
		Content: `{"decision":"APPROVE","riskScore":1,"destructiveChanges":false,"rationale":"safe patch bump"}`,
		Model:   req.Model,
		Usage:   llm.Usage{InputTokens: 120, OutputTokens: 32, CostUSD: 0.001},
	}, nil
}

func makeFluxHelmRelease(ns, name string, ready bool, reason, message string) *unstructured.Unstructured {
	statusVal := "True"
	if !ready {
		statusVal = "False"
	}
	u := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    "Ready",
						"status":  statusVal,
						"reason":  reason,
						"message": message,
					},
				},
			},
		},
	}
	return u
}

func newPhase3Scheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	sc.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"},
		&unstructured.Unstructured{},
	)
	sc.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmReleaseList"},
		&unstructured.UnstructuredList{},
	)
	sc.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"},
		&unstructured.Unstructured{},
	)
	sc.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "KustomizationList"},
		&unstructured.UnstructuredList{},
	)
	return sc
}

func makeTestUpgradeManifest() (string, []byte, upgrades.RunInput) {
	file := "kubernetes/apps/media/demo/helmrelease.yaml"
	orig := []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: demo\n  namespace: media\nspec:\n  values:\n    controllers:\n      main:\n        containers:\n          app:\n            image:\n              repository: ghcr.io/acme/demo\n              tag: 1.2.3\n")
	start := strings.Index(string(orig), "1.2.3")
	runIn := upgrades.RunInput{
		Repo:             "acme/gitops",
		Key:              "ghcr.io/acme/demo@1.2.4",
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      "ghcr.io/acme/demo",
		UpdateType:       upgrades.UpdateTypePatch,
		FastPathEligible: true,
		Changes: []upgrades.VersionChange{
			{
				Dependency: upgrades.Dependency{
					File:         file,
					Line:         14,
					VersionSpan:  upgrades.Span{Line: 14, StartOffset: start, EndOffset: start + len("1.2.3"), MatchText: "1.2.3"},
					Manager:      faberv1beta1.DependencyManagerK8sImage,
					Datasource:   "oci",
					PackageName:  "ghcr.io/acme/demo",
					CurrentValue: "1.2.3",
					WorkloadName: "demo",
					Metadata:     map[string]string{"namespace": "media"},
				},
				NewVersion: "1.2.4",
			},
		},
		PreflightSignals: upgrades.PreflightSignals{
			Healthy:           true,
			Workload:          "demo",
			WorkloadNamespace: "media",
		},
	}
	return file, orig, runIn
}

func TestPhase3AITLHappyPathPRToVerifiedTrustEarned(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ns := "faber-system"
	baseNow := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	curNow := baseNow
	nowFn := func() time.Time { return curNow }

	sc := newPhase3Scheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "phase3-happy.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	// Seed an active Gold operational memory rule so we verify Model B receives it.
	memSvc, err := memory.NewService(memory.ServiceConfig{Store: st, Now: nowFn})
	if err != nil {
		t.Fatalf("memory.NewService: %v", err)
	}
	if _, err := memSvc.RecordGold(ctx, memory.RecordInput{
		TenantNamespace: ns,
		AutomationName:  "auto-upgrades",
		Source:          memory.SourcePinned,
		Summary:         "Never alter media PVC claims",
		Content:         "Keep media PVC storageClassName immutable during demo upgrades.",
	}); err != nil {
		t.Fatalf("RecordGold: %v", err)
	}

	filePath, origBytes, runIn := makeTestUpgradeManifest()
	inputBytes, err := json.Marshal(upgrades.BuildRunInputMap(runIn))
	if err != nil {
		t.Fatalf("marshal run input: %v", err)
	}

	llmConn := makeDefaultLLMConnector(ns)
	llmConn.Spec.Config["model"] = "anthropic/claude-sonnet-5-5"
	llmConn.Spec.Config["verifierModel"] = "openai/gpt-6.2-sol"

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-repo"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:               faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator-gitops"},
				Command:            []string{"kubeconform -strict ."},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
		},
	}

	maxRisk := int32(1)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Upgrade dependencies safely.",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{Variant: "gitops"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:                   "open-pr",
					Kind:                   faberv1beta1.ActionKindOpenPR,
					Ceiling:                faberv1beta1.TrustLevelAITL,
					AutoMerge:              true,
					MaxRiskScoreForApprove: &maxRisk,
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{
					Name:   "upgrade-pr",
					When:   `output.action == "open_pr"`,
					Action: "open-pr",
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}

	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "upgrades-trust"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAITL,
			Promotion: &faberv1beta1.PromotionCriteria{
				MinVerified:  2,
				MaxReverted:  0,
				MinPrecision: "0.95",
				WindowDays:   30,
				AutoPromote:  true,
			},
		},
	}

	earnedAt := metav1.NewTime(baseNow.Add(-24 * time.Hour))
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-upgrades"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelAITL,
			Memory:         true,
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{
					Action:           "open-pr",
					Earned:           faberv1beta1.TrustLevelAITL,
					Effective:        faberv1beta1.TrustLevelAITL,
					VerifiedCount:    1,
					LastTransitionAt: &earnedAt,
				},
			},
		},
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "run-aitl-happy",
			Labels: map[string]string{
				trigger.LabelAutomation:    auto.Name,
				trigger.LabelTriggerSource: trigger.TriggerSourceDependencyScan,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: trigger.TriggerSourceDependencyScan,
			DedupeKey:     "ghcr.io/acme/demo@1.2.4",
			Input:         &apiextensionsv1.JSON{Raw: inputBytes},
		},
	}

	healthyHR := makeFluxHelmRelease("media", "demo", true, "ReconciliationSucceeded", "Release reconciliation succeeded")
	cl := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}, &faberv1beta1.Playbook{}).
		WithObjects(makeLLMKeySecret(ns, "llm-secret"), llmConn, repo, pb, tp, auto, run, healthyHR).
		Build()

	cs := k8sfake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-6f7b8-abcde",
			Namespace: "media",
			Labels:    map[string]string{"app.kubernetes.io/name": "demo"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true},
			},
		},
	})

	fc := &fakeForgeClient{
		prChecks: &forge.PRChecksResult{
			PRNumber: 77,
			HeadSHA:  "deadbeef1234",
			State:    forge.PRCheckStatePassing,
			Checks: []forge.PRCheckSummary{
				{Name: "ci/kubeconform", State: forge.PRCheckStatePassing, Conclusion: "success"},
			},
			Summary: "passing (1 passing, 0 pending, 0 failing)",
		},
	}

	llmRec := &recordingLLMClient{
		respond: func(req llm.Request) (*llm.Response, error) {
			return &llm.Response{
				Content: `{"decision":"APPROVE","riskScore":1,"destructiveChanges":false,"rationale":"Patch image bump 1.2.3 -> 1.2.4 with passing CI and zero CRD/PVC changes."}`,
				Model:   req.Model,
				Usage:   llm.Usage{InputTokens: 200, OutputTokens: 40, CostUSD: 0.002},
			}, nil
		},
	}

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: nowFn})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := audit.Close(); closeErr != nil {
			t.Errorf("close audit: %v", closeErr)
		}
	})

	sbProv := &fakeUpgradeSandboxProvider{
		baseFiles: map[string][]byte{filePath: origBytes},
	}

	rec := &AutomationRunReconciler{
		Client:        cl,
		Scheme:        sc,
		Store:         st,
		Audit:         audit,
		Now:           nowFn,
		MemoryEnabled: true,
		ForgeFactory:  func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return llmRec, nil
		},
		SandboxFactory: func(context.Context, SandboxBuildRequest) (runner.SandboxProvider, error) {
			return sbProv, nil
		},
		UpstreamBriefBuilder: func(context.Context, upgrades.UpstreamBriefRequest) (*upgrades.UpstreamBrief, error) {
			return &upgrades.UpstreamBrief{
				PackageName:   "ghcr.io/acme/demo",
				UpstreamOwner: "acme",
				UpstreamRepo:  "demo",
				OldTag:        "1.2.3",
				NewTag:        "1.2.4",
				Releases:      []datasource.Release{{Version: "1.2.4", Body: "Bug fix release"}},
			}, nil
		},
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("Reconcile AITL happy path: %v", err)
	}

	var gotRun faberv1beta1.AutomationRun
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded after AITL approve & merge, got phase=%s err=%q", gotRun.Status.Phase, gotRun.Status.Error)
	}
	if gotRun.Status.PR == nil || gotRun.Status.PR.Number != 77 || gotRun.Status.PR.State != faberv1beta1.PullRequestStateMerged {
		t.Fatalf("expected merged PR #77, got %+v", gotRun.Status.PR)
	}
	if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStatePending {
		t.Fatalf("expected Pending post-merge verification, got %+v", gotRun.Status.Verification)
	}
	if gotRun.Status.Verification.AITLGatekeeper == nil ||
		gotRun.Status.Verification.AITLGatekeeper.Decision != faberv1beta1.AITLGatekeeperDecisionApprove ||
		!gotRun.Status.Verification.AITLGatekeeper.Merged {
		t.Fatalf("expected AITLGatekeeper APPROVE + Merged=true, got %+v", gotRun.Status.Verification.AITLGatekeeper)
	}

	// Verify real PR opened, audit comment posted, faber/review: success set, MergePR called.
	fc.mu.Lock()
	if len(fc.prCalls) != 1 || len(fc.mergeCalls) != 1 || len(fc.commentCalls) != 1 || len(fc.statusCalls) != 1 {
		t.Fatalf("expected 1 PR, 1 MergePR, 1 comment, 1 status; got pr=%d merge=%d comment=%d status=%d",
			len(fc.prCalls), len(fc.mergeCalls), len(fc.commentCalls), len(fc.statusCalls))
	}
	if fc.statusCalls[0].Context != faberv1beta1.DefaultCommitStatusContext || fc.statusCalls[0].State != forge.CommitStatusStateSuccess {
		t.Fatalf("expected faber/review: success commit status, got %+v", fc.statusCalls[0])
	}
	fc.mu.Unlock()

	// Verify Model B received ONLY fresh hard artifacts (diff, verdict digest, CI checks, upstream diff, memory rules).
	llmRec.mu.Lock()
	if len(llmRec.requests) != 1 {
		t.Fatalf("expected exactly 1 cross-vendor Model B call (0 author calls on $0 fast path), got %d", len(llmRec.requests))
	}
	prompt := llmRec.requests[0].Messages[0].Content
	for _, want := range []string{"1.2.4", "Verdict Digest", "ci/kubeconform", "Bug fix release", "Never alter media PVC claims"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("expected Model B prompt to contain %q, got:\n%s", want, prompt)
		}
	}
	llmRec.mu.Unlock()

	// Verify aitl.gatekeeper audit event emitted.
	events, err := audit.Query(observability.AuditQuery{EventType: observability.AuditEventAITLGatekeeper})
	if err != nil || len(events) != 1 || events[0].Outcome != "approved" {
		t.Fatalf("expected approved aitl.gatekeeper audit event, got events=%+v err=%v", events, err)
	}

	// Step 2: PostMergeVerifier monitors healthy Flux HelmRelease + healthy Pods over 15m window -> Verified + trust earned.
	pmv, err := NewPostMergeVerifier(PostMergeVerifierConfig{
		K8sClient:          cl,
		Clientset:          cs,
		Store:              st,
		ForgeFactory:       func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		WatchNamespaces:    []string{ns},
		VerificationWindow: 15 * time.Minute,
		MemoryEnabled:      true,
		Audit:              audit,
		Now:                nowFn,
	})
	if err != nil {
		t.Fatalf("NewPostMergeVerifier: %v", err)
	}

	// First check at T+2m -> still Pending.
	curNow = baseNow.Add(2 * time.Minute)
	if err := pmv.VerifyOnce(ctx); err != nil {
		t.Fatalf("VerifyOnce T+2m: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
		t.Fatalf("get run T+2m: %v", err)
	}
	if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStatePending {
		t.Fatalf("expected Pending at T+2m, got %+v", gotRun.Status.Verification)
	}
	if gotRun.Status.Verification.AITLGatekeeper == nil {
		t.Fatalf("expected AITLGatekeeper metadata preserved while Pending")
	}

	// Second check at T+16m -> Verified + earned trust updated.
	curNow = baseNow.Add(16 * time.Minute)
	if err := pmv.VerifyOnce(ctx); err != nil {
		t.Fatalf("VerifyOnce T+16m: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
		t.Fatalf("get run T+16m: %v", err)
	}
	if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStateVerified {
		t.Fatalf("expected Verified at T+16m, got %+v", gotRun.Status.Verification)
	}
	if gotRun.Status.Verification.AITLGatekeeper == nil || gotRun.Status.Verification.AITLGatekeeper.Decision != faberv1beta1.AITLGatekeeperDecisionApprove {
		t.Fatalf("expected AITLGatekeeper preserved after Verified, got %+v", gotRun.Status.Verification.AITLGatekeeper)
	}

	var gotAuto faberv1beta1.Automation
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get automation: %v", err)
	}
	if len(gotAuto.Status.Trust) == 0 || gotAuto.Status.Trust[0].VerifiedCount < 1 {
		t.Fatalf("expected earned trust credit recorded on Automation.status.trust[], got %+v", gotAuto.Status.Trust)
	}
}

func TestPhase3ClosedLoopRegressionSingleAndFanOut(t *testing.T) {
	t.Parallel()

	t.Run("single app CrashLoopBackOff triggers revert, quarantine, Bronze memory, demotion, notify, and scan skip", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		ns := "faber-system"
		now := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return now }

		sc := newPhase3Scheme(t)
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "phase3-single-reg.db")})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := st.Close(); closeErr != nil {
				t.Errorf("close sqlite: %v", closeErr)
			}
		})

		_, _, runIn := makeTestUpgradeManifest()
		inputBytes, err := json.Marshal(upgrades.BuildRunInputMap(runIn))
		if err != nil {
			t.Fatalf("marshal run input: %v", err)
		}

		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-repo"},
			Spec: faberv1beta1.RepositorySpec{
				URL: "https://github.com/acme/gitops",
				Forge: faberv1beta1.ForgeConfig{
					Provider:      faberv1beta1.ForgeProviderGitHub,
					Owner:         "acme",
					Repo:          "gitops",
					DefaultBranch: "main",
				},
			},
		}
		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "upgrader"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Upgrade",
				Actions: []faberv1beta1.PlaybookAction{
					{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAITL},
				},
			},
			Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tp"},
			Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-demo"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
				RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
				Trust:          faberv1beta1.TrustLevelAITL,
				Memory:         true,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "open-pr", Earned: faberv1beta1.TrustLevelAITL, Effective: faberv1beta1.TrustLevelAITL},
				},
			},
		}
		finished := metav1.NewTime(now.Add(-5 * time.Minute))
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-reg-single"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: trigger.TriggerSourceDependencyScan,
				Input:         &apiextensionsv1.JSON{Raw: inputBytes},
			},
			Status: faberv1beta1.AutomationRunStatus{
				Phase:         faberv1beta1.RunPhaseSucceeded,
				FinishedAt:    &finished,
				TranscriptRef: "run-uuid-single",
				PR: &faberv1beta1.PullRequestStatus{
					Number:    42,
					URL:       "https://github.com/acme/gitops/pull/42",
					Branch:    "agent/auto-demo/demo",
					CommitSHA: "badmerge42",
					State:     faberv1beta1.PullRequestStateMerged,
				},
				ActionResults: []faberv1beta1.ActionResultStatus{
					{ActionName: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Status: "succeeded"},
				},
			},
		}

		cl := fake.NewClientBuilder().
			WithScheme(sc).
			WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
			WithObjects(repo, pb, tp, auto, run).
			Build()

		// Crashing pod + Warning event containing a secret token to verify Bronze redaction.
		cs := k8sfake.NewClientset(
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "demo-crash-0",
					Namespace: "media",
					Labels:    map[string]string{"app.kubernetes.io/name": "demo"},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "app",
							Ready: false,
							State: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{
									Reason:  "CrashLoopBackOff",
									Message: "back-off restarting failed container; token=ghp_1234567890abcdefghijklmnopqrstuvwxyz",
								},
							},
						},
					},
				},
			},
		)

		fc := &fakeForgeClient{}
		notifier := &fakeEventNotifier{}
		audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: nowFn})
		if err != nil {
			t.Fatalf("NewAuditLogger: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := audit.Close(); closeErr != nil {
				t.Errorf("close audit: %v", closeErr)
			}
		})

		pmv, err := NewPostMergeVerifier(PostMergeVerifierConfig{
			K8sClient:          cl,
			Clientset:          cs,
			Store:              st,
			ForgeFactory:       func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
			Notifier:           notifier,
			WatchNamespaces:    []string{ns},
			VerificationWindow: 15 * time.Minute,
			MemoryEnabled:      true,
			Audit:              audit,
			Now:                nowFn,
		})
		if err != nil {
			t.Fatalf("NewPostMergeVerifier: %v", err)
		}

		if err := pmv.VerifyOnce(ctx); err != nil {
			t.Fatalf("VerifyOnce regression: %v", err)
		}
		// Run a second sweep to verify CreateRevertPR idempotency.
		if err := pmv.VerifyOnce(ctx); err != nil {
			t.Fatalf("VerifyOnce second sweep: %v", err)
		}

		var gotRun faberv1beta1.AutomationRun
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStateFailed {
			t.Fatalf("expected VerificationStateFailed, got %+v", gotRun.Status.Verification)
		}
		if gotRun.Status.Verification.RevertPRURL == "" || gotRun.Annotations[faberv1beta1.AnnotationRevertPRURL] == "" {
			t.Fatalf("expected RevertPRURL recorded on status and annotation, got status=%+v ann=%+v", gotRun.Status.Verification, gotRun.Annotations)
		}
		if len(gotRun.Status.Verification.QuarantinedVersions) != 1 || gotRun.Status.Verification.QuarantinedVersions[0] != "ghcr.io/acme/demo@1.2.4" {
			t.Fatalf("expected quarantined version ghcr.io/acme/demo@1.2.4, got %+v", gotRun.Status.Verification.QuarantinedVersions)
		}

		// 1. Revert PR opened ONCE idempotently.
		fc.mu.Lock()
		if len(fc.revertCalls) != 1 || fc.revertCalls[0].PRNumber != 42 {
			t.Fatalf("expected exactly 1 CreateRevertPR call for PR #42, got %+v", fc.revertCalls)
		}
		fc.mu.Unlock()

		// 2. Version quarantine persisted in UpgradeStore and skipped by PlanUpgrades.
		quarantined, qRec, err := st.IsVersionQuarantined(ctx, ns, "acme/gitops", "ghcr.io/acme/demo", "1.2.4", now)
		if err != nil || !quarantined || qRec == nil || qRec.RunID != "run-uuid-single" {
			t.Fatalf("expected version quarantine in UpgradeStore with run_id=run-uuid-single, got ok=%v rec=%+v err=%v", quarantined, qRec, err)
		}
		planRes, err := upgrades.PlanUpgrades(ctx, upgrades.PlanRequest{
			TenantNamespace: ns,
			Repo:            "acme/gitops",
			Now:             now.Add(10 * 24 * time.Hour),
			Store:           st,
			Candidates: []upgrades.UpdateCandidate{
				{
					Dependency: runIn.Changes[0].Dependency,
					NewVersion: "1.2.4",
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanUpgrades after quarantine: %v", err)
		}
		if len(planRes.Planned) != 0 || len(planRes.Skipped) != 1 || planRes.Skipped[0].Reason != upgrades.SkipReasonQuarantined {
			t.Fatalf("expected quarantined version skipped by subsequent scan, got planned=%d skipped=%+v", len(planRes.Planned), planRes.Skipped)
		}

		// 3. Redacted Bronze operational memory recorded.
		mems, err := st.ListMemoryEntries(ctx, store.MemoryListFilter{TenantNamespace: ns, Tier: store.MemoryTierBronze})
		if err != nil || len(mems) != 1 {
			t.Fatalf("expected 1 Bronze memory entry, got len=%d err=%v", len(mems), err)
		}
		if mems[0].Tier != store.MemoryTierBronze || !strings.Contains(mems[0].Content, "ghcr.io/acme/demo@1.2.4") || strings.Contains(mems[0].Content, "ghp_1234567890") {
			t.Fatalf("expected redacted Bronze memory with package+version, got %+v", mems[0])
		}

		// 4. Trust instantly demoted from AITL back to HITL.
		var gotAuto faberv1beta1.Automation
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
			t.Fatalf("get automation: %v", err)
		}
		if len(gotAuto.Status.Trust) == 0 || gotAuto.Status.Trust[0].Earned != faberv1beta1.TrustLevelHITL {
			t.Fatalf("expected earned trust instantly demoted to HITL, got %+v", gotAuto.Status.Trust)
		}

		// 5. High-signal notification sent.
		notifier.mu.Lock()
		if len(notifier.events) != 1 || !strings.Contains(notifier.events[0].Summary, "Trust demoted to HITL") {
			t.Fatalf("expected high-signal regression notification, got %+v", notifier.events)
		}
		notifier.mu.Unlock()
	})

	t.Run("shared-chart fan-out monitors ALL affectedReleases and catches Flux Ready=False on 3rd release", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		ns := "faber-system"
		now := time.Date(2026, 12, 2, 13, 30, 0, 0, time.UTC)
		nowFn := func() time.Time { return now }

		sc := newPhase3Scheme(t)
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "phase3-fanout-reg.db")})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := st.Close(); closeErr != nil {
				t.Errorf("close sqlite: %v", closeErr)
			}
		})

		fanOutIn := upgrades.RunInput{
			Repo:        "acme/gitops",
			Key:         "oci://ghcr.io/bjw-s-labs/helm/app-template@4.0.0",
			Kind:        upgrades.UpgradeKindSharedOCIAtomic,
			PackageName: "oci://ghcr.io/bjw-s-labs/helm/app-template",
			UpdateType:  upgrades.UpdateTypeMajor,
			FanOut: &upgrades.FanOutInfo{
				Strategy:         upgrades.FanOutStrategyAtomicHITL,
				Threshold:        3,
				AffectedReleases: []string{"media/app-a", "media/app-b", "media/app-c"},
			},
			Changes: []upgrades.VersionChange{
				{
					Dependency: upgrades.Dependency{
						File:             "kubernetes/apps/media/shared-oci.yaml",
						Manager:          faberv1beta1.DependencyManagerFluxOCI,
						Datasource:       "oci",
						PackageName:      "oci://ghcr.io/bjw-s-labs/helm/app-template",
						CurrentValue:     "3.7.3",
						AffectedReleases: []string{"media/app-a", "media/app-b", "media/app-c"},
					},
					NewVersion: "4.0.0",
				},
			},
		}
		inputBytes, err := json.Marshal(upgrades.BuildRunInputMap(fanOutIn))
		if err != nil {
			t.Fatalf("marshal fan-out input: %v", err)
		}

		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-repo"},
			Spec: faberv1beta1.RepositorySpec{
				URL: "https://github.com/acme/gitops",
				Forge: faberv1beta1.ForgeConfig{
					Provider: faberv1beta1.ForgeProviderGitHub,
					Owner:    "acme",
					Repo:     "gitops",
				},
			},
		}
		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "upgrader"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt:  "Upgrade",
				Actions: []faberv1beta1.PlaybookAction{{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAITL}},
			},
			Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tp"},
			Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-fanout"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
				RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
				Trust:          faberv1beta1.TrustLevelAITL,
				Memory:         true,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "open-pr", Earned: faberv1beta1.TrustLevelAITL, Effective: faberv1beta1.TrustLevelAITL},
				},
			},
		}
		finished := metav1.NewTime(now.Add(-5 * time.Minute))
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-reg-fanout"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: trigger.TriggerSourceDependencyScan,
				Input:         &apiextensionsv1.JSON{Raw: inputBytes},
			},
			Status: faberv1beta1.AutomationRunStatus{
				Phase:         faberv1beta1.RunPhaseSucceeded,
				FinishedAt:    &finished,
				TranscriptRef: "run-uuid-fanout",
				PR: &faberv1beta1.PullRequestStatus{
					Number:    55,
					URL:       "https://github.com/acme/gitops/pull/55",
					CommitSHA: "fanoutmerge55",
					State:     faberv1beta1.PullRequestStateMerged,
				},
				ActionResults: []faberv1beta1.ActionResultStatus{
					{ActionName: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Status: "succeeded"},
				},
			},
		}

		hrA := makeFluxHelmRelease("media", "app-a", true, "ReconciliationSucceeded", "ok")
		hrB := makeFluxHelmRelease("media", "app-b", true, "ReconciliationSucceeded", "ok")
		hrC := makeFluxHelmRelease("media", "app-c", false, "UpgradeFailed", "template rendering error in app-c")

		cl := fake.NewClientBuilder().
			WithScheme(sc).
			WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
			WithObjects(repo, pb, tp, auto, run, hrA, hrB, hrC).
			Build()

		fc := &fakeForgeClient{}
		notifier := &fakeEventNotifier{}

		pmv, err := NewPostMergeVerifier(PostMergeVerifierConfig{
			K8sClient:          cl,
			Store:              st,
			ForgeFactory:       func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
			Notifier:           notifier,
			WatchNamespaces:    []string{ns},
			VerificationWindow: 15 * time.Minute,
			MemoryEnabled:      true,
			Now:                nowFn,
		})
		if err != nil {
			t.Fatalf("NewPostMergeVerifier: %v", err)
		}

		if err := pmv.VerifyOnce(ctx); err != nil {
			t.Fatalf("VerifyOnce fan-out regression: %v", err)
		}

		var gotRun faberv1beta1.AutomationRun
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
			t.Fatalf("get fan-out run: %v", err)
		}
		if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStateFailed {
			t.Fatalf("expected Failed when 3rd affectedRelease HelmRelease Ready=False, got %+v", gotRun.Status.Verification)
		}
		if !strings.Contains(gotRun.Status.Verification.Message, "media/app-c") {
			t.Fatalf("expected failure message to identify media/app-c, got %q", gotRun.Status.Verification.Message)
		}
		if gotRun.Status.Verification.RevertPRURL == "" {
			t.Fatalf("expected auto-revert PR URL on fan-out failure")
		}
		quarantined, _, err := st.IsVersionQuarantined(ctx, ns, "acme/gitops", "oci://ghcr.io/bjw-s-labs/helm/app-template", "4.0.0", now)
		if err != nil || !quarantined {
			t.Fatalf("expected shared chart 4.0.0 quarantined, got ok=%v err=%v", quarantined, err)
		}
		var gotAuto faberv1beta1.Automation
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
			t.Fatalf("get auto-fanout: %v", err)
		}
		if gotAuto.Status.Trust[0].Earned != faberv1beta1.TrustLevelHITL {
			t.Fatalf("expected fan-out automation demoted to HITL, got %+v", gotAuto.Status.Trust)
		}
	})
}

func TestPhase3AITLHardGuardsFailClosedToHITL(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC) // Wednesday 14:00 UTC
	zero := int32(0)
	one := int32(1)

	makeValidBase := func() AITLGatekeeperRequest {
		evIn := &effective.EvidenceInput{
			InputsDigest:      "sha256:in1",
			ModelDigest:       "sha256:mod1",
			SandboxClaimName:  "sbx-1",
			SandboxClass:      "gvisor",
			ValidatorCommand:  "kubeconform -strict .",
			ValidatorExitCode: 0,
			DiffFiles:         1,
			DiffLines:         2,
			SecretScanPassed:  true,
		}
		digest := effective.ComputeVerdictDigest(*evIn)
		secOK := true
		exitZero := int32(0)
		ts := metav1.NewTime(now)
		return AITLGatekeeperRequest{
			RunID:                 "run-guard-test",
			Automation:            &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "auto-guard"}},
			Action:                &faberv1beta1.PlaybookAction{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, MaxRiskScoreForApprove: &one},
			TrustPolicy:           &faberv1beta1.TrustPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "tp"}, Spec: faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL}},
			PRNumber:              77,
			PRURL:                 "https://github.com/acme/gitops/pull/77",
			VerifiedHeadSHA:       "deadbeef1234",
			AuthorModel:           "anthropic/claude-sonnet-5-5",
			VerifierModel:         "openai/gpt-6.2-sol",
			FastPathDeterministic: false,
			Diff: &sandbox.DiffResult{
				ChangedFiles: 1,
				ChangedLines: 2,
				Additions: []sandbox.FileChange{
					{Path: "kubernetes/apps/media/demo/helmrelease.yaml", Content: []byte("tag: 1.2.4\n")},
				},
				UnifiedDiff: "--- a/kubernetes/apps/media/demo/helmrelease.yaml\n+++ b/kubernetes/apps/media/demo/helmrelease.yaml\n-tag: 1.2.3\n+tag: 1.2.4\n",
			},
			Validation: &sandbox.ValidationResult{Passed: true, Log: "ok"},
			Evidence: &faberv1beta1.EvidenceStatus{
				VerdictDigest:     digest,
				SandboxClaimName:  "sbx-1",
				SandboxClass:      "gvisor",
				ValidatorCommand:  "kubeconform -strict .",
				ValidatorExitCode: &exitZero,
				DiffFiles:         1,
				DiffLines:         2,
				SecretScanPassed:  &secOK,
				RecordedAt:        &ts,
			},
			EvidenceInput: evIn,
			Now:           func() time.Time { return now },
		}
	}

	approveLLM := func(risk int32, destructive bool) llm.Client {
		return &recordingLLMClient{
			respond: func(req llm.Request) (*llm.Response, error) {
				return &llm.Response{
					Content: fmt.Sprintf(`{"decision":"APPROVE","riskScore":%d,"destructiveChanges":%t,"rationale":"Model B approved"}`, risk, destructive),
					Model:   req.Model,
				}, nil
			},
		}
	}

	cases := []struct {
		name      string
		mutate    func(req *AITLGatekeeperRequest, fc *fakeForgeClient, st store.Store)
		llmClient llm.Client
		wantGuard string
	}{
		{
			name: "Guard 1a: same vendor via different proxies (alibaba/deepseek vs opencode-go/deepseek)",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.AuthorModel = "alibaba/deepseek-v4.1-flash"
				req.VerifierModel = "opencode-go/deepseek-v4-pro"
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardSameOrUnknownVendor,
		},
		{
			name: "Guard 1b: unknown vendor fails closed",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.AuthorModel = "internal-custom-a"
				req.VerifierModel = "internal-custom-b"
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardSameOrUnknownVendor,
		},
		{
			name: "Guard 2a: riskScore 2 exceeds default maxRiskScoreForApprove 1",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Action.MaxRiskScoreForApprove = nil
			},
			llmClient: approveLLM(2, false),
			wantGuard: AITLGuardRiskScoreExceeded,
		},
		{
			name: "Guard 2b: explicit *int32(&0) maxRiskScoreForApprove is preserved and blocks riskScore 1",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Action.MaxRiskScoreForApprove = &zero
			},
			llmClient: approveLLM(1, false),
			wantGuard: AITLGuardRiskScoreExceeded,
		},
		{
			name:      "Guard 3a: Model B destructiveChanges=true overrides APPROVE",
			mutate:    func(*AITLGatekeeperRequest, *fakeForgeClient, store.Store) {},
			llmClient: approveLLM(0, true),
			wantGuard: AITLGuardDestructiveChanges,
		},
		{
			name: "Guard 3b: deterministic CRD diff overrides Model B APPROVE",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Diff = &sandbox.DiffResult{
					Additions:   []sandbox.FileChange{{Path: "kubernetes/apps/crds/demo-crd.yaml", Content: []byte("kind: CustomResourceDefinition\n")}},
					UnifiedDiff: "+kind: CustomResourceDefinition\n",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardDestructiveChanges,
		},
		{
			name: "Guard 3c: deterministic PVC / volumeClaimTemplates diff overrides Model B APPROVE",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Diff = &sandbox.DiffResult{
					Additions:   []sandbox.FileChange{{Path: "kubernetes/apps/db/sts.yaml", Content: []byte("volumeClaimTemplates:\n  - metadata:\n      name: data\n")}},
					UnifiedDiff: "+volumeClaimTemplates:\n",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardDestructiveChanges,
		},
		{
			name: "Guard 3d: deterministic RBAC / Secret / protected path diff overrides Model B APPROVE",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Diff = &sandbox.DiffResult{
					Additions:   []sandbox.FileChange{{Path: "kubernetes/apps/auth/rbac.yaml", Content: []byte("kind: ClusterRoleBinding\n")}},
					UnifiedDiff: "+kind: ClusterRoleBinding\n",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardDestructiveChanges,
		},
		{
			name: "Guard 3e: deterministic Secret diff overrides Model B APPROVE",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Diff = &sandbox.DiffResult{
					Additions:   []sandbox.FileChange{{Path: "kubernetes/apps/auth/sec.yaml", Content: []byte("kind: Secret\n")}},
					UnifiedDiff: "+kind: Secret\n",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardDestructiveChanges,
		},
		{
			name: "Guard 3f: protected path mutation overrides Model B APPROVE",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Diff = &sandbox.DiffResult{
					Additions:   []sandbox.FileChange{{Path: "talos/controlplane.yaml", Content: []byte("version: v1.12.0\n")}},
					UnifiedDiff: "+version: v1.12.0\n",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardDestructiveChanges,
		},
		{
			name: "Guard 4a: missing sealed status.evidence fails closed",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Evidence = nil
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardEvidenceInvalid,
		},
		{
			name: "Guard 4b: SHA-256 verdict digest mismatch fails closed",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.Evidence.VerdictDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardEvidenceInvalid,
		},
		{
			name: "Guard 5a: PR CI checks pending fails closed",
			mutate: func(_ *AITLGatekeeperRequest, fc *fakeForgeClient, _ store.Store) {
				fc.prChecks = &forge.PRChecksResult{
					PRNumber: 77,
					HeadSHA:  "deadbeef1234",
					State:    forge.PRCheckStatePending,
					Summary:  "pending (0 passing, 1 pending, 0 failing)",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardCIChecksNotPassing,
		},
		{
			name: "Guard 5b: PR CI checks failing fails closed",
			mutate: func(_ *AITLGatekeeperRequest, fc *fakeForgeClient, _ store.Store) {
				fc.prChecks = &forge.PRChecksResult{
					PRNumber: 77,
					HeadSHA:  "deadbeef1234",
					State:    forge.PRCheckStateFailing,
					Summary:  "failing (0 passing, 0 pending, 1 failing)",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardCIChecksNotPassing,
		},
		{
			name: "Guard 5c: live PR head SHA drifted from sandbox-verified head SHA fails closed",
			mutate: func(_ *AITLGatekeeperRequest, fc *fakeForgeClient, _ store.Store) {
				fc.prInfo = &forge.PRInfo{
					State:   faberv1beta1.PullRequestStateOpen,
					HeadSHA: "drifted999999",
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardHeadSHADrift,
		},
		{
			name: "Guard 6a: active TrustPolicy change freeze fails closed",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.TrustPolicy.Spec.ChangeFreeze = []faberv1beta1.ChangeFreezeWindow{
					{
						Name:       "wednesday-peak",
						DaysOfWeek: []string{"wed"},
						StartHour:  12,
						EndHour:    18,
						Timezone:   "UTC",
					},
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardChangeFreezeActive,
		},
		{
			name: "Guard 6b: global system pause / kill switch fails closed",
			mutate: func(_ *AITLGatekeeperRequest, _ *fakeForgeClient, st store.Store) {
				if err := st.SetSystemPauseState(context.Background(), store.SystemPauseState{
					Paused:    true,
					Actor:     "jan",
					Reason:    "incident freeze",
					UpdatedAt: now,
				}); err != nil {
					t.Fatalf("SetSystemPauseState: %v", err)
				}
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardKillSwitchActive,
		},
		{
			name: "Guard 6c: TrustPolicy kill switch fails closed",
			mutate: func(req *AITLGatekeeperRequest, _ *fakeForgeClient, _ store.Store) {
				req.TrustPolicy.Spec.KillSwitch = true
			},
			llmClient: approveLLM(0, false),
			wantGuard: AITLGuardKillSwitchActive,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "guard.db")})
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			t.Cleanup(func() {
				if closeErr := st.Close(); closeErr != nil {
					t.Errorf("close sqlite: %v", closeErr)
				}
			})

			fc := &fakeForgeClient{}
			req := makeValidBase()
			req.Forge = fc
			req.Store = st
			req.LLM = tc.llmClient
			tc.mutate(&req, fc, st)

			res, err := RunAITLPRGatekeeper(context.Background(), req)
			if err != nil {
				t.Fatalf("RunAITLPRGatekeeper: %v", err)
			}
			if res.Approved || res.Merged || res.Decision != faberv1beta1.AITLGatekeeperDecisionEscalateHITL {
				t.Fatalf("expected fail-closed ESCALATE_HITL, got approved=%v merged=%v decision=%s guard=%+v",
					res.Approved, res.Merged, res.Decision, res.GuardResult)
			}
			if res.GuardResult.GuardFailure != tc.wantGuard {
				t.Fatalf("expected guardFailure=%q, got %q (reason=%q all=%v)",
					tc.wantGuard, res.GuardResult.GuardFailure, res.GuardResult.Reason, res.GuardResult.AllFailures)
			}
			fc.mu.Lock()
			if len(fc.mergeCalls) != 0 || len(fc.autoMergeReqs) != 0 {
				t.Fatalf("expected 0 merge calls on guard failure, got merge=%d autoMerge=%d", len(fc.mergeCalls), len(fc.autoMergeReqs))
			}
			if len(fc.commentCalls) != 1 || !strings.Contains(fc.commentCalls[0].Body, tc.wantGuard) {
				t.Fatalf("expected escalation comment naming guard %q, got %+v", tc.wantGuard, fc.commentCalls)
			}
			fc.mu.Unlock()
		})
	}

	// Positive sanity check: explicit *int32(&0) DOES allow riskScore=0 when all guards pass!
	t.Run("explicit *int32(&0) allows riskScore 0 and supports EnableAutoMerge mode", func(t *testing.T) {
		t.Parallel()
		fc := &fakeForgeClient{}
		req := makeValidBase()
		req.Forge = fc
		req.LLM = approveLLM(0, false)
		req.Action.MaxRiskScoreForApprove = &zero
		req.UseAutoMerge = true

		res, err := RunAITLPRGatekeeper(context.Background(), req)
		if err != nil {
			t.Fatalf("RunAITLPRGatekeeper: %v", err)
		}
		if !res.Approved || !res.AutoMerged || res.Decision != faberv1beta1.AITLGatekeeperDecisionApprove {
			t.Fatalf("expected APPROVE + AutoMerged=true for riskScore=0 with max=0, got %+v", res)
		}
		fc.mu.Lock()
		if len(fc.autoMergeReqs) != 1 || len(fc.mergeCalls) != 0 {
			t.Fatalf("expected 1 EnableAutoMerge call and 0 direct MergePR calls, got auto=%d merge=%d", len(fc.autoMergeReqs), len(fc.mergeCalls))
		}
		fc.mu.Unlock()
	})
}

func TestPhase3AITLControllerEscalatesToWaitingApprovalOnGuardFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ns := "faber-system"
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	sc := newPhase3Scheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "phase3-escalate.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	filePath, origBytes, runIn := makeTestUpgradeManifest()
	inputBytes, err := json.Marshal(upgrades.BuildRunInputMap(runIn))
	if err != nil {
		t.Fatalf("marshal escalation input: %v", err)
	}

	llmConn := makeDefaultLLMConnector(ns)
	llmConn.Spec.Config["model"] = "anthropic/claude-sonnet-5-5"
	llmConn.Spec.Config["verifierModel"] = "openai/gpt-6.2-sol"

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-repo"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:               faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator-gitops"},
				Command:            []string{"kubeconform -strict ."},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
		},
	}

	zero := int32(0)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Upgrade",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{Variant: "gitops"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:                   "open-pr",
					Kind:                   faberv1beta1.ActionKindOpenPR,
					Ceiling:                faberv1beta1.TrustLevelAITL,
					AutoMerge:              true,
					MaxRiskScoreForApprove: &zero, // explicit 0 preserved!
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "upgrade-pr", When: `output.action == "open_pr"`, Action: "open-pr"},
			},
		},
		Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tp"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-upgrades"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelAITL,
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "open-pr", Earned: faberv1beta1.TrustLevelAITL, Effective: faberv1beta1.TrustLevelAITL},
			},
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-aitl-escalate"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: trigger.TriggerSourceDependencyScan,
			DedupeKey:     "ghcr.io/acme/demo@1.2.4",
			Input:         &apiextensionsv1.JSON{Raw: inputBytes},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}, &faberv1beta1.Playbook{}).
		WithObjects(makeLLMKeySecret(ns, "llm-secret"), llmConn, repo, pb, tp, auto, run).
		Build()

	fc := &fakeForgeClient{}
	llmRec := &recordingLLMClient{
		respond: func(req llm.Request) (*llm.Response, error) {
			// Model B returns APPROVE with riskScore=1, which exceeds explicit maxRiskScoreForApprove=0!
			return &llm.Response{
				Content: `{"decision":"APPROVE","riskScore":1,"destructiveChanges":false,"rationale":"Model B thinks risk 1 is fine"}`,
				Model:   req.Model,
			}, nil
		},
	}

	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		Now:              nowFn,
		ForgeFactory:     func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) { return llmRec, nil },
		SandboxFactory: func(context.Context, SandboxBuildRequest) (runner.SandboxProvider, error) {
			return &fakeUpgradeSandboxProvider{baseFiles: map[string][]byte{filePath: origBytes}}, nil
		},
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("Reconcile AITL escalation: %v", err)
	}

	var gotRun faberv1beta1.AutomationRun
	if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: run.Name}, &gotRun); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval (HITL fail-closed), got phase=%s err=%q", gotRun.Status.Phase, gotRun.Status.Error)
	}
	if gotRun.Status.PR == nil || gotRun.Status.PR.Number != 77 || gotRun.Status.PR.State != faberv1beta1.PullRequestStateOpen {
		t.Fatalf("expected PR #77 opened and kept open awaiting HITL, got %+v", gotRun.Status.PR)
	}
	if gotRun.Status.Verification == nil || gotRun.Status.Verification.AITLGatekeeper == nil ||
		gotRun.Status.Verification.AITLGatekeeper.Decision != faberv1beta1.AITLGatekeeperDecisionEscalateHITL ||
		gotRun.Status.Verification.AITLGatekeeper.GuardFailure != AITLGuardRiskScoreExceeded {
		t.Fatalf("expected AITLGatekeeper ESCALATE_HITL with risk_score_exceeded, got %+v", gotRun.Status.Verification)
	}
	fc.mu.Lock()
	if len(fc.mergeCalls) != 0 || len(fc.commentCalls) != 1 || !strings.Contains(fc.commentCalls[0].Body, "Model B thinks risk 1 is fine") {
		t.Fatalf("expected 0 merge calls and PR escalation comment with Model B rationale, got merge=%d comments=%+v", len(fc.mergeCalls), fc.commentCalls)
	}
	fc.mu.Unlock()
}
