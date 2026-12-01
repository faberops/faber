package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

// TestV200EvidenceGateBlocksMutationWithoutValidDigestOrPassingEvidence proves
// requirement (a): mutating writes are unconditionally blocked fail-closed
// whenever AutomationRun.status.evidence lacks a valid sha256 verdictDigest or
// passing validation/secret-scan evidence, both on initial execution and on
// HITL approval resume.
func TestV200EvidenceGateBlocksMutationWithoutValidDigestOrPassingEvidence(t *testing.T) {
	t.Run("blocked when validator required but no sandbox validation ran", func(t *testing.T) {
		sc := newTestScheme(t)
		ns := "ops"
		st := newTestStore(t)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		repo := makeTestRepository(ns, "home-ops")
		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Propose a GitOps fix.",
				Requires: &faberv1beta1.PlaybookRequirements{
					Validator: &faberv1beta1.PlaybookValidatorRequirement{
						Required: boolPtr(true),
					},
				},
				Actions: []faberv1beta1.PlaybookAction{
					{
						Name:    "open-pr",
						Kind:    faberv1beta1.ActionKindOpenPR,
						Ceiling: faberv1beta1.TrustLevelAuto,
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
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "allow-auto"},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelAuto,
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-fix"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
				RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
				Trust:          faberv1beta1.TrustLevelAuto,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto},
				},
			},
		}
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-no-evidence", UID: "uid-no-ev"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "manual",
				DedupeKey:     "app-1",
			},
		}

		// Sandbox returns empty diff so no validation ran, yet LLM triggers open_pr.
		sbx := &fakeSandboxProvider{session: &fakeTier1Session{diff: nil}}
		prSink := &fakePRSink{}
		cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, tp, auto, run)

		rec := &AutomationRunReconciler{
			Client:          cl,
			Scheme:          sc,
			Store:           st,
			SandboxProvider: sbx,
			LLMClientFactory: staticLLMFactory(&scriptLLMClient{
				responses: []*llm.Response{{
					Content: `{"action":"fix","title":"Fix deploy","summary":"update replicas"}`,
					Usage:   llm.Usage{InputTokens: 50, OutputTokens: 20},
				}},
			}),
			RouteExecutor: &RouteExecutor{PRSink: prSink},
			Now:           fixedClock(now),
		}

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}

		if prSink.CallCount() != 0 {
			t.Fatalf("expected 0 PR writes without valid evidence verdictDigest, got %d", prSink.CallCount())
		}

		var got faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if got.Status.Phase != faberv1beta1.RunPhaseFailed {
			t.Fatalf("expected Failed phase when evidence gate blocks write, got %s", got.Status.Phase)
		}
		if len(got.Status.ActionResults) != 1 || got.Status.ActionResults[0].Status != "blocked" {
			t.Fatalf("expected blocked action result, got %+v", got.Status.ActionResults)
		}
		if !strings.Contains(got.Status.Error, "verdictDigest") && !strings.Contains(got.Status.ActionResults[0].Message, "verdictDigest") {
			t.Fatalf("expected verdictDigest evidence gate block error, got err=%q action=%+v", got.Status.Error, got.Status.ActionResults[0])
		}
	})

	t.Run("blocked on HITL resume when checkpoint lacks valid verdictDigest", func(t *testing.T) {
		sc := newTestScheme(t)
		ns := "ops"
		st := newTestStore(t)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		repo := makeTestRepository(ns, "home-ops")
		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr-hitl"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Propose a GitOps fix.",
				Actions: []faberv1beta1.PlaybookAction{
					{
						Name:    "open-pr",
						Kind:    faberv1beta1.ActionKindOpenPR,
						Ceiling: faberv1beta1.TrustLevelHITL,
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
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-hitl"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
				RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
				Trust:          faberv1beta1.TrustLevelHITL,
			},
		}
		runID := "run-tampered-evidence"
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
				Name:      "run-hitl-bad-ev",
				UID:       "uid-hitl-bad-ev",
				Annotations: map[string]string{
					faberv1beta1.AnnotationRunID:            runID,
					faberv1beta1.AnnotationApprovalDecision: "approved",
					faberv1beta1.AnnotationApprovalActor:    "alice@example.com",
				},
			},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "manual",
			},
			Status: faberv1beta1.AutomationRunStatus{
				Phase:         faberv1beta1.RunPhaseWaitingApproval,
				TranscriptRef: runID,
			},
		}

		// Save checkpoint with malformed VerdictDigest ("not-a-sha256").
		blob := makeRawJSON(t, RunCheckpoint{
			Output:            []byte(`{"action":"fix","title":"Tampered","summary":"desc"}`),
			MatchedRouteNames: []string{"pr-route"},
			Evidence: &faberv1beta1.EvidenceStatus{
				VerdictDigest:    "not-a-valid-sha256",
				SecretScanPassed: boolPtr(true),
			},
			StartedAt: now.Add(-time.Minute),
		})
		if err := st.CreateRun(context.Background(), &store.Run{
			ID:         runID,
			Namespace:  ns,
			Name:       run.Name,
			PolicyName: auto.Name,
			RepoName:   repo.Name,
			Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
			StartedAt:  now.Add(-time.Minute),
		}); err != nil {
			t.Fatalf("create store run: %v", err)
		}
		if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
			RunID:             runID,
			PolicyNamespace:   ns,
			PolicyName:        auto.Name,
			RepoName:          repo.Name,
			CheckpointBlob:    blob,
			Decision:          store.ApprovalDecisionPending,
			RequiredApprovals: 1,
			ExpiresAt:         now.Add(time.Hour),
			CreatedAt:         now.Add(-time.Minute),
			UpdatedAt:         now.Add(-time.Minute),
		}); err != nil {
			t.Fatalf("save checkpoint: %v", err)
		}

		prSink := &fakePRSink{}
		cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, run)
		rec := &AutomationRunReconciler{
			Client:        cl,
			Scheme:        sc,
			Store:         st,
			RouteExecutor: &RouteExecutor{PRSink: prSink},
			Now:           fixedClock(now),
		}

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile resume failed: %v", err)
		}
		if prSink.CallCount() != 0 {
			t.Fatalf("expected 0 PR writes on tampered verdictDigest, got %d", prSink.CallCount())
		}

		var got faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if got.Status.Phase != faberv1beta1.RunPhaseFailed {
			t.Fatalf("expected Failed phase after evidence block on resume, got %s", got.Status.Phase)
		}
	})
}

