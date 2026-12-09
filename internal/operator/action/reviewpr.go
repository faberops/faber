package action

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"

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

// ReviewAnswerStore atomically claims and releases same-head pull request
// comment deduplication keys so repeated or concurrent runs never post two
// identical comments at the same head SHA.
type ReviewAnswerStore interface {
	// Claim atomically reserves key. It returns (true, nil) if this caller
	// acquired the claim and may post the comment, or (false, nil) if key
	// is already claimed or posted.
	Claim(ctx context.Context, key string) (claimed bool, err error)
	// Release removes an uncommitted claim when the forge write fails so a
	// subsequent retry can post the comment.
	Release(ctx context.Context, key string) error
}

// ReviewAnswerTracker is an atomic in-memory ReviewAnswerStore used as the
// fallback when no durable store is configured.
type ReviewAnswerTracker struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

// NewReviewAnswerTracker returns an atomic in-memory tracker for posted PR review comments.
func NewReviewAnswerTracker() *ReviewAnswerTracker {
	return &ReviewAnswerTracker{
		seen: make(map[string]struct{}),
	}
}

// Claim atomically reserves key, returning true only for the first caller.
func (t *ReviewAnswerTracker) Claim(_ context.Context, key string) (bool, error) {
	if t == nil || key == "" {
		return true, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seen == nil {
		t.seen = make(map[string]struct{})
	}
	if _, exists := t.seen[key]; exists {
		return false, nil
	}
	t.seen[key] = struct{}{}
	return true, nil
}

// Release removes key so a retry after a failed forge write may claim it again.
func (t *ReviewAnswerTracker) Release(_ context.Context, key string) error {
	if t == nil || key == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.seen, key)
	return nil
}

