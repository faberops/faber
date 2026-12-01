package action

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
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func allowAllSSAR(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ca, ok := a.(k8stesting.CreateAction)
		if !ok {
			t.Fatalf("unexpected action type %T", a)
		}
		raw, ok := ca.GetObject().(*authorizationv1.SelfSubjectAccessReview)
		if !ok {
			t.Fatalf("unexpected object type %T", ca.GetObject())
		}
		sar := raw.DeepCopy()
		sar.Status.Allowed = true
		return true, sar, nil
	})
}

func denyAllSSAR(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ca, ok := a.(k8stesting.CreateAction)
		if !ok {
			t.Fatalf("unexpected action type %T", a)
		}
		raw, ok := ca.GetObject().(*authorizationv1.SelfSubjectAccessReview)
		if !ok {
			t.Fatalf("unexpected object type %T", ca.GetObject())
		}
		sar := raw.DeepCopy()
		sar.Status.Allowed = false
		return true, sar, nil
	})
}

// supportServerSideDryRun emulates kube-apiserver server-side dryRun=All behavior
// on client-go's fake Clientset (whose default ObjectTracker ignores DryRun options).
func supportServerSideDryRun(t *testing.T, cs *fake.Clientset, dryRunErr error) *[]string {
	t.Helper()
	var (
		mu     sync.Mutex
		events []string
	)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	cs.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := a.(k8stesting.PatchActionImpl)
		if !ok {
			return false, nil, nil
		}
		if slices.Contains(pa.PatchOptions.DryRun, metav1.DryRunAll) {
			record("dryrun:patch:" + pa.GetResource().Resource)
			if dryRunErr != nil {
				return true, nil, dryRunErr
			}
			return true, nil, nil
		}
		record("write:patch:" + pa.GetResource().Resource)
		return false, nil, nil
	})

	cs.PrependReactor("delete", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		da, ok := a.(k8stesting.DeleteActionImpl)
		if !ok {
			return false, nil, nil
		}
		if slices.Contains(da.DeleteOptions.DryRun, metav1.DryRunAll) {
			record("dryrun:delete:" + da.GetResource().Resource)
			if dryRunErr != nil {
				return true, nil, dryRunErr
			}
			return true, nil, nil
		}
		record("write:delete:" + da.GetResource().Resource)
		return false, nil, nil
	})

	return &events
}

func int32Ptr(v int32) *int32 { return &v }

