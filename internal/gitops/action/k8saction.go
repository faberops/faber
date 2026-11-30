package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const (
	// DefaultK8sActionMaxTargets is the default target cap when K8sActionConfig.MaxTargets is unset.
	DefaultK8sActionMaxTargets = 1
	// HardCapK8sActionMaxTargets is the unconditional upper bound on mutated Kubernetes objects per run.
	HardCapK8sActionMaxTargets = 10
	// RestartedAtAnnotation is the standard Kubernetes pod template annotation used for rollout restarts.
	RestartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"
)

// K8sActionTarget identifies one Kubernetes object targeted by a scoped write action.
type K8sActionTarget struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// String returns a compact canonical identifier for the target.
func (t K8sActionTarget) String() string {
	kind := strings.TrimSpace(t.Kind)
	ns := strings.TrimSpace(t.Namespace)
	name := strings.TrimSpace(t.Name)
	if ns == "" {
		return fmt.Sprintf("%s/%s", kind, name)
	}
	return fmt.Sprintf("%s/%s/%s", kind, ns, name)
}

// K8sActionRequest specifies a scoped read-write Kubernetes action to execute.
type K8sActionRequest struct {
	Operation   faberv1alpha1.K8sActionOperation `json:"operation"`
	Targets     []K8sActionTarget                `json:"targets"`
	Replicas    *int32                           `json:"replicas,omitempty"`
	Annotations map[string]string                `json:"annotations,omitempty"`
}

// TargetRollbackSnapshot captures pre-mutation state for a single Kubernetes object.
type TargetRollbackSnapshot struct {
	Operation             faberv1alpha1.K8sActionOperation `json:"operation"`
	Target                K8sActionTarget                  `json:"target"`
	Reversible            bool                             `json:"reversible"`
	PreviousReplicas      *int32                           `json:"previousReplicas,omitempty"`
	PreviousUnschedulable *bool                            `json:"previousUnschedulable,omitempty"`
	PreviousAnnotations   map[string]string                `json:"previousAnnotations,omitempty"`
	AddedAnnotationKeys   []string                         `json:"addedAnnotationKeys,omitempty"`
	PreviousRestartedAt   *string                          `json:"previousRestartedAt,omitempty"`
}

// RollbackSnapshot captures pre-action state for every mutated target in a run.
type RollbackSnapshot struct {
	CapturedAt time.Time                `json:"capturedAt"`
	Targets    []TargetRollbackSnapshot `json:"targets"`
}

// K8sActionResult summarizes a completed scoped Kubernetes write execution.
type K8sActionResult struct {
	Operation faberv1alpha1.K8sActionOperation `json:"operation"`
	Targets   []string                         `json:"targets"`
	Snapshot  *RollbackSnapshot                `json:"snapshot,omitempty"`
	Message   string                           `json:"message"`
}

// RBACChecker verifies Kubernetes API authorization via SelfSubjectAccessReview.
type RBACChecker interface {
	Check(ctx context.Context, namespace, group, resource, verb string) (bool, error)
}

type clientsetRBACChecker struct {
	cs kubernetes.Interface
}

func (c *clientsetRBACChecker) Check(ctx context.Context, namespace, group, resource, verb string) (bool, error) {
	review := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: strings.TrimSpace(namespace),
				Group:     strings.TrimSpace(group),
				Resource:  strings.TrimSpace(resource),
				Verb:      strings.TrimSpace(verb),
			},
		},
	}
	resp, err := c.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("selfsubjectaccessreview %s/%s (%s): %w", formatAPIGroup(group), resource, verb, err)
	}
	return resp.Status.Allowed, nil
}

// K8sActionExecutorConfig configures a K8sActionExecutor.
type K8sActionExecutorConfig struct {
	Clientset   kubernetes.Interface
	RBACChecker RBACChecker
	Now         func() time.Time
}

// K8sActionExecutor performs allowlisted, blast-radius-bounded Kubernetes write
// operations with runtime kind denylists, SelfSubjectAccessReview pre-flight,
// per-target cooldowns and pre-action RollbackSnapshot capture.
type K8sActionExecutor struct {
	cs          kubernetes.Interface
	rbacChecker RBACChecker
	now         func() time.Time

	mu        sync.Mutex
	cooldowns map[string]time.Time
}

