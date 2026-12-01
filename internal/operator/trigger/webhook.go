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

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/store"
)

const (
	maxWebhookBodyBytes = 1 << 20 // 1 MiB
	webhookPrefix       = "/webhooks"

	// HeaderTriggerDepth propagates follow-up fan-out depth across HTTP webhooks
	// and CloudEvents to prevent indirect policy trigger loops.
	HeaderTriggerDepth = "X-Faber-Trigger-Depth"
	// AnnotationTriggerDepth tracks follow-up TriggerPolicy fan-out depth on RemediationRun CRs.
	AnnotationTriggerDepth = "faberops.dev/trigger-depth"
	// MaxTriggerDepth caps direct and indirect policy fan-out depth at 1 hop.
	MaxTriggerDepth = 1
	// AppIncidentCloudEventType is the CloudEvents v1.0 type emitted by pkg/trigger.
	AppIncidentCloudEventType = "dev.faberops.app.incident"
)

type webhookRoute struct {
	namespace   string
	policyName  string
	triggerName string
	spec        faberv1alpha1.WebhookTrigger
}

func (r webhookRoute) ownerKey() string {
	return r.namespace + "/" + r.policyName
}

// WebhookHandlerConfig configures the HTTP webhook and CloudEvents v1.0 handler.
type WebhookHandlerConfig struct {
	K8sClient  client.Client
	APIReader  client.Reader
	QueueGate  *PolicyQueueGate
	Store      store.RunStore
	Metrics    *observability.Metrics
	Audit      *observability.AuditLogger
	CEL        *CELEvaluator
	Correlator EventCorrelator
	Logger     *slog.Logger
	Now        func() time.Time
}

// WebhookHandler accepts HTTP webhooks and CloudEvents v1.0 (structured JSON
// and binary ce-* headers), enforces HMAC or Bearer auth, evaluates CEL match,
// input and dedupeKey rules, handles settleWindow coalescing and cooldown, and
// creates RemediationRun CRs.
type WebhookHandler struct {
	k8sClient  client.Client
	queueGate  *PolicyQueueGate
	store      store.RunStore
	metrics    *observability.Metrics
	audit      *observability.AuditLogger
	cel        *CELEvaluator
	correlator EventCorrelator
	logger     *slog.Logger
	now        func() time.Time

	mu           sync.RWMutex
	routesByPath map[string]webhookRoute
	policyPaths  map[string][]string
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
		k8sClient:    cfg.K8sClient,
		queueGate:    gate,
		store:        cfg.Store,
		metrics:      cfg.Metrics,
		audit:        cfg.Audit,
		cel:          celEval,
		correlator:   cfg.Correlator,
		logger:       logger,
		now:          nowFn,
		routesByPath: make(map[string]webhookRoute),
		policyPaths:  make(map[string][]string),
	}, nil
}

// SyncPolicy updates the registered webhook routes for a MaintenancePolicy.
// Paths already owned by a different policy are preserved without overwrite.
func (h *WebhookHandler) SyncPolicy(policy *faberv1alpha1.MaintenancePolicy) {
	if policy == nil {
		return
	}
	if expanded, err := presets.ExpandPolicy(policy); err == nil {
		policy = expanded
	}
	h.syncExpandedPolicy(policy)
}

// SyncPolicyContext resolves any referenced PolicyTemplate using ctx before
// updating the registered webhook routes for policy.
func (h *WebhookHandler) SyncPolicyContext(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy) {
	if policy == nil {
		return
	}
	if h.k8sClient != nil && policy.Spec.TemplateRef != nil {
		if expanded, _, err := presets.ResolvePolicy(ctx, h.k8sClient, policy); err == nil && expanded != nil {
			policy = expanded
		}
	} else if expanded, err := presets.ExpandPolicy(policy); err == nil {
		policy = expanded
	}
	h.syncExpandedPolicy(policy)
}

func (h *WebhookHandler) syncExpandedPolicy(policy *faberv1alpha1.MaintenancePolicy) {
	key := policy.Namespace + "/" + policy.Name

	h.mu.Lock()
	defer h.mu.Unlock()

	h.removePolicyLocked(key)
	var paths []string
	for idx, trig := range policy.Spec.Triggers {
		if trig.Webhook == nil {
			continue
		}
		norm := normalizeWebhookPath(trig.Webhook.Path)
		if norm == "" {
			continue
		}
		if existing, occupied := h.routesByPath[norm]; occupied && existing.ownerKey() != key {
			h.logger.Warn("refusing to overwrite webhook route owned by another policy",
				slog.String("path", norm),
				slog.String("existing_owner", existing.ownerKey()),
				slog.String("conflicting_policy", key),
			)
			continue
		}
		trigName := trig.Name
		if trigName == "" {
			trigName = fmt.Sprintf("webhook-%d", idx)
		}
		h.routesByPath[norm] = webhookRoute{
			namespace:   policy.Namespace,
			policyName:  policy.Name,
			triggerName: trigName,
			spec:        *trig.Webhook,
		}
		paths = append(paths, norm)
	}
	if len(paths) > 0 {
		h.policyPaths[key] = paths
	}
}

