package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	// ActionIDApprove is the Slack Block Kit action_id for approving a run.
	ActionIDApprove = "faber_approve"
	// ActionIDReject is the Slack Block Kit action_id for rejecting a run.
	ActionIDReject = "faber_reject"

	maxInteractiveBodyBytes = 1 << 20 // 1 MiB
)

// ApprovalPromptRequest carries metadata for rendering Slack Block Kit approval buttons.
type ApprovalPromptRequest struct {
	RunID         string
	Namespace     string
	RunName       string
	Automation    string
	Summary       string
	VerdictDigest string
	RunURL        string
}

// ActionValue is the structured JSON payload embedded in Slack approval button values.
type ActionValue struct {
	RunID     string `json:"runId"`
	Namespace string `json:"namespace,omitempty"`
	RunName   string `json:"runName,omitempty"`
	Comment   string `json:"comment,omitempty"`
}

// BuildApprovalBlocks renders a Slack Block Kit message with Approve and Reject buttons.
func BuildApprovalBlocks(req ApprovalPromptRequest) []map[string]any {
	valBytes, err := json.Marshal(ActionValue{
		RunID:     strings.TrimSpace(req.RunID),
		Namespace: strings.TrimSpace(req.Namespace),
		RunName:   strings.TrimSpace(req.RunName),
	})
	if err != nil {
		valBytes = []byte("{}")
	}
	valStr := string(valBytes)

	headerText := fmt.Sprintf("Faber Approval Required: %s", strings.TrimSpace(req.Automation))
	details := fmt.Sprintf("*Run:* `%s/%s`\n*Summary:* %s", req.Namespace, req.RunName, strings.TrimSpace(req.Summary))
	if req.VerdictDigest != "" {
		details += fmt.Sprintf("\n*Verdict Digest:* `%s`", req.VerdictDigest)
	}
	if req.RunURL != "" {
		details += fmt.Sprintf("\n<%s|Inspect run in Faber>", req.RunURL)
	}

	return []map[string]any{
		{
			"type": "header",
			"text": map[string]any{
				"type": "plain_text",
				"text": headerText,
			},
		},
		{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": details,
			},
		},
		{
			"type": "actions",
			"elements": []map[string]any{
				{
					"type":      "button",
					"action_id": ActionIDApprove,
					"style":     "primary",
					"text":      map[string]any{"type": "plain_text", "text": "Approve"},
					"value":     valStr,
				},
				{
					"type":      "button",
					"action_id": ActionIDReject,
					"style":     "danger",
					"text":      map[string]any{"type": "plain_text", "text": "Reject"},
					"value":     valStr,
				},
			},
		},
	}
}

type interactivePayload struct {
	Type    string `json:"type"`
	User    User   `json:"user"`
	Actions []struct {
		ActionID string `json:"action_id"`
		Value    string `json:"value"`
	} `json:"actions"`
}

// InteractiveHandlerConfig configures the POST /webhooks/slack/interactive handler.
type InteractiveHandlerConfig struct {
	K8sClient       client.Client
	APIReader       client.Reader
	Store           store.Store
	Audit           *observability.AuditLogger
	Metrics         *observability.Metrics
	SigningSecret   []byte
	SubjectResolver SubjectResolver
	MaxReplayWindow time.Duration
	WatchNamespaces []string
	Now             func() time.Time
	Logger          *slog.Logger
}

// InteractiveHandler handles Slack interactive approval callbacks on
// POST /webhooks/slack/interactive. It verifies X-Slack-Signature HMAC-SHA256
// and the 5-minute X-Slack-Request-Timestamp replay window fail-closed, maps
// the Slack user email to an OIDC subject via SubjectResolver, enforces
// TrustPolicy.spec.approvers, and records votes atomically via Store.RecordApprovalVote.
type InteractiveHandler struct {
	k8sClient       client.Client
	apiReader       client.Reader
	store           store.Store
	audit           *observability.AuditLogger
	metrics         *observability.Metrics
	signingSecret   []byte
	subjectResolver SubjectResolver
	maxReplayWindow time.Duration
	watchNamespaces []string
	now             func() time.Time
	logger          *slog.Logger
}

