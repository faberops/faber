package policy

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

const (
	defaultMaxChangedFiles = 20
	defaultMaxChangedLines = 500
)

// EffectiveAllowPatterns returns the repository path globs the hard diff gate
// allows. Blast radius paths declared by the Playbook action take precedence
// over the repository guardrail allowPaths, exactly as Evaluate enforces them.
func EffectiveAllowPatterns(repo *faberv1beta1.Repository, blastRadius *faberv1beta1.BlastRadius) []string {
	var allowPatterns []string
	if repo != nil {
		allowPatterns = append(allowPatterns, repo.Spec.Guardrails.AllowPaths...)
	}
	if blastRadius != nil && len(blastRadius.Paths) > 0 {
		allowPatterns = blastRadius.Paths
	}
	return allowPatterns
}

// EffectiveDenyPatterns returns the repository path globs the hard diff gate forbids.
// The default hard deny paths always apply, even without a bound Repository.
func EffectiveDenyPatterns(repo *faberv1beta1.Repository) []string {
	var guardrails faberv1beta1.RepositoryGuardrails
	if repo != nil {
		guardrails = repo.Spec.Guardrails
	}
	return guardrails.EffectiveDenyPaths()
}

// BlastRadiusForActions returns the blast radius the hard diff gate enforces
// for the first git-mutating Playbook action (openPR or pushToPR).
func BlastRadiusForActions(actions []faberv1beta1.PlaybookAction) *faberv1beta1.BlastRadius {
	for i := range actions {
		switch actions[i].Kind {
		case faberv1beta1.ActionKindOpenPR, faberv1beta1.ActionKindPushToPR:
			return actions[i].BlastRadius
		}
	}
	return nil
}

// PathAllowed reports whether relPath matches at least one allow pattern.
// An empty pattern list allows every path, matching the diff gate.
func PathAllowed(patterns []string, relPath string) bool {
	return matchesAnyGlob(patterns, relPath)
}

// PathDenied reports whether relPath matches a forbidden pattern. Invalid
// patterns fail closed and are reported as denied, matching the diff gate.
func PathDenied(patterns []string, relPath string) bool {
	matched, _, err := checkDenyGlob(patterns, relPath)
	if err != nil {
		return true
	}
	return matched
}

// PathInScope reports whether a repository-relative path is permitted by the
// effective allow and deny patterns using the same matching as the diff gate.
// Callers that pre-filter proposed changes must use this helper so the scanner
// and the hard diff gate can never disagree about a path.
func PathInScope(allowPatterns, denyPatterns []string, relPath string) bool {
	clean := strings.TrimSpace(relPath)
	if clean == "" {
		return len(allowPatterns) == 0
	}
	if PathDenied(denyPatterns, clean) {
		return false
	}
	if len(allowPatterns) == 0 {
		return true
	}
	return PathAllowed(allowPatterns, clean)
}

// EvalRequest supplies all inputs needed for the operator-side hard diff gate.
type EvalRequest struct {
	PolicyName         string
	Repository         *faberv1beta1.Repository
	Automation         *faberv1beta1.Automation
	BlastRadius        *faberv1beta1.BlastRadius
	ProtectedWorkloads []faberv1beta1.ProtectedWorkloadSelector
	Diff               *sandbox.DiffResult
	Validation         *sandbox.ValidationResult
}

// Violation describes one policy gate failure without leaking secret values.
type Violation struct {
	Reason  observability.DenialReason `json:"reason"`
	Path    string                     `json:"path,omitempty"`
	Message string                     `json:"message"`
}

// EvalResult holds the outcome of evaluating all hard diff policy gates.
type EvalResult struct {
	Allowed      bool        `json:"allowed"`
	ChangedFiles int         `json:"changedFiles"`
	ChangedLines int         `json:"changedLines"`
	Violations   []Violation `json:"violations,omitempty"`
}

// Err returns a descriptive error summarizing all policy violations when denied.
func (r *EvalResult) Err() error {
	if r == nil || r.Allowed {
		return nil
	}
	parts := make([]string, 0, len(r.Violations))
	for _, v := range r.Violations {
		if v.Path != "" {
			parts = append(parts, fmt.Sprintf("[%s] %s: %s", v.Reason, v.Path, v.Message))
		} else {
			parts = append(parts, fmt.Sprintf("[%s] %s", v.Reason, v.Message))
		}
	}
	return fmt.Errorf("policy gate denied diff: %s", strings.Join(parts, ", "))
}

// Evaluator enforces hard operator-side diff safety gates before any GitHub write.
type Evaluator struct {
	Metrics *observability.Metrics
}

// NewEvaluator constructs an Evaluator with optional Prometheus denial metrics.
func NewEvaluator(metrics *observability.Metrics) *Evaluator {
	return &Evaluator{Metrics: metrics}
}

