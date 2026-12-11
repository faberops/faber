package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const (
	maxAPIBodyBytes       = 1 << 20 // 1 MiB
	defaultInvokeMaxWait  = 5 * time.Minute
	maxInvokeTimeout      = 10 * time.Minute
	invokeTimeoutBuffer   = 30 * time.Second
	invokePollInterval    = 250 * time.Millisecond
	maxK8sResourceNameLen = 63
)

// TriggerRunRequest is the JSON payload accepted by POST /api/v1/policies/{name}/runs.
type TriggerRunRequest struct {
	Namespace string          `json:"namespace,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	DryRun    bool            `json:"dryRun,omitempty"`
	DedupeKey string          `json:"dedupeKey,omitempty"`
}

// TriggerRunResponse is returned by POST /api/v1/policies/{name}/runs and POST /api/v1/runs/{id}/retry with HTTP 201 Created.
type TriggerRunResponse struct {
	RunID            string `json:"runId"`
	Name             string `json:"name"`
	Namespace        string `json:"namespace"`
	PolicyName       string `json:"policyName"`
	DedupeKey        string `json:"dedupeKey,omitempty"`
	DryRun           bool   `json:"dryRun"`
	Phase            string `json:"phase"`
	RetriedFromRunID string `json:"retriedFromRunId,omitempty"`
}

// CancelRunResponse is returned by POST /api/v1/runs/{id}/cancel.
type CancelRunResponse struct {
	RunID           string `json:"runId"`
	Phase           string `json:"phase"`
	CancelRequested bool   `json:"cancelRequested"`
}

// ApprovalDecisionRequest is the optional JSON payload accepted by
// POST /api/v1/runs/{id}/approve and POST /api/v1/runs/{id}/reject.
type ApprovalDecisionRequest struct {
	Actor   string `json:"actor,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// ApprovalDecisionResponse is returned by POST /api/v1/runs/{id}/approve and /reject.
type ApprovalDecisionResponse struct {
	RunID             string               `json:"runId"`
	Decision          string               `json:"decision"`
	State             string               `json:"state"`
	DecidedBy         string               `json:"decidedBy"`
	DecidedAt         *time.Time           `json:"decidedAt,omitempty"`
	Comment           string               `json:"comment,omitempty"`
	ExpiresAt         time.Time            `json:"expiresAt"`
	PendingQuorum     bool                 `json:"pendingQuorum,omitempty"`
	Approvals         []store.ApprovalVote `json:"approvals,omitempty"`
	RequiredApprovals int                  `json:"requiredApprovals,omitempty"`
}

// RunApprovalView represents the optional approval object returned by GET /api/v1/runs/{id}.
type RunApprovalView struct {
	Required          bool                 `json:"required"`
	State             string               `json:"state"`
	Decision          string               `json:"decision"`
	DecidedBy         string               `json:"decidedBy,omitempty"`
	DecidedAt         *time.Time           `json:"decidedAt,omitempty"`
	Comment           string               `json:"comment,omitempty"`
	ExpiresAt         time.Time            `json:"expiresAt"`
	Approvals         []store.ApprovalVote `json:"approvals,omitempty"`
	RequiredApprovals int                  `json:"requiredApprovals,omitempty"`
}

// InvokeApprovalResponse carries pending or completed approval details on POST /v1/invoke/{policy}.
type InvokeApprovalResponse struct {
	Required   bool       `json:"required"`
	State      string     `json:"state"`
	Decision   string     `json:"decision"`
	DecidedBy  string     `json:"decidedBy,omitempty"`
	DecidedAt  *time.Time `json:"decidedAt,omitempty"`
	Comment    string     `json:"comment,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	ApproveURL string     `json:"approveUrl,omitempty"`
	RejectURL  string     `json:"rejectUrl,omitempty"`
}

// InvokeRequest is the JSON payload accepted by POST /v1/invoke/{policy}.
type InvokeRequest struct {
	Namespace      string          `json:"namespace,omitempty"`
	Input          json.RawMessage `json:"input,omitempty"`
	DryRun         bool            `json:"dryRun,omitempty"`
	DedupeKey      string          `json:"dedupeKey,omitempty"`
	TimeoutSeconds int             `json:"timeoutSeconds,omitempty"`
}

// InvokePRResponse summarizes pull request metadata returned by synchronous invoke.
type InvokePRResponse struct {
	URL       string `json:"url,omitempty"`
	Number    int    `json:"number,omitempty"`
	Branch    string `json:"branch,omitempty"`
	CommitSHA string `json:"commitSha,omitempty"`
	Verified  bool   `json:"verified,omitempty"`
	State     string `json:"state,omitempty"`
}

// InvokeUsageResponse summarizes token and cost accounting returned by synchronous invoke.
type InvokeUsageResponse struct {
	InputTokens     int64   `json:"inputTokens"`
	CachedTokens    int64   `json:"cachedTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	ReasoningTokens int64   `json:"reasoningTokens"`
	CostUSD         float64 `json:"costUsd"`
}

// InvokeResponse is the structured synchronous execution response for POST /v1/invoke/{policy}.
type InvokeResponse struct {
	RunID         string                  `json:"runId"`
	RunName       string                  `json:"runName"`
	Namespace     string                  `json:"namespace"`
	Policy        string                  `json:"policy"`
	Phase         string                  `json:"phase"`
	Tier          int                     `json:"tier"`
	DryRun        bool                    `json:"dryRun"`
	Steps         int                     `json:"steps"`
	Output        json.RawMessage         `json:"output,omitempty"`
	PR            *InvokePRResponse       `json:"pr,omitempty"`
	Approval      *InvokeApprovalResponse `json:"approval,omitempty"`
	Usage         InvokeUsageResponse     `json:"usage"`
	SuggestedRule string                  `json:"suggestedRule,omitempty"`
	Error         string                  `json:"error,omitempty"`
	DurationMs    int64                   `json:"durationMs"`
}

func (s *Server) handleTriggerPolicyRun(w http.ResponseWriter, r *http.Request) {
	if s.k8sClient == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes client is not configured for write operations"})
		return
	}

	policyName := strings.TrimSpace(r.PathValue("name"))
	if policyName == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "policy name is required"})
		return
	}

	var req TriggerRunRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if pathNS := strings.TrimSpace(r.PathValue("namespace")); pathNS != "" && strings.TrimSpace(req.Namespace) == "" {
		req.Namespace = pathNS
	}

	policy, status, errPayload := s.resolvePolicy(r.Context(), policyName, req.Namespace)
	if errPayload != nil {
		s.writeJSON(w, status, errPayload)
		return
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "create", policy.Namespace, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	principal, verified := PrincipalFromContext(r.Context())
	if code, msg := s.authorizePolicyOwner(r.Context(), policy, "trigger", principal, verified, s.resolveRequestActor(r.Context())); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	resp, status, errMsg := s.startPolicyRun(r.Context(), policy, "", req.Input, req.DryRun, req.DedupeKey, "gui", origin, actor)
	if errMsg != "" {
		s.writeJSON(w, status, map[string]string{"error": errMsg})
		return
	}
	s.writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleRetryRun(w http.ResponseWriter, r *http.Request) {
	if s.k8sClient == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes client is not configured for write operations"})
		return
	}

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run id is required"})
		return
	}

	run, err := s.lookupRunByIDOrName(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return
	}
	if err != nil {
		s.logger.Error("get run for retry failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch run"})
		return
	}

	if !faberv1beta1.RunPhase(run.Phase).IsTerminal() {
		s.writeJSON(w, http.StatusConflict, map[string]any{
			"error": "only finished or failed runs can be retried",
			"runId": run.ID,
			"phase": run.Phase,
		})
		return
	}

	policy, status, errPayload := s.resolvePolicy(r.Context(), run.PolicyName, run.Namespace)
	if errPayload != nil {
		s.writeJSON(w, status, errPayload)
		return
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "create", policy.Namespace, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	principal, verified := PrincipalFromContext(r.Context())
	actor := s.resolveRequestActor(r.Context())
	if code, msg := s.authorizePolicyOwner(r.Context(), policy, "trigger", principal, verified, actor); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	var rawInput json.RawMessage
	if trimmed := strings.TrimSpace(run.InputJSON); trimmed != "" {
		rawInput = json.RawMessage(trimmed)
	}
	triggerSource := strings.TrimSpace(run.TriggerSource)
	if triggerSource == "" {
		triggerSource = "gui"
	}
	origin := parseRequestOrigin(r)
	resp, createStatus, errMsg := s.startPolicyRun(r.Context(), policy, "", rawInput, run.DryRun, run.DedupeKey, triggerSource, origin, actor)
	if errMsg != "" {
		s.writeJSON(w, createStatus, map[string]string{"error": errMsg})
		return
	}
	resp.RetriedFromRunID = run.ID
	s.writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run id is required"})
		return
	}

	run, err := s.lookupRunByIDOrName(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return
	}
	if err != nil {
		s.logger.Error("get run for cancel failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch run"})
		return
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "update", run.Namespace, run.Name); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	principal, verified := PrincipalFromContext(r.Context())
	acl := s.authorizer.ResolvePolicyACL(r.Context(), run.Namespace, run.PolicyName)
	if code, msg := s.authorizer.AuthorizeAction(r.Context(), ACLCheckRequest{
		Namespace:  run.Namespace,
		PolicyName: run.PolicyName,
		RunID:      run.ID,
		Action:     "cancel",
		ACL:        acl,
		Principal:  principal,
		Verified:   verified,
		Actor:      s.resolveRequestActor(r.Context()),
	}); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	if faberv1beta1.RunPhase(run.Phase).IsTerminal() {
		s.writeJSON(w, http.StatusConflict, map[string]any{
			"error": "run is already in a terminal phase",
			"runId": run.ID,
			"phase": run.Phase,
		})
		return
	}

	if s.k8sClient != nil && run.Namespace != "" && run.Name != "" {
		var cr faberv1beta1.AutomationRun
		if getErr := s.k8sClient.Get(r.Context(), types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &cr); getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				s.logger.Warn("fetch AutomationRun CR for cancel patch failed",
					slog.String("run_id", id),
					slog.String("namespace", run.Namespace),
					slog.String("name", run.Name),
					slog.Any("error", getErr),
				)
			}
		} else {
			orig := cr.DeepCopy()
			if cr.Annotations == nil {
				cr.Annotations = map[string]string{}
			}
			cr.Annotations[faberv1beta1.AnnotationCancelRequested] = "true"
			if patchErr := s.k8sClient.Patch(r.Context(), &cr, client.MergeFrom(orig)); patchErr != nil {
				s.logger.Warn("patch cancel-requested annotation failed",
					slog.String("run_id", id),
					slog.String("namespace", run.Namespace),
					slog.String("name", run.Name),
					slog.Any("error", patchErr),
				)
			}
		}
	}

	cancelledActive := false
	if s.canceller != nil {
		cancelledActive = s.canceller.Cancel(run.ID)
	}

	phase := run.Phase
	if !cancelledActive && (run.Phase == string(faberv1beta1.RunPhasePending) || run.Phase == string(faberv1beta1.RunPhaseSettling)) {
		now := s.now().UTC()
		run.Phase = string(faberv1beta1.RunPhaseCancelled)
		run.Error = "remediation run cancelled"
		run.FinishedAt = &now
		if updateErr := s.store.UpdateRun(r.Context(), run); updateErr != nil {
			s.logger.Warn("update queued store run on cancel failed", slog.String("run_id", id), slog.Any("error", updateErr))
		} else {
			phase = run.Phase
			if _, pubErr := s.store.Publish(r.Context(), store.RunEvent{
				RunID:      run.ID,
				PolicyName: run.PolicyName,
				Type:       "run.cancelled",
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"phase":  run.Phase,
					"reason": run.Error,
				}),
			}); pubErr != nil {
				s.logger.Warn("publish run.cancelled event failed", slog.String("run_id", id), slog.Any("error", pubErr))
			}
		}
	}

	s.writeJSON(w, http.StatusOK, CancelRunResponse{
		RunID:           run.ID,
		Phase:           phase,
		CancelRequested: true,
	})
}

