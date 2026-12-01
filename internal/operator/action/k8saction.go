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
	"k8s.io/client-go/rest"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const (
	// DefaultK8sActionMaxTargets is the default target cap when K8sActionPolicy.MaxTargets is unset.
	DefaultK8sActionMaxTargets = 1
	// HardCapK8sActionMaxTargets is the unconditional upper bound on mutated Kubernetes objects per run.
	HardCapK8sActionMaxTargets = 10
	// RestartedAtAnnotation is the standard Kubernetes pod template annotation used for rollout restarts.
	RestartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"
	// ActorImpersonationPrefix is prepended to Automation names when building per-automation Kubernetes impersonated users.
	ActorImpersonationPrefix = "faber-actor-"
)

// ImpersonationConfig controls opt-in per-automation Kubernetes actor impersonation
// so Kubernetes API audit logs identify the exact Automation executing writes.
type ImpersonationConfig struct {
	Enabled          bool
	IncludeNamespace bool
	Groups           []string
	Extra            map[string][]string
}

// ImpersonatedClientsetFactory builds a Kubernetes clientset from an impersonated rest.Config.
type ImpersonatedClientsetFactory func(cfg *rest.Config) (kubernetes.Interface, error)

// ImpersonatedActorName builds the canonical Kubernetes impersonation username
// ("faber-actor-<automation>" or "faber-actor-<namespace>-<automation>" when includeNamespace is true).
func ImpersonatedActorName(namespace, automationName string, includeNamespace bool) string {
	name := sanitizeActorSegment(automationName)
	if name == "" {
		return ""
	}
	if includeNamespace {
		if ns := sanitizeActorSegment(namespace); ns != "" {
			return ActorImpersonationPrefix + ns + "-" + name
		}
	}
	return ActorImpersonationPrefix + name
}

func sanitizeActorSegment(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := range len(trimmed) {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// BuildImpersonatedRESTConfig copies baseCfg and configures rest.ImpersonationConfig
// with UserName "faber-actor-<automation>" (or namespace-qualified when cfg.IncludeNamespace is true).
func BuildImpersonatedRESTConfig(
	baseCfg *rest.Config,
	cfg ImpersonationConfig,
	namespace, automationName string,
) (*rest.Config, string, error) {
	if baseCfg == nil {
		return nil, "", errors.New("action: base kubernetes rest.Config is required for actor impersonation")
	}
	actor := ImpersonatedActorName(namespace, automationName, cfg.IncludeNamespace)
	if actor == "" {
		return nil, "", errors.New("action: automation name is required for actor impersonation")
	}
	copied := rest.CopyConfig(baseCfg)
	var extra map[string][]string
	if len(cfg.Extra) > 0 {
		extra = make(map[string][]string, len(cfg.Extra))
		for k, vals := range cfg.Extra {
			extra[k] = append([]string(nil), vals...)
		}
	}
	copied.Impersonate = rest.ImpersonationConfig{
		UserName: actor,
		Groups:   append([]string(nil), cfg.Groups...),
		Extra:    extra,
	}
	return copied, actor, nil
}

// K8sActionPolicy defines the machine-enforced blast-radius policy for k8s_action execution.
type K8sActionPolicy struct {
	Enabled           bool
	AllowedOperations []faberv1beta1.K8sActionOperation
	AllowedKinds      []string
	AllowedNamespaces []string
	MaxTargets        int32
	MinReplicas       *int32
	MaxReplicas       *int32
	MaxReplicaDelta   int32
	Cooldown          time.Duration
}

// K8sActionPolicyFromPlaybookAction builds a K8sActionPolicy from a PlaybookAction contract.
func K8sActionPolicyFromPlaybookAction(act *faberv1beta1.PlaybookAction) *K8sActionPolicy {
	if act == nil || act.Kind != faberv1beta1.ActionKindK8sAction {
		return nil
	}
	pol := &K8sActionPolicy{
		Enabled:           true,
		AllowedOperations: append([]faberv1beta1.K8sActionOperation(nil), act.K8sOperations...),
	}
	if act.BlastRadius != nil {
		pol.AllowedKinds = append([]string(nil), act.BlastRadius.Kinds...)
		pol.AllowedNamespaces = append([]string(nil), act.BlastRadius.Namespaces...)
		pol.MaxTargets = act.BlastRadius.MaxObjects
		pol.MinReplicas = act.BlastRadius.MinReplicas
		pol.MaxReplicas = act.BlastRadius.MaxReplicas
		pol.MaxReplicaDelta = act.BlastRadius.MaxReplicaDelta
	}
	return pol
}

// IsForbiddenK8sActionKind reports whether kind is unconditionally forbidden for k8s_action writes.
func IsForbiddenK8sActionKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "secret", "secrets",
		"role", "roles",
		"clusterrole", "clusterroles",
		"rolebinding", "rolebindings",
		"clusterrolebinding", "clusterrolebindings",
		"customresourcedefinition", "customresourcedefinitions",
		"persistentvolumeclaim", "persistentvolumeclaims",
		"networkpolicy", "networkpolicies",
		"validatingwebhookconfiguration", "mutatingwebhookconfiguration",
		"nodepool", "nodepools":
		return true
	default:
		return false
	}
}

