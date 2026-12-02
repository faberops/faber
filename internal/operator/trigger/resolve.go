package trigger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/correlate"
)

const (
	// DefaultMaxQueuedRuns caps active/queued AutomationRuns per Automation when unset.
	DefaultMaxQueuedRuns int32 = 5

	// LabelAutomation links an AutomationRun to its owning Automation name.
	LabelAutomation = "faberops.dev/automation"
	// LabelTriggerSource records the trigger mechanism on an AutomationRun.
	LabelTriggerSource = "faberops.dev/trigger-source"

	// AnnotationCorrelationGroupID records the correlation incident group ID on a correlated run.
	AnnotationCorrelationGroupID = "faberops.dev/correlation-group-id"
	// AnnotationCorrelationGroupBy records the correlation grouping dimension on a correlated run.
	AnnotationCorrelationGroupBy = "faberops.dev/correlation-group-by"
	// AnnotationCorrelationAbsorbed records the number of absorbed trigger events on a correlated run.
	AnnotationCorrelationAbsorbed = "faberops.dev/correlation-absorbed-count"
)

// LogQueryBackend selects the wire protocol for logQuery polling.
type LogQueryBackend string

const (
	// LogQueryBackendVictoriaLogs queries VictoriaLogs /select/logsql/query.
	LogQueryBackendVictoriaLogs LogQueryBackend = "victorialogs"
	// LogQueryBackendLoki queries Grafana Loki /loki/api/v1/query_range.
	LogQueryBackendLoki LogQueryBackend = "loki"
	// LogQueryBackendHTTP queries a generic HTTP JSON/NDJSON log endpoint.
	LogQueryBackendHTTP LogQueryBackend = "http"
)

// ResolvedAutomation bundles an Automation with its resolved Playbook and effective
// limits, correlation configuration, and dedupeKey expression.
type ResolvedAutomation struct {
	Automation  *faberv1beta1.Automation
	Playbook    *faberv1beta1.Playbook
	Limits      faberv1beta1.RunLimits
	Correlation *faberv1beta1.CorrelationConfig
	DedupeKey   string
	Namespaces  []string
}

// ResolveAutomation loads an Automation and its referenced Playbook (if playbookRef is set).
func ResolveAutomation(ctx context.Context, reader client.Reader, namespace, name string) (*ResolvedAutomation, error) {
	if reader == nil {
		return nil, errors.New("trigger: k8s reader is required")
	}
	var auto faberv1beta1.Automation
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &auto); err != nil {
		return nil, fmt.Errorf("trigger: load automation %s/%s: %w", namespace, name, err)
	}
	return ResolveAutomationObject(ctx, reader, &auto, nil)
}

// ResolveAutomationObject resolves Playbook and effective settings for auto.
// If pb is non-nil it is used directly; otherwise auto.Spec.PlaybookRef is fetched via reader.
func ResolveAutomationObject(
	ctx context.Context,
	reader client.Reader,
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
) (*ResolvedAutomation, error) {
	if auto == nil {
		return nil, errors.New("trigger: automation is nil")
	}
	if pb == nil && reader != nil {
		if auto.Spec.PlaybookRef != nil && strings.TrimSpace(auto.Spec.PlaybookRef.Name) != "" {
			var fetched faberv1beta1.Playbook
			if err := reader.Get(ctx, types.NamespacedName{
				Namespace: auto.Namespace,
				Name:      strings.TrimSpace(auto.Spec.PlaybookRef.Name),
			}, &fetched); err != nil {
				return nil, fmt.Errorf("trigger: load playbook %s/%s: %w", auto.Namespace, auto.Spec.PlaybookRef.Name, err)
			}
			pb = &fetched
		} else if auto.Spec.Playbook != nil && strings.TrimSpace(auto.Spec.Playbook.OCI) != "" {
			targetOCI := strings.TrimSpace(auto.Spec.Playbook.OCI)
			var list faberv1beta1.PlaybookList
			if err := reader.List(ctx, &list, client.InNamespace(auto.Namespace)); err == nil {
				for i := range list.Items {
					cand := &list.Items[i]
					if cand.Spec.Source != nil && strings.TrimSpace(cand.Spec.Source.OCI) == targetOCI {
						pb = cand.DeepCopy()
						break
					}
				}
			}
		}
	}

	var pbLimits *faberv1beta1.RunLimits
	if pb != nil {
		pbLimits = pb.Spec.Limits
	}
	var ovLimits *faberv1beta1.RunLimits
	var corr *faberv1beta1.CorrelationConfig
	var dedupeKey string
	var namespaces []string
	if auto.Spec.Overrides != nil {
		ovLimits = auto.Spec.Overrides.Limits
		corr = auto.Spec.Overrides.Correlation
		dedupeKey = strings.TrimSpace(auto.Spec.Overrides.DedupeKey)
		namespaces = append([]string(nil), auto.Spec.Overrides.Namespaces...)
	}

	return &ResolvedAutomation{
		Automation:  auto,
		Playbook:    pb,
		Limits:      mergeRunLimits(pbLimits, ovLimits),
		Correlation: corr,
		DedupeKey:   dedupeKey,
		Namespaces:  namespaces,
	}, nil
}

