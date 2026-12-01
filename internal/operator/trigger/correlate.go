package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/correlate"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/store"
)

const (
	metaKeyAnnotations = "__faber_annotations"
	metaKeyTriggerName = "__faber_trigger_name"
)

// EventCorrelator accepts normalized trigger events for short-window cross-service
// incident correlation. Both *correlate.Correlator and *CorrelatedDispatcher implement it.
type EventCorrelator interface {
	Submit(ctx context.Context, spec correlate.PolicyCorrelationSpec, event correlate.Event) error
}

// CorrelatedDispatcherConfig configures a CorrelatedDispatcher that bridges
// correlate.Correlator flushes onto RemediationRun CR creation via triggerRunEmitter.
type CorrelatedDispatcherConfig struct {
	K8sClient            client.Client
	APIReader            client.Reader
	QueueGate            *PolicyQueueGate
	Store                store.RunStore
	Metrics              *observability.Metrics
	Audit                *observability.AuditLogger
	CEL                  *CELEvaluator
	Logger               *slog.Logger
	Now                  func() time.Time
	ShutdownFlushTimeout time.Duration
}

// CorrelatedDispatcher wraps correlate.Correlator with controller-runtime lifecycle
// management and RemediationRun CR emission on window flush.
type CorrelatedDispatcher struct {
	correlator *correlate.Correlator
	emitter    *triggerRunEmitter
	metrics    *observability.Metrics
	logger     *slog.Logger
}

var (
	_ EventCorrelator                = (*CorrelatedDispatcher)(nil)
	_ manager.Runnable               = (*CorrelatedDispatcher)(nil)
	_ manager.LeaderElectionRunnable = (*CorrelatedDispatcher)(nil)
)

// NewCorrelatedDispatcher constructs a CorrelatedDispatcher ready to register with ctrl.Manager.
func NewCorrelatedDispatcher(cfg CorrelatedDispatcherConfig) (*CorrelatedDispatcher, error) {
	emitter, err := newTriggerRunEmitter(
		cfg.K8sClient,
		cfg.APIReader,
		cfg.QueueGate,
		cfg.Store,
		cfg.Metrics,
		cfg.Audit,
		cfg.CEL,
		cfg.Logger,
		cfg.Now,
		nil,
	)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	d := &CorrelatedDispatcher{
		emitter: emitter,
		metrics: cfg.Metrics,
		logger:  logger,
	}
	d.correlator = correlate.New(correlate.Config{
		EmitFn: d.emitIncident,
		OnEmitError: func(incident correlate.CorrelatedIncident, err error) {
			logger.Error("emit correlated incident failed",
				slog.String("policy", incident.PrimaryEvent.PolicyName),
				slog.String("group_id", incident.GroupID),
				slog.String("group_by", incident.GroupBy),
				slog.Int("absorbed_count", incident.AbsorbedCount),
				slog.Any("error", err),
			)
		},
		Now:                  cfg.Now,
		ShutdownFlushTimeout: cfg.ShutdownFlushTimeout,
	})
	return d, nil
}

// NeedLeaderElection returns true so only the active leader buffers and dispatches
// correlated incident runs in HA deployments.
func (d *CorrelatedDispatcher) NeedLeaderElection() bool {
	return true
}

// Start runs the underlying correlator until ctx is cancelled and flushes buffered windows.
func (d *CorrelatedDispatcher) Start(ctx context.Context) error {
	return d.correlator.Run(ctx)
}

// Submit forwards a normalized trigger event to the underlying correlator.
func (d *CorrelatedDispatcher) Submit(ctx context.Context, spec correlate.PolicyCorrelationSpec, event correlate.Event) error {
	return d.correlator.Submit(ctx, spec, event)
}

// Flush immediately drains and emits all buffered correlation groups.
func (d *CorrelatedDispatcher) Flush(ctx context.Context) error {
	return d.correlator.Flush(ctx)
}

// Wait blocks until all background window timers and flushes finish.
func (d *CorrelatedDispatcher) Wait() {
	d.correlator.Wait()
}

// PendingGroups returns the number of currently open correlation windows.
func (d *CorrelatedDispatcher) PendingGroups() int {
	return d.correlator.PendingGroups()
}

// Correlator exposes the underlying correlate.Correlator.
func (d *CorrelatedDispatcher) Correlator() *correlate.Correlator {
	return d.correlator
}

