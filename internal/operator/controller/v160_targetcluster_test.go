package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/multicluster"
	"github.com/faberops/faber/internal/store"
)

func mustAddSchemes(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	if err := corev1.AddToScheme(sch); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(sch); err != nil {
		t.Fatalf("add faberv1alpha1: %v", err)
	}
	return sch
}

func TestTargetClusterReconciler(t *testing.T) {
	sch := mustAddSchemes(t)

	tokSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-token", Namespace: "faber", ResourceVersion: "1"},
		Data:       map[string][]byte{"token": []byte("tok-123")},
	}
	tcOK := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-eu", Namespace: "faber", Generation: 3},
		Spec: faberv1alpha1.TargetClusterSpec{
			Endpoint: &faberv1alpha1.TargetClusterEndpoint{
				Server:               "https://prod-eu.example.internal:6443",
				BearerTokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "prod-token", Key: "token"},
			},
		},
	}
	tcMissingSec := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "broken-sec", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.TargetClusterSpec{
			KubeconfigSecretRef: &faberv1alpha1.SecretKeyRef{Name: "absent-secret"},
		},
	}
	tcConnFail := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "unreachable", Namespace: "faber", Generation: 2},
		Spec: faberv1alpha1.TargetClusterSpec{
			Endpoint: &faberv1alpha1.TargetClusterEndpoint{
				Server:               "https://unreachable.example.internal:6443",
				BearerTokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "prod-token", Key: "token"},
			},
		},
	}
	tcOtherNS := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "other-cluster", Namespace: "other", Generation: 1},
		Spec: faberv1alpha1.TargetClusterSpec{
			KubeconfigSecretRef: &faberv1alpha1.SecretKeyRef{Name: "absent-secret"},
		},
	}

	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1alpha1.TargetCluster{}).
		WithObjects(tokSec, tcOK, tcMissingSec, tcConnFail, tcOtherNS).
		Build()

	pool, err := multicluster.NewPool(multicluster.PoolConfig{
		Reader: k8sClient,
		ClientFactory: func(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
			if strings.Contains(cfg.Host, "unreachable") {
				return nil, nil, errors.New("dial tcp: connection refused")
			}
			cs := k8sfake.NewClientset()
			if fd, ok := cs.Discovery().(*fakediscovery.FakeDiscovery); ok {
				fd.FakedServerVersion = &version.Info{GitVersion: "v1.34.12"}
			}
			return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), cs, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	fixedNow := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rec := &TargetClusterReconciler{
		Client:          k8sClient,
		Scheme:          sch,
		Pool:            pool,
		WatchNamespaces: []string{"faber"},
		Now:             func() time.Time { return fixedNow },
	}

	ctx := context.Background()

	// 1. Connected TargetCluster.
	res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "prod-eu"}})
	if err != nil {
		t.Fatalf("Reconcile prod-eu: %v", err)
	}
	if res.RequeueAfter != DefaultTargetClusterRequeueInterval {
		t.Fatalf("got requeue %v, want %v", res.RequeueAfter, DefaultTargetClusterRequeueInterval)
	}
	var gotOK faberv1alpha1.TargetCluster
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "prod-eu"}, &gotOK); err != nil {
		t.Fatalf("get prod-eu: %v", err)
	}
	if !gotOK.Status.Ready || gotOK.Status.KubernetesVersion != "v1.34.12" || gotOK.Status.ObservedGeneration != 3 {
		t.Fatalf("unexpected prod-eu status: %+v", gotOK.Status)
	}
	cond := meta.FindStatusCondition(gotOK.Status.Conditions, conditionTypeReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reasonTargetClusterConnected {
		t.Fatalf("unexpected Ready condition: %+v", cond)
	}

	// 2. Missing Secret -> SecretNotFound.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "broken-sec"}}); err != nil {
		t.Fatalf("Reconcile broken-sec: %v", err)
	}
	var gotBroken faberv1alpha1.TargetCluster
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "broken-sec"}, &gotBroken); err != nil {
		t.Fatalf("get broken-sec: %v", err)
	}
	cond = meta.FindStatusCondition(gotBroken.Status.Conditions, conditionTypeReady)
	if gotBroken.Status.Ready || cond == nil || cond.Reason != reasonTargetClusterSecretNotFound {
		t.Fatalf("expected SecretNotFound, got status=%+v cond=%+v", gotBroken.Status, cond)
	}

	// 3. Connection failure -> ConnectionFailed.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "unreachable"}}); err != nil {
		t.Fatalf("Reconcile unreachable: %v", err)
	}
	var gotFail faberv1alpha1.TargetCluster
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "unreachable"}, &gotFail); err != nil {
		t.Fatalf("get unreachable: %v", err)
	}
	cond = meta.FindStatusCondition(gotFail.Status.Conditions, conditionTypeReady)
	if gotFail.Status.Ready || cond == nil || cond.Reason != reasonTargetClusterConnectionFailed {
		t.Fatalf("expected ConnectionFailed, got status=%+v cond=%+v", gotFail.Status, cond)
	}

	// 4. Unwatched namespace is skipped.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "other", Name: "other-cluster"}}); err != nil {
		t.Fatalf("Reconcile other-cluster: %v", err)
	}
	var gotOther faberv1alpha1.TargetCluster
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "other", Name: "other-cluster"}, &gotOther); err != nil {
		t.Fatalf("get other-cluster: %v", err)
	}
	if gotOther.Status.LastCheckedAt != nil {
		t.Fatalf("expected unwatched namespace to be skipped, got LastCheckedAt=%v", gotOther.Status.LastCheckedAt)
	}
}

