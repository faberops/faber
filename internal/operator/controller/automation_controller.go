package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

// SpendCapChecker checks recorded spend and in-flight reservations together.
// AutomationRunReconciler implements it using the run admission lock.
type SpendCapChecker interface {
	BlockingSpendCap(ctx context.Context, namespace string, reserveUSD float64, now time.Time) (reason, message string, err error)
}

// AutomationReconciler validates v1beta1 Automation CRs, resolves Playbooks,
// Connectors, Repositories, TargetClusters, and TrustPolicies through the
// version-agnostic EffectiveAutomation seam, synchronizes triggers, evaluates
// evidence-gated per-action earned trust, and updates Automation.status.
type AutomationReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	RESTMapper              meta.RESTMapper
	CEL                     *trigger.CELEvaluator
	Cron                    *trigger.CronScheduler
	Webhook                 *trigger.WebhookHandler
	K8sWatch                *trigger.K8sWatchManager
	LogQuery                *trigger.LogQueryManager
	MetricQuery             *trigger.MetricQueryManager
	HTTPPoll                *trigger.HTTPPollManager
	DependencyScan          *trigger.DependencyScanPoller
	RBACChecker             RBACChecker
	Store                   store.Store
	WatchNamespaces         []string
	AllowCrossNamespaceRefs bool
	SpendCaps               SpendCapChecker
	Now                     func() time.Time
	Logger                  *slog.Logger
}

func (r *AutomationReconciler) effectiveWatchNamespaces() []string {
	if watched := trigger.NormalizeWatchNamespaces(r.WatchNamespaces); len(watched) > 0 {
		return watched
	}
	if r.K8sWatch != nil {
		return r.K8sWatch.WatchNamespaces()
	}
	return nil
}

func (r *AutomationReconciler) removeAutomationTriggers(namespace, name string) {
	if r.Cron != nil {
		r.Cron.RemoveAutomation(namespace, name)
	}
	if r.Webhook != nil {
		r.Webhook.RemoveAutomation(namespace, name)
	}
	if r.K8sWatch != nil {
		r.K8sWatch.RemoveAutomation(namespace, name)
	}
	if r.LogQuery != nil {
		r.LogQuery.RemoveAutomation(namespace, name)
	}
	if r.MetricQuery != nil {
		r.MetricQuery.RemoveAutomation(namespace, name)
	}
	if r.HTTPPoll != nil {
		r.HTTPPoll.RemoveAutomation(namespace, name)
	}
	if r.DependencyScan != nil {
		r.DependencyScan.RemoveAutomation(namespace, name)
	}
}

