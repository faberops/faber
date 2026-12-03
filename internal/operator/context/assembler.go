package context

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/store"
)

// DefaultHistoryLimit is the default number of target-scoped recent run records
// injected into layer 3 of the three-layer context model.
const DefaultHistoryLimit = 5

// MaxLearnedRulesBytes caps the learned rules file injected into Layer 1 so the
// cached prompt prefix stays compact.
const MaxLearnedRulesBytes = 2048

// RulesFetcherFunc reads a repository rules file (for example .faber/rules.md)
// from the repository default branch. Missing files return ("", nil).
type RulesFetcherFunc func(ctx context.Context, repo *faberv1beta1.Repository, rulesFile string) (string, error)

// NewForgeRulesFetcher returns a RulesFetcherFunc backed by forge.NewFromRepository
// and forge.ReadRepoFile. Repositories without forge credentials return ("", nil).
func NewForgeRulesFetcher(k8sReader client.Reader, httpClient *http.Client, metrics *observability.Metrics) RulesFetcherFunc {
	return func(ctx context.Context, repo *faberv1beta1.Repository, rulesFile string) (string, error) {
		if repo == nil || k8sReader == nil || !forge.HasCredentials(repo) {
			return "", nil
		}
		drv, err := forge.NewFromRepository(ctx, k8sReader, repo, httpClient, metrics, nil)
		if err != nil {
			return "", err
		}
		ef := repo.Spec.EffectiveForge()
		raw, found, err := forge.ReadRepoFile(ctx, drv, ef.DefaultBranch, rulesFile)
		if err != nil || !found {
			return "", err
		}
		return string(raw), nil
	}
}

// Assembler builds the three-layer prompt context:
// Layer 1: curated repository standards pinned into the cached prefix.
// Layer 2: optional inline manifest notes and git log snippets (Tier 1).
// Layer 3: deterministic target-scoped past run records from internal/store.
type Assembler struct {
	K8sReader       client.Reader
	Store           store.RunStore
	HistoryLimit    int
	LearningEnabled bool
	MemoryEnabled   bool
	MemoryService   *memory.Service
	RulesFetcher    RulesFetcherFunc
	Logger          *slog.Logger
}

// AssembleRequest specifies the CRs and optional Tier 1 snippets for context assembly.
type AssembleRequest struct {
	Repository       *faberv1beta1.Repository
	Automation       *faberv1beta1.Automation
	Playbook         *faberv1beta1.Playbook
	Run              *faberv1beta1.AutomationRun
	SystemPrompt     string
	RepoSnippets     []string
	RepoRulesContent string
}

// AssembledContext separates the stable cached prefix from dynamic per-run user input.
type AssembledContext struct {
	RepoStandards  string
	SystemPrompt   string
	UserMessage    string
	History        []store.RunHistoryRecord
	RecalledMemory []store.MemoryEntry
}

// Assemble loads curated repository standards into the cacheable prefix and
// injects compact recent run records for the run's dedupe key into the user prompt.
func (a *Assembler) Assemble(ctx context.Context, req AssembleRequest) (*AssembledContext, error) {
	if req.Automation == nil {
		return nil, errors.New("context: automation is required")
	}
	if req.Run == nil {
		return nil, errors.New("context: automation run is required")
	}

	standards, err := a.loadRepoStandards(ctx, req.Repository, req.RepoRulesContent)
	if err != nil {
		return nil, err
	}

	limit := a.HistoryLimit
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}

	var history []store.RunHistoryRecord
	if a.Store != nil && strings.TrimSpace(req.Run.Spec.DedupeKey) != "" {
		history, err = a.Store.ListRecentByDedupeKey(ctx, req.Automation.Name, req.Run.Spec.DedupeKey, limit)
		if err != nil {
			return nil, fmt.Errorf("context: load recent runs for %s/%s: %w", req.Automation.Name, req.Run.Spec.DedupeKey, err)
		}
	}

	prFeedback := extractPRFeedbackFromInput(req.Run)
	if prFeedback == nil && a.Store != nil && len(history) > 0 {
		prFeedback = a.loadPRFeedbackFromHistory(ctx, history)
	}

	sysPrompt := strings.TrimSpace(req.SystemPrompt)
	if sysPrompt == "" && req.Playbook != nil {
		var parts []string
		if sp := strings.TrimSpace(req.Playbook.Spec.SystemPrompt); sp != "" {
			parts = append(parts, sp)
		}
		if p := strings.TrimSpace(req.Playbook.Spec.Prompt); p != "" {
			parts = append(parts, p)
		}
		if req.Automation.Spec.Overrides != nil {
			if ap := strings.TrimSpace(req.Automation.Spec.Overrides.PromptAppend); ap != "" {
				parts = append(parts, ap)
			}
		}
		if paramBlock := formatAutomationParameters(req.Automation.Spec.Parameters); paramBlock != "" {
			parts = append(parts, paramBlock)
		}
		sysPrompt = strings.Join(parts, "\n\n")
	}

	var (
		memoryBrief    string
		recalledMemory []store.MemoryEntry
	)
	if a.MemoryEnabled && req.Automation.Spec.Memory && strings.TrimSpace(req.Automation.Namespace) != "" {
		memSvc := a.resolveMemoryService()
		if memSvc != nil {
			recallRes, recallErr := memSvc.RecallBrief(ctx, memory.RecallRequest{
				TenantNamespace: req.Automation.Namespace,
				AutomationName:  req.Automation.Name,
				Query:           buildMemoryRecallQuery(req),
			})
			if recallErr != nil {
				if a.Logger != nil {
					a.Logger.Warn("recall operational memory brief failed",
						slog.String("namespace", req.Automation.Namespace),
						slog.String("automation", req.Automation.Name),
						slog.Any("error", recallErr),
					)
				}
			} else if recallRes.Brief != "" {
				memoryBrief = recallRes.Brief
				recalledMemory = recallRes.Entries
			}
		}
	}

	userMsg := buildUserMessage(req, history, prFeedback, memoryBrief)
	return &AssembledContext{
		RepoStandards:  standards,
		SystemPrompt:   sysPrompt,
		UserMessage:    userMsg,
		History:        history,
		RecalledMemory: recalledMemory,
	}, nil
}

