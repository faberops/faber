package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/store"
)

const (
	conditionTypeCircuitOpen        = faberv1beta1.ConditionTypeCircuitOpen
	reasonCircuitOpen               = "CircuitOpen"
	reasonCircuitManualReset        = "ManualReset"
	reasonNamespaceCostCapExceeded  = "NamespaceCostCapExceeded"
	reasonGlobalCostCapExceeded     = "GlobalCostCapExceeded"
	reasonSpendCapRecovered         = "SpendCapRecovered"
	spendCapRecheckInterval         = 5 * time.Minute
	defaultCircuitBreakerWindow     = 24 * time.Hour
	defaultGlobalCircuitAlertCool   = 15 * time.Minute
	defaultMaxConsecutiveFailures   = 5
	defaultCircuitOpenCooldown      = 30 * time.Minute
	circuitBreakerHistoryQueryLimit = 50
)

func (r *AutomationRunReconciler) checkCircuitBreakers(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	limits effective.EffectiveLimits,
	run *faberv1beta1.AutomationRun,
	runID string,
	now time.Time,
) (bool, func(), error) {
	noopRelease := func() {}
	if r.Store == nil || auto == nil || run == nil {
		return false, noopRelease, nil
	}

	var releaseOnce sync.Once
	var reservedGlobal float64
	var reservedNS float64
	releaseSpend := func() {
		releaseOnce.Do(func() {
			if reservedGlobal == 0 && reservedNS == 0 {
				return
			}
			r.spendMu.Lock()
			if reservedGlobal > 0 {
				r.reservedGlobalCostUSD -= reservedGlobal
				if r.reservedGlobalCostUSD < 0 {
					r.reservedGlobalCostUSD = 0
				}
			}
			if reservedNS > 0 && r.reservedNamespaceCostUSD != nil {
				r.reservedNamespaceCostUSD[run.Namespace] -= reservedNS
				if r.reservedNamespaceCostUSD[run.Namespace] <= 0 {
					delete(r.reservedNamespaceCostUSD, run.Namespace)
				}
			}
			r.spendMu.Unlock()
		})
	}

	reserveUSD := effectiveRunReserveCostUSD(limits)
	if r.GlobalMaxCostUSD24h > 0 || r.NamespaceMaxCostUSD24h > 0 {
		since := now.Add(-defaultCircuitBreakerWindow)
		r.spendMu.Lock()

		if r.GlobalMaxCostUSD24h > 0 {
			spent, err := r.Store.SumCostSince(ctx, since)
			if err != nil {
				r.spendMu.Unlock()
				return false, noopRelease, fmt.Errorf("controller: query global 24h spend: %w", err)
			}
			projected := spent + r.reservedGlobalCostUSD + reserveUSD
			if spent >= r.GlobalMaxCostUSD24h || projected > r.GlobalMaxCostUSD24h {
				r.spendMu.Unlock()
				msg := fmt.Sprintf(
					"global 24h LLM spend circuit breaker open (spent $%.4f, reserved $%.4f, cap $%.4f)",
					spent, r.reservedGlobalCostUSD, r.GlobalMaxCostUSD24h,
				)
				r.logger().Warn("global 24h cost circuit breaker tripped, skipping run",
					slog.String("automation", auto.Name),
					slog.String("run", run.Name),
					slog.Float64("spent_usd_24h", spent),
					slog.Float64("cap_usd_24h", r.GlobalMaxCostUSD24h),
				)
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopeGlobal, observability.CircuitBreakerReasonSpendCap24h)
				}
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    auto.Name,
					RunID:     runID,
					Outcome:   "tripped",
					Reason:    observability.CircuitBreakerReasonSpendCap24h,
					CostUSD:   spent,
					Details: map[string]any{
						"scope":       observability.CircuitBreakerScopeGlobal,
						"spentUsd24h": spent,
						"capUsd24h":   r.GlobalMaxCostUSD24h,
					},
				})
				r.setAutomationCircuitCondition(ctx, auto, true, reasonGlobalCostCapExceeded, msg)
				if r.shouldSendCircuitAlert("global", now) {
					r.notifyCircuitOpen(ctx, auto, connectors, run, runID, observability.CircuitBreakerScopeGlobal, observability.CircuitBreakerReasonSpendCap24h, msg, map[string]any{
						"spentUsd24h": spent,
						"capUsd24h":   r.GlobalMaxCostUSD24h,
					})
				}
				if err := r.skipRun(ctx, run, auto, runID, now, reasonCircuitOpen, msg); err != nil {
					return false, noopRelease, err
				}
				return true, noopRelease, nil
			}
		}

		if r.NamespaceMaxCostUSD24h > 0 {
			nsSpent, err := r.Store.SumCostSinceByNamespace(ctx, run.Namespace, since)
			if err != nil {
				r.spendMu.Unlock()
				return false, noopRelease, fmt.Errorf("controller: query namespace 24h spend: %w", err)
			}
			nsReserved := r.reservedNamespaceCostUSD[run.Namespace]
			projected := nsSpent + nsReserved + reserveUSD
			if nsSpent >= r.NamespaceMaxCostUSD24h || projected > r.NamespaceMaxCostUSD24h {
				r.spendMu.Unlock()
				msg := fmt.Sprintf(
					"namespace %q 24h LLM spend cap exceeded (spent $%.4f, reserved $%.4f, cap $%.4f)",
					run.Namespace, nsSpent, nsReserved, r.NamespaceMaxCostUSD24h,
				)
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopeNamespace, observability.CircuitBreakerReasonSpendCap24h)
				}
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    auto.Name,
					RunID:     runID,
					Outcome:   "tripped",
					Reason:    observability.CircuitBreakerReasonSpendCap24h,
					CostUSD:   nsSpent,
					Details: map[string]any{
						"scope":       observability.CircuitBreakerScopeNamespace,
						"namespace":   run.Namespace,
						"spentUsd24h": nsSpent,
						"capUsd24h":   r.NamespaceMaxCostUSD24h,
					},
				})
				r.setAutomationCircuitCondition(ctx, auto, true, reasonNamespaceCostCapExceeded, msg)
				if r.shouldSendCircuitAlert("namespace/"+run.Namespace, now) {
					r.notifyCircuitOpen(ctx, auto, connectors, run, runID, observability.CircuitBreakerScopeNamespace, observability.CircuitBreakerReasonSpendCap24h, msg, map[string]any{
						"namespace":   run.Namespace,
						"spentUsd24h": nsSpent,
						"capUsd24h":   r.NamespaceMaxCostUSD24h,
					})
				}
				if err := r.skipRun(ctx, run, auto, runID, now, reasonNamespaceCostCapExceeded, msg); err != nil {
					return false, noopRelease, err
				}
				return true, noopRelease, nil
			}
		}

		if r.GlobalMaxCostUSD24h > 0 && reserveUSD > 0 {
			r.reservedGlobalCostUSD += reserveUSD
			reservedGlobal = reserveUSD
		}
		if r.NamespaceMaxCostUSD24h > 0 && reserveUSD > 0 {
			if r.reservedNamespaceCostUSD == nil {
				r.reservedNamespaceCostUSD = make(map[string]float64)
			}
			r.reservedNamespaceCostUSD[run.Namespace] += reserveUSD
			reservedNS = reserveUSD
		}
		r.spendMu.Unlock()
	}

	// Per-automation consecutive-failure circuit breaker.
	maxFailures := defaultMaxConsecutiveFailures
	cooldown := defaultCircuitOpenCooldown
	if auto.Spec.Parameters != nil {
		if raw := strings.TrimSpace(auto.Spec.Parameters["maxConsecutiveFailures"]); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				maxFailures = parsed
			}
		}
		if raw := strings.TrimSpace(auto.Spec.Parameters["circuitOpenCooldown"]); raw != "" {
			if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
				cooldown = parsed
			}
		}
	}

	queryLimit := max(circuitBreakerHistoryQueryLimit, maxFailures*2)
	recentRuns, err := r.Store.ListRuns(ctx, store.RunFilter{
		Namespaces: []string{run.Namespace},
		PolicyName: auto.Name,
		Limit:      queryLimit,
	})
	if err != nil {
		releaseSpend()
		return false, noopRelease, fmt.Errorf("controller: list recent runs for circuit breaker: %w", err)
	}

	var resetCutoff time.Time
	if cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen); cond != nil &&
		cond.Status == metav1.ConditionFalse &&
		cond.Reason == reasonCircuitManualReset &&
		!cond.LastTransitionTime.IsZero() {
		resetCutoff = cond.LastTransitionTime.UTC()
	}

	consecutiveFailures := 0
	var lastFailureAt time.Time
	for i := range recentRuns {
		rec := recentRuns[i]
		if rec.ID == runID || (rec.Namespace == run.Namespace && rec.Name == run.Name) {
			continue
		}
		phase := faberv1beta1.RunPhase(rec.Phase)
		switch phase {
		case faberv1beta1.RunPhaseFailed:
			ts := rec.StartedAt
			if rec.FinishedAt != nil && !rec.FinishedAt.IsZero() {
				ts = *rec.FinishedAt
			}
			if !resetCutoff.IsZero() && !ts.After(resetCutoff) {
				continue
			}
			consecutiveFailures++
			if lastFailureAt.IsZero() || ts.After(lastFailureAt) {
				lastFailureAt = ts
			}
		case faberv1beta1.RunPhaseSucceeded:
			goto doneCounting
		case faberv1beta1.RunPhaseSkipped, faberv1beta1.RunPhaseCancelled:
			continue
		default:
			continue
		}
		if consecutiveFailures >= maxFailures {
			break
		}
	}