// NewK8sActionExecutor constructs a validated K8sActionExecutor.
func NewK8sActionExecutor(cfg K8sActionExecutorConfig) (*K8sActionExecutor, error) {
	if cfg.Clientset == nil {
		return nil, errors.New("action: kubernetes clientset is required for K8sActionExecutor")
	}
	checker := cfg.RBACChecker
	if checker == nil {
		checker = &clientsetRBACChecker{cs: cfg.Clientset}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &K8sActionExecutor{
		cs:          cfg.Clientset,
		rbacChecker: checker,
		now:         nowFn,
		cooldowns:   make(map[string]time.Time),
	}, nil
}

// ValidateK8sActionRequest enforces static blast-radius, kind denylist,
// operation allowlist, namespace allowlist, replica bounds and target count caps.
func ValidateK8sActionRequest(cfg *faberv1alpha1.K8sActionConfig, req K8sActionRequest) error {
	if cfg == nil || !cfg.Enabled {
		return errors.New("action: k8s_action is disabled in ActionProfile")
	}
	if err := faberv1alpha1.ValidateK8sActionConfig(cfg, ""); err != nil {
		return fmt.Errorf("action: invalid k8sAction config: %w", err)
	}
	if req.Operation == "" {
		return errors.New("action: k8s_action operation is required")
	}
	if !slices.Contains(cfg.AllowedOperations, req.Operation) {
		return fmt.Errorf("action: k8s_action operation %q is not in allowedOperations", req.Operation)
	}

	maxTargets := int(cfg.MaxTargets)
	if maxTargets <= 0 {
		maxTargets = DefaultK8sActionMaxTargets
	}
	if maxTargets > HardCapK8sActionMaxTargets {
		maxTargets = HardCapK8sActionMaxTargets
	}
	if len(req.Targets) == 0 {
		return errors.New("action: k8s_action requires at least one target")
	}
	if len(req.Targets) > maxTargets {
		return fmt.Errorf("action: k8s_action target count %d exceeds maxTargets %d", len(req.Targets), maxTargets)
	}

	if req.Operation == faberv1alpha1.K8sActionOperationScale {
		if req.Replicas == nil {
			return errors.New("action: scale operation requires target replicas")
		}
		if *req.Replicas < 0 {
			return fmt.Errorf("action: scale replicas %d must be non-negative", *req.Replicas)
		}
		if cfg.MinReplicas != nil && *req.Replicas < *cfg.MinReplicas {
			return fmt.Errorf("action: scale replicas %d is below minReplicas %d", *req.Replicas, *cfg.MinReplicas)
		}
		if cfg.MaxReplicas != nil && *req.Replicas > *cfg.MaxReplicas {
			return fmt.Errorf("action: scale replicas %d exceeds maxReplicas %d", *req.Replicas, *cfg.MaxReplicas)
		}
	}
	if req.Operation == faberv1alpha1.K8sActionOperationAnnotate && len(req.Annotations) == 0 {
		return errors.New("action: annotate operation requires at least one annotation key/value")
	}

	for i, target := range req.Targets {
		kind := strings.TrimSpace(target.Kind)
		name := strings.TrimSpace(target.Name)
		ns := strings.TrimSpace(target.Namespace)
		if kind == "" || name == "" {
			return fmt.Errorf("action: k8s_action target[%d] requires kind and name", i)
		}
		// Non-negotiable runtime hard-deny regardless of config.
		if faberv1alpha1.IsForbiddenK8sActionKind(kind) {
			return fmt.Errorf("action: k8s_action target[%d] kind %q is unconditionally forbidden", i, kind)
		}
		if len(cfg.AllowedKinds) > 0 && !containsFold(cfg.AllowedKinds, kind) {
			return fmt.Errorf("action: k8s_action target[%d] kind %q is not in allowedKinds", i, kind)
		}

		resMeta, err := resolveK8sResourceMeta(kind)
		if err != nil {
			return fmt.Errorf("action: k8s_action target[%d]: %w", i, err)
		}
		if err := validateOperationKind(req.Operation, resMeta.canonicalKind); err != nil {
			return fmt.Errorf("action: k8s_action target[%d]: %w", i, err)
		}

		if resMeta.namespaced {
			if ns == "" {
				return fmt.Errorf("action: k8s_action target[%d] (%s/%s) requires a namespace", i, resMeta.canonicalKind, name)
			}
			if !slices.Contains(cfg.AllowedNamespaces, ns) {
				return fmt.Errorf("action: k8s_action target[%d] namespace %q is not in allowedNamespaces", i, ns)
			}
		} else if ns != "" {
			return fmt.Errorf("action: k8s_action target[%d] cluster-scoped kind %s must not specify namespace %q", i, resMeta.canonicalKind, ns)
		}
	}

	return nil
}

// Execute validates cfg and req, enforces per-target cooldowns, runs live
// SelfSubjectAccessReview pre-flight checks, captures pre-action RollbackSnapshot
// state and executes the Kubernetes write operation.
func (e *K8sActionExecutor) Execute(ctx context.Context, cfg *faberv1alpha1.K8sActionConfig, req K8sActionRequest) (*K8sActionResult, error) {
	if err := ValidateK8sActionRequest(cfg, req); err != nil {
		return nil, err
	}

	now := e.now().UTC()
	if err := e.checkCooldowns(cfg, req, now); err != nil {
		return nil, err
	}
	if err := e.preflightRBAC(ctx, req); err != nil {
		return nil, err
	}

	snapshot := &RollbackSnapshot{
		CapturedAt: now,
		Targets:    make([]TargetRollbackSnapshot, 0, len(req.Targets)),
	}
	executedTargets := make([]string, 0, len(req.Targets))

	for _, rawTarget := range req.Targets {
		meta, err := resolveK8sResourceMeta(rawTarget.Kind)
		if err != nil {
			return nil, err
		}
		target := K8sActionTarget{
			Kind:      meta.canonicalKind,
			Namespace: strings.TrimSpace(rawTarget.Namespace),
			Name:      strings.TrimSpace(rawTarget.Name),
		}

		targetSnap, err := e.executeTarget(ctx, req, target, now)
		if err != nil {
			return nil, err
		}
		snapshot.Targets = append(snapshot.Targets, targetSnap)
		executedTargets = append(executedTargets, target.String())
		e.recordCooldown(req.Operation, target, now)
	}

	return &K8sActionResult{
		Operation: req.Operation,
		Targets:   executedTargets,
		Snapshot:  snapshot,
		Message:   fmt.Sprintf("executed %s on %s", req.Operation, strings.Join(executedTargets, ", ")),
	}, nil
}

// Rollback restores prior Kubernetes object state captured in snapshot in
// reverse mutation order. Irreversible operations such as delete-pod are
// skipped cleanly.
func (e *K8sActionExecutor) Rollback(ctx context.Context, snapshot *RollbackSnapshot) error {
	if snapshot == nil || len(snapshot.Targets) == 0 {
		return nil
	}
	var errs []error
	for i := len(snapshot.Targets) - 1; i >= 0; i-- {
		snap := snapshot.Targets[i]
		if !snap.Reversible {
			continue
		}
		if faberv1alpha1.IsForbiddenK8sActionKind(snap.Target.Kind) {
			errs = append(errs, fmt.Errorf("action: rollback refused for forbidden kind %q", snap.Target.Kind))
			continue
		}
		if err := e.rollbackTarget(ctx, snap); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *K8sActionExecutor) checkCooldowns(cfg *faberv1alpha1.K8sActionConfig, req K8sActionRequest, now time.Time) error {
	if cfg.Cooldown == nil || cfg.Cooldown.Duration <= 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, rawTarget := range req.Targets {
		meta, err := resolveK8sResourceMeta(rawTarget.Kind)
		if err != nil {
			return err
		}
		target := K8sActionTarget{
			Kind:      meta.canonicalKind,
			Namespace: strings.TrimSpace(rawTarget.Namespace),
			Name:      strings.TrimSpace(rawTarget.Name),
		}
		key := cooldownKey(req.Operation, target)
		if last, ok := e.cooldowns[key]; ok {
			elapsed := now.Sub(last)
			if elapsed < cfg.Cooldown.Duration {
				remaining := cfg.Cooldown.Duration - elapsed
				return fmt.Errorf("action: k8s_action %s on %s is in cooldown (%s remaining)", req.Operation, target.String(), remaining.Round(time.Second))
			}
		}
	}
	return nil
}

func (e *K8sActionExecutor) recordCooldown(op faberv1alpha1.K8sActionOperation, target K8sActionTarget, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cooldowns[cooldownKey(op, target)] = at
}

func cooldownKey(op faberv1alpha1.K8sActionOperation, target K8sActionTarget) string {
	return fmt.Sprintf("%s:%s", op, strings.ToLower(target.String()))
}

func (e *K8sActionExecutor) preflightRBAC(ctx context.Context, req K8sActionRequest) error {
	verbs := requiredVerbsForOperation(req.Operation)
	var missing []string

	for _, target := range req.Targets {
		meta, err := resolveK8sResourceMeta(target.Kind)
		if err != nil {
			return err
		}
		ns := strings.TrimSpace(target.Namespace)
		if !meta.namespaced {
			ns = ""
		}
		for _, verb := range verbs {
			allowed, err := e.rbacChecker.Check(ctx, ns, meta.apiGroup, meta.resource, verb)
			if err != nil {
				return fmt.Errorf("action: rbac pre-flight failed for %s/%s (%s): %w", formatAPIGroup(meta.apiGroup), meta.resource, verb, err)
			}
			if !allowed {
				if ns != "" {
					missing = append(missing, fmt.Sprintf("%s/%s (%s in namespace %s)", formatAPIGroup(meta.apiGroup), meta.resource, verb, ns))
				} else {
					missing = append(missing, fmt.Sprintf("%s/%s (%s)", formatAPIGroup(meta.apiGroup), meta.resource, verb))
				}
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("action: missing RBAC for k8s_action %s: %s (grant opt-in write permissions via Helm values.rbac.writeRules)", req.Operation, strings.Join(missing, ", "))
	}
	return nil
}

func (e *K8sActionExecutor) executeTarget(
	ctx context.Context,
	req K8sActionRequest,
	target K8sActionTarget,
	now time.Time,
) (TargetRollbackSnapshot, error) {
	switch req.Operation {
	case faberv1alpha1.K8sActionOperationRolloutRestart:
		return e.executeRolloutRestart(ctx, target, now)
	case faberv1alpha1.K8sActionOperationScale:
		return e.executeScale(ctx, target, *req.Replicas)
	case faberv1alpha1.K8sActionOperationDeletePod:
		return e.executeDeletePod(ctx, target)
	case faberv1alpha1.K8sActionOperationCordon:
		return e.executeCordon(ctx, target)
	case faberv1alpha1.K8sActionOperationAnnotate:
		return e.executeAnnotate(ctx, target, req.Annotations)
	default:
		return TargetRollbackSnapshot{}, fmt.Errorf("action: unsupported k8s_action operation %q", req.Operation)
	}
}

func (e *K8sActionExecutor) executeRolloutRestart(ctx context.Context, target K8sActionTarget, now time.Time) (TargetRollbackSnapshot, error) {
	snap := TargetRollbackSnapshot{
		Operation:  faberv1alpha1.K8sActionOperationRolloutRestart,
		Target:     target,
		Reversible: true,
	}

	var prevAnnotations map[string]string
	switch target.Kind {
	case "Deployment":
		obj, err := e.cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		prevAnnotations = obj.Spec.Template.Annotations
	case "StatefulSet":
		obj, err := e.cs.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		prevAnnotations = obj.Spec.Template.Annotations
	case "DaemonSet":
		obj, err := e.cs.AppsV1().DaemonSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		prevAnnotations = obj.Spec.Template.Annotations
	default:
		return TargetRollbackSnapshot{}, fmt.Errorf("action: rollout-restart unsupported for kind %q", target.Kind)
	}

	if prevAnnotations != nil {
		if prevVal, exists := prevAnnotations[RestartedAtAnnotation]; exists {
			cp := prevVal
			snap.PreviousRestartedAt = &cp
		}
	}

	restartedAt := now.Format(time.RFC3339)
	patchBytes, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]any{
						RestartedAtAnnotation: restartedAt,
					},
				},
			},
		},
	})
	if err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: marshal rollout-restart patch: %w", err)
	}

	if err := e.patchWorkload(ctx, target, patchBytes); err != nil {
		return TargetRollbackSnapshot{}, err
	}
	return snap, nil
}