func (s *Server) handleApproveRun(w http.ResponseWriter, r *http.Request) {
	s.handleApprovalDecision(w, r, store.ApprovalDecisionApproved)
}

func (s *Server) handleRejectRun(w http.ResponseWriter, r *http.Request) {
	s.handleApprovalDecision(w, r, store.ApprovalDecisionRejected)
}

func (s *Server) handleApprovalDecision(w http.ResponseWriter, r *http.Request, decision store.ApprovalDecision) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run id is required"})
		return
	}

	var req ApprovalDecisionRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	run, err := s.lookupRunByIDOrName(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return
	}
	if err != nil {
		s.logger.Error("get run for approval decision failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch run"})
		return
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "update", run.Namespace, run.Name); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	principal, verified := PrincipalFromContext(r.Context())
	actor := strings.TrimSpace(req.Actor)
	if s.auth != nil && s.auth.enforcesVerifiedIdentity() {
		if !verified || strings.TrimSpace(principal.Subject) == "" {
			s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		// Never trust caller-supplied actor when native auth or trusted proxy is active.
		actor = strings.TrimSpace(principal.Subject)
	}
	if actor == "" {
		actor = "operator"
	}

	resp, status, errPayload := s.processApprovalDecision(
		r.Context(),
		run,
		decision,
		actor,
		principal,
		verified,
		strings.TrimSpace(req.Comment),
		parseRequestOrigin(r),
	)
	if errPayload != nil {
		s.writeJSON(w, status, errPayload)
		return
	}
	s.writeJSON(w, status, resp)
}

