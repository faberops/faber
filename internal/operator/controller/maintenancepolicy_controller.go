package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/operator/trigger"
)

// MaintenancePolicyReconciler validates MaintenancePolicy CRs, synchronizes
// their cron, webhook, Kubernetes watch, log query, pod log, metric query and
// HTTP poll triggers and maintains status.activeRuns and status.ready.
type MaintenancePolicyReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	RESTMapper              meta.RESTMapper
	CEL                     *trigger.CELEvaluator
	Cron                    *trigger.CronScheduler
	Webhook                 *trigger.WebhookHandler
	K8sWatch                *trigger.K8sWatchManager
	LogQuery                *trigger.LogQueryManager
	PodLog                  *trigger.PodLogManager
	MetricQuery             *trigger.MetricQueryManager
	HTTPPoll                *trigger.HTTPPollManager
	RBACChecker             RBACChecker
	WatchNamespaces         []string
	AllowCrossNamespaceRefs bool
	Logger                  *slog.Logger
}

const (
	reasonCrossNamespaceRefDenied = "CrossNamespaceRefDenied"
	reasonNamespaceNotWatched     = "NamespaceNotWatched"
)

func (r *MaintenancePolicyReconciler) effectiveWatchNamespaces() []string {
	if watched := trigger.NormalizeWatchNamespaces(r.WatchNamespaces); len(watched) > 0 {
		return watched
	}
	if r.K8sWatch != nil {
		return r.K8sWatch.WatchNamespaces()
	}
	return nil
}

type crossNamespaceRefError struct {
	msg string
}

func (e *crossNamespaceRefError) Error() string {
	return e.msg
}

type targetClusterNotFoundError struct {
	msg string
}

func (e *targetClusterNotFoundError) Error() string {
	return e.msg
}

type targetClusterNotReadyError struct {
	msg string
}

func (e *targetClusterNotReadyError) Error() string {
	return e.msg
}

func validateTargetClusterRefs(
	ctx context.Context,
	reader client.Reader,
	policyNamespace string,
	allowCrossNamespace bool,
	refs []faberv1alpha1.ObjectRef,
) error {
	if len(refs) == 0 {
		return nil
	}
	if reader == nil {
		return errors.New("kubernetes client is required to validate targetClusterRefs")
	}
	for _, ref := range refs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		ns := strings.TrimSpace(ref.Namespace)
		if ns == "" {
			ns = policyNamespace
		}
		if ns != policyNamespace && !allowCrossNamespace {
			return &crossNamespaceRefError{
				msg: fmt.Sprintf("cross-namespace TargetCluster %s/%s denied for namespace %q", ns, name, policyNamespace),
			}
		}
		var tc faberv1alpha1.TargetCluster
		if err := reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &tc); err != nil {
			if apierrors.IsNotFound(err) {
				return &targetClusterNotFoundError{
					msg: fmt.Sprintf("referenced TargetCluster %s/%s not found", ns, name),
				}
			}
			return fmt.Errorf("load TargetCluster %s/%s: %w", ns, name, err)
		}
		if !tc.Status.Ready {
			return &targetClusterNotReadyError{
				msg: fmt.Sprintf("referenced TargetCluster %s/%s is not ready", ns, name),
			}
		}
	}
	return nil
}

func validateSandboxTemplateNamespace(
	policyNamespace string,
	allowCrossNamespace bool,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	toolProfiles ...*faberv1alpha1.ToolProfile,
) error {
	if allowCrossNamespace || policy == nil {
		return nil
	}
	if policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.TemplateRef != nil {
		if refNS := strings.TrimSpace(policy.Spec.Tools.Sandbox.TemplateRef.Namespace); refNS != "" && refNS != policyNamespace {
			return &crossNamespaceRefError{
				msg: fmt.Sprintf("cross-namespace tools.sandbox.templateRef namespace %q denied for namespace %q", refNS, policyNamespace),
			}
		}
	}
	if policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.Enabled {
		resolved := faberv1alpha1.EffectiveSandbox(policy, toolProfiles, repo)
		if resolved.TemplateRef != nil {
			if refNS := strings.TrimSpace(resolved.TemplateRef.Namespace); refNS != "" && refNS != policyNamespace {
				return &crossNamespaceRefError{
					msg: fmt.Sprintf("cross-namespace sandbox templateRef namespace %q denied for namespace %q", refNS, policyNamespace),
				}
			}
		}
	}
	return nil
}

