package ui

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/presets"
)

// Authorizer evaluates ownership-scoped ACLs (OwnerACLConfig) across
// PolicyTemplate, MaintenancePolicy, and ActionProfile resources.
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
	ACL        faberv1alpha1.ResolvedOwnerACL
	Principal  Principal
	Verified   bool
	Actor      string
}

// ResolvePolicyACL loads MaintenancePolicy namespace/policyName and resolves its
// effective OwnerACL across PolicyTemplate, MaintenancePolicy, and ActionProfiles.
func (a *Authorizer) ResolvePolicyACL(ctx context.Context, namespace, policyName string) faberv1alpha1.ResolvedOwnerACL {
	if a == nil || a.k8sReader == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(policyName) == "" {
		return faberv1alpha1.ResolvedOwnerACL{MinApprovals: 1}
	}
	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := a.k8sReader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: policyName}, &rawPolicy); err != nil {
		return faberv1alpha1.ResolvedOwnerACL{MinApprovals: 1}
	}
	return a.ResolveACLForPolicy(ctx, &rawPolicy)
}

// ResolveACLForPolicy resolves the effective OwnerACL for an already-loaded MaintenancePolicy.
func (a *Authorizer) ResolveACLForPolicy(ctx context.Context, rawPolicy *faberv1alpha1.MaintenancePolicy) faberv1alpha1.ResolvedOwnerACL {
	if rawPolicy == nil {
		return faberv1alpha1.ResolvedOwnerACL{MinApprovals: 1}
	}
	if a == nil || a.k8sReader == nil {
		return faberv1alpha1.ResolveOwnerACL(rawPolicy, nil, nil)
	}
	expanded, tmpl, err := presets.ResolvePolicy(ctx, a.k8sReader, rawPolicy)
	if err != nil {
		return faberv1alpha1.ResolveOwnerACL(rawPolicy, nil, nil)
	}

	actionProfiles := a.loadPolicyActionProfiles(ctx, tmpl, expanded)
	return resolveOwnerACLWithProfiles(expanded, tmpl, actionProfiles)
}

func (a *Authorizer) loadPolicyActionProfiles(
	ctx context.Context,
	tmpl *faberv1alpha1.PolicyTemplate,
	policy *faberv1alpha1.MaintenancePolicy,
) []*faberv1alpha1.ActionProfile {
	if policy == nil || a.k8sReader == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var names []string
	addNames := func(list []string) {
		for _, n := range list {
			trimmed := strings.TrimSpace(n)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			names = append(names, trimmed)
		}
	}

	addNames(faberv1alpha1.EffectiveActionProfileNames(tmpl, policy, nil))
	for i := range policy.Spec.Routes {
		if policy.Spec.Routes[i].ActionProfileRef != nil {
			addNames(faberv1alpha1.EffectiveActionProfileNames(tmpl, policy, &policy.Spec.Routes[i]))
		}
	}

	var profiles []*faberv1alpha1.ActionProfile
	if len(names) > 0 {
		for _, name := range names {
			var ap faberv1alpha1.ActionProfile
			if err := a.k8sReader.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: name}, &ap); err == nil {
				profiles = append(profiles, &ap)
			}
		}
		return profiles
	}

	var list faberv1alpha1.ActionProfileList
	if err := a.k8sReader.List(ctx, &list, client.InNamespace(policy.Namespace)); err == nil {
		var defaults []*faberv1alpha1.ActionProfile
		for i := range list.Items {
			if list.Items[i].Spec.Default {
				ap := list.Items[i]
				defaults = append(defaults, &ap)
			}
		}
		if len(defaults) == 1 {
			return defaults
		}
	}
	return nil
}

func resolveOwnerACLWithProfiles(
	policy *faberv1alpha1.MaintenancePolicy,
	tmpl *faberv1alpha1.PolicyTemplate,
	actionProfiles []*faberv1alpha1.ActionProfile,
) faberv1alpha1.ResolvedOwnerACL {
	var withApprovers []*faberv1alpha1.ActionProfile
	for _, ap := range actionProfiles {
		if ap != nil && ap.Spec.Approvers != nil {
			withApprovers = append(withApprovers, ap)
		}
	}
	if len(withApprovers) == 0 {
		return faberv1alpha1.ResolveOwnerACL(policy, tmpl, nil)
	}
	if len(withApprovers) == 1 {
		return faberv1alpha1.ResolveOwnerACL(policy, tmpl, withApprovers[0])
	}
	merged := faberv1alpha1.ResolveOwnerACL(policy, tmpl, withApprovers[0])
	for _, ap := range withApprovers[1:] {
		step := faberv1alpha1.ResolveOwnerACL(policy, tmpl, ap)
		if len(ap.Spec.Approvers.Users) > 0 || len(ap.Spec.Approvers.Groups) > 0 {
			merged.Users = step.Users
			merged.Groups = step.Groups
		}
		if step.RequireDistinctApprover {
			merged.RequireDistinctApprover = true
		}
		if step.MinApprovals > merged.MinApprovals {
			merged.MinApprovals = step.MinApprovals
		}
		if step.Configured {
			merged.Configured = true
		}
	}
	return merged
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
		return http.StatusForbidden, "forbidden: caller is not an authorized owner or approver for this policy"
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

func aclAllowsPrincipal(acl faberv1alpha1.ResolvedOwnerACL, p Principal) bool {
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