func TestK8sActionOperationsAndRollback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "api",
			Namespace:   "apps",
			Annotations: map[string]string{"owner": "team-a"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(2),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"existing": "keep"},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-0", Namespace: "apps"},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "k8s-2"},
		Spec:       corev1.NodeSpec{Unschedulable: false},
	}

	cs := fake.NewClientset(dep, pod, node)
	allowAllSSAR(t, cs)
	supportServerSideDryRun(t, cs, nil)

	exec, err := NewK8sActionExecutor(K8sActionExecutorConfig{
		Clientset: cs,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor: %v", err)
	}

	cfg := &K8sActionPolicy{
		Enabled: true,
		AllowedOperations: []faberv1beta1.K8sActionOperation{
			faberv1beta1.K8sActionOperationRolloutRestart,
			faberv1beta1.K8sActionOperationScale,
			faberv1beta1.K8sActionOperationDeletePod,
			faberv1beta1.K8sActionOperationCordon,
			faberv1beta1.K8sActionOperationAnnotate,
		},
		AllowedNamespaces: []string{"apps"},
		AllowedKinds:      []string{"Deployment", "Pod", "Node"},
		MaxTargets:        2,
		MinReplicas:       int32Ptr(1),
		MaxReplicas:       int32Ptr(5),
	}

	// 1. rollout-restart + rollback.
	rrRes, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
	})
	if err != nil {
		t.Fatalf("rollout-restart: %v", err)
	}
	if !rrRes.DryRunPassed {
		t.Fatalf("expected DryRunPassed=true")
	}
	gotDep, err := cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep: %v", err)
	}
	if gotDep.Spec.Template.Annotations[RestartedAtAnnotation] != now.Format(time.RFC3339) {
		t.Fatalf("expected restartedAt annotation, got %+v", gotDep.Spec.Template.Annotations)
	}
	if err := exec.Rollback(ctx, rrRes.Snapshot); err != nil {
		t.Fatalf("rollback rollout-restart: %v", err)
	}
	gotDep, err = cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after rollback: %v", err)
	}
	if _, exists := gotDep.Spec.Template.Annotations[RestartedAtAnnotation]; exists {
		t.Fatalf("expected restartedAt annotation removed on rollback, got %+v", gotDep.Spec.Template.Annotations)
	}

	// 2. scale bounds rejection & success + rollback.
	if _, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationScale,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
		Replicas:  int32Ptr(10),
	}); err == nil || !strings.Contains(err.Error(), "maxReplicas") {
		t.Fatalf("expected maxReplicas error, got %v", err)
	}
	if _, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationScale,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
		Replicas:  int32Ptr(0),
	}); err == nil || !strings.Contains(err.Error(), "minReplicas") {
		t.Fatalf("expected minReplicas error, got %v", err)
	}

	scaleRes, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationScale,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
		Replicas:  int32Ptr(4),
	})
	if err != nil {
		t.Fatalf("scale: %v", err)
	}
	gotDep, err = cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after scale: %v", err)
	}
	if gotDep.Spec.Replicas == nil || *gotDep.Spec.Replicas != 4 {
		t.Fatalf("expected 4 replicas, got %v", gotDep.Spec.Replicas)
	}
	if err := exec.Rollback(ctx, scaleRes.Snapshot); err != nil {
		t.Fatalf("rollback scale: %v", err)
	}
	gotDep, err = cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after scale rollback: %v", err)
	}
	if gotDep.Spec.Replicas == nil || *gotDep.Spec.Replicas != 2 {
		t.Fatalf("expected rollback to restore 2 replicas, got %v", gotDep.Spec.Replicas)
	}

	// 3. cordon + rollback.
	cordonRes, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationCordon,
		Targets:   []K8sActionTarget{{Kind: "Node", Name: "k8s-2"}},
	})
	if err != nil {
		t.Fatalf("cordon: %v", err)
	}
	gotNode, err := cs.CoreV1().Nodes().Get(ctx, "k8s-2", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get node after cordon: %v", err)
	}
	if !gotNode.Spec.Unschedulable {
		t.Fatalf("expected node unschedulable=true")
	}
	if err := exec.Rollback(ctx, cordonRes.Snapshot); err != nil {
		t.Fatalf("rollback cordon: %v", err)
	}
	gotNode, err = cs.CoreV1().Nodes().Get(ctx, "k8s-2", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get node after cordon rollback: %v", err)
	}
	if gotNode.Spec.Unschedulable {
		t.Fatalf("expected rollback to set node unschedulable=false")
	}

	// 4. annotate + rollback.
	annRes, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation:   faberv1beta1.K8sActionOperationAnnotate,
		Targets:     []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
		Annotations: map[string]string{"owner": "team-b", "faberops.dev/incident": "inc-1"},
	})
	if err != nil {
		t.Fatalf("annotate: %v", err)
	}
	gotDep, err = cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after annotate: %v", err)
	}
	if gotDep.Annotations["owner"] != "team-b" || gotDep.Annotations["faberops.dev/incident"] != "inc-1" {
		t.Fatalf("unexpected annotations after patch: %+v", gotDep.Annotations)
	}
	if err := exec.Rollback(ctx, annRes.Snapshot); err != nil {
		t.Fatalf("rollback annotate: %v", err)
	}
	gotDep, err = cs.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after annotate rollback: %v", err)
	}
	if gotDep.Annotations["owner"] != "team-a" {
		t.Fatalf("expected owner annotation restored to team-a, got %q", gotDep.Annotations["owner"])
	}
	if _, exists := gotDep.Annotations["faberops.dev/incident"]; exists {
		t.Fatalf("expected newly added annotation removed on rollback")
	}

	// 5. delete-pod.
	delRes, err := exec.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationDeletePod,
		Targets:   []K8sActionTarget{{Kind: "Pod", Namespace: "apps", Name: "api-0"}},
	})
	if err != nil {
		t.Fatalf("delete-pod: %v", err)
	}
	if !delRes.DryRunPassed || len(delRes.Snapshot.Targets) != 1 || delRes.Snapshot.Targets[0].Reversible {
		t.Fatalf("expected irreversible snapshot with DryRunPassed=true, got %+v", delRes)
	}
	if _, err := cs.CoreV1().Pods("apps").Get(ctx, "api-0", metav1.GetOptions{}); err == nil {
		t.Fatalf("expected pod api-0 to be deleted")
	}
}

