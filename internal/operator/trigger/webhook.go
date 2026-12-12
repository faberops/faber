package trigger

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientcache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector"
	"github.com/faberops/faber/internal/connector/slack"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

const (
	maxWebhookBodyBytes = 1 << 20 // 1 MiB
	webhookPrefix       = "/webhooks"
	// SlackInteractiveWebhookPath is the fixed ingress path for Slack interactive approval callbacks.
	SlackInteractiveWebhookPath = "/webhooks/slack/interactive"

	// HeaderTriggerDepth propagates follow-up fan-out depth across HTTP webhooks
	// and CloudEvents to prevent indirect trigger loops.
	HeaderTriggerDepth = "X-Faber-Trigger-Depth"
	// AnnotationTriggerDepth tracks follow-up fan-out depth on AutomationRun CRs.
	AnnotationTriggerDepth = "faberops.dev/trigger-depth"
	// MaxTriggerDepth caps direct and indirect fan-out depth at 1 hop.
	MaxTriggerDepth = 1
	// AppIncidentCloudEventType is the CloudEvents v1.0 type for application incident webhooks.
	AppIncidentCloudEventType = "dev.faberops.app.incident"
)

type webhookRoute struct {
	namespace      string
	automationName string
	triggerName    string
	spec           faberv1beta1.WebhookTrigger
}

func (r webhookRoute) ownerKey() string {
	return r.namespace + "/" + r.automationName
}

// WebhookHandlerConfig configures the HTTP webhook and CloudEvents v1.0 handler.
type WebhookHandlerConfig struct {
	K8sClient               client.Client
	APIReader               client.Reader
	QueueGate               *PolicyQueueGate
	Store                   store.RunStore
	Metrics                 *observability.Metrics
	Audit                   *observability.AuditLogger
	CEL                     *CELEvaluator
	Correlator              EventCorrelator
	SlackInteractiveHandler http.Handler
	ForgeFactory            PRForgeFactory
	Logger                  *slog.Logger
	Now                     func() time.Time
	// OnPRReviewApproval is invoked when an authenticated pull_request_review
	// webhook carries an APPROVED review so WaitingApproval HITL runs can merge
	// immediately without waiting for PRFeedbackSyncer polling.
	OnPRReviewApproval func(ctx context.Context, ev forge.PRApprovalEvent) (bool, error)
}

// WebhookHandler accepts HTTP webhooks and CloudEvents v1.0 (structured JSON
// and binary ce-* headers), normalizes Alertmanager, Grafana, PagerDuty, and
// Tetragon webhooks into AlertEnvelope payloads, dispatches Slack interactive
// approvals on POST /webhooks/slack/interactive, enforces HMAC or Bearer auth
// via Connector secretRef, evaluates CEL match, input and dedupeKey rules,
// handles settleWindow coalescing and cooldown, and creates AutomationRun CRs.
type WebhookHandler struct {
	k8sClient               client.Client
	apiReader               client.Reader
	queueGate               *PolicyQueueGate
	store                   store.RunStore
	metrics                 *observability.Metrics
	audit                   *observability.AuditLogger
	cel                     *CELEvaluator
	correlator              EventCorrelator
	slackInteractiveHandler http.Handler
	forgeFactory            PRForgeFactory
	onPRReviewApproval      func(ctx context.Context, ev forge.PRApprovalEvent) (bool, error)
	logger                  *slog.Logger
	now                     func() time.Time

	mu              sync.RWMutex
	routesByPath    map[string]webhookRoute
	automationPaths map[string][]string
}