func (r *MaintenancePolicyReconciler) removePolicyTriggers(namespace, name string) {
	if r.Cron != nil {
		r.Cron.RemovePolicy(namespace, name)
	}
	if r.Webhook != nil {
		r.Webhook.RemovePolicy(namespace, name)
	}
	if r.K8sWatch != nil {
		r.K8sWatch.RemovePolicy(namespace, name)
	}
	if r.LogQuery != nil {
		r.LogQuery.RemovePolicy(namespace, name)
	}
	if r.PodLog != nil {
		r.PodLog.RemovePolicy(namespace, name)
	}
	if r.MetricQuery != nil {
		r.MetricQuery.RemovePolicy(namespace, name)
	}
	if r.HTTPPoll != nil {
		r.HTTPPoll.RemovePolicy(namespace, name)
	}
}

// Reconcile validates one MaintenancePolicy, syncs triggers and updates status.
func (r *MaintenancePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var policy faberv1alpha1.MaintenancePolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			r.removePolicyTriggers(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	celEval := r.CEL
	if celEval == nil {
		var err error
		celEval, err = trigger.NewCELEvaluator()
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	effective, valErr := r.validatePolicy(ctx, &policy, celEval)
	if valErr == nil {
		syncTarget := &policy
		if effective != nil && effective.Policy != nil {
			syncTarget = effective.Policy
		}
		if r.Cron != nil {
			if err := r.Cron.SyncPolicy(syncTarget); err != nil {
				valErr = err
			}
		}
		if r.Webhook != nil && valErr == nil {
			r.Webhook.SyncPolicy(syncTarget)
		}
		if r.K8sWatch != nil && valErr == nil {
			if err := r.K8sWatch.SyncPolicy(syncTarget); err != nil {
				valErr = err
			}
		}
		if r.LogQuery != nil && valErr == nil {
			if err := r.LogQuery.SyncPolicyContext(ctx, syncTarget); err != nil {
				valErr = err
			}
		}
		if r.PodLog != nil && valErr == nil {
			if err := r.PodLog.SyncPolicyContext(ctx, syncTarget); err != nil {
				valErr = err
			}
		}
		if r.MetricQuery != nil && valErr == nil {
			if err := r.MetricQuery.SyncPolicyContext(ctx, syncTarget); err != nil {
				valErr = err
			}
		}
		if r.HTTPPoll != nil && valErr == nil {
			if err := r.HTTPPoll.SyncPolicyContext(ctx, syncTarget); err != nil {
				valErr = err
			}
		}
		if valErr != nil {
			r.removePolicyTriggers(policy.Namespace, policy.Name)
		}
	} else {
		r.removePolicyTriggers(policy.Namespace, policy.Name)
	}

	activeRuns, lastRunTime, err := r.summarizeRuns(ctx, policy.Namespace, policy.Name)
	if err != nil {
		return ctrl.Result{}, err
	}

	policy.Status.ObservedGeneration = policy.Generation
	policy.Status.ActiveRuns = activeRuns
	activePreset := strings.TrimSpace(string(policy.Spec.Preset))
	if activePreset == "" && effective != nil && effective.Template != nil {
		activePreset = strings.TrimSpace(string(effective.Template.Spec.Preset))
	}
	policy.Status.ActivePreset = activePreset
	if policy.Spec.TemplateRef != nil {
		policy.Status.ActiveTemplate = strings.TrimSpace(policy.Spec.TemplateRef.Name)
	} else {
		policy.Status.ActiveTemplate = ""
	}
	if lastRunTime != nil {
		policy.Status.LastRunTime = lastRunTime
	}
	if effective != nil {
		policy.Status.EffectiveModel = effective.Model.Primary
		policy.Status.EffectiveVerifier = effective.Model.Verifier
		policy.Status.ModelProfile = effective.Model.ProfileName
	} else {
		policy.Status.EffectiveModel = strings.TrimSpace(policy.Spec.Model.Primary)
		isTier1 := policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.Enabled
		if policy.Spec.Model.DisableVerifier || !isTier1 {
			policy.Status.EffectiveVerifier = ""
		} else {
			policy.Status.EffectiveVerifier = strings.TrimSpace(policy.Spec.Model.Verifier)
		}
		policy.Status.ModelProfile = ""
	}

	if valErr != nil {
		policy.Status.Ready = false
		reason := "ValidationFailed"
		var crossNSErr *crossNamespaceRefError
		var rbacErr *missingRBACError
		var ambigErr *ambiguousDefaultProfileError
		var nsNotWatchedErr *trigger.NamespaceNotWatchedError
		var tcNotFoundErr *targetClusterNotFoundError
		var tcNotReadyErr *targetClusterNotReadyError
		switch {
		case errors.As(valErr, &crossNSErr):
			reason = reasonCrossNamespaceRefDenied
		case errors.As(valErr, &ambigErr):
			reason = reasonAmbiguousDefaultProfile
		case errors.As(valErr, &nsNotWatchedErr):
			reason = reasonNamespaceNotWatched
		case errors.As(valErr, &tcNotFoundErr):
			reason = reasonTargetClusterNotFound
		case errors.As(valErr, &tcNotReadyErr):
			reason = reasonTargetClusterNotReady
		case errors.As(valErr, &rbacErr):
			reason = reasonMissingRBAC
		}
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: policy.Generation,
			Reason:             reason,
			Message:            valErr.Error(),
		})
	} else {
		policy.Status.Ready = true
		reason := "Reconciled"
		msg := "MaintenancePolicy validated and triggers synced"
		if policy.Spec.Suspended {
			reason = "Suspended"
			msg = "MaintenancePolicy is suspended"
		}
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: policy.Generation,
			Reason:             reason,
			Message:            msg,
		})
	}

	if err := r.Status().Update(ctx, &policy); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "MaintenancePolicy", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update MaintenancePolicy status: %w", err)
	}
	return ctrl.Result{}, nil
}