func (s *Server) processApprovalDecision(
	ctx context.Context,
	run *store.Run,
	decision store.ApprovalDecision,
	actor string,
	principal Principal,
	verified bool,
	comment string,
	origin faberv1beta1.TriggerOrigin,
) (*ApprovalDecisionResponse, int, map[string]any) {
	actionName := "approve"
	if decision == store.ApprovalDecisionRejected {
		actionName = "reject"
	}

	acl := s.authorizer.ResolvePolicyACL(ctx, run.Namespace, run.PolicyName)
	aclReq := ACLCheckRequest{
		Namespace:  run.Namespace,
		PolicyName: run.PolicyName,
		RunID:      run.ID,
		Action:     actionName,
		ACL:        acl,
		Principal:  principal,
		Verified:   verified,
		Actor:      actor,
	}
	if code, msg := s.authorizer.AuthorizeAction(ctx, aclReq); code != 0 {
		return nil, code, map[string]any{"error": msg}
	}

	if decision == store.ApprovalDecisionApproved {
		existingCP, cpErr := s.store.GetCheckpoint(ctx, run.ID)
		if errors.Is(cpErr, store.ErrNotFound) {
			return nil, http.StatusConflict, map[string]any{
				"error": "run is not awaiting approval",
				"runId": run.ID,
				"phase": run.Phase,
			}
		}
		if cpErr != nil {
			s.logger.Error("load checkpoint for approval failed", slog.String("run_id", run.ID), slog.Any("error", cpErr))
			return nil, http.StatusInternalServerError, map[string]any{"error": "failed to load approval checkpoint"}
		}

		triggeredBy := s.resolveRunTriggeredBy(ctx, run, existingCP)
		if code, msg := s.authorizer.AuthorizeDistinctApprover(ctx, aclReq, triggeredBy); code != 0 {
			return nil, code, map[string]any{"error": msg}
		}

		required := int(acl.MinApprovals)
		if existingCP.RequiredApprovals > required {
			required = existingCP.RequiredApprovals
		}
		if required <= 0 {
			required = 1
		}

		vote := store.ApprovalVote{
			Actor:     actor,
			DecidedAt: s.now().UTC(),
			Comment:   comment,
		}
		cp, completed, err := s.store.RecordApprovalVote(ctx, run.ID, vote, required)
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusConflict, map[string]any{
				"error": "run is not awaiting approval",
				"runId": run.ID,
				"phase": run.Phase,
			}
		}
		if errors.Is(err, store.ErrAlreadyVoted) {
			return nil, http.StatusConflict, map[string]any{
				"error":             "actor has already voted to approve this run",
				"alreadyVoted":      true,
				"runId":             run.ID,
				"phase":             run.Phase,
				"approvals":         existingCP.Approvals,
				"requiredApprovals": required,
			}
		}
		if errors.Is(err, store.ErrConflict) {
			latest, getErr := s.store.GetCheckpoint(ctx, run.ID)
			resp := map[string]any{
				"error": "approval decision has already been recorded",
				"runId": run.ID,
				"phase": run.Phase,
			}
			if getErr == nil {
				resp["decision"] = string(latest.Decision)
				resp["state"] = approvalStateString(latest.Decision)
				resp["decidedBy"] = latest.DecidedBy
			}
			return nil, http.StatusConflict, resp
		}
		if err != nil {
			s.logger.Error("record approval vote failed", slog.String("run_id", run.ID), slog.Any("error", err))
			return nil, http.StatusInternalServerError, map[string]any{"error": "failed to record approval vote"}
		}

		if !completed {
			s.syncCRApprovalStatus(ctx, run, cp)
			if _, pubErr := s.store.Publish(ctx, store.RunEvent{
				RunID:      cp.RunID,
				PolicyName: run.PolicyName,
				Type:       store.EventRunWaitingApproval,
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"phase":             run.Phase,
					"pendingQuorum":     true,
					"actor":             actor,
					"approvalsCount":    len(cp.Approvals),
					"requiredApprovals": cp.RequiredApprovals,
					"approvals":         cp.Approvals,
				}),
			}); pubErr != nil {
				s.logger.Warn("publish approval vote SSE event failed", slog.String("run_id", cp.RunID), slog.Any("error", pubErr))
			}
			s.audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventApprovalDecided,
				Namespace: run.Namespace,
				Policy:    run.PolicyName,
				RunID:     cp.RunID,
				Actor:     actor,
				Outcome:   "pending_quorum",
				Reason:    comment,
				Details: map[string]any{
					"origin":            string(origin),
					"votes":             len(cp.Approvals),
					"requiredApprovals": cp.RequiredApprovals,
				},
			})
			return &ApprovalDecisionResponse{
				RunID:             cp.RunID,
				Decision:          string(cp.Decision),
				State:             approvalStateString(cp.Decision),
				DecidedBy:         actor,
				Comment:           comment,
				ExpiresAt:         cp.ExpiresAt,
				PendingQuorum:     true,
				Approvals:         cp.Approvals,
				RequiredApprovals: cp.RequiredApprovals,
			}, http.StatusOK, nil
		}

		s.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventApprovalDecided,
			Namespace: run.Namespace,
			Policy:    run.PolicyName,
			RunID:     cp.RunID,
			Actor:     cp.DecidedBy,
			Outcome:   string(cp.Decision),
			Reason:    cp.Comment,
			Details: map[string]any{
				"origin":            string(origin),
				"votes":             len(cp.Approvals),
				"requiredApprovals": cp.RequiredApprovals,
			},
		})
		s.syncCRApprovalStatus(ctx, run, cp)
		s.patchCRApprovalAnnotations(ctx, run, decision, actor, comment)
		if _, pubErr := s.store.Publish(ctx, store.RunEvent{
			RunID:      cp.RunID,
			PolicyName: run.PolicyName,
			Type:       "run.updated",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"phase":         run.Phase,
				"approvalState": approvalStateString(cp.Decision),
				"decidedBy":     cp.DecidedBy,
			}),
		}); pubErr != nil {
			s.logger.Warn("publish approval decision SSE event failed", slog.String("run_id", cp.RunID), slog.Any("error", pubErr))
		}

		return &ApprovalDecisionResponse{
			RunID:             cp.RunID,
			Decision:          string(cp.Decision),
			State:             approvalStateString(cp.Decision),
			DecidedBy:         cp.DecidedBy,
			DecidedAt:         cp.DecidedAt,
			Comment:           cp.Comment,
			ExpiresAt:         cp.ExpiresAt,
			PendingQuorum:     false,
			Approvals:         cp.Approvals,
			RequiredApprovals: cp.RequiredApprovals,
		}, http.StatusOK, nil
	}

	cp, err := s.store.DecideCheckpoint(ctx, run.ID, decision, actor, comment, s.now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		return nil, http.StatusConflict, map[string]any{
			"error": "run is not awaiting approval",
			"runId": run.ID,
			"phase": run.Phase,
		}
	}
	if errors.Is(err, store.ErrConflict) {
		existing, getErr := s.store.GetCheckpoint(ctx, run.ID)
		resp := map[string]any{
			"error": "approval decision has already been recorded",
			"runId": run.ID,
			"phase": run.Phase,
		}
		if getErr == nil {
			resp["decision"] = string(existing.Decision)
			resp["state"] = approvalStateString(existing.Decision)
			resp["decidedBy"] = existing.DecidedBy
		}
		return nil, http.StatusConflict, resp
	}
	if err != nil {
		s.logger.Error("decide approval checkpoint failed", slog.String("run_id", run.ID), slog.Any("error", err))
		return nil, http.StatusInternalServerError, map[string]any{"error": "failed to record approval decision"}
	}

	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventApprovalDecided,
		Namespace: run.Namespace,
		Policy:    run.PolicyName,
		RunID:     cp.RunID,
		Actor:     cp.DecidedBy,
		Outcome:   string(cp.Decision),
		Reason:    cp.Comment,
		Details: map[string]any{
			"origin": string(origin),
		},
	})
	s.patchCRApprovalAnnotations(ctx, run, decision, actor, comment)
	if _, pubErr := s.store.Publish(ctx, store.RunEvent{
		RunID:      cp.RunID,
		PolicyName: run.PolicyName,
		Type:       "run.updated",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"phase":         run.Phase,
			"approvalState": approvalStateString(cp.Decision),
			"decidedBy":     cp.DecidedBy,
		}),
	}); pubErr != nil {
		s.logger.Warn("publish rejection decision SSE event failed", slog.String("run_id", cp.RunID), slog.Any("error", pubErr))
	}

	return &ApprovalDecisionResponse{
		RunID:             cp.RunID,
		Decision:          string(cp.Decision),
		State:             approvalStateString(cp.Decision),
		DecidedBy:         cp.DecidedBy,
		DecidedAt:         cp.DecidedAt,
		Comment:           cp.Comment,
		ExpiresAt:         cp.ExpiresAt,
		Approvals:         cp.Approvals,
		RequiredApprovals: cp.RequiredApprovals,
	}, http.StatusOK, nil
}