// NewWebhookHandler constructs a WebhookHandler.
func NewWebhookHandler(cfg WebhookHandlerConfig) (*WebhookHandler, error) {
	if cfg.K8sClient == nil {
		return nil, errors.New("trigger: k8s client is required for webhook handler")
	}
	celEval := cfg.CEL
	if celEval == nil {
		var err error
		celEval, err = NewCELEvaluator()
		if err != nil {
			return nil, err
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	gate := cfg.QueueGate
	if gate == nil {
		gate = NewPolicyQueueGate(cfg.APIReader, nowFn)
	}

	return &WebhookHandler{
		k8sClient:               cfg.K8sClient,
		apiReader:               cfg.APIReader,
		queueGate:               gate,
		store:                   cfg.Store,
		metrics:                 cfg.Metrics,
		audit:                   cfg.Audit,
		cel:                     celEval,
		correlator:              cfg.Correlator,
		slackInteractiveHandler: cfg.SlackInteractiveHandler,
		forgeFactory:            cfg.ForgeFactory,
		onPRReviewApproval:      cfg.OnPRReviewApproval,
		logger:                  logger,
		now:                     nowFn,
		routesByPath:            make(map[string]webhookRoute),
		automationPaths:         make(map[string][]string),
	}, nil
}

// SetPRReviewApprovalHandler registers a callback for authenticated forge
// pull_request_review approval webhooks after handler construction.
func (h *WebhookHandler) SetPRReviewApprovalHandler(fn func(ctx context.Context, ev forge.PRApprovalEvent) (bool, error)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onPRReviewApproval = fn
}

func parsePRReviewApprovalWebhook(headers http.Header, eventMap map[string]any, namespace string) (forge.PRApprovalEvent, bool, bool) {
	ghEvent := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		headers.Get("X-GitHub-Event"),
		headers.Get("X-Gitea-Event"),
		headers.Get("X-Forgejo-Event"),
	)))
	if ghEvent != "pull_request_review" {
		return forge.PRApprovalEvent{}, false, false
	}
	action := strings.ToLower(strings.TrimSpace(mapStringField(eventMap, "action")))
	reviewMap, ok := eventMap["review"].(map[string]any)
	if !ok || reviewMap == nil {
		return forge.PRApprovalEvent{}, true, false
	}
	state := strings.ToUpper(strings.TrimSpace(mapStringField(reviewMap, "state")))
	if action != "submitted" || state != "APPROVED" {
		return forge.PRApprovalEvent{}, true, false
	}
	prMap, ok := eventMap["pull_request"].(map[string]any)
	if !ok || prMap == nil {
		return forge.PRApprovalEvent{}, true, false
	}
	prNumber := extractPositiveInt(prMap["number"])
	var headMap map[string]any
	if hm, ok := prMap["head"].(map[string]any); ok {
		headMap = hm
	}
	headSHA := strings.TrimSpace(firstNonEmpty(
		mapStringField(reviewMap, "commit_id"),
		mapStringField(headMap, "sha"),
	))
	reviewer := ""
	if userMap, ok := reviewMap["user"].(map[string]any); ok {
		reviewer = strings.TrimSpace(firstNonEmpty(
			mapStringField(userMap, "login"),
			mapStringField(userMap, "username"),
		))
	}
	var repoOwner, repoName string
	if repoMap, ok := eventMap["repository"].(map[string]any); ok {
		repoName = strings.TrimSpace(mapStringField(repoMap, "name"))
		if ownerMap, ok := repoMap["owner"].(map[string]any); ok {
			repoOwner = strings.TrimSpace(firstNonEmpty(
				mapStringField(ownerMap, "login"),
				mapStringField(ownerMap, "username"),
			))
		}
	}
	if prNumber <= 0 || reviewer == "" {
		return forge.PRApprovalEvent{}, true, false
	}
	return forge.PRApprovalEvent{
		Namespace: namespace,
		RepoOwner: repoOwner,
		RepoName:  repoName,
		PRNumber:  prNumber,
		HeadSHA:   headSHA,
		Reviewer:  reviewer,
		Body:      strings.TrimSpace(mapStringField(reviewMap, "body")),
		State:     state,
	}, true, true
}

// SyncAutomation updates the registered webhook routes for an Automation and its Playbook.
// Paths already owned by a different Automation are preserved without overwrite.
func (h *WebhookHandler) SyncAutomation(ctx context.Context, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) {
	if auto == nil {
		return
	}
	resolved, err := ResolveAutomationObject(ctx, h.k8sClient, auto, pb)
	if err != nil || resolved.Playbook == nil {
		h.RemoveAutomation(auto.Namespace, auto.Name)
		return
	}
	if auto.Spec.Suspended {
		h.RemoveAutomation(auto.Namespace, auto.Name)
		return
	}
	key := auto.Namespace + "/" + auto.Name

	h.mu.Lock()
	defer h.mu.Unlock()

	h.removeAutomationLocked(key)
	var paths []string
	for idx, trig := range resolved.Playbook.Spec.Triggers {
		if trig.Webhook == nil {
			continue
		}
		norm := normalizeWebhookPath(trig.Webhook.Path)
		if norm == "" {
			continue
		}
		if existing, occupied := h.routesByPath[norm]; occupied && existing.ownerKey() != key {
			h.logger.Warn("refusing to overwrite webhook route owned by another automation",
				slog.String("path", norm),
				slog.String("existing_owner", existing.ownerKey()),
				slog.String("conflicting_automation", key),
			)
			continue
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("webhook-%d", idx)
		}
		h.routesByPath[norm] = webhookRoute{
			namespace:      auto.Namespace,
			automationName: auto.Name,
			triggerName:    trigName,
			spec:           *trig.Webhook,
		}
		paths = append(paths, norm)
	}
	if len(paths) > 0 {
		h.automationPaths[key] = paths
	}
}

// RemoveAutomation unregisters all webhook routes owned by the named Automation.
func (h *WebhookHandler) RemoveAutomation(namespace, name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeAutomationLocked(namespace + "/" + name)
}

func (h *WebhookHandler) removeAutomationLocked(key string) {
	for _, p := range h.automationPaths[key] {
		if existing, ok := h.routesByPath[p]; ok && existing.ownerKey() == key {
			delete(h.routesByPath, p)
		}
	}
	delete(h.automationPaths, key)
}

