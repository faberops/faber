package connector

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultPagerDutyEventsV2URL is the PagerDuty Events API v2 enqueue endpoint.
	DefaultPagerDutyEventsV2URL = "https://events.pagerduty.com/v2/enqueue"
	// DefaultPagerDutyAPIURL is the PagerDuty REST API base URL for incident notes.
	DefaultPagerDutyAPIURL = "https://api.pagerduty.com"
	// HeaderPagerDutySignature is the PagerDuty v3 webhook HMAC-SHA256 signature header.
	HeaderPagerDutySignature = "X-PagerDuty-Signature"

	defaultPagerDutyHTTPTimeout = 10 * time.Second
	maxPagerDutyResponseBytes   = 64 * 1024
)

type pagerDutyV3Webhook struct {
	Event pagerDutyV3Event `json:"event"`
}

type pagerDutyV3Event struct {
	ID         string          `json:"id"`
	EventType  string          `json:"event_type"`
	OccurredAt string          `json:"occurred_at"`
	Data       pagerDutyV3Data `json:"data"`
}

type pagerDutyV3Data struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Number   int               `json:"number"`
	Status   string            `json:"status"`
	Title    string            `json:"title"`
	Urgency  string            `json:"urgency"`
	HTMLURL  string            `json:"html_url"`
	SelfURL  string            `json:"self"`
	Service  *pagerDutyRef     `json:"service"`
	Priority *pagerDutyRef     `json:"priority"`
	Body     *pagerDutyBody    `json:"body"`
	Details  map[string]any    `json:"details"`
	Labels   map[string]string `json:"labels"`
}

type pagerDutyRef struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	HTMLURL string `json:"html_url"`
}

type pagerDutyBody struct {
	Details map[string]any `json:"details"`
}

// VerifyPagerDutySignature verifies the X-PagerDuty-Signature header (comma-separated
// v1=<hex> HMAC-SHA256 signatures over the raw body) in constant time.
func VerifyPagerDutySignature(secret []byte, signatureHeader string, body []byte) error {
	if len(secret) == 0 {
		return errors.New("connector: pagerduty signing secret is empty")
	}
	raw := strings.TrimSpace(signatureHeader)
	if raw == "" {
		return errors.New("connector: missing X-PagerDuty-Signature header")
	}

	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)

	for _, part := range strings.Split(raw, ",") {
		token := strings.TrimSpace(part)
		hexSig, ok := strings.CutPrefix(token, "v1=")
		if !ok {
			continue
		}
		provided, err := hex.DecodeString(strings.TrimSpace(hexSig))
		if err != nil {
			continue
		}
		if hmac.Equal(provided, expected) {
			return nil
		}
	}
	return errors.New("connector: invalid pagerduty webhook signature")
}

