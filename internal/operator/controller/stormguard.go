package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
)

const (
	reasonConditionCleared = "ConditionCleared"
)

// checkPostSettleCondition re-reads the live Kubernetes source object that
// triggered run after settleWindow has elapsed and re-evaluates the matching
// Playbook KubernetesTrigger CEL Match expression.
func (r *AutomationRunReconciler) checkPostSettleCondition(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	playbook *faberv1beta1.Playbook,
	run *faberv1beta1.AutomationRun,
	runID string,
	now time.Time,
) (bool, error) {
	if auto == nil || playbook == nil || run == nil || run.Annotations == nil {
		return false, nil
	}
	if isInteractiveTrigger(run.Spec.TriggerSource) || r.DynamicClient == nil {
		return false, nil
	}

	apiVersion := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceAPIVersion])
	kind := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceKind])
	sourceNS := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceNamespace])
	sourceName := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceName])
	triggerName := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationTriggerName])

	if apiVersion == "" || kind == "" || sourceName == "" {
		return false, nil
	}
	if strings.EqualFold(kind, "Secret") && (apiVersion == "v1" || apiVersion == "") {
		return false, nil
	}

	k8sTrigger := findMatchingKubernetesTrigger(playbook, triggerName, apiVersion, kind)
	if k8sTrigger == nil {
		return false, nil
	}

	gvr, ok := r.resolveSourceGVR(apiVersion, kind)
	if !ok {
		return false, nil
	}

	var resClient interface {
		Get(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (any, error)
	}
	_ = resClient

	var objMap map[string]any
	if sourceNS != "" {
		u, err := r.DynamicClient.Resource(gvr).Namespace(sourceNS).Get(ctx, sourceName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("source %s %s/%s no longer exists after settleWindow", kind, sourceNS, sourceName)
			r.recordPostSettleSkip(auto, run, runID, msg)
			if err := r.skipRun(ctx, run, auto, runID, now, reasonConditionCleared, msg); err != nil {
				return false, err
			}
			return true, nil
		}
		if err != nil {
			r.logger().Warn("post-settle live object fetch failed, continuing run",
				slog.String("automation", auto.Name),
				slog.String("run", run.Name),
				slog.Any("error", err),
			)
			return false, nil
		}
		objMap = u.Object
	} else {
		u, err := r.DynamicClient.Resource(gvr).Get(ctx, sourceName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("source %s %s no longer exists after settleWindow", kind, sourceName)
			r.recordPostSettleSkip(auto, run, runID, msg)
			if err := r.skipRun(ctx, run, auto, runID, now, reasonConditionCleared, msg); err != nil {
				return false, err
			}
			return true, nil
		}
		if err != nil {
			r.logger().Warn("post-settle live object fetch failed, continuing run",
				slog.String("automation", auto.Name),
				slog.String("run", run.Name),
				slog.Any("error", err),
			)
			return false, nil
		}
		objMap = u.Object
	}

	if strings.TrimSpace(k8sTrigger.Match) == "" {
		return false, nil
	}

	celEval := r.CEL
	if celEval == nil {
		created, cErr := trigger.NewCELEvaluator()
		if cErr != nil {
			r.logger().Warn("post-settle CEL evaluator init failed, continuing run", slog.Any("error", cErr))
			return false, nil //nolint:nilerr // Fail-open on post-settle recheck init error so genuine failures still run.
		}
		celEval = created
	}

	matched, err := celEval.EvalMatch(k8sTrigger.Match, objMap, nil)
	if err != nil {
		r.logger().Warn("post-settle CEL re-evaluation failed, continuing run",
			slog.String("automation", auto.Name),
			slog.String("run", run.Name),
			slog.Any("error", err),
		)
		return false, nil
	}
	if !matched {
		msg := fmt.Sprintf("source %s %s/%s no longer matches trigger condition after settleWindow", kind, sourceNS, sourceName)
		r.recordPostSettleSkip(auto, run, runID, msg)
		if err := r.skipRun(ctx, run, auto, runID, now, reasonConditionCleared, msg); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (r *AutomationRunReconciler) recordPostSettleSkip(
	auto *faberv1beta1.Automation,
	run *faberv1beta1.AutomationRun,
	runID, msg string,
) {
	if r.Metrics != nil {
		r.Metrics.IncTriggerDropped(auto.Name, observability.TriggerDropReasonConditionCleared)
	}
	r.Audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerDropped,
		Namespace: run.Namespace,
		Policy:    auto.Name,
		RunID:     runID,
		Actor:     run.Spec.TriggerSource,
		Outcome:   "dropped",
		Reason:    observability.TriggerDropReasonConditionCleared,
		Details: map[string]any{
			"runName": run.Name,
			"message": msg,
		},
	})
}

func (r *AutomationRunReconciler) resolveSourceGVR(apiVersion, kind string) (schema.GroupVersionResource, bool) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return schema.GroupVersionResource{}, false
	}
	gvk := gv.WithKind(kind)
	if r.RESTMapper != nil {
		if mapping, err := r.RESTMapper.RESTMapping(gvk.GroupKind(), gvk.Version); err == nil {
			return mapping.Resource, true
		}
	}
	// Fallback naive pluralization for unit tests without RESTMapper.
	lower := strings.ToLower(kind)
	if !strings.HasSuffix(lower, "s") {
		lower += "s"
	}
	return gv.WithResource(lower), true
}

func findMatchingKubernetesTrigger(
	playbook *faberv1beta1.Playbook,
	triggerName, apiVersion, kind string,
) *faberv1beta1.KubernetesTrigger {
	if playbook == nil {
		return nil
	}
	for i := range playbook.Spec.Triggers {
		t := &playbook.Spec.Triggers[i]
		if t.Kubernetes == nil {
			continue
		}
		if triggerName != "" && strings.TrimSpace(t.Name) == triggerName {
			return t.Kubernetes
		}
	}
	for i := range playbook.Spec.Triggers {
		t := &playbook.Spec.Triggers[i]
		if t.Kubernetes == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(t.Kubernetes.Kind), kind) &&
			strings.EqualFold(strings.TrimSpace(t.Kubernetes.APIVersion), apiVersion) {
			return t.Kubernetes
		}
	}
	return nil
}
