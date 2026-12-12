package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func TestEvaluatePodHealth(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		pod     *corev1.Pod
		wantOK  bool
		wantSub string
	}{
		{
			name: "completed cronjob pod with non-ready terminated container is healthy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ai", Name: "memini-fsck-29950860-crhd5"},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyOnFailure},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "fsck",
						Ready: false,
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"},
						},
					}},
				},
			},
			wantOK: true,
		},
		{
			name: "multi-container job pod with one cleanly exited container and one ready container is healthy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ai", Name: "job-1"},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "worker",
							Ready: false,
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"},
							},
						},
						{Name: "sidecar", Ready: true},
					},
				},
			},
			wantOK: true,
		},
		{
			name: "running healthy pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ai", Name: "memini-0"},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways},
				Status: corev1.PodStatus{
					Phase:             corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{Name: "memini", Ready: true}},
				},
			},
			wantOK: true,
		},
		{
			name: "failed pod is unhealthy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ai", Name: "memini-fsck-bad"},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Error"},
			},
			wantOK:  false,
			wantSub: "Failed phase",
		},
		{
			name: "running pod with unready container is unhealthy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ai", Name: "memini-0"},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways},
				Status: corev1.PodStatus{
					Phase:             corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{Name: "memini", Ready: false}},
				},
			},
			wantOK:  false,
			wantSub: "is not ready",
		},
		{
			name: "crashlooping container is unhealthy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ai", Name: "memini-0"},
				Spec:       corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "memini",
						Ready: false,
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
					}},
				},
			},
			wantOK:  false,
			wantSub: "CrashLoopBackOff",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ok, msg, err := evaluatePodHealth(tc.pod)
			if err != nil {
				t.Fatalf("evaluatePodHealth error: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("evaluatePodHealth() ok=%v msg=%q, want ok=%v", ok, msg, tc.wantOK)
			}
			if tc.wantSub != "" && !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("evaluatePodHealth() msg=%q, want substring %q", msg, tc.wantSub)
			}
		})
	}
}

func TestMaybeMergeAlreadyOpenPRUsesValidCRDActionResultStatus(t *testing.T) {
	t.Parallel()

	validStatuses := map[string]bool{
		"succeeded":        true,
		"failed":           true,
		"skipped":          true,
		"blocked":          true,
		"pending_approval": true,
		"observe":          true,
	}

	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	decidedAt := now.Add(-time.Minute)
	routes := []MatchedPlaybookRoute{{
		Route:  faberv1beta1.PlaybookRoute{Name: "open-upgrade-pr", Action: "open-upgrade-pr"},
		Action: faberv1beta1.PlaybookAction{Name: "open-upgrade-pr", Kind: faberv1beta1.ActionKindOpenPR, AutoMerge: true},
	}}
	resolved := &ResolvedAutomation{
		PrimaryRepo: &faberv1beta1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"}},
	}
	cp := &store.Checkpoint{DecidedBy: "github:janpuc", DecidedAt: &decidedAt}

	for _, mode := range []string{"direct_merge", "auto_merge_pending", "external_merge"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			stub := &deferMergeForgeStub{
				fakeForgeClient: &fakeForgeClient{},
				checksState:     forge.PRCheckStatePassing,
			}
			prState := faberv1beta1.PullRequestStateOpen
			switch mode {
			case "auto_merge_pending":
				stub.checksState = forge.PRCheckStatePending
			case "external_merge":
				prState = faberv1beta1.PullRequestStateMerged
			}

			r := &AutomationRunReconciler{
				ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
					return stub, nil
				},
			}
			run := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-" + mode, Namespace: "faber"},
				Status: faberv1beta1.AutomationRunStatus{
					PR: &faberv1beta1.PullRequestStatus{
						Number:    2119,
						URL:       "https://github.com/example/home-ops/pull/2119",
						State:     prState,
						CommitSHA: "e19cdf1",
					},
				},
			}

			rem, handled, err := r.maybeMergeAlreadyOpenPR(context.Background(), resolved, run, routes, cp, now, nil)
			if err != nil || !handled || len(rem) != 0 {
				t.Fatalf("mode %s: unexpected result rem=%d handled=%v err=%v", mode, len(rem), handled, err)
			}
			if len(run.Status.ActionResults) != 1 {
				t.Fatalf("mode %s: expected 1 action result, got %+v", mode, run.Status.ActionResults)
			}
			gotStatus := run.Status.ActionResults[0].Status
			if !validStatuses[gotStatus] || gotStatus != "succeeded" {
				t.Fatalf("mode %s: invalid CRD ActionResultStatus.Status %q, want succeeded", mode, gotStatus)
			}
		})
	}
}

