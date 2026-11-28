package context

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/store"
)

// DefaultHistoryLimit is the default number of target-scoped recent run records
// injected into layer 3 of the three-layer context model.
const DefaultHistoryLimit = 5

// Assembler builds the three-layer prompt context:
// Layer 1: curated repository standards pinned into the cached prefix.
// Layer 2: optional inline manifest notes and git log snippets (Tier 1).
// Layer 3: deterministic target-scoped past run records from internal/store.
type Assembler struct {
	K8sReader    client.Reader
	Store        store.RunStore
	HistoryLimit int
}

// AssembleRequest specifies the CRs and optional Tier 1 snippets for context assembly.
type AssembleRequest struct {
	Repository   *faberv1alpha1.GitOpsRepository
	Policy       *faberv1alpha1.MaintenancePolicy
	Run          *faberv1alpha1.RemediationRun
	RepoSnippets []string
}

// AssembledContext separates the stable cached prefix from dynamic per-run user input.
type AssembledContext struct {
	RepoStandards string
	SystemPrompt  string
	UserMessage   string
	History       []store.RunHistoryRecord
}

// Assemble loads curated repository standards into the cacheable prefix and
// injects compact recent run records for the run's dedupe key into the user prompt.
func (a *Assembler) Assemble(ctx context.Context, req AssembleRequest) (*AssembledContext, error) {
	if req.Policy == nil {
		return nil, errors.New("context: maintenance policy is required")
	}
	if req.Run == nil {
		return nil, errors.New("context: remediation run is required")
	}

	standards, err := a.loadRepoStandards(ctx, req.Repository)
	if err != nil {
		return nil, err
	}

	limit := a.HistoryLimit
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}

	var history []store.RunHistoryRecord
	if a.Store != nil && strings.TrimSpace(req.Run.Spec.DedupeKey) != "" {
		history, err = a.Store.ListRecentByDedupeKey(ctx, req.Policy.Name, req.Run.Spec.DedupeKey, limit)
		if err != nil {
			return nil, fmt.Errorf("context: load recent runs for %s/%s: %w", req.Policy.Name, req.Run.Spec.DedupeKey, err)
		}
	}

	prFeedback := extractPRFeedbackFromInput(req.Run)
	if prFeedback == nil && a.Store != nil && len(history) > 0 {
		prFeedback = a.loadPRFeedbackFromHistory(ctx, history)
	}

	userMsg := buildUserMessage(req, history, prFeedback)
	return &AssembledContext{
		RepoStandards: standards,
		SystemPrompt:  strings.TrimSpace(req.Policy.Spec.SystemPrompt),
		UserMessage:   userMsg,
		History:       history,
	}, nil
}

