package controller

import (
	"context"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector/slack"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/notify"
)

const reactionDispatchTimeout = 10 * time.Second

func (r *AutomationRunReconciler) reactRunStarted(
	ctx context.Context,
	resolved *ResolvedAutomation,
	run *faberv1beta1.AutomationRun,
) {
	if resolved == nil {
		return
	}
	r.reactToTrigger(ctx, resolved.Automation, resolved.PrimaryRepo, resolved.Connectors, run, forge.ReactionEyes)
}

func (r *AutomationRunReconciler) reactRunSucceeded(
	ctx context.Context,
	resolved *ResolvedAutomation,
	run *faberv1beta1.AutomationRun,
	openedPR bool,
) {
	if resolved == nil {
		return
	}
	rx := forge.ReactionThumbsUp
	if openedPR {
		rx = forge.ReactionRocket
	}
	r.reactToTrigger(ctx, resolved.Automation, resolved.PrimaryRepo, resolved.Connectors, run, rx)
}

func (r *AutomationRunReconciler) reactRunFailed(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repo *faberv1beta1.Repository,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
) {
	r.reactToTrigger(ctx, auto, repo, connectors, run, forge.ReactionConfused)
}

func (r *AutomationRunReconciler) reactToTrigger(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repo *faberv1beta1.Repository,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	reaction forge.Reaction,
) {
	if r == nil || run == nil || len(run.Annotations) == 0 {
		return
	}
	kind := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionTargetKind])
	targetID := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionTargetID])
	if kind == "" || targetID == "" {
		return
	}

	reactCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reactionDispatchTimeout)
	defer cancel()

	var err error
	switch kind {
	case faberv1beta1.ReactionTargetGitHubIssue,
		faberv1beta1.ReactionTargetGitHubIssueComment,
		faberv1beta1.ReactionTargetGitHubPRReviewComment:
		err = r.reactGitHub(reactCtx, auto, repo, kind, targetID, reaction)
	case faberv1beta1.ReactionTargetSlackMessage:
		channel := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionTargetChannel])
		connName := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionConnector])
		err = r.reactSlack(reactCtx, connectors, connName, channel, targetID, reaction)
	case faberv1beta1.ReactionTargetMatrixEvent:
		roomID := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionTargetChannel])
		connName := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionConnector])
		err = r.reactMatrix(reactCtx, connectors, connName, roomID, targetID, reaction)
	default:
		return
	}

	if err != nil {
		r.logger().Warn("trigger reaction failed",
			slog.String("run", run.Name),
			slog.String("target_kind", kind),
			slog.String("reaction", string(reaction)),
			slog.Any("error", err),
		)
	}
}

func (r *AutomationRunReconciler) reactGitHub(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repo *faberv1beta1.Repository,
	kind string,
	targetID string,
	reaction forge.Reaction,
) error {
	id, err := strconv.ParseInt(targetID, 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	targetRepo := repo
	if targetRepo == nil && auto != nil && r.Client != nil {
		targetRepo = r.lookupPrimaryRepo(ctx, auto)
	}
	if targetRepo == nil || (r.ForgeFactory == nil && !forge.HasCredentials(targetRepo)) {
		return nil
	}
	drv, err := r.buildForge(ctx, targetRepo)
	if err != nil {
		return err
	}
	rc, ok := forge.AsReactionClient(drv)
	if !ok {
		return nil
	}

	var fk forge.ReactionTargetKind
	switch kind {
	case faberv1beta1.ReactionTargetGitHubIssue:
		fk = forge.ReactionTargetIssue
	case faberv1beta1.ReactionTargetGitHubIssueComment:
		fk = forge.ReactionTargetIssueComment
	case faberv1beta1.ReactionTargetGitHubPRReviewComment:
		fk = forge.ReactionTargetPRReviewComment
	default:
		return nil
	}
	return rc.AddReaction(ctx, forge.AddReactionRequest{
		TargetKind: fk,
		TargetID:   id,
		Reaction:   reaction,
	})
}

func (r *AutomationRunReconciler) reactSlack(
	ctx context.Context,
	connectors []faberv1beta1.Connector,
	connectorName string,
	channel string,
	ts string,
	reaction forge.Reaction,
) error {
	if channel == "" || ts == "" {
		return nil
	}
	conn := findConnectorByTypeAndName(connectors, faberv1beta1.ConnectorTypeSlack, connectorName)
	if conn == nil || conn.Spec.SecretRef == nil {
		return nil
	}
	botToken := r.resolveSlackBotToken(ctx, conn)
	if botToken == "" {
		return nil
	}
	apiBaseURL := resolveSlackAPIBaseURL(conn)
	rc, err := slack.NewReactionClient(apiBaseURL, botToken, r.HTTPClient)
	if err != nil {
		return err
	}
	return rc.AddReaction(ctx, channel, ts, slackReactionName(reaction))
}

func (r *AutomationRunReconciler) reactMatrix(
	ctx context.Context,
	connectors []faberv1beta1.Connector,
	connectorName string,
	roomID string,
	eventID string,
	reaction forge.Reaction,
) error {
	if eventID == "" {
		return nil
	}
	conn := findConnectorByTypeAndName(connectors, faberv1beta1.ConnectorTypeMatrix, connectorName)
	if conn == nil || conn.Spec.SecretRef == nil {
		return nil
	}
	if roomID == "" && conn.Spec.Config != nil {
		roomID = strings.TrimSpace(conn.Spec.Config["roomId"])
	}
	if roomID == "" {
		return nil
	}
	token := r.readSecretKey(ctx, conn.Namespace, conn.Spec.SecretRef.Name, conn.Spec.SecretRef.Key)
	if token == "" {
		return nil
	}
	sink, err := notify.NewMatrixSink(notify.MatrixConfig{
		Name:          conn.Name,
		HomeserverURL: conn.Spec.URL,
		RoomID:        roomID,
		AccessToken:   token,
		HTTPClient:    r.HTTPClient,
	})
	if err != nil {
		return err
	}
	return sink.AddReaction(ctx, roomID, eventID, unicodeReactionEmoji(reaction), "")
}

func (r *AutomationRunReconciler) lookupPrimaryRepo(ctx context.Context, auto *faberv1beta1.Automation) *faberv1beta1.Repository {
	if auto == nil || r.Client == nil {
		return nil
	}
	for _, ref := range auto.Spec.RepositoryRefs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		var repo faberv1beta1.Repository
		if err := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: name}, &repo); err == nil {
			return &repo
		}
	}
	return nil
}