func hasOpenPRRoute(routes []faberv1alpha1.RouteRule) bool {
	for _, rt := range routes {
		if rt.Action == faberv1alpha1.RouteActionOpenPR {
			return true
		}
	}
	return false
}

func (r *MaintenancePolicyReconciler) validatePolicy(ctx context.Context, rawPolicy *faberv1alpha1.MaintenancePolicy, celEval *trigger.CELEvaluator) (*EffectivePolicyConfig, error) {
	var repo *faberv1alpha1.GitOpsRepository
	if repoName := strings.TrimSpace(rawPolicy.Spec.RepositoryRef.Name); repoName != "" {
		var loaded faberv1alpha1.GitOpsRepository
		if err := r.Get(ctx, types.NamespacedName{Namespace: rawPolicy.Namespace, Name: repoName}, &loaded); err != nil {
			return nil, fmt.Errorf("referenced GitOpsRepository %s/%s: %w", rawPolicy.Namespace, repoName, err)
		}
		repo = &loaded
	}

	effective, err := ResolveEffectivePolicyConfig(ctx, r.Client, repo, rawPolicy)
	if err != nil {
		return nil, err
	}
	policy := effective.Policy
	if strings.TrimSpace(policy.Spec.SystemPrompt) == "" {
		return effective, errors.New("at least one of systemPrompt, preset, or templateRef must be configured")
	}

	if repo == nil {
		sandboxEnabled := policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.Enabled
		if sandboxEnabled || hasOpenPRRoute(effective.Routes) {
			return effective, errors.New("repositoryRef.name is required when sandbox execution or OpenPR routes are enabled")
		}
	}

	if err := validateHTTPURL(effective.Model.Endpoint.BaseURL); err != nil {
		return effective, fmt.Errorf("model endpoint baseUrl: %w", err)
	}
	if err := validateModelProtocol(effective.Model.Endpoint.Protocol); err != nil {
		return effective, fmt.Errorf("model endpoint protocol: %w", err)
	}
	if err := checkSecretKey(ctx, r.Client, policy.Namespace, effective.Model.Endpoint.APIKeySecretRef); err != nil {
		return effective, fmt.Errorf("model apiKeySecretRef: %w", err)
	}

	if err := validateMCPServers(ctx, r.Client, policy.Namespace, effective.Tools.MCP); err != nil {
		return effective, fmt.Errorf("tools: %w", err)
	}

	if _, err := governor.ConfigFromLimits(limitsSpecFromRunLimits(effective.Limits)); err != nil {
		return effective, err
	}

	if policy.Spec.InputSchema != nil && len(policy.Spec.InputSchema.Raw) > 0 {
		if _, err := schema.Compile(policy.Spec.InputSchema.Raw); err != nil {
			return effective, fmt.Errorf("inputSchema: %w", err)
		}
	}
	if len(effective.OutputSchema) > 0 {
		if _, err := schema.Compile(effective.OutputSchema); err != nil {
			return effective, fmt.Errorf("outputSchema: %w", err)
		}
	}

	if err := celEval.ValidateDedupeKey(policy.Spec.Policy.DedupeKey); err != nil {
		return effective, fmt.Errorf("policy.dedupeKey: %w", err)
	}
	if policy.Spec.Policy.MaxQueuedRuns < 0 {
		return effective, fmt.Errorf("policy.maxQueuedRuns must be non-negative")
	}
	if policy.Spec.Policy.MaxConsecutiveFailures < 0 {
		return effective, fmt.Errorf("policy.maxConsecutiveFailures must be non-negative")
	}
	if policy.Spec.Policy.CircuitOpenCooldown != nil && policy.Spec.Policy.CircuitOpenCooldown.Duration < 0 {
		return effective, fmt.Errorf("policy.circuitOpenCooldown must be non-negative")
	}
	if policy.Spec.Tools.Sandbox != nil {
		if err := validateSandboxTemplateNamespace(policy.Namespace, r.AllowCrossNamespaceRefs, repo, policy, effective.ToolProfiles...); err != nil {
			return effective, err
		}
		for i, profile := range policy.Spec.Tools.Sandbox.ValidationProfiles {
			if !profile.IsValid() {
				return effective, fmt.Errorf("tools.sandbox.validationProfiles[%d] %q is unsupported", i, profile)
			}
		}
	}

	for i, trig := range policy.Spec.Triggers {
		if trig.Cron != nil {
			if _, err := trigger.ParseCronSchedule(trig.Cron.Schedule, trig.Cron.TimeZone); err != nil {
				return effective, fmt.Errorf("triggers[%d].cron: %w", i, err)
			}
		}
		if trig.Webhook != nil {
			if strings.TrimSpace(trig.Webhook.Path) == "" {
				return effective, fmt.Errorf("triggers[%d].webhook.path is required", i)
			}
			if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
				return effective, fmt.Errorf("triggers[%d].webhook.match: %w", i, err)
			}
			if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
				return effective, fmt.Errorf("triggers[%d].webhook.input: %w", i, err)
			}
			if trig.Webhook.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, policy.Namespace, *trig.Webhook.AuthSecretRef); err != nil {
					return effective, fmt.Errorf("triggers[%d].webhook.authSecretRef: %w", i, err)
				}
			}
		}
		if trig.Kubernetes != nil {
			mapper := r.RESTMapper
			if mapper == nil && r.K8sWatch != nil {
				mapper = r.K8sWatch.RESTMapper()
			}
			if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, mapper, celEval); err != nil {
				return effective, fmt.Errorf("triggers[%d].kubernetes: %w", i, err)
			}
			trigName := strings.TrimSpace(trig.Name)
			if trigName == "" {
				trigName = fmt.Sprintf("kubernetes-%d", i)
			}
			if err := trigger.ValidateTriggerWatchNamespaces(trigName, trig.Kubernetes.Namespaces, r.effectiveWatchNamespaces()); err != nil {
				return effective, fmt.Errorf("triggers[%d].kubernetes: %w", i, err)
			}
		}
		if trig.LogQuery != nil {
			if err := validateHTTPURL(trig.LogQuery.URL); err != nil {
				return effective, fmt.Errorf("triggers[%d].logQuery.url: %w", i, err)
			}
			if _, err := trigger.BuildLogQuery(trig.LogQuery.Backend, trig.LogQuery.Query, trig.LogQuery.SignaturePack); err != nil {
				return effective, fmt.Errorf("triggers[%d].logQuery: %w", i, err)
			}
			if trig.LogQuery.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, policy.Namespace, *trig.LogQuery.AuthSecretRef); err != nil {
					return effective, fmt.Errorf("triggers[%d].logQuery.authSecretRef: %w", i, err)
				}
			}
		}
		if trig.PodLog != nil {
			trigName := strings.TrimSpace(trig.Name)
			if trigName == "" {
				trigName = fmt.Sprintf("podlog-%d", i)
			}
			if err := trigger.ValidateTriggerWatchNamespaces(trigName, trig.PodLog.Namespaces, r.effectiveWatchNamespaces()); err != nil {
				return effective, fmt.Errorf("triggers[%d].podLog: %w", i, err)
			}
			if _, err := trigger.CompileSignaturePatterns(trig.PodLog.SignaturePack, trig.PodLog.Patterns); err != nil {
				return effective, fmt.Errorf("triggers[%d].podLog: %w", i, err)
			}
			if trig.PodLog.LabelSelector != nil {
				if _, err := metav1.LabelSelectorAsSelector(trig.PodLog.LabelSelector); err != nil {
					return effective, fmt.Errorf("triggers[%d].podLog.labelSelector: %w", i, err)
				}
			}
		}
		if trig.MetricQuery != nil {
			if err := validateHTTPURL(trig.MetricQuery.URL); err != nil {
				return effective, fmt.Errorf("triggers[%d].metricQuery.url: %w", i, err)
			}
			if strings.TrimSpace(trig.MetricQuery.Query) == "" {
				return effective, fmt.Errorf("triggers[%d].metricQuery.query is required", i)
			}
			if err := celEval.ValidateMetricCondition(trig.MetricQuery.Condition); err != nil {
				return effective, fmt.Errorf("triggers[%d].metricQuery.condition: %w", i, err)
			}
			if trig.MetricQuery.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, policy.Namespace, *trig.MetricQuery.AuthSecretRef); err != nil {
					return effective, fmt.Errorf("triggers[%d].metricQuery.authSecretRef: %w", i, err)
				}
			}
		}
		if trig.HTTPPoll != nil {
			if err := validateHTTPURL(trig.HTTPPoll.URL); err != nil {
				return effective, fmt.Errorf("triggers[%d].httpPoll.url: %w", i, err)
			}
			if err := celEval.ValidateHTTPFilter(trig.HTTPPoll.Filter); err != nil {
				return effective, fmt.Errorf("triggers[%d].httpPoll.filter: %w", i, err)
			}
			if trig.HTTPPoll.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, policy.Namespace, *trig.HTTPPoll.AuthSecretRef); err != nil {
					return effective, fmt.Errorf("triggers[%d].httpPoll.authSecretRef: %w", i, err)
				}
			}
		}
	}

	for i, route := range effective.Routes {
		if err := celEval.ValidateRouteWhen(route.When); err != nil {
			return effective, fmt.Errorf("routes[%d].when: %w", i, err)
		}
		if route.MaxDepth > MaxTriggerPolicyDepth {
			return effective, fmt.Errorf("routes[%d].maxDepth %d exceeds maximum allowed depth %d", i, route.MaxDepth, MaxTriggerPolicyDepth)
		}
		if route.ActionProfileRef != nil || route.TrustMode != "" {
			if _, _, err := resolvePolicyActionProfiles(ctx, r.Client, effective.Template, policy, &route); err != nil {
				return effective, fmt.Errorf("routes[%d]: %w", i, err)
			}
		}
	}

	if err := validateNotificationTargets(ctx, r.Client, rawPolicy.Namespace, rawPolicy.Spec.Notifications, "notifications"); err != nil {
		return effective, err
	}
	if err := validateNotificationTargets(ctx, r.Client, policy.Namespace, effective.Notifications.Targets, "notifications"); err != nil {
		return effective, err
	}

	allTargetClusterRefs := collectTargetClusterRefs(policy.Namespace, effective.TargetClusterRefs, effective.Tools.Kubernetes)
	if err := validateTargetClusterRefs(ctx, r.Client, policy.Namespace, r.AllowCrossNamespaceRefs, allTargetClusterRefs); err != nil {
		return effective, err
	}

	if err := checkEffectiveK8sRBAC(ctx, r.RBACChecker, effective.Tools.Kubernetes, r.effectiveWatchNamespaces()); err != nil {
		return effective, err
	}

	return effective, nil
}

