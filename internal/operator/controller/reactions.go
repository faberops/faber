package controller

import (
	"context"
	"encoding/json"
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

type runSuccessOutcome int

const (
	runSuccessOutcomeOther runSuccessOutcome = iota
	runSuccessOutcomeOpenedPR
	runSuccessOutcomeNothingToChange
	runSuccessOutcomeCompletedAction
)

func classifySuccessOutcome(
	routeOutcome routeExecutionOutcome,
	tier1Res *Tier1ExecutionResult,
	output []byte,
) runSuccessOutcome {
	if routeOutcome.OpenedPR {
		return runSuccessOutcomeOpenedPR
	}
	if routeOutcome.ReviewedPR {
		return runSuccessOutcomeCompletedAction
	}
	if !routeOutcome.ExecutedAction && !tier1Res.HasChanges() && !outputHasFindings(output) {
		return runSuccessOutcomeNothingToChange
	}
	return runSuccessOutcomeOther
}

func outputHasFindings(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return false
	}
	if findings, ok := parsed["findings"].([]any); ok && len(findings) > 0 {
		return true
	}
	return false
}

func (r *AutomationRunReconciler) reactRunStarted(
	ctx context.Context,
	resolved *ResolvedAutomation,
	run *faberv1beta1.AutomationRun,
) {
	if resolved == nil {
		return
	}
	r.reactToTrigger(ctx, resolved.Automation, resolved.Repositories, resolved.Connectors, run, forge.ReactionEyes)
}

func (r *AutomationRunReconciler) reactRunSucceeded(
	ctx context.Context,
	resolved *ResolvedAutomation,
	run *faberv1beta1.AutomationRun,
	outcome runSuccessOutcome,
) {
	if resolved == nil {
		return
	}
	var rx forge.Reaction
	switch outcome {
	case runSuccessOutcomeOpenedPR:
		rx = forge.ReactionRocket
	case runSuccessOutcomeNothingToChange, runSuccessOutcomeCompletedAction:
		rx = forge.ReactionThumbsUp
	default:
		return
	}
	r.reactToTrigger(ctx, resolved.Automation, resolved.Repositories, resolved.Connectors, run, rx)
}

func (r *AutomationRunReconciler) reactRunFailed(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repos []faberv1beta1.Repository,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
) {
	r.reactToTrigger(ctx, auto, repos, connectors, run, forge.ReactionConfused)
}

func (r *AutomationRunReconciler) reactToTrigger(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repos []faberv1beta1.Repository,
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
		repoName := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationReactionRepository])
		err = r.reactGitHub(reactCtx, auto, repos, repoName, kind, targetID, reaction)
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
	repos []faberv1beta1.Repository,
	repoName string,
	kind string,
	targetID string,
	reaction forge.Reaction,
) error {
	id, parseErr := strconv.ParseInt(targetID, 10, 64)
	if parseErr != nil || id <= 0 || repoName == "" {
		return nil //nolint:nilerr // best-effort reaction ignores malformed target annotation
	}
	targetRepo := r.lookupBoundRepository(ctx, auto, repos, repoName)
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

func (r *AutomationRunReconciler) lookupBoundRepository(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repos []faberv1beta1.Repository,
	repoName string,
) *faberv1beta1.Repository {
	if repoName == "" {
		return nil
	}
	for i := range repos {
		if repos[i].Name == repoName {
			return &repos[i]
		}
	}
	if auto == nil || r.Client == nil {
		return nil
	}
	for _, ref := range auto.Spec.RepositoryRefs {
		if strings.TrimSpace(ref.Name) != repoName {
			continue
		}
		var repo faberv1beta1.Repository
		if err := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: repoName}, &repo); err == nil {
			return &repo
		}
		return nil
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
	signingKey := ""
	if conn.Spec.Config != nil {
		signingKey = strings.TrimSpace(conn.Spec.Config["signingSecretKey"])
		if key := strings.TrimSpace(conn.Spec.Config["botTokenKey"]); key != "" {
			if key == signingKey || key == "signingSecret" || key == "signing-secret" {
				return ""
			}
			return strings.TrimSpace(string(sec.Data[key]))
		}
	}
	for _, key := range []string{"bot-token", "botToken"} {
		if key == signingKey {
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
	boundName string,
) *faberv1beta1.Connector {
	if boundName == "" {
		return nil
	}
	for i := range connectors {
		if connectors[i].Spec.Type == connType && connectors[i].Name == boundName {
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