func TestK8sActionServerSideDryRunBeforeWriteAndBlocksOnFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := &K8sActionPolicy{
		Enabled:           true,
		AllowedOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationScale},
		AllowedNamespaces: []string{"apps"},
		AllowedKinds:      []string{"Deployment"},
		MaxTargets:        1,
		MinReplicas:       int32Ptr(1),
		MaxReplicas:       int32Ptr(5),
	}

	// 1. Passing dryRun=All runs strictly before live write.
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
	}
	csOK := fake.NewClientset(dep)
	allowAllSSAR(t, csOK)
	eventsOK := supportServerSideDryRun(t, csOK, nil)

	execOK, err := NewK8sActionExecutor(K8sActionExecutorConfig{Clientset: csOK})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor: %v", err)
	}
	res, err := execOK.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationScale,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
		Replicas:  int32Ptr(3),
	})
	if err != nil {
		t.Fatalf("Execute(ok): %v", err)
	}
	if !res.DryRunPassed {
		t.Fatalf("expected DryRunPassed=true")
	}
	if !slices.Equal(*eventsOK, []string{"dryrun:patch:deployments", "write:patch:deployments"}) {
		t.Fatalf("expected dryRun=All strictly before live patch, got order: %v", *eventsOK)
	}

	// 2. Failing server-side dryRun=All blocks live write with zero cluster mutation.
	depBlocked := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
	}
	csFail := fake.NewClientset(depBlocked)
	allowAllSSAR(t, csFail)
	eventsFail := supportServerSideDryRun(t, csFail, errors.New("admission webhook denied patch"))

	execFail, err := NewK8sActionExecutor(K8sActionExecutorConfig{Clientset: csFail})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor(fail): %v", err)
	}
	_, err = execFail.Execute(ctx, cfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationScale,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api"}},
		Replicas:  int32Ptr(4),
	})
	if err == nil || !strings.Contains(err.Error(), "dryRun=All") {
		t.Fatalf("expected dryRun=All error, got %v", err)
	}
	if !slices.Equal(*eventsFail, []string{"dryrun:patch:deployments"}) {
		t.Fatalf("expected zero live write after dryRun=All failure, got events: %v", *eventsFail)
	}
	gotDep, err := csFail.AppsV1().Deployments("apps").Get(ctx, "api", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep after blocked dryRun: %v", err)
	}
	if *gotDep.Spec.Replicas != 2 {
		t.Fatalf("expected replicas unchanged at 2 after dryRun failure, got %d", *gotDep.Spec.Replicas)
	}
}