// ValidateK8sActionPolicy validates a K8sActionPolicy for internal consistency and forbidden kinds.
func ValidateK8sActionPolicy(cfg *K8sActionPolicy) error {
	if cfg == nil {
		return errors.New("k8sAction policy is nil")
	}
	if len(cfg.AllowedOperations) == 0 {
		return errors.New("k8sAction requires at least one allowed operation")
	}
	for _, kind := range cfg.AllowedKinds {
		if IsForbiddenK8sActionKind(kind) {
			return fmt.Errorf("k8sAction allowedKinds includes forbidden kind %q", kind)
		}
	}
	if cfg.MinReplicas != nil && cfg.MaxReplicas != nil && *cfg.MinReplicas > *cfg.MaxReplicas {
		return fmt.Errorf("k8sAction minReplicas %d exceeds maxReplicas %d", *cfg.MinReplicas, *cfg.MaxReplicas)
	}
	return nil
}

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
	Operation           faberv1beta1.K8sActionOperation `json:"operation"`
	Targets             []K8sActionTarget               `json:"targets"`
	Replicas            *int32                          `json:"replicas,omitempty"`
	Annotations         map[string]string               `json:"annotations,omitempty"`
	AutomationName      string                          `json:"automationName,omitempty"`
	AutomationNamespace string                          `json:"automationNamespace,omitempty"`
	Impersonate         *bool                           `json:"impersonate,omitempty"`
}

// TargetRollbackSnapshot captures pre-mutation state for a single Kubernetes object.
type TargetRollbackSnapshot struct {
	Operation             faberv1beta1.K8sActionOperation `json:"operation"`
	Target                K8sActionTarget                 `json:"target"`
	Reversible            bool                            `json:"reversible"`
	PreviousReplicas      *int32                          `json:"previousReplicas,omitempty"`
	PreviousUnschedulable *bool                           `json:"previousUnschedulable,omitempty"`
	PreviousAnnotations   map[string]string               `json:"previousAnnotations,omitempty"`
	AddedAnnotationKeys   []string                        `json:"addedAnnotationKeys,omitempty"`
	PreviousRestartedAt   *string                         `json:"previousRestartedAt,omitempty"`
}

// RollbackSnapshot captures pre-action state for every mutated target in a run.
type RollbackSnapshot struct {
	CapturedAt          time.Time                `json:"capturedAt"`
	ImpersonatedActor   string                   `json:"impersonatedActor,omitempty"`
	AutomationNamespace string                   `json:"automationNamespace,omitempty"`
	AutomationName      string                   `json:"automationName,omitempty"`
	Targets             []TargetRollbackSnapshot `json:"targets"`
}