// NewInteractiveHandler constructs a validated Slack InteractiveHandler.
func NewInteractiveHandler(cfg InteractiveHandlerConfig) (*InteractiveHandler, error) {
	if cfg.K8sClient == nil {
		return nil, errors.New("slack: k8s client is required")
	}
	if cfg.Store == nil {
		return nil, errors.New("slack: store is required")
	}
	replayWin := cfg.MaxReplayWindow
	if replayWin <= 0 {
		replayWin = DefaultMaxReplayWindow
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &InteractiveHandler{
		k8sClient:       cfg.K8sClient,
		apiReader:       cfg.APIReader,
		store:           cfg.Store,
		audit:           cfg.Audit,
		metrics:         cfg.Metrics,
		signingSecret:   append([]byte(nil), cfg.SigningSecret...),
		subjectResolver: cfg.SubjectResolver,
		maxReplayWindow: replayWin,
		watchNamespaces: append([]string(nil), cfg.WatchNamespaces...),
		now:             nowFn,
		logger:          logger,
	}, nil
}

// ServeHTTP handles POST /webhooks/slack/interactive requests.
func (h *InteractiveHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxInteractiveBodyBytes+1))
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read request body"})
		return
	}
	if len(rawBody) > maxInteractiveBodyBytes {
		h.writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "payload exceeds 1 MiB limit"})
		return
	}

	now := h.now().UTC()
	if err := h.verifySlackSignature(r.Context(), r.Header, rawBody, now); err != nil {
		h.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventAuthzDenied,
			Actor:     "slack:unverified",
			Outcome:   "denied",
			Reason:    "invalid_slack_signature",
			Details:   map[string]any{"error": err.Error(), "source": "slack_interactive"},
		})
		if h.metrics != nil {
			h.metrics.IncAuthzDenied("slack_interactive", "invalid_signature")
		}
		h.writeJSON(w, http.StatusUnauthorized, map[string]any{"error": err.Error()})
		return
	}

	payload, err := parseInteractivePayload(r.Header.Get("Content-Type"), rawBody)
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if len(payload.Actions) == 0 {
		h.writeJSON(w, http.StatusBadRequest, map[string]any{"error": "slack interactive payload contains no actions"})
		return
	}

	act := payload.Actions[0]
	decision, actionName, err := mapSlackActionToDecision(act.ActionID)
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	val := parseActionValue(act.Value)
	if val.RunID == "" {
		h.writeJSON(w, http.StatusBadRequest, map[string]any{"error": "slack action value missing runId"})
		return
	}

	if h.subjectResolver == nil {
		h.writeJSON(w, http.StatusForbidden, map[string]any{"error": "slack OIDC subject resolver is not configured"})
		return
	}
	identity, err := h.subjectResolver.Resolve(r.Context(), payload.User)
	if err != nil || strings.TrimSpace(identity.Subject) == "" {
		h.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventAuthzDenied,
			RunID:     val.RunID,
			Actor:     strings.TrimSpace(payload.User.ID),
			Outcome:   "denied",
			Reason:    "subject_resolution_failed",
			Details:   map[string]any{"source": "slack_interactive", "slackUser": payload.User.ID},
		})
		if h.metrics != nil {
			h.metrics.IncAuthzDenied(actionName, "subject_resolution_failed")
		}
		h.writeJSON(w, http.StatusForbidden, map[string]any{"error": "unable to map Slack user to verified OIDC subject"})
		return
	}

	runRec, err := h.store.GetRun(r.Context(), val.RunID)
	if errors.Is(err, store.ErrNotFound) {
		h.writeJSON(w, http.StatusNotFound, map[string]any{"error": "automation run not found", "runId": val.RunID})
		return
	}
	if err != nil {
		h.writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to load automation run"})
		return
	}

	existingCP, err := h.store.GetCheckpoint(r.Context(), runRec.ID)
	if errors.Is(err, store.ErrNotFound) {
		h.writeJSON(w, http.StatusConflict, map[string]any{"error": "run is not awaiting approval", "runId": runRec.ID})
		return
	}
	if err != nil {
		h.writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to load approval checkpoint"})
		return
	}

	approvers, triggeredBy, err := h.loadApproverPolicy(r.Context(), runRec, existingCP)
	if err != nil {
		h.writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to load TrustPolicy approvers"})
		return
	}

	if !isApproverAllowed(approvers, identity) {
		h.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventAuthzDenied,
			Namespace: runRec.Namespace,
			Policy:    runRec.PolicyName,
			RunID:     runRec.ID,
			Actor:     identity.Subject,
			Outcome:   "denied",
			Reason:    "not_allowed_approver",
			Details:   map[string]any{"source": "slack_interactive", "action": actionName, "slackUser": payload.User.ID},
		})
		if h.metrics != nil {
			h.metrics.IncAuthzDenied(actionName, "not_allowed_approver")
		}
		h.writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "user is not authorized by TrustPolicy approvers",
			"subject": identity.Subject,
		})
		return
	}

	if decision == store.ApprovalDecisionApproved && approvers != nil && approvers.RequireDistinctApprover {
		if triggeredBy != "" && strings.EqualFold(triggeredBy, identity.Subject) {
			h.audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventAuthzDenied,
				Namespace: runRec.Namespace,
				Policy:    runRec.PolicyName,
				RunID:     runRec.ID,
				Actor:     identity.Subject,
				Outcome:   "denied",
				Reason:    "distinct_approver_required",
				Details:   map[string]any{"source": "slack_interactive", "triggeredBy": triggeredBy},
			})
			if h.metrics != nil {
				h.metrics.IncAuthzDenied(actionName, "distinct_approver_required")
			}
			h.writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "TrustPolicy requires an approver distinct from the triggering actor",
			})
			return
		}
	}

	comment := strings.TrimSpace(val.Comment)
	if comment == "" {
		comment = fmt.Sprintf("decided via Slack by %s", identity.Subject)
	}

	if decision == store.ApprovalDecisionApproved {
		required := 1
		if approvers != nil {
			required = int(approvers.EffectiveMinVotes())
		}
		if existingCP.RequiredApprovals > required {
			required = existingCP.RequiredApprovals
		}
		if required <= 0 {
			required = 1
		}

		vote := store.ApprovalVote{
			Actor:     identity.Subject,
			DecidedAt: now,
			Comment:   comment,
		}
		cp, completed, voteErr := h.store.RecordApprovalVote(r.Context(), runRec.ID, vote, required)
		switch {
		case errors.Is(voteErr, store.ErrNotFound):
			h.writeJSON(w, http.StatusConflict, map[string]any{"error": "run is not awaiting approval", "runId": runRec.ID})
			return
		case errors.Is(voteErr, store.ErrAlreadyVoted):
			h.writeJSON(w, http.StatusConflict, map[string]any{
				"error":             "actor has already voted to approve this run",
				"alreadyVoted":      true,
				"runId":             runRec.ID,
				"requiredApprovals": required,
			})
			return
		case errors.Is(voteErr, store.ErrConflict):
			h.writeJSON(w, http.StatusConflict, map[string]any{"error": "approval decision has already been recorded", "runId": runRec.ID})
			return
		case voteErr != nil:
			h.writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to record approval vote"})
			return
		}

		h.syncCRApprovalStatus(r.Context(), runRec, cp)
		if !completed {
			if _, pubErr := h.store.Publish(r.Context(), store.RunEvent{
				RunID:      cp.RunID,
				PolicyName: runRec.PolicyName,
				Type:       store.EventRunWaitingApproval,
				PayloadJSON: marshalJSON(map[string]any{
					"pendingQuorum":     true,
					"actor":             identity.Subject,
					"approvalsCount":    len(cp.Approvals),
					"requiredApprovals": cp.RequiredApprovals,
					"source":            "slack",
				}),
			}); pubErr != nil {
				h.logger.Warn("publish Slack approval vote event failed", slog.Any("error", pubErr))
			}
			h.audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventApprovalDecided,
				Namespace: runRec.Namespace,
				Policy:    runRec.PolicyName,
				RunID:     cp.RunID,
				Actor:     identity.Subject,
				Outcome:   "pending_quorum",
				Reason:    comment,
				Details: map[string]any{
					"origin":            "slack",
					"votes":             len(cp.Approvals),
					"requiredApprovals": cp.RequiredApprovals,
				},
			})
			h.writeJSON(w, http.StatusOK, map[string]any{
				"response_type":     "in_channel",
				"text":              fmt.Sprintf("Approval vote recorded for %s (%d/%d quorum).", runRec.Name, len(cp.Approvals), cp.RequiredApprovals),
				"runId":             cp.RunID,
				"decision":          string(cp.Decision),
				"pendingQuorum":     true,
				"approvalsCount":    len(cp.Approvals),
				"requiredApprovals": cp.RequiredApprovals,
				"actor":             identity.Subject,
			})
			return
		}

		h.patchCRApprovalAnnotations(r.Context(), runRec, decision, identity.Subject, comment)
		h.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventApprovalDecided,
			Namespace: runRec.Namespace,
			Policy:    runRec.PolicyName,
			RunID:     cp.RunID,
			Actor:     cp.DecidedBy,
			Outcome:   string(cp.Decision),
			Reason:    cp.Comment,
			Details: map[string]any{
				"origin":            "slack",
				"votes":             len(cp.Approvals),
				"requiredApprovals": cp.RequiredApprovals,
			},
		})
		h.writeJSON(w, http.StatusOK, map[string]any{
			"response_type":     "in_channel",
			"text":              fmt.Sprintf("Approved %s (%d/%d quorum met).", runRec.Name, len(cp.Approvals), cp.RequiredApprovals),
			"runId":             cp.RunID,
			"decision":          string(cp.Decision),
			"pendingQuorum":     false,
			"approvalsCount":    len(cp.Approvals),
			"requiredApprovals": cp.RequiredApprovals,
			"actor":             identity.Subject,
		})
		return
	}

	// Reject flow via atomic DecideCheckpoint.
	cp, decErr := h.store.DecideCheckpoint(r.Context(), runRec.ID, store.ApprovalDecisionRejected, identity.Subject, comment, now)
	switch {
	case errors.Is(decErr, store.ErrNotFound):
		h.writeJSON(w, http.StatusConflict, map[string]any{"error": "run is not awaiting approval", "runId": runRec.ID})
		return
	case errors.Is(decErr, store.ErrConflict):
		h.writeJSON(w, http.StatusConflict, map[string]any{"error": "approval decision has already been recorded", "runId": runRec.ID})
		return
	case decErr != nil:
		h.writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to record rejection"})
		return
	}

	h.syncCRApprovalStatus(r.Context(), runRec, cp)
	h.patchCRApprovalAnnotations(r.Context(), runRec, store.ApprovalDecisionRejected, identity.Subject, comment)
	h.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventApprovalDecided,
		Namespace: runRec.Namespace,
		Policy:    runRec.PolicyName,
		RunID:     cp.RunID,
		Actor:     cp.DecidedBy,
		Outcome:   string(cp.Decision),
		Reason:    cp.Comment,
		Details:   map[string]any{"origin": "slack"},
	})
	h.writeJSON(w, http.StatusOK, map[string]any{
		"response_type": "in_channel",
		"text":          fmt.Sprintf("Rejected %s by %s.", runRec.Name, identity.Subject),
		"runId":         cp.RunID,
		"decision":      string(cp.Decision),
		"actor":         identity.Subject,
	})
}

