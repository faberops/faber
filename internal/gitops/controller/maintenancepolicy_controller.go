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
	"github.com/faberops/faber/internal/gitops/trigger"
)

// MaintenancePolicyReconciler validates MaintenancePolicy CRs, synchronizes
// their cron, webhook and Kubernetes watch triggers and maintains status.activeRuns and status.ready.
type MaintenancePolicyReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	RESTMapper              meta.RESTMapper
	CEL                     *trigger.CELEvaluator
	Cron                    *trigger.CronScheduler
	Webhook                 *trigger.WebhookHandler
	K8sWatch                *trigger.K8sWatchManager
	RBACChecker             RBACChecker
	AllowCrossNamespaceRefs bool
	Logger                  *slog.Logger
}

const reasonCrossNamespaceRefDenied = "CrossNamespaceRefDenied"

type crossNamespaceRefError struct {
	msg string
}

func (e *crossNamespaceRefError) Error() string {
	return e.msg
}

func validateSandboxTemplateNamespace(
	policyNamespace string,
	allowCrossNamespace bool,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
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
		hasPolicyTemplate := policy.Spec.Tools.Sandbox.TemplateRef != nil && strings.TrimSpace(policy.Spec.Tools.Sandbox.TemplateRef.Name) != ""
		if !hasPolicyTemplate && repo != nil && repo.Spec.Validation != nil && repo.Spec.Validation.SandboxTemplateRef != nil {
			if refNS := strings.TrimSpace(repo.Spec.Validation.SandboxTemplateRef.Namespace); refNS != "" && refNS != policyNamespace {
				return &crossNamespaceRefError{
					msg: fmt.Sprintf("cross-namespace validation.sandboxTemplateRef namespace %q denied for namespace %q", refNS, policyNamespace),
				}
			}
		}
	}
	return nil
}

// Reconcile validates one MaintenancePolicy, syncs triggers and updates status.
func (r *MaintenancePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var policy faberv1alpha1.MaintenancePolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			if r.Cron != nil {
				r.Cron.RemovePolicy(req.Namespace, req.Name)
			}
			if r.Webhook != nil {
				r.Webhook.RemovePolicy(req.Namespace, req.Name)
			}
			if r.K8sWatch != nil {
				r.K8sWatch.RemovePolicy(req.Namespace, req.Name)
			}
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
	} else {
		if r.Cron != nil {
			r.Cron.RemovePolicy(policy.Namespace, policy.Name)
		}
		if r.Webhook != nil {
			r.Webhook.RemovePolicy(policy.Namespace, policy.Name)
		}
		if r.K8sWatch != nil {
			r.K8sWatch.RemovePolicy(policy.Namespace, policy.Name)
		}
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
		switch {
		case errors.As(valErr, &crossNSErr):
			reason = reasonCrossNamespaceRefDenied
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
		if err := validateSandboxTemplateNamespace(policy.Namespace, r.AllowCrossNamespaceRefs, repo, policy); err != nil {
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
		}
	}

	for i, route := range effective.Routes {
		if err := celEval.ValidateRouteWhen(route.When); err != nil {
			return effective, fmt.Errorf("routes[%d].when: %w", i, err)
		}
		if route.MaxDepth > MaxTriggerPolicyDepth {
			return effective, fmt.Errorf("routes[%d].maxDepth %d exceeds maximum allowed depth %d", i, route.MaxDepth, MaxTriggerPolicyDepth)
		}
	}

	if err := validateNotificationTargets(ctx, r.Client, rawPolicy.Namespace, rawPolicy.Spec.Notifications, "notifications"); err != nil {
		return effective, err
	}
	if err := validateNotificationTargets(ctx, r.Client, policy.Namespace, effective.Notifications.Targets, "notifications"); err != nil {
		return effective, err
	}

	if err := checkEffectiveK8sRBAC(ctx, r.RBACChecker, effective.Tools.Kubernetes); err != nil {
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
		Watches(&faberv1alpha1.PolicyTemplate{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForPolicyTemplate)).
		Watches(&faberv1alpha1.GitOpsRepository{}, handler.EnqueueRequestsFromMapFunc(r.enqueuePoliciesForRepository)).
		Complete(r)
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForModelProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	mpName := obj.GetName()
	ns := obj.GetNamespace()

	var repos faberv1alpha1.GitOpsRepositoryList
	if err := r.List(ctx, &repos, client.InNamespace(ns)); err != nil {
		return nil
	}
	matchingRepos := make(map[string]struct{})
	for i := range repos.Items {
		repo := &repos.Items[i]
		if repo.Spec.DefaultModelProfileRef != nil && strings.TrimSpace(repo.Spec.DefaultModelProfileRef.Name) == mpName {
			matchingRepos[repo.Name] = struct{}{}
		}
	}

	matchingTemplates := make(map[string]struct{})
	var templates faberv1alpha1.PolicyTemplateList
	if err := r.List(ctx, &templates, client.InNamespace(ns)); err == nil {
		for i := range templates.Items {
			tmpl := &templates.Items[i]
			if tmpl.Spec.Model.ProfileRef != nil && strings.TrimSpace(tmpl.Spec.Model.ProfileRef.Name) == mpName {
				matchingTemplates[tmpl.Name] = struct{}{}
			}
		}
	}

	var policies faberv1alpha1.MaintenancePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(ns)); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range policies.Items {
		pol := &policies.Items[i]
		directMatch := pol.Spec.Model.ProfileRef != nil && strings.TrimSpace(pol.Spec.Model.ProfileRef.Name) == mpName
		_, repoMatch := matchingRepos[strings.TrimSpace(pol.Spec.RepositoryRef.Name)]
		tmplMatch := false
		if pol.Spec.TemplateRef != nil {
			_, tmplMatch = matchingTemplates[strings.TrimSpace(pol.Spec.TemplateRef.Name)]
		}
		if directMatch || repoMatch || tmplMatch {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pol.Namespace, Name: pol.Name}})
		}
	}
	return reqs
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForToolProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	tpName := obj.GetName()
	ns := obj.GetNamespace()

	var repos faberv1alpha1.GitOpsRepositoryList
	if err := r.List(ctx, &repos, client.InNamespace(ns)); err != nil {
		return nil
	}
	matchingRepos := make(map[string]struct{})
	for i := range repos.Items {
		repo := &repos.Items[i]
		for _, ref := range repo.Spec.DefaultToolProfileRefs {
			if strings.TrimSpace(ref.Name) == tpName {
				matchingRepos[repo.Name] = struct{}{}
				break
			}
		}
	}

	matchingTemplates := make(map[string]struct{})
	var templates faberv1alpha1.PolicyTemplateList
	if err := r.List(ctx, &templates, client.InNamespace(ns)); err == nil {
		for i := range templates.Items {
			tmpl := &templates.Items[i]
			for _, ref := range tmpl.Spec.Tools.ProfileRefs {
				if strings.TrimSpace(ref.Name) == tpName {
					matchingTemplates[tmpl.Name] = struct{}{}
					break
				}
			}
		}
	}

	var policies faberv1alpha1.MaintenancePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(ns)); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range policies.Items {
		pol := &policies.Items[i]
		directMatch := false
		for _, ref := range pol.Spec.Tools.ProfileRefs {
			if strings.TrimSpace(ref.Name) == tpName {
				directMatch = true
				break
			}
		}
		_, repoMatch := matchingRepos[strings.TrimSpace(pol.Spec.RepositoryRef.Name)]
		tmplMatch := false
		if pol.Spec.TemplateRef != nil {
			_, tmplMatch = matchingTemplates[strings.TrimSpace(pol.Spec.TemplateRef.Name)]
		}
		if directMatch || repoMatch || tmplMatch {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pol.Namespace, Name: pol.Name}})
		}
	}
	return reqs
}