func reviewAnswerDedupKey(repoKey string, prNumber int, commitSHA, kind, body string, comments []forge.PRReviewComment) string {
	sha := strings.TrimSpace(commitSHA)
	if prNumber <= 0 || sha == "" {
		return ""
	}
	repo := strings.ToLower(strings.TrimSpace(repoKey))
	var b strings.Builder
	fmt.Fprintf(&b, "%s\x00%d\x00%s\x00%s\x00%s", repo, prNumber, sha, kind, strings.TrimSpace(body))
	for _, c := range comments {
		fmt.Fprintf(&b, "\x00%s:%d:%s:%s:%s", c.Path, c.Line, c.Side, strings.TrimSpace(c.Body), strings.TrimSpace(c.Suggestion))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// SanitizeReviewFailureReason maps raw internal error text to a short, safe
// public reason suitable for forge commit statuses and PR comments. Detailed
// errors remain in AutomationRun status and operator logs.
func SanitizeReviewFailureReason(raw string) string {
	trimmed := firstReviewSentence(raw)
	if trimmed == "" {
		return "review run failed"
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.Contains(lower, "context deadline exceeded"):
		return "context deadline exceeded"
	case strings.Contains(lower, "context canceled"):
		return "review run canceled"
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests") || strings.Contains(lower, "status 429") || strings.Contains(lower, "http 429"):
		return "provider rate limit exceeded"
	case strings.Contains(lower, "unauthorized") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "invalid api key") || strings.Contains(lower, "authentication") || strings.Contains(lower, "status 401") || strings.Contains(lower, "status 403"):
		return "provider authentication failed"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host") || strings.Contains(lower, "dial tcp") || strings.Contains(lower, "tls:") || strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "unexpected eof"):
		return "network error while running review"
	case strings.Contains(lower, "secret scan") || strings.Contains(lower, "diff policy") || strings.Contains(lower, "evidence"):
		return "review blocked by safety policy"
	case strings.Contains(lower, "spend cap") || strings.Contains(lower, "budget") || strings.Contains(lower, "circuit"):
		return "review stopped by budget or circuit limit"
	default:
		return "review run failed (check operator logs for details)"
	}
}

func shortCommitSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func resolveNoFindingsMode(cfg *faberv1beta1.ReviewPRConfig, fromCommentCommand bool) faberv1beta1.ReviewPROnNoFindings {
	if cfg != nil {
		if mode := cfg.EffectiveOnNoFindings(); mode != "" {
			return mode
		}
	}
	if fromCommentCommand {
		return faberv1beta1.ReviewPROnNoFindingsComment
	}
	return faberv1beta1.ReviewPROnNoFindingsStatus
}

// ReviewPRActionRequest carries the structured review verdict, risk score (0 to 5),
// inline diff comments, destructive-diff signals, and cross-vendor AITL verifier
// metadata for a review_pr action.
type ReviewPRActionRequest struct {
	// RepoKey uniquely identifies the forge host and repository (for example
	// "github.com/acme/demo") so comment deduplication never collides across repos.
	RepoKey             string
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

	// NoFindings marks a review run that completed with no findings (such as a noop
	// verdict). It selects the response using ReviewPRConfig.OnNoFindings and
	// FromCommentCommand.
	NoFindings bool

	// FromCommentCommand reports whether the run was triggered by an explicit pull
	// request comment command (such as "@faber review").
	FromCommentCommand bool

	// SkipReview and SkipCommitStatus allow delivery retries to post only the
	// part of a no-findings answer that has not yet been delivered.
	SkipReview       bool
	SkipCommitStatus bool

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
	CommentSkippedDuplicate bool
}

// ReviewPRFailureRequest describes a failed pull request review run so Faber can
// report an error commit status and, for comment-command runs, a short PR comment.
type ReviewPRFailureRequest struct {
	RepoKey             string
	PRNumber            int
	CommitSHA           string
	CommitStatusContext string
	Reason              string
	TargetURL           string
	FromCommentCommand  bool
	KillSwitchActive    bool
	SkipCommitStatus    bool
	SkipComment         bool
	Attribution         *forge.Attribution
}

// ReviewPRFailureResult records the commit status and optional PR comment posted
// for a failed pull request review run.
type ReviewPRFailureResult struct {
	CommitStatus            *forge.CommitStatusResult
	Comment                 *forge.CommentResult
	CommitStatusContext     string
	CommitStatusState       forge.CommitStatusState
	CommitStatusDescription string
	CommentSkippedDuplicate bool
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

	b.WriteString("> Comment `@faber review` to re-run or `@faber fix <instruction>` to push a validated fix commit.\n\n")

	if req.Attribution != nil && req.Attribution.Enabled {
		b.WriteString(forgetypes.PRFooterAttribution)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func renderNoFindingsReviewBody(req ReviewPRActionRequest) string {
	var b strings.Builder
	shortSHA := shortCommitSHA(req.CommitSHA)
	if shortSHA != "" {
		fmt.Fprintf(&b, "No findings at %s", shortSHA)
	} else {
		b.WriteString("No findings")
	}
	if reason := firstReviewSentence(req.Summary); reason != "" {
		fmt.Fprintf(&b, "\n\n%s", reason)
	}
	if req.Attribution != nil && req.Attribution.Enabled {
		fmt.Fprintf(&b, "\n\n%s", forgetypes.PRFooterAttribution)
	}
	return strings.TrimSpace(b.String())
}

func renderReviewPRFailureComment(commitSHA, reason string) string {
	shortSHA := shortCommitSHA(commitSHA)
	if shortSHA != "" {
		return fmt.Sprintf("Review failed at %s: %s", shortSHA, reason)
	}
	return fmt.Sprintf("Review failed: %s", reason)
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

	if reviewReq.NoFindings {
		return r.dispatchReviewPRNoFindings(ctx, req, decision, res, reviewReq)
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
	var prReviewRes *forge.PRReviewResult
	var skippedDup bool
	var dedupKey string
	var claimed bool
	if outcome.EffectiveEvent == forge.ReviewEventComment {
		dedupKey = reviewAnswerDedupKey(reviewReq.RepoKey, reviewReq.PRNumber, reviewReq.CommitSHA, "review:"+string(outcome.EffectiveEvent), body, reviewReq.Comments)
		if dedupKey != "" && r.reviewAnswers != nil {
			var claimErr error
			claimed, claimErr = r.reviewAnswers.Claim(ctx, dedupKey)
			if claimErr != nil {
				res.Status.Status = "failed"
				res.Status.Message = truncateActionMessage(claimErr.Error())
				return res, claimErr
			}
			skippedDup = !claimed
		}
	}
	if !skippedDup {
		prReviewRes, err = r.forge.CreatePRReview(ctx, forge.PRReviewRequest{
			PRNumber:  reviewReq.PRNumber,
			CommitSHA: reviewReq.CommitSHA,
			Body:      body,
			Event:     outcome.EffectiveEvent,
			Comments:  reviewReq.Comments,
		})
		if err != nil {
			if claimed && r.reviewAnswers != nil {
				_ = r.reviewAnswers.Release(ctx, dedupKey)
			}
			res.Status.Status = "failed"
			res.Status.Message = truncateActionMessage(err.Error())
			return res, err
		}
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
		CommentSkippedDuplicate: skippedDup,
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

func (r *Router) dispatchReviewPRNoFindings(
	ctx context.Context,
	req DispatchRequest,
	decision TrustDecision,
	res *DispatchResult,
	reviewReq ReviewPRActionRequest,
) (*DispatchResult, error) {
	if res.Evidence != nil && res.Evidence.SecretScanPassed != nil && !*res.Evidence.SecretScanPassed {
		res.Status.Status = "blocked"
		res.Status.Message = truncateActionMessage(effective.ErrSecretScanFailed.Error())
		return res, effective.ErrSecretScanFailed
	}

	var cfg *faberv1beta1.ReviewPRConfig
	if req.Action != nil {
		cfg = req.Action.ReviewPR
	}
	mode := resolveNoFindingsMode(cfg, reviewReq.FromCommentCommand)
	statusContext := strings.TrimSpace(reviewReq.CommitStatusContext)
	if statusContext == "" {
		statusContext = cfg.EffectiveCommitStatusContext()
	}

	if mode == faberv1beta1.ReviewPROnNoFindingsNone {
		res.Status.Status = "succeeded"
		res.Status.Target = fmt.Sprintf("pr#%d", reviewReq.PRNumber)
		res.Status.Message = truncateActionMessage(fmt.Sprintf(
			"no findings on PR #%d (onNoFindings=none, nothing posted)",
			reviewReq.PRNumber,
		))
		doneTS := metav1.NewTime(r.now().UTC())
		res.Status.ExecutedAt = &doneTS
		return res, nil
	}

	const statusDesc = "No findings"

	if mode == faberv1beta1.ReviewPROnNoFindingsStatus {
		var statusRes *forge.CommitStatusResult
		if !reviewReq.SkipCommitStatus && strings.TrimSpace(reviewReq.CommitSHA) != "" {
			var err error
			statusRes, err = r.forge.SetCommitStatus(ctx, forge.CommitStatusRequest{
				SHA:         strings.TrimSpace(reviewReq.CommitSHA),
				Context:     statusContext,
				State:       forge.CommitStatusStateSuccess,
				Description: statusDesc,
				TargetURL:   reviewReq.TargetURL,
			})
			if err != nil {
				res.ReviewResult = &ReviewPRActionResult{
					CommitStatusContext:     statusContext,
					CommitStatusState:       forge.CommitStatusStateSuccess,
					CommitStatusDescription: statusDesc,
				}
				res.Status.Status = "failed"
				res.Status.Message = truncateActionMessage(err.Error())
				return res, err
			}
		}
		res.ReviewResult = &ReviewPRActionResult{
			CommitStatus:            statusRes,
			CommitStatusContext:     statusContext,
			CommitStatusState:       forge.CommitStatusStateSuccess,
			CommitStatusDescription: statusDesc,
		}
		res.Status.Status = "succeeded"
		res.Status.Target = fmt.Sprintf("pr#%d", reviewReq.PRNumber)
		res.Status.Message = truncateActionMessage(fmt.Sprintf(
			"no findings on PR #%d (status %s=%s)",
			reviewReq.PRNumber, statusContext, forge.CommitStatusStateSuccess,
		))
		doneTS := metav1.NewTime(r.now().UTC())
		res.Status.ExecutedAt = &doneTS
		return res, nil
	}

	outcome := reviewPolicyOutcome{
		RequestedEvent:          forge.ReviewEventComment,
		EffectiveEvent:          forge.ReviewEventComment,
		CommitStatusContext:     statusContext,
		CommitStatusState:       forge.CommitStatusStateSuccess,
		CommitStatusDescription: statusDesc,
	}
	if mode == faberv1beta1.ReviewPROnNoFindingsApprove {
		approveReq := reviewReq
		approveReq.RequestedEvent = forge.ReviewEventApprove
		var err error
		outcome, err = evaluateReviewPolicy(req.Action, decision, approveReq, req.HumanApproved)
		if err != nil {
			res.Status.Status = "failed"
			res.Status.Message = truncateActionMessage(err.Error())
			return res, err
		}
		outcome.CommitStatusContext = statusContext
		outcome.CommitStatusState = forge.CommitStatusStateSuccess
		outcome.CommitStatusDescription = statusDesc
		if outcome.EffectiveEvent == forge.ReviewEventApprove {
			if evErr := validateEvidenceStatusForMutation(faberv1beta1.ActionKindReviewPR, res.Evidence); evErr != nil {
				outcome.DowngradedFrom = forge.ReviewEventApprove
				outcome.EffectiveEvent = forge.ReviewEventComment
				outcome.DowngradeReason = evErr.Error()
			}
		}
	}

	var (
		prReviewRes *forge.PRReviewResult
		statusRes   *forge.CommitStatusResult
		skippedDup  bool
		errs        []error
	)

	if !reviewReq.SkipReview {
		body := renderNoFindingsReviewBody(reviewReq)
		var dedupKey string
		var claimed bool
		var claimFailed bool
		if outcome.EffectiveEvent == forge.ReviewEventComment {
			dedupKey = reviewAnswerDedupKey(reviewReq.RepoKey, reviewReq.PRNumber, reviewReq.CommitSHA, "review:"+string(outcome.EffectiveEvent), body, nil)
			if dedupKey != "" && r.reviewAnswers != nil {
				var claimErr error
				claimed, claimErr = r.reviewAnswers.Claim(ctx, dedupKey)
				if claimErr != nil {
					errs = append(errs, claimErr)
					claimFailed = true
				} else {
					skippedDup = !claimed
				}
			}
		}
		if !claimFailed && !skippedDup {
			var err error
			prReviewRes, err = r.forge.CreatePRReview(ctx, forge.PRReviewRequest{
				PRNumber:  reviewReq.PRNumber,
				CommitSHA: reviewReq.CommitSHA,
				Body:      body,
				Event:     outcome.EffectiveEvent,
			})
			if err != nil {
				if claimed && r.reviewAnswers != nil {
					_ = r.reviewAnswers.Release(ctx, dedupKey)
				}
				errs = append(errs, err)
			}
		}
	}

	if !reviewReq.SkipCommitStatus && strings.TrimSpace(reviewReq.CommitSHA) != "" {
		var err error
		statusRes, err = r.forge.SetCommitStatus(ctx, forge.CommitStatusRequest{
			SHA:         strings.TrimSpace(reviewReq.CommitSHA),
			Context:     statusContext,
			State:       forge.CommitStatusStateSuccess,
			Description: statusDesc,
			TargetURL:   reviewReq.TargetURL,
		})
		if err != nil {
			errs = append(errs, err)
		}
	}

	res.ReviewResult = &ReviewPRActionResult{
		Review:                  prReviewRes,
		CommitStatus:            statusRes,
		EffectiveEvent:          outcome.EffectiveEvent,
		RequestedEvent:          outcome.RequestedEvent,
		RiskScore:               outcome.RiskScore,
		DowngradedFrom:          outcome.DowngradedFrom,
		DowngradeReason:         outcome.DowngradeReason,
		CommitStatusContext:     statusContext,
		CommitStatusState:       forge.CommitStatusStateSuccess,
		CommitStatusDescription: statusDesc,
		DestructiveDiff:         outcome.DestructiveDiff,
		DestructiveReason:       outcome.DestructiveReason,
		CommentSkippedDuplicate: skippedDup,
	}
	if combinedErr := errors.Join(errs...); combinedErr != nil {
		res.Status.Status = "failed"
		res.Status.Message = truncateActionMessage(combinedErr.Error())
		return res, combinedErr
	}

	res.Status.Status = "succeeded"
	if prReviewRes != nil && strings.TrimSpace(prReviewRes.URL) != "" {
		res.Status.Target = prReviewRes.URL
	} else {
		res.Status.Target = fmt.Sprintf("pr#%d", reviewReq.PRNumber)
	}
	res.Status.Message = truncateActionMessage(fmt.Sprintf(
		"no findings on PR #%d (%s review, status %s=%s)",
		reviewReq.PRNumber, outcome.EffectiveEvent, statusContext, forge.CommitStatusStateSuccess,
	))
	doneTS := metav1.NewTime(r.now().UTC())
	res.Status.ExecutedAt = &doneTS
	return res, nil
}

// PublishReviewPRFailure posts an error commit status for a failed pull request
// review run and, when triggered by a comment command, a short comment with the
// sanitized failure reason (deduplicated per repo, PR, and head commit SHA).
func (r *Router) PublishReviewPRFailure(ctx context.Context, req ReviewPRFailureRequest) (*ReviewPRFailureResult, error) {
	if req.KillSwitchActive {
		return &ReviewPRFailureResult{}, nil
	}
	if r.forge == nil {
		return nil, errors.New("action: forge client is required for review_pr failure reporting")
	}
	statusContext := strings.TrimSpace(req.CommitStatusContext)
	if statusContext == "" {
		statusContext = faberv1beta1.DefaultCommitStatusContext
	}
	reason := SanitizeReviewFailureReason(req.Reason)
	statusDesc := forgetypes.TruncateCommitStatusDescription(reason)
	out := &ReviewPRFailureResult{
		CommitStatusContext:     statusContext,
		CommitStatusState:       forge.CommitStatusStateError,
		CommitStatusDescription: statusDesc,
	}

	var errs []error
	if !req.SkipCommitStatus {
		if sha := strings.TrimSpace(req.CommitSHA); sha != "" {
			statusRes, err := r.forge.SetCommitStatus(ctx, forge.CommitStatusRequest{
				SHA:         sha,
				Context:     statusContext,
				State:       forge.CommitStatusStateError,
				Description: statusDesc,
				TargetURL:   req.TargetURL,
			})
			if err != nil {
				errs = append(errs, err)
			} else {
				out.CommitStatus = statusRes
			}
		}
	}

	if !req.SkipComment && req.FromCommentCommand && req.PRNumber > 0 {
		body := renderReviewPRFailureComment(req.CommitSHA, reason)
		dedupKey := reviewAnswerDedupKey(req.RepoKey, req.PRNumber, req.CommitSHA, "failure-comment", body, nil)
		var claimed bool
		var claimFailed bool
		if dedupKey != "" && r.reviewAnswers != nil {
			var claimErr error
			claimed, claimErr = r.reviewAnswers.Claim(ctx, dedupKey)
			if claimErr != nil {
				errs = append(errs, claimErr)
				claimFailed = true
			} else if !claimed {
				out.CommentSkippedDuplicate = true
			}
		}
		if !claimFailed && !out.CommentSkippedDuplicate {
			commentRes, err := r.forge.CommentOnPR(ctx, forge.CommentOnPRRequest{
				PRNumber:    req.PRNumber,
				Body:        body,
				Attribution: req.Attribution,
			})
			if err != nil {
				if claimed && r.reviewAnswers != nil {
					_ = r.reviewAnswers.Release(ctx, dedupKey)
				}
				errs = append(errs, err)
			} else {
				out.Comment = commentRes
			}
		}
	}

	return out, errors.Join(errs...)
}