func (h *InteractiveHandler) secretReader() client.Reader {
	if h.apiReader != nil {
		return h.apiReader
	}
	return h.k8sClient
}

func (h *InteractiveHandler) verifySlackSignature(
	ctx context.Context,
	headers http.Header,
	body []byte,
	now time.Time,
) error {
	tsHeader := headers.Get(HeaderSlackRequestTimestamp)
	sigHeader := headers.Get(HeaderSlackSignature)

	secrets := make([][]byte, 0, 2)
	if len(h.signingSecret) > 0 {
		secrets = append(secrets, h.signingSecret)
	}
	if connSecrets := h.loadConnectorSigningSecrets(ctx); len(connSecrets) > 0 {
		secrets = append(secrets, connSecrets...)
	}
	if len(secrets) == 0 {
		return ErrMissingSigningSecret
	}

	var firstErr error
	for _, sec := range secrets {
		err := VerifyRequestSignature(sec, tsHeader, sigHeader, body, now, h.maxReplayWindow)
		if err == nil {
			return nil
		}
		if firstErr == nil {
			firstErr = err
		}
		// Replay or malformed header errors fail immediately regardless of secret.
		if errors.Is(err, ErrMissingTimestamp) ||
			errors.Is(err, ErrMissingSignature) ||
			errors.Is(err, ErrInvalidTimestamp) ||
			errors.Is(err, ErrTimestampReplayed) {
			return err
		}
	}
	return firstErr
}