// ParsePagerDutyWebhook parses a PagerDuty Webhooks v3 payload into normalized
// AlertEnvelope records.
func ParsePagerDutyWebhook(body []byte) ([]AlertEnvelope, error) {
	var payload pagerDutyV3Webhook
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("connector: parse pagerduty webhook: %w", err)
	}
	ev := payload.Event
	if strings.TrimSpace(ev.EventType) == "" {
		return nil, errors.New("connector: pagerduty webhook missing event.event_type")
	}
	data := ev.Data
	if strings.TrimSpace(data.ID) == "" && strings.TrimSpace(data.Title) == "" {
		return nil, errors.New("connector: pagerduty webhook missing event.data")
	}

	labels := cloneStringMap(data.Labels)
	annotations := map[string]string{
		"event_type": strings.TrimSpace(ev.EventType),
	}
	if data.ID != "" {
		labels["incident_id"] = strings.TrimSpace(data.ID)
	}
	if data.Service != nil && strings.TrimSpace(data.Service.Summary) != "" {
		labels["service"] = strings.TrimSpace(data.Service.Summary)
	}
	if data.Urgency != "" {
		labels["urgency"] = strings.TrimSpace(data.Urgency)
	}
	if data.Priority != nil && strings.TrimSpace(data.Priority.Summary) != "" {
		labels["priority"] = strings.TrimSpace(data.Priority.Summary)
	}

	details := data.Details
	if len(details) == 0 && data.Body != nil {
		details = data.Body.Details
	}
	for k, v := range details {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			if labels[k] == "" {
				labels[k] = strings.TrimSpace(s)
			}
			annotations[k] = strings.TrimSpace(s)
		}
	}

	status := NormalizeStatus(firstNonEmpty(data.Status, ev.EventType))
	if strings.EqualFold(strings.TrimSpace(ev.EventType), "incident.resolved") {
		status = AlertStatusResolved
	}

	sevRaw := ""
	if data.Priority != nil {
		sevRaw = data.Priority.Summary
	}
	if sevRaw == "" {
		switch strings.ToLower(strings.TrimSpace(data.Urgency)) {
		case "high":
			sevRaw = SeverityHigh
		case "low":
			sevRaw = SeverityInfo
		default:
			sevRaw = SeverityWarning
		}
	}
	severity := NormalizeSeverity(sevRaw)

	title := firstNonEmpty(data.Title, fmt.Sprintf("PagerDuty incident %s", data.ID))
	summary := firstNonEmpty(annotations["summary"], annotations["description"], title)
	workload, namespace := InferWorkloadAndNamespace(labels, annotations)

	fp := firstNonEmpty(strings.TrimSpace(data.ID), strings.TrimSpace(ev.ID))
	if fp == "" {
		fp = ComputeMapFingerprint(SourcePagerDuty, labels, title)
	}

	env := AlertEnvelope{
		Source:      SourcePagerDuty,
		Fingerprint: fp,
		Severity:    severity,
		Status:      status,
		Title:       title,
		Summary:     summary,
		Labels:      labels,
		Annotations: annotations,
		Workload:    workload,
		Namespace:   namespace,
		StartsAt:    parseFlexibleTime(ev.OccurredAt),
		ExternalURL: firstNonEmpty(data.HTMLURL, data.SelfURL),
		Raw:         append([]byte(nil), body...),
	}
	if err := env.Validate(); err != nil {
		return nil, fmt.Errorf("connector: pagerduty event: %w", err)
	}
	return []AlertEnvelope{env}, nil
}

// PagerDutyEventV2 represents a PagerDuty Events API v2 payload.
type PagerDutyEventV2 struct {
	RoutingKey  string                  `json:"routing_key"`
	EventAction string                  `json:"event_action"` // trigger, acknowledge, resolve
	DedupKey    string                  `json:"dedup_key,omitempty"`
	Payload     PagerDutyEventV2Payload `json:"payload"`
}

// PagerDutyEventV2Payload carries structured event details for Events API v2.
type PagerDutyEventV2Payload struct {
	Summary       string         `json:"summary"`
	Source        string         `json:"source"`
	Severity      string         `json:"severity"` // critical, error, warning, info
	Timestamp     string         `json:"timestamp,omitempty"`
	Component     string         `json:"component,omitempty"`
	Group         string         `json:"group,omitempty"`
	Class         string         `json:"class,omitempty"`
	CustomDetails map[string]any `json:"custom_details,omitempty"`
}

// PagerDutyEventResponse captures the PagerDuty Events API v2 response.
type PagerDutyEventResponse struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	DedupKey string `json:"dedup_key"`
}

// PagerDutyClientConfig configures a PagerDutyClient for Events v2 and incident notes.
type PagerDutyClientConfig struct {
	EventsURL  string
	APIURL     string
	RoutingKey string
	APIToken   string
	FromEmail  string
	HTTPClient *http.Client
}

// PagerDutyClient sends PagerDuty Events v2 updates and posts incident notes.
type PagerDutyClient struct {
	eventsURL  string
	apiURL     string
	routingKey string
	apiToken   string
	fromEmail  string
	httpClient *http.Client
}

