package connector

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// Canonical normalized alert status values.
const (
	AlertStatusFiring   = "firing"
	AlertStatusResolved = "resolved"
)

// Canonical alert source names matching ConnectorType identifiers.
const (
	SourceAlertmanager = "alertmanager"
	SourceGrafana      = "grafana"
	SourcePagerDuty    = "pagerduty"
	SourceHubble       = "hubble"
	SourceTetragon     = "tetragon"
)

// Canonical normalized severity values.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"
)

// AlertEnvelope is the canonical normalized alert and telemetry schema produced
// by all Faber v2 alert and eBPF connectors before CEL matching or LLM triage.
type AlertEnvelope struct {
	Source      string            `json:"source"`
	Fingerprint string            `json:"fingerprint"`
	Severity    string            `json:"severity"`
	Status      string            `json:"status"`
	Title       string            `json:"title"`
	Summary     string            `json:"summary"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Workload    string            `json:"workload,omitempty"`
	Namespace   string            `json:"namespace,omitempty"`
	StartsAt    time.Time         `json:"startsAt,omitempty"`
	ExternalURL string            `json:"externalURL,omitempty"`
	Raw         json.RawMessage   `json:"raw,omitempty"`
}

// Validate checks that e satisfies the normalized AlertEnvelope contract.
func (e AlertEnvelope) Validate() error {
	if strings.TrimSpace(e.Source) == "" {
		return errors.New("connector: alert envelope source is required")
	}
	if strings.TrimSpace(e.Fingerprint) == "" {
		return errors.New("connector: alert envelope fingerprint is required")
	}
	switch e.Status {
	case AlertStatusFiring, AlertStatusResolved:
	default:
		return fmt.Errorf("connector: invalid alert status %q (expected firing or resolved)", e.Status)
	}
	if strings.TrimSpace(e.Title) == "" {
		return errors.New("connector: alert envelope title is required")
	}
	return nil
}

// DedupeKey returns a deterministic deduplication key derived from source,
// namespace/workload, and fingerprint.
func (e AlertEnvelope) DedupeKey() string {
	src := strings.ToLower(strings.TrimSpace(e.Source))
	fp := strings.TrimSpace(e.Fingerprint)
	ns := strings.TrimSpace(e.Namespace)
	wl := strings.TrimSpace(e.Workload)
	switch {
	case ns != "" && wl != "" && fp != "":
		return fmt.Sprintf("%s:%s/%s:%s", src, ns, wl, fp)
	case wl != "" && fp != "":
		return fmt.Sprintf("%s:%s:%s", src, wl, fp)
	case fp != "":
		return fmt.Sprintf("%s:%s", src, fp)
	default:
		return src
	}
}

// ToMap converts e into a JSON-compatible map for CEL evaluation and run input serialization.
func (e AlertEnvelope) ToMap() map[string]any {
	out := map[string]any{
		"source":      e.Source,
		"fingerprint": e.Fingerprint,
		"severity":    e.Severity,
		"status":      e.Status,
		"title":       e.Title,
		"summary":     e.Summary,
		"dedupeKey":   e.DedupeKey(),
	}
	if len(e.Labels) > 0 {
		lbls := make(map[string]any, len(e.Labels))
		for k, v := range e.Labels {
			lbls[k] = v
		}
		out["labels"] = lbls
	} else {
		out["labels"] = map[string]any{}
	}
	if len(e.Annotations) > 0 {
		anns := make(map[string]any, len(e.Annotations))
		for k, v := range e.Annotations {
			anns[k] = v
		}
		out["annotations"] = anns
	} else {
		out["annotations"] = map[string]any{}
	}
	if e.Workload != "" {
		out["workload"] = e.Workload
	}
	if e.Namespace != "" {
		out["namespace"] = e.Namespace
	}
	if !e.StartsAt.IsZero() {
		out["startsAt"] = e.StartsAt.UTC().Format(time.RFC3339Nano)
	}
	if e.ExternalURL != "" {
		out["externalURL"] = e.ExternalURL
	}
	return out
}

// NormalizeStatus maps provider-specific status values into firing or resolved.
func NormalizeStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "resolved", "ok", "normal", "closed", "recovered", "incident.resolved":
		return AlertStatusResolved
	default:
		return AlertStatusFiring
	}
}

// NormalizeSeverity maps provider-specific severity or urgency strings into
// critical, high, warning, or info.
func NormalizeSeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "crit", "sev1", "p1", "emergency", "fatal", "page":
		return SeverityCritical
	case "high", "error", "err", "sev2", "p2", "major":
		return SeverityHigh
	case "warning", "warn", "medium", "sev3", "p3", "minor":
		return SeverityWarning
	case "info", "informational", "low", "sev4", "p4", "debug", "none":
		return SeverityInfo
	default:
		return SeverityWarning
	}
}

// InferWorkloadAndNamespace extracts Kubernetes workload and namespace names
// from alert labels and annotations using common Kubernetes and Prometheus conventions.
func InferWorkloadAndNamespace(labels, annotations map[string]string) (workload, namespace string) {
	namespace = firstNonEmptyLookup(labels,
		"namespace",
		"exported_namespace",
		"kubernetes_namespace",
		"k8s_namespace_name",
		"destination_namespace",
		"source_namespace",
	)
	if namespace == "" {
		namespace = firstNonEmptyLookup(annotations,
			"namespace",
			"kubernetes_namespace",
			"k8s_namespace_name",
		)
	}

	workload = firstNonEmptyLookup(labels,
		"workload",
		"deployment",
		"statefulset",
		"daemonset",
		"cronjob",
		"job_name",
		"helmrelease",
		"application",
		"pod",
		"exported_pod",
		"service",
		"app",
		"app_kubernetes_io_name",
		"app.kubernetes.io/name",
		"k8s_deployment_name",
		"k8s_pod_name",
		"destination_workload",
		"source_workload",
	)
	if workload == "" {
		workload = firstNonEmptyLookup(annotations,
			"workload",
			"deployment",
			"statefulset",
			"daemonset",
			"pod",
			"service",
		)
	}
	return workload, namespace
}

// ComputeFingerprint derives a deterministic 16-byte hex SHA-256 fingerprint
// over sorted key parts when an upstream alert omits a native fingerprint.
func ComputeFingerprint(source string, parts ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(source))))
	for _, p := range parts {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.TrimSpace(p)))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// ComputeMapFingerprint hashes a source name and sorted map entries into a
// deterministic fingerprint.
func ComputeMapFingerprint(source string, labels map[string]string, extra ...string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys)*2+len(extra))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	parts = append(parts, extra...)
	return ComputeFingerprint(source, parts...)
}

// ParseWebhookPayload normalizes an incoming webhook payload using the explicit
// ConnectorType when provided, or auto-detecting Alertmanager, Grafana Alerting,
// PagerDuty v3, or Tetragon payloads when connectorType is empty or generic webhook.
// Returns (envelopes, matched, err). When matched is false, the caller should
// treat the payload as a generic webhook event.
func ParseWebhookPayload(
	connectorType faberv1beta1.ConnectorType,
	headers http.Header,
	body []byte,
) ([]AlertEnvelope, bool, error) {
	switch connectorType {
	case faberv1beta1.ConnectorTypeAlertmanager:
		envs, err := ParseAlertmanagerWebhook(body)
		return envs, true, err
	case faberv1beta1.ConnectorTypeGrafana:
		envs, err := ParseGrafanaWebhook(body)
		return envs, true, err
	case faberv1beta1.ConnectorTypePagerDuty:
		envs, err := ParsePagerDutyWebhook(body)
		return envs, true, err
	case faberv1beta1.ConnectorTypeTetragon:
		envs, err := ParseTetragonEvents(body)
		return envs, true, err
	}

	detected := DetectWebhookSource(headers, body)
	switch detected {
	case SourceAlertmanager:
		envs, err := ParseAlertmanagerWebhook(body)
		return envs, true, err
	case SourceGrafana:
		envs, err := ParseGrafanaWebhook(body)
		return envs, true, err
	case SourcePagerDuty:
		envs, err := ParsePagerDutyWebhook(body)
		return envs, true, err
	case SourceTetragon:
		envs, err := ParseTetragonEvents(body)
		return envs, true, err
	default:
		return nil, false, nil
	}
}

// DetectWebhookSource inspects HTTP headers and top-level JSON structure to
// identify Alertmanager, Grafana Alerting, PagerDuty v3, or Tetragon payloads.
func DetectWebhookSource(headers http.Header, body []byte) string {
	if headers != nil {
		if strings.TrimSpace(headers.Get("X-PagerDuty-Signature")) != "" {
			return SourcePagerDuty
		}
		ua := strings.ToLower(strings.TrimSpace(headers.Get("User-Agent")))
		if strings.Contains(ua, "alertmanager") {
			return SourceAlertmanager
		}
		if strings.Contains(ua, "grafana") {
			return SourceGrafana
		}
		if strings.Contains(ua, "pagerduty") {
			return SourcePagerDuty
		}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || len(top) == 0 {
		return ""
	}

	// PagerDuty v3 webhook always wraps an "event" object with "event_type" and "data".
	if rawEv, ok := top["event"]; ok {
		var pdEv struct {
			EventType string          `json:"event_type"`
			Data      json.RawMessage `json:"data"`
		}
		if json.Unmarshal(rawEv, &pdEv) == nil && strings.TrimSpace(pdEv.EventType) != "" && len(pdEv.Data) > 0 {
			return SourcePagerDuty
		}
	}

	// Tetragon JSON event contains one of the well-known kernel event keys.
	if _, ok := top["process_exec"]; ok {
		return SourceTetragon
	}
	if _, ok := top["process_kprobe"]; ok {
		return SourceTetragon
	}
	if _, ok := top["process_tracepoint"]; ok {
		return SourceTetragon
	}
	if _, ok := top["process_lsm"]; ok {
		return SourceTetragon
	}
	if _, ok := top["process_exit"]; ok {
		return SourceTetragon
	}

	// Grafana Unified Alerting vs Alertmanager share "alerts[]".
	// Grafana sets orgId, state, title, or ruleUrl/dashboardURL inside alerts.
	if _, hasAlerts := top["alerts"]; hasAlerts {
		if _, hasOrgID := top["orgId"]; hasOrgID {
			return SourceGrafana
		}
		if _, hasState := top["state"]; hasState {
			return SourceGrafana
		}
		if _, hasTitle := top["title"]; hasTitle {
			if _, hasMsg := top["message"]; hasMsg {
				return SourceGrafana
			}
		}
		if _, hasGroupKey := top["groupKey"]; hasGroupKey {
			return SourceAlertmanager
		}
		if _, hasReceiver := top["receiver"]; hasReceiver {
			return SourceAlertmanager
		}
		if _, hasVersion := top["version"]; hasVersion {
			return SourceAlertmanager
		}
	}

	// Classic Grafana alerting payload carries ruleName + state.
	if _, hasRuleName := top["ruleName"]; hasRuleName {
		if _, hasState := top["state"]; hasState {
			return SourceGrafana
		}
	}

	return ""
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return map[string]string{}
	}
	dst := make(map[string]string, len(src))
	maps.Copy(dst, src)
	return dst
}

func mergeStringMaps(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		if tk := strings.TrimSpace(k); tk != "" {
			out[tk] = strings.TrimSpace(v)
		}
	}
	for k, v := range overlay {
		if tk := strings.TrimSpace(k); tk != "" {
			out[tk] = strings.TrimSpace(v)
		}
	}
	return out
}

func firstNonEmptyLookup(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseFlexibleTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0001-01-01T00:00:00Z" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