// RemovePolicy unregisters all webhook routes owned by the named policy.
func (h *WebhookHandler) RemovePolicy(namespace, name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removePolicyLocked(namespace + "/" + name)
}

func (h *WebhookHandler) removePolicyLocked(key string) {
	for _, p := range h.policyPaths[key] {
		if existing, ok := h.routesByPath[p]; ok && existing.ownerKey() == key {
			delete(h.routesByPath, p)
		}
	}
	delete(h.policyPaths, key)
}

// ServeHTTP handles incoming HTTP webhook and CloudEvents v1.0 POST requests.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	route, ok := h.lookupRoute(r.URL.Path)
	if !ok {
		h.writeJSON(w, http.StatusNotFound, map[string]string{"error": "webhook route not found"})
		return
	}

	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := h.k8sClient.Get(r.Context(), types.NamespacedName{Namespace: route.namespace, Name: route.policyName}, &rawPolicy); err != nil {
		h.writeJSON(w, http.StatusNotFound, map[string]string{"error": "policy not found"})
		return
	}
	expanded, tmpl, err := presets.ResolvePolicy(r.Context(), h.k8sClient, &rawPolicy)
	if err != nil {
		h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	policy := *expanded
	if policy.Spec.Suspended {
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

	if route.spec.AuthSecretRef != nil {
		if authErr := h.verifyAuth(r.Context(), route.namespace, *route.spec.AuthSecretRef, r.Header, body); authErr != nil {
			h.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": authErr.Error()})
			return
		}
	}

	incomingDepth, hasDepthHeader := parseTriggerDepthHeader(r.Header.Get(HeaderTriggerDepth))
	if hasDepthHeader && incomingDepth >= MaxTriggerDepth {
		h.logger.Warn("dropped webhook trigger because loop depth exceeded",
			slog.String("policy", policy.Name),
			slog.String("trigger", route.triggerName),
			slog.Int("trigger_depth", incomingDepth),
			slog.Int("max_trigger_depth", MaxTriggerDepth),
		)
		h.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"status":       "dropped",
			"reason":       "loop_depth_exceeded",
			"policy":       policy.Name,
			"triggerDepth": incomingDepth,
			"maxDepth":     MaxTriggerDepth,
		})
		return
	}

	eventMap, triggerSource, err := parseIncomingEvent(r.Header, body, route.spec.CloudEvent)
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	flatHeaders := flattenHeaders(r.Header)
	matched, err := h.cel.EvalMatch(route.spec.Match, eventMap, flatHeaders)
	if err != nil {
		h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if !matched {
		h.writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored", "reason": "match_false"})
		return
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

	dedupeKey, err := h.cel.EvalDedupeKey(policy.Spec.Policy.DedupeKey, inputMap)
	if err != nil {
		h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if dedupeKey == "" {
		dedupeKey = firstNonEmpty(
			inputStringField(inputMap, "dedupeKey"),
			mapStringField(eventMap, "dedupeKey"),
			mapStringField(eventMap, "faberdedupekey"),
			DefaultDedupeKey(policy.Name, inputMap),
		)
	}

	corrSpec, corrErr := resolveCorrelationSpec(tmpl, &rawPolicy)
	if corrErr != nil {
		h.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": corrErr.Error()})
		return
	}
	if corrSpec.Enabled && h.correlator != nil {
		var annotations map[string]string
		if hasDepthHeader {
			annotations = map[string]string{
				AnnotationTriggerDepth: strconv.Itoa(incomingDepth),
			}
		}
		ev := buildCorrelatedEvent(&policy, triggerSource, route.triggerName, dedupeKey, inputMap, annotations, h.now())
		if submitErr := h.correlator.Submit(context.WithoutCancel(r.Context()), corrSpec, ev); submitErr != nil {
			h.logger.Error("submit correlated webhook event failed", slog.Any("error", submitErr))
			h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to correlate webhook event"})
			return
		}
		h.writeJSON(w, http.StatusAccepted, map[string]string{
			"status":        "correlated",
			"policy":        policy.Name,
			"groupBy":       corrSpec.GroupBy,
			"dedupeKey":     dedupeKey,
			"triggerSource": triggerSource,
		})
		return
	}

	// Serialize dedupe, cooldown, queue-cap checks and CR creation so concurrent
	// webhook bursts cannot race past maxQueuedRuns.
	h.queueGate.Lock()

	// Enforce settleWindow coalescing and cooldown/maxRunsPerKey suppression.
	if dedupeKey != "" {
		coalescedName, err := h.findSettlingRun(r.Context(), &policy, dedupeKey)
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

		cooledDown, err := h.isCooledDown(r.Context(), &policy, dedupeKey)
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

	maxQueued := effectiveMaxQueuedRuns(&policy)
	queuedCount, err := h.queueGate.CountQueuedOrActive(r.Context(), h.k8sClient, policy.Namespace, policy.Name)
	if err != nil {
		h.queueGate.Unlock()
		h.logger.Error("count queued runs failed", slog.Any("error", err))
		h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to check queued runs"})
		return
	}
	if queuedCount >= maxQueued {
		h.queueGate.Unlock()
		h.logger.Warn("dropped webhook trigger because policy queue is full",
			slog.String("policy", policy.Name),
			slog.String("trigger", route.triggerName),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("queued_runs", queuedCount),
			slog.Int("max_queued_runs", maxQueued),
		)
		if h.metrics != nil {
			h.metrics.IncTriggerDropped(policy.Name, observability.TriggerDropReasonQueueFull)
		}
		h.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: policy.Namespace,
			Policy:    policy.Name,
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
			"policy":        policy.Name,
			"queuedRuns":    queuedCount,
			"maxQueuedRuns": maxQueued,
		})
		return
	}

	var annotations map[string]string
	if hasDepthHeader {
		annotations = map[string]string{
			AnnotationTriggerDepth: strconv.Itoa(incomingDepth),
		}
	}

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(policy.Name),
			Namespace: policy.Namespace,
			Labels: map[string]string{
				LabelPolicy:        policy.Name,
				LabelTriggerSource: triggerSource,
			},
			Annotations: annotations,
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: policy.Name},
			TriggerSource: triggerSource,
			TriggerOrigin: faberv1alpha1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: inputJSON},
		},
	}
	if err := h.k8sClient.Create(r.Context(), run); err != nil {
		h.queueGate.Unlock()
		h.logger.Error("create remediation run from webhook failed", slog.Any("error", err))
		h.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create remediation run"})
		return
	}
	h.queueGate.RecordCreated(run.Namespace, policy.Name, run.Name)
	h.queueGate.Unlock()

	h.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    policy.Name,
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