func (h *InteractiveHandler) loadConnectorSigningSecrets(ctx context.Context) [][]byte {
	reader := h.secretReader()
	if reader == nil {
		return nil
	}
	var list faberv1beta1.ConnectorList
	if err := reader.List(ctx, &list); err != nil {
		return nil
	}
	var out [][]byte
	for i := range list.Items {
		c := &list.Items[i]
		if c.Spec.Type != faberv1beta1.ConnectorTypeSlack || c.Spec.SecretRef == nil {
			continue
		}
		if len(h.watchNamespaces) > 0 && !slices.Contains(h.watchNamespaces, c.Namespace) {
			continue
		}
		var sec corev1.Secret
		if err := reader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.SecretRef.Name}, &sec); err != nil {
			continue
		}
		key := ""
		if c.Spec.Config != nil {
			key = strings.TrimSpace(c.Spec.Config["signingSecretKey"])
		}
		if key != "" {
			if val := sec.Data[key]; len(val) > 0 {
				out = append(out, val)
			}
			continue
		}
		if val := sec.Data["signingSecret"]; len(val) > 0 {
			out = append(out, val)
		} else if val := sec.Data[c.Spec.SecretRef.Key]; len(val) > 0 {
			out = append(out, val)
		}
	}
	return out
}

func (h *InteractiveHandler) loadApproverPolicy(
	ctx context.Context,
	runRec *store.Run,
	cp *store.RunCheckpoint,
) (*faberv1beta1.TrustPolicyApprovers, string, error) {
	var triggeredBy string
	var runCR faberv1beta1.AutomationRun
	if err := h.k8sClient.Get(ctx, types.NamespacedName{Namespace: runRec.Namespace, Name: runRec.Name}, &runCR); err == nil {
		triggeredBy = strings.TrimSpace(runCR.Spec.Actor)
	}
	if triggeredBy == "" && cp != nil && len(cp.CheckpointBlob) > 0 {
		var blob struct {
			TriggeredBy string `json:"triggeredBy"`
		}
		if json.Unmarshal(cp.CheckpointBlob, &blob) == nil {
			triggeredBy = strings.TrimSpace(blob.TriggeredBy)
		}
	}

	var auto faberv1beta1.Automation
	if err := h.k8sClient.Get(ctx, types.NamespacedName{Namespace: runRec.Namespace, Name: runRec.PolicyName}, &auto); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, triggeredBy, nil
		}
		return nil, triggeredBy, err
	}

	var tpList faberv1beta1.TrustPolicyList
	if err := h.k8sClient.List(ctx, &tpList, client.InNamespace(auto.Namespace)); err != nil {
		return nil, triggeredBy, err
	}
	var matched []*faberv1beta1.TrustPolicy
	for i := range tpList.Items {
		tp := &tpList.Items[i]
		if trustPolicyMatchesAutomation(tp, &auto) {
			matched = append(matched, tp)
		}
	}
	if len(matched) == 0 {
		return nil, triggeredBy, nil
	}
	slices.SortFunc(matched, func(a, b *faberv1beta1.TrustPolicy) int {
		return strings.Compare(a.Name, b.Name)
	})
	return matched[0].Spec.Approvers, triggeredBy, nil
}