doneCounting:

	if consecutiveFailures >= maxFailures && !lastFailureAt.IsZero() {
		cooldownUntil := lastFailureAt.Add(cooldown)
		if now.Before(cooldownUntil) {
			releaseSpend()
			msg := fmt.Sprintf(
				"automation circuit breaker open after %d consecutive failures (cooldown until %s)",
				consecutiveFailures, cooldownUntil.UTC().Format(time.RFC3339),
			)
			wasOpen := isAutomationCircuitConditionOpen(auto)
			r.setAutomationCircuitCondition(ctx, auto, true, reasonCircuitOpen, msg)
			if r.Metrics != nil {
				r.Metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopePolicy, observability.CircuitBreakerReasonConsecutiveFailures)
			}
			r.Audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventCircuitBreakerTripped,
				Namespace: run.Namespace,
				Policy:    auto.Name,
				RunID:     runID,
				Outcome:   "tripped",
				Reason:    observability.CircuitBreakerReasonConsecutiveFailures,
				Details: map[string]any{
					"scope":               observability.CircuitBreakerScopePolicy,
					"consecutiveFailures": consecutiveFailures,
					"maxFailures":         maxFailures,
					"cooldownUntil":       cooldownUntil.UTC().Format(time.RFC3339),
				},
			})
			if !wasOpen {
				r.notifyCircuitOpen(ctx, auto, connectors, run, runID, observability.CircuitBreakerScopePolicy, observability.CircuitBreakerReasonConsecutiveFailures, msg, map[string]any{
					"consecutiveFailures": consecutiveFailures,
					"maxFailures":         maxFailures,
					"cooldownUntil":       cooldownUntil.UTC().Format(time.RFC3339),
				})
			}
			if err := r.skipRun(ctx, run, auto, runID, now, reasonCircuitOpen, msg); err != nil {
				return false, noopRelease, err
			}
			return true, noopRelease, nil
		}
	}

	return false, releaseSpend, nil
}