// ServeHTTP handles incoming HTTP webhook and CloudEvents v1.0 POST requests.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if normalizeWebhookPath(r.URL.Path) == SlackInteractiveWebhookPath && h.slackInteractiveHandler != nil {
		h.slackInteractiveHandler.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost {
		h.writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	route, ok := h.lookupRoute(r.URL.Path)
	if !ok {
		h.writeJSON(w, http.StatusNotFound, map[string]string{"error": "webhook route not found"})
		return
	}

	resolved, err := ResolveAutomation(r.Context(), h.k8sClient, route.namespace, route.automationName)
	if err != nil {
		h.writeJSON(w, http.StatusNotFound, map[string]string{"error": "automation not found"})
		return
	}
	auto := resolved.Automation
	if auto.Spec.Suspended {
		h.writeJSON(w, http.StatusConflict, map[string]string{"status": "suspended"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}
	if len(body) > maxWebhookBodyBytes {
		h.writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "payload exceeds 1 MiB limit"})
		return
	}

	var (
		connectorType faberv1beta1.ConnectorType
		connectorName string
		authMethod    webhookAuthMethod
	)
	if route.spec.ConnectorRef != nil {
		conn, connErr := ResolveConnector(r.Context(), h.secretReader(), route.namespace, "", route.spec.ConnectorRef, auto.Spec.ConnectorRefs)
		if connErr != nil {
			h.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "webhook auth connector unavailable"})
			return
		}
		connectorType = conn.Spec.Type
		connectorName = conn.Name
		if conn.Spec.SecretRef != nil {
			var authErr error
			authMethod, authErr = h.verifyAuth(r.Context(), route.namespace, connectorType, *conn.Spec.SecretRef, conn.Spec.Config, r.Header, body)
			if authErr != nil {
				h.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": authErr.Error()})
				return
			}
		}
	}

	incomingDepth, hasDepthHeader := parseTriggerDepthHeader(r.Header.Get(HeaderTriggerDepth))
	if hasDepthHeader && incomingDepth >= MaxTriggerDepth {
		h.logger.Warn("dropped webhook trigger because loop depth exceeded",
			slog.String("automation", auto.Name),
			slog.String("trigger", route.triggerName),
			slog.Int("trigger_depth", incomingDepth),
			slog.Int("max_trigger_depth", MaxTriggerDepth),
		)
		h.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"status":       "dropped",
			"reason":       "loop_depth_exceeded",
			"automation":   auto.Name,
			"triggerDepth": incomingDepth,
			"maxDepth":     MaxTriggerDepth,
		})
		return
	}

	eventMap, triggerSource, err := parseIncomingEventForConnector(connectorType, r.Header, body, route.spec.CloudEvent)
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if connectorType == faberv1beta1.ConnectorTypeSlack && strings.EqualFold(mapStringField(eventMap, "type"), "url_verification") {
		if challenge := mapStringField(eventMap, "challenge"); challenge != "" {
			h.writeJSON(w, http.StatusOK, map[string]string{"challenge": challenge})
			return
		}
	}

	// Generic HMAC verification prefers the GitHub header when both are present.
	// Pull request controls also identify a route configured for GitHub deliveries.
	if authMethod == webhookAuthGenericHMAC && connectorType == faberv1beta1.ConnectorTypeWebhook && route.spec.PullRequest != nil && strings.TrimSpace(r.Header.Get("X-Hub-Signature-256")) != "" {
		authMethod = webhookAuthGitHubHMAC
	}
	rxTarget := extractVerifiedReactionTarget(
		r.Context(),
		h.k8sClient,
		route.namespace,
		auto,
		connectorType,
		connectorName,
		authMethod,
		r.Header,
		eventMap,
	)

	if revEv, isReviewEvent, isApproved := parsePRReviewApprovalWebhook(r.Header, eventMap, route.namespace); isReviewEvent {
		if authMethod != webhookAuthGitHubHMAC || !strings.EqualFold(strings.TrimSpace(r.Header.Get("X-GitHub-Event")), "pull_request_review") {
			h.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "pull request reviews require a verified GitHub webhook signature"})
			return
		}
		if !isApproved {
			h.writeJSON(w, http.StatusAccepted, map[string]string{
				"status": "ignored",
				"reason": "review_not_approved",
			})
			return
		}
		h.mu.RLock()
		handler := h.onPRReviewApproval
		h.mu.RUnlock()
		if handler == nil {
			h.writeJSON(w, http.StatusAccepted, map[string]string{
				"status": "ignored",
				"reason": "no_pr_approval_handler",
			})
			return
		}
		handled, appErr := handler(r.Context(), revEv)
		if appErr != nil {
			h.logger.Warn("pr review approval webhook failed",
				slog.Int("pr", revEv.PRNumber),
				slog.String("reviewer", revEv.Reviewer),
				slog.Any("error", appErr),
			)
			h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to process pull request approval"})
			return
		}
		if handled {
			h.writeJSON(w, http.StatusOK, map[string]any{
				"status":   "pr_approval_recorded",
				"prNumber": revEv.PRNumber,
				"reviewer": revEv.Reviewer,
			})
			return
		}
		h.writeJSON(w, http.StatusAccepted, map[string]string{
			"status": "ignored",
			"reason": "no_matching_waiting_run",
		})
		return
	}

	var prEv parsedPREvent
	if route.spec.PullRequest != nil {
		prEv = parsePRWebhookEvent(r.Header, eventMap, route.spec.PullRequest)
		if prEv.IsPREvent {
			if prEv.IsCommentEvent {
				if !prEv.IsCommentCommand {
					h.writeJSON(w, http.StatusAccepted, map[string]string{
						"status": "ignored",
						"reason": "no_matching_command",
					})
					return
				}
				if denyCode, denyBody := h.verifyPRCommentCommand(r.Context(), auto, route, &prEv); denyCode != 0 {
					h.writeJSON(w, denyCode, denyBody)
					return
				}
			}
			eventMap["pr"] = prEv.toCELMap()
		}
	}

	flatHeaders := flattenHeaders(r.Header)
	if route.spec.PullRequest != nil && prEv.IsPREvent && !prEv.IsCommentCommand {
		if suppressed, verifiedRun, verifiedDigest := h.checkVerifiedUpgradePRSuppression(r.Context(), auto, &prEv); suppressed {
			posted := false
			if route.spec.PullRequest.PostSkippedStatus {
				posted = h.postPRSkippedCommitStatus(r.Context(), auto, route.spec.PullRequest, prEv)
			}
			if h.audit != nil {
				h.audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventTriggerDropped,
					Namespace: auto.Namespace,
					Policy:    auto.Name,
					Actor:     triggerSource,
					Outcome:   "skipped",
					Reason:    "faber_verified_upgrade",
					CommitSHA: prEv.HeadSHA,
					Details: map[string]any{
						"trigger":       route.triggerName,
						"prNumber":      prEv.Number,
						"verifiedRun":   verifiedRun,
						"verdictDigest": verifiedDigest,
						"statusPosted":  posted,
					},
				})
			}
			h.writeJSON(w, http.StatusAccepted, map[string]any{
				"status":        "skipped",
				"reason":        "faber_verified_upgrade",
				"runName":       verifiedRun,
				"verdictDigest": verifiedDigest,
				"statusPosted":  posted,
				"context":       route.spec.PullRequest.EffectiveCommitStatusContext(),
			})
			return
		}
	}
	if !prEv.IsCommentCommand {
		matched, err := h.cel.EvalMatch(route.spec.Match, eventMap, flatHeaders)
		if err != nil {
			h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		if !matched {
			if route.spec.PullRequest != nil && prEv.IsPREvent && route.spec.PullRequest.PostSkippedStatus {
				posted := h.postPRSkippedCommitStatus(r.Context(), auto, route.spec.PullRequest, prEv)
				h.writeJSON(w, http.StatusAccepted, map[string]any{
					"status":       "skipped",
					"reason":       "match_false",
					"statusPosted": posted,
					"context":      route.spec.PullRequest.EffectiveCommitStatusContext(),
				})
				return
			}
			h.writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored", "reason": "match_false"})
			return
		}
	}

	inputJSON, err := h.cel.EvalInput(route.spec.Input, eventMap, flatHeaders)
	if err != nil {
		h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}

	var inputMap map[string]any
	if err := json.Unmarshal(inputJSON, &inputMap); err != nil {
		inputMap = map[string]any{}
	}
	if route.spec.PullRequest != nil && prEv.IsPREvent {
		enriched, enrichErr := enrichPRRunInput(inputMap, prEv)
		if enrichErr == nil {
			inputJSON = enriched
		}
	}

	dedupeKey, err := h.cel.EvalDedupeKey(resolved.DedupeKey, inputMap)
	if err != nil {
		h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if dedupeKey == "" && route.spec.PullRequest != nil && prEv.IsPREvent && prEv.Number > 0 {
		dedupeKey = fmt.Sprintf("pr-%d", prEv.Number)
	}
	if dedupeKey == "" {
		dedupeKey = firstNonEmpty(
			inputStringField(inputMap, "dedupeKey"),
			mapStringField(eventMap, "dedupeKey"),
			mapStringField(eventMap, "faberdedupekey"),
			DefaultDedupeKey(auto.Name, inputMap),
		)
	}

	corrSpec := resolveCorrelationSpec(resolved.Correlation)
	if corrSpec.Enabled && h.correlator != nil {
		var annotations map[string]string
		if hasDepthHeader {
			annotations = map[string]string{
				AnnotationTriggerDepth: strconv.Itoa(incomingDepth),
			}
		}
		ev := buildCorrelatedEvent(auto, triggerSource, route.triggerName, dedupeKey, inputMap, annotations, h.now())
		if submitErr := h.correlator.Submit(context.WithoutCancel(r.Context()), corrSpec, ev); submitErr != nil {
			h.logger.Error("submit correlated webhook event failed", slog.Any("error", submitErr))
			h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to correlate webhook event"})
			return
		}
		h.writeJSON(w, http.StatusAccepted, map[string]string{
			"status":        "correlated",
			"automation":    auto.Name,
			"groupBy":       corrSpec.GroupBy,
			"dedupeKey":     dedupeKey,
			"triggerSource": triggerSource,
		})
		return
	}

	h.queueGate.Lock()

	if route.spec.PullRequest != nil && prEv.IsPREvent && prEv.Number > 0 {
		if !prEv.IsCommentCommand {
			settleDur := route.spec.PullRequest.EffectiveSettle()
			if settleDur > 0 {
				coalescedName, settleUntil, coalesced, err := h.coalesceSettlingPRRun(r.Context(), auto, prEv, dedupeKey, inputJSON, settleDur)
				if err != nil {
					h.queueGate.Unlock()
					h.logger.Error("coalesce settling PR run failed", slog.Any("error", err))
					h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to coalesce settling PR run"})
					return
				}
				if coalesced {
					h.queueGate.Unlock()
					h.writeJSON(w, http.StatusAccepted, map[string]string{
						"status":      "coalesced",
						"runName":     coalescedName,
						"dedupeKey":   dedupeKey,
						"headSHA":     prEv.HeadSHA,
						"settleUntil": settleUntil.UTC().Format(time.RFC3339),
					})
					return
				}
			}

			maxRuns := route.spec.PullRequest.EffectiveMaxRunsPerPR()
			if maxRuns > 0 {
				prRunCount, err := h.countRunsForPR(r.Context(), auto, prEv.Number, dedupeKey)
				if err != nil {
					h.queueGate.Unlock()
					h.logger.Error("count runs for PR failed", slog.Any("error", err))
					h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check maxRunsPerPR"})
					return
				}
				if prRunCount >= int(maxRuns) {
					h.queueGate.Unlock()
					if h.audit != nil {
						h.audit.Record(observability.AuditEvent{
							EventType: observability.AuditEventTriggerDropped,
							Namespace: auto.Namespace,
							Policy:    auto.Name,
							Actor:     triggerSource,
							Outcome:   "dropped",
							Reason:    "max_runs_per_pr_reached",
							Details: map[string]any{
								"trigger":      route.triggerName,
								"prNumber":     prEv.Number,
								"runs":         prRunCount,
								"maxRunsPerPR": maxRuns,
							},
						})
					}
					h.writeJSON(w, http.StatusAccepted, map[string]any{
						"status":       "skipped",
						"reason":       "max_runs_per_pr_reached",
						"prNumber":     prEv.Number,
						"runs":         prRunCount,
						"maxRunsPerPR": maxRuns,
					})
					return
				}
			}
		}
	} else if dedupeKey != "" {
		coalescedName, err := h.findSettlingRun(r.Context(), resolved, dedupeKey)
		if err != nil {
			h.queueGate.Unlock()
			h.logger.Error("check settling runs failed", slog.Any("error", err))
			h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check active runs"})
			return
		}
		if coalescedName != "" {
			h.queueGate.Unlock()
			h.writeJSON(w, http.StatusAccepted, map[string]string{
				"status":    "coalesced",
				"runName":   coalescedName,
				"dedupeKey": dedupeKey,
			})
			return
		}

		cooledDown, err := h.isCooledDown(r.Context(), resolved, dedupeKey)
		if err != nil {
			h.queueGate.Unlock()
			h.logger.Error("check cooldown failed", slog.Any("error", err))
			h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check cooldown"})
			return
		}
		if cooledDown {
			h.queueGate.Unlock()
			h.writeJSON(w, http.StatusAccepted, map[string]string{
				"status":    "cooldown",
				"dedupeKey": dedupeKey,
			})
			return
		}
	}

	maxQueued := effectiveMaxQueuedRuns(&resolved.Limits)
	queuedCount, err := h.queueGate.CountQueuedOrActive(r.Context(), h.k8sClient, auto.Namespace, auto.Name)
	if err != nil {
		h.queueGate.Unlock()
		h.logger.Error("count queued runs failed", slog.Any("error", err))
		h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check queued runs"})
		return
	}
	if queuedCount >= maxQueued {
		h.queueGate.Unlock()
		h.logger.Warn("dropped webhook trigger because automation queue is full",
			slog.String("automation", auto.Name),
			slog.String("trigger", route.triggerName),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("queued_runs", queuedCount),
			slog.Int("max_queued_runs", maxQueued),
		)
		if h.metrics != nil {
			h.metrics.IncTriggerDropped(auto.Name, observability.TriggerDropReasonQueueFull)
		}
		h.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: auto.Namespace,
			Policy:    auto.Name,
			Actor:     triggerSource,
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonQueueFull,
			Details: map[string]any{
				"trigger":       route.triggerName,
				"dedupeKey":     dedupeKey,
				"queuedRuns":    queuedCount,
				"maxQueuedRuns": maxQueued,
			},
		})
		h.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"status":        "dropped",
			"reason":        observability.TriggerDropReasonQueueFull,
			"automation":    auto.Name,
			"queuedRuns":    queuedCount,
			"maxQueuedRuns": maxQueued,
		})
		return
	}

	var annotations map[string]string
	setAnnotation := func(k, v string) {
		if strings.TrimSpace(v) == "" {
			return
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[k] = v
	}
	if hasDepthHeader {
		setAnnotation(AnnotationTriggerDepth, strconv.Itoa(incomingDepth))
	}
	if route.spec.PullRequest != nil && prEv.IsPREvent {
		if prEv.Number > 0 {
			setAnnotation(faberv1beta1.AnnotationPRNumber, strconv.Itoa(prEv.Number))
		}
		setAnnotation(faberv1beta1.AnnotationPRHeadSHA, prEv.HeadSHA)
		setAnnotation(faberv1beta1.AnnotationPRHeadRef, prEv.HeadRef)
		if prEv.IsCommentCommand {
			setAnnotation(faberv1beta1.AnnotationPRCommand, prEv.MatchedCommand)
			setAnnotation(faberv1beta1.AnnotationPRCommandActor, prEv.Commenter)
		} else if settleDur := route.spec.PullRequest.EffectiveSettle(); settleDur > 0 {
			setAnnotation(faberv1beta1.AnnotationPRSettleUntil, h.now().UTC().Add(settleDur).Format(time.RFC3339Nano))
		}
	}
	applyReactionAnnotations(setAnnotation, rxTarget)

	runTargetHint := dedupeKey
	if route.spec.PullRequest != nil && prEv.IsPREvent && prEv.Number > 0 {
		runTargetHint = fmt.Sprintf("pr-%d", prEv.Number)
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(auto.Name, runTargetHint, dedupeKey),
			Namespace: auto.Namespace,
			Labels: map[string]string{
				LabelAutomation:    auto.Name,
				LabelTriggerSource: triggerSource,
			},
			Annotations: annotations,
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: triggerSource,
			TriggerOrigin: faberv1beta1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: inputJSON},
		},
	}
	if err := h.k8sClient.Create(r.Context(), run); err != nil {
		h.queueGate.Unlock()
		h.logger.Error("create automation run from webhook failed", slog.Any("error", err))
		h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create automation run"})
		return
	}
	h.queueGate.RecordCreated(run.Namespace, auto.Name, run.Name)
	h.queueGate.Unlock()

	h.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    auto.Name,
		Actor:     triggerSource,
		Outcome:   "accepted",
		Details: map[string]any{
			"runName":       run.Name,
			"trigger":       route.triggerName,
			"triggerSource": triggerSource,
			"dedupeKey":     dedupeKey,
		},
	})

	h.writeJSON(w, http.StatusCreated, map[string]string{
		"status":        "accepted",
		"runName":       run.Name,
		"namespace":     run.Namespace,
		"dedupeKey":     dedupeKey,
		"triggerSource": triggerSource,
	})
}