func (d *CorrelatedDispatcher) emitIncident(ctx context.Context, incident correlate.CorrelatedIncident) error {
	primary := incident.PrimaryEvent
	if strings.TrimSpace(primary.PolicyNamespace) == "" || strings.TrimSpace(primary.PolicyName) == "" {
		return errors.New("trigger: correlated incident missing policy namespace or name")
	}

	inputMap, annotations, triggerName := unwrapCorrelatedPayload(primary.Payload)
	corrStatus := buildCorrelationStatus(incident)

	corrInput := map[string]any{
		"groupId":           incident.GroupID,
		"groupBy":           incident.GroupBy,
		"absorbedCount":     incident.AbsorbedCount,
		"affectedWorkloads": append([]string(nil), incident.AffectedWorkloads...),
		"summary":           incident.Summary,
	}
	if !incident.WindowStartedAt.IsZero() {
		corrInput["windowStartedAt"] = incident.WindowStartedAt.UTC().Format(time.RFC3339)
	}
	if !incident.WindowClosedAt.IsZero() {
		corrInput["windowClosedAt"] = incident.WindowClosedAt.UTC().Format(time.RFC3339)
	}
	inputMap["correlation"] = corrInput

	triggerSource := strings.TrimSpace(primary.TriggerSource)
	if triggerSource == "" {
		triggerSource = "correlated"
	}
	dedupeKey := strings.TrimSpace(primary.DedupeKey)
	if dedupeKey == "" {
		dedupeKey = strings.TrimSpace(incident.GroupKey)
	}

	run, created, err := d.emitter.emitDirectRun(
		ctx,
		primary.PolicyNamespace,
		primary.PolicyName,
		triggerSource,
		triggerName,
		dedupeKey,
		inputMap,
		annotations,
		corrStatus,
	)
	if err != nil {
		return err
	}
	if created && incident.AbsorbedCount > 0 && d.metrics != nil {
		d.metrics.IncCorrelatedEvents(primary.PolicyName, incident.GroupBy, incident.AbsorbedCount)
	}
	if created && run != nil {
		d.logger.Info("emitted correlated remediation run",
			slog.String("policy", primary.PolicyName),
			slog.String("run", run.Name),
			slog.String("group_id", incident.GroupID),
			slog.String("group_by", incident.GroupBy),
			slog.Int("absorbed_count", incident.AbsorbedCount),
			slog.Int("affected_workloads", len(incident.AffectedWorkloads)),
		)
	}
	return nil
}

func buildCorrelationStatus(incident correlate.CorrelatedIncident) *faberv1alpha1.CorrelationStatus {
	workloads := make([]string, 0, len(incident.AffectedWorkloads))
	for _, wl := range incident.AffectedWorkloads {
		if trimmed := strings.TrimSpace(wl); trimmed != "" {
			if len(trimmed) > 256 {
				trimmed = trimmed[:256]
			}
			workloads = append(workloads, trimmed)
		}
		if len(workloads) >= correlate.MaxAffectedWorkloads {
			break
		}
	}
	summary := strings.TrimSpace(incident.Summary)
	if len(summary) > 1024 {
		summary = summary[:1024]
	}
	groupID := strings.TrimSpace(incident.GroupID)
	if len(groupID) > 128 {
		groupID = groupID[:128]
	}
	status := &faberv1alpha1.CorrelationStatus{
		GroupID:           groupID,
		GroupBy:           strings.TrimSpace(incident.GroupBy),
		AbsorbedCount:     int32(max(0, incident.AbsorbedCount)), // #nosec G115 -- bounded by correlation window
		AffectedWorkloads: workloads,
		Summary:           summary,
	}
	if !incident.WindowStartedAt.IsZero() {
		started := metav1.NewTime(incident.WindowStartedAt.UTC())
		status.WindowStartedAt = &started
	}
	if !incident.WindowClosedAt.IsZero() {
		closed := metav1.NewTime(incident.WindowClosedAt.UTC())
		status.WindowClosedAt = &closed
	}
	return status
}

func resolveCorrelationSpec(tmpl *faberv1alpha1.PolicyTemplate, rawPolicy *faberv1alpha1.MaintenancePolicy) (correlate.PolicyCorrelationSpec, error) {
	resolved, err := faberv1alpha1.ResolveCorrelation(tmpl, rawPolicy)
	if err != nil {
		return correlate.PolicyCorrelationSpec{}, err
	}
	return correlate.PolicyCorrelationSpec{
		Enabled:      resolved.Enabled,
		Window:       resolved.Window,
		GroupBy:      resolved.GroupBy,
		MaxGroupSize: int(resolved.MaxGroupSize),
	}, nil
}

