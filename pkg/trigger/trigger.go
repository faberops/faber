package trigger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultEventType is the default CloudEvents type emitted for application incidents.
	DefaultEventType = "dev.faberops.app.incident"
	// CloudEventsSpecVersion is the CloudEvents specification version emitted by Client.
	CloudEventsSpecVersion = "1.0"
	// CloudEventsContentType is the HTTP Content-Type for structured CloudEvents JSON.
	CloudEventsContentType = "application/cloudevents+json"
	// SignatureHeader256 is the HTTP header carrying the sha256=<hex> HMAC-SHA256 signature.
	SignatureHeader256 = "X-Faber-Signature-256"
	// PolicyHeader optionally advertises the target MaintenancePolicy name on outbound requests.
	PolicyHeader = "X-Faber-Policy"

	// SeverityInfo marks an informational application event.
	SeverityInfo = "info"
	// SeverityWarning marks a warning-level application incident.
	SeverityWarning = "warning"
	// SeverityCritical marks a critical application incident.
	SeverityCritical = "critical"

	// DefaultTimeout bounds each outbound HTTP attempt when ClientConfig.Timeout is zero.
	DefaultTimeout = 10 * time.Second
	// DefaultMaxRetries is the default number of retries on 429, 5xx, or transport errors.
	DefaultMaxRetries = 2
	// DefaultBaseBackoff is the default base duration for exponential retry backoff.
	DefaultBaseBackoff = 200 * time.Millisecond

	maxBackoff           = 5 * time.Second
	maxRetryAfter        = 30 * time.Second
	maxResponseBodyBytes = 64 * 1024
	maxErrorBodyBytes    = 512
	userAgent            = "faber-trigger-sdk/1.0"
)

var (
	// ErrInvalidConfig is returned when ClientConfig fails validation.
	ErrInvalidConfig = errors.New("trigger: invalid client configuration")
	// ErrInvalidEvent is returned when IncidentEvent fails validation.
	ErrInvalidEvent = errors.New("trigger: invalid incident event")
)

// HTTPError is returned when Faber responds with a non-2xx HTTP status.
type HTTPError struct {
	StatusCode int
	Body       string
	Attempts   int
}

// Error formats the HTTP failure status and attempt count.
func (e *HTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("trigger: webhook returned HTTP %d after %d attempt(s): %s", e.StatusCode, e.Attempts, e.Body)
	}
	return fmt.Sprintf("trigger: webhook returned HTTP %d after %d attempt(s)", e.StatusCode, e.Attempts)
}

// ClientConfig configures a CloudEvents trigger emitter Client.
type ClientConfig struct {
	// EndpointURL is the target Faber webhook endpoint URL (required, http or https).
	EndpointURL string
	// Policy is the optional target MaintenancePolicy name included in emitted events.
	Policy string
	// Source identifies the emitting service, for example "app://billing-api" (required).
	Source string
	// HMACSecret optionally signs the raw request body with HMAC-SHA256 in X-Faber-Signature-256.
	HMACSecret string
	// BearerToken optionally authenticates requests with an Authorization Bearer token.
	BearerToken string
	// HTTPClient optionally overrides the HTTP client used to dispatch requests.
	HTTPClient *http.Client
	// Timeout bounds each HTTP attempt (defaults to DefaultTimeout when zero).
	Timeout time.Duration
	// MaxRetries controls how many retries are attempted on 429, 5xx, or network errors.
	// Zero uses DefaultMaxRetries (2). Use a negative value to disable retries.
	MaxRetries int
	// BaseBackoff sets the initial exponential backoff delay (defaults to DefaultBaseBackoff when zero).
	BaseBackoff time.Duration
}

// IncidentEvent describes an application incident emitted as a CloudEvent v1.0.
type IncidentEvent struct {
	// Type overrides the CloudEvents type (defaults to DefaultEventType).
	Type string
	// ID overrides the CloudEvents event id (defaults to a random UUIDv4).
	ID string
	// Time overrides the CloudEvents timestamp (defaults to time.Now().UTC()).
	Time time.Time
	// Subject optionally identifies the affected resource, for example "deployment/billing-api".
	Subject string
	// DedupeKey optionally supplies a caller-chosen deduplication key.
	DedupeKey string
	// Severity must be "info", "warning", or "critical" (defaults to "warning" when empty).
	Severity string
	// Summary is a concise human-readable incident summary (required).
	Summary string
	// Component optionally names the failing subsystem or module.
	Component string
	// Error optionally carries the primary error string or message.
	Error string
	// Metadata optionally attaches structured key-value context to the event payload.
	Metadata map[string]any
}

// EmitResult describes a successful 2xx response from a Faber webhook endpoint.
type EmitResult struct {
	EventID    string
	StatusCode int
	Status     string
	RunName    string
	Namespace  string
	DedupeKey  string
	Reason     string
	Attempts   int
	Body       []byte
}

// Client emits structured CloudEvents v1.0 incident triggers to a Faber webhook endpoint.
type Client struct {
	endpointURL string
	policy      string
	source      string
	hmacSecret  string
	bearerToken string
	httpClient  *http.Client
	timeout     time.Duration
	maxRetries  int
	baseBackoff time.Duration
}