func TestK8sActionHardDeniesRBACMaxTargetsAndCooldown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	curTime := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

	dep1 := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "apps"}}
	dep2 := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api-2", Namespace: "apps"}}
	cs := fake.NewClientset(dep1, dep2)
	allowAllSSAR(t, cs)
	supportServerSideDryRun(t, cs, nil)

	exec, err := NewK8sActionExecutor(K8sActionExecutorConfig{
		Clientset: cs,
		Now:       func() time.Time { return curTime },
	})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor: %v", err)
	}

	// 1. Hard-deny sensitive kinds regardless of config.
	for _, forbidden := range []string{"Secret", "Role", "ClusterRole", "CustomResourceDefinition", "PersistentVolumeClaim", "NodePool"} {
		cfg := &K8sActionPolicy{
			Enabled:           true,
			AllowedOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationAnnotate},
			AllowedNamespaces: []string{"apps"},
			AllowedKinds:      []string{forbidden},
		}
		if _, err := exec.Execute(ctx, cfg, K8sActionRequest{
			Operation:   faberv1beta1.K8sActionOperationAnnotate,
			Targets:     []K8sActionTarget{{Kind: forbidden, Namespace: "apps", Name: "obj"}},
			Annotations: map[string]string{"a": "b"},
		}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "forbidden") {
			t.Fatalf("expected hard-deny error for %s, got %v", forbidden, err)
		}
	}

	// 2. MaxTargets default 1 rejects 2 targets.
	baseCfg := &K8sActionPolicy{
		Enabled:           true,
		AllowedOperations: []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationRolloutRestart},
		AllowedNamespaces: []string{"apps"},
		AllowedKinds:      []string{"Deployment"},
		Cooldown:          10 * time.Minute,
	}
	if _, err := exec.Execute(ctx, baseCfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets: []K8sActionTarget{
			{Kind: "Deployment", Namespace: "apps", Name: "api-1"},
			{Kind: "Deployment", Namespace: "apps", Name: "api-2"},
		},
	}); err == nil || !strings.Contains(err.Error(), "maxTargets") {
		t.Fatalf("expected maxTargets error, got %v", err)
	}

	// 3. Disallowed namespace rejected.
	if _, err := exec.Execute(ctx, baseCfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "kube-system", Name: "coredns"}},
	}); err == nil || !strings.Contains(err.Error(), "allowedNamespaces") {
		t.Fatalf("expected allowedNamespaces error, got %v", err)
	}

	// 4. Cooldown blocks immediate repeat, permits after cooldown expires.
	if _, err := exec.Execute(ctx, baseCfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api-1"}},
	}); err != nil {
		t.Fatalf("first rollout-restart: %v", err)
	}
	curTime = curTime.Add(3 * time.Minute)
	if _, err := exec.Execute(ctx, baseCfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api-1"}},
	}); err == nil || !strings.Contains(err.Error(), "cooldown") {
		t.Fatalf("expected cooldown error, got %v", err)
	}
	curTime = curTime.Add(8 * time.Minute)
	if _, err := exec.Execute(ctx, baseCfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api-1"}},
	}); err != nil {
		t.Fatalf("expected rollout-restart after cooldown to succeed, got %v", err)
	}

	// 5. Missing RBAC refused via SelfSubjectAccessReview pre-flight with zero mutation.
	csDenied := fake.NewClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "apps"}})
	denyAllSSAR(t, csDenied)
	execDenied, err := NewK8sActionExecutor(K8sActionExecutorConfig{Clientset: csDenied})
	if err != nil {
		t.Fatalf("NewK8sActionExecutor(denied): %v", err)
	}
	if _, err := execDenied.Execute(ctx, baseCfg, K8sActionRequest{
		Operation: faberv1beta1.K8sActionOperationRolloutRestart,
		Targets:   []K8sActionTarget{{Kind: "Deployment", Namespace: "apps", Name: "api-1"}},
	}); err == nil || !strings.Contains(err.Error(), "missing RBAC") {
		t.Fatalf("expected missing RBAC error, got %v", err)
	}
	untouched, err := csDenied.AppsV1().Deployments("apps").Get(ctx, "api-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get untouched dep: %v", err)
	}
	if len(untouched.Spec.Template.Annotations) != 0 {
		t.Fatalf("expected zero mutation when SSAR denies RBAC, got %+v", untouched.Spec.Template.Annotations)
	}
}
