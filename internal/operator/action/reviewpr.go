package action

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// DefaultMissingReviewRiskScore is the conservative fallback risk score applied
// when structured review output omits riskScore so missing scores fail closed
// and never qualify for automatic approval.
const DefaultMissingReviewRiskScore int32 = 3

// ReviewPRActionRequest carries the structured review verdict, risk score (0 to 5),
// inline diff comments, destructive-diff signals, and cross-vendor AITL verifier
// metadata for a review_pr action.
type ReviewPRActionRequest struct {
	PRNumber            int
	CommitSHA           string
	Summary             string
	RequestedEvent      forge.ReviewEvent
	RiskScore           int32
	RiskScoreSet        bool
	Comments            []forge.PRReviewComment
	CommitStatusContext string
	TargetURL           string
	Attribution         *forge.Attribution

	ChangedPaths      []string
	ChangedKinds      []string
	UnifiedDiff       string
	DestructiveDiff   bool
	DestructiveReason string

	VerifierModel     string
	VerifierSummary   string
	VerifierRan       bool
	VerifierApproved  bool
	VerifierRiskScore *int32
}

// ReviewPRActionResult records the published review, commit status, effective
// event after TrustPolicy and safety gating, and any downgrade rationale.
type ReviewPRActionResult struct {
	Review                  *forge.PRReviewResult
	CommitStatus            *forge.CommitStatusResult
	EffectiveEvent          forge.ReviewEvent
	RequestedEvent          forge.ReviewEvent
	RiskScore               int32
	DowngradedFrom          forge.ReviewEvent
	DowngradeReason         string
	CommitStatusContext     string
	CommitStatusState       forge.CommitStatusState
	CommitStatusDescription string
	DestructiveDiff         bool
	DestructiveReason       string
}

type reviewPolicyOutcome struct {
	RequestedEvent          forge.ReviewEvent
	EffectiveEvent          forge.ReviewEvent
	RiskScore               int32
	DowngradedFrom          forge.ReviewEvent
	DowngradeReason         string
	CommitStatusContext     string
	CommitStatusState       forge.CommitStatusState
	CommitStatusDescription string
	DestructiveDiff         bool
	DestructiveReason       string
}

var destructiveReviewKinds = map[string]string{
	"customresourcedefinition":       "CRD manifest modification",
	"customresourcedefinitions":      "CRD manifest modification",
	"persistentvolumeclaim":          "PVC manifest modification",
	"persistentvolumeclaims":         "PVC manifest modification",
	"persistentvolume":               "PersistentVolume modification",
	"persistentvolumes":              "PersistentVolume modification",
	"secret":                         "Secret manifest modification",
	"secrets":                        "Secret manifest modification",
	"role":                           "RBAC Role modification",
	"roles":                          "RBAC Role modification",
	"clusterrole":                    "RBAC ClusterRole modification",
	"clusterroles":                   "RBAC ClusterRole modification",
	"rolebinding":                    "RBAC RoleBinding modification",
	"rolebindings":                   "RBAC RoleBinding modification",
	"clusterrolebinding":             "RBAC ClusterRoleBinding modification",
	"clusterrolebindings":            "RBAC ClusterRoleBinding modification",
	"networkpolicy":                  "NetworkPolicy modification",
	"networkpolicies":                "NetworkPolicy modification",
	"validatingwebhookconfiguration": "admission webhook modification",
	"mutatingwebhookconfiguration":   "admission webhook modification",
	"nodepool":                       "NodePool modification",
	"nodepools":                      "NodePool modification",
}