func (r *MaintenancePolicyReconciler) summarizeRuns(ctx context.Context, namespace, policyName string) (int32, *metav1.Time, error) {
	var list faberv1alpha1.RemediationRunList
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return 0, nil, fmt.Errorf("controller: list runs for policy %s: %w", policyName, err)
	}
	var (
		active int32
		latest *metav1.Time
	)
	for i := range list.Items {
		run := &list.Items[i]
		if run.Spec.PolicyRef.Name != policyName {
			continue
		}
		if run.Status.Phase == faberv1alpha1.RunPhaseRunning || run.Status.Phase == faberv1alpha1.RunPhaseVerifying {
			active++
		}
		if run.Status.StartedAt != nil {
			if latest == nil || run.Status.StartedAt.After(latest.Time) {
				cp := run.Status.StartedAt.DeepCopy()
				latest = cp
			}
		}
	}
	return active, latest, nil
}

// SetupWithManager registers MaintenancePolicyReconciler with the controller manager.
func (r *MaintenancePolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.MaintenancePolicy{}).
		Watches(&faberv1alpha1.ModelProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForModelProfile)).
		Watches(&faberv1alpha1.ToolProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForToolProfile)).
		Watches(&faberv1alpha1.NotificationProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForNotificationProfile)).
		Watches(&faberv1alpha1.ActionProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForActionProfile)).
		Watches(&faberv1alpha1.PolicyTemplate{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForPolicyTemplate)).
		Watches(&faberv1alpha1.GitOpsRepository{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForRepository)).
		Watches(&faberv1alpha1.TargetCluster{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForTargetCluster)).
		Complete(r)
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForTargetCluster(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.enqueueAllPoliciesInNamespace(ctx, obj.GetNamespace())
}