// NewClient validates cfg and constructs a Client ready to emit CloudEvents.
func NewClient(cfg ClientConfig) (*Client, error) {
	endpoint := strings.TrimSpace(cfg.EndpointURL)
	if endpoint == "" {
		return nil, fmt.Errorf("%w: endpoint URL is required", ErrInvalidConfig)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: parse endpoint URL: %w", ErrInvalidConfig, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: endpoint URL must be an absolute http or https URL", ErrInvalidConfig)
	}

	source := strings.TrimSpace(cfg.Source)
	if source == "" {
		return nil, fmt.Errorf("%w: source is required", ErrInvalidConfig)
	}

	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("%w: timeout must not be negative", ErrInvalidConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}

	if cfg.BaseBackoff < 0 {
		return nil, fmt.Errorf("%w: base backoff must not be negative", ErrInvalidConfig)
	}
	baseBackoff := cfg.BaseBackoff
	if baseBackoff == 0 {
		baseBackoff = DefaultBaseBackoff
	}

	maxRetries := cfg.MaxRetries
	switch {
	case maxRetries == 0:
		maxRetries = DefaultMaxRetries
	case maxRetries < 0:
		maxRetries = 0
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}

	return &Client{
		endpointURL: endpoint,
		policy:      strings.TrimSpace(cfg.Policy),
		source:      source,
		hmacSecret:  cfg.HMACSecret,
		bearerToken: cfg.BearerToken,
		httpClient:  hc,
		timeout:     timeout,
		maxRetries:  maxRetries,
		baseBackoff: baseBackoff,
	}, nil
}

