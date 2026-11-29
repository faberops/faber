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

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/governor"
	"github.com/janpuc/faber/internal/engine/schema"
	"github.com/janpuc/faber/internal/gitops/trigger"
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

	valErr := r.validatePolicy(ctx, &policy, celEval)
	if valErr == nil {
		if r.Cron != nil {
			if err := r.Cron.SyncPolicy(&policy); err != nil {
				valErr = err
			}
		}
		if r.Webhook != nil && valErr == nil {
			r.Webhook.SyncPolicy(&policy)
		}
		if r.K8sWatch != nil && valErr == nil {
			if err := r.K8sWatch.SyncPolicy(&policy); err != nil {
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
	if lastRunTime != nil {
		policy.Status.LastRunTime = lastRunTime
	}

	if valErr != nil {
		policy.Status.Ready = false
		reason := "ValidationFailed"
		var crossNSErr *crossNamespaceRefError
		if errors.As(valErr, &crossNSErr) {
			reason = reasonCrossNamespaceRefDenied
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
		return ctrl.Result{}, fmt.Errorf("controller: update MaintenancePolicy status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *MaintenancePolicyReconciler) validatePolicy(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, celEval *trigger.CELEvaluator) error {
	if strings.TrimSpace(policy.Spec.RepositoryRef.Name) == "" {
		return errors.New("repositoryRef.name is required")
	}
	var repo faberv1alpha1.GitOpsRepository
	if err := r.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: policy.Spec.RepositoryRef.Name}, &repo); err != nil {
		return fmt.Errorf("referenced GitOpsRepository %s/%s: %w", policy.Namespace, policy.Spec.RepositoryRef.Name, err)
	}

	if err := checkSecretKey(ctx, r.Client, policy.Namespace, policy.Spec.Model.EndpointRef.APIKeySecretRef); err != nil {
		return fmt.Errorf("model apiKeySecretRef: %w", err)
	}

	if _, err := governor.ConfigFromLimits(limitsSpecFromRunLimits(policy.Spec.Limits)); err != nil {
		return err
	}

	if policy.Spec.InputSchema != nil && len(policy.Spec.InputSchema.Raw) > 0 {
		if _, err := schema.Compile(policy.Spec.InputSchema.Raw); err != nil {
			return fmt.Errorf("inputSchema: %w", err)
		}
	}
	if policy.Spec.OutputSchema != nil && len(policy.Spec.OutputSchema.Raw) > 0 {
		if _, err := schema.Compile(policy.Spec.OutputSchema.Raw); err != nil {
			return fmt.Errorf("outputSchema: %w", err)
		}
	}

	if err := celEval.ValidateDedupeKey(policy.Spec.Policy.DedupeKey); err != nil {
		return fmt.Errorf("policy.dedupeKey: %w", err)
	}
	if policy.Spec.Policy.MaxQueuedRuns < 0 {
		return fmt.Errorf("policy.maxQueuedRuns must be non-negative")
	}
	if policy.Spec.Policy.MaxConsecutiveFailures < 0 {
		return fmt.Errorf("policy.maxConsecutiveFailures must be non-negative")
	}
	if policy.Spec.Policy.CircuitOpenCooldown != nil && policy.Spec.Policy.CircuitOpenCooldown.Duration < 0 {
		return fmt.Errorf("policy.circuitOpenCooldown must be non-negative")
	}
	if policy.Spec.Tools.Sandbox != nil {
		if err := validateSandboxTemplateNamespace(policy.Namespace, r.AllowCrossNamespaceRefs, &repo, policy); err != nil {
			return err
		}
		for i, profile := range policy.Spec.Tools.Sandbox.ValidationProfiles {
			if !profile.IsValid() {
				return fmt.Errorf("tools.sandbox.validationProfiles[%d] %q is unsupported", i, profile)
			}
		}
	}

	for i, trig := range policy.Spec.Triggers {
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
				if err := checkSecretKey(ctx, r.Client, policy.Namespace, *trig.Webhook.AuthSecretRef); err != nil {
					return fmt.Errorf("triggers[%d].webhook.authSecretRef: %w", i, err)
				}
			}
		}
		if trig.Kubernetes != nil {
			mapper := r.RESTMapper
			if mapper == nil && r.K8sWatch != nil {
				mapper = r.K8sWatch.RESTMapper()
			}
			if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, mapper, celEval); err != nil {
				return fmt.Errorf("triggers[%d].kubernetes: %w", i, err)
			}
		}
	}

	for i, route := range policy.Spec.Routes {
		if err := celEval.ValidateRouteWhen(route.When); err != nil {
			return fmt.Errorf("routes[%d].when: %w", i, err)
		}
		if route.MaxDepth > MaxTriggerPolicyDepth {
			return fmt.Errorf("routes[%d].maxDepth %d exceeds maximum allowed depth %d", i, route.MaxDepth, MaxTriggerPolicyDepth)
		}
	}

	seenNotifiers := make(map[string]struct{}, len(policy.Spec.Notifications))
	for i, target := range policy.Spec.Notifications {
		name := strings.TrimSpace(target.Name)
		if name == "" {
			return fmt.Errorf("notifications[%d].name is required", i)
		}
		if _, dup := seenNotifiers[name]; dup {
			return fmt.Errorf("notifications[%d].name %q is duplicated", i, name)
		}
		seenNotifiers[name] = struct{}{}

		switch target.Type {
		case faberv1alpha1.NotificationTargetWebhook:
			if strings.TrimSpace(target.URL) == "" {
				return fmt.Errorf("notifications[%d].url is required for webhook target", i)
			}
		case faberv1alpha1.NotificationTargetMatrix:
			if strings.TrimSpace(target.URL) == "" {
				return fmt.Errorf("notifications[%d].url (homeserver) is required for matrix target", i)
			}
			if strings.TrimSpace(target.RoomID) == "" {
				return fmt.Errorf("notifications[%d].roomId is required for matrix target", i)
			}
			if target.SecretRef == nil {
				return fmt.Errorf("notifications[%d].secretRef is required for matrix target", i)
			}
		case faberv1alpha1.NotificationTargetSlack,
			faberv1alpha1.NotificationTargetDiscord,
			faberv1alpha1.NotificationTargetApprise:
			if strings.TrimSpace(target.URL) == "" && target.SecretRef == nil {
				return fmt.Errorf("notifications[%d] requires url or secretRef for %s target", i, target.Type)
			}
		default:
			return fmt.Errorf("notifications[%d].type %q is unsupported", i, target.Type)
		}

		if target.SecretRef != nil {
			if err := checkSecretKey(ctx, r.Client, policy.Namespace, *target.SecretRef); err != nil {
				return fmt.Errorf("notifications[%d].secretRef: %w", i, err)
			}
		}
	}

	return nil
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
		Complete(r)
}