func (s *Server) authorizePolicyOwner(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	action string,
	principal Principal,
	verified bool,
	actor string,
) (int, string) {
	if s.authorizer == nil || auto == nil {
		return 0, ""
	}
	acl := s.authorizer.ResolveACLForAutomation(ctx, auto)
	return s.authorizer.AuthorizeAction(ctx, ACLCheckRequest{
		Namespace:  auto.Namespace,
		PolicyName: auto.Name,
		Action:     action,
		ACL:        acl,
		Principal:  principal,
		Verified:   verified,
		Actor:      actor,
	})
}

func (s *Server) resolveRunTriggeredBy(ctx context.Context, run *store.Run, cp *store.Checkpoint) string {
	if s.k8sReader != nil && run != nil && run.Namespace != "" && run.Name != "" {
		var cr faberv1beta1.AutomationRun
		if err := s.k8sReader.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &cr); err == nil {
			if actor := strings.TrimSpace(cr.Spec.Actor); actor != "" {
				return actor
			}
		}
	}
	if cp != nil {
		return extractTriggeredByFromCheckpointBlob(cp.CheckpointBlob)
	}
	return ""
}

func (s *Server) syncCRApprovalStatus(ctx context.Context, run *store.Run, cp *store.Checkpoint) {
	if s.k8sClient == nil || run == nil || cp == nil || run.Namespace == "" || run.Name == "" {
		return
	}
	var cr faberv1beta1.AutomationRun
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &cr); err != nil {
		if !apierrors.IsNotFound(err) {
			s.logger.Warn("fetch AutomationRun CR for approval status sync failed",
				slog.String("run_id", run.ID),
				slog.Any("error", err),
			)
		}
		return
	}
	reqApprovals := cp.RequiredApprovals
	if reqApprovals <= 0 {
		reqApprovals = 1
	}
	if reqApprovals > 5 {
		reqApprovals = 5
	}
	st := &faberv1beta1.ApprovalStatus{
		Required:          true,
		State:             faberv1beta1.ApprovalState(approvalStateString(cp.Decision)),
		DecidedBy:         cp.DecidedBy,
		Comment:           truncateComment(cp.Comment, 512),
		RequiredApprovals: int32(reqApprovals), // #nosec G115 -- clamped to [1,5]
	}
	if cp.DecidedAt != nil && !cp.DecidedAt.IsZero() {
		t := metav1.NewTime(cp.DecidedAt.UTC())
		st.DecidedAt = &t
	}
	if !cp.ExpiresAt.IsZero() {
		t := metav1.NewTime(cp.ExpiresAt.UTC())
		st.ExpiresAt = &t
	}
	if len(cp.Approvals) > 0 {
		limit := min(len(cp.Approvals), 10)
		records := make([]faberv1beta1.ApprovalRecord, 0, limit)
		for _, v := range cp.Approvals[:limit] {
			actor := truncateComment(v.Actor, 256)
			if actor == "" {
				continue
			}
			rec := faberv1beta1.ApprovalRecord{
				Actor:   actor,
				Comment: truncateComment(v.Comment, 512),
			}
			if !v.DecidedAt.IsZero() {
				t := metav1.NewTime(v.DecidedAt.UTC())
				rec.DecidedAt = &t
			}
			records = append(records, rec)
		}
		st.Approvals = records
	}
	cr.Status.Approval = st
	if err := s.k8sClient.Status().Update(ctx, &cr); err != nil && !apierrors.IsNotFound(err) {
		s.logger.Warn("update AutomationRun status.approval failed",
			slog.String("run_id", run.ID),
			slog.Any("error", err),
		)
	}
}

