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
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/operator/trigger"
)

// PolicyTemplateReconciler validates PolicyTemplate CRs, including optional
// compiled-in preset expansion, trigger/route CEL compilation, JSON Schema
// syntax, K8s tool scopes, notification targets, diffPolicy and profile refs.
type PolicyTemplateReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	RESTMapper              meta.RESTMapper
	CEL                     *trigger.CELEvaluator
	AllowCrossNamespaceRefs bool
	Logger                  *slog.Logger
}

// Reconcile validates one PolicyTemplate and updates its Ready status condition.
func (r *PolicyTemplateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tmpl faberv1alpha1.PolicyTemplate
	if err := r.Get(ctx, req.NamespacedName, &tmpl); err != nil {
		if apierrors.IsNotFound(err) {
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

	valErr := r.validatePolicyTemplate(ctx, &tmpl, celEval)
	tmpl.Status.ObservedGeneration = tmpl.Generation
	if valErr != nil {
		tmpl.Status.Ready = false
		reason := "ValidationFailed"
		var crossNSErr *crossNamespaceRefError
		if errors.As(valErr, &crossNSErr) {
			reason = reasonCrossNamespaceRefDenied
		}
		meta.SetStatusCondition(&tmpl.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: tmpl.Generation,
			Reason:             reason,
			Message:            valErr.Error(),
		})
	} else {
		tmpl.Status.Ready = true
		meta.SetStatusCondition(&tmpl.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: tmpl.Generation,
			Reason:             "Reconciled",
			Message:            "PolicyTemplate validated",
		})
	}

	if err := r.Status().Update(ctx, &tmpl); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "PolicyTemplate", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update PolicyTemplate status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *PolicyTemplateReconciler) validatePolicyTemplate(
	ctx context.Context,
	rawTmpl *faberv1alpha1.PolicyTemplate,
	celEval *trigger.CELEvaluator,
) error {
	tmpl, err := presets.ExpandTemplate(rawTmpl)
	if err != nil {
		return err
	}
	if strings.TrimSpace(tmpl.Spec.SystemPrompt) == "" {
		return errors.New("either systemPrompt or preset must be configured")
	}

	if tmpl.Spec.Model.ProfileRef != nil {
		mpName := strings.TrimSpace(tmpl.Spec.Model.ProfileRef.Name)
		if mpName == "" {
			return errors.New("model.profileRef.name is required")
		}
		var mp faberv1alpha1.ModelProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: tmpl.Namespace, Name: mpName}, &mp); err != nil {
			return fmt.Errorf("model.profileRef %s/%s: %w", tmpl.Namespace, mpName, err)
		}
	}
	if tmpl.Spec.Model.EndpointRef != nil {
		if err := validateHTTPURL(tmpl.Spec.Model.EndpointRef.BaseURL); err != nil {
			return fmt.Errorf("model.endpointRef.baseUrl: %w", err)
		}
		if err := validateModelProtocol(tmpl.Spec.Model.EndpointRef.Protocol); err != nil {
			return fmt.Errorf("model.endpointRef.protocol: %w", err)
		}
		if err := checkSecretKey(ctx, r.Client, tmpl.Namespace, tmpl.Spec.Model.EndpointRef.APIKeySecretRef); err != nil {
			return fmt.Errorf("model.endpointRef.apiKeySecretRef: %w", err)
		}
	}
	if tmpl.Spec.Model.MaxOutputTokens != 0 && tmpl.Spec.Model.MaxOutputTokens < 256 {
		return fmt.Errorf("model.maxOutputTokens %d must be >= 256", tmpl.Spec.Model.MaxOutputTokens)
	}

	if _, err := governor.ConfigFromLimits(limitsSpecFromRunLimits(tmpl.Spec.Limits)); err != nil {
		return err
	}

	if tmpl.Spec.InputSchema != nil && len(tmpl.Spec.InputSchema.Raw) > 0 {
		if _, err := schema.Compile(tmpl.Spec.InputSchema.Raw); err != nil {
			return fmt.Errorf("inputSchema: %w", err)
		}
	}
	if tmpl.Spec.OutputSchema != nil && len(tmpl.Spec.OutputSchema.Raw) > 0 {
		if _, err := schema.Compile(tmpl.Spec.OutputSchema.Raw); err != nil {
			return fmt.Errorf("outputSchema: %w", err)
		}
	}

	if err := celEval.ValidateDedupeKey(tmpl.Spec.Policy.DedupeKey); err != nil {
		return fmt.Errorf("policy.dedupeKey: %w", err)
	}
	if tmpl.Spec.Policy.MaxQueuedRuns < 0 {
		return errors.New("policy.maxQueuedRuns must be non-negative")
	}
	if tmpl.Spec.Policy.MaxConsecutiveFailures < 0 {
		return errors.New("policy.maxConsecutiveFailures must be non-negative")
	}
	if tmpl.Spec.Policy.CircuitOpenCooldown != nil && tmpl.Spec.Policy.CircuitOpenCooldown.Duration < 0 {
		return errors.New("policy.circuitOpenCooldown must be non-negative")
	}
	if tmpl.Spec.Policy.SettleWindow != nil && tmpl.Spec.Policy.SettleWindow.Duration < 0 {
		return errors.New("policy.settleWindow must be non-negative")
	}
	if tmpl.Spec.Policy.Cooldown != nil && tmpl.Spec.Policy.Cooldown.Duration < 0 {
		return errors.New("policy.cooldown must be non-negative")
	}
	if tmpl.Spec.Policy.ApprovalTimeout != nil && tmpl.Spec.Policy.ApprovalTimeout.Duration < 0 {
		return errors.New("policy.approvalTimeout must be non-negative")
	}

	for i, tpRef := range tmpl.Spec.Tools.ProfileRefs {
		tpName := strings.TrimSpace(tpRef.Name)
		if tpName == "" {
			return fmt.Errorf("tools.profileRefs[%d].name is required", i)
		}
		var tp faberv1alpha1.ToolProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: tmpl.Namespace, Name: tpName}, &tp); err != nil {
			return fmt.Errorf("tools.profileRefs[%d] %s/%s: %w", i, tmpl.Namespace, tpName, err)
		}
	}
	if err := validateMCPServers(ctx, r.Client, tmpl.Namespace, tmpl.Spec.Tools.MCP); err != nil {
		return fmt.Errorf("tools: %w", err)
	}
	if err := faberv1alpha1.ValidateK8sToolScopes(tmpl.Spec.Tools.Kubernetes); err != nil {
		return fmt.Errorf("tools: %w", err)
	}
	if tmpl.Spec.Tools.Sandbox != nil {
		if !r.AllowCrossNamespaceRefs && tmpl.Spec.Tools.Sandbox.TemplateRef != nil {
			if refNS := strings.TrimSpace(tmpl.Spec.Tools.Sandbox.TemplateRef.Namespace); refNS != "" && refNS != tmpl.Namespace {
				return &crossNamespaceRefError{
					msg: fmt.Sprintf("cross-namespace tools.sandbox.templateRef namespace %q denied for namespace %q", refNS, tmpl.Namespace),
				}
			}
		}
		for i, profile := range tmpl.Spec.Tools.Sandbox.ValidationProfiles {
			if !profile.IsValid() {
				return fmt.Errorf("tools.sandbox.validationProfiles[%d] %q is unsupported", i, profile)
			}
		}
	}

	if dp := tmpl.Spec.DiffPolicy; dp != nil {
		if dp.MaxChangedFiles != nil {
			if *dp.MaxChangedFiles < 1 || *dp.MaxChangedFiles > 1000 {
				return fmt.Errorf("diffPolicy.maxChangedFiles %d must be between 1 and 1000", *dp.MaxChangedFiles)
			}
		}
		if dp.MaxChangedLines != nil {
			if *dp.MaxChangedLines < 1 || *dp.MaxChangedLines > 50000 {
				return fmt.Errorf("diffPolicy.maxChangedLines %d must be between 1 and 50000", *dp.MaxChangedLines)
			}
		}
	}

	for i, trig := range tmpl.Spec.Triggers {
		if trig.Cron != nil {
			if _, err := trigger.ParseCronSchedule(trig.Cron.Schedule, trig.Cron.TimeZone); err != nil {
				return fmt.Errorf("triggers[%d].cron: %w", i, err)
			}
		}
		if trig.Webhook != nil {
			if strings.TrimSpace(trig.Webhook.Path) == "" {
				return fmt.Errorf("triggers[%d].webhook.path is required", i)
			}
			if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
				return fmt.Errorf("triggers[%d].webhook.match: %w", i, err)
			}
			if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
				return fmt.Errorf("triggers[%d].webhook.input: %w", i, err)
			}
			if trig.Webhook.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, tmpl.Namespace, *trig.Webhook.AuthSecretRef); err != nil {
					return fmt.Errorf("triggers[%d].webhook.authSecretRef: %w", i, err)
				}
			}
		}
		if trig.Kubernetes != nil {
			if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, r.RESTMapper, celEval); err != nil {
				return fmt.Errorf("triggers[%d].kubernetes: %w", i, err)
			}
		}
	}

	for i, route := range tmpl.Spec.Routes {
		if err := celEval.ValidateRouteWhen(route.When); err != nil {
			return fmt.Errorf("routes[%d].when: %w", i, err)
		}
		if route.MaxDepth > MaxTriggerPolicyDepth {
			return fmt.Errorf("routes[%d].maxDepth %d exceeds maximum allowed depth %d", i, route.MaxDepth, MaxTriggerPolicyDepth)
		}
	}

	if _, err := loadNotificationProfiles(ctx, r.Client, tmpl.Namespace, tmpl.Spec.NotificationProfileRefs, "notificationProfileRefs"); err != nil {
		return err
	}
	if err := validateNotificationTargets(ctx, r.Client, tmpl.Namespace, tmpl.Spec.Notifications, "notifications"); err != nil {
		return err
	}

	return nil
}