// TestV200ServerSideDryRunAllRunsBeforeK8sActionAndBlocksOnFailure proves
// requirement (b): server-side dryRun=All executes BEFORE any k8s_action write,
// records status.evidence.dryRunPassed and recomputes status.evidence.verdictDigest,
// and blocks the real write whenever dryRun=All fails.
func TestV200ServerSideDryRunAllRunsBeforeK8sActionAndBlocksOnFailure(t *testing.T) {
	buildScenario := func(t *testing.T, failDryRun bool) (client.Client, *AutomationRunReconciler, *faberv1beta1.AutomationRun, *[]string) {
		t.Helper()
		sc := newTestScheme(t)
		ns := "ops"
		st := newTestStore(t)
		now := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)

		replicas := int32(2)
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}},
				},
			},
		}
		cs := fake.NewClientset(deploy)
		cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
			return true, &authorizationv1.SelfSubjectAccessReview{
				Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
			}, nil
		})

		var mu sync.Mutex
		var patchOps []string
		cs.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
			pa, ok := a.(k8stesting.PatchActionImpl)
			if !ok {
				return false, nil, nil
			}
			isDryRun := slices.Contains(pa.PatchOptions.DryRun, metav1.DryRunAll)
			mu.Lock()
			if isDryRun {
				patchOps = append(patchOps, "dry-run")
			} else {
				patchOps = append(patchOps, "real-write")
			}
			mu.Unlock()
			if isDryRun {
				if failDryRun {
					return true, nil, errors.New("admission webhook denied patch during dryRun=All")
				}
				return true, deploy.DeepCopy(), nil
			}
			return false, nil, nil
		})

		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "restart-web"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Restart unhealthy web deployment.",
				Actions: []faberv1beta1.PlaybookAction{
					{
						Name:          "restart-deploy",
						Kind:          faberv1beta1.ActionKindK8sAction,
						Ceiling:       faberv1beta1.TrustLevelAuto,
						K8sOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationRolloutRestart},
						BlastRadius: &faberv1beta1.BlastRadius{
							Kinds:      []string{"Deployment"},
							Namespaces: []string{ns},
							MaxObjects: 1,
						},
						Rollback: &faberv1beta1.ActionRollback{
							Snapshot:  boolPtr(true),
							OnFailure: faberv1beta1.PostCheckFailureRollbackAndDemote,
						},
					},
				},
				Routes: []faberv1beta1.PlaybookRoute{
					{
						Name:   "restart-route",
						When:   `output.action == "restart"`,
						Action: "restart-deploy",
					},
				},
			},
			Status: faberv1beta1.PlaybookStatus{
				VerificationState: faberv1beta1.PlaybookVerificationVerified,
			},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "allow-auto"},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelAuto,
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-restart"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
				Trust:       faberv1beta1.TrustLevelAuto,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "restart-deploy", Earned: faberv1beta1.TrustLevelAuto},
				},
			},
		}
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-k8s-dryrun", UID: "uid-k8s-dryrun"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "manual",
			},
		}

		cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, tp, auto, run)
		rec := &AutomationRunReconciler{
			Client:    cl,
			Scheme:    sc,
			Clientset: cs,
			Store:     st,
			LLMClientFactory: staticLLMFactory(&scriptLLMClient{
				responses: []*llm.Response{{
					Content: `{"action":"restart","k8sAction":{"operation":"rollout-restart","targets":[{"kind":"Deployment","namespace":"ops","name":"web"}]}}`,
					Usage:   llm.Usage{InputTokens: 40, OutputTokens: 20},
				}},
			}),
			Now: fixedClock(now),
		}
		return cl, rec, run, &patchOps
	}

	t.Run("dryRun=All succeeds before real write and stamps status.evidence", func(t *testing.T) {
		cl, rec, run, patchOps := buildScenario(t, false)
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}

		var got faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &got); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if got.Status.Phase != faberv1beta1.RunPhaseSucceeded {
			t.Fatalf("expected Succeeded, got %s (err=%q)", got.Status.Phase, got.Status.Error)
		}
		if got.Status.Evidence == nil || got.Status.Evidence.DryRunPassed == nil || !*got.Status.Evidence.DryRunPassed {
			t.Fatalf("expected status.evidence.dryRunPassed=true, got %+v", got.Status.Evidence)
		}
		if !strings.HasPrefix(got.Status.Evidence.VerdictDigest, "sha256:") || len(got.Status.Evidence.VerdictDigest) != len("sha256:")+64 {
			t.Fatalf("expected canonical sha256 verdictDigest, got %q", got.Status.Evidence.VerdictDigest)
		}
		realIdx := slices.Index(*patchOps, "real-write")
		if realIdx <= 0 || (*patchOps)[0] != "dry-run" {
			t.Fatalf("expected dry-run strictly before real-write, got %v", *patchOps)
		}
	})

	t.Run("dryRun=All failure records dryRunPassed=false and blocks real write", func(t *testing.T) {
		cl, rec, run, patchOps := buildScenario(t, true)
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}

		var got faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &got); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if got.Status.Phase != faberv1beta1.RunPhaseFailed {
			t.Fatalf("expected Failed when dryRun=All fails, got %s", got.Status.Phase)
		}
		if got.Status.Evidence == nil || got.Status.Evidence.DryRunPassed == nil || *got.Status.Evidence.DryRunPassed {
			t.Fatalf("expected status.evidence.dryRunPassed=false, got %+v", got.Status.Evidence)
		}
		if slices.Contains(*patchOps, "real-write") {
			t.Fatalf("real write must NEVER execute when dryRun=All fails; ops=%v", *patchOps)
		}
		if len(*patchOps) == 0 || (*patchOps)[0] != "dry-run" {
			t.Fatalf("expected dry-run to have been attempted first, got %v", *patchOps)
		}
		if len(got.Status.ActionResults) != 1 || got.Status.ActionResults[0].Status != "blocked" {
			t.Fatalf("expected blocked action result on dryRun failure, got %+v", got.Status.ActionResults)
		}
	})
}