func (s *Server) patchCRApprovalAnnotations(ctx context.Context, run *store.Run, decision store.ApprovalDecision, actor, comment string) {
	if s.k8sClient == nil || run == nil || run.Namespace == "" || run.Name == "" {
		return
	}
	var cr faberv1beta1.AutomationRun
	if getErr := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &cr); getErr != nil {
		if !apierrors.IsNotFound(getErr) {
			s.logger.Warn("fetch AutomationRun CR for approval annotation patch failed",
				slog.String("run_id", run.ID),
				slog.String("namespace", run.Namespace),
				slog.String("name", run.Name),
				slog.Any("error", getErr),
			)
		}
		return
	}
	orig := cr.DeepCopy()
	if cr.Annotations == nil {
		cr.Annotations = map[string]string{}
	}
	cr.Annotations[faberv1beta1.AnnotationApprovalDecision] = string(decision)
	cr.Annotations[faberv1beta1.AnnotationApprovalActor] = actor
	if comment != "" {
		cr.Annotations[faberv1beta1.AnnotationApprovalComment] = comment
	}
	if patchErr := s.k8sClient.Patch(ctx, &cr, client.MergeFrom(orig)); patchErr != nil {
		s.logger.Warn("patch approval annotations failed",
			slog.String("run_id", run.ID),
			slog.String("namespace", run.Namespace),
			slog.String("name", run.Name),
			slog.Any("error", patchErr),
		)
	}
}

func truncateComment(raw string, maxLen int) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[:maxLen]
}

func (s *Server) handleInvokePolicy(w http.ResponseWriter, r *http.Request) {
	if s.k8sClient == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes client is not configured for write operations"})
		return
	}

	policyName := strings.TrimSpace(r.PathValue("policy"))
	if policyName == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "policy name is required"})
		return
	}

	var req InvokeRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	resp, status, errPayload := s.invokePolicySync(r.Context(), policyName, req, "sync_api", origin, actor)
	if errPayload != nil {
		s.writeJSON(w, status, errPayload)
		return
	}
	s.writeJSON(w, status, resp)
}

func (s *Server) invokePolicySync(
	ctx context.Context,
	policyName string,
	req InvokeRequest,
	triggerSource string,
	triggerOrigin faberv1beta1.TriggerOrigin,
	actor string,
) (*InvokeResponse, int, map[string]any) {
	if s.k8sClient == nil {
		return nil, http.StatusServiceUnavailable, map[string]any{"error": "kubernetes client is not configured for write operations"}
	}
	if req.TimeoutSeconds < 0 {
		return nil, http.StatusBadRequest, map[string]any{"error": "timeoutSeconds must be non-negative"}
	}

	policy, status, errPayload := s.resolvePolicy(ctx, policyName, req.Namespace)
	if errPayload != nil {
		return nil, status, errPayload
	}
	principal, verified := PrincipalFromContext(ctx)
	if code, msg := s.authorizePolicyOwner(ctx, policy, "trigger", principal, verified, actor); code != 0 {
		return nil, code, map[string]any{"error": msg}
	}
	if code, msg := s.auth.authorizeMutation(ctx, "create", policy.Namespace, ""); code != 0 {
		return nil, code, map[string]any{"error": msg}
	}

	return s.invokeResolvedPolicySync(ctx, policy, req, triggerSource, triggerOrigin, actor)
}