// DetectDestructiveOrSensitiveDiff inspects explicit destructive flags, changed
// Kubernetes kinds, changed file paths, and unified diff lines for destructive,
// CRD, PVC, or sensitive cluster mutations that must never be auto-approved.
func DetectDestructiveOrSensitiveDiff(req ReviewPRActionRequest) (bool, string) {
	if req.DestructiveDiff {
		reason := strings.TrimSpace(req.DestructiveReason)
		if reason == "" {
			reason = "destructive diff detected"
		}
		return true, reason
	}

	for _, rawKind := range req.ChangedKinds {
		norm := strings.ToLower(strings.TrimSpace(rawKind))
		if reason, hit := destructiveReviewKinds[norm]; hit {
			return true, reason
		}
	}

	for _, rawPath := range req.ChangedPaths {
		clean := strings.ToLower(strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")), "./"))
		switch {
		case strings.Contains(clean, "/crds/") || strings.HasPrefix(clean, "crds/") ||
			strings.Contains(clean, "customresourcedefinition") ||
			strings.HasSuffix(clean, "-crd.yaml") || strings.HasSuffix(clean, "-crd.yml") ||
			strings.HasSuffix(clean, "_crd.yaml") || strings.HasSuffix(clean, "_crd.yml"):
			return true, fmt.Sprintf("CRD path %q modified", rawPath)
		case strings.Contains(clean, "persistentvolumeclaim") ||
			strings.HasSuffix(clean, "/pvc.yaml") || strings.HasSuffix(clean, "/pvc.yml") ||
			clean == "pvc.yaml" || clean == "pvc.yml" ||
			strings.Contains(path.Base(clean), "-pvc.") || strings.Contains(path.Base(clean), "_pvc."):
			return true, fmt.Sprintf("PVC path %q modified", rawPath)
		case strings.HasPrefix(clean, "talos/") || strings.HasPrefix(clean, ".github/workflows/") || strings.HasPrefix(clean, "flux/"):
			return true, fmt.Sprintf("protected infrastructure path %q modified", rawPath)
		}
	}

	if diff := req.UnifiedDiff; strings.TrimSpace(diff) != "" {
		lower := strings.ToLower(diff)
		switch {
		case strings.Contains(lower, "kind: customresourcedefinition"):
			return true, "CRD manifest detected in diff"
		case strings.Contains(lower, "kind: persistentvolumeclaim"):
			return true, "PVC manifest detected in diff"
		case strings.Contains(lower, "volumeclaimtemplates:"):
			return true, "StatefulSet volumeClaimTemplates detected in diff"
		}
	}

	return false, ""
}

// NormalizeRequestedReviewEvent maps flexible LLM verdict strings onto canonical
// forge.ReviewEvent values, defaulting empty strings to COMMENT.
func NormalizeRequestedReviewEvent(raw string) (forge.ReviewEvent, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "comment", "comment_only", "observe":
		return forge.ReviewEventComment, nil
	case "request_changes", "request-changes", "changes_requested", "reject", "block":
		return forge.ReviewEventRequestChanges, nil
	case "approve", "approved", "lgtm":
		return forge.ReviewEventApprove, nil
	default:
		return forgetypes.NormalizeReviewEvent(forge.ReviewEvent(raw))
	}
}