// K8sActionResult summarizes a completed scoped Kubernetes write execution.
type K8sActionResult struct {
	Operation         faberv1beta1.K8sActionOperation `json:"operation"`
	Targets           []string                        `json:"targets"`
	DryRunPassed      bool                            `json:"dryRunPassed"`
	ImpersonatedActor string                          `json:"impersonatedActor,omitempty"`
	Snapshot          *RollbackSnapshot               `json:"snapshot,omitempty"`
	Message           string                          `json:"message"`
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
	Clientset                  kubernetes.Interface
	RESTConfig                 *rest.Config
	Impersonation              ImpersonationConfig
	ImpersonatedClientsetBuild ImpersonatedClientsetFactory
	RBACChecker                RBACChecker
	Now                        func() time.Time
}

// K8sActionExecutor performs allowlisted, blast-radius-bounded Kubernetes write
// operations with runtime kind denylists, SelfSubjectAccessReview pre-flight,
// mandatory server-side dryRun=All verification, per-automation actor impersonation,
// per-target cooldowns and pre-action RollbackSnapshot capture.
type K8sActionExecutor struct {
	cs                  kubernetes.Interface
	restConfig          *rest.Config
	impersonation       ImpersonationConfig
	impersonatedFactory ImpersonatedClientsetFactory
	rbacChecker         RBACChecker
	customRBACChecker   bool
	now                 func() time.Time

	mu        sync.Mutex
	cooldowns map[string]time.Time
}