// recheckSpendCapCircuit closes a CircuitOpen condition that a spend cap
// published once the rolling 24h spend leaves room for another run. While the
// cap still holds it returns the delay until the next check, otherwise zero.
func (r *AutomationReconciler) recheckSpendCapCircuit(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	reserveUSD float64,
	now time.Time,
) time.Duration {
	cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	if cond == nil || cond.Status != metav1.ConditionTrue || r.Store == nil {
		return 0
	}
	since := now.Add(-defaultCircuitBreakerWindow)
	var capUSD, spent float64
	var err error
	switch cond.Reason {
	case reasonGlobalCostCapExceeded:
		capUSD = r.GlobalMaxCostUSD24h
		if capUSD > 0 {
			spent, err = r.Store.SumCostSince(ctx, since)
		}
	case reasonNamespaceCostCapExceeded:
		capUSD = r.NamespaceMaxCostUSD24h
		if capUSD > 0 {
			spent, err = r.Store.SumCostSinceByNamespace(ctx, auto.Namespace, since)
		}
	default:
		return 0
	}
	if err != nil {
		if r.Logger != nil {
			r.Logger.Warn("recheck spend cap circuit breaker failed",
				slog.String("automation", auto.Name), slog.Any("error", err))
		}
		return spendCapRecheckInterval
	}
	if capUSD > 0 && (spent >= capUSD || spent+reserveUSD > capUSD) {
		return spendCapRecheckInterval
	}
	meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
		Type:               conditionTypeCircuitOpen,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: auto.Generation,
		Reason:             reasonSpendCapRecovered,
		Message:            "24h LLM spend is below the cap",
	})
	return 0
}

