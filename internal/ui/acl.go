package ui

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trust"
)

// ResolvedOwnerACL represents the effective approver and owner access control list
// derived from matching TrustPolicy resources for an Automation.
type ResolvedOwnerACL struct {
	Configured              bool
	Users                   []string
	Groups                  []string
	RequireDistinctApprover bool
	MinApprovals            int32
}

// HasSubjects reports whether any explicit allowed actors or groups are configured.
func (a ResolvedOwnerACL) HasSubjects() bool {
	return len(a.Users) > 0 || len(a.Groups) > 0
}

// Allows reports whether subject or any group in groups is authorized by this ACL.
func (a ResolvedOwnerACL) Allows(subject string, groups []string) bool {
	if !a.HasSubjects() {
		return true
	}
	normSub := strings.TrimSpace(subject)
	if normSub != "" {
		for _, u := range a.Users {
			if strings.EqualFold(strings.TrimSpace(u), normSub) {
				return true
			}
		}
	}
	for _, g := range groups {
		normG := strings.TrimSpace(g)
		if normG == "" {
			continue
		}
		for _, allowed := range a.Groups {
			if strings.EqualFold(strings.TrimSpace(allowed), normG) {
				return true
			}
		}
	}
	return false
}

// Authorizer evaluates ownership-scoped ACLs across TrustPolicy and Automation resources.
type Authorizer struct {
	k8sReader client.Reader
	metrics   *observability.Metrics
	audit     *observability.AuditLogger
	logger    *slog.Logger
}

// NewAuthorizer constructs an ownership ACL Authorizer.
func NewAuthorizer(reader client.Reader, metrics *observability.Metrics, audit *observability.AuditLogger, logger *slog.Logger) *Authorizer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Authorizer{
		k8sReader: reader,
		metrics:   metrics,
		audit:     audit,
		logger:    logger,
	}
}

// ACLCheckRequest captures context for an ownership ACL authorization decision.
type ACLCheckRequest struct {
	Namespace  string
	PolicyName string
	RunID      string
	Action     string
	ACL        ResolvedOwnerACL
	Principal  Principal
	Verified   bool
	Actor      string
}

// ResolvePolicyACL loads Automation namespace/policyName and resolves its
// effective approver ACL from matching TrustPolicy resources.
func (a *Authorizer) ResolvePolicyACL(ctx context.Context, namespace, policyName string) ResolvedOwnerACL {
	if a == nil || a.k8sReader == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(policyName) == "" {
		return ResolvedOwnerACL{MinApprovals: 1}
	}
	var auto faberv1beta1.Automation
	if err := a.k8sReader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: policyName}, &auto); err != nil {
		return ResolvedOwnerACL{MinApprovals: 1}
	}
	return a.ResolveACLForAutomation(ctx, &auto)
}

// ResolveACLForAutomation resolves the effective approver ACL for an already-loaded Automation.
func (a *Authorizer) ResolveACLForAutomation(ctx context.Context, auto *faberv1beta1.Automation) ResolvedOwnerACL {
	acl := ResolvedOwnerACL{MinApprovals: 1}
	if auto == nil || a == nil || a.k8sReader == nil {
		return acl
	}
	tp, err := trust.SelectMatchingPolicyForAutomation(ctx, a.k8sReader, auto)
	if err != nil || tp == nil || tp.Spec.Approvers == nil {
		return acl
	}
	ap := tp.Spec.Approvers
	acl.Users = append([]string(nil), ap.AllowedActors...)
	acl.Groups = append([]string(nil), ap.AllowedGroups...)
	acl.RequireDistinctApprover = ap.RequireDistinctApprover
	acl.MinApprovals = ap.EffectiveMinVotes()
	acl.Configured = len(acl.Users) > 0 || len(acl.Groups) > 0 || acl.RequireDistinctApprover || acl.MinApprovals > 1
	return acl
}

// AuthorizeAction verifies subject membership against req.ACL.
// Returns (0, "") when authorized, or (HTTP status, error message) when denied.
func (a *Authorizer) AuthorizeAction(_ context.Context, req ACLCheckRequest) (int, string) {
	if !req.ACL.Configured || !req.ACL.HasSubjects() {
		return 0, ""
	}
	if !req.Verified || strings.TrimSpace(req.Principal.Subject) == "" {
		a.recordDenial(req, "unauthenticated")
		return http.StatusForbidden, "forbidden: ownership ACL requires authentication or trusted proxy headers"
	}
	if !aclAllowsPrincipal(req.ACL, req.Principal) {
		a.recordDenial(req, "not_owner")
		return http.StatusForbidden, "forbidden: caller is not an authorized owner or approver for this automation"
	}
	return 0, ""
}

// AuthorizeDistinctApprover rejects self-approval when RequireDistinctApprover is enabled.
// Returns (0, "") when allowed, or (HTTP 403, error message) when denied.
func (a *Authorizer) AuthorizeDistinctApprover(_ context.Context, req ACLCheckRequest, triggeredBy string) (int, string) {
	if !req.ACL.RequireDistinctApprover {
		return 0, ""
	}
	normTrigger := strings.TrimSpace(triggeredBy)
	if normTrigger == "" {
		return 0, ""
	}
	candidates := []string{req.Principal.Subject, req.Principal.Email, req.Actor}
	for _, cand := range candidates {
		if norm := strings.TrimSpace(cand); norm != "" && strings.EqualFold(norm, normTrigger) {
			a.recordDenial(req, "distinct_approver_required")
			return http.StatusForbidden, "forbidden: distinct approver required (cannot approve a run you triggered)"
		}
	}
	return 0, ""
}

func (a *Authorizer) recordDenial(req ACLCheckRequest, reason string) {
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "unknown"
	}
	actor := strings.TrimSpace(req.Principal.Subject)
	if actor == "" {
		actor = strings.TrimSpace(req.Actor)
	}
	if actor == "" {
		actor = "anonymous"
	}
	if a != nil {
		if a.metrics != nil {
			a.metrics.IncAuthzDenied(action, reason)
		}
		a.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventAuthzDenied,
			Namespace: req.Namespace,
			Policy:    req.PolicyName,
			RunID:     req.RunID,
			Actor:     actor,
			Outcome:   "denied",
			Reason:    reason,
			Details: map[string]any{
				"action": action,
			},
		})
		if a.logger != nil {
			a.logger.Warn("ownership ACL denied action",
				slog.String("action", action),
				slog.String("reason", reason),
				slog.String("namespace", req.Namespace),
				slog.String("policy", req.PolicyName),
				slog.String("run_id", req.RunID),
				slog.String("actor", actor),
			)
		}
	}
}

func aclAllowsPrincipal(acl ResolvedOwnerACL, p Principal) bool {
	if !acl.HasSubjects() {
		return true
	}
	if strings.TrimSpace(p.Subject) != "" && acl.Allows(p.Subject, p.Groups) {
		return true
	}
	if strings.TrimSpace(p.Email) != "" && acl.Allows(p.Email, p.Groups) {
		return true
	}
	return false
}

func extractTriggeredByFromCheckpointBlob(blob []byte) string {
	if len(blob) == 0 {
		return ""
	}
	var meta struct {
		TriggeredBy string `json:"triggeredBy"`
	}
	if err := json.Unmarshal(blob, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.TriggeredBy)
}