func (e *K8sActionExecutor) executeScale(ctx context.Context, target K8sActionTarget, replicas int32) (TargetRollbackSnapshot, error) {
	var prevReplicas int32 = 1
	switch target.Kind {
	case "Deployment":
		obj, err := e.cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		if obj.Spec.Replicas != nil {
			prevReplicas = *obj.Spec.Replicas
		}
	case "StatefulSet":
		obj, err := e.cs.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		if obj.Spec.Replicas != nil {
			prevReplicas = *obj.Spec.Replicas
		}
	default:
		return TargetRollbackSnapshot{}, fmt.Errorf("action: scale unsupported for kind %q", target.Kind)
	}

	patchBytes, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"replicas": replicas,
		},
	})
	if err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: marshal scale patch: %w", err)
	}
	if err := e.patchWorkload(ctx, target, patchBytes); err != nil {
		return TargetRollbackSnapshot{}, err
	}

	prevCopy := prevReplicas
	return TargetRollbackSnapshot{
		Operation:        faberv1alpha1.K8sActionOperationScale,
		Target:           target,
		Reversible:       true,
		PreviousReplicas: &prevCopy,
	}, nil
}

func (e *K8sActionExecutor) executeDeletePod(ctx context.Context, target K8sActionTarget) (TargetRollbackSnapshot, error) {
	if _, err := e.cs.CoreV1().Pods(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{}); err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
	}
	if err := e.cs.CoreV1().Pods(target.Namespace).Delete(ctx, target.Name, metav1.DeleteOptions{}); err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: delete %s: %w", target.String(), err)
	}
	return TargetRollbackSnapshot{
		Operation:  faberv1alpha1.K8sActionOperationDeletePod,
		Target:     target,
		Reversible: false,
	}, nil
}

