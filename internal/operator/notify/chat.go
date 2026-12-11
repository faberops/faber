package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/faberops/faber/internal/connector/slack"
)

const maxDiscordContentRunes = 1950

// ChatConfig configures a Slack, Discord or Apprise compatible webhook sink.
type ChatConfig struct {
	Name        string
	Type        SinkType
	URL         string
	BearerToken string
	HTTPClient  *http.Client
}

// ChatSink posts concise markdown messages tailored for Slack, Discord or Apprise webhooks.
type ChatSink struct {
	name        string
	targetType  SinkType
	url         string
	bearerToken string
	httpClient  *http.Client
}

// NewChatSink constructs a ChatSink for slack, discord or apprise targets.
func NewChatSink(cfg ChatConfig) (*ChatSink, error) {
	switch cfg.Type {
	case SinkTypeSlack,
		SinkTypeDiscord,
		SinkTypeApprise:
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
func (s *ChatSink) Type() SinkType {
	return s.targetType
}

// Send formats and POSTs msg to the configured Slack, Discord or Apprise webhook.
func (s *ChatSink) Send(ctx context.Context, msg Notification) error {
	var payload any
	switch s.targetType {
	case SinkTypeSlack:
		text := formatSlackMarkdown(msg)
		slackPayload := map[string]any{"text": text}
		if msg.Event == EventWaitingApproval && msg.RunID != "" && msg.Namespace != "" {
			value, err := json.Marshal(slack.ActionValue{RunID: msg.RunID, Namespace: msg.Namespace, RunName: msg.RunName})
			if err != nil {
				return err
			}
			slackPayload["blocks"] = []any{
				map[string]any{"type": "section", "text": slackText("mrkdwn", truncateRunes(text, 3000))},
				map[string]any{"type": "actions", "elements": []any{
					slackApprovalButton("Approve", slack.ActionIDApprove, "primary", string(value)),
					slackApprovalButton("Reject", slack.ActionIDReject, "danger", string(value)),
				}},
			}
		}
		payload = slackPayload
	case SinkTypeDiscord:
		payload = map[string]string{
			"content": truncateRunes(formatDiscordMarkdown(msg), maxDiscordContentRunes),
		}
	case SinkTypeApprise:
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

func slackText(kind, text string) map[string]string {
	return map[string]string{"type": kind, "text": text}
}

func slackApprovalButton(label, action, style, value string) map[string]any {
	return map[string]any{
		"type": "button", "text": slackText("plain_text", label),
		"action_id": action, "style": style, "value": value,
	}
}

func approvalCommands(msg Notification) []string {
	if msg.Event != EventWaitingApproval || msg.RunID == "" {
		return nil
	}
	return []string{"faberctl runs approve " + msg.RunID, "faberctl runs reject " + msg.RunID}
}

func writeApprovalCommands(b *strings.Builder, msg Notification, fence string) {
	for _, cmd := range approvalCommands(msg) {
		fmt.Fprintf(b, "\n%s%s%s", fence, cmd, fence)
	}
}

func chatDetailLabel(key string) string {
	switch key {
	case "costUsd":
		return "Cost (USD)"
	case "prUrl":
		return "PR URL"
	case "prNumber":
		return "PR number"
	case "commitSha":
		return "Commit SHA"
	case "verdictDigest":
		return "Verdict digest"
	case "diffSummary":
		return "Proposed changes"
	}
	var b strings.Builder
	for i, r := range key {
		if i == 0 {
			r = unicode.ToUpper(r)
		} else if unicode.IsUpper(r) {
			b.WriteByte(' ')
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatSlackMarkdown(msg Notification) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*[faber] %s*", notificationHeadline(msg))
	writeApprovalCommands(&b, msg, "`")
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
		fmt.Fprintf(&b, "\n%s: %s", chatDetailLabel(k), val)
	}
	if msg.RunURL != "" {
		fmt.Fprintf(&b, "\n<%s|Inspect run in Faber>", msg.RunURL)
	}
	return b.String()
}

func formatDiscordMarkdown(msg Notification) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**[faber] %s**", notificationHeadline(msg))
	writeApprovalCommands(&b, msg, "`")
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
		fmt.Fprintf(&b, "\n**%s:** %s", chatDetailLabel(k), val)
	}
	if msg.RunURL != "" {
		fmt.Fprintf(&b, "\n[Inspect run in Faber](%s)", msg.RunURL)
	}
	return b.String()
}

func formatAppriseMarkdown(msg Notification) string {
	var b strings.Builder
	for _, cmd := range approvalCommands(msg) {
		fmt.Fprintf(&b, "`%s`\n", cmd)
	}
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
		fmt.Fprintf(&b, "%s: %s", chatDetailLabel(k), val)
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