// SetupWithManager registers PolicyTemplateReconciler with the controller manager.
func (r *PolicyTemplateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.PolicyTemplate{}).
		Watches(&faberv1alpha1.ModelProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueueTemplatesForModelProfile)).
		Watches(&faberv1alpha1.ToolProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueueTemplatesForToolProfile)).
		Watches(&faberv1alpha1.NotificationProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueueTemplatesForNotificationProfile)).
		Complete(r)
}

func (r *PolicyTemplateReconciler) enqueueTemplatesForModelProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	mpName := obj.GetName()
	var list faberv1alpha1.PolicyTemplateList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		tmpl := &list.Items[i]
		if tmpl.Spec.Model.ProfileRef != nil && strings.TrimSpace(tmpl.Spec.Model.ProfileRef.Name) == mpName {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}})
		}
	}
	return reqs
}

func (r *PolicyTemplateReconciler) enqueueTemplatesForToolProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	tpName := obj.GetName()
	var list faberv1alpha1.PolicyTemplateList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		tmpl := &list.Items[i]
		for _, ref := range tmpl.Spec.Tools.ProfileRefs {
			if strings.TrimSpace(ref.Name) == tpName {
				reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}})
				break
			}
		}
	}
	return reqs
}

func (r *PolicyTemplateReconciler) enqueueTemplatesForNotificationProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	npName := obj.GetName()
	var list faberv1alpha1.PolicyTemplateList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		tmpl := &list.Items[i]
		for _, ref := range tmpl.Spec.NotificationProfileRefs {
			if strings.TrimSpace(ref.Name) == npName {
				reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}})
				break
			}
		}
	}
	return reqs
}