func (a *Assembler) resolveMemoryService() *memory.Service {
	if a.MemoryService != nil {
		return a.MemoryService
	}
	memStore, ok := a.Store.(store.MemoryStore)
	if !ok || memStore == nil {
		return nil
	}
	svc, err := memory.NewService(memory.ServiceConfig{
		Store:  memStore,
		Logger: a.Logger,
	})
	if err != nil {
		return nil
	}
	return svc
}

// reservedControllerParameterKeys lists Automation.spec.parameters keys
// consumed directly by the Faber controller rather than the playbook prompt.
var reservedControllerParameterKeys = map[string]struct{}{
	"aitlMergeMode":          {},
	"approvalTimeout":        {},
	"circuitOpenCooldown":    {},
	"impersonateActor":       {},
	"maxConsecutiveFailures": {},
	"maxRiskScoreForApprove": {},
	"respondToPRFeedback":    {},
	"verificationWindow":     {},
}

func formatAutomationParameters(params map[string]string) string {
	if len(params) == 0 {
		return ""
	}
	keys := make([]string, 0, len(params))
	for k, v := range params {
		tk := strings.TrimSpace(k)
		tv := strings.TrimSpace(v)
		if tk == "" || tv == "" {
			continue
		}
		if _, reserved := reservedControllerParameterKeys[tk]; reserved {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("## Automation Parameters\n")
	b.WriteString("Use these operator-configured parameter defaults when executing this playbook:")
	for _, k := range keys {
		fmt.Fprintf(&b, "\n- %s: %s", strings.TrimSpace(k), strings.TrimSpace(params[k]))
	}
	return b.String()
}

func buildMemoryRecallQuery(req AssembleRequest) string {
	var parts []string
	if req.Automation != nil && strings.TrimSpace(req.Automation.Name) != "" {
		parts = append(parts, strings.TrimSpace(req.Automation.Name))
	}
	if req.Run != nil && strings.TrimSpace(req.Run.Spec.DedupeKey) != "" {
		parts = append(parts, strings.TrimSpace(req.Run.Spec.DedupeKey))
	}
	if req.Repository != nil && strings.TrimSpace(req.Repository.Name) != "" {
		parts = append(parts, strings.TrimSpace(req.Repository.Name))
	}
	if req.Run != nil && req.Run.Spec.Input != nil && len(req.Run.Spec.Input.Raw) > 0 {
		raw := strings.TrimSpace(string(req.Run.Spec.Input.Raw))
		if len(raw) > 256 {
			raw = raw[:256]
		}
		parts = append(parts, raw)
	}
	return strings.Join(parts, " ")
}

func (a *Assembler) loadRepoStandards(ctx context.Context, repo *faberv1beta1.Repository, providedRules string) (string, error) {
	if repo == nil {
		return "", nil
	}

	var parts []string
	if repo.Spec.Context != nil {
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
	}

	learnedRules := strings.TrimSpace(providedRules)
	if learnedRules == "" && a.LearningEnabled && repo.Spec.EffectiveLearning().Enabled && a.RulesFetcher != nil {
		eff := repo.Spec.EffectiveLearning()
		fetched, fetchErr := a.RulesFetcher(ctx, repo, eff.RulesFile)
		if fetchErr != nil {
			logger := a.Logger
			if logger == nil {
				logger = slog.Default()
			}
			logger.Warn("auto-load learned repository rules failed",
				slog.String("repository", repo.Namespace+"/"+repo.Name),
				slog.String("rules_file", eff.RulesFile),
				slog.Any("error", fetchErr),
			)
		} else {
			learnedRules = strings.TrimSpace(fetched)
		}
	}
	if learnedRules != "" {
		if bounded := boundLearnedRules(learnedRules, MaxLearnedRulesBytes); bounded != "" {
			parts = append(parts, bounded)
		}
	}

	return strings.Join(parts, "\n\n"), nil
}

func boundLearnedRules(raw string, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || maxBytes <= 0 {
		return ""
	}
	if len(trimmed) <= maxBytes {
		return trimmed
	}
	// Truncate cleanly on a line boundary when possible while staying UTF-8 valid.
	cut := maxBytes
	for cut > 0 && (trimmed[cut]&0xc0) == 0x80 {
		cut--
	}
	candidate := trimmed[:cut]
	if nl := strings.LastIndexByte(candidate, '\n'); nl > 0 {
		candidate = candidate[:nl]
	}
	return strings.TrimSpace(candidate)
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

func extractPRFeedbackFromInput(run *faberv1beta1.AutomationRun) *prFeedbackContext {
	if run == nil || run.Spec.Input == nil || len(run.Spec.Input.Raw) == 0 {
		return nil
	}
	var parsed prFeedbackContext
	if err := json.Unmarshal(run.Spec.Input.Raw, &parsed); err != nil {
		return nil
	}
	if len(parsed.ReviewFeedback) == 0 && !strings.EqualFold(strings.TrimSpace(run.Spec.TriggerSource), faberv1beta1.TriggerSourcePRFeedback) {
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
		if rec.PRState != string(faberv1beta1.PullRequestStateOpen) || rec.RunID == "" {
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

func buildUserMessage(req AssembleRequest, history []store.RunHistoryRecord, prFeedback *prFeedbackContext, memoryBrief string) string {
	var b strings.Builder
	b.WriteString("## Run Metadata\n")
	fmt.Fprintf(&b, "- Automation: %s\n", req.Automation.Name)
	if req.Repository != nil {
		ef := req.Repository.Spec.EffectiveForge()
		fmt.Fprintf(&b, "- Repository: %s/%s (branch %s)\n",
			ef.Owner,
			ef.Repo,
			defaultBranch(ef.DefaultBranch),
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

	if corr := extractCorrelationContext(req.Run); corr != nil {
		writeCorrelationSection(&b, corr)
	}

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

	if strings.TrimSpace(memoryBrief) != "" {
		b.WriteString("\n## Operational Memory\n")
		b.WriteString(strings.TrimSpace(memoryBrief))
		b.WriteString("\n")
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

type correlationPromptContext struct {
	GroupID           string   `json:"groupId"`
	GroupBy           string   `json:"groupBy"`
	AbsorbedCount     int      `json:"absorbedCount"`
	AffectedWorkloads []string `json:"affectedWorkloads"`
	Summary           string   `json:"summary"`
}

func extractCorrelationContext(run *faberv1beta1.AutomationRun) *correlationPromptContext {
	if run == nil || run.Spec.Input == nil || len(run.Spec.Input.Raw) == 0 {
		return nil
	}
	var wrapper struct {
		Correlation *correlationPromptContext `json:"correlation"`
	}
	if err := json.Unmarshal(run.Spec.Input.Raw, &wrapper); err != nil || wrapper.Correlation == nil {
		return nil
	}
	c := wrapper.Correlation
	if c.GroupID == "" && c.AbsorbedCount == 0 && len(c.AffectedWorkloads) == 0 && c.Summary == "" {
		return nil
	}
	return c
}

func writeCorrelationSection(b *strings.Builder, corr *correlationPromptContext) {
	b.WriteString("\n## Correlated Incident Context\n")
	b.WriteString("Multiple related trigger events were correlated into this single incident. Investigate the shared upstream root cause across all affected workloads rather than restarting or patching individual victim workloads.\n")
	if corr.GroupID != "" {
		fmt.Fprintf(b, "- GroupID: %s\n", corr.GroupID)
	}
	if corr.GroupBy != "" {
		fmt.Fprintf(b, "- GroupBy: %s\n", corr.GroupBy)
	}
	fmt.Fprintf(b, "- AbsorbedEvents: %d\n", corr.AbsorbedCount)
	if len(corr.AffectedWorkloads) > 0 {
		fmt.Fprintf(b, "- AffectedWorkloads: %s\n", strings.Join(corr.AffectedWorkloads, ", "))
	}
	if corr.Summary != "" {
		fmt.Fprintf(b, "- Summary: %s\n", corr.Summary)
	}
}