// Reconcile validates one Automation, synchronizes its triggers, evaluates
// per-action earned trust from verified AutomationRuns, and updates status.
func (r *AutomationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var auto faberv1beta1.Automation
	if err := r.Get(ctx, req.NamespacedName, &auto); err != nil {
		if apierrors.IsNotFound(err) {
			r.removeAutomationTriggers(req.Namespace, req.Name)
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

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	globalKillSwitch := false
	if r.Store != nil {
		if st, err := r.Store.GetSystemPauseState(ctx); err == nil && st.Paused {
			globalKillSwitch = true
		}
	}

	resolved, valErr := r.validateAutomation(ctx, &auto, celEval, globalKillSwitch, now)
	var reserveUSD float64
	if resolved != nil && resolved.Effective != nil {
		reserveUSD = effectiveRunReserveCostUSD(resolved.Effective.Limits)
	}
	wasCircuitOpen := isAutomationCircuitConditionOpen(&auto)
	recheckAfter := r.recheckSpendCapCircuit(ctx, &auto, reserveUSD, now)
	if !wasCircuitOpen && isAutomationCircuitConditionOpen(&auto) {
		if err := r.Status().Update(ctx, &auto); err != nil {
			if res, ok := handleStatusConflict(err, r.Logger, "Automation", req); ok {
				return res, nil
			}
			return ctrl.Result{}, fmt.Errorf("controller: update Automation status: %w", err)
		}
	}

	if failureRecheck := recheckConsecutiveFailureCircuit(&auto, now); failureRecheck > 0 {
		recheckAfter = failureRecheck
	}

	if valErr == nil && resolved != nil {
		pb := resolved.Playbook
		if r.Cron != nil {
			if err := r.Cron.SyncAutomation(ctx, &auto, pb); err != nil {
				valErr = err
			}
		}
		if r.Webhook != nil && valErr == nil {
			r.Webhook.SyncAutomation(ctx, &auto, pb)
		}
		if r.K8sWatch != nil && valErr == nil {
			if err := r.K8sWatch.SyncAutomation(ctx, &auto, pb); err != nil {
				valErr = err
			}
		}
		if r.LogQuery != nil && valErr == nil {
			if err := r.LogQuery.SyncAutomation(ctx, &auto, pb); err != nil {
				valErr = err
			}
		}
		if r.MetricQuery != nil && valErr == nil {
			if err := r.MetricQuery.SyncAutomation(ctx, &auto, pb); err != nil {
				valErr = err
			}
		}
		if r.HTTPPoll != nil && valErr == nil {
			if err := r.HTTPPoll.SyncAutomation(ctx, &auto, pb); err != nil {
				valErr = err
			}
		}
		if r.DependencyScan != nil && valErr == nil {
			if err := r.DependencyScan.SyncAutomation(ctx, &auto, pb); err != nil {
				valErr = err
			}
		}
		if valErr != nil {
			r.removeAutomationTriggers(auto.Namespace, auto.Name)
		}
	} else {
		r.removeAutomationTriggers(auto.Namespace, auto.Name)
	}

	activeRuns, lastRunName, lastRunAt, runs, err := r.summarizeRuns(ctx, auto.Namespace, auto.Name)
	if err != nil {
		return ctrl.Result{}, err
	}

	auto.Status.ObservedGeneration = auto.Generation
	auto.Status.ActiveRuns = activeRuns
	if lastRunName != "" {
		auto.Status.LastRunName = lastRunName
	}
	if lastRunAt != nil {
		auto.Status.LastRunAt = lastRunAt
	}

	if resolved != nil {
		trustStatuses, decisionSummary := evaluateAutomationTrustStatuses(
			&auto,
			resolved.Playbook,
			resolved.TrustPolicy,
			runs,
			globalKillSwitch,
			now,
		)
		auto.Status.Trust = trustStatuses
		auto.Status.TrustDecision = decisionSummary
	}

	if valErr != nil {
		auto.Status.Ready = false
		reason := "ValidationFailed"
		var crossNSErr *crossNamespaceRefError
		var rbacErr *missingRBACError
		var nsNotWatchedErr *trigger.NamespaceNotWatchedError
		var tcNotFoundErr *targetClusterNotFoundError
		var tcNotReadyErr *targetClusterNotReadyError
		switch {
		case errors.As(valErr, &crossNSErr):
			reason = reasonCrossNamespaceRefDenied
		case errors.As(valErr, &nsNotWatchedErr):
			reason = reasonNamespaceNotWatched
		case errors.As(valErr, &tcNotFoundErr):
			reason = reasonTargetClusterNotFound
		case errors.As(valErr, &tcNotReadyErr):
			reason = reasonTargetClusterNotReady
		case errors.As(valErr, &rbacErr):
			reason = reasonMissingRBAC
		}
		meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: auto.Generation,
			Reason:             reason,
			Message:            truncateTo(valErr.Error(), 1024),
		})
	} else {
		auto.Status.Ready = true
		reason := "Reconciled"
		msg := "Automation validated and triggers synced"
		if auto.Spec.Suspended {
			reason = "Suspended"
			msg = "Automation is suspended"
		}
		meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: auto.Generation,
			Reason:             reason,
			Message:            msg,
		})
	}

	if err := r.Status().Update(ctx, &auto); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "Automation", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update Automation status: %w", err)
	}
	return ctrl.Result{RequeueAfter: recheckAfter}, nil
}