func (h *WebhookHandler) secretReader() client.Reader {
	if h.apiReader != nil {
		return h.apiReader
	}
	return h.k8sClient
}

func (h *WebhookHandler) lookupRoute(rawPath string) (webhookRoute, bool) {
	norm := normalizeWebhookPath(rawPath)
	h.mu.RLock()
	defer h.mu.RUnlock()

	if r, ok := h.routesByPath[norm]; ok {
		return r, true
	}
	if strings.HasPrefix(norm, webhookPrefix+"/") {
		stripped := strings.TrimPrefix(norm, webhookPrefix)
		if r, ok := h.routesByPath[stripped]; ok {
			return r, true
		}
	}
	return webhookRoute{}, false
}

func (h *WebhookHandler) verifyAuth(
	ctx context.Context,
	namespace string,
	connectorType faberv1beta1.ConnectorType,
	ref faberv1beta1.SecretKeyRef,
	connConfig map[string]string,
	headers http.Header,
	body []byte,
) (webhookAuthMethod, error) {
	var sec corev1.Secret
	if err := h.secretReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return webhookAuthNone, errors.New("webhook auth secret unavailable")
	}

	if connectorType == faberv1beta1.ConnectorTypeSlack {
		signingSecret := resolveSlackSigningSecret(&sec, connConfig)
		if len(signingSecret) == 0 {
			return webhookAuthNone, errors.New("webhook auth secret key empty")
		}
		if err := slack.VerifyRequestSignature(
			signingSecret,
			headers.Get(slack.HeaderSlackRequestTimestamp),
			headers.Get(slack.HeaderSlackSignature),
			body,
			h.now().UTC(),
			slack.DefaultMaxReplayWindow,
		); err != nil {
			return webhookAuthNone, err
		}
		return webhookAuthSlackSignature, nil
	}

	secretVal, ok := sec.Data[ref.Key]
	if !ok || len(secretVal) == 0 {
		return webhookAuthNone, errors.New("webhook auth secret key empty")
	}

	if connectorType == faberv1beta1.ConnectorTypePagerDuty || strings.TrimSpace(headers.Get(connector.HeaderPagerDutySignature)) != "" {
		if err := connector.VerifyPagerDutySignature(secretVal, headers.Get(connector.HeaderPagerDutySignature), body); err != nil {
			return webhookAuthNone, err
		}
		return webhookAuthPagerDutySignature, nil
	}

	if authHeader := strings.TrimSpace(headers.Get("Authorization")); strings.HasPrefix(authHeader, "Bearer ") {
		token := []byte(strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")))
		if subtle.ConstantTimeCompare(token, secretVal) == 1 {
			return webhookAuthBearer, nil
		}
		return webhookAuthNone, errors.New("invalid bearer token")
	}

	hubSig := strings.TrimSpace(headers.Get("X-Hub-Signature-256"))
	sigHeader := hubSig
	if sigHeader == "" {
		sigHeader = strings.TrimSpace(headers.Get("X-Faber-Signature-256"))
	}
	if sigHeader != "" {
		hexSig := strings.TrimPrefix(sigHeader, "sha256=")
		provided, err := hex.DecodeString(hexSig)
		if err != nil {
			return webhookAuthNone, errors.New("malformed hmac signature")
		}
		mac := hmac.New(sha256.New, secretVal)
		mac.Write(body)
		expected := mac.Sum(nil)
		if hmac.Equal(provided, expected) {
			// Generic webhooks accept either HMAC header, but only a route
			// configured for GitHub (via webhookProvider or PullRequest controls)
			// can use a verified hub signature for reactions.
			if hubSig != "" && connectorType == faberv1beta1.ConnectorTypeWebhook && connConfig["webhookProvider"] == "github" {
				return webhookAuthGitHubHMAC, nil
			}
			return webhookAuthGenericHMAC, nil
		}
		return webhookAuthNone, errors.New("invalid hmac signature")
	}

	return webhookAuthNone, errors.New("missing webhook authentication header")
}