func trustPolicyMatchesAutomation(tp *faberv1beta1.TrustPolicy, auto *faberv1beta1.Automation) bool {
	if tp == nil || auto == nil {
		return false
	}
	sel := tp.Spec.Selector
	if sel == nil {
		return true
	}
	if len(sel.MatchAutomations) > 0 && !slices.Contains(sel.MatchAutomations, auto.Name) {
		return false
	}
	if len(sel.MatchNamespaces) > 0 && !slices.Contains(sel.MatchNamespaces, auto.Namespace) {
		return false
	}
	for k, v := range sel.MatchLabels {
		if auto.Labels[k] != v {
			return false
		}
	}
	return true
}

func isApproverAllowed(approvers *faberv1beta1.TrustPolicyApprovers, id Identity) bool {
	if approvers == nil || (len(approvers.AllowedActors) == 0 && len(approvers.AllowedGroups) == 0) {
		return true
	}
	sub := strings.TrimSpace(id.Subject)
	if sub != "" {
		for _, allowed := range approvers.AllowedActors {
			if strings.EqualFold(strings.TrimSpace(allowed), sub) {
				return true
			}
		}
	}
	for _, g := range id.Groups {
		tg := strings.TrimSpace(g)
		if tg == "" {
			continue
		}
		for _, allowed := range approvers.AllowedGroups {
			if strings.EqualFold(strings.TrimSpace(allowed), tg) {
				return true
			}
		}
	}
	return false
}