// NewK8sActionExecutor constructs a validated K8sActionExecutor.
func NewK8sActionExecutor(cfg K8sActionExecutorConfig) (*K8sActionExecutor, error) {
	if cfg.Clientset == nil && cfg.RESTConfig == nil {
		return nil, errors.New("action: kubernetes clientset or rest.Config is required for K8sActionExecutor")
	}
	cs := cfg.Clientset
	if cs == nil && cfg.RESTConfig != nil {
		var err error
		cs, err = kubernetes.NewForConfig(cfg.RESTConfig)
		if err != nil {
			return nil, fmt.Errorf("action: build kubernetes clientset: %w", err)
		}
	}
	checker := cfg.RBACChecker
	customChecker := checker != nil
	if checker == nil {
		checker = &clientsetRBACChecker{cs: cs}
	}
	impFactory := cfg.ImpersonatedClientsetBuild
	if impFactory == nil {
		impFactory = func(c *rest.Config) (kubernetes.Interface, error) {
			return kubernetes.NewForConfig(c)
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &K8sActionExecutor{
		cs:                  cs,
		restConfig:          cfg.RESTConfig,
		impersonation:       cfg.Impersonation,
		impersonatedFactory: impFactory,
		rbacChecker:         checker,
		customRBACChecker:   customChecker,
		now:                 nowFn,
		cooldowns:           make(map[string]time.Time),
	}, nil
}

// ActorForRequest returns the impersonated Kubernetes username that will be used
// when executing req, or empty string when actor impersonation is disabled.
func (e *K8sActionExecutor) ActorForRequest(req K8sActionRequest) string {
	if e == nil || !e.shouldImpersonate(req) {
		return ""
	}
	return ImpersonatedActorName(req.AutomationNamespace, req.AutomationName, e.impersonation.IncludeNamespace)
}

func (e *K8sActionExecutor) shouldImpersonate(req K8sActionRequest) bool {
	if req.Impersonate != nil {
		return *req.Impersonate
	}
	return e.impersonation.Enabled
}

func (e *K8sActionExecutor) resolveClientForRequest(req K8sActionRequest) (kubernetes.Interface, RBACChecker, string, error) {
	if !e.shouldImpersonate(req) {
		return e.cs, e.rbacChecker, "", nil
	}
	impCfg, actor, err := BuildImpersonatedRESTConfig(e.restConfig, e.impersonation, req.AutomationNamespace, req.AutomationName)
	if err != nil {
		return nil, nil, "", err
	}
	impCS, err := e.impersonatedFactory(impCfg)
	if err != nil {
		return nil, nil, "", fmt.Errorf("action: build impersonated kubernetes client for %q: %w", actor, err)
	}
	checker := e.rbacChecker
	if !e.customRBACChecker {
		checker = &clientsetRBACChecker{cs: impCS}
	}
	return impCS, checker, actor, nil
}

// ValidateK8sActionRequest enforces static blast-radius, kind denylist,
// operation allowlist, namespace allowlist, replica bounds and target count caps.
func ValidateK8sActionRequest(cfg *K8sActionPolicy, req K8sActionRequest) error {
	if cfg == nil || !cfg.Enabled {
		return errors.New("action: k8s_action is disabled in Playbook action contract")
	}
	if err := ValidateK8sActionPolicy(cfg); err != nil {
		return fmt.Errorf("action: invalid k8sAction policy: %w", err)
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

	if req.Operation == faberv1beta1.K8sActionOperationScale {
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
	if req.Operation == faberv1beta1.K8sActionOperationAnnotate && len(req.Annotations) == 0 {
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
		if IsForbiddenK8sActionKind(kind) {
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
			if len(cfg.AllowedNamespaces) > 0 && !slices.Contains(cfg.AllowedNamespaces, ns) {
				return fmt.Errorf("action: k8s_action target[%d] namespace %q is not in allowedNamespaces", i, ns)
			}
		} else if ns != "" {
			return fmt.Errorf("action: k8s_action target[%d] cluster-scoped kind %s must not specify namespace %q", i, resMeta.canonicalKind, ns)
		}
	}

	return nil
}

type preparedK8sTarget struct {
	target     K8sActionTarget
	snapshot   TargetRollbackSnapshot
	patchBytes []byte
}

// DryRun validates cfg and req, enforces cooldowns and RBAC preflight, builds
// target patches, and executes server-side dryRun=All against every target
// without applying any live cluster write.
func (e *K8sActionExecutor) DryRun(ctx context.Context, cfg *K8sActionPolicy, req K8sActionRequest) error {
	if err := ValidateK8sActionRequest(cfg, req); err != nil {
		return err
	}
	cs, checker, _, err := e.resolveClientForRequest(req)
	if err != nil {
		return err
	}
	now := e.now().UTC()
	if err := e.checkCooldowns(cfg, req, now); err != nil {
		return err
	}
	if err := e.preflightRBACWithChecker(ctx, checker, req); err != nil {
		return err
	}
	prepared, err := e.prepareTargetsWithClient(ctx, cs, cfg, req, now)
	if err != nil {
		return err
	}
	return e.runServerSideDryRunWithClient(ctx, cs, req.Operation, prepared)
}

// Execute validates cfg and req, enforces per-target cooldowns, runs live
// SelfSubjectAccessReview pre-flight checks, captures pre-action RollbackSnapshot
// state, runs mandatory server-side dryRun=All for every target, and only then
// applies the live Kubernetes write operation using an impersonated client when enabled.
func (e *K8sActionExecutor) Execute(ctx context.Context, cfg *K8sActionPolicy, req K8sActionRequest) (*K8sActionResult, error) {
	if err := ValidateK8sActionRequest(cfg, req); err != nil {
		return nil, err
	}

	cs, checker, actor, err := e.resolveClientForRequest(req)
	if err != nil {
		return nil, err
	}

	now := e.now().UTC()
	if err := e.checkCooldowns(cfg, req, now); err != nil {
		return nil, err
	}
	if err := e.preflightRBACWithChecker(ctx, checker, req); err != nil {
		return nil, err
	}

	prepared, err := e.prepareTargetsWithClient(ctx, cs, cfg, req, now)
	if err != nil {
		return nil, err
	}

	// Mandatory server-side dryRun=All before any live mutation.
	if err := e.runServerSideDryRunWithClient(ctx, cs, req.Operation, prepared); err != nil {
		return nil, err
	}

	snapshot := &RollbackSnapshot{
		CapturedAt:          now,
		ImpersonatedActor:   actor,
		AutomationNamespace: strings.TrimSpace(req.AutomationNamespace),
		AutomationName:      strings.TrimSpace(req.AutomationName),
		Targets:             make([]TargetRollbackSnapshot, 0, len(prepared)),
	}
	executedTargets := make([]string, 0, len(prepared))

	for _, item := range prepared {
		if err := e.applyPreparedTargetWithClient(ctx, cs, req.Operation, item, false); err != nil {
			return nil, err
		}
		snapshot.Targets = append(snapshot.Targets, item.snapshot)
		executedTargets = append(executedTargets, item.target.String())
		e.recordCooldown(req.Operation, item.target, now)
	}

	msg := fmt.Sprintf("executed %s on %s", req.Operation, strings.Join(executedTargets, ", "))
	if actor != "" {
		msg = fmt.Sprintf("%s as %s", msg, actor)
	}

	return &K8sActionResult{
		Operation:         req.Operation,
		Targets:           executedTargets,
		DryRunPassed:      true,
		ImpersonatedActor: actor,
		Snapshot:          snapshot,
		Message:           msg,
	}, nil
}

// Rollback restores prior Kubernetes object state captured in snapshot in
// reverse mutation order. Irreversible operations such as delete-pod are
// skipped cleanly.
func (e *K8sActionExecutor) Rollback(ctx context.Context, snapshot *RollbackSnapshot) error {
	if snapshot == nil || len(snapshot.Targets) == 0 {
		return nil
	}
	cs := e.cs
	if strings.TrimSpace(snapshot.ImpersonatedActor) != "" && e.restConfig != nil {
		copied := rest.CopyConfig(e.restConfig)
		copied.Impersonate = rest.ImpersonationConfig{
			UserName: strings.TrimSpace(snapshot.ImpersonatedActor),
			Groups:   append([]string(nil), e.impersonation.Groups...),
		}
		if impCS, err := e.impersonatedFactory(copied); err == nil {
			cs = impCS
		}
	}
	var errs []error
	for i := len(snapshot.Targets) - 1; i >= 0; i-- {
		snap := snapshot.Targets[i]
		if !snap.Reversible {
			continue
		}
		if IsForbiddenK8sActionKind(snap.Target.Kind) {
			errs = append(errs, fmt.Errorf("action: rollback refused for forbidden kind %q", snap.Target.Kind))
			continue
		}
		if err := e.rollbackTargetWithClient(ctx, cs, snap); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *K8sActionExecutor) prepareTargetsWithClient(
	ctx context.Context,
	cs kubernetes.Interface,
	cfg *K8sActionPolicy,
	req K8sActionRequest,
	now time.Time,
) ([]preparedK8sTarget, error) {
	prepared := make([]preparedK8sTarget, 0, len(req.Targets))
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
		item, err := e.prepareTargetWithClient(ctx, cs, cfg, req, target, now)
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, item)
	}
	return prepared, nil
}

func (e *K8sActionExecutor) runServerSideDryRunWithClient(
	ctx context.Context,
	cs kubernetes.Interface,
	op faberv1beta1.K8sActionOperation,
	prepared []preparedK8sTarget,
) error {
	for _, item := range prepared {
		if err := e.applyPreparedTargetWithClient(ctx, cs, op, item, true); err != nil {
			return fmt.Errorf("action: server-side dryRun=All failed for %s on %s: %w", op, item.target.String(), err)
		}
	}
	return nil
}

func (e *K8sActionExecutor) prepareTargetWithClient(
	ctx context.Context,
	cs kubernetes.Interface,
	cfg *K8sActionPolicy,
	req K8sActionRequest,
	target K8sActionTarget,
	now time.Time,
) (preparedK8sTarget, error) {
	switch req.Operation {
	case faberv1beta1.K8sActionOperationRolloutRestart:
		return e.prepareRolloutRestartWithClient(ctx, cs, target, now)
	case faberv1beta1.K8sActionOperationScale:
		return e.prepareScaleWithClient(ctx, cs, cfg, target, *req.Replicas)
	case faberv1beta1.K8sActionOperationDeletePod:
		return e.prepareDeletePodWithClient(ctx, cs, target)
	case faberv1beta1.K8sActionOperationCordon:
		return e.prepareCordonWithClient(ctx, cs, target)
	case faberv1beta1.K8sActionOperationAnnotate:
		return e.prepareAnnotateWithClient(ctx, cs, target, req.Annotations)
	default:
		return preparedK8sTarget{}, fmt.Errorf("action: unsupported k8s_action operation %q", req.Operation)
	}
}

func (e *K8sActionExecutor) applyPreparedTargetWithClient(
	ctx context.Context,
	cs kubernetes.Interface,
	op faberv1beta1.K8sActionOperation,
	item preparedK8sTarget,
	dryRun bool,
) error {
	var dryRunSlice []string
	if dryRun {
		dryRunSlice = []string{metav1.DryRunAll}
	}
	switch op {
	case faberv1beta1.K8sActionOperationRolloutRestart, faberv1beta1.K8sActionOperationScale:
		return e.patchWorkloadWithClient(ctx, cs, item.target, item.patchBytes, metav1.PatchOptions{DryRun: dryRunSlice})
	case faberv1beta1.K8sActionOperationDeletePod:
		if err := cs.CoreV1().Pods(item.target.Namespace).Delete(ctx, item.target.Name, metav1.DeleteOptions{DryRun: dryRunSlice}); err != nil {
			return fmt.Errorf("action: delete %s: %w", item.target.String(), err)
		}
		return nil
	case faberv1beta1.K8sActionOperationCordon:
		if _, err := cs.CoreV1().Nodes().Patch(ctx, item.target.Name, types.MergePatchType, item.patchBytes, metav1.PatchOptions{DryRun: dryRunSlice}); err != nil {
			return fmt.Errorf("action: cordon %s: %w", item.target.String(), err)
		}
		return nil
	case faberv1beta1.K8sActionOperationAnnotate:
		return e.patchAnyObjectWithClient(ctx, cs, item.target, item.patchBytes, metav1.PatchOptions{DryRun: dryRunSlice})
	default:
		return fmt.Errorf("action: unsupported k8s_action operation %q", op)
	}
}

func (e *K8sActionExecutor) checkCooldowns(cfg *K8sActionPolicy, req K8sActionRequest, now time.Time) error {
	if cfg.Cooldown <= 0 {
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
			if elapsed < cfg.Cooldown {
				remaining := cfg.Cooldown - elapsed
				return fmt.Errorf("action: k8s_action %s on %s is in cooldown (%s remaining)", req.Operation, target.String(), remaining.Round(time.Second))
			}
		}
	}
	return nil
}

func (e *K8sActionExecutor) recordCooldown(op faberv1beta1.K8sActionOperation, target K8sActionTarget, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cooldowns[cooldownKey(op, target)] = at
}

func cooldownKey(op faberv1beta1.K8sActionOperation, target K8sActionTarget) string {
	return fmt.Sprintf("%s:%s", op, strings.ToLower(target.String()))
}

func (e *K8sActionExecutor) preflightRBACWithChecker(ctx context.Context, checker RBACChecker, req K8sActionRequest) error {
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
			allowed, err := checker.Check(ctx, ns, meta.apiGroup, meta.resource, verb)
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

func (e *K8sActionExecutor) prepareRolloutRestartWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget, now time.Time) (preparedK8sTarget, error) {
	snap := TargetRollbackSnapshot{
		Operation:  faberv1beta1.K8sActionOperationRolloutRestart,
		Target:     target,
		Reversible: true,
	}

	var prevAnnotations map[string]string
	switch target.Kind {
	case "Deployment":
		obj, err := cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		prevAnnotations = obj.Spec.Template.Annotations
	case "StatefulSet":
		obj, err := cs.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		prevAnnotations = obj.Spec.Template.Annotations
	case "DaemonSet":
		obj, err := cs.AppsV1().DaemonSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		prevAnnotations = obj.Spec.Template.Annotations
	default:
		return preparedK8sTarget{}, fmt.Errorf("action: rollout-restart unsupported for kind %q", target.Kind)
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
		return preparedK8sTarget{}, fmt.Errorf("action: marshal rollout-restart patch: %w", err)
	}

	return preparedK8sTarget{
		target:     target,
		snapshot:   snap,
		patchBytes: patchBytes,
	}, nil
}

func (e *K8sActionExecutor) prepareScaleWithClient(ctx context.Context, cs kubernetes.Interface, cfg *K8sActionPolicy, target K8sActionTarget, replicas int32) (preparedK8sTarget, error) {
	var prevReplicas int32 = 1
	switch target.Kind {
	case "Deployment":
		obj, err := cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		if obj.Spec.Replicas != nil {
			prevReplicas = *obj.Spec.Replicas
		}
	case "StatefulSet":
		obj, err := cs.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		if obj.Spec.Replicas != nil {
			prevReplicas = *obj.Spec.Replicas
		}
	default:
		return preparedK8sTarget{}, fmt.Errorf("action: scale unsupported for kind %q", target.Kind)
	}

	if cfg != nil && cfg.MaxReplicaDelta > 0 {
		delta := replicas - prevReplicas
		if delta < 0 {
			delta = -delta
		}
		if delta > cfg.MaxReplicaDelta {
			return preparedK8sTarget{}, fmt.Errorf("action: scale replica delta %d exceeds maxReplicaDelta %d", delta, cfg.MaxReplicaDelta)
		}
	}

	patchBytes, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"replicas": replicas,
		},
	})
	if err != nil {
		return preparedK8sTarget{}, fmt.Errorf("action: marshal scale patch: %w", err)
	}

	prevCopy := prevReplicas
	return preparedK8sTarget{
		target: target,
		snapshot: TargetRollbackSnapshot{
			Operation:        faberv1beta1.K8sActionOperationScale,
			Target:           target,
			Reversible:       true,
			PreviousReplicas: &prevCopy,
		},
		patchBytes: patchBytes,
	}, nil
}

