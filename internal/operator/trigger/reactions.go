package trigger

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector/slack"
)

type reactionTarget struct {
	Kind      string
	ID        string
	Channel   string
	Connector string
}

func (t reactionTarget) valid() bool {
	return t.Kind != "" && t.ID != ""
}

// extractReactionTarget derives the triggering issue, comment, or chat message
// identifier from an incoming webhook request so the controller can acknowledge
// lifecycle transitions with native reactions.
func extractReactionTarget(
	headers http.Header,
	eventMap map[string]any,
	connectorType faberv1beta1.ConnectorType,
	connectorName string,
) reactionTarget {
	if eventMap == nil {
		return reactionTarget{}
	}

	if ghEvent := strings.ToLower(strings.TrimSpace(headers.Get("X-GitHub-Event"))); ghEvent != "" {
		switch ghEvent {
		case "issue_comment":
			if commentMap, ok := eventMap["comment"].(map[string]any); ok {
				if id := extractPositiveInt64(commentMap["id"]); id > 0 {
					return reactionTarget{
						Kind: faberv1beta1.ReactionTargetGitHubIssueComment,
						ID:   strconv.FormatInt(id, 10),
					}
				}
			}
		case "pull_request_review_comment":
			if commentMap, ok := eventMap["comment"].(map[string]any); ok {
				if id := extractPositiveInt64(commentMap["id"]); id > 0 {
					return reactionTarget{
						Kind: faberv1beta1.ReactionTargetGitHubPRReviewComment,
						ID:   strconv.FormatInt(id, 10),
					}
				}
			}
		case "issues":
			if issueMap, ok := eventMap["issue"].(map[string]any); ok {
				if num := extractPositiveInt64(issueMap["number"]); num > 0 {
					return reactionTarget{
						Kind: faberv1beta1.ReactionTargetGitHubIssue,
						ID:   strconv.FormatInt(num, 10),
					}
				}
			}
		case "pull_request":
			if prMap, ok := eventMap["pull_request"].(map[string]any); ok {
				if num := extractPositiveInt64(prMap["number"]); num > 0 {
					return reactionTarget{
						Kind: faberv1beta1.ReactionTargetGitHubIssue,
						ID:   strconv.FormatInt(num, 10),
					}
				}
			}
			if num := extractPositiveInt64(eventMap["number"]); num > 0 {
				return reactionTarget{
					Kind: faberv1beta1.ReactionTargetGitHubIssue,
					ID:   strconv.FormatInt(num, 10),
				}
			}
		}
	}

	isSlack := connectorType == faberv1beta1.ConnectorTypeSlack ||
		strings.TrimSpace(headers.Get(slack.HeaderSlackSignature)) != "" ||
		strings.EqualFold(mapStringField(eventMap, "type"), "event_callback")
	if isSlack {
		channel, ts := extractSlackChannelAndTS(eventMap)
		if channel != "" && ts != "" {
			return reactionTarget{
				Kind:      faberv1beta1.ReactionTargetSlackMessage,
				ID:        ts,
				Channel:   channel,
				Connector: strings.TrimSpace(connectorName),
			}
		}
	}

	isMatrix := connectorType == faberv1beta1.ConnectorTypeMatrix ||
		(mapStringField(eventMap, "event_id") != "" && mapStringField(eventMap, "room_id") != "")
	if isMatrix {
		eventID := mapStringField(eventMap, "event_id")
		roomID := mapStringField(eventMap, "room_id")
		if eventID != "" {
			return reactionTarget{
				Kind:      faberv1beta1.ReactionTargetMatrixEvent,
				ID:        eventID,
				Channel:   roomID,
				Connector: strings.TrimSpace(connectorName),
			}
		}
	}

	return reactionTarget{}
}

func extractSlackChannelAndTS(eventMap map[string]any) (channel, ts string) {
	if ev, ok := eventMap["event"].(map[string]any); ok && ev != nil {
		channel = mapStringField(ev, "channel")
		ts = firstNonEmpty(mapStringField(ev, "ts"), mapStringField(ev, "message_ts"))
		if channel != "" && ts != "" {
			return channel, ts
		}
	}
	if container, ok := eventMap["container"].(map[string]any); ok && container != nil {
		channel = firstNonEmpty(channel, mapStringField(container, "channel_id"))
		ts = firstNonEmpty(ts, mapStringField(container, "message_ts"))
		if channel != "" && ts != "" {
			return channel, ts
		}
	}
	channel = firstNonEmpty(channel, mapStringField(eventMap, "channel"))
	ts = firstNonEmpty(ts, mapStringField(eventMap, "ts"), mapStringField(eventMap, "message_ts"))
	return channel, ts
}

func extractPositiveInt64(raw any) int64 {
	switch v := raw.(type) {
	case float64:
		if int64(v) > 0 {
			return int64(v)
		}
	case int:
		if v > 0 {
			return int64(v)
		}
	case int64:
		if v > 0 {
			return v
		}
	case json.Number:
		if parsed, err := v.Int64(); err == nil && parsed > 0 {
			return parsed
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

func applyReactionAnnotations(setAnnotation func(k, v string), target reactionTarget) {
	if !target.valid() {
		return
	}
	setAnnotation(faberv1beta1.AnnotationReactionTargetKind, target.Kind)
	setAnnotation(faberv1beta1.AnnotationReactionTargetID, target.ID)
	setAnnotation(faberv1beta1.AnnotationReactionTargetChannel, target.Channel)
	setAnnotation(faberv1beta1.AnnotationReactionConnector, target.Connector)
}

func resolveSlackSigningSecret(sec *corev1.Secret, ref faberv1beta1.SecretKeyRef, connConfig map[string]string) []byte {
	if sec == nil {
		return nil
	}
	if connConfig != nil {
		if key := strings.TrimSpace(connConfig["signingSecretKey"]); key != "" {
			if val := sec.Data[key]; len(val) > 0 {
				return val
			}
			return nil
		}
	}
	if val := sec.Data["signingSecret"]; len(val) > 0 {
		return val
	}
	if val := sec.Data[ref.Key]; len(val) > 0 {
		return val
	}
	return nil
}