func (e *K8sActionExecutor) executeCordon(ctx context.Context, target K8sActionTarget) (TargetRollbackSnapshot, error) {
	node, err := e.cs.CoreV1().Nodes().Get(ctx, target.Name, metav1.GetOptions{})
	if err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: get %s: %w", target.String(), err)
	}
	prev := node.Spec.Unschedulable
	patchBytes, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"unschedulable": true,
		},
	})
	if err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: marshal cordon patch: %w", err)
	}
	if _, err := e.cs.CoreV1().Nodes().Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: cordon %s: %w", target.String(), err)
	}
	return TargetRollbackSnapshot{
		Operation:             faberv1alpha1.K8sActionOperationCordon,
		Target:                target,
		Reversible:            true,
		PreviousUnschedulable: &prev,
	}, nil
}

func (e *K8sActionExecutor) executeAnnotate(ctx context.Context, target K8sActionTarget, annotations map[string]string) (TargetRollbackSnapshot, error) {
	existing, err := e.getObjectAnnotations(ctx, target)
	if err != nil {
		return TargetRollbackSnapshot{}, err
	}

	snap := TargetRollbackSnapshot{
		Operation:           faberv1alpha1.K8sActionOperationAnnotate,
		Target:              target,
		Reversible:          true,
		PreviousAnnotations: make(map[string]string),
	}
	patchAnn := make(map[string]any, len(annotations))
	for k, v := range annotations {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		patchAnn[key] = v
		if existing != nil {
			if oldVal, ok := existing[key]; ok {
				snap.PreviousAnnotations[key] = oldVal
				continue
			}
		}
		snap.AddedAnnotationKeys = append(snap.AddedAnnotationKeys, key)
	}
	if len(patchAnn) == 0 {
		return TargetRollbackSnapshot{}, errors.New("action: annotate operation has no non-empty annotation keys")
	}

	patchBytes, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": patchAnn,
		},
	})
	if err != nil {
		return TargetRollbackSnapshot{}, fmt.Errorf("action: marshal annotate patch: %w", err)
	}
	if err := e.patchAnyObject(ctx, target, patchBytes); err != nil {
		return TargetRollbackSnapshot{}, err
	}
	return snap, nil
}