func (r *AutomationReconciler) validateAutomation(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	celEval *trigger.CELEvaluator,
	globalKillSwitch bool,
	now time.Time,
) (*ResolvedAutomation, error) {
	if auto.Spec.Trust != "" && !auto.Spec.Trust.IsValid() {
		return nil, fmt.Errorf("spec.trust %q is invalid", auto.Spec.Trust)
	}

	resolved, err := ResolveAutomation(ctx, r.Client, auto, ResolveOptions{
		Now:                       now,
		GlobalKillSwitch:          globalKillSwitch,
		RequireTargetClusterReady: true,
	})
	if err != nil {
		return nil, err
	}

	pbRec := &PlaybookReconciler{
		Client:     r.Client,
		RESTMapper: r.RESTMapper,
		CEL:        celEval,
		Logger:     r.Logger,
	}
	if err := pbRec.validatePlaybook(resolved.Playbook, celEval); err != nil {
		return resolved, fmt.Errorf("playbook %q: %w", resolved.Playbook.Name, err)
	}

	if _, err := governor.ConfigFromLimits(limitsSpecFromEffective(resolved.Effective.Limits)); err != nil {
		return resolved, fmt.Errorf("effective limits: %w", err)
	}

	if resolved.Effective.DedupeKeyExpr != "" {
		if err := celEval.ValidateDedupeKey(resolved.Effective.DedupeKeyExpr); err != nil {
			return resolved, fmt.Errorf("spec.overrides.dedupeKey: %w", err)
		}
	}

	for i := range resolved.Repositories {
		if err := validateRepositorySandboxNamespace(auto.Namespace, r.AllowCrossNamespaceRefs, &resolved.Repositories[i]); err != nil {
			return resolved, err
		}
	}

	if hasOpenPRPlaybookAction(resolved.Playbook) && len(resolved.Repositories) == 0 {
		return resolved, errors.New("spec.repositoryRefs is required when Playbook declares pull request or issue actions")
	}

	watchedNS := r.effectiveWatchNamespaces()
	for _, trig := range resolved.Playbook.Spec.Triggers {
		if trig.Kubernetes != nil {
			if err := trigger.ValidateTriggerWatchNamespaces(trig.Name, trig.Kubernetes.Namespaces, watchedNS); err != nil {
				return resolved, err
			}
		}
	}

	if resolved.Playbook.Spec.Requires != nil && len(resolved.Playbook.Spec.Requires.K8sReadScopes) > 0 {
		var scopeNS []string
		if auto.Spec.Overrides != nil {
			scopeNS = auto.Spec.Overrides.Namespaces
		}
		if err := checkEffectiveK8sRBAC(ctx, r.RBACChecker, resolved.Playbook.Spec.Requires.K8sReadScopes, scopeNS, watchedNS); err != nil {
			return resolved, err
		}
	}

	return resolved, nil
}

func (r *AutomationReconciler) summarizeRuns(
	ctx context.Context,
	namespace, automationName string,
) (int32, string, *metav1.Time, []faberv1beta1.AutomationRun, error) {
	var runs faberv1beta1.AutomationRunList
	if err := r.List(ctx, &runs, client.InNamespace(namespace)); err != nil {
		return 0, "", nil, nil, fmt.Errorf("controller: list AutomationRuns in %s: %w", namespace, err)
	}

	var (
		active      int32
		lastRunName string
		lastRunAt   *metav1.Time
	)
	for i := range runs.Items {
		run := &runs.Items[i]
		if run.Spec.AutomationRef.Name != automationName {
			continue
		}
		if !run.Status.Phase.IsTerminal() {
			active++
		}
		ts := run.CreationTimestamp
		if run.Status.StartedAt != nil && !run.Status.StartedAt.IsZero() {
			ts = *run.Status.StartedAt
		}
		if !ts.IsZero() && (lastRunAt == nil || ts.After(lastRunAt.Time)) {
			cp := ts
			lastRunAt = &cp
			lastRunName = run.Name
		}
	}
	return active, lastRunName, lastRunAt, runs.Items, nil
}

// SetupWithManager registers AutomationReconciler and dependency watches with mgr.
func (r *AutomationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.Automation{}).
		Watches(&faberv1beta1.Playbook{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllAutomationsInNamespace)).
		Watches(&faberv1beta1.Connector{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllAutomationsInNamespace)).
		Watches(&faberv1beta1.Repository{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllAutomationsInNamespace)).
		Watches(&faberv1beta1.TrustPolicy{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllAutomationsInNamespace)).
		Watches(&faberv1beta1.TargetCluster{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllAutomationsInNamespace)).
		Complete(r)
}

func (r *AutomationReconciler) enqueueAllAutomationsInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj == nil || r.Client == nil {
		return nil
	}
	var list faberv1beta1.AutomationList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: list.Items[i].Namespace,
				Name:      list.Items[i].Name,
			},
		})
	}
	return reqs
}