func (e *K8sActionExecutor) prepareDeletePodWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget) (preparedK8sTarget, error) {
	if _, err := cs.CoreV1().Pods(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{}); err != nil {
		return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
	}
	return preparedK8sTarget{
		target: target,
		snapshot: TargetRollbackSnapshot{
			Operation:  faberv1beta1.K8sActionOperationDeletePod,
			Target:     target,
			Reversible: false,
		},
	}, nil
}

func (e *K8sActionExecutor) prepareCordonWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget) (preparedK8sTarget, error) {
	node, err := cs.CoreV1().Nodes().Get(ctx, target.Name, metav1.GetOptions{})
	if err != nil {
		return preparedK8sTarget{}, fmt.Errorf("action: get %s: %w", target.String(), err)
	}
	prev := node.Spec.Unschedulable
	patchBytes, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"unschedulable": true,
		},
	})
	if err != nil {
		return preparedK8sTarget{}, fmt.Errorf("action: marshal cordon patch: %w", err)
	}
	return preparedK8sTarget{
		target: target,
		snapshot: TargetRollbackSnapshot{
			Operation:             faberv1beta1.K8sActionOperationCordon,
			Target:                target,
			Reversible:            true,
			PreviousUnschedulable: &prev,
		},
		patchBytes: patchBytes,
	}, nil
}