func (r *MaintenancePolicyReconciler) enqueueAllPoliciesInNamespace(ctx context.Context, ns string) []reconcile.Request {
	var policies faberv1alpha1.MaintenancePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(ns)); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(policies.Items))
	for i := range policies.Items {
		pol := &policies.Items[i]
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pol.Namespace, Name: pol.Name}})
	}
	return reqs
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForModelProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.enqueueAllPoliciesInNamespace(ctx, obj.GetNamespace())
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForToolProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.enqueueAllPoliciesInNamespace(ctx, obj.GetNamespace())
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForNotificationProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.enqueueAllPoliciesInNamespace(ctx, obj.GetNamespace())
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForActionProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.enqueueAllPoliciesInNamespace(ctx, obj.GetNamespace())
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForPolicyTemplate(ctx context.Context, obj client.Object) []reconcile.Request {
	tmplName := obj.GetName()
	var policies faberv1alpha1.MaintenancePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range policies.Items {
		pol := &policies.Items[i]
		if pol.Spec.TemplateRef != nil && strings.TrimSpace(pol.Spec.TemplateRef.Name) == tmplName {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pol.Namespace, Name: pol.Name}})
		}
	}
	return reqs
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForRepository(ctx context.Context, obj client.Object) []reconcile.Request {
	repoName := obj.GetName()
	var policies faberv1alpha1.MaintenancePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range policies.Items {
		pol := &policies.Items[i]
		if strings.TrimSpace(pol.Spec.RepositoryRef.Name) == repoName {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pol.Namespace, Name: pol.Name}})
		}
	}
	return reqs
}