// TestV200PostCheckFailureAndPRRevertImmediatelyDemoteEarnedTrust proves
// requirement (c): both postCheck failure and PR revert immediately demote
// earned trust on Automation.status.trust[].
func TestV200PostCheckFailureAndPRRevertImmediatelyDemoteEarnedTrust(t *testing.T) {
	t.Run("postCheck failure rolls back and immediately demotes Automation.status.trust[]", func(t *testing.T) {
		sc := newTestScheme(t)
		ns := "ops"
		st := newTestStore(t)
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

		replicas := int32(2)
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "api"},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}},
				},
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas: 1, // Unhealthy (< 3) -> fails postCheck CEL
			},
		}
		cs := fake.NewClientset(deploy)
		cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
			return true, &authorizationv1.SelfSubjectAccessReview{
				Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
			}, nil
		})
		// Emulate kube-apiserver server-side dryRun=All (no mutation during dry-run).
		cs.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if pa, ok := a.(k8stesting.PatchActionImpl); ok && slices.Contains(pa.PatchOptions.DryRun, metav1.DryRunAll) {
				return true, deploy.DeepCopy(), nil
			}
			return false, nil, nil
		})

		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "scale-api"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Scale api deployment.",
				Actions: []faberv1beta1.PlaybookAction{
					{
						Name:          "scale-deploy",
						Kind:          faberv1beta1.ActionKindK8sAction,
						Ceiling:       faberv1beta1.TrustLevelAuto,
						K8sOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationScale},
						BlastRadius: &faberv1beta1.BlastRadius{
							Kinds:      []string{"Deployment"},
							Namespaces: []string{ns},
							MaxObjects: 1,
						},
						Rollback: &faberv1beta1.ActionRollback{
							Snapshot:         boolPtr(true),
							PostCheckDelay:   &metav1.Duration{Duration: time.Millisecond},
							PostCheckTimeout: &metav1.Duration{Duration: 20 * time.Millisecond},
							OnFailure:        faberv1beta1.PostCheckFailureRollbackAndDemote,
							PostCheck: &faberv1beta1.PlaybookPreCheck{
								Name: "api-ready",
								Kubernetes: &faberv1beta1.K8sPreCheck{
									APIVersion: "apps/v1",
									Kind:       "Deployment",
									Namespace:  ns,
									PassWhen:   `items.all(d, d.status.readyReplicas >= 3)`,
								},
							},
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
			Status: faberv1beta1.PlaybookStatus{
				VerificationState: faberv1beta1.PlaybookVerificationVerified,
			},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-policy"},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelAuto,
				Demotion: &faberv1beta1.DemotionPolicy{
					OnPostCheckFailure: boolPtr(true),
					TargetLevel:        faberv1beta1.TrustLevelHITL,
				},
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-scale"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
				Trust:       faberv1beta1.TrustLevelAuto,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "scale-deploy", Earned: faberv1beta1.TrustLevelAuto, Effective: faberv1beta1.TrustLevelAuto},
				},
			},
		}
		run := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-postcheck-fail", UID: "uid-pc-fail"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "manual",
			},
		}

		postRunner, err := action.NewPostCheckRunner(action.PostCheckRunnerConfig{
			Clientset:    cs,
			PollInterval: 5 * time.Millisecond,
			Now:          fixedClock(now),
		})
		if err != nil {
			t.Fatalf("new postCheck runner: %v", err)
		}

		cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, tp, auto, run)
		rec := &AutomationRunReconciler{
			Client:          cl,
			Scheme:          sc,
			Clientset:       cs,
			Store:           st,
			PostCheckRunner: postRunner,
			LLMClientFactory: staticLLMFactory(&scriptLLMClient{
				responses: []*llm.Response{{
					Content: `{"action":"scale","k8sAction":{"operation":"scale","replicas":3,"targets":[{"kind":"Deployment","namespace":"ops","name":"api"}]}}`,
					Usage:   llm.Usage{InputTokens: 40, OutputTokens: 20},
				}},
			}),
			Now: fixedClock(now),
		}

		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}

		var gotAuto faberv1beta1.Automation
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
			t.Fatalf("get automation: %v", err)
		}
		if len(gotAuto.Status.Trust) != 1 {
			t.Fatalf("expected 1 ActionTrustStatus entry, got %+v", gotAuto.Status.Trust)
		}
		ts := gotAuto.Status.Trust[0]
		if ts.Earned != faberv1beta1.TrustLevelHITL {
			t.Fatalf("expected earned trust immediately demoted to HITL after postCheck failure, got %s (reason=%q)", ts.Earned, ts.Reason)
		}
		if ts.RevertedCount < 1 || ts.LastTransitionAt == nil {
			t.Fatalf("expected revertedCount>=1 and LastTransitionAt set, got %+v", ts)
		}
		if !isAutomationCircuitConditionOpen(&gotAuto) {
			t.Fatalf("expected Automation CircuitOpen condition set after postCheck failure")
		}

		// Verify target Deployment replicas rolled back to 2.
		gotDeploy, err := cs.AppsV1().Deployments(ns).Get(context.Background(), "api", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		if gotDeploy.Spec.Replicas == nil || *gotDeploy.Spec.Replicas != 2 {
			var gotVal int32 = -1
			if gotDeploy.Spec.Replicas != nil {
				gotVal = *gotDeploy.Spec.Replicas
			}
			t.Fatalf("expected deployment replicas rolled back to 2, got %d", gotVal)
		}
	})

	t.Run("PR revert immediately demotes Automation.status.trust[] via OnPRRevert callback", func(t *testing.T) {
		sc := newTestScheme(t)
		ns := "ops"
		now := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)

		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "oom-fixer"},
			Spec: faberv1beta1.PlaybookSpec{
				Prompt: "Rightsize OOMKilled container.",
				Actions: []faberv1beta1.PlaybookAction{
					{
						Name:    "open-pr",
						Kind:    faberv1beta1.ActionKindOpenPR,
						Ceiling: faberv1beta1.TrustLevelAuto,
					},
				},
			},
			Status: faberv1beta1.PlaybookStatus{
				VerificationState: faberv1beta1.PlaybookVerificationVerified,
			},
		}
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "strict-demotion"},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelAuto,
				Demotion: &faberv1beta1.DemotionPolicy{
					OnRevert:    boolPtr(true),
					TargetLevel: faberv1beta1.TrustLevelObserve,
				},
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-oom"},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
				Trust:       faberv1beta1.TrustLevelAuto,
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{
						Action:            "open-pr",
						Earned:            faberv1beta1.TrustLevelAuto,
						Effective:         faberv1beta1.TrustLevelAuto,
						PromotionEligible: true,
					},
				},
			},
		}

		cl := newFakeClient(t, sc, pb, tp, auto)
		rec := &AutomationRunReconciler{
			Client: cl,
			Scheme: sc,
			Now:    fixedClock(now),
		}

		// Verify signature compatibility with forge.PRFeedbackSyncerConfig.OnPRRevert.
		cfg := forge.PRFeedbackSyncerConfig{OnPRRevert: rec.DemoteAutomationTrustOnPRRevert}

		if err := cfg.OnPRRevert(context.Background(), ns, auto.Name, 42, "PR #42 reverted by commit 9f8e7d6"); err != nil {
			t.Fatalf("DemoteAutomationTrustOnPRRevert failed: %v", err)
		}

		var gotAuto faberv1beta1.Automation
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
			t.Fatalf("get automation: %v", err)
		}
		if len(gotAuto.Status.Trust) != 1 {
			t.Fatalf("expected 1 trust status entry, got %+v", gotAuto.Status.Trust)
		}
		ts := gotAuto.Status.Trust[0]
		if ts.Earned != faberv1beta1.TrustLevelObserve {
			t.Fatalf("expected earned trust demoted to Observe per TrustPolicy.spec.demotion, got %s", ts.Earned)
		}
		if ts.PromotionEligible {
			t.Fatalf("expected PromotionEligible cleared on revert")
		}
		if ts.RevertedCount != 1 || ts.LastTransitionAt == nil {
			t.Fatalf("expected revertedCount=1 and LastTransitionAt set, got %+v", ts)
		}
		if !strings.Contains(ts.Reason, "pr_revert") {
			t.Fatalf("expected pr_revert reason, got %q", ts.Reason)
		}
	})
}