func (r *AutomationRunReconciler) reactionSecretReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *AutomationRunReconciler) readSecretKey(ctx context.Context, namespace, secretName, key string) string {
	reader := r.reactionSecretReader()
	if reader == nil || strings.TrimSpace(secretName) == "" || strings.TrimSpace(key) == "" {
		return ""
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretName}, &sec); err != nil {
		return ""
	}
	return strings.TrimSpace(string(sec.Data[key]))
}

func (r *AutomationRunReconciler) resolveSlackBotToken(ctx context.Context, conn *faberv1beta1.Connector) string {
	reader := r.reactionSecretReader()
	if reader == nil || conn == nil || conn.Spec.SecretRef == nil {
		return ""
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: conn.Namespace, Name: conn.Spec.SecretRef.Name}, &sec); err != nil {
		return ""
	}
	if conn.Spec.Config != nil {
		if key := strings.TrimSpace(conn.Spec.Config["botTokenKey"]); key != "" {
			return strings.TrimSpace(string(sec.Data[key]))
		}
	}
	for _, key := range []string{"bot-token", "botToken", conn.Spec.SecretRef.Key} {
		if key == "" {
			continue
		}
		if val := strings.TrimSpace(string(sec.Data[key])); val != "" {
			return val
		}
	}
	return ""
}

func resolveSlackAPIBaseURL(conn *faberv1beta1.Connector) string {
	if conn == nil {
		return slack.DefaultSlackAPIBaseURL
	}
	if conn.Spec.Config != nil {
		if apiBase := strings.TrimSpace(conn.Spec.Config["apiBaseUrl"]); apiBase != "" {
			return strings.TrimRight(apiBase, "/")
		}
	}
	rawURL := strings.TrimSpace(conn.Spec.URL)
	if rawURL == "" {
		return slack.DefaultSlackAPIBaseURL
	}
	if u, err := url.Parse(rawURL); err == nil && strings.EqualFold(u.Hostname(), "hooks.slack.com") {
		return slack.DefaultSlackAPIBaseURL
	}
	return strings.TrimRight(rawURL, "/")
}

func findConnectorByTypeAndName(
	connectors []faberv1beta1.Connector,
	connType faberv1beta1.ConnectorType,
	preferredName string,
) *faberv1beta1.Connector {
	if preferredName != "" {
		for i := range connectors {
			if connectors[i].Spec.Type == connType && connectors[i].Name == preferredName {
				return &connectors[i]
			}
		}
	}
	for i := range connectors {
		if connectors[i].Spec.Type == connType {
			return &connectors[i]
		}
	}
	return nil
}

func slackReactionName(reaction forge.Reaction) string {
	switch reaction {
	case forge.ReactionEyes:
		return slack.ReactionEyes
	case forge.ReactionRocket:
		return slack.ReactionRocket
	case forge.ReactionThumbsUp:
		return slack.ReactionThumbsUp
	case forge.ReactionConfused:
		return slack.ReactionConfused
	default:
		return string(reaction)
	}
}

func unicodeReactionEmoji(reaction forge.Reaction) string {
	switch reaction {
	case forge.ReactionEyes:
		return "👀"
	case forge.ReactionRocket:
		return "🚀"
	case forge.ReactionThumbsUp:
		return "👍"
	case forge.ReactionConfused:
		return "😕"
	default:
		return string(reaction)
	}
}