func (s *Server) invokeResolvedPolicySync(
	ctx context.Context,
	policy *faberv1beta1.Automation,
	req InvokeRequest,
	triggerSource string,
	triggerOrigin faberv1beta1.TriggerOrigin,
	actor string,
) (*InvokeResponse, int, map[string]any) {
	timeout := s.resolveEffectiveInvokeTimeout(ctx, policy, req.TimeoutSeconds)
	runID := uuid.NewString()

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Subscribe before creating the CR so no fast completion event is missed.
	evCh, unsub := s.store.Subscribe(waitCtx, store.EventFilter{RunID: runID})
	defer unsub()

	created, createStatus, errMsg := s.startPolicyRun(ctx, policy, runID, req.Input, req.DryRun, req.DedupeKey, triggerSource, triggerOrigin, actor)
	if errMsg != "" {
		return nil, createStatus, map[string]any{"error": errMsg}
	}

	checkDone := func() (*InvokeResponse, int, string, bool) {
		cur, err := s.store.GetRun(ctx, runID)
		if err != nil {
			return nil, 0, created.Phase, false
		}
		phase := faberv1beta1.RunPhase(cur.Phase)
		if phase.IsTerminal() {
			resp := buildInvokeResponse(cur)
			if cp, cpErr := s.store.GetCheckpoint(ctx, runID); cpErr == nil {
				resp.Approval = buildInvokeApprovalResponse(cur.ID, cp)
			}
			return resp, http.StatusOK, cur.Phase, true
		}
		if phase == faberv1beta1.RunPhaseWaitingApproval {
			resp := buildInvokeResponse(cur)
			if cp, cpErr := s.store.GetCheckpoint(ctx, runID); cpErr == nil {
				resp.Approval = buildInvokeApprovalResponse(cur.ID, cp)
			} else {
				resp.Approval = &InvokeApprovalResponse{
					Required:   true,
					State:      string(faberv1beta1.ApprovalStatePending),
					Decision:   string(store.ApprovalDecisionPending),
					ApproveURL: "/api/v1/runs/" + cur.ID + "/approve",
					RejectURL:  "/api/v1/runs/" + cur.ID + "/reject",
				}
			}
			return resp, http.StatusAccepted, cur.Phase, true
		}
		return nil, 0, cur.Phase, false
	}

	if res, code, _, done := checkDone(); done {
		return res, code, nil
	}

	poll := time.NewTicker(invokePollInterval)
	defer poll.Stop()

	lastPhase := created.Phase
	for {
		select {
		case <-waitCtx.Done():
			if res, code, phase, done := checkDone(); done {
				return res, code, nil
			} else if phase != "" {
				lastPhase = phase
			}
			if ctx.Err() != nil {
				return nil, http.StatusRequestTimeout, map[string]any{
					"error":     "client cancelled request",
					"runId":     created.RunID,
					"runName":   created.Name,
					"namespace": created.Namespace,
					"policy":    created.PolicyName,
					"phase":     lastPhase,
				}
			}
			return nil, http.StatusGatewayTimeout, map[string]any{
				"error":     fmt.Sprintf("timed out after %s waiting for remediation run to complete", timeout),
				"runId":     created.RunID,
				"runName":   created.Name,
				"namespace": created.Namespace,
				"policy":    created.PolicyName,
				"phase":     lastPhase,
			}
		case _, open := <-evCh:
			if res, code, phase, done := checkDone(); done {
				return res, code, nil
			} else if phase != "" {
				lastPhase = phase
			}
			if !open {
				evCh = nil
			}
		case <-poll.C:
			if res, code, phase, done := checkDone(); done {
				return res, code, nil
			} else if phase != "" {
				lastPhase = phase
			}
		}
	}
}

func (s *Server) startPolicyRun(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	preassignedRunID string,
	rawInput json.RawMessage,
	dryRun bool,
	dedupeOverride string,
	triggerSource string,
	triggerOrigin faberv1beta1.TriggerOrigin,
	actor string,
) (*TriggerRunResponse, int, string) {
	pb := s.resolvePlaybookForAutomation(ctx, auto)
	inputBytes, err := normalizeInputJSON(rawInput)
	if err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}

	var inputSchema []byte
	if pb != nil && pb.Spec.InputSchema != nil {
		inputSchema = pb.Spec.InputSchema.Raw
	}
	if err := schema.ValidateInput(inputSchema, inputBytes); err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	if len(inputBytes) == 0 && len(bytes.TrimSpace(inputSchema)) > 0 {
		inputBytes = []byte(`{}`)
	}

	inputMap := map[string]any{}
	if len(inputBytes) > 0 {
		if unmarshalErr := json.Unmarshal(inputBytes, &inputMap); unmarshalErr != nil {
			inputMap = map[string]any{}
		}
	}

	dedupeKey := strings.TrimSpace(dedupeOverride)
	if dedupeKey == "" && auto.Spec.Overrides != nil && strings.TrimSpace(auto.Spec.Overrides.DedupeKey) != "" {
		evaluated, celErr := s.cel.EvalDedupeKey(auto.Spec.Overrides.DedupeKey, inputMap)
		if celErr != nil {
			return nil, http.StatusBadRequest, fmt.Sprintf("evaluate dedupeKey CEL: %v", celErr)
		}
		dedupeKey = evaluated
	}
	if dedupeKey == "" {
		dedupeKey = trigger.DefaultDedupeKey(auto.Name, inputMap)
	}

	runID := strings.TrimSpace(preassignedRunID)
	if runID == "" {
		runID = uuid.NewString()
	}
	runName := generateInteractiveRunName(auto.Name, runID)
	plannedTier := 0
	repoName := primaryAutomationRepoName(auto)
	if repoName != "" || (pb != nil && pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil && (pb.Spec.Requires.Validator.Required == nil || *pb.Spec.Requires.Validator.Required)) {
		plannedTier = 1
	}

	modelPrimary := s.resolveEffectiveModelPrimary(ctx, auto)

	now := s.now().UTC()
	initialTrust := string(auto.Spec.Trust)
	if dryRun {
		initialTrust = string(faberv1beta1.TrustLevelObserve)
	}
	storeRun := &store.Run{
		ID:            runID,
		Namespace:     auto.Namespace,
		Name:          runName,
		PolicyName:    auto.Name,
		RepoName:      repoName,
		DedupeKey:     dedupeKey,
		TriggerSource: triggerSource,
		Phase:         string(faberv1beta1.RunPhasePending),
		Tier:          plannedTier,
		DryRun:        dryRun,
		TrustDecision: initialTrust,
		InputJSON:     string(inputBytes),
		ModelPrimary:  modelPrimary,
		StartedAt:     now,
	}
	if err := s.store.CreateRun(ctx, storeRun); err != nil {
		s.logger.Error("persist initial Pending run failed", slog.String("run_id", runID), slog.Any("error", err))
		return nil, http.StatusInternalServerError, "failed to create run record"
	}

	var specInput *apiextensionsv1.JSON
	if len(inputBytes) > 0 {
		specInput = &apiextensionsv1.JSON{Raw: append([]byte(nil), inputBytes...)}
	}
	cr := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runName,
			Namespace: auto.Namespace,
			Labels: map[string]string{
				trigger.LabelAutomation:    auto.Name,
				trigger.LabelTriggerSource: triggerSource,
			},
			Annotations: map[string]string{
				faberv1beta1.AnnotationRunID: runID,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: triggerSource,
			TriggerOrigin: triggerOrigin,
			Actor:         strings.TrimSpace(actor),
			DedupeKey:     dedupeKey,
			Input:         specInput,
			DryRun:        dryRun,
		},
	}
	if err := s.k8sClient.Create(ctx, cr); err != nil {
		s.logger.Error("create AutomationRun CR failed",
			slog.String("run_id", runID),
			slog.String("automation", auto.Name),
			slog.Any("error", err),
		)
		failedAt := s.now().UTC()
		storeRun.Phase = string(faberv1beta1.RunPhaseFailed)
		storeRun.Error = fmt.Sprintf("create AutomationRun CR: %v", err)
		storeRun.FinishedAt = &failedAt
		if updateErr := s.store.UpdateRun(ctx, storeRun); updateErr != nil {
			s.logger.Warn("mark failed store run after CR create error failed", slog.String("run_id", runID), slog.Any("error", updateErr))
		}
		return nil, http.StatusInternalServerError, "failed to create AutomationRun CR"
	}

	if _, err := s.store.Publish(ctx, store.RunEvent{
		RunID:      runID,
		PolicyName: auto.Name,
		Type:       "run.created",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"name":          runName,
			"namespace":     auto.Namespace,
			"phase":         string(faberv1beta1.RunPhasePending),
			"dryRun":        dryRun,
			"triggerSource": triggerSource,
		}),
	}); err != nil {
		s.logger.Warn("publish run.created event failed", slog.String("run_id", runID), slog.Any("error", err))
	}

	triggerActor := triggerSource
	if principal, ok := PrincipalFromContext(ctx); ok && strings.TrimSpace(principal.Subject) != "" {
		triggerActor = strings.TrimSpace(principal.Subject)
	}
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: auto.Namespace,
		Policy:    auto.Name,
		RunID:     runID,
		Actor:     triggerActor,
		Outcome:   "accepted",
		Details: map[string]any{
			"runName":       runName,
			"triggerSource": triggerSource,
			"dedupeKey":     dedupeKey,
			"dryRun":        dryRun,
		},
	})

	return &TriggerRunResponse{
		RunID:      runID,
		Name:       runName,
		Namespace:  auto.Namespace,
		PolicyName: auto.Name,
		DedupeKey:  dedupeKey,
		DryRun:     dryRun,
		Phase:      string(faberv1beta1.RunPhasePending),
	}, http.StatusCreated, ""
}

