package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/trust"
)

// TrustPolicyReconciler validates TrustPolicy CRs, evaluates active change
// freeze status, counts governed Automations, and maintains TrustPolicy.status.
type TrustPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Logger *slog.Logger
	Now    func() time.Time
}

// Reconcile validates one TrustPolicy and updates its observed status.
func (r *TrustPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tp faberv1beta1.TrustPolicy
	if err := r.Get(ctx, req.NamespacedName, &tp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	valErr := validateTrustPolicy(&tp)

	var matchedCount int32
	var autos faberv1beta1.AutomationList
	if err := r.List(ctx, &autos, client.InNamespace(tp.Namespace)); err == nil {
		for i := range autos.Items {
			if trust.MatchesAutomation(&tp, &autos.Items[i]) {
				matchedCount++
			}
		}
	}

	dec := trust.Evaluate(trust.Input{
		Now:         now,
		Requested:   faberv1beta1.TrustLevelAuto,
		TrustPolicy: &tp,
	})

	tp.Status.ObservedGeneration = tp.Generation
	tp.Status.MatchedAutomations = matchedCount
	tp.Status.FreezeActive = dec.FreezeActive

	if valErr != nil {
		meta.SetStatusCondition(&tp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: tp.Generation,
			Reason:             "ValidationFailed",
			Message:            valErr.Error(),
		})
	} else {
		msg := "TrustPolicy validated"
		if tp.Spec.KillSwitch {
			msg = "TrustPolicy killSwitch active (all governed automations capped to Observe)"
		} else if dec.FreezeActive {
			msg = fmt.Sprintf("TrustPolicy changeFreeze window %q active", dec.FreezeWindow)
		}
		meta.SetStatusCondition(&tp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: tp.Generation,
			Reason:             "Reconciled",
			Message:            msg,
		})
	}

	if err := r.Status().Update(ctx, &tp); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "TrustPolicy", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update TrustPolicy status: %w", err)
	}
	return ctrl.Result{}, nil
}

func validateTrustPolicy(tp *faberv1beta1.TrustPolicy) error {
	if tp.Spec.DefaultCeiling != "" && !tp.Spec.DefaultCeiling.IsValid() {
		return fmt.Errorf("spec.defaultCeiling %q is invalid", tp.Spec.DefaultCeiling)
	}
	for i, rule := range tp.Spec.ActionCeilings {
		if !rule.ActionKind.IsValid() {
			return fmt.Errorf("spec.actionCeilings[%d].actionKind %q is invalid", i, rule.ActionKind)
		}
		if !rule.Ceiling.IsValid() {
			return fmt.Errorf("spec.actionCeilings[%d].ceiling %q is invalid", i, rule.Ceiling)
		}
	}
	for i, win := range tp.Spec.ChangeFreeze {
		tz := strings.TrimSpace(win.Timezone)
		if tz == "" {
			tz = "UTC"
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("spec.changeFreeze[%d].timezone %q: %w", i, tz, err)
		}
	}
	if tp.Spec.Budgets != nil {
		if raw := strings.TrimSpace(tp.Spec.Budgets.MaxCostUSDPerDay); raw != "" {
			val, err := strconv.ParseFloat(raw, 64)
			if err != nil || val < 0 {
				return fmt.Errorf("spec.budgets.maxCostUsdPerDay %q is invalid", raw)
			}
		}
	}
	if tp.Spec.Promotion != nil {
		if raw := strings.TrimSpace(tp.Spec.Promotion.MinPrecision); raw != "" {
			val, err := strconv.ParseFloat(raw, 64)
			if err != nil || val < 0 || val > 1 {
				return fmt.Errorf("spec.promotion.minPrecision %q must be between 0 and 1", raw)
			}
		}
	}
	if tp.Spec.Demotion != nil && tp.Spec.Demotion.TargetLevel != "" {
		if tp.Spec.Demotion.TargetLevel != faberv1beta1.TrustLevelObserve && tp.Spec.Demotion.TargetLevel != faberv1beta1.TrustLevelHITL {
			return fmt.Errorf("spec.demotion.targetLevel %q must be Observe or HITL", tp.Spec.Demotion.TargetLevel)
		}
	}
	return nil
}

// SetupWithManager registers TrustPolicyReconciler with the controller manager.
func (r *TrustPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.TrustPolicy{}).
		Complete(r)
}