// Evaluate runs all hard diff gates (path allow/deny/traversal/symlink, diff size
// caps, secret scanning, protected GPU pod guard and validation exit-0 check) and
// records faber_policy_denials_total with exact DenialReason labels.
func (e *Evaluator) Evaluate(req EvalRequest) *EvalResult {
	res := &EvalResult{Allowed: true}
	if req.Diff == nil {
		return res
	}

	var guardrails faberv1beta1.RepositoryGuardrails
	if req.Repository != nil {
		guardrails = req.Repository.Spec.Guardrails
	}

	denyPatterns := EffectiveDenyPatterns(req.Repository)
	allowPatterns := EffectiveAllowPatterns(req.Repository, req.BlastRadius)

	// 1. Symlink rejection across the sandbox workspace.
	for _, sym := range req.Diff.Symlinks {
		res.addViolation(Violation{
			Reason:  observability.DenialReasonDeniedPath,
			Path:    sym,
			Message: "symlinks are forbidden in proposed diffs",
		})
	}

	// 2. Path safety, traversal, denyPaths and allowPaths checks.
	allChanges := make([]sandbox.FileChange, 0, len(req.Diff.Additions)+len(req.Diff.Deletions))
	allChanges = append(allChanges, req.Diff.Additions...)
	allChanges = append(allChanges, req.Diff.Deletions...)

	for _, ch := range allChanges {
		if ch.IsSymlink {
			res.addViolation(Violation{
				Reason:  observability.DenialReasonDeniedPath,
				Path:    ch.Path,
				Message: "symlink modifications are forbidden",
			})
			continue
		}
		clean, err := validateSafeRepoPath(ch.Path)
		if err != nil {
			res.addViolation(Violation{
				Reason:  observability.DenialReasonDeniedPath,
				Path:    ch.Path,
				Message: err.Error(),
			})
			continue
		}
		if matched, pat, globErr := checkDenyGlob(denyPatterns, clean); globErr != nil {
			res.addViolation(Violation{
				Reason:  observability.DenialReasonDeniedPath,
				Path:    clean,
				Message: fmt.Sprintf("invalid denyPaths pattern %q: %v (fail closed)", pat, globErr),
			})
			continue
		} else if matched {
			res.addViolation(Violation{
				Reason:  observability.DenialReasonDeniedPath,
				Path:    clean,
				Message: fmt.Sprintf("path matches forbidden pattern %q", pat),
			})
			continue
		}
		if len(allowPatterns) > 0 {
			if !PathAllowed(allowPatterns, clean) {
				res.addViolation(Violation{
					Reason:  observability.DenialReasonDeniedPath,
					Path:    clean,
					Message: "path is outside policy allowPaths",
				})
			}
		}
	}

	// 3. Diff size limits (tighter of repo and policy caps).
	changedFiles := req.Diff.ChangedFiles
	if changedFiles <= 0 {
		changedFiles = len(allChanges)
	}
	changedLines := req.Diff.ChangedLines
	if changedLines <= 0 && req.Diff.UnifiedDiff != "" {
		changedLines = countDiffChangedLines(req.Diff.UnifiedDiff)
	}
	res.ChangedFiles = changedFiles
	res.ChangedLines = changedLines

	maxFiles := resolveTighterLimit(int(guardrails.MaxChangedFiles), defaultMaxChangedFiles, blastRadiusLimit(req.BlastRadius, true))
	maxLines := resolveTighterLimit(int(guardrails.MaxChangedLines), defaultMaxChangedLines, blastRadiusLimit(req.BlastRadius, false))

	if changedFiles > maxFiles {
		res.addViolation(Violation{
			Reason:  observability.DenialReasonDiffTooLarge,
			Message: fmt.Sprintf("changed files %d exceeds cap %d", changedFiles, maxFiles),
		})
	}
	if changedLines > maxLines {
		res.addViolation(Violation{
			Reason:  observability.DenialReasonDiffTooLarge,
			Message: fmt.Sprintf("changed lines %d exceeds cap %d", changedLines, maxLines),
		})
	}

	// 4. Secret scanner (enabled by default).
	secretScanEnabled := guardrails.SecretScan == nil || *guardrails.SecretScan
	if secretScanEnabled {
		for _, v := range scanDiffForSecrets(req.Diff) {
			res.addViolation(v)
		}
	}

	// 5. Protected GPU/sensitive workload guard (forbid memory request/limit reductions or removals).
	protectedSelectors := make([]faberv1beta1.ProtectedWorkloadSelector, 0, len(guardrails.ProtectedWorkloads)+len(req.ProtectedWorkloads))
	protectedSelectors = append(protectedSelectors, guardrails.ProtectedWorkloads...)
	protectedSelectors = append(protectedSelectors, req.ProtectedWorkloads...)
	if len(protectedSelectors) > 0 {
		for _, v := range checkProtectedPods(allChanges, protectedSelectors) {
			res.addViolation(v)
		}
	}

	// 5b. Field-level blast-radius allowlist (deny any object or field outside blastRadius.fields).
	if req.BlastRadius != nil && len(req.BlastRadius.Fields) > 0 {
		for _, v := range checkAllowedFields(allChanges, req.BlastRadius.Fields) {
			res.addViolation(v)
		}
	}

	// 6. Offline sandbox validation exit-0 check (required by default).
	// When requireValidation is true, at least one validation command must have
	// executed and exited 0 so an empty command list cannot vacuously pass.
	requireValidation := true
	if guardrails.RequireValidation != nil {
		requireValidation = *guardrails.RequireValidation
	}
	if requireValidation {
		switch {
		case req.Validation == nil:
			res.addViolation(Violation{
				Reason:  observability.DenialReasonValidationFailed,
				Message: "sandbox validation result is required before opening a PR",
			})
		case len(req.Validation.Commands) == 0:
			res.addViolation(Violation{
				Reason:  observability.DenialReasonValidationFailed,
				Message: "at least one sandbox validation command must run when requireValidation is true",
			})
		case !req.Validation.Passed || hasNonZeroValidationExit(req.Validation):
			res.addViolation(Violation{
				Reason:  observability.DenialReasonValidationFailed,
				Message: "one or more sandbox validation commands exited non-zero",
			})
		}
	}

	if !res.Allowed && e != nil && e.Metrics != nil {
		policyLabel := req.PolicyName
		if policyLabel == "" && req.Automation != nil {
			policyLabel = req.Automation.Name
		}
		seenReasons := make(map[observability.DenialReason]struct{})
		for _, v := range res.Violations {
			if _, ok := seenReasons[v.Reason]; ok {
				continue
			}
			seenReasons[v.Reason] = struct{}{}
			e.Metrics.IncPolicyDenial(policyLabel, v.Reason)
		}
	}

	return res
}