type denyAllRBACChecker struct{}

func (denyAllRBACChecker) Check(_ context.Context, _, _, _, _ string) (bool, error) {
	return false, nil
}

func TestMaintenancePolicyTargetClusterValidationAndToolkitWiring(t *testing.T) {
	sch := mustAddSchemes(t)

	apiKeySec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"api-key": []byte("sk-test")},
	}
	clusterTokSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-token", Namespace: "faber", ResourceVersion: "1"},
		Data:       map[string][]byte{"token": []byte("prod-tok")},
	}
	readyCluster := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-eu", Namespace: "faber", ResourceVersion: "1"},
		Spec: faberv1alpha1.TargetClusterSpec{
			Endpoint: &faberv1alpha1.TargetClusterEndpoint{
				Server:               "https://prod-eu.example.internal:6443",
				BearerTokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "prod-token", Key: "token"},
			},
			AllowedNamespaces: []string{"apps"},
			DefaultNamespace:  "apps",
		},
		Status: faberv1alpha1.TargetClusterStatus{Ready: true, KubernetesVersion: "v1.34.12"},
	}
	notReadyCluster := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "staging", Namespace: "faber"},
		Spec: faberv1alpha1.TargetClusterSpec{
			KubeconfigSecretRef: &faberv1alpha1.SecretKeyRef{Name: "staging-kc"},
		},
		Status: faberv1alpha1.TargetClusterStatus{Ready: false},
	}
	otherNSCluster := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-cluster", Namespace: "infra"},
		Spec: faberv1alpha1.TargetClusterSpec{
			KubeconfigSecretRef: &faberv1alpha1.SecretKeyRef{Name: "shared-kc"},
		},
		Status: faberv1alpha1.TargetClusterStatus{Ready: true},
	}

	basePolicy := func(name string, refs []faberv1alpha1.ObjectRef, scopes []faberv1alpha1.K8sToolScope) *faberv1alpha1.MaintenancePolicy {
		return &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "faber", Generation: 1},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				SystemPrompt: "Inspect remote pods.",
				Model: faberv1alpha1.ModelConfig{
					Primary: "test-model",
					EndpointRef: &faberv1alpha1.ModelEndpointConfig{
						Protocol:        faberv1alpha1.ModelProtocolOpenAI,
						BaseURL:         "https://llm.example.internal/v1",
						APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "api-key"},
					},
				},
				Tools:             faberv1alpha1.ToolsConfig{Kubernetes: scopes},
				TargetClusterRefs: refs,
			},
		}
	}

	polReady := basePolicy("pol-ready", []faberv1alpha1.ObjectRef{{Name: "prod-eu"}}, []faberv1alpha1.K8sToolScope{
		{Cluster: "prod-eu", APIGroups: []string{""}, Resources: []string{"pods"}, Namespaces: []string{"apps"}},
	})
	polNotFound := basePolicy("pol-missing", []faberv1alpha1.ObjectRef{{Name: "ghost"}}, nil)
	polNotReady := basePolicy("pol-notready", []faberv1alpha1.ObjectRef{{Name: "staging"}}, nil)
	polCrossNS := basePolicy("pol-crossns", []faberv1alpha1.ObjectRef{{Name: "shared-cluster", Namespace: "infra"}}, nil)

	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.TargetCluster{}).
		WithObjects(apiKeySec, clusterTokSec, readyCluster, notReadyCluster, otherNSCluster, polReady, polNotFound, polNotReady, polCrossNS).
		Build()

	mpRec := &MaintenancePolicyReconciler{
		Client:                  k8sClient,
		Scheme:                  sch,
		RBACChecker:             denyAllRBACChecker{},
		AllowCrossNamespaceRefs: false,
	}

	ctx := context.Background()

	// 1. Ready TargetCluster passes and remote scope does NOT trigger local SAR denial.
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pol-ready"}}); err != nil {
		t.Fatalf("Reconcile pol-ready: %v", err)
	}
	var got faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pol-ready"}, &got); err != nil {
		t.Fatalf("get pol-ready: %v", err)
	}
	if !got.Status.Ready {
		t.Fatalf("expected pol-ready Ready=true, got conditions=%+v", got.Status.Conditions)
	}

	// 2. Missing TargetCluster -> TargetClusterNotFound.
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pol-missing"}}); err != nil {
		t.Fatalf("Reconcile pol-missing: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pol-missing"}, &got); err != nil {
		t.Fatalf("get pol-missing: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if got.Status.Ready || cond == nil || cond.Reason != reasonTargetClusterNotFound {
		t.Fatalf("expected TargetClusterNotFound, got cond=%+v", cond)
	}

	// 3. NotReady TargetCluster -> TargetClusterNotReady.
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pol-notready"}}); err != nil {
		t.Fatalf("Reconcile pol-notready: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pol-notready"}, &got); err != nil {
		t.Fatalf("get pol-notready: %v", err)
	}
	cond = meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if got.Status.Ready || cond == nil || cond.Reason != reasonTargetClusterNotReady {
		t.Fatalf("expected TargetClusterNotReady, got cond=%+v", cond)
	}

	// 4. Cross-namespace TargetCluster ref denied when AllowCrossNamespaceRefs=false.
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pol-crossns"}}); err != nil {
		t.Fatalf("Reconcile pol-crossns: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pol-crossns"}, &got); err != nil {
		t.Fatalf("get pol-crossns: %v", err)
	}
	cond = meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if got.Status.Ready || cond == nil || cond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected CrossNamespaceRefDenied, got cond=%+v", cond)
	}

	// 5. RemediationRunReconciler.buildTools wires remote ClusterClients into k8stool.
	remoteDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{{Group: "", Version: "v1", Resource: "pods"}: "PodList"},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"namespace": "apps", "name": "remote-web"},
		}},
	)
	pool, err := multicluster.NewPool(multicluster.PoolConfig{
		Reader: k8sClient,
		ClientFactory: func(_ *rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
			return remoteDyn, k8sfake.NewClientset(), nil
		},
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	runRec := &RemediationRunReconciler{
		Client:      k8sClient,
		Scheme:      sch,
		ClusterPool: pool,
	}
	eff, err := ResolveEffectivePolicyConfig(ctx, k8sClient, nil, polReady)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig: %v", err)
	}
	tools, err := runRec.buildTools(ctx, "faber", eff.Tools, eff.TargetClusterRefs)
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	var gotPod string
	for _, tool := range tools {
		if tool.Definition().Name == "k8s_get" {
			args, err := json.Marshal(map[string]any{
				"cluster":  "prod-eu",
				"resource": "pods",
				"name":     "remote-web",
			})
			if err != nil {
				t.Fatalf("marshal k8s_get args: %v", err)
			}
			out, execErr := tool.Execute(ctx, args)
			if execErr != nil {
				t.Fatalf("k8s_get on remote cluster failed: %v", execErr)
			}
			gotPod = out.Content
		}
	}
	if !strings.Contains(gotPod, `"remote-web"`) {
		t.Fatalf("expected remote-web pod from TargetCluster, got %q", gotPod)
	}
}

