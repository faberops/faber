package trigger

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

type webhookAuthMethod int

const (
	webhookAuthNone webhookAuthMethod = iota
	webhookAuthSlackSignature
	webhookAuthPagerDutySignature
	webhookAuthBearer
	webhookAuthGitHubHMAC
	webhookAuthGenericHMAC
)

type reactionTarget struct {
	Kind       string
	ID         string
	Channel    string
	Connector  string
	Repository string
}

func (t reactionTarget) valid() bool {
	return t.Kind != "" && t.ID != ""
}

// extractVerifiedReactionTarget derives the triggering issue, comment, or chat
// message identifier only after the route's matching integration has been
// verified. Request headers or payload shapes alone never select a provider.
func extractVerifiedReactionTarget(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	auto *faberv1beta1.Automation,
	connectorType faberv1beta1.ConnectorType,
	connectorName string,
	authMethod webhookAuthMethod,
	headers http.Header,
	eventMap map[string]any,
) reactionTarget {
	if eventMap == nil || authMethod == webhookAuthNone {
		return reactionTarget{}
	}

	connName := strings.TrimSpace(connectorName)
	switch connectorType {
	case faberv1beta1.ConnectorTypeSlack:
		if authMethod != webhookAuthSlackSignature || connName == "" {
			return reactionTarget{}
		}
		channel, ts := extractSlackChannelAndTS(eventMap)
		if channel != "" && ts != "" {
			return reactionTarget{
				Kind:      faberv1beta1.ReactionTargetSlackMessage,
				ID:        ts,
				Channel:   channel,
				Connector: connName,
			}
		}
		return reactionTarget{}

	case faberv1beta1.ConnectorTypeMatrix:
		if connName == "" {
			return reactionTarget{}
		}
		eventID := mapStringField(eventMap, "event_id")
		roomID := mapStringField(eventMap, "room_id")
		if eventID != "" {
			return reactionTarget{
				Kind:      faberv1beta1.ReactionTargetMatrixEvent,
				ID:        eventID,
				Channel:   roomID,
				Connector: connName,
			}
		}
		return reactionTarget{}

	case faberv1beta1.ConnectorTypeWebhook:
		if authMethod != webhookAuthGitHubHMAC {
			return reactionTarget{}
		}
		ghEvent := strings.ToLower(strings.TrimSpace(headers.Get("X-GitHub-Event")))
		if ghEvent == "" {
			return reactionTarget{}
		}
		repoName := matchGitHubReactionRepository(ctx, reader, namespace, auto, eventMap)
		if repoName == "" {
			return reactionTarget{}
		}
		return extractGitHubReactionTarget(ghEvent, eventMap, repoName)

	default:
		return reactionTarget{}
	}
}

func extractGitHubReactionTarget(ghEvent string, eventMap map[string]any, repoName string) reactionTarget {
	switch ghEvent {
	case "issue_comment":
		if commentMap, ok := eventMap["comment"].(map[string]any); ok {
			if id := extractPositiveInt64(commentMap["id"]); id > 0 {
				return reactionTarget{
					Kind:       faberv1beta1.ReactionTargetGitHubIssueComment,
					ID:         strconv.FormatInt(id, 10),
					Repository: repoName,
				}
			}
		}
	case "pull_request_review_comment":
		if commentMap, ok := eventMap["comment"].(map[string]any); ok {
			if id := extractPositiveInt64(commentMap["id"]); id > 0 {
				return reactionTarget{
					Kind:       faberv1beta1.ReactionTargetGitHubPRReviewComment,
					ID:         strconv.FormatInt(id, 10),
					Repository: repoName,
				}
			}
		}
	case "issues":
		if issueMap, ok := eventMap["issue"].(map[string]any); ok {
			if num := extractPositiveInt64(issueMap["number"]); num > 0 {
				return reactionTarget{
					Kind:       faberv1beta1.ReactionTargetGitHubIssue,
					ID:         strconv.FormatInt(num, 10),
					Repository: repoName,
				}
			}
		}
	case "pull_request":
		if prMap, ok := eventMap["pull_request"].(map[string]any); ok {
			if num := extractPositiveInt64(prMap["number"]); num > 0 {
				return reactionTarget{
					Kind:       faberv1beta1.ReactionTargetGitHubIssue,
					ID:         strconv.FormatInt(num, 10),
					Repository: repoName,
				}
			}
		}
		if num := extractPositiveInt64(eventMap["number"]); num > 0 {
			return reactionTarget{
				Kind:       faberv1beta1.ReactionTargetGitHubIssue,
				ID:         strconv.FormatInt(num, 10),
				Repository: repoName,
			}
		}
	}
	return reactionTarget{}
}

