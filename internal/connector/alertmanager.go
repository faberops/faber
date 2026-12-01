package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type alertmanagerPayload struct {
	Version           string              `json:"version"`
	GroupKey          string              `json:"groupKey"`
	Receiver          string              `json:"receiver"`
	Status            string              `json:"status"`
	ExternalURL       string              `json:"externalURL"`
	GroupLabels       map[string]string   `json:"groupLabels"`
	CommonLabels      map[string]string   `json:"commonLabels"`
	CommonAnnotations map[string]string   `json:"commonAnnotations"`
	Alerts            []alertmanagerAlert `json:"alerts"`
}

type alertmanagerAlert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// ParseAlertmanagerWebhook parses a Prometheus Alertmanager webhook JSON body
// into normalized AlertEnvelope records.
func ParseAlertmanagerWebhook(body []byte) ([]AlertEnvelope, error) {
	var payload alertmanagerPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("connector: parse alertmanager webhook: %w", err)
	}
	if len(payload.Alerts) == 0 {
		return nil, errors.New("connector: alertmanager webhook contains no alerts")
	}

	envelopes := make([]AlertEnvelope, 0, len(payload.Alerts))
	for i, alert := range payload.Alerts {
		labels := mergeStringMaps(payload.CommonLabels, alert.Labels)
		annotations := mergeStringMaps(payload.CommonAnnotations, alert.Annotations)
		if payload.Receiver != "" && labels["receiver"] == "" {
			labels["receiver"] = strings.TrimSpace(payload.Receiver)
		}

		status := NormalizeStatus(firstNonEmpty(alert.Status, payload.Status))
		severity := NormalizeSeverity(firstNonEmpty(labels["severity"], annotations["severity"]))
		alertName := firstNonEmpty(labels["alertname"], payload.GroupLabels["alertname"], fmt.Sprintf("alertmanager-alert-%d", i+1))
		title := firstNonEmpty(annotations["summary"], alertName)
		summary := firstNonEmpty(annotations["description"], annotations["message"], annotations["summary"], alertName)
		workload, namespace := InferWorkloadAndNamespace(labels, annotations)

		fp := strings.TrimSpace(alert.Fingerprint)
		if fp == "" {
			fp = ComputeMapFingerprint(SourceAlertmanager, labels, alertName)
		}

		rawAlert, marshalErr := json.Marshal(alert)
		if marshalErr != nil {
			rawAlert = append([]byte(nil), body...)
		}

		env := AlertEnvelope{
			Source:      SourceAlertmanager,
			Fingerprint: fp,
			Severity:    severity,
			Status:      status,
			Title:       title,
			Summary:     summary,
			Labels:      labels,
			Annotations: annotations,
			Workload:    workload,
			Namespace:   namespace,
			StartsAt:    parseFlexibleTime(alert.StartsAt),
			ExternalURL: firstNonEmpty(alert.GeneratorURL, payload.ExternalURL),
			Raw:         rawAlert,
		}
		if err := env.Validate(); err != nil {
			return nil, fmt.Errorf("connector: alertmanager alert[%d]: %w", i, err)
		}
		envelopes = append(envelopes, env)
	}

	return envelopes, nil
}