func (e *K8sActionExecutor) rollbackTarget(ctx context.Context, snap TargetRollbackSnapshot) error {
	switch snap.Operation {
	case faberv1alpha1.K8sActionOperationScale:
		if snap.PreviousReplicas == nil {
			return nil
		}
		patchBytes, err := json.Marshal(map[string]any{
			"spec": map[string]any{
				"replicas": *snap.PreviousReplicas,
			},
		})
		if err != nil {
			return fmt.Errorf("action: marshal scale rollback patch: %w", err)
		}
		return e.patchWorkload(ctx, snap.Target, patchBytes)

	case faberv1alpha1.K8sActionOperationCordon:
		prev := false
		if snap.PreviousUnschedulable != nil {
			prev = *snap.PreviousUnschedulable
		}
		patchBytes, err := json.Marshal(map[string]any{
			"spec": map[string]any{
				"unschedulable": prev,
			},
		})
		if err != nil {
			return fmt.Errorf("action: marshal cordon rollback patch: %w", err)
		}
		if _, err := e.cs.CoreV1().Nodes().Patch(ctx, snap.Target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: rollback cordon %s: %w", snap.Target.String(), err)
		}
		return nil

	case faberv1alpha1.K8sActionOperationAnnotate:
		annPatch := make(map[string]any, len(snap.PreviousAnnotations)+len(snap.AddedAnnotationKeys))
		for k, v := range snap.PreviousAnnotations {
			annPatch[k] = v
		}
		for _, k := range snap.AddedAnnotationKeys {
			annPatch[k] = nil
		}
		if len(annPatch) == 0 {
			return nil
		}
		patchBytes, err := json.Marshal(map[string]any{
			"metadata": map[string]any{
				"annotations": annPatch,
			},
		})
		if err != nil {
			return fmt.Errorf("action: marshal annotate rollback patch: %w", err)
		}
		return e.patchAnyObject(ctx, snap.Target, patchBytes)

	case faberv1alpha1.K8sActionOperationRolloutRestart:
		var val any
		if snap.PreviousRestartedAt != nil {
			val = *snap.PreviousRestartedAt
		}
		patchBytes, err := json.Marshal(map[string]any{
			"spec": map[string]any{
				"template": map[string]any{
					"metadata": map[string]any{
						"annotations": map[string]any{
							RestartedAtAnnotation: val,
						},
					},
				},
			},
		})
		if err != nil {
			return fmt.Errorf("action: marshal rollout-restart rollback patch: %w", err)
		}
		return e.patchWorkload(ctx, snap.Target, patchBytes)

	default:
		return nil
	}
}