func mergeRunLimits(base, override *faberv1beta1.RunLimits) faberv1beta1.RunLimits {
	var out faberv1beta1.RunLimits
	if base != nil {
		out = *base.DeepCopy()
	}
	if override != nil {
		if override.MaxSteps > 0 {
			out.MaxSteps = override.MaxSteps
		}
		if override.MaxInputTokens > 0 {
			out.MaxInputTokens = override.MaxInputTokens
		}
		if override.MaxOutputTokens > 0 {
			out.MaxOutputTokens = override.MaxOutputTokens
		}
		if override.Timeout != nil {
			out.Timeout = override.Timeout.DeepCopy()
		}
		if override.ToolOutputBytes > 0 {
			out.ToolOutputBytes = override.ToolOutputBytes
		}
		if override.MaxConcurrent > 0 {
			out.MaxConcurrent = override.MaxConcurrent
		}
		if override.MaxCostUSD != "" {
			out.MaxCostUSD = override.MaxCostUSD
		}
		if override.Cooldown != nil {
			out.Cooldown = override.Cooldown.DeepCopy()
		}
		if override.SettleWindow != nil {
			out.SettleWindow = override.SettleWindow.DeepCopy()
		}
		if override.MaxQueuedRuns > 0 {
			out.MaxQueuedRuns = override.MaxQueuedRuns
		}
	}
	return out
}

func resolveCorrelationSpec(cfg *faberv1beta1.CorrelationConfig) correlate.PolicyCorrelationSpec {
	if cfg == nil || !cfg.Enabled {
		return correlate.PolicyCorrelationSpec{}
	}
	win := 30 * time.Second
	if cfg.Window != nil && cfg.Window.Duration > 0 {
		win = cfg.Window.Duration
	}
	groupBy := strings.TrimSpace(cfg.GroupBy)
	if groupBy == "" {
		groupBy = correlate.GroupBySignature
	}
	maxGroup := int(cfg.MaxGroupSize)
	if maxGroup <= 0 {
		maxGroup = 10
	}
	return correlate.PolicyCorrelationSpec{
		Enabled:      true,
		Window:       win,
		GroupBy:      groupBy,
		MaxGroupSize: maxGroup,
	}
}

// ResolveConnector resolves a same-namespace Connector by explicit ref, automation-pinned
// connectorRefs, or namespace default matching connType.
func ResolveConnector(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	connType faberv1beta1.ConnectorType,
	explicitRef *faberv1beta1.LocalObjectRef,
	pinnedRefs []faberv1beta1.LocalObjectRef,
) (*faberv1beta1.Connector, error) {
	if reader == nil {
		return nil, errors.New("trigger: k8s reader is required to resolve Connector")
	}
	if explicitRef != nil && strings.TrimSpace(explicitRef.Name) != "" {
		var conn faberv1beta1.Connector
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: strings.TrimSpace(explicitRef.Name)}, &conn); err != nil {
			return nil, fmt.Errorf("trigger: load connector %s/%s: %w", namespace, explicitRef.Name, err)
		}
		return &conn, nil
	}

	for _, ref := range pinnedRefs {
		if strings.TrimSpace(ref.Name) == "" {
			continue
		}
		var conn faberv1beta1.Connector
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: strings.TrimSpace(ref.Name)}, &conn); err != nil {
			continue
		}
		if connType == "" || conn.Spec.Type == connType {
			return &conn, nil
		}
	}

	var list faberv1beta1.ConnectorList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("trigger: list connectors in %s: %w", namespace, err)
	}
	var fallback *faberv1beta1.Connector
	for i := range list.Items {
		c := &list.Items[i]
		if connType != "" && c.Spec.Type != connType {
			continue
		}
		if c.Spec.Default {
			return c, nil
		}
		if fallback == nil {
			fallback = c
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	return nil, fmt.Errorf("trigger: no %s Connector found in namespace %q", connType, namespace)
}
