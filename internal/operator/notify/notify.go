// Package notify implements outbound notification sinks (Generic JSON Webhook,
// Matrix Client-Server v3, Slack, Discord and Apprise) and a multi-target router
// with SecretKeyRef resolution and Prometheus metrics.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultHTTPTimeout caps outbound notification HTTP requests.
	DefaultHTTPTimeout = 10 * time.Second
	// SignatureHeader256 is the HTTP header carrying the HMAC-SHA256 signature for JSON webhooks.
	SignatureHeader256 = "X-Faber-Signature-256"

	maxDrainBytes = 64 * 1024
	userAgent     = "faber-controller"
)

// SinkType classifies the concrete notification delivery protocol.
type SinkType string

// Supported notification sink protocol types.
const (
	SinkTypeWebhook SinkType = "webhook"
	SinkTypeMatrix  SinkType = "matrix"
	SinkTypeSlack   SinkType = "slack"
	SinkTypeDiscord SinkType = "discord"
	SinkTypeApprise SinkType = "apprise"
)

// Event name constants for lifecycle and route notifications.
const (
	EventWaitingApproval = "waiting_approval"
	EventCircuitOpen     = "circuit_open"
	EventPROpened        = "pr_opened"
	EventPRMergeBlocked  = "pr_merge_blocked"
	EventFailed          = "failed"
	EventNotify          = "notify"
)

// Notification is the structured payload delivered by all notification sinks.
type Notification struct {
	Event     string         `json:"event"`
	Policy    string         `json:"policy"`
	Namespace string         `json:"namespace,omitempty"`
	RunName   string         `json:"runName,omitempty"`
	RunID     string         `json:"runId,omitempty"`
	RunURL    string         `json:"runUrl,omitempty"`
	Summary   string         `json:"summary"`
	Details   map[string]any `json:"details,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

// Sink delivers a single formatted notification to one concrete destination.
type Sink interface {
	Name() string
	Type() SinkType
	Send(ctx context.Context, msg Notification) error
}

// BuildRunURL constructs the Proba hash route for a run under publicURL.
func BuildRunURL(publicURL, runID string) string {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	id := strings.TrimSpace(runID)
	u, err := url.Parse(base)
	if id == "" || err != nil || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" ||
		strings.EqualFold(u.Hostname(), "faber.example.com") {
		return ""
	}
	return base + "/#/runs?run=" + url.QueryEscape(id)
}

// ComputeHMACSHA256 computes the sha256=<hex> HMAC signature for payload using secret.
func ComputeHMACSHA256(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	if _, err := mac.Write(payload); err != nil {
		return ""
	}
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMACSHA256 verifies a sha256=<hex> HMAC-SHA256 signature in constant time.
func VerifyHMACSHA256(secret string, payload []byte, signature string) bool {
	if secret == "" || signature == "" {
		return false
	}
	expected := ComputeHMACSHA256(secret, payload)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(signature)))
}

func resolveHTTPClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return &http.Client{Timeout: DefaultHTTPTimeout}
}

func doBoundedJSONRequest(
	ctx context.Context,
	hc *http.Client,
	method string,
	endpoint string,
	body []byte,
	headers map[string]string,
	sinkName string,
	secretsToRedact ...string,
) (retErr error) {
	if strings.TrimSpace(endpoint) == "" {
		return fmt.Errorf("notify: %s endpoint URL is empty", sinkName)
	}
	client := resolveHTTPClient(hc)
	reqCtx, cancel := context.WithTimeout(ctx, DefaultHTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return sanitizeError(fmt.Errorf("notify: build request for %s: %w", sinkName, err), secretsToRedact...)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	// #nosec G704 -- notification endpoints are explicitly configured by cluster operators via CRD or flags
	resp, err := client.Do(req)
	if err != nil {
		return sanitizeError(fmt.Errorf("notify: send to %s: %w", sinkName, err), secretsToRedact...)
	}
	defer func() {
		_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		closeErr := resp.Body.Close()
		if retErr == nil {
			if copyErr != nil {
				retErr = fmt.Errorf("notify: drain response for %s: %w", sinkName, copyErr)
			} else if closeErr != nil {
				retErr = fmt.Errorf("notify: close response for %s: %w", sinkName, closeErr)
			}
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notify: sink %s returned HTTP %d", sinkName, resp.StatusCode)
	}
	return nil
}

// sanitizeError ensures no credential material or secret webhook URL ever leaks
// into returned error messages or structured logs.
func sanitizeError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := redactURL(urlErr.URL)
		inner := redactSecrets(urlErr.Err.Error(), secrets...)
		return fmt.Errorf("%s %s: %s", urlErr.Op, safeURL, inner)
	}
	msg := redactSecrets(err.Error(), secrets...)
	return errors.New(msg)
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[REDACTED_URL]"
	}
	return fmt.Sprintf("%s://%s/[REDACTED]", u.Scheme, u.Host)
}

func redactSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[REDACTED]")
	}
	return out
}

func notificationHeadline(msg Notification) string {
	eventLabel := eventDisplayTitle(msg.Event)
	if msg.Policy != "" {
		return fmt.Sprintf("%s: %s", eventLabel, msg.Policy)
	}
	return eventLabel
}

func eventDisplayTitle(event string) string {
	switch event {
	case EventWaitingApproval:
		return "Approval required"
	case EventCircuitOpen:
		return "Circuit breaker open"
	case EventPROpened:
		return "Pull request opened"
	case EventPRMergeBlocked:
		return "Approved pull request merge blocked"
	case EventFailed:
		return "Remediation run failed"
	case EventNotify:
		return "Policy notification"
	default:
		if event == "" {
			return "Notification"
		}
		return event
	}
}

func sortedDetailKeys(details map[string]any) []string {
	if len(details) == 0 {
		return nil
	}
	keys := make([]string, 0, len(details))
	for k := range details {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatDetailValue(v any) string {
	if v == nil {
		return ""
	}
	switch typed := v.(type) {
	case string:
		return strings.TrimSpace(typed)
	case []string:
		return strings.Join(typed, ", ")
	default:
		return fmt.Sprintf("%v", typed)
	}
}