func buildCorrelatedEvent(
	policy *faberv1alpha1.MaintenancePolicy,
	triggerSource, triggerName, dedupeKey string,
	inputMap map[string]any,
	annotations map[string]string,
	now time.Time,
) correlate.Event {
	payload := wrapCorrelatedPayload(inputMap, annotations, triggerName)
	return correlate.Event{
		PolicyNamespace:   policy.Namespace,
		PolicyName:        policy.Name,
		TriggerSource:     triggerSource,
		Signature:         firstStringFromMap(inputMap, "signature", "signatureName", "reason", "alertName", "eventReason", "rule", "checkName"),
		ResourceNamespace: firstStringFromMap(inputMap, "resourceNamespace", "namespace", "podNamespace"),
		ResourceKind:      firstStringFromMap(inputMap, "resourceKind", "kind"),
		ResourceName:      firstStringFromMap(inputMap, "resourceName", "name", "pod", "podName", "workload", "deployment", "service"),
		OwnerRef:          firstStringFromMap(inputMap, "ownerRef", "owner"),
		DedupeKey:         dedupeKey,
		Summary:           firstStringFromMap(inputMap, "summary", "message", "error"),
		Payload:           payload,
		ObservedAt:        now.UTC(),
	}
}

func buildK8sCorrelatedEvent(
	policy *faberv1alpha1.MaintenancePolicy,
	triggerName, dedupeKey string,
	obj *unstructured.Unstructured,
	fallbackKind string,
	inputMap map[string]any,
	annotations map[string]string,
	now time.Time,
) correlate.Event {
	ev := buildCorrelatedEvent(policy, "kubernetes", triggerName, dedupeKey, inputMap, annotations, now)
	if obj != nil {
		if ns := strings.TrimSpace(obj.GetNamespace()); ns != "" {
			ev.ResourceNamespace = ns
		}
		if kind := strings.TrimSpace(obj.GetKind()); kind != "" {
			ev.ResourceKind = kind
		}
		if name := strings.TrimSpace(obj.GetName()); name != "" {
			ev.ResourceName = name
		}
		if ev.OwnerRef == "" {
			if owners := obj.GetOwnerReferences(); len(owners) > 0 {
				kind := strings.TrimSpace(owners[0].Kind)
				name := strings.TrimSpace(owners[0].Name)
				if kind != "" && name != "" {
					ev.OwnerRef = kind + "/" + name
				} else if name != "" {
					ev.OwnerRef = name
				}
			}
		}
	}
	if ev.ResourceKind == "" {
		ev.ResourceKind = strings.TrimSpace(fallbackKind)
	}
	return ev
}

func wrapCorrelatedPayload(inputMap map[string]any, annotations map[string]string, triggerName string) map[string]any {
	out := make(map[string]any, len(inputMap)+2)
	maps.Copy(out, inputMap)
	if len(annotations) > 0 {
		annCopy := make(map[string]string, len(annotations))
		maps.Copy(annCopy, annotations)
		out[metaKeyAnnotations] = annCopy
	}
	if strings.TrimSpace(triggerName) != "" {
		out[metaKeyTriggerName] = strings.TrimSpace(triggerName)
	}
	return out
}

func unwrapCorrelatedPayload(payload map[string]any) (map[string]any, map[string]string, string) {
	inputMap := make(map[string]any, len(payload))
	var annotations map[string]string
	var triggerName string

	for k, v := range payload {
		switch k {
		case metaKeyTriggerName:
			if s, ok := v.(string); ok {
				triggerName = strings.TrimSpace(s)
			}
		case metaKeyAnnotations:
			switch typed := v.(type) {
			case map[string]string:
				annotations = make(map[string]string, len(typed))
				maps.Copy(annotations, typed)
			case map[string]any:
				annotations = make(map[string]string, len(typed))
				for ak, av := range typed {
					if s, ok := av.(string); ok {
						annotations[ak] = s
					}
				}
			}
		default:
			inputMap[k] = v
		}
	}
	return inputMap, annotations, triggerName
}

