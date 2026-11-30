package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/observability"
)

const (
	conditionTypeCircuitOpen       = "CircuitOpen"
	reasonCircuitOpen              = "CircuitOpen"
	reasonNamespaceCostCapExceeded = "NamespaceCostCapExceeded"
)

// checkCircuitBreakers enforces the global 24h USD spend ceiling, per-namespace
// 24h USD spend ceiling, and per-policy consecutive-failure circuit breaker before
// any LLM or sandbox work begins. When admitted, it reserves the run's maxCostUsd
// budget in flight so concurrent workers cannot overcommit the 24h spend cap, and
// returns a release function to invoke once the run persists its actual cost.
func (r *RemediationRunReconciler) checkCircuitBreakers(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	now time.Time,
) (bool, func(), error) {
	noop := func() {}
	if r.Store == nil || policy == nil || run == nil {
		return false, noop, nil
	}
	logger := r.logger()

	reserveUSD := effectiveRunReserveCostUSD(policy)
	needSpendCap := r.GlobalMaxCostUSD24h > 0 || (r.NamespaceMaxCostUSD24h > 0 && run.Namespace != "")
	releaseSpend := noop

	if needSpendCap {
		r.spendMu.Lock()

		// 1. Global rolling 24h USD spend cap applies to all runs unconditionally.
		if r.GlobalMaxCostUSD24h > 0 {
			spent, err := r.Store.SumCostSince(ctx, now.Add(-24*time.Hour))
			if err != nil {
				r.spendMu.Unlock()
				return false, noop, fmt.Errorf("controller: sum global 24h spend: %w", err)
			}
			effectiveSpent := spent + r.reservedGlobalCostUSD
			if effectiveSpent >= r.GlobalMaxCostUSD24h {
				r.spendMu.Unlock()
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(
						policy.Name,
						observability.CircuitBreakerScopeGlobal,
						observability.CircuitBreakerReasonSpendCap24h,
					)
				}
				logger.Warn("circuit breaker tripped",
					slog.String("run_id", runID),
					slog.String("run", run.Name),
					slog.String("policy", policy.Name),
					slog.String("scope", observability.CircuitBreakerScopeGlobal),
					slog.String("reason", observability.CircuitBreakerReasonSpendCap24h),
					slog.Float64("spent_usd_24h", effectiveSpent),
					slog.Float64("limit_usd_24h", r.GlobalMaxCostUSD24h),
				)
				msg := fmt.Sprintf(
					"circuit breaker open (global_spend_cap): 24h spend %.4f USD reached cap %.4f USD",
					effectiveSpent,
					r.GlobalMaxCostUSD24h,
				)
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    policy.Name,
					RunID:     runID,
					Outcome:   "skipped",
					Reason:    observability.CircuitBreakerReasonSpendCap24h,
					CostUSD:   effectiveSpent,
					Details: map[string]any{
						"scope":       observability.CircuitBreakerScopeGlobal,
						"spentUsd24h": effectiveSpent,
						"limitUsd24h": r.GlobalMaxCostUSD24h,
					},
				})
				if err := r.skipRun(ctx, run, policy, runID, now, reasonCircuitOpen, msg); err != nil {
					return false, noop, err
				}
				r.notifyCircuitOpen(
					ctx,
					policy,
					run,
					runID,
					observability.CircuitBreakerScopeGlobal,
					observability.CircuitBreakerReasonSpendCap24h,
					msg,
					map[string]any{
						"spentUsd24h": fmt.Sprintf("%.4f", effectiveSpent),
						"limitUsd24h": fmt.Sprintf("%.4f", r.GlobalMaxCostUSD24h),
					},
					now,
					r.globalCircuitAlertWindow(),
				)
				return true, noop, nil
			}
		}

		// 1b. Per-namespace rolling 24h USD spend cap applies to all runs in that namespace.
		if r.NamespaceMaxCostUSD24h > 0 && run.Namespace != "" {
			nsSpent, err := r.Store.SumCostSinceByNamespace(ctx, run.Namespace, now.Add(-24*time.Hour))
			if err != nil {
				r.spendMu.Unlock()
				return false, noop, fmt.Errorf("controller: sum namespace %q 24h spend: %w", run.Namespace, err)
			}
			effectiveNSSpent := nsSpent + r.reservedNamespaceCostUSD[run.Namespace]
			if effectiveNSSpent >= r.NamespaceMaxCostUSD24h {
				r.spendMu.Unlock()
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(
						policy.Name,
						observability.CircuitBreakerScopeNamespace,
						observability.CircuitBreakerReasonSpendCap24h,
					)
				}
				logger.Warn("circuit breaker tripped",
					slog.String("run_id", runID),
					slog.String("run", run.Name),
					slog.String("namespace", run.Namespace),
					slog.String("policy", policy.Name),
					slog.String("scope", observability.CircuitBreakerScopeNamespace),
					slog.String("reason", observability.CircuitBreakerReasonSpendCap24h),
					slog.Float64("spent_usd_24h", effectiveNSSpent),
					slog.Float64("limit_usd_24h", r.NamespaceMaxCostUSD24h),
				)
				msg := fmt.Sprintf(
					"circuit breaker open (namespace_spend_cap): namespace %q 24h spend %.4f USD reached cap %.4f USD",
					run.Namespace,
					effectiveNSSpent,
					r.NamespaceMaxCostUSD24h,
				)
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    policy.Name,
					RunID:     runID,
					Outcome:   "skipped",
					Reason:    reasonNamespaceCostCapExceeded,
					CostUSD:   effectiveNSSpent,
					Details: map[string]any{
						"scope":       observability.CircuitBreakerScopeNamespace,
						"spentUsd24h": effectiveNSSpent,
						"limitUsd24h": r.NamespaceMaxCostUSD24h,
					},
				})
				if err := r.skipRun(ctx, run, policy, runID, now, reasonNamespaceCostCapExceeded, msg); err != nil {
					return false, noop, err
				}
				r.notifyCircuitOpen(
					ctx,
					policy,
					run,
					runID,
					observability.CircuitBreakerScopeNamespace,
					observability.CircuitBreakerReasonSpendCap24h,
					msg,
					map[string]any{
						"namespace":   run.Namespace,
						"spentUsd24h": fmt.Sprintf("%.4f", effectiveNSSpent),
						"limitUsd24h": fmt.Sprintf("%.4f", r.NamespaceMaxCostUSD24h),
					},
					now,
					r.globalCircuitAlertWindow(),
				)
				return true, noop, nil
			}
		}

		// Reserve this run's upper-bound cost while in flight so concurrent
		// reconciles cannot blindly overcommit global or namespace 24h caps.
		if reserveUSD > 0 {
			r.reservedGlobalCostUSD += reserveUSD
			ns := run.Namespace
			if ns != "" {
				if r.reservedNamespaceCostUSD == nil {
					r.reservedNamespaceCostUSD = make(map[string]float64)
				}
				r.reservedNamespaceCostUSD[ns] += reserveUSD
			}
			var once sync.Once
			releaseSpend = func() {
				once.Do(func() {
					r.spendMu.Lock()
					r.reservedGlobalCostUSD -= reserveUSD
					if r.reservedGlobalCostUSD < 0 {
						r.reservedGlobalCostUSD = 0
					}
					if ns != "" && r.reservedNamespaceCostUSD != nil {
						r.reservedNamespaceCostUSD[ns] -= reserveUSD
						if r.reservedNamespaceCostUSD[ns] <= 0 {
							delete(r.reservedNamespaceCostUSD, ns)
						}
					}
					r.spendMu.Unlock()
				})
			}
		}
		r.spendMu.Unlock()
	}

	// 2. Per-policy consecutive-failure circuit breaker blocks automatic triggers
	//    until CircuitOpenCooldown elapses or an explicit interactive run succeeds.
	if policy.Spec.Policy.MaxConsecutiveFailures > 0 {
		if isInteractiveTrigger(run.Spec.TriggerSource) {
			if isPolicyCircuitConditionOpen(policy) {
				logger.Info("allowing interactive run while policy circuit is open",
					slog.String("run_id", runID),
					slog.String("run", run.Name),
					slog.String("policy", policy.Name),
					slog.String("trigger_source", run.Spec.TriggerSource),
					slog.Bool("dry_run", run.Spec.DryRun),
				)
			}
			return false, releaseSpend, nil
		}

		failures, lastFail, err := r.Store.CountConsecutiveFailures(ctx, policy.Name, time.Time{})
		if err != nil {
			releaseSpend()
			return false, noop, fmt.Errorf("controller: count consecutive failures for %q: %w", policy.Name, err)
		}
		cooldown := faberv1alpha1.DefaultCircuitOpenCooldown
		if policy.Spec.Policy.CircuitOpenCooldown != nil && policy.Spec.Policy.CircuitOpenCooldown.Duration > 0 {
			cooldown = policy.Spec.Policy.CircuitOpenCooldown.Duration
		}
		if failures >= int(policy.Spec.Policy.MaxConsecutiveFailures) && lastFail != nil {
			resetsAt := lastFail.Add(cooldown)
			if now.Before(resetsAt) {
				releaseSpend()
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(
						policy.Name,
						observability.CircuitBreakerScopePolicy,
						observability.CircuitBreakerReasonConsecutiveFailures,
					)
				}
				logger.Warn("circuit breaker tripped",
					slog.String("run_id", runID),
					slog.String("run", run.Name),
					slog.String("policy", policy.Name),
					slog.String("scope", observability.CircuitBreakerScopePolicy),
					slog.String("reason", observability.CircuitBreakerReasonConsecutiveFailures),
					slog.Int("consecutive_failures", failures),
					slog.Int("max_consecutive_failures", int(policy.Spec.Policy.MaxConsecutiveFailures)),
					slog.Time("last_failure_at", *lastFail),
					slog.Time("resets_at", resetsAt),
				)
				condMsg := fmt.Sprintf(
					"circuit open after %d consecutive failures, resets at %s",
					failures,
					resetsAt.UTC().Format(time.RFC3339),
				)
				r.setPolicyCircuitCondition(ctx, policy, true, "ConsecutiveFailures", condMsg)
				skipMsg := fmt.Sprintf(
					"circuit breaker open (consecutive_failures): %d consecutive failures reached limit %d, resets at %s",
					failures,
					policy.Spec.Policy.MaxConsecutiveFailures,
					resetsAt.UTC().Format(time.RFC3339),
				)
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    policy.Name,
					RunID:     runID,
					Outcome:   "skipped",
					Reason:    observability.CircuitBreakerReasonConsecutiveFailures,
					Details: map[string]any{
						"scope":                  observability.CircuitBreakerScopePolicy,
						"consecutiveFailures":    failures,
						"maxConsecutiveFailures": int(policy.Spec.Policy.MaxConsecutiveFailures),
						"resetsAt":               resetsAt.UTC().Format(time.RFC3339),
					},
				})
				if err := r.skipRun(ctx, run, policy, runID, now, reasonCircuitOpen, skipMsg); err != nil {
					return false, noop, err
				}
				r.notifyCircuitOpen(
					ctx,
					policy,
					run,
					runID,
					observability.CircuitBreakerScopePolicy,
					observability.CircuitBreakerReasonConsecutiveFailures,
					skipMsg,
					map[string]any{
						"consecutiveFailures":    failures,
						"maxConsecutiveFailures": int(policy.Spec.Policy.MaxConsecutiveFailures),
						"resetsAt":               resetsAt.UTC().Format(time.RFC3339),
					},
					now,
					cooldown,
				)
				return true, noop, nil
			}
			if isPolicyCircuitConditionOpen(policy) {
				logger.Info("circuit breaker auto-reset after cooldown",
					slog.String("policy", policy.Name),
					slog.Time("last_failure_at", *lastFail),
					slog.Duration("cooldown", cooldown),
				)
				r.setPolicyCircuitCondition(ctx, policy, false, "CooldownElapsed", "circuit breaker auto-reset after cooldown elapsed")
				r.clearCircuitAlert(circuitAlertKey(observability.CircuitBreakerScopePolicy, policy))
			}
		}
	}

	return false, releaseSpend, nil
}