// NewPagerDutyClient creates a PagerDutyClient with safe defaults.
func NewPagerDutyClient(cfg PagerDutyClientConfig) *PagerDutyClient {
	eventsURL := strings.TrimSpace(cfg.EventsURL)
	if eventsURL == "" {
		eventsURL = DefaultPagerDutyEventsV2URL
	}
	apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if apiURL == "" {
		apiURL = DefaultPagerDutyAPIURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultPagerDutyHTTPTimeout}
	}
	return &PagerDutyClient{
		eventsURL:  eventsURL,
		apiURL:     apiURL,
		routingKey: strings.TrimSpace(cfg.RoutingKey),
		apiToken:   strings.TrimSpace(cfg.APIToken),
		fromEmail:  strings.TrimSpace(cfg.FromEmail),
		httpClient: hc,
	}
}

// EnqueueEvent sends a trigger, acknowledge, or resolve event to PagerDuty Events API v2.
func (c *PagerDutyClient) EnqueueEvent(ctx context.Context, ev PagerDutyEventV2) (*PagerDutyEventResponse, error) {
	if strings.TrimSpace(ev.RoutingKey) == "" {
		ev.RoutingKey = c.routingKey
	}
	if strings.TrimSpace(ev.RoutingKey) == "" {
		return nil, errors.New("connector: pagerduty routing_key is required")
	}
	action := strings.ToLower(strings.TrimSpace(ev.EventAction))
	switch action {
	case "trigger", "acknowledge", "resolve":
		ev.EventAction = action
	default:
		return nil, fmt.Errorf("connector: invalid pagerduty event_action %q", ev.EventAction)
	}
	if action == "trigger" {
		if strings.TrimSpace(ev.Payload.Summary) == "" {
			return nil, errors.New("connector: pagerduty trigger payload.summary is required")
		}
		if strings.TrimSpace(ev.Payload.Source) == "" {
			ev.Payload.Source = "faber"
		}
		ev.Payload.Severity = pagerDutyEventsSeverity(ev.Payload.Severity)
	}

	rawBody, err := json.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("connector: marshal pagerduty event v2: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.eventsURL, bytes.NewReader(rawBody))
	if err != nil {
		return nil, fmt.Errorf("connector: create pagerduty event request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connector: pagerduty events v2 request failed: %w", err)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPagerDutyResponseBytes))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("connector: read pagerduty events v2 response: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("connector: close pagerduty events v2 response: %w", closeErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("connector: pagerduty events v2 returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed PagerDutyEventResponse
	if len(bytes.TrimSpace(respBody)) > 0 {
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return nil, fmt.Errorf("connector: decode pagerduty events v2 response: %w", err)
		}
	}
	return &parsed, nil
}

// AddIncidentNote posts an investigation brief or status note to a PagerDuty incident.
func (c *PagerDutyClient) AddIncidentNote(ctx context.Context, incidentID, fromEmail, content string) error {
	id := strings.TrimSpace(incidentID)
	if id == "" {
		return errors.New("connector: pagerduty incidentID is required")
	}
	if c.apiToken == "" {
		return errors.New("connector: pagerduty api token is required for incident notes")
	}
	from := firstNonEmpty(fromEmail, c.fromEmail)
	if from == "" {
		return errors.New("connector: pagerduty From email header is required for incident notes")
	}
	bodyText := strings.TrimSpace(content)
	if bodyText == "" {
		return errors.New("connector: pagerduty incident note content is required")
	}

	endpoint := fmt.Sprintf("%s/incidents/%s/notes", c.apiURL, url.PathEscape(id))
	payload := map[string]any{
		"note": map[string]string{
			"content": bodyText,
		},
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("connector: marshal pagerduty incident note: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return fmt.Errorf("connector: create pagerduty note request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")
	req.Header.Set("Authorization", "Token token="+c.apiToken)
	req.Header.Set("From", from)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("connector: pagerduty incident note request failed: %w", err)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPagerDutyResponseBytes))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("connector: read pagerduty incident note response: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("connector: close pagerduty incident note response: %w", closeErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("connector: pagerduty incident note returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func pagerDutyEventsSeverity(raw string) string {
	switch NormalizeSeverity(raw) {
	case SeverityCritical:
		return "critical"
	case SeverityHigh:
		return "error"
	case SeverityInfo:
		return "info"
	default:
		return "warning"
	}
}
