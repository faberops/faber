package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
)

const (
	reasonConditionCleared  = "ConditionCleared"
	messageConditionCleared = "Trigger condition cleared during settleWindow"
)

// checkPostSettleCondition re-fetches the watched source Kubernetes object after
// settleWindow elapses and re-evaluates the triggering KubernetesTrigger Match CEL
// expression before any LLM or sandbox work begins. It returns skipped=true when
// the source object was deleted or no longer matches the trigger expression.
func (r *RemediationRunReconciler) checkPostSettleCondition(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	now time.Time,
) (bool, error) {
	if r.DynamicClient == nil || policy == nil || run == nil || len(run.Annotations) == 0 {
		return false, nil
	}

	apiVersion := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationSourceAPIVersion])
	kind := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationSourceKind])
	sourceNS := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationSourceNamespace])
	sourceName := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationSourceName])
	triggerName := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationTriggerName])

	if apiVersion == "" || kind == "" || sourceName == "" {
		return false, nil
	}

	logger := r.logger()

	gvr, ok := r.resolveSourceGVR(apiVersion, kind)
	if !ok {
		logger.Warn("skipping post-settle live re-check due to unresolved or forbidden source GVK",
			slog.String("run", run.Name),
			slog.String("policy", policy.Name),
			slog.String("source_apiversion", apiVersion),
			slog.String("source_kind", kind),
		)
		return false, nil
	}

	var (
		liveObj *unstructured.Unstructured
		getErr  error
	)
	if sourceNS != "" {
		liveObj, getErr = r.DynamicClient.Resource(gvr).Namespace(sourceNS).Get(ctx, sourceName, metav1.GetOptions{})
	} else {
		liveObj, getErr = r.DynamicClient.Resource(gvr).Get(ctx, sourceName, metav1.GetOptions{})
	}
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			logger.Info("post-settle live object no longer exists, skipping run",
				slog.String("run", run.Name),
				slog.String("policy", policy.Name),
				slog.String("trigger", triggerName),
				slog.String("source_apiversion", apiVersion),
				slog.String("source_kind", kind),
				slog.String("source_namespace", sourceNS),
				slog.String("source_name", sourceName),
			)
			if r.Metrics != nil {
				r.Metrics.IncTriggerDropped(policy.Name, observability.TriggerDropReasonConditionCleared)
			}
			r.Audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventTriggerDropped,
				Namespace: run.Namespace,
				Policy:    policy.Name,
				RunID:     runID,
				Actor:     "kubernetes",
				Outcome:   "dropped",
				Reason:    observability.TriggerDropReasonConditionCleared,
				Details: map[string]any{
					"runName":         run.Name,
					"trigger":         triggerName,
					"sourceKind":      kind,
					"sourceNamespace": sourceNS,
					"sourceName":      sourceName,
				},
			})
			if err := r.skipRun(ctx, run, policy, runID, now, reasonConditionCleared, messageConditionCleared); err != nil {
				return false, err
			}
			return true, nil
		}
		logger.Warn("post-settle live object fetch failed, proceeding with run",
			slog.String("run", run.Name),
			slog.String("policy", policy.Name),
			slog.String("source_apiversion", apiVersion),
			slog.String("source_kind", kind),
			slog.String("source_namespace", sourceNS),
			slog.String("source_name", sourceName),
			slog.Any("error", getErr),
		)
		return false, nil
	}

	k8sTrig := findMatchingKubernetesTrigger(policy, triggerName, apiVersion, kind)
	if k8sTrig == nil || strings.TrimSpace(k8sTrig.Match) == "" {
		return false, nil
	}

	celEval := r.CEL
	if celEval == nil {
		var err error
		celEval, err = trigger.NewCELEvaluator()
		if err != nil {
			logger.Warn("post-settle CEL init failed, proceeding with run",
				slog.String("run", run.Name),
				slog.String("policy", policy.Name),
				slog.Any("error", err),
			)
			return false, nil
		}
	}

	eventMap := map[string]any{
		"type":      trigger.K8sEventModified,
		"object":    liveObj.Object,
		"oldObject": nil,
	}
	stillMatches, err := celEval.EvalMatch(k8sTrig.Match, eventMap, nil)
	if err != nil {
		logger.Warn("post-settle match CEL evaluation failed, proceeding with run",
			slog.String("run", run.Name),
			slog.String("policy", policy.Name),
			slog.String("trigger", triggerName),
			slog.Any("error", err),
		)
		return false, nil
	}
	if !stillMatches {
		logger.Info("post-settle trigger condition cleared, skipping run",
			slog.String("run", run.Name),
			slog.String("policy", policy.Name),
			slog.String("trigger", triggerName),
			slog.String("source_apiversion", apiVersion),
			slog.String("source_kind", kind),
			slog.String("source_namespace", sourceNS),
			slog.String("source_name", sourceName),
		)
		if r.Metrics != nil {
			r.Metrics.IncTriggerDropped(policy.Name, observability.TriggerDropReasonConditionCleared)
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: run.Namespace,
			Policy:    policy.Name,
			RunID:     runID,
			Actor:     "kubernetes",
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonConditionCleared,
			Details: map[string]any{
				"runName":         run.Name,
				"trigger":         triggerName,
				"sourceKind":      kind,
				"sourceNamespace": sourceNS,
				"sourceName":      sourceName,
			},
		})
		if err := r.skipRun(ctx, run, policy, runID, now, reasonConditionCleared, messageConditionCleared); err != nil {
			return false, err
		}
		return true, nil
	}

	return false, nil
}

func (r *RemediationRunReconciler) resolveSourceGVR(apiVersion, kind string) (schema.GroupVersionResource, bool) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil || gv.Version == "" {
		return schema.GroupVersionResource{}, false
	}
	if gv.Group == "" && strings.EqualFold(kind, "Secret") {
		return schema.GroupVersionResource{}, false
	}
	if r.RESTMapper != nil {
		if mapping, mapErr := r.RESTMapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version); mapErr == nil {
			if mapping.Resource.Group == "" && strings.EqualFold(mapping.Resource.Resource, "secrets") {
				return schema.GroupVersionResource{}, false
			}
			return mapping.Resource, true
		}
	}
	gvr, _ := meta.UnsafeGuessKindToResource(schema.GroupVersionKind{
		Group:   gv.Group,
		Version: gv.Version,
		Kind:    kind,
	})
	if gvr.Group == "" && strings.EqualFold(gvr.Resource, "secrets") {
		return schema.GroupVersionResource{}, false
	}
	return gvr, true
}

func findMatchingKubernetesTrigger(policy *faberv1alpha1.MaintenancePolicy, triggerName, apiVersion, kind string) *faberv1alpha1.KubernetesTrigger {
	if policy == nil {
		return nil
	}
	if triggerName != "" {
		for idx := range policy.Spec.Triggers {
			trig := &policy.Spec.Triggers[idx]
			if trig.Kubernetes == nil {
				continue
			}
			name := strings.TrimSpace(trig.Name)
			if name == "" {
				name = fmt.Sprintf("kubernetes-%d", idx)
			}
			if name == triggerName {
				return trig.Kubernetes
			}
		}
	}
	for idx := range policy.Spec.Triggers {
		trig := &policy.Spec.Triggers[idx]
		if trig.Kubernetes == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(trig.Kubernetes.APIVersion), apiVersion) &&
			strings.EqualFold(strings.TrimSpace(trig.Kubernetes.Kind), kind) {
			return trig.Kubernetes
		}
	}
	return nil
}
