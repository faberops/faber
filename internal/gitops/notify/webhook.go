package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

// WebhookConfig configures the generic JSON webhook notification sink.
type WebhookConfig struct {
	Name        string
	URL         string
	BearerToken string
	HMACSecret  string
	HTTPClient  *http.Client
}

// WebhookSink POSTs structured Notification JSON payloads with optional Bearer
// authorization or HMAC-SHA256 signature headers.
type WebhookSink struct {
	name        string
	url         string
	bearerToken string
	hmacSecret  string
	httpClient  *http.Client
}

// NewWebhookSink constructs a WebhookSink.
func NewWebhookSink(cfg WebhookConfig) (*WebhookSink, error) {
	endpoint := strings.TrimSpace(cfg.URL)
	if endpoint == "" {
		return nil, fmt.Errorf("notify: webhook URL is required")
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = string(faberv1alpha1.NotificationTargetWebhook)
	}
	return &WebhookSink{
		name:        name,
		url:         endpoint,
		bearerToken: strings.TrimSpace(cfg.BearerToken),
		hmacSecret:  strings.TrimSpace(cfg.HMACSecret),
		httpClient:  cfg.HTTPClient,
	}, nil
}

// Name returns the configured sink name.
func (s *WebhookSink) Name() string {
	return s.name
}

// Type returns NotificationTargetWebhook.
func (s *WebhookSink) Type() faberv1alpha1.NotificationTargetType {
	return faberv1alpha1.NotificationTargetWebhook
}

// Send POSTs msg as structured JSON to the configured webhook endpoint.
func (s *WebhookSink) Send(ctx context.Context, msg Notification) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("notify: marshal webhook payload for %s: %w", s.name, err)
	}
	headers := make(map[string]string, 2)
	if s.bearerToken != "" {
		headers["Authorization"] = "Bearer " + s.bearerToken
	}
	if s.hmacSecret != "" {
		headers[SignatureHeader256] = ComputeHMACSHA256(s.hmacSecret, body)
	}
	return doBoundedJSONRequest(
		ctx,
		s.httpClient,
		http.MethodPost,
		s.url,
		body,
		headers,
		s.name,
		s.bearerToken,
		s.hmacSecret,
	)
}