func TestAnnotationApprovalRespectsOwnerACLAndMultiApproval(t *testing.T) {
	sch := mustAddSchemes(t)

	st, err := store.Open(context.Background(), store.Config{Driver: store.DriverSQLite, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "sec-pol", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "Fix drift",
			Owners: &faberv1alpha1.OwnerACLConfig{
				Users:                   []string{"alice", "bob", "carol"},
				RequireDistinctApprover: true,
				MinApprovals:            2,
			},
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sec-run-1",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID:            "run-acl-1",
				faberv1alpha1.AnnotationApprovalDecision: "approved",
				faberv1alpha1.AnnotationApprovalActor:    "mallory",
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "sec-pol"},
			TriggerSource: "manual",
			Actor:         "alice",
		},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase: faberv1alpha1.RunPhaseWaitingApproval,
		},
	}

	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(policy, run).
		Build()

	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if err := st.CreateRun(ctx, &store.Run{
		ID: "run-acl-1", Namespace: "faber", Name: "sec-run-1", PolicyName: "sec-pol",
		Phase: string(faberv1alpha1.RunPhaseWaitingApproval), StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID: "run-acl-1", PolicyNamespace: "faber", PolicyName: "sec-pol",
		Decision: store.ApprovalDecisionPending, RequiredApprovals: 2,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	metrics := observability.NewMetrics()
	rec := &RemediationRunReconciler{
		Client:  k8sClient,
		Scheme:  sch,
		Store:   st,
		Metrics: metrics,
		Now:     func() time.Time { return now },
	}

	// 1. Non-owner "mallory" is denied; checkpoint remains pending.
	if _, err := rec.reconcileWaitingApproval(ctx, run, "run-acl-1", "k1", now); err != nil {
		t.Fatalf("reconcileWaitingApproval non-owner: %v", err)
	}
	cp, err := st.GetCheckpoint(ctx, "run-acl-1")
	if err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if cp.Decision != store.ApprovalDecisionPending || len(cp.Approvals) != 0 {
		t.Fatalf("expected non-owner denied, got decision=%s votes=%d", cp.Decision, len(cp.Approvals))
	}

	// 2. Triggering user "alice" is denied by RequireDistinctApprover.
	run.Annotations[faberv1alpha1.AnnotationApprovalActor] = "alice"
	if _, err := rec.reconcileWaitingApproval(ctx, run, "run-acl-1", "k2", now); err != nil {
		t.Fatalf("reconcileWaitingApproval self-approve: %v", err)
	}
	cp, err = st.GetCheckpoint(ctx, "run-acl-1")
	if err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if cp.Decision != store.ApprovalDecisionPending || len(cp.Approvals) != 0 {
		t.Fatalf("expected self-approve denied, got decision=%s votes=%d", cp.Decision, len(cp.Approvals))
	}

	// 3. First valid vote by "bob" (via approved-by fallback) records 1/2 votes and updates CR status.
	delete(run.Annotations, faberv1alpha1.AnnotationApprovalActor)
	run.Annotations["faberops.dev/approved-by"] = "bob"
	if _, err := rec.reconcileWaitingApproval(ctx, run, "run-acl-1", "k3", now); err != nil {
		t.Fatalf("reconcileWaitingApproval vote 1: %v", err)
	}
	cp, err = st.GetCheckpoint(ctx, "run-acl-1")
	if err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if cp.Decision != store.ApprovalDecisionPending || len(cp.Approvals) != 1 || cp.Approvals[0].Actor != "bob" {
		t.Fatalf("expected 1 pending vote from bob, got decision=%s approvals=%+v", cp.Decision, cp.Approvals)
	}
	var updatedRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "sec-run-1"}, &updatedRun); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updatedRun.Status.Approval == nil || updatedRun.Status.Approval.RequiredApprovals != 2 || len(updatedRun.Status.Approval.Approvals) != 1 {
		t.Fatalf("expected CR status.approval synced with 1/2 votes, got %+v", updatedRun.Status.Approval)
	}
}