type pruningStatusClient struct {
	client.Client
}

type pruningStatusWriter struct {
	client.SubResourceWriter
}

func (c pruningStatusClient) Status() client.SubResourceWriter {
	return pruningStatusWriter{SubResourceWriter: c.Client.Status()}
}

func (w pruningStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if run, ok := obj.(*faberv1beta1.AutomationRun); ok {
		run.Status.PRMergeRetry = nil
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func TestDeferUpgradeMergeStopsCleanlyWhenCRDPrunesRetryField(t *testing.T) {
	ctx := context.Background()
	rec, fc, _, key := setupHITLAutoMergeHarness(t, &forge.PRChecksResult{State: forge.PRCheckStatePassing})
	rec.Client = pruningStatusClient{Client: rec.Client}
	now := rec.Now()

	var run faberv1beta1.AutomationRun
	if err := rec.Get(ctx, key, &run); err != nil {
		t.Fatal(err)
	}
	run.Status.Phase = faberv1beta1.RunPhaseWaitingApproval
	run.Status.PR = &faberv1beta1.PullRequestStatus{
		Number: 2120,
		URL:    "https://github.com/acme/home-ops/pull/2120",
		State:  faberv1beta1.PullRequestStateOpen,
	}
	resolved := &ResolvedAutomation{
		Automation:  &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Name: "gitops-dependency-upgrader", Namespace: key.Namespace}},
		PrimaryRepo: &faberv1beta1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: key.Namespace}},
	}
	cp := &store.Checkpoint{RunID: "run-pruned", Decision: store.ApprovalDecisionApproved, DecidedBy: "jan"}
	cause := errors.Join(forge.ErrMergeNotReady, errors.New("Base branch was modified"))

	err := rec.deferUpgradeMerge(ctx, resolved, &run, cp, now, cause)
	if !errors.Is(err, cause) || errors.Is(err, errPRMergeDeferred) {
		t.Fatalf("expected raw cause without errPRMergeDeferred when CRD prunes prMergeRetry, got %v", err)
	}
	if len(fc.commentCalls) != 0 {
		t.Fatalf("expected 0 PR refusal comments when CRD prunes prMergeRetry, got %d", len(fc.commentCalls))
	}
}

type flakyBaseModifiedForge struct {
	*deferMergeForgeStub
	failOnce bool
}

func (f *flakyBaseModifiedForge) MergePR(ctx context.Context, req forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	f.mergeCalls++
	if f.failOnce {
		f.failOnce = false
		return nil, errors.Join(errors.New("github: merge PR #2120 returned HTTP 405 (Base branch was modified. Review and try the merge again.)"), forge.ErrMergeNotReady)
	}
	return &forge.AutoMergeResult{PRNumber: int32(req.PRNumber), Merged: true, CommitSHA: "deadbeef2120"}, nil
}

func TestMaybeMergeAlreadyOpenPRRetriesTransientBaseBranchModified(t *testing.T) {
	origDelay := prMergeBaseModifiedRetryDelay
	prMergeBaseModifiedRetryDelay = time.Millisecond
	t.Cleanup(func() { prMergeBaseModifiedRetryDelay = origDelay })

	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	decidedAt := now.Add(-time.Minute)
	stub := &flakyBaseModifiedForge{
		deferMergeForgeStub: &deferMergeForgeStub{
			fakeForgeClient: &fakeForgeClient{},
			checksState:     forge.PRCheckStatePassing,
		},
		failOnce: true,
	}
	r := &AutomationRunReconciler{
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return stub, nil
		},
	}
	resolved := &ResolvedAutomation{
		PrimaryRepo: &faberv1beta1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"}},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-base-modified", Namespace: "faber"},
		Status: faberv1beta1.AutomationRunStatus{
			PR: &faberv1beta1.PullRequestStatus{
				Number:    2120,
				URL:       "https://github.com/example/home-ops/pull/2120",
				State:     faberv1beta1.PullRequestStateOpen,
				CommitSHA: "abc2120",
			},
		},
	}
	routes := []MatchedPlaybookRoute{{
		Route:  faberv1beta1.PlaybookRoute{Name: "open-upgrade-pr", Action: "open-upgrade-pr"},
		Action: faberv1beta1.PlaybookAction{Name: "open-upgrade-pr", Kind: faberv1beta1.ActionKindOpenPR, AutoMerge: true},
	}}
	cp := &store.Checkpoint{DecidedBy: "github:janpuc", DecidedAt: &decidedAt}

	rem, handled, err := r.maybeMergeAlreadyOpenPR(context.Background(), resolved, run, routes, cp, now, nil)
	if err != nil || !handled || len(rem) != 0 {
		t.Fatalf("expected transient Base branch was modified to succeed on retry, got rem=%d handled=%v err=%v", len(rem), handled, err)
	}
	if stub.mergeCalls != 2 {
		t.Fatalf("expected 2 merge calls (1 transient 405 + 1 retry), got %d", stub.mergeCalls)
	}
	if run.Status.PR.State != faberv1beta1.PullRequestStateMerged {
		t.Fatalf("expected PR state merged, got %q", run.Status.PR.State)
	}
}