func (h *InteractiveHandler) syncCRApprovalStatus(ctx context.Context, runRec *store.Run, cp *store.RunCheckpoint) {
	if h.k8sClient == nil || runRec == nil || cp == nil {
		return
	}
	var cr faberv1beta1.AutomationRun
	if err := h.k8sClient.Get(ctx, types.NamespacedName{Namespace: runRec.Namespace, Name: runRec.Name}, &cr); err != nil {
		return
	}

	votes := make([]faberv1beta1.ApprovalRecord, 0, len(cp.Approvals))
	for _, v := range cp.Approvals {
		dt := metav1.NewTime(v.DecidedAt.UTC())
		votes = append(votes, faberv1beta1.ApprovalRecord{
			Actor:     v.Actor,
			DecidedAt: &dt,
			Comment:   v.Comment,
		})
	}

	state := faberv1beta1.ApprovalStatePending
	switch cp.Decision {
	case store.ApprovalDecisionApproved:
		state = faberv1beta1.ApprovalStateApproved
	case store.ApprovalDecisionRejected:
		state = faberv1beta1.ApprovalStateRejected
	case store.ApprovalDecisionExpired:
		state = faberv1beta1.ApprovalStateExpired
	}

	reqCount := cp.RequiredApprovals
	if reqCount <= 0 {
		reqCount = 1
	}
	if reqCount > 5 {
		reqCount = 5
	}
	reqVotes := int32(reqCount)
	exp := metav1.NewTime(cp.ExpiresAt.UTC())
	statusApproval := &faberv1beta1.ApprovalStatus{
		Required:          true,
		State:             state,
		RequiredApprovals: reqVotes,
		Approvals:         votes,
		ExpiresAt:         &exp,
		DecidedBy:         cp.DecidedBy,
		Comment:           cp.Comment,
	}
	if cp.DecidedAt != nil {
		dt := metav1.NewTime(cp.DecidedAt.UTC())
		statusApproval.DecidedAt = &dt
	}
	cr.Status.Approval = statusApproval
	if err := h.k8sClient.Status().Update(ctx, &cr); err != nil {
		h.logger.Warn("sync AutomationRun approval status from Slack failed", slog.Any("error", err))
	}
}