func firstStringFromMap(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	// Also inspect common nested maps ("labels", "metadata", "object").
	for _, nestedKey := range []string{"metadata", "labels", "object"} {
		sub, ok := m[nestedKey].(map[string]any)
		if !ok {
			continue
		}
		for _, k := range keys {
			if v, ok := sub[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	return ""
}

// emitDirectRun creates a single RemediationRun CR with optional annotations and
// initial CorrelationStatus without re-entering correlation buffering.
func (e *triggerRunEmitter) emitDirectRun(
	ctx context.Context,
	policyNamespace, policyName, triggerSource, triggerName, fallbackDedupeKey string,
	inputMap map[string]any,
	annotations map[string]string,
	corrStatus *faberv1alpha1.CorrelationStatus,
) (*faberv1alpha1.RemediationRun, bool, error) {
	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := e.k8sClient.Get(ctx, types.NamespacedName{Namespace: policyNamespace, Name: policyName}, &rawPolicy); err != nil {
		return nil, false, fmt.Errorf("trigger: load policy %s/%s: %w", policyNamespace, policyName, err)
	}
	expanded, _, err := presets.ResolvePolicy(ctx, e.k8sClient, &rawPolicy)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: resolve policy %s/%s: %w", policyNamespace, policyName, err)
	}
	policy := *expanded
	if policy.Spec.Suspended {
		return nil, false, nil
	}

	if inputMap == nil {
		inputMap = map[string]any{}
	}
	rawInput, err := json.Marshal(inputMap)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: marshal run input: %w", err)
	}

	dedupeKey := strings.TrimSpace(fallbackDedupeKey)
	if dedupeKey == "" {
		dedupeKey, err = e.cel.EvalDedupeKey(policy.Spec.Policy.DedupeKey, inputMap)
		if err != nil {
			return nil, false, fmt.Errorf("trigger: eval dedupeKey cel: %w", err)
		}
	}
	if dedupeKey == "" {
		dedupeKey = DefaultDedupeKey(policy.Name, inputMap)
	}

	e.queueGate.Lock()
	defer e.queueGate.Unlock()

	if dedupeKey != "" {
		coalescedName, err := e.findSettlingRun(ctx, &policy, dedupeKey)
		if err != nil {
			return nil, false, fmt.Errorf("trigger: check settling runs: %w", err)
		}
		if coalescedName != "" {
			return nil, false, nil
		}

		cooledDown, err := e.isCooledDown(ctx, &policy, dedupeKey)
		if err != nil {
			return nil, false, fmt.Errorf("trigger: check cooldown: %w", err)
		}
		if cooledDown {
			return nil, false, nil
		}
	}

	maxQueued := effectiveMaxQueuedRuns(&policy)
	queuedCount, err := e.queueGate.CountQueuedOrActive(ctx, e.k8sClient, policy.Namespace, policy.Name)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: count queued runs: %w", err)
	}
	if queuedCount >= maxQueued {
		e.logger.Warn("dropped trigger because policy queue is full",
			slog.String("policy", policy.Name),
			slog.String("trigger", triggerName),
			slog.String("trigger_source", triggerSource),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("queued_runs", queuedCount),
			slog.Int("max_queued_runs", maxQueued),
		)
		if e.metrics != nil {
			e.metrics.IncTriggerDropped(policy.Name, observability.TriggerDropReasonQueueFull)
		}
		e.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: policy.Namespace,
			Policy:    policy.Name,
			Actor:     triggerSource,
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonQueueFull,
			Details: map[string]any{
				"trigger":       triggerName,
				"triggerSource": triggerSource,
				"dedupeKey":     dedupeKey,
				"queuedRuns":    queuedCount,
				"maxQueuedRuns": maxQueued,
			},
		})
		return nil, false, nil
	}

	var runAnnotations map[string]string
	if len(annotations) > 0 {
		runAnnotations = make(map[string]string, len(annotations))
		maps.Copy(runAnnotations, annotations)
	}

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(policy.Name),
			Namespace: policy.Namespace,
			Labels: map[string]string{
				LabelPolicy:        policy.Name,
				LabelTriggerSource: triggerSource,
			},
			Annotations: runAnnotations,
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: policy.Name},
			TriggerSource: triggerSource,
			TriggerOrigin: faberv1alpha1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	if err := e.k8sClient.Create(ctx, run); err != nil {
		return nil, false, fmt.Errorf("trigger: create remediation run: %w", err)
	}
	e.queueGate.RecordCreated(run.Namespace, policy.Name, run.Name)

	if corrStatus != nil {
		patch := client.MergeFrom(run.DeepCopy())
		run.Status.Correlation = corrStatus.DeepCopy()
		if patchErr := e.k8sClient.Status().Patch(ctx, run, patch); patchErr != nil {
			e.logger.Warn("patch initial correlation status on RemediationRun failed",
				slog.String("namespace", run.Namespace),
				slog.String("run", run.Name),
				slog.Any("error", patchErr),
			)
		}
	}

	details := map[string]any{
		"runName":       run.Name,
		"trigger":       triggerName,
		"triggerSource": triggerSource,
		"dedupeKey":     dedupeKey,
	}
	if corrStatus != nil {
		details["correlationGroupId"] = corrStatus.GroupID
		details["correlationGroupBy"] = corrStatus.GroupBy
		details["absorbedCount"] = corrStatus.AbsorbedCount
	}
	e.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    policy.Name,
		Actor:     triggerSource,
		Outcome:   "accepted",
		Details:   details,
	})
	return run, true, nil
}