func effectiveRunReserveCostUSD(policy *faberv1alpha1.MaintenancePolicy) float64 {
	if policy == nil {
		return 0
	}
	raw := strings.TrimSpace(policy.Spec.Limits.MaxCostUSD)
	if raw == "" {
		return 0
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || parsed <= 0 {
		return 0
	}
	return parsed
}

func (r *RemediationRunReconciler) closePolicyCircuitIfOpen(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, runID string) {
	if policy == nil || !isPolicyCircuitConditionOpen(policy) {
		return
	}
	r.logger().Info("circuit breaker closed after successful run",
		slog.String("run_id", runID),
		slog.String("policy", policy.Name),
	)
	r.setPolicyCircuitCondition(ctx, policy, false, "RunSucceeded", "circuit breaker closed after successful run")
	r.clearCircuitAlert(circuitAlertKey(observability.CircuitBreakerScopePolicy, policy))
}

func isPolicyCircuitConditionOpen(policy *faberv1alpha1.MaintenancePolicy) bool {
	if policy == nil {
		return false
	}
	cond := meta.FindStatusCondition(policy.Status.Conditions, conditionTypeCircuitOpen)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

func (r *RemediationRunReconciler) setPolicyCircuitCondition(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	open bool,
	reason, message string,
) {
	if r.Client == nil || policy == nil {
		return
	}
	var latest faberv1alpha1.MaintenancePolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}, &latest); err != nil {
		r.logger().Warn("reload MaintenancePolicy for circuit condition failed",
			slog.String("policy", policy.Name),
			slog.Any("error", err),
		)
		return
	}
	status := metav1.ConditionFalse
	if open {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
		Type:               conditionTypeCircuitOpen,
		Status:             status,
		ObservedGeneration: latest.Generation,
		Reason:             reason,
		Message:            message,
	})
	if err := r.Status().Update(ctx, &latest); err != nil {
		r.logger().Warn("update MaintenancePolicy CircuitOpen condition failed",
			slog.String("policy", policy.Name),
			slog.Bool("open", open),
			slog.Any("error", err),
		)
	}
}
