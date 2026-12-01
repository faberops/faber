package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type grafanaPayload struct {
	Receiver          string            `json:"receiver"`
	Status            string            `json:"status"`
	State             string            `json:"state"`
	OrgID             int64             `json:"orgId"`
	Title             string            `json:"title"`
	Message           string            `json:"message"`
	ExternalURL       string            `json:"externalURL"`
	RuleName          string            `json:"ruleName"`
	RuleURL           string            `json:"ruleUrl"`
	Tags              map[string]string `json:"tags"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	Alerts            []grafanaAlert    `json:"alerts"`
}

type grafanaAlert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	DashboardURL string            `json:"dashboardURL"`
	PanelURL     string            `json:"panelURL"`
	Fingerprint  string            `json:"fingerprint"`
	ValueString  string            `json:"valueString"`
}

// ParseGrafanaWebhook parses both Grafana Unified Alerting webhooks and legacy
// Grafana alert notification payloads into normalized AlertEnvelope records.
func ParseGrafanaWebhook(body []byte) ([]AlertEnvelope, error) {
	var payload grafanaPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("connector: parse grafana webhook: %w", err)
	}

	// Unified Alerting webhook path.
	if len(payload.Alerts) > 0 {
		envelopes := make([]AlertEnvelope, 0, len(payload.Alerts))
		for i, alert := range payload.Alerts {
			labels := mergeStringMaps(payload.CommonLabels, alert.Labels)
			annotations := mergeStringMaps(payload.CommonAnnotations, alert.Annotations)
			if payload.Receiver != "" && labels["receiver"] == "" {
				labels["receiver"] = strings.TrimSpace(payload.Receiver)
			}
			if alert.ValueString != "" && annotations["valueString"] == "" {
				annotations["valueString"] = strings.TrimSpace(alert.ValueString)
			}

			status := NormalizeStatus(firstNonEmpty(alert.Status, payload.Status, payload.State))
			severity := NormalizeSeverity(firstNonEmpty(labels["severity"], annotations["severity"]))
			ruleTitle := firstNonEmpty(
				annotations["summary"],
				labels["alertname"],
				payload.GroupLabels["alertname"],
				payload.Title,
				fmt.Sprintf("grafana-alert-%d", i+1),
			)
			summary := firstNonEmpty(
				annotations["description"],
				annotations["message"],
				payload.Message,
				annotations["summary"],
				ruleTitle,
			)
			workload, namespace := InferWorkloadAndNamespace(labels, annotations)

			fp := strings.TrimSpace(alert.Fingerprint)
			if fp == "" {
				fp = ComputeMapFingerprint(SourceGrafana, labels, ruleTitle)
			}

			rawAlert, marshalErr := json.Marshal(alert)
			if marshalErr != nil {
				rawAlert = append([]byte(nil), body...)
			}

			env := AlertEnvelope{
				Source:      SourceGrafana,
				Fingerprint: fp,
				Severity:    severity,
				Status:      status,
				Title:       ruleTitle,
				Summary:     summary,
				Labels:      labels,
				Annotations: annotations,
				Workload:    workload,
				Namespace:   namespace,
				StartsAt:    parseFlexibleTime(alert.StartsAt),
				ExternalURL: firstNonEmpty(alert.PanelURL, alert.DashboardURL, alert.GeneratorURL, payload.ExternalURL),
				Raw:         rawAlert,
			}
			if err := env.Validate(); err != nil {
				return nil, fmt.Errorf("connector: grafana alert[%d]: %w", i, err)
			}
			envelopes = append(envelopes, env)
		}
		return envelopes, nil
	}

	// Classic Grafana alert notification fallback.
	if strings.TrimSpace(payload.RuleName) == "" && strings.TrimSpace(payload.Title) == "" {
		return nil, errors.New("connector: grafana webhook contains no alerts or ruleName")
	}

	labels := cloneStringMap(payload.Tags)
	annotations := map[string]string{}
	if payload.Message != "" {
		annotations["message"] = strings.TrimSpace(payload.Message)
	}
	title := firstNonEmpty(payload.RuleName, payload.Title)
	summary := firstNonEmpty(payload.Message, title)
	workload, namespace := InferWorkloadAndNamespace(labels, annotations)

	env := AlertEnvelope{
		Source:      SourceGrafana,
		Fingerprint: ComputeMapFingerprint(SourceGrafana, labels, title),
		Severity:    NormalizeSeverity(labels["severity"]),
		Status:      NormalizeStatus(firstNonEmpty(payload.State, payload.Status)),
		Title:       title,
		Summary:     summary,
		Labels:      labels,
		Annotations: annotations,
		Workload:    workload,
		Namespace:   namespace,
		ExternalURL: firstNonEmpty(payload.RuleURL, payload.ExternalURL),
		Raw:         append([]byte(nil), body...),
	}
	if err := env.Validate(); err != nil {
		return nil, fmt.Errorf("connector: grafana classic alert: %w", err)
	}
	return []AlertEnvelope{env}, nil
}