func (h *WebhookHandler) verifyAuth(ctx context.Context, namespace string, ref faberv1alpha1.SecretKeyRef, headers http.Header, body []byte) error {
	var sec corev1.Secret
	if err := h.k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return errors.New("webhook auth secret unavailable")
	}
	secretVal, ok := sec.Data[ref.Key]
	if !ok || len(secretVal) == 0 {
		return errors.New("webhook auth secret key empty")
	}

	// Check Bearer token authentication.
	if authHeader := strings.TrimSpace(headers.Get("Authorization")); strings.HasPrefix(authHeader, "Bearer ") {
		token := []byte(strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")))
		if subtle.ConstantTimeCompare(token, secretVal) == 1 {
			return nil
		}
		return errors.New("invalid bearer token")
	}

	// Check HMAC-SHA256 signature headers.
	sigHeader := strings.TrimSpace(headers.Get("X-Hub-Signature-256"))
	if sigHeader == "" {
		sigHeader = strings.TrimSpace(headers.Get("X-Faber-Signature-256"))
	}
	if sigHeader != "" {
		hexSig := strings.TrimPrefix(sigHeader, "sha256=")
		provided, err := hex.DecodeString(hexSig)
		if err != nil {
			return errors.New("malformed hmac signature")
		}
		mac := hmac.New(sha256.New, secretVal)
		mac.Write(body)
		expected := mac.Sum(nil)
		if hmac.Equal(provided, expected) {
			return nil
		}
		return errors.New("invalid hmac signature")
	}

	return errors.New("missing webhook authentication header")
}