func effectiveRunReserveCostUSD(limits effective.EffectiveLimits) float64 {
	cfg, err := governor.ConfigFromLimits(limitsSpecFromEffective(limits))
	if err != nil {
		return 0
	}
	if cfg.MaxCostUSD < 0 {
		return 0
	}
	return cfg.MaxCostUSD
}

func (r *AutomationRunReconciler) closeAutomationCircuitIfOpen(ctx context.Context, auto *faberv1beta1.Automation, runID string) {
	if auto == nil || !isAutomationCircuitConditionOpen(auto) {
		return
	}
	r.setAutomationCircuitCondition(ctx, auto, false, "Recovered", "automation circuit breaker closed after successful run")
	r.Audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventCircuitBreakerTripped,
		Namespace: auto.Namespace,
		Policy:    auto.Name,
		RunID:     runID,
		Outcome:   "closed",
	})
}

func isAutomationCircuitConditionOpen(auto *faberv1beta1.Automation) bool {
	if auto == nil {
		return false
	}
	cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

func (r *AutomationRunReconciler) setAutomationCircuitCondition(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	open bool,
	reason, message string,
) {
	if r.Client == nil || auto == nil {
		return
	}
	statusVal := metav1.ConditionFalse
	if open {
		statusVal = metav1.ConditionTrue
	}
	apply := func(target *faberv1beta1.Automation) {
		meta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
			Type:               conditionTypeCircuitOpen,
			Status:             statusVal,
			ObservedGeneration: target.Generation,
			Reason:             reason,
			Message:            truncateStatusText(message),
		})
	}

	var latest faberv1beta1.Automation
	if err := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}, &latest); err != nil {
		return
	}
	apply(&latest)
	if err := r.Status().Update(ctx, &latest); err != nil {
		if apierrors.IsConflict(err) {
			var retry faberv1beta1.Automation
			if getErr := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}, &retry); getErr == nil {
				apply(&retry)
				if uErr := r.Status().Update(ctx, &retry); uErr != nil {
					r.logger().Debug("retry update Automation circuit condition failed", slog.Any("error", uErr))
				}
			}
		}
		return
	}
	auto.Status = latest.Status
}

func (r *AutomationRunReconciler) shouldSendCircuitAlert(key string, now time.Time) bool {
	cooldown := r.GlobalCircuitAlertCooldown
	if cooldown <= 0 {
		cooldown = defaultGlobalCircuitAlertCool
	}
	r.alertMu.Lock()
	defer r.alertMu.Unlock()
	if r.circuitAlertSent == nil {
		r.circuitAlertSent = make(map[string]time.Time)
	}
	if last, ok := r.circuitAlertSent[key]; ok && now.Sub(last) < cooldown {
		return false
	}
	r.circuitAlertSent[key] = now
	return true
}