func primaryAutomationRepoName(auto *faberv1beta1.Automation) string {
	if auto == nil || len(auto.Spec.RepositoryRefs) == 0 {
		return ""
	}
	return strings.TrimSpace(auto.Spec.RepositoryRefs[0].Name)
}

func (s *Server) resolvePlaybookForAutomation(ctx context.Context, auto *faberv1beta1.Automation) *faberv1beta1.Playbook {
	if s.k8sReader == nil || auto == nil || auto.Spec.PlaybookRef == nil {
		return nil
	}
	name := strings.TrimSpace(auto.Spec.PlaybookRef.Name)
	if name == "" {
		return nil
	}
	var pb faberv1beta1.Playbook
	if err := s.k8sReader.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: name}, &pb); err != nil {
		return nil
	}
	return &pb
}

func (s *Server) resolvePolicy(ctx context.Context, name, namespace string) (*faberv1beta1.Automation, int, map[string]any) {
	if s.k8sReader == nil {
		return nil, http.StatusServiceUnavailable, map[string]any{"error": "kubernetes reader is not configured"}
	}
	ns := strings.TrimSpace(namespace)
	if ns != "" {
		var auto faberv1beta1.Automation
		if err := s.k8sReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &auto); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("automation %s/%s not found", ns, name)}
			}
			s.logger.Error("get Automation failed", slog.String("automation", name), slog.String("namespace", ns), slog.Any("error", err))
			return nil, http.StatusInternalServerError, map[string]any{"error": "failed to look up automation"}
		}
		return &auto, http.StatusOK, nil
	}

	var items []faberv1beta1.Automation
	if len(s.watchNamespaces) > 0 {
		for _, queryNS := range s.watchNamespaces {
			var list faberv1beta1.AutomationList
			if err := s.k8sReader.List(ctx, &list, listOptionsForNamespace(queryNS)...); err != nil {
				s.logger.Error("list Automations failed", slog.String("automation", name), slog.String("namespace", queryNS), slog.Any("error", err))
				return nil, http.StatusInternalServerError, map[string]any{"error": "failed to look up automation"}
			}
			items = append(items, list.Items...)
		}
	} else {
		var list faberv1beta1.AutomationList
		if err := s.k8sReader.List(ctx, &list); err != nil {
			s.logger.Error("list Automations failed", slog.String("automation", name), slog.Any("error", err))
			return nil, http.StatusInternalServerError, map[string]any{"error": "failed to look up automation"}
		}
		items = list.Items
	}

	var matches []faberv1beta1.Automation
	for i := range items {
		if items[i].Name == name {
			matches = append(matches, items[i])
		}
	}
	switch len(matches) {
	case 0:
		return nil, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("automation %q not found", name)}
	case 1:
		return &matches[0], http.StatusOK, nil
	default:
		namespaces := make([]string, 0, len(matches))
		for i := range matches {
			namespaces = append(namespaces, matches[i].Namespace)
		}
		sort.Strings(namespaces)
		return nil, http.StatusConflict, map[string]any{
			"error":      fmt.Sprintf("automation %q exists in multiple namespaces, specify namespace", name),
			"namespaces": namespaces,
		}
	}
}

func (s *Server) resolveEffectiveModelPrimary(ctx context.Context, auto *faberv1beta1.Automation) string {
	if auto == nil {
		return ""
	}
	if auto.Spec.Overrides != nil {
		if m := strings.TrimSpace(auto.Spec.Overrides.Model); m != "" {
			return m
		}
	}
	if conn := s.resolveLLMConnectorForAutomation(ctx, auto); conn != nil && conn.Spec.Config != nil {
		if m := strings.TrimSpace(conn.Spec.Config["defaultModel"]); m != "" {
			return m
		}
	}
	return ""
}