// TestV200AutomationReconcilerPromotesFromVerifiedRunsAndWiresCompaction tests
// evidence-gated promotion on Automation.status.trust[] and verifies
// runner.CompactionConfig defaults on AutomationRunReconciler.
func TestV200AutomationReconcilerPromotesFromVerifiedRunsAndWiresCompaction(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cert-renew"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Check expiring certs.",
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "renew-action",
					Kind:    faberv1beta1.ActionKindWebhook,
					Ceiling: faberv1beta1.TrustLevelAITL,
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-promo"},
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
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-cert"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelAITL,
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "renew-action", Earned: faberv1beta1.TrustLevelHITL},
			},
		},
	}

	checkedAt := metav1.NewTime(now.Add(-time.Hour))
	run1 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-v1"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseSucceeded,
			ActionResults: []faberv1beta1.ActionResultStatus{{ActionName: "renew-action", Kind: faberv1beta1.ActionKindWebhook, Status: "succeeded"}},
			Verification:  &faberv1beta1.VerificationStatus{State: faberv1beta1.VerificationStateVerified, CheckedAt: &checkedAt},
		},
	}
	run2 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-v2"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseSucceeded,
			ActionResults: []faberv1beta1.ActionResultStatus{{ActionName: "renew-action", Kind: faberv1beta1.ActionKindWebhook, Status: "succeeded"}},
			Verification:  &faberv1beta1.VerificationStatus{State: faberv1beta1.VerificationStateVerified, CheckedAt: &checkedAt},
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, tp, auto, run1, run2)
	autoRec := &AutomationReconciler{
		Client: cl,
		Scheme: sc,
		Now:    fixedClock(now),
	}
	if _, err := autoRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: auto.Name}}); err != nil {
		t.Fatalf("reconcile automation: %v", err)
	}

	var gotAuto faberv1beta1.Automation
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get automation: %v", err)
	}
	if !gotAuto.Status.Ready {
		t.Fatalf("expected automation ready, conditions=%+v", gotAuto.Status.Conditions)
	}
	if len(gotAuto.Status.Trust) != 1 || gotAuto.Status.Trust[0].Earned != faberv1beta1.TrustLevelAITL {
		t.Fatalf("expected auto-promotion from HITL to AITL based on 2 Verified outcomes, got %+v", gotAuto.Status.Trust)
	}
	if gotAuto.Status.Trust[0].VerifiedCount != 2 {
		t.Fatalf("expected VerifiedCount=2, got %d", gotAuto.Status.Trust[0].VerifiedCount)
	}

	// Verify AutomationRunReconciler wires enabled batch CompactionConfig by default.
	runRec := &AutomationRunReconciler{}
	cc := runRec.effectiveCompactionConfig()
	if !cc.Enabled || cc.KeepRecentTurns != runner.DefaultCompactionKeepRecentTurns {
		t.Fatalf("expected enabled default CompactionConfig, got %+v", cc)
	}

	// Also verify effective.ComputeVerdictDigest is deterministic on EvidenceStatus sealing.
	in, stEv := buildTier1Evidence("sha256:in", "sha256:mod", "sbx-1", []string{"mirror.local:5000"}, &Tier1ExecutionResult{
		Diff:             validSampleDiff(),
		SandboxClass:     "image",
		ValidatorCommand: "kubeconform -strict .",
	}, true, now)
	if in == nil || stEv == nil || stEv.VerdictDigest != effective.ComputeVerdictDigest(*in) {
		t.Fatalf("expected verdictDigest to match effective.ComputeVerdictDigest")
	}
}