func (a *Assembler) loadRepoStandards(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (string, error) {
	if repo == nil || repo.Spec.Context == nil {
		return "", nil
	}

	var parts []string
	if inline := strings.TrimSpace(repo.Spec.Context.Inline); inline != "" {
		parts = append(parts, inline)
	}

	if cmRef := repo.Spec.Context.ConfigMapRef; cmRef != nil {
		if a.K8sReader == nil {
			return "", errors.New("context: kubernetes reader is required to load repo context ConfigMap")
		}
		var cm corev1.ConfigMap
		key := types.NamespacedName{Namespace: repo.Namespace, Name: cmRef.Name}
		if err := a.K8sReader.Get(ctx, key, &cm); err != nil {
			return "", fmt.Errorf("context: load repo context ConfigMap %s/%s: %w", repo.Namespace, cmRef.Name, err)
		}
		val, ok := cm.Data[cmRef.Key]
		if !ok {
			return "", fmt.Errorf("context: key %q not found in ConfigMap %s/%s", cmRef.Key, repo.Namespace, cmRef.Name)
		}
		if trimmed := strings.TrimSpace(val); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}

	return strings.Join(parts, "\n\n"), nil
}

type prFeedbackItem struct {
	ReviewID      int64     `json:"reviewId"`
	CommentID     int64     `json:"commentId,omitempty"`
	Author        string    `json:"author,omitempty"`
	State         string    `json:"state,omitempty"`
	Path          string    `json:"path,omitempty"`
	Line          int       `json:"line,omitempty"`
	Body          string    `json:"body"`
	SubmittedAt   time.Time `json:"submittedAt,omitempty"`
	HeadCommitSHA string    `json:"headCommitSha,omitempty"`
}

type prFeedbackContext struct {
	PRNumber       int              `json:"prNumber"`
	PRURL          string           `json:"prUrl,omitempty"`
	Branch         string           `json:"branch,omitempty"`
	HeadCommitSHA  string           `json:"headCommitSha,omitempty"`
	ReviewFeedback []prFeedbackItem `json:"reviewFeedback"`
}

func extractPRFeedbackFromInput(run *faberv1alpha1.RemediationRun) *prFeedbackContext {
	if run == nil || run.Spec.Input == nil || len(run.Spec.Input.Raw) == 0 {
		return nil
	}
	var parsed prFeedbackContext
	if err := json.Unmarshal(run.Spec.Input.Raw, &parsed); err != nil {
		return nil
	}
	if len(parsed.ReviewFeedback) == 0 && !strings.EqualFold(strings.TrimSpace(run.Spec.TriggerSource), faberv1alpha1.TriggerSourcePRFeedback) {
		return nil
	}
	if len(parsed.ReviewFeedback) == 0 && parsed.PRNumber <= 0 && strings.TrimSpace(parsed.Branch) == "" {
		return nil
	}
	return &parsed
}

func (a *Assembler) loadPRFeedbackFromHistory(ctx context.Context, history []store.RunHistoryRecord) *prFeedbackContext {
	stepStore, ok := a.Store.(store.StepStore)
	if !ok {
		return nil
	}
	for _, rec := range history {
		if rec.PRState != string(faberv1alpha1.PullRequestStateOpen) || rec.RunID == "" {
			continue
		}
		steps, err := stepStore.ListSteps(ctx, rec.RunID)
		if err != nil {
			continue
		}
		for i := len(steps) - 1; i >= 0; i-- {
			stp := steps[i]
			if stp.Kind != store.StepKindPRFeedback || strings.TrimSpace(stp.PayloadJSON) == "" {
				continue
			}
			var parsed prFeedbackContext
			if err := json.Unmarshal([]byte(stp.PayloadJSON), &parsed); err != nil {
				continue
			}
			if len(parsed.ReviewFeedback) > 0 {
				if parsed.PRNumber <= 0 {
					parsed.PRNumber = rec.PRNumber
				}
				return &parsed
			}
		}
	}
	return nil
}

func buildUserMessage(req AssembleRequest, history []store.RunHistoryRecord, prFeedback *prFeedbackContext) string {
	var b strings.Builder
	b.WriteString("## Run Metadata\n")
	fmt.Fprintf(&b, "- Policy: %s\n", req.Policy.Name)
	if req.Repository != nil {
		fmt.Fprintf(&b, "- Repository: %s/%s (branch %s)\n",
			req.Repository.Spec.GitHub.Owner,
			req.Repository.Spec.GitHub.Repo,
			defaultBranch(req.Repository.Spec.GitHub.DefaultBranch),
		)
	}
	fmt.Fprintf(&b, "- TriggerSource: %s\n", req.Run.Spec.TriggerSource)
	if req.Run.Spec.DedupeKey != "" {
		fmt.Fprintf(&b, "- DedupeKey: %s\n", req.Run.Spec.DedupeKey)
	}
	fmt.Fprintf(&b, "- DryRun: %t\n", req.Run.Spec.DryRun)

	b.WriteString("\n## Structured Input\n")
	if req.Run.Spec.Input != nil && len(req.Run.Spec.Input.Raw) > 0 {
		var pretty json.RawMessage
		if json.Valid(req.Run.Spec.Input.Raw) {
			pretty = req.Run.Spec.Input.Raw
			b.Write(pretty)
		} else {
			b.Write(req.Run.Spec.Input.Raw)
		}
	} else {
		b.WriteString("{}")
	}
	b.WriteString("\n")

	if prFeedback != nil {
		writePRFeedbackSection(&b, prFeedback)
	}

	if len(req.RepoSnippets) > 0 {
		b.WriteString("\n## Repository Context Snippets\n")
		for _, snippet := range req.RepoSnippets {
			trimmed := strings.TrimSpace(snippet)
			if trimmed != "" {
				b.WriteString(trimmed)
				b.WriteString("\n\n")
			}
		}
	}

	if len(history) > 0 {
		b.WriteString("\n## Recent Run History for This Target\n")
		b.WriteString("Review these past runs carefully and do not repeat approaches from closed or rejected pull requests.\n")
		for _, rec := range history {
			fmt.Fprintf(&b, "- [%s] run=%s phase=%s", rec.FinishedAt.UTC().Format(time.RFC3339), rec.RunID, rec.Phase)
			if rec.TargetPath != "" {
				fmt.Fprintf(&b, " path=%s", rec.TargetPath)
			}
			if rec.PRNumber > 0 {
				fmt.Fprintf(&b, " pr=#%d(%s)", rec.PRNumber, rec.PRState)
			} else if rec.PRState != "" {
				fmt.Fprintf(&b, " prState=%s", rec.PRState)
			}
			if rec.RootCause != "" {
				fmt.Fprintf(&b, " rootCause=%q", rec.RootCause)
			}
			if rec.Lesson != "" {
				fmt.Fprintf(&b, " lesson=%q", rec.Lesson)
			}
			if rec.SuggestedRule != "" {
				fmt.Fprintf(&b, " suggestedRule=%q", rec.SuggestedRule)
			}
			b.WriteString("\n")
		}
	}

	return b.String()
}

func writePRFeedbackSection(b *strings.Builder, fb *prFeedbackContext) {
	b.WriteString("\n## Pull Request Review Feedback\n")
	var metaParts []string
	if fb.PRNumber > 0 {
		metaParts = append(metaParts, fmt.Sprintf("PR #%d", fb.PRNumber))
	}
	if branch := strings.TrimSpace(fb.Branch); branch != "" {
		metaParts = append(metaParts, fmt.Sprintf("branch %s", branch))
	}
	if sha := strings.TrimSpace(fb.HeadCommitSHA); sha != "" {
		metaParts = append(metaParts, fmt.Sprintf("commit %s", sha))
	}
	if len(metaParts) > 0 {
		fmt.Fprintf(b, "Address each review finding on the existing pull request (%s) without regressing prior validated changes.\n", strings.Join(metaParts, ", "))
	} else {
		b.WriteString("Address each review finding on the existing pull request branch without regressing prior validated changes.\n")
	}

	for _, item := range fb.ReviewFeedback {
		state := strings.ToUpper(strings.TrimSpace(item.State))
		if state == "" {
			state = "COMMENTED"
		}
		fmt.Fprintf(b, "- [%s]", state)
		if item.ReviewID > 0 {
			fmt.Fprintf(b, " review=%d", item.ReviewID)
		}
		if author := strings.TrimSpace(item.Author); author != "" {
			fmt.Fprintf(b, " by %s", author)
		}
		if path := strings.TrimSpace(item.Path); path != "" {
			if item.Line > 0 {
				fmt.Fprintf(b, " at %s:%d", path, item.Line)
			} else {
				fmt.Fprintf(b, " at %s", path)
			}
		}
		if !item.SubmittedAt.IsZero() {
			fmt.Fprintf(b, " (%s)", item.SubmittedAt.UTC().Format(time.RFC3339))
		}
		body := collapseFeedbackWhitespace(item.Body)
		if body != "" {
			fmt.Fprintf(b, ": %s", body)
		}
		b.WriteString("\n")
	}
}

func collapseFeedbackWhitespace(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		if s := strings.TrimSpace(line); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	return strings.Join(cleaned, " | ")
}

func defaultBranch(branch string) string {
	if strings.TrimSpace(branch) == "" {
		return "main"
	}
	return branch
}