func (e *K8sActionExecutor) prepareAnnotateWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget, annotations map[string]string) (preparedK8sTarget, error) {
	existing, err := e.getObjectAnnotationsWithClient(ctx, cs, target)
	if err != nil {
		return preparedK8sTarget{}, err
	}

	snap := TargetRollbackSnapshot{
		Operation:           faberv1beta1.K8sActionOperationAnnotate,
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
		return preparedK8sTarget{}, errors.New("action: annotate operation has no non-empty annotation keys")
	}

	patchBytes, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": patchAnn,
		},
	})
	if err != nil {
		return preparedK8sTarget{}, fmt.Errorf("action: marshal annotate patch: %w", err)
	}
	return preparedK8sTarget{
		target:     target,
		snapshot:   snap,
		patchBytes: patchBytes,
	}, nil
}

func (e *K8sActionExecutor) rollbackTargetWithClient(ctx context.Context, cs kubernetes.Interface, snap TargetRollbackSnapshot) error {
	switch snap.Operation {
	case faberv1beta1.K8sActionOperationScale:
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
		return e.patchWorkloadWithClient(ctx, cs, snap.Target, patchBytes, metav1.PatchOptions{})

	case faberv1beta1.K8sActionOperationCordon:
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
		if _, err := cs.CoreV1().Nodes().Patch(ctx, snap.Target.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("action: rollback cordon %s: %w", snap.Target.String(), err)
		}
		return nil

	case faberv1beta1.K8sActionOperationAnnotate:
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
		return e.patchAnyObjectWithClient(ctx, cs, snap.Target, patchBytes, metav1.PatchOptions{})

	case faberv1beta1.K8sActionOperationRolloutRestart:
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
		return e.patchWorkloadWithClient(ctx, cs, snap.Target, patchBytes, metav1.PatchOptions{})

	default:
		return nil
	}
}

