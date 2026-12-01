package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const maxDiscordContentRunes = 1950

// ChatConfig configures a Slack, Discord or Apprise compatible webhook sink.
type ChatConfig struct {
	Name        string
	Type        faberv1alpha1.NotificationTargetType
	URL         string
	BearerToken string
	HTTPClient  *http.Client
}

// ChatSink posts concise markdown messages tailored for Slack, Discord or Apprise webhooks.
type ChatSink struct {
	name        string
	targetType  faberv1alpha1.NotificationTargetType
	url         string
	bearerToken string
	httpClient  *http.Client
}

// NewChatSink constructs a ChatSink for slack, discord or apprise targets.
func NewChatSink(cfg ChatConfig) (*ChatSink, error) {
	switch cfg.Type {
	case faberv1alpha1.NotificationTargetSlack,
		faberv1alpha1.NotificationTargetDiscord,
		faberv1alpha1.NotificationTargetApprise:
	default:
		return nil, fmt.Errorf("notify: unsupported chat sink type %q", cfg.Type)
	}
	endpoint := strings.TrimSpace(cfg.URL)
	if endpoint == "" {
		return nil, fmt.Errorf("notify: %s webhook URL is required", cfg.Type)
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = string(cfg.Type)
	}
	return &ChatSink{
		name:        name,
		targetType:  cfg.Type,
		url:         endpoint,
		bearerToken: strings.TrimSpace(cfg.BearerToken),
		httpClient:  cfg.HTTPClient,
	}, nil
}

// Name returns the configured sink name.
func (s *ChatSink) Name() string {
	return s.name
}

// Type returns the chat sink target type (slack, discord or apprise).
func (s *ChatSink) Type() faberv1alpha1.NotificationTargetType {
	return s.targetType
}

// Send formats and POSTs msg to the configured Slack, Discord or Apprise webhook.
func (s *ChatSink) Send(ctx context.Context, msg Notification) error {
	var payload any
	switch s.targetType {
	case faberv1alpha1.NotificationTargetSlack:
		payload = map[string]string{
			"text": formatSlackMarkdown(msg),
		}
	case faberv1alpha1.NotificationTargetDiscord:
		payload = map[string]string{
			"content": truncateRunes(formatDiscordMarkdown(msg), maxDiscordContentRunes),
		}
	case faberv1alpha1.NotificationTargetApprise:
		payload = map[string]string{
			"title":  fmt.Sprintf("[faber] %s", notificationHeadline(msg)),
			"body":   formatAppriseMarkdown(msg),
			"type":   appriseMessageType(msg.Event),
			"format": "markdown",
		}
	default:
		return fmt.Errorf("notify: unsupported chat sink type %q", s.targetType)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("notify: marshal %s payload for %s: %w", s.targetType, s.name, err)
	}

	headers := map[string]string{}
	if s.bearerToken != "" {
		headers["Authorization"] = "Bearer " + s.bearerToken
	}
	return doBoundedJSONRequest(
		ctx,
		s.httpClient,
		http.MethodPost,
		s.url,
		body,
		headers,
		s.name,
		s.url,
		s.bearerToken,
	)
}

func formatSlackMarkdown(msg Notification) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*[faber] %s*", notificationHeadline(msg))
	if msg.Summary != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(msg.Summary))
	}
	if msg.RunName != "" {
		fmt.Fprintf(&b, "\nRun: `%s`", msg.RunName)
	}
	for _, k := range sortedDetailKeys(msg.Details) {
		val := formatDetailValue(msg.Details[k])
		if val == "" {
			continue
		}
		fmt.Fprintf(&b, "\n%s: %s", k, val)
	}
	if msg.RunURL != "" {
		fmt.Fprintf(&b, "\n<%s|Inspect run in Faber>", msg.RunURL)
	}
	return b.String()
}

func formatDiscordMarkdown(msg Notification) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**[faber] %s**", notificationHeadline(msg))
	if msg.Summary != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(msg.Summary))
	}
	if msg.RunName != "" {
		fmt.Fprintf(&b, "\nRun: `%s`", msg.RunName)
	}
	for _, k := range sortedDetailKeys(msg.Details) {
		val := formatDetailValue(msg.Details[k])
		if val == "" {
			continue
		}
		fmt.Fprintf(&b, "\n**%s:** %s", k, val)
	}
	if msg.RunURL != "" {
		fmt.Fprintf(&b, "\n[Inspect run in Faber](%s)", msg.RunURL)
	}
	return b.String()
}

func formatAppriseMarkdown(msg Notification) string {
	var b strings.Builder
	if msg.Summary != "" {
		b.WriteString(strings.TrimSpace(msg.Summary))
	}
	if msg.RunName != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "Run: `%s`", msg.RunName)
	}
	for _, k := range sortedDetailKeys(msg.Details) {
		val := formatDetailValue(msg.Details[k])
		if val == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s: %s", k, val)
	}
	if msg.RunURL != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "Inspect run: %s", msg.RunURL)
	}
	return b.String()
}

func appriseMessageType(event string) string {
	switch event {
	case EventWaitingApproval:
		return "warning"
	case EventCircuitOpen, EventFailed:
		return "failure"
	case EventPROpened:
		return "success"
	default:
		return "info"
	}
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}