func (s *Server) resolveLLMConnectorForAutomation(ctx context.Context, auto *faberv1beta1.Automation) *faberv1beta1.Connector {
	if s.k8sReader == nil || auto == nil {
		return nil
	}
	if auto.Spec.Overrides != nil && auto.Spec.Overrides.ModelConnectorRef != nil && strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name) != "" {
		var conn faberv1beta1.Connector
		if err := s.k8sReader.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name)}, &conn); err == nil {
			return &conn
		}
		return nil
	}
	var list faberv1beta1.ConnectorList
	if err := s.k8sReader.List(ctx, &list, listOptionsForNamespace(auto.Namespace)...); err != nil {
		return nil
	}
	var match *faberv1beta1.Connector
	count := 0
	for i := range list.Items {
		if list.Items[i].Spec.Type == faberv1beta1.ConnectorTypeLLM && list.Items[i].Spec.Default {
			count++
			match = list.Items[i].DeepCopy()
		}
	}
	if count == 1 {
		return match
	}
	return nil
}

func (s *Server) resolveEffectiveInvokeTimeout(ctx context.Context, auto *faberv1beta1.Automation, requestedSeconds int) time.Duration {
	if requestedSeconds > 0 {
		d := time.Duration(requestedSeconds) * time.Second
		if d > maxInvokeTimeout {
			return maxInvokeTimeout
		}
		return d
	}
	if auto != nil && auto.Spec.Overrides != nil && auto.Spec.Overrides.Limits != nil && auto.Spec.Overrides.Limits.Timeout != nil && auto.Spec.Overrides.Limits.Timeout.Duration > 0 {
		d := auto.Spec.Overrides.Limits.Timeout.Duration + invokeTimeoutBuffer
		if d > defaultInvokeMaxWait {
			return defaultInvokeMaxWait
		}
		return d
	}
	if pb := s.resolvePlaybookForAutomation(ctx, auto); pb != nil && pb.Spec.Limits != nil && pb.Spec.Limits.Timeout != nil && pb.Spec.Limits.Timeout.Duration > 0 {
		d := pb.Spec.Limits.Timeout.Duration + invokeTimeoutBuffer
		if d > defaultInvokeMaxWait {
			return defaultInvokeMaxWait
		}
		return d
	}
	return defaultInvokeMaxWait
}

func buildInvokeResponse(run *store.Run) *InvokeResponse {
	resp := &InvokeResponse{
		RunID:         run.ID,
		RunName:       run.Name,
		Namespace:     run.Namespace,
		Policy:        run.PolicyName,
		Phase:         run.Phase,
		Tier:          run.Tier,
		DryRun:        run.DryRun,
		Steps:         run.Steps,
		SuggestedRule: run.SuggestedRule,
		Error:         run.Error,
		Usage: InvokeUsageResponse{
			InputTokens:     run.InputTokens,
			CachedTokens:    run.CachedTokens,
			OutputTokens:    run.OutputTokens,
			ReasoningTokens: run.ReasoningTokens,
			CostUSD:         run.CostUSD,
		},
	}

	if trimmed := bytes.TrimSpace([]byte(run.OutputJSON)); len(trimmed) > 0 && json.Valid(trimmed) {
		resp.Output = json.RawMessage(trimmed)
	}
	if run.PRURL != "" || run.PRNumber > 0 || run.PRBranch != "" || run.PRState != "" {
		resp.PR = &InvokePRResponse{
			URL:       run.PRURL,
			Number:    run.PRNumber,
			Branch:    run.PRBranch,
			CommitSHA: run.PRCommitSHA,
			Verified:  run.PRVerified,
			State:     run.PRState,
		}
	}
	if run.FinishedAt != nil && !run.StartedAt.IsZero() {
		if dur := run.FinishedAt.Sub(run.StartedAt).Milliseconds(); dur > 0 {
			resp.DurationMs = dur
		}
	}
	return resp
}

func decodeOptionalJSONBody(body io.Reader, dst any) error {
	if body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxAPIBodyBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if len(raw) > maxAPIBodyBytes {
		return errors.New("request body exceeds 1 MiB limit")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("invalid JSON request body: %w", err)
	}
	return nil
}

func normalizeInputJSON(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("input must be valid JSON")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, fmt.Errorf("compact input JSON: %w", err)
	}
	return compact.Bytes(), nil
}

func generateInteractiveRunName(policyName, runID string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(policyName) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	prefix := strings.Trim(b.String(), "-")
	if prefix == "" {
		prefix = "run"
	}
	suffix := strings.ReplaceAll(strings.ToLower(runID), "-", "")
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	if suffix == "" {
		suffix = "00000000"
	}
	maxPrefix := maxK8sResourceNameLen - len(suffix) - 1
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + "-" + suffix
}

func buildRunApprovalView(cp *store.Checkpoint) *RunApprovalView {
	if cp == nil {
		return nil
	}
	reqApprovals := cp.RequiredApprovals
	if reqApprovals <= 0 {
		reqApprovals = 1
	}
	return &RunApprovalView{
		Required:          true,
		State:             approvalStateString(cp.Decision),
		Decision:          string(cp.Decision),
		DecidedBy:         cp.DecidedBy,
		DecidedAt:         cp.DecidedAt,
		Comment:           cp.Comment,
		ExpiresAt:         cp.ExpiresAt,
		Approvals:         cp.Approvals,
		RequiredApprovals: reqApprovals,
	}
}

func buildInvokeApprovalResponse(runID string, cp *store.Checkpoint) *InvokeApprovalResponse {
	if cp == nil {
		return nil
	}
	expiresAt := cp.ExpiresAt
	resp := &InvokeApprovalResponse{
		Required:  true,
		State:     approvalStateString(cp.Decision),
		Decision:  string(cp.Decision),
		DecidedBy: cp.DecidedBy,
		DecidedAt: cp.DecidedAt,
		Comment:   cp.Comment,
		ExpiresAt: &expiresAt,
	}
	if cp.Decision == store.ApprovalDecisionPending && runID != "" {
		resp.ApproveURL = "/api/v1/runs/" + runID + "/approve"
		resp.RejectURL = "/api/v1/runs/" + runID + "/reject"
	}
	return resp
}

func approvalStateString(dec store.ApprovalDecision) string {
	switch dec {
	case store.ApprovalDecisionApproved:
		return string(faberv1beta1.ApprovalStateApproved)
	case store.ApprovalDecisionRejected:
		return string(faberv1beta1.ApprovalStateRejected)
	case store.ApprovalDecisionExpired:
		return string(faberv1beta1.ApprovalStateExpired)
	default:
		return string(faberv1beta1.ApprovalStatePending)
	}
}

func marshalJSONOrEmpty(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