func (h *WebhookHandler) findSettlingRun(ctx context.Context, resolved *ResolvedAutomation, dedupeKey string) (string, error) {
	if resolved.Limits.SettleWindow == nil || resolved.Limits.SettleWindow.Duration <= 0 {
		return "", nil
	}
	var list faberv1beta1.AutomationRunList
	if err := h.k8sClient.List(ctx, &list, client.InNamespace(resolved.Automation.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != resolved.Automation.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.Phase == "" || r.Status.Phase == faberv1beta1.RunPhasePending || r.Status.Phase == faberv1beta1.RunPhaseSettling {
			return r.Name, nil
		}
	}
	return "", nil
}

func (h *WebhookHandler) isCooledDown(ctx context.Context, resolved *ResolvedAutomation, dedupeKey string) (bool, error) {
	if resolved.Limits.Cooldown == nil || resolved.Limits.Cooldown.Duration <= 0 {
		return false, nil
	}
	cutoff := h.now().UTC().Add(-resolved.Limits.Cooldown.Duration)
	maxPerKey := 1

	recentCount := 0
	if h.store != nil {
		records, err := h.store.ListRecentByDedupeKey(ctx, resolved.Automation.Name, dedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		for _, rec := range records {
			if rec.Phase == string(faberv1beta1.RunPhaseSkipped) || rec.Phase == string(faberv1beta1.RunPhaseCancelled) {
				continue
			}
			if !rec.FinishedAt.Before(cutoff) {
				recentCount++
			}
		}
		if recentCount >= maxPerKey {
			return true, nil
		}
	}

	var list faberv1beta1.AutomationRunList
	if err := h.k8sClient.List(ctx, &list, client.InNamespace(resolved.Automation.Namespace)); err != nil {
		return false, err
	}
	k8sCount := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != resolved.Automation.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.FinishedAt != nil && !r.Status.FinishedAt.Time.Before(cutoff) &&
			r.Status.Phase != faberv1beta1.RunPhaseSkipped &&
			r.Status.Phase != faberv1beta1.RunPhaseCancelled {
			k8sCount++
		}
	}
	return k8sCount >= maxPerKey, nil
}

func parseIncomingEventForConnector(
	connectorType faberv1beta1.ConnectorType,
	headers http.Header,
	body []byte,
	requireCloudEvent bool,
) (map[string]any, string, error) {
	if !requireCloudEvent {
		envelopes, matched, err := connector.ParseWebhookPayload(connectorType, headers, body)
		if err != nil {
			return nil, "", err
		}
		if matched && len(envelopes) > 0 {
			return buildNormalizedAlertEventMap(envelopes), envelopes[0].Source, nil
		}
	}
	return parseIncomingEvent(headers, body, requireCloudEvent)
}

func buildNormalizedAlertEventMap(envelopes []connector.AlertEnvelope) map[string]any {
	primary := envelopes[0]
	for _, env := range envelopes {
		if env.Status == connector.AlertStatusFiring {
			primary = env
			break
		}
	}
	allAlerts := make([]any, 0, len(envelopes))
	for _, env := range envelopes {
		allAlerts = append(allAlerts, env.ToMap())
	}
	primaryMap := primary.ToMap()
	eventMap := make(map[string]any, len(primaryMap)+2)
	for k, v := range primaryMap {
		eventMap[k] = v
	}
	eventMap["alert"] = primaryMap
	eventMap["alerts"] = allAlerts
	return eventMap
}

func parseIncomingEvent(headers http.Header, body []byte, requireCloudEvent bool) (map[string]any, string, error) {
	ct := strings.ToLower(strings.TrimSpace(headers.Get("Content-Type")))
	isBinaryCE := strings.TrimSpace(headers.Get("ce-specversion")) != ""
	isStructuredCE := strings.Contains(ct, "application/cloudevents+json")

	if isBinaryCE {
		specVer := strings.TrimSpace(headers.Get("ce-specversion"))
		if specVer != "1.0" {
			return nil, "", fmt.Errorf("unsupported CloudEvents specversion %q", specVer)
		}
		ceID := strings.TrimSpace(headers.Get("ce-id"))
		ceSource := strings.TrimSpace(headers.Get("ce-source"))
		ceType := strings.TrimSpace(headers.Get("ce-type"))
		if ceID == "" || ceSource == "" || ceType == "" {
			return nil, "", errors.New("binary CloudEvent missing required ce-id, ce-source or ce-type header")
		}

		event := map[string]any{
			"specversion": specVer,
			"id":          ceID,
			"source":      ceSource,
			"type":        ceType,
		}
		for k, vals := range headers {
			lower := strings.ToLower(k)
			if strings.HasPrefix(lower, "ce-") && len(vals) > 0 {
				attr := strings.TrimPrefix(lower, "ce-")
				event[attr] = vals[0]
			}
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			var data any
			if err := json.Unmarshal(body, &data); err == nil {
				event["data"] = data
			} else {
				event["data"] = string(body)
			}
		}
		enrichAppIncidentCloudEvent(event)
		return event, "cloudevent", nil
	}

	if isStructuredCE || requireCloudEvent {
		var event map[string]any
		if err := json.Unmarshal(body, &event); err != nil {
			return nil, "", fmt.Errorf("invalid CloudEvent JSON: %w", err)
		}
		specVer := mapStringField(event, "specversion")
		ceID := mapStringField(event, "id")
		ceSource := mapStringField(event, "source")
		ceType := mapStringField(event, "type")
		if specVer != "1.0" || ceID == "" || ceSource == "" || ceType == "" {
			return nil, "", errors.New("structured CloudEvent requires specversion 1.0, id, source and type")
		}
		enrichAppIncidentCloudEvent(event)
		return event, "cloudevent", nil
	}

	if len(strings.TrimSpace(string(body))) == 0 {
		return map[string]any{}, "webhook", nil
	}
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return nil, "", fmt.Errorf("invalid webhook JSON payload: %w", err)
	}
	return event, "webhook", nil
}

func mapStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func enrichAppIncidentCloudEvent(event map[string]any) {
	if event == nil || mapStringField(event, "type") != AppIncidentCloudEventType {
		return
	}

	var dataMap map[string]any
	if rawData, ok := event["data"].(map[string]any); ok {
		dataMap = rawData
	}

	subject := firstNonEmpty(mapStringField(dataMap, "subject"), mapStringField(event, "subject"))
	dedupeKey := firstNonEmpty(
		mapStringField(dataMap, "dedupeKey"),
		mapStringField(event, "faberdedupekey"),
		mapStringField(event, "dedupeKey"),
	)
	severity := firstNonEmpty(mapStringField(dataMap, "severity"), mapStringField(event, "severity"))
	summary := firstNonEmpty(mapStringField(dataMap, "summary"), mapStringField(event, "summary"))
	component := firstNonEmpty(mapStringField(dataMap, "component"), mapStringField(event, "component"))
	errMsg := firstNonEmpty(mapStringField(dataMap, "error"), mapStringField(event, "error"))

	var metadata any
	if dataMap != nil {
		if md, exists := dataMap["metadata"]; exists && md != nil {
			metadata = md
		}
	}
	if metadata == nil {
		if md, exists := event["metadata"]; exists && md != nil {
			metadata = md
		}
	}

	if subject != "" {
		event["subject"] = subject
		if dataMap != nil && mapStringField(dataMap, "subject") == "" {
			dataMap["subject"] = subject
		}
	}
	if dedupeKey != "" {
		event["dedupeKey"] = dedupeKey
		if dataMap != nil && mapStringField(dataMap, "dedupeKey") == "" {
			dataMap["dedupeKey"] = dedupeKey
		}
	}
	if severity != "" {
		event["severity"] = severity
	}
	if summary != "" {
		event["summary"] = summary
	}
	if component != "" {
		event["component"] = component
	}
	if errMsg != "" {
		event["error"] = errMsg
	}
	if metadata != nil {
		event["metadata"] = metadata
	}
}

func flattenHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) > 0 {
			out[strings.ToLower(k)] = vals[0]
		}
	}
	return out
}

func normalizeWebhookPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

func parseTriggerDepthHeader(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed < 0 {
		return MaxTriggerDepth, true
	}
	return parsed, true
}

func (h *WebhookHandler) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		h.logger.Warn("encode webhook json response failed", slog.Any("error", err))
	}
}

// WebhookRouteSyncer keeps WebhookHandler routes synchronized with Automation
// objects on ALL replicas (leader and standbys) by implementing NeedLeaderElection() == false.
type WebhookRouteSyncer struct {
	Cache           ctrlcache.Cache
	Reader          client.Reader
	Handler         *WebhookHandler
	WatchNamespaces []string
	Logger          *slog.Logger
}

// NeedLeaderElection returns false so standby replicas also maintain live webhook routes.
func (*WebhookRouteSyncer) NeedLeaderElection() bool {
	return false
}

// Start registers Automation informer event handlers (or performs an initial
// list sync when Cache is nil) and blocks until ctx is cancelled.
func (s *WebhookRouteSyncer) Start(ctx context.Context) error {
	if s == nil || s.Handler == nil {
		return nil
	}
	logger := s.Logger
	if logger == nil {
		logger = slog.Default()
	}

	if s.Cache != nil {
		inf, err := s.Cache.GetInformer(ctx, &faberv1beta1.Automation{})
		if err != nil {
			return fmt.Errorf("trigger: get Automation informer for webhook route sync: %w", err)
		}
		_, err = inf.AddEventHandler(clientcache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				s.applyAutomationObj(ctx, obj)
			},
			UpdateFunc: func(_, newObj any) {
				s.applyAutomationObj(ctx, newObj)
			},
			DeleteFunc: func(obj any) {
				s.removeAutomationObj(obj)
			},
		})
		if err != nil {
			return fmt.Errorf("trigger: add Automation event handler for webhook route sync: %w", err)
		}
		if !s.Cache.WaitForCacheSync(ctx) {
			return ctx.Err()
		}
		if err := s.SyncOnce(ctx); err != nil {
			logger.Warn("initial webhook route sync failed", slog.Any("error", err))
		}
		<-ctx.Done()
		return nil
	}

	if err := s.SyncOnce(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

// SyncOnce lists all Automation objects from Reader (or Cache) and syncs
// their webhook routes into Handler.
func (s *WebhookRouteSyncer) SyncOnce(ctx context.Context) error {
	if s == nil || s.Handler == nil {
		return nil
	}
	reader := s.Reader
	if reader == nil && s.Cache != nil {
		reader = s.Cache
	}
	if reader == nil {
		return nil
	}
	watched := NormalizeWatchNamespaces(s.WatchNamespaces)
	var items []faberv1beta1.Automation
	if len(watched) > 0 {
		for _, ns := range watched {
			var list faberv1beta1.AutomationList
			if err := reader.List(ctx, &list, client.InNamespace(ns)); err != nil {
				return fmt.Errorf("trigger: list Automations in namespace %q for webhook route sync: %w", ns, err)
			}
			items = append(items, list.Items...)
		}
	} else {
		var list faberv1beta1.AutomationList
		if err := reader.List(ctx, &list); err != nil {
			return fmt.Errorf("trigger: list Automations for webhook route sync: %w", err)
		}
		items = list.Items
	}
	for i := range items {
		auto := &items[i]
		if auto.Spec.Suspended {
			s.Handler.RemoveAutomation(auto.Namespace, auto.Name)
		} else {
			s.Handler.SyncAutomation(ctx, auto, nil)
		}
	}
	return nil
}

func (s *WebhookRouteSyncer) applyAutomationObj(ctx context.Context, obj any) {
	auto := asAutomation(obj)
	if auto == nil {
		return
	}
	if auto.Spec.Suspended {
		s.Handler.RemoveAutomation(auto.Namespace, auto.Name)
		return
	}
	s.Handler.SyncAutomation(ctx, auto, nil)
}

func (s *WebhookRouteSyncer) removeAutomationObj(obj any) {
	auto := asAutomation(obj)
	if auto == nil {
		return
	}
	s.Handler.RemoveAutomation(auto.Namespace, auto.Name)
}

func asAutomation(obj any) *faberv1beta1.Automation {
	if tombstone, ok := obj.(clientcache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	auto, ok := obj.(*faberv1beta1.Automation)
	if !ok {
		return nil
	}
	return auto
}