func (r *EvalResult) addViolation(v Violation) {
	r.Allowed = false
	r.Violations = append(r.Violations, v)
}

func validateSafeRepoPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("path contains NUL byte")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", errors.New("path contains backslash")
	}
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("path is empty")
	}
	if strings.HasPrefix(raw, "/") {
		return "", errors.New("absolute path is forbidden")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", errors.New("path traversal or non-canonical path segment is forbidden")
		}
	}
	clean := path.Clean(raw)
	if clean != raw || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") {
		return "", errors.New("path escapes repository root")
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return "", errors.New("modifying .git metadata is forbidden")
	}
	return clean, nil
}

// checkDenyGlob matches relPath against denyPatterns and fails closed on any
// syntactically invalid glob pattern so a misconfigured deny rule never opens
// access to protected paths.
func checkDenyGlob(patterns []string, relPath string) (bool, string, error) {
	for _, rawPat := range patterns {
		pat := strings.TrimSpace(rawPat)
		if pat == "" {
			continue
		}
		ok, err := doublestar.Match(pat, relPath)
		if err != nil {
			return true, pat, err
		}
		if ok {
			return true, pat, nil
		}
		// Ensure directory-prefix patterns like "talos/**" also match an exact file named "talos".
		if strings.HasSuffix(pat, "/**") {
			base := strings.TrimSuffix(pat, "/**")
			if relPath == base || strings.HasPrefix(relPath, base+"/") {
				return true, pat, nil
			}
		}
	}
	return false, "", nil
}

func matchesAnyGlob(patterns []string, relPath string) bool {
	for _, rawPat := range patterns {
		pat := strings.TrimSpace(rawPat)
		if pat == "" {
			continue
		}
		if ok, err := doublestar.Match(pat, relPath); err == nil && ok {
			return true
		}
		// Ensure directory-prefix patterns like "talos/**" also match an exact file named "talos".
		if strings.HasSuffix(pat, "/**") {
			base := strings.TrimSuffix(pat, "/**")
			if relPath == base || strings.HasPrefix(relPath, base+"/") {
				return true
			}
		}
	}
	return false
}

func resolveTighterLimit(repoCap, fallback int, policyCap *int) int {
	limit := repoCap
	if limit <= 0 {
		limit = fallback
	}
	if policyCap != nil && *policyCap > 0 && *policyCap < limit {
		limit = *policyCap
	}
	return limit
}

func blastRadiusLimit(br *faberv1beta1.BlastRadius, files bool) *int {
	if br == nil {
		return nil
	}
	if files && br.MaxFiles > 0 {
		v := int(br.MaxFiles)
		return &v
	}
	if !files && br.MaxLines > 0 {
		v := int(br.MaxLines)
		return &v
	}
	return nil
}

func hasNonZeroValidationExit(val *sandbox.ValidationResult) bool {
	for _, cmd := range val.Commands {
		if cmd.ExitCode != 0 {
			return true
		}
	}
	return false
}

func countDiffChangedLines(diff string) int {
	n := 0
	for _, line := range strings.Split(diff, "\n") {
		if len(line) == 0 {
			continue
		}
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if line[0] == '+' || line[0] == '-' {
			n++
		}
	}
	return n
}