// evaluateReviewPolicy enforces HITL-first TrustPolicy gating, ReviewPRConfig
// flags, maxRiskScoreForApprove, cross-vendor AITL verifier gating, and the
// unconditional ban on approving destructive, CRD, or PVC diffs.
func evaluateReviewPolicy(
	act *faberv1beta1.PlaybookAction,
	decision TrustDecision,
	req ReviewPRActionRequest,
	humanApproved bool,
) (reviewPolicyOutcome, error) {
	requestedEvent, err := NormalizeRequestedReviewEvent(string(req.RequestedEvent))
	if err != nil {
		return reviewPolicyOutcome{}, err
	}

	var cfg *faberv1beta1.ReviewPRConfig
	if act != nil {
		cfg = act.ReviewPR
	}
	maxRiskForApprove := cfg.EffectiveMaxRiskScoreForApprove()
	allowApprove := cfg.EffectiveAllowApprove()
	allowRequestChanges := cfg.EffectiveAllowRequestChanges()

	riskScore := req.RiskScore
	if !req.RiskScoreSet {
		riskScore = DefaultMissingReviewRiskScore
	}
	if riskScore < 0 {
		riskScore = 0
	}
	if riskScore > 5 {
		riskScore = 5
	}
	if req.VerifierRiskScore != nil {
		vr := *req.VerifierRiskScore
		if vr > 5 {
			vr = 5
		}
		if vr > riskScore {
			riskScore = vr
		}
	}
	if req.VerifierRan && !req.VerifierApproved {
		minRejectedRisk := max(maxRiskForApprove+1, 3)
		if minRejectedRisk > 5 {
			minRejectedRisk = 5
		}
		if riskScore < minRejectedRisk {
			riskScore = minRejectedRisk
		}
	}

	destructive, destructiveReason := DetectDestructiveOrSensitiveDiff(req)
	effectiveEvent := requestedEvent
	var downgradedFrom forge.ReviewEvent
	var downgradeReason string

	downgrade := func(reason string) {
		if effectiveEvent != forge.ReviewEventComment {
			downgradedFrom = effectiveEvent
			effectiveEvent = forge.ReviewEventComment
			downgradeReason = reason
		}
	}

	// 1. Hard invariant: NEVER approve destructive, CRD, or PVC diffs under any trust level.
	if effectiveEvent == forge.ReviewEventApprove && destructive {
		downgrade("approval blocked: " + destructiveReason)
	}

	// 2. Enforce Playbook ReviewPRConfig flags and maxRiskScoreForApprove.
	if effectiveEvent == forge.ReviewEventApprove {
		switch {
		case !allowApprove:
			downgrade("approval blocked: allowApprove is disabled on playbook action")
		case riskScore > maxRiskForApprove:
			downgrade(fmt.Sprintf("approval blocked: risk score %d exceeds maxRiskScoreForApprove %d", riskScore, maxRiskForApprove))
		}
	}
	if effectiveEvent == forge.ReviewEventRequestChanges && !allowRequestChanges {
		downgrade("request changes blocked: allowRequestChanges is disabled on playbook action")
	}

	// 3. Enforce HITL-first TrustPolicy effective level.
	if effectiveEvent != forge.ReviewEventComment {
		switch decision.Formula.Effective {
		case faberv1beta1.TrustLevelObserve:
			downgrade("TrustPolicy effective level Observe restricts review_pr to COMMENT")
		case faberv1beta1.TrustLevelHITL:
			if !humanApproved {
				downgrade("TrustPolicy effective level HITL restricts review_pr to COMMENT")
			}
		case faberv1beta1.TrustLevelAITL:
			if !req.VerifierRan || !req.VerifierApproved {
				downgrade("AITL requires an independent cross-vendor verifier approval")
			} else if decision.Outcome != TrustOutcomeExecute {
				downgrade("AITL gate did not authorize review event: " + decision.Reason)
			}
		case faberv1beta1.TrustLevelAuto:
			if decision.Outcome != TrustOutcomeExecute {
				downgrade("Auto gate did not authorize review event: " + decision.Reason)
			}
		default:
			downgrade(fmt.Sprintf("unsupported trust level %q restricts review_pr to COMMENT", decision.Formula.Effective))
		}
	}

	statusContext := strings.TrimSpace(req.CommitStatusContext)
	if statusContext == "" {
		statusContext = cfg.EffectiveCommitStatusContext()
	}

	statusState := forge.CommitStatusStateSuccess
	if effectiveEvent == forge.ReviewEventRequestChanges || riskScore >= 4 || (req.VerifierRan && !req.VerifierApproved) {
		statusState = forge.CommitStatusStateFailure
	}

	summaryLine := firstReviewSentence(req.Summary)
	if summaryLine == "" {
		if statusState == forge.CommitStatusStateFailure {
			summaryLine = "blocking review findings"
		} else {
			summaryLine = "review complete"
		}
	}
	statusDesc := forgetypes.TruncateCommitStatusDescription(fmt.Sprintf("risk %d/5, %s", riskScore, summaryLine))

	return reviewPolicyOutcome{
		RequestedEvent:          requestedEvent,
		EffectiveEvent:          effectiveEvent,
		RiskScore:               riskScore,
		DowngradedFrom:          downgradedFrom,
		DowngradeReason:         downgradeReason,
		CommitStatusContext:     statusContext,
		CommitStatusState:       statusState,
		CommitStatusDescription: statusDesc,
		DestructiveDiff:         destructive,
		DestructiveReason:       destructiveReason,
	}, nil
}

func riskTierLabel(score int32) string {
	switch {
	case score >= 4:
		return "High risk"
	case score >= 2:
		return "Medium risk"
	default:
		return "Low risk"
	}
}

func renderReviewPRBody(req ReviewPRActionRequest, out reviewPolicyOutcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Risk %d/5 (%s) | Verdict: `%s`\n\n", out.RiskScore, riskTierLabel(out.RiskScore), out.EffectiveEvent)

	if summary := strings.TrimSpace(req.Summary); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}

	if out.DestructiveDiff {
		fmt.Fprintf(&b, "**Safety notice:** %s. Automatic approval is disabled for this diff.\n\n", out.DestructiveReason)
	}

	if out.DowngradedFrom != "" {
		fmt.Fprintf(&b, "**Policy gate:** requested `%s` was downgraded to `%s` (%s).\n\n",
			out.DowngradedFrom, out.EffectiveEvent, out.DowngradeReason)
	}

	if req.VerifierRan {
		status := "approved"
		if !req.VerifierApproved {
			status = "flagged concerns"
		}
		modelLabel := strings.TrimSpace(req.VerifierModel)
		if modelLabel != "" {
			fmt.Fprintf(&b, "**Cross-vendor verifier (%s):** %s", modelLabel, status)
		} else {
			fmt.Fprintf(&b, "**Cross-vendor verifier:** %s", status)
		}
		if vs := strings.TrimSpace(req.VerifierSummary); vs != "" {
			fmt.Fprintf(&b, " (%s)", vs)
		}
		b.WriteString("\n\n")
	}

	b.WriteString("> Comment `@faberops-bot review` to re-run or `@faberops-bot fix <instruction>` to push a validated fix commit.\n\n")

	if req.Attribution != nil && req.Attribution.Enabled {
		b.WriteString(forgetypes.PRFooterAttribution)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func firstReviewSentence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		trimmed = strings.TrimSpace(trimmed[:idx])
	}
	return trimmed
}