func matchGitHubReactionRepository(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	auto *faberv1beta1.Automation,
	eventMap map[string]any,
) string {
	if reader == nil || auto == nil || eventMap == nil {
		return ""
	}
	srcOwner, srcRepo, srcHost := extractGitHubWebhookRepo(eventMap)
	if srcOwner == "" || srcRepo == "" {
		return ""
	}

	for _, ref := range auto.Spec.RepositoryRefs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		var repo faberv1beta1.Repository
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &repo); err != nil {
			continue
		}
		if repoMatchesGitHubSource(&repo, srcOwner, srcRepo, srcHost) {
			return repo.Name
		}
	}
	return ""
}

func extractGitHubWebhookRepo(eventMap map[string]any) (owner, repo, host string) {
	repoMap, ok := eventMap["repository"].(map[string]any)
	if !ok || repoMap == nil {
		return "", "", ""
	}
	if fullName := strings.Trim(strings.TrimSpace(mapStringField(repoMap, "full_name")), "/"); fullName != "" {
		parts := strings.Split(fullName, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			owner, repo = parts[0], parts[1]
		}
	}
	if owner == "" || repo == "" {
		if ownerMap, ok := repoMap["owner"].(map[string]any); ok && ownerMap != nil {
			owner = strings.TrimSpace(mapStringField(ownerMap, "login"))
		}
		repo = strings.TrimSpace(mapStringField(repoMap, "name"))
	}
	for _, field := range []string{"html_url", "clone_url", "url"} {
		rawURL := strings.TrimSpace(mapStringField(repoMap, field))
		if rawURL == "" {
			continue
		}
		if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
			h := strings.ToLower(u.Hostname())
			if h == "api.github.com" {
				h = "github.com"
			}
			host = h
			break
		}
	}
	return owner, repo, host
}

func repoMatchesGitHubSource(repo *faberv1beta1.Repository, srcOwner, srcRepo, srcHost string) bool {
	if repo == nil {
		return false
	}
	ef := repo.Spec.EffectiveForge()
	cfgOwner := strings.TrimSpace(ef.Owner)
	cfgRepo := strings.TrimSpace(ef.Repo)
	cfgHost := ""

	for _, rawURL := range []string{ef.WebURL, repo.Spec.URL, ef.BaseURL} {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		u, err := url.Parse(rawURL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		h := strings.ToLower(u.Hostname())
		if h == "api.github.com" {
			h = "github.com"
		}
		if cfgHost == "" {
			cfgHost = h
		}
		if cfgOwner == "" || cfgRepo == "" {
			trimmed := strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
			parts := strings.Split(trimmed, "/")
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				cfgOwner = parts[0]
				cfgRepo = parts[1]
			}
		}
	}

	isGitHub := ef.Provider == faberv1beta1.ForgeProviderGitHub ||
		(ef.Provider == "" && cfgHost == "github.com")
	if !isGitHub {
		return false
	}
	if !strings.EqualFold(cfgOwner, srcOwner) || !strings.EqualFold(cfgRepo, srcRepo) {
		return false
	}
	if srcHost != "" && cfgHost != "" && !strings.EqualFold(cfgHost, srcHost) {
		return false
	}
	return true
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
	setAnnotation(faberv1beta1.AnnotationReactionRepository, target.Repository)
}

func resolveSlackSigningSecret(sec *corev1.Secret, connConfig map[string]string) []byte {
	if sec == nil {
		return nil
	}
	botKey := ""
	if connConfig != nil {
		botKey = strings.TrimSpace(connConfig["botTokenKey"])
		if key := strings.TrimSpace(connConfig["signingSecretKey"]); key != "" {
			if key == botKey || key == "bot-token" || key == "botToken" {
				return nil
			}
			if val := sec.Data[key]; len(val) > 0 {
				return val
			}
			return nil
		}
	}
	for _, key := range []string{"signingSecret", "signing-secret"} {
		if key == botKey {
			continue
		}
		if val := sec.Data[key]; len(val) > 0 {
			return val
		}
	}
	return nil
}