func (h *InteractiveHandler) patchCRApprovalAnnotations(
	ctx context.Context,
	runRec *store.Run,
	decision store.ApprovalDecision,
	actor, comment string,
) {
	if h.k8sClient == nil || runRec == nil {
		return
	}
	var cr faberv1beta1.AutomationRun
	if err := h.k8sClient.Get(ctx, types.NamespacedName{Namespace: runRec.Namespace, Name: runRec.Name}, &cr); err != nil {
		return
	}
	base := cr.DeepCopy()
	if cr.Annotations == nil {
		cr.Annotations = map[string]string{}
	}
	cr.Annotations[faberv1beta1.AnnotationApprovalDecision] = string(decision)
	cr.Annotations[faberv1beta1.AnnotationApprovalActor] = strings.TrimSpace(actor)
	if strings.TrimSpace(comment) != "" {
		cr.Annotations[faberv1beta1.AnnotationApprovalComment] = strings.TrimSpace(comment)
	}
	if err := h.k8sClient.Patch(ctx, &cr, client.MergeFrom(base)); err != nil {
		h.logger.Warn("patch AutomationRun approval annotations from Slack failed", slog.Any("error", err))
	}
}

func parseInteractivePayload(contentType string, rawBody []byte) (interactivePayload, error) {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	var jsonBytes []byte
	if strings.Contains(ct, "application/x-www-form-urlencoded") || strings.HasPrefix(string(rawBody), "payload=") {
		vals, err := url.ParseQuery(string(rawBody))
		if err != nil {
			return interactivePayload{}, fmt.Errorf("slack: invalid form payload: %w", err)
		}
		p := strings.TrimSpace(vals.Get("payload"))
		if p == "" {
			return interactivePayload{}, errors.New("slack: missing payload form field")
		}
		jsonBytes = []byte(p)
	} else {
		jsonBytes = rawBody
	}

	var parsed interactivePayload
	if err := json.Unmarshal(jsonBytes, &parsed); err != nil {
		return interactivePayload{}, fmt.Errorf("slack: invalid interactive JSON payload: %w", err)
	}
	return parsed, nil
}

func mapSlackActionToDecision(actionID string) (store.ApprovalDecision, string, error) {
	switch strings.ToLower(strings.TrimSpace(actionID)) {
	case ActionIDApprove, "approve":
		return store.ApprovalDecisionApproved, "approve", nil
	case ActionIDReject, "reject":
		return store.ApprovalDecisionRejected, "reject", nil
	default:
		return "", "", fmt.Errorf("slack: unsupported approval action_id %q", actionID)
	}
}

func parseActionValue(raw string) ActionValue {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ActionValue{}
	}
	if strings.HasPrefix(trimmed, "{") {
		var v ActionValue
		if json.Unmarshal([]byte(trimmed), &v) == nil {
			v.RunID = strings.TrimSpace(v.RunID)
			return v
		}
	}
	return ActionValue{RunID: trimmed}
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func (h *InteractiveHandler) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		h.logger.Warn("encode slack interactive response failed", slog.Any("error", err))
	}
}