func (h *WebhookHandler) findSettlingRun(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, dedupeKey string) (string, error) {
	if policy.Spec.Policy.SettleWindow == nil || policy.Spec.Policy.SettleWindow.Duration <= 0 {
		return "", nil
	}
	var list faberv1alpha1.RemediationRunList
	if err := h.k8sClient.List(ctx, &list, client.InNamespace(policy.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.PolicyRef.Name != policy.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.Phase == "" || r.Status.Phase == faberv1alpha1.RunPhasePending || r.Status.Phase == faberv1alpha1.RunPhaseSettling {
			return r.Name, nil
		}
	}
	return "", nil
}

func (h *WebhookHandler) isCooledDown(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, dedupeKey string) (bool, error) {
	if policy.Spec.Policy.Cooldown == nil || policy.Spec.Policy.Cooldown.Duration <= 0 {
		return false, nil
	}
	cutoff := h.now().UTC().Add(-policy.Spec.Policy.Cooldown.Duration)
	maxPerKey := int(policy.Spec.Policy.MaxRunsPerKey)
	if maxPerKey <= 0 {
		maxPerKey = 1
	}

	recentCount := 0
	if h.store != nil {
		records, err := h.store.ListRecentByDedupeKey(ctx, policy.Name, dedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		for _, rec := range records {
			if rec.Phase == string(faberv1alpha1.RunPhaseSkipped) || rec.Phase == string(faberv1alpha1.RunPhaseCancelled) {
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

	// Also inspect Kubernetes CRs in case a run finished without store visibility.
	var list faberv1alpha1.RemediationRunList
	if err := h.k8sClient.List(ctx, &list, client.InNamespace(policy.Namespace)); err != nil {
		return false, err
	}
	k8sCount := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.PolicyRef.Name != policy.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.FinishedAt != nil && !r.Status.FinishedAt.Time.Before(cutoff) &&
			r.Status.Phase != faberv1alpha1.RunPhaseSkipped &&
			r.Status.Phase != faberv1alpha1.RunPhaseCancelled {
			k8sCount++
		}
	}
	return k8sCount >= maxPerKey, nil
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

// enrichAppIncidentCloudEvent normalizes dev.faberops.app.incident CloudEvents
// emitted by pkg/trigger so Subject, DedupeKey, Severity, Summary, Component,
// Error and Metadata are propagated cleanly into the trigger payload while
// preserving the original CloudEvent envelope and data object.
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
		// Fail closed on malformed trigger depth header values.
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

// WebhookRouteSyncer keeps WebhookHandler routes synchronized with MaintenancePolicy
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

// Start registers MaintenancePolicy informer event handlers (or performs an initial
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
		inf, err := s.Cache.GetInformer(ctx, &faberv1alpha1.MaintenancePolicy{})
		if err != nil {
			return fmt.Errorf("trigger: get MaintenancePolicy informer for webhook route sync: %w", err)
		}
		_, err = inf.AddEventHandler(clientcache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				s.applyPolicyObj(ctx, obj)
			},
			UpdateFunc: func(_, newObj any) {
				s.applyPolicyObj(ctx, newObj)
			},
			DeleteFunc: func(obj any) {
				s.removePolicyObj(obj)
			},
		})
		if err != nil {
			return fmt.Errorf("trigger: add MaintenancePolicy event handler for webhook route sync: %w", err)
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

// SyncOnce lists all MaintenancePolicy objects from Reader (or Cache) and syncs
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
	var items []faberv1alpha1.MaintenancePolicy
	if len(watched) > 0 {
		for _, ns := range watched {
			var list faberv1alpha1.MaintenancePolicyList
			if err := reader.List(ctx, &list, client.InNamespace(ns)); err != nil {
				return fmt.Errorf("trigger: list MaintenancePolicies in namespace %q for webhook route sync: %w", ns, err)
			}
			items = append(items, list.Items...)
		}
	} else {
		var list faberv1alpha1.MaintenancePolicyList
		if err := reader.List(ctx, &list); err != nil {
			return fmt.Errorf("trigger: list MaintenancePolicies for webhook route sync: %w", err)
		}
		items = list.Items
	}
	for i := range items {
		pol := &items[i]
		if pol.Spec.Suspended {
			s.Handler.RemovePolicy(pol.Namespace, pol.Name)
		} else {
			s.Handler.SyncPolicyContext(ctx, pol)
		}
	}
	return nil
}

func (s *WebhookRouteSyncer) applyPolicyObj(ctx context.Context, obj any) {
	pol := asMaintenancePolicy(obj)
	if pol == nil {
		return
	}
	if pol.Spec.Suspended {
		s.Handler.RemovePolicy(pol.Namespace, pol.Name)
		return
	}
	s.Handler.SyncPolicyContext(ctx, pol)
}

func (s *WebhookRouteSyncer) removePolicyObj(obj any) {
	pol := asMaintenancePolicy(obj)
	if pol == nil {
		return
	}
	s.Handler.RemovePolicy(pol.Namespace, pol.Name)
}

func asMaintenancePolicy(obj any) *faberv1alpha1.MaintenancePolicy {
	if tombstone, ok := obj.(clientcache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	pol, ok := obj.(*faberv1alpha1.MaintenancePolicy)
	if !ok {
		return nil
	}
	return pol
}