func (e *K8sActionExecutor) patchWorkloadWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget, patchBytes []byte, opts metav1.PatchOptions) error {
	switch target.Kind {
	case "Deployment":
		if _, err := cs.AppsV1().Deployments(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "StatefulSet":
		if _, err := cs.AppsV1().StatefulSets(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "DaemonSet":
		if _, err := cs.AppsV1().DaemonSets(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	default:
		return fmt.Errorf("action: unsupported workload kind %q", target.Kind)
	}
}

func (e *K8sActionExecutor) getObjectAnnotationsWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget) (map[string]string, error) {
	switch target.Kind {
	case "Deployment":
		obj, err := cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "StatefulSet":
		obj, err := cs.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "DaemonSet":
		obj, err := cs.AppsV1().DaemonSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "Pod":
		obj, err := cs.CoreV1().Pods(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "Node":
		obj, err := cs.CoreV1().Nodes().Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "Service":
		obj, err := cs.CoreV1().Services(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	case "ConfigMap":
		obj, err := cs.CoreV1().ConfigMaps(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("action: get %s: %w", target.String(), err)
		}
		return obj.Annotations, nil
	default:
		return nil, fmt.Errorf("action: unsupported kind %q for annotate", target.Kind)
	}
}

func (e *K8sActionExecutor) patchAnyObjectWithClient(ctx context.Context, cs kubernetes.Interface, target K8sActionTarget, patchBytes []byte, opts metav1.PatchOptions) error {
	switch target.Kind {
	case "Deployment", "StatefulSet", "DaemonSet":
		return e.patchWorkloadWithClient(ctx, cs, target, patchBytes, opts)
	case "Pod":
		if _, err := cs.CoreV1().Pods(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "Node":
		if _, err := cs.CoreV1().Nodes().Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "Service":
		if _, err := cs.CoreV1().Services(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
			return fmt.Errorf("action: patch %s: %w", target.String(), err)
		}
		return nil
	case "ConfigMap":
		if _, err := cs.CoreV1().ConfigMaps(target.Namespace).Patch(ctx, target.Name, types.MergePatchType, patchBytes, opts); err != nil {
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

func validateOperationKind(op faberv1beta1.K8sActionOperation, canonicalKind string) error {
	switch op {
	case faberv1beta1.K8sActionOperationRolloutRestart:
		if canonicalKind != "Deployment" && canonicalKind != "StatefulSet" && canonicalKind != "DaemonSet" {
			return fmt.Errorf("operation %q requires Deployment, StatefulSet or DaemonSet, got %s", op, canonicalKind)
		}
	case faberv1beta1.K8sActionOperationScale:
		if canonicalKind != "Deployment" && canonicalKind != "StatefulSet" {
			return fmt.Errorf("operation %q requires Deployment or StatefulSet, got %s", op, canonicalKind)
		}
	case faberv1beta1.K8sActionOperationDeletePod:
		if canonicalKind != "Pod" {
			return fmt.Errorf("operation %q requires Pod, got %s", op, canonicalKind)
		}
	case faberv1beta1.K8sActionOperationCordon:
		if canonicalKind != "Node" {
			return fmt.Errorf("operation %q requires Node, got %s", op, canonicalKind)
		}
	case faberv1beta1.K8sActionOperationAnnotate:
		return nil
	default:
		return fmt.Errorf("unsupported operation %q", op)
	}
	return nil
}

func requiredVerbsForOperation(op faberv1beta1.K8sActionOperation) []string {
	switch op {
	case faberv1beta1.K8sActionOperationDeletePod:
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