func TestRolloutSettleGraceAndTransientClassification(t *testing.T) {
	t.Parallel()
	if got := rolloutSettleGrace(30 * time.Minute); got != 3*time.Minute {
		t.Fatalf("rolloutSettleGrace(30m) = %v, want 3m", got)
	}
	if got := rolloutSettleGrace(4 * time.Minute); got != time.Minute {
		t.Fatalf("rolloutSettleGrace(4m) = %v, want 1m", got)
	}
	if got := rolloutSettleGrace(time.Minute); got != 0 {
		t.Fatalf("rolloutSettleGrace(1m) = %v, want 0", got)
	}

	transient := []string{
		"pod network/cloudflare-tunnel-7d65758f87-wrptq container app is not ready",
		"pod network/cloudflare-tunnel-7d65758f87-wrptq phase is Pending",
		"deployment network/cloudflare-tunnel unhealthy: available=0/1 unavailable=1",
		"deployment network/cloudflare-tunnel observedGeneration 3 behind generation 4",
		"Flux HelmRelease media/app Ready=False (Progressing): reconciliation in progress",
		"Flux Kustomization apps/app Ready=False (ReconciliationInProgress): applying manifests",
	}
	for _, msg := range transient {
		if !isTransientRolloutMessage(msg) {
			t.Errorf("isTransientRolloutMessage(%q) = false, want true", msg)
		}
	}

	hard := []string{
		"pod network/cloudflare-tunnel container app waiting: CrashLoopBackOff",
		"pod network/cloudflare-tunnel container app waiting: ImagePullBackOff",
		"pod network/cloudflare-tunnel container app OOMKilled and not ready",
		"pod network/cloudflare-tunnel is in Failed phase (Evicted)",
		"deployment network/cloudflare-tunnel rollout exceeded progress deadline: timeout",
		"Flux HelmRelease media/app Ready=False (UpgradeFailed): helm upgrade failed",
	}
	for _, msg := range hard {
		if isTransientRolloutMessage(msg) {
			t.Errorf("isTransientRolloutMessage(%q) = true, want false", msg)
		}
	}
}

func TestExtractFluxConditionStatusDependencyNotReady(t *testing.T) {
	t.Parallel()

	mk := func(status, reason, message string) *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
				"kind":       "Kustomization",
				"metadata":   map[string]any{"name": "mealie", "namespace": "selfhosted"},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{
							"type":    "Ready",
							"status":  status,
							"reason":  reason,
							"message": message,
						},
					},
				},
			},
		}
	}

	ok, reason, _ := extractFluxConditionStatus(mk("False", "DependencyNotReady", "dependency 'security/pocket-id-instance' is not ready"))
	if !ok || reason != "DependencyNotReady" {
		t.Fatalf("DependencyNotReady got ok=%v reason=%q, want ok=true reason=DependencyNotReady", ok, reason)
	}

	ok, reason, _ = extractFluxConditionStatus(mk("False", "ReconciliationFailed", "kustomize build failed"))
	if ok || reason != "ReconciliationFailed" {
		t.Fatalf("ReconciliationFailed got ok=%v reason=%q, want ok=false reason=ReconciliationFailed", ok, reason)
	}

	ok, _, _ = extractFluxConditionStatus(mk("True", "ReconciliationSucceeded", "Applied revision"))
	if !ok {
		t.Fatal("ReconciliationSucceeded got ok=false, want true")
	}
}