func (r *MaintenancePolicyReconciler) enqueuePoliciesForNotificationProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	npName := obj.GetName()
	ns := obj.GetNamespace()

	var repos faberv1alpha1.GitOpsRepositoryList
	if err := r.List(ctx, &repos, client.InNamespace(ns)); err != nil {
		return nil
	}
	matchingRepos := make(map[string]struct{})
	for i := range repos.Items {
		repo := &repos.Items[i]
		for _, ref := range repo.Spec.DefaultNotificationProfileRefs {
			if strings.TrimSpace(ref.Name) == npName {
				matchingRepos[repo.Name] = struct{}{}
				break
			}
		}
	}

	matchingTemplates := make(map[string]struct{})
	var templates faberv1alpha1.PolicyTemplateList
	if err := r.List(ctx, &templates, client.InNamespace(ns)); err == nil {
		for i := range templates.Items {
			tmpl := &templates.Items[i]
			for _, ref := range tmpl.Spec.NotificationProfileRefs {
				if strings.TrimSpace(ref.Name) == npName {
					matchingTemplates[tmpl.Name] = struct{}{}
					break
				}
			}
		}
	}

	var policies faberv1alpha1.MaintenancePolicyList
	if err := r.List(ctx, &policies, client.InNamespace(ns)); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range policies.Items {
		pol := &policies.Items[i]
		directMatch := false
		for _, ref := range pol.Spec.NotificationProfileRefs {
			if strings.TrimSpace(ref.Name) == npName {
				directMatch = true
				break
			}
		}
		_, repoMatch := matchingRepos[strings.TrimSpace(pol.Spec.RepositoryRef.Name)]
		tmplMatch := false
		if pol.Spec.TemplateRef != nil {
			_, tmplMatch = matchingTemplates[strings.TrimSpace(pol.Spec.TemplateRef.Name)]
		}
		if directMatch || repoMatch || tmplMatch {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pol.Namespace, Name: pol.Name}})
		}
	}
	return reqs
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