// ComputeHMACSHA256 computes the sha256=<lowercase hex> HMAC-SHA256 signature
// matching Faber's webhook verifier for X-Faber-Signature-256.
func ComputeHMACSHA256(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	if _, err := mac.Write(payload); err != nil {
		return ""
	}
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type cloudEventEnvelope struct {
	SpecVersion     string            `json:"specversion"`
	Type            string            `json:"type"`
	Source          string            `json:"source"`
	ID              string            `json:"id"`
	Time            string            `json:"time"`
	Subject         string            `json:"subject,omitempty"`
	DataContentType string            `json:"datacontenttype"`
	FaberPolicy     string            `json:"faberpolicy,omitempty"`
	FaberDedupeKey  string            `json:"faberdedupekey,omitempty"`
	Data            incidentEventData `json:"data"`
}

type incidentEventData struct {
	Policy    string         `json:"policy,omitempty"`
	Subject   string         `json:"subject,omitempty"`
	DedupeKey string         `json:"dedupeKey,omitempty"`
	Severity  string         `json:"severity"`
	Summary   string         `json:"summary"`
	Component string         `json:"component,omitempty"`
	Error     string         `json:"error,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

type webhookResponse struct {
	Status    string `json:"status"`
	RunName   string `json:"runName"`
	Namespace string `json:"namespace"`
	DedupeKey string `json:"dedupeKey"`
	Reason    string `json:"reason"`
}

// Emit validates evt, encodes it as a CloudEvents v1.0 JSON payload, signs it
// when HMACSecret is configured, and sends it to Faber with bounded retries on
// transient 429, 5xx, and transport errors.
func (c *Client) Emit(ctx context.Context, evt IncidentEvent) (EmitResult, error) {
	if ctx == nil {
		return EmitResult{}, fmt.Errorf("%w: context is required", ErrInvalidEvent)
	}
	if err := ctx.Err(); err != nil {
		return EmitResult{}, err
	}

	payload, eventID, err := c.marshalEvent(evt)
	if err != nil {
		return EmitResult{}, err
	}

	var signature string
	if c.hmacSecret != "" {
		signature = ComputeHMACSHA256(c.hmacSecret, payload)
	}

	maxAttempts := c.maxRetries + 1
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res, retryable, retryAfter, attemptErr := c.doAttempt(ctx, payload, eventID, signature, attempt)
		if attemptErr == nil {
			return res, nil
		}
		lastErr = attemptErr
		if !retryable || attempt == maxAttempts {
			return EmitResult{}, lastErr
		}
		if ctx.Err() != nil {
			return EmitResult{}, ctx.Err()
		}
		delay := c.retryDelay(attempt-1, retryAfter)
		if err := sleepWithContext(ctx, delay); err != nil {
			return EmitResult{}, err
		}
	}

	return EmitResult{}, lastErr
}

func (c *Client) marshalEvent(evt IncidentEvent) ([]byte, string, error) {
	summary := strings.TrimSpace(evt.Summary)
	if summary == "" {
		return nil, "", fmt.Errorf("%w: summary is required", ErrInvalidEvent)
	}

	severity := strings.ToLower(strings.TrimSpace(evt.Severity))
	if severity == "" {
		severity = SeverityWarning
	}
	switch severity {
	case SeverityInfo, SeverityWarning, SeverityCritical:
	default:
		return nil, "", fmt.Errorf("%w: severity must be info, warning, or critical", ErrInvalidEvent)
	}

	evtType := strings.TrimSpace(evt.Type)
	if evtType == "" {
		evtType = DefaultEventType
	}

	eventID := strings.TrimSpace(evt.ID)
	if eventID == "" {
		var err error
		eventID, err = generateEventID()
		if err != nil {
			return nil, "", fmt.Errorf("trigger: generate event id: %w", err)
		}
	}

	evtTime := evt.Time.UTC()
	if evt.Time.IsZero() {
		evtTime = time.Now().UTC()
	}

	subject := strings.TrimSpace(evt.Subject)
	dedupeKey := strings.TrimSpace(evt.DedupeKey)

	envelope := cloudEventEnvelope{
		SpecVersion:     CloudEventsSpecVersion,
		Type:            evtType,
		Source:          c.source,
		ID:              eventID,
		Time:            evtTime.Format(time.RFC3339Nano),
		Subject:         subject,
		DataContentType: "application/json",
		FaberPolicy:     c.policy,
		FaberDedupeKey:  dedupeKey,
		Data: incidentEventData{
			Policy:    c.policy,
			Subject:   subject,
			DedupeKey: dedupeKey,
			Severity:  severity,
			Summary:   summary,
			Component: strings.TrimSpace(evt.Component),
			Error:     strings.TrimSpace(evt.Error),
			Metadata:  evt.Metadata,
		},
	}

	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, "", fmt.Errorf("%w: encode CloudEvent JSON: %w", ErrInvalidEvent, err)
	}
	return raw, eventID, nil
}

func (c *Client) doAttempt(
	ctx context.Context,
	payload []byte,
	eventID string,
	signature string,
	attempt int,
) (res EmitResult, retryable bool, retryAfter time.Duration, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.endpointURL, bytes.NewReader(payload))
	if err != nil {
		return EmitResult{}, false, 0, c.sanitizeError(fmt.Errorf("trigger: build request: %w", err))
	}
	req.Header.Set("Content-Type", CloudEventsContentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if signature != "" {
		req.Header.Set(SignatureHeader256, signature)
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.policy != "" {
		req.Header.Set(PolicyHeader, c.policy)
	}

	// #nosec G704 -- EndpointURL is explicitly configured by the application caller via ClientConfig
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return EmitResult{}, false, 0, ctx.Err()
		}
		return EmitResult{}, true, 0, c.sanitizeError(fmt.Errorf("trigger: send request: %w", err))
	}
	defer func() {
		_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
		closeErr := resp.Body.Close()
		if err == nil {
			if copyErr != nil {
				err = fmt.Errorf("trigger: drain response body: %w", copyErr)
			} else if closeErr != nil {
				err = fmt.Errorf("trigger: close response body: %w", closeErr)
			}
		}
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if readErr != nil {
		if ctx.Err() != nil {
			return EmitResult{}, false, 0, ctx.Err()
		}
		return EmitResult{}, true, 0, fmt.Errorf("trigger: read response body: %w", readErr)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		out := EmitResult{
			EventID:    eventID,
			StatusCode: resp.StatusCode,
			Attempts:   attempt,
			Body:       body,
		}
		var parsed webhookResponse
		if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &parsed) == nil {
			out.Status = parsed.Status
			out.RunName = parsed.RunName
			out.Namespace = parsed.Namespace
			out.DedupeKey = parsed.DedupeKey
			out.Reason = parsed.Reason
		}
		return out, false, 0, nil
	}

	httpErr := &HTTPError{
		StatusCode: resp.StatusCode,
		Body:       truncateBody(body, maxErrorBodyBytes),
		Attempts:   attempt,
	}
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599) {
		return EmitResult{}, true, parseRetryAfter(resp.Header.Get("Retry-After")), httpErr
	}
	return EmitResult{}, false, 0, httpErr
}

func (c *Client) retryDelay(retryIndex int, retryAfter time.Duration) time.Duration {
	delay := c.baseBackoff
	for i := 0; i < retryIndex; i++ {
		if delay >= maxBackoff/2 {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}

	// Apply full-range equal jitter in [0.5*delay, delay] using crypto/rand.
	half := delay / 2
	if half > 0 {
		delay = half + randomDuration(half+1)
	}

	if retryAfter > delay {
		if retryAfter > maxRetryAfter {
			retryAfter = maxRetryAfter
		}
		return retryAfter
	}
	return delay
}

func (c *Client) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	replaced := false
	for _, secret := range []string{c.hmacSecret, c.bearerToken} {
		if secret != "" && strings.Contains(msg, secret) {
			msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
			replaced = true
		}
	}
	if !replaced {
		return err
	}
	return errors.New(msg)
}

func generateEventID() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	// Set RFC 4122 version 4 and variant bits.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func randomDuration(maxVal time.Duration) time.Duration {
	if maxVal <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return maxVal / 2
	}
	//nolint:gosec // modulo bounds result to non-negative maxVal
	return time.Duration(binary.LittleEndian.Uint64(b[:]) % uint64(maxVal))
}

func parseRetryAfter(raw string) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(trimmed); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func truncateBody(raw []byte, limit int) string {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) <= limit {
		return trimmed
	}
	return trimmed[:limit]
}
