package policy

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/sandbox"
	"github.com/janpuc/faber/internal/observability"
)

const (
	defaultMaxChangedFiles = 20
	defaultMaxChangedLines = 500
)

// EvalRequest supplies all inputs needed for the operator-side hard diff gate.
type EvalRequest struct {
	PolicyName string
	Repository *faberv1alpha1.GitOpsRepository
	Policy     *faberv1alpha1.MaintenancePolicy
	Diff       *sandbox.DiffResult
	Validation *sandbox.ValidationResult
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

	var (
		guardrails faberv1alpha1.RepoGuardrails
		diffPolicy *faberv1alpha1.DiffPolicyConfig
	)
	if req.Repository != nil {
		guardrails = req.Repository.Spec.Guardrails
	}
	if req.Policy != nil {
		diffPolicy = req.Policy.Spec.DiffPolicy
	}

	denyPatterns := buildDenyPatterns(guardrails, diffPolicy)
	var allowPatterns []string
	if diffPolicy != nil {
		allowPatterns = diffPolicy.AllowPaths
	}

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
			if matched, _ := matchesAnyGlob(allowPatterns, clean); !matched {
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

	maxFiles := resolveTighterLimit(int(guardrails.MaxChangedFiles), defaultMaxChangedFiles, ptrInt(diffPolicy, true))
	maxLines := resolveTighterLimit(int(guardrails.MaxChangedLines), defaultMaxChangedLines, ptrInt(diffPolicy, false))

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

	// 5. Protected GPU pod guard (forbid memory request/limit reductions or removals).
	if len(guardrails.ProtectedPodSelectors) > 0 {
		for _, v := range checkProtectedPods(allChanges, guardrails.ProtectedPodSelectors) {
			res.addViolation(v)
		}
	}

	// 6. Offline sandbox validation exit-0 check (required by default).
	// When requireValidation is true, at least one validation command must have
	// executed and exited 0 so an empty command list cannot vacuously pass.
	requireValidation := true
	if diffPolicy != nil && diffPolicy.RequireValidation != nil {
		requireValidation = *diffPolicy.RequireValidation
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
		if policyLabel == "" && req.Policy != nil {
			policyLabel = req.Policy.Name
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

func buildDenyPatterns(guardrails faberv1alpha1.RepoGuardrails, diffPolicy *faberv1alpha1.DiffPolicyConfig) []string {
	out := guardrails.EffectiveDenyPaths()
	if diffPolicy != nil {
		for _, p := range diffPolicy.DenyPaths {
			trimmed := strings.TrimSpace(p)
			if trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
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

func matchesAnyGlob(patterns []string, relPath string) (bool, string) {
	for _, rawPat := range patterns {
		pat := strings.TrimSpace(rawPat)
		if pat == "" {
			continue
		}
		if ok, err := doublestar.Match(pat, relPath); err == nil && ok {
			return true, pat
		}
		// Ensure directory-prefix patterns like "talos/**" also match an exact file named "talos".
		if strings.HasSuffix(pat, "/**") {
			base := strings.TrimSuffix(pat, "/**")
			if relPath == base || strings.HasPrefix(relPath, base+"/") {
				return true, pat
			}
		}
	}
	return false, ""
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

func ptrInt(dp *faberv1alpha1.DiffPolicyConfig, files bool) *int {
	if dp == nil {
		return nil
	}
	if files && dp.MaxChangedFiles != nil {
		v := int(*dp.MaxChangedFiles)
		return &v
	}
	if !files && dp.MaxChangedLines != nil {
		v := int(*dp.MaxChangedLines)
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