func (r *Router) dispatchReviewPR(
	ctx context.Context,
	req DispatchRequest,
	decision TrustDecision,
	res *DispatchResult,
) (*DispatchResult, error) {
	if req.DryRun || decision.Formula.KillSwitchActive {
		res.Status.Status = "observe"
		res.Status.Message = decision.Reason
		return res, nil
	}
	if r.forge == nil {
		err := errors.New("action: forge client is required for review_pr")
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}
	if req.ReviewPR == nil {
		err := errors.New("action: review_pr request payload is required")
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	reviewReq := *req.ReviewPR
	if !reviewReq.VerifierRan && req.VerifierRan {
		reviewReq.VerifierRan = req.VerifierRan
		reviewReq.VerifierApproved = req.VerifierApproved
		if strings.TrimSpace(reviewReq.VerifierSummary) == "" {
			reviewReq.VerifierSummary = req.VerifierReason
		}
	}

	outcome, err := evaluateReviewPolicy(req.Action, decision, reviewReq, req.HumanApproved)
	if err != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	// Merge-gating review events (APPROVE / REQUEST_CHANGES) must pass the full
	// sealed Evidence Verdict Gate. Informational COMMENT reviews still fail closed
	// if secret scanning failed.
	if outcome.EffectiveEvent == forge.ReviewEventApprove || outcome.EffectiveEvent == forge.ReviewEventRequestChanges {
		if evErr := validateEvidenceStatusForMutation(faberv1beta1.ActionKindReviewPR, res.Evidence); evErr != nil {
			res.Status.Status = "blocked"
			res.Status.Message = truncateActionMessage(evErr.Error())
			return res, evErr
		}
	} else if res.Evidence != nil && res.Evidence.SecretScanPassed != nil && !*res.Evidence.SecretScanPassed {
		res.Status.Status = "blocked"
		res.Status.Message = truncateActionMessage(effective.ErrSecretScanFailed.Error())
		return res, effective.ErrSecretScanFailed
	}

	body := renderReviewPRBody(reviewReq, outcome)
	prReviewRes, err := r.forge.CreatePRReview(ctx, forge.PRReviewRequest{
		PRNumber:  reviewReq.PRNumber,
		CommitSHA: reviewReq.CommitSHA,
		Body:      body,
		Event:     outcome.EffectiveEvent,
		Comments:  reviewReq.Comments,
	})
	if err != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	statusRes, err := r.forge.SetCommitStatus(ctx, forge.CommitStatusRequest{
		SHA:         reviewReq.CommitSHA,
		Context:     outcome.CommitStatusContext,
		State:       outcome.CommitStatusState,
		Description: outcome.CommitStatusDescription,
		TargetURL:   reviewReq.TargetURL,
	})
	if err != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(err.Error())
		return res, err
	}

	res.ReviewResult = &ReviewPRActionResult{
		Review:                  prReviewRes,
		CommitStatus:            statusRes,
		EffectiveEvent:          outcome.EffectiveEvent,
		RequestedEvent:          outcome.RequestedEvent,
		RiskScore:               outcome.RiskScore,
		DowngradedFrom:          outcome.DowngradedFrom,
		DowngradeReason:         outcome.DowngradeReason,
		CommitStatusContext:     outcome.CommitStatusContext,
		CommitStatusState:       outcome.CommitStatusState,
		CommitStatusDescription: outcome.CommitStatusDescription,
		DestructiveDiff:         outcome.DestructiveDiff,
		DestructiveReason:       outcome.DestructiveReason,
	}
	res.Status.Status = "succeeded"
	if prReviewRes != nil && strings.TrimSpace(prReviewRes.URL) != "" {
		res.Status.Target = prReviewRes.URL
	} else {
		res.Status.Target = fmt.Sprintf("pr#%d", reviewReq.PRNumber)
	}
	res.Status.Message = truncateActionMessage(fmt.Sprintf(
		"posted %s review on PR #%d (risk %d/5, status %s=%s)",
		outcome.EffectiveEvent, reviewReq.PRNumber, outcome.RiskScore, outcome.CommitStatusContext, outcome.CommitStatusState,
	))
	doneTS := metav1.NewTime(r.now().UTC())
	res.Status.ExecutedAt = &doneTS
	return res, nil
}