func (e *K8sActionExecutor) patchWorkload(ctx context.Context, target K8sActionTarget, patchBytes []byte) error {
	switch target.Kind {
	case "Deployment":
		if _, err := e.cs.AppsV1().Deployments(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "StatefulSet":
		if _, err := e.cs.AppsV1().StatefulSets(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "DaemonSet":
		if _, err := e.cs.AppsV1().DaemonSets(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	default:
		return fmt.Errorf("action: unsupported workload kind %q", target.Kind)
	}
}

func (e *K8sActionExecutor) getObjectAnnotations(ctx context.Context, target K8sActionTarget) (map[string]string, error) {
	switch target.Kind {
	case "Deployment":
		obj, err := e.cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "StatefulSet":
		obj, err := e.cs.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "DaemonSet":
		obj, err := e.cs.AppsV1().DaemonSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "Pod":
		obj, err := e.cs.CoreV1().Pods(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "Node":
		obj, err := e.cs.CoreV1().Nodes().Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "Service":
		obj, err := e.cs.CoreV1().Services(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "ConfigMap":
		obj, err := e.cs.CoreV1().ConfigMaps(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	default:
		return nil, fmt.Errorf("action: unsupported kind %q for annotate", target.Kind)
	}
}

func (e *K8sActionExecutor) patchAnyObject(ctx context.Context, target K8sActionTarget, patchBytes []byte) error {
	switch target.Kind {
	case "Deployment", "StatefulSet", "DaemonSet":
		return e.patchWorkload(ctx, target, patchBytes)
	case "Pod":
		if _, err := e.cs.CoreV1().Pods(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "Node":
		if _, err := e.cs.CoreV1().Nodes().Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "Service":
		if _, err := e.cs.CoreV1().Services(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "ConfigMap":
		if _, err := e.cs.CoreV1().ConfigMaps(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	default:
		return fmt.Errorf("action: unsupported kind %q for patch", target.Kind)
	}
}

type k8sResourceMeta struct {
	canonicalKind string
	apiGroup      string
	resource      string
	namespaced    bool
}

func resolveK8sResourceMeta(kind string) (k8sResourceMeta, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "deployment", "deployments":
		return k8sResourceMeta{canonicalKind: "Deployment", apiGroup: "apps", resource: "deployments", namespaced: true}, nil
	case "statefulset", "statefulsets":
		return k8sResourceMeta{canonicalKind: "StatefulSet", apiGroup: "apps", resource: "statefulsets", namespaced: true}, nil
	case "daemonset", "daemonsets":
		return k8sResourceMeta{canonicalKind: "DaemonSet", apiGroup: "apps", resource: "daemonsets", namespaced: true}, nil
	case "pod", "pods":
		return k8sResourceMeta{canonicalKind: "Pod", apiGroup: "", resource: "pods", namespaced: true}, nil
	case "node", "nodes":
		return k8sResourceMeta{canonicalKind: "Node", apiGroup: "", resource: "nodes", namespaced: false}, nil
	case "service", "services":
		return k8sResourceMeta{canonicalKind: "Service", apiGroup: "", resource: "services", namespaced: true}, nil
	case "configmap", "configmaps":
		return k8sResourceMeta{canonicalKind: "ConfigMap", apiGroup: "", resource: "configmaps", namespaced: true}, nil
	default:
		return k8sResourceMeta{}, fmt.Errorf("unsupported k8s_action target kind %q", kind)
	}
}

func validateOperationKind(op faberv1alpha1.K8sActionOperation, canonicalKind string) error {
	switch op {
	case faberv1alpha1.K8sActionOperationRolloutRestart:
		if canonicalKind != "Deployment" && canonicalKind != "StatefulSet" && canonicalKind != "DaemonSet" {
			return fmt.Errorf("operation %q requires Deployment, StatefulSet or DaemonSet, got %s", op, canonicalKind)
		}
	case faberv1alpha1.K8sActionOperationScale:
		if canonicalKind != "Deployment" && canonicalKind != "StatefulSet" {
			return fmt.Errorf("operation %q requires Deployment or StatefulSet, got %s", op, canonicalKind)
		}
	case faberv1alpha1.K8sActionOperationDeletePod:
		if canonicalKind != "Pod" {
			return fmt.Errorf("operation %q requires Pod, got %s", op, canonicalKind)
		}
	case faberv1alpha1.K8sActionOperationCordon:
		if canonicalKind != "Node" {
			return fmt.Errorf("operation %q requires Node, got %s", op, canonicalKind)
		}
	case faberv1alpha1.K8sActionOperationAnnotate:
		return nil
	default:
		return fmt.Errorf("unsupported operation %q", op)
	}
	return nil
}

func requiredVerbsForOperation(op faberv1alpha1.K8sActionOperation) []string {
	switch op {
	case faberv1alpha1.K8sActionOperationDeletePod:
		return []string{"get", "delete"}
	default:
		return []string{"get", "patch"}
	}
}

func containsFold(list []string, target string) bool {
	norm := strings.TrimSpace(target)
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), norm) {
			return true
		}
	}
	return false
}

func formatAPIGroup(group string) string {
	if strings.TrimSpace(group) == "" {
		return "core"
	}
	return strings.TrimSpace(group)
}
