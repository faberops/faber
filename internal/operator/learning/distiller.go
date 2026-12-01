package learning

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultSweepInterval is the default periodic interval for LearningSweeper.
	DefaultSweepInterval = 15 * time.Minute

	// LearningBranchPrefix ensures learning PRs always target agent/learning/rules-update.
	LearningBranchPrefix = "agent/"
	// LearningPolicyName is the synthetic policy segment for automated learning PR branches.
	LearningPolicyName = "learning"
	// LearningDedupeKey is the fixed dedupe segment for automated learning PR branches.
	LearningDedupeKey = "rules-update"

	maxSignalBatchSize  = 500
	maxRuleTextLength   = 280
	defaultRulesHeading = "# Faber Learned Rules"
	defaultRulesNotice  = "<!-- Managed by Faber active learning. Edit freely, Faber deduplicates against existing bullets. -->"
)

// ErrRepositoryNotFound is returned when the requested GitOpsRepository does not exist.
var ErrRepositoryNotFound = errors.New("learning: repository not found")

// ProposeRequest configures a single active learning proposal pass for one repository.
type ProposeRequest struct {
	RepoNamespace string
	RepoName      string
	Force         bool
}

// ProposeResult summarizes the outcome of a ProposeForRepository call.
type ProposeResult struct {
	Status   string                  `json:"status"`
	Reason   string                  `json:"reason,omitempty"`
	Proposal *store.LearningProposal `json:"proposal,omitempty"`
}

// ServiceConfig configures the active learning Distiller Service.
type ServiceConfig struct {
	Store           store.LearningStore
	K8sReader       client.Reader
	ForgeFactory    forge.Factory
	HTTPClient      *http.Client
	Metrics         *observability.Metrics
	Attribution     *forge.Attribution
	LearningEnabled bool
	Logger          *slog.Logger
	Now             func() time.Time
}

// Service distills unconsumed LearningSignals into deduplicated markdown rules
// and opens or updates the repository's single agent/learning/rules-update PR.
type Service struct {
	store           store.LearningStore
	k8sReader       client.Reader
	forgeFactory    forge.Factory
	httpClient      *http.Client
	metrics         *observability.Metrics
	attribution     *forge.Attribution
	learningEnabled bool
	logger          *slog.Logger
	now             func() time.Time
}

// NewService constructs an active learning Service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("learning: store is required")
	}
	if cfg.K8sReader == nil {
		return nil, errors.New("learning: k8s reader is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:           cfg.Store,
		k8sReader:       cfg.K8sReader,
		forgeFactory:    cfg.ForgeFactory,
		httpClient:      cfg.HTTPClient,
		metrics:         cfg.Metrics,
		attribution:     cfg.Attribution,
		learningEnabled: cfg.LearningEnabled,
		logger:          logger,
		now:             nowFn,
	}, nil
}

// Enabled reports whether active learning is globally enabled on this service.
func (s *Service) Enabled() bool {
	return s != nil && s.learningEnabled
}

// ProposeForRepository inspects unconsumed learning signals for one GitOpsRepository,
// enforces learning enablement, minSignals, cooldown and deduplication against the
// repository's rulesFile, opens or updates branch agent/learning/rules-update, and
// persists the resulting LearningProposal and consumed signal markers.
func (s *Service) ProposeForRepository(ctx context.Context, req ProposeRequest) (*ProposeResult, error) {
	repoNS := strings.TrimSpace(req.RepoNamespace)
	repoName := strings.TrimSpace(req.RepoName)
	if repoNS == "" || repoName == "" {
		return nil, errors.New("learning: repository namespace and name are required")
	}

	if !s.learningEnabled {
		return &ProposeResult{
			Status: "noop",
			Reason: "active learning is disabled globally",
		}, nil
	}

	var repo faberv1alpha1.GitOpsRepository
	if err := s.k8sReader.Get(ctx, types.NamespacedName{Namespace: repoNS, Name: repoName}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s/%s", ErrRepositoryNotFound, repoNS, repoName)
		}
		return nil, fmt.Errorf("learning: load GitOpsRepository %s/%s: %w", repoNS, repoName, err)
	}

	if err := faberv1alpha1.ValidateLearningConfig(repo.Spec.Learning); err != nil {
		return nil, fmt.Errorf("learning: invalid repository learning config: %w", err)
	}
	eff := repo.Spec.EffectiveLearning()
	if !eff.Enabled {
		return &ProposeResult{
			Status: "noop",
			Reason: "active learning is disabled for repository",
		}, nil
	}

	now := s.now().UTC()
	if !req.Force && eff.Cooldown > 0 {
		lastAt, err := s.store.LastLearningProposalTime(ctx, repo.Namespace, repo.Name)
		if err != nil {
			return nil, fmt.Errorf("learning: check last proposal time: %w", err)
		}
		if lastAt != nil && now.Sub(lastAt.UTC()) < eff.Cooldown {
			until := lastAt.UTC().Add(eff.Cooldown).Format(time.RFC3339)
			return &ProposeResult{
				Status: "noop",
				Reason: fmt.Sprintf("repository learning cooldown active until %s", until),
			}, nil
		}
	}

	unconsumed, err := s.store.ListLearningSignals(ctx, store.LearningSignalFilter{
		RepoNamespace:  repo.Namespace,
		RepoName:       repo.Name,
		UnconsumedOnly: true,
		Limit:          maxSignalBatchSize,
	})
	if err != nil {
		return nil, fmt.Errorf("learning: list unconsumed signals: %w", err)
	}

	// Count qualifying signals with non-empty rule candidates.
	candidates := make([]store.LearningSignal, 0, len(unconsumed))
	for _, sig := range unconsumed {
		if cleanRuleCandidate(sig.RuleCandidate) != "" {
			candidates = append(candidates, sig)
		}
	}

	if len(candidates) == 0 {
		return &ProposeResult{
			Status: "noop",
			Reason: "no unconsumed signals with rule candidates",
		}, nil
	}
	if !req.Force && len(unconsumed) < int(eff.MinSignals) {
		return &ProposeResult{
			Status: "noop",
			Reason: fmt.Sprintf("waiting for at least %d unconsumed signals (have %d)", eff.MinSignals, len(unconsumed)),
		}, nil
	}

	drv, err := s.buildForge(ctx, &repo)
	if err != nil {
		return nil, fmt.Errorf("learning: build forge driver for %s/%s: %w", repo.Namespace, repo.Name, err)
	}

	ef := repo.Spec.EffectiveForge()
	existingRaw, _, err := forge.ReadRepoFile(ctx, drv, ef.DefaultBranch, eff.RulesFile)
	if err != nil {
		return nil, fmt.Errorf("learning: read %q from %s/%s: %w", eff.RulesFile, ef.Owner, ef.Repo, err)
	}

	distilled := DistillRules(string(existingRaw), candidates, int(eff.MaxRules))
	if distilled.AddedCount == 0 {
		reason := "all unconsumed signals duplicate existing rules"
		if distilled.CappedByMaxRules {
			reason = fmt.Sprintf("rules file already at maxRules limit (%d)", eff.MaxRules)
		}
		return &ProposeResult{
			Status: "noop",
			Reason: reason,
		}, nil
	}

	proposalID := uuid.NewString()
	prSummary := buildLearningPRSummary(eff.RulesFile, distilled)
	prTitle := fmt.Sprintf("chore(learning): add %d learned rule(s) to %s", distilled.AddedCount, eff.RulesFile)

	prRes, err := drv.SyncPullRequest(ctx, forge.SyncPRRequest{
		Owner:         ef.Owner,
		Repo:          ef.Repo,
		DefaultBranch: ef.DefaultBranch,
		BranchPrefix:  LearningBranchPrefix,
		PolicyName:    LearningPolicyName,
		DedupeKey:     LearningDedupeKey,
		RunID:         proposalID,
		Draft:         eff.Draft,
		Labels:        eff.PRLabels,
		Title:         prTitle,
		Summary:       prSummary,
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{
					Path:    eff.RulesFile,
					Content: []byte(distilled.Markdown),
				},
			},
			ChangedFiles: 1,
			ChangedLines: distilled.AddedCount,
		},
		Attribution: resolveAttribution(s.attribution, &repo),
	})
	if err != nil {
		return nil, fmt.Errorf("learning: open rules pull request for %s/%s: %w", ef.Owner, ef.Repo, err)
	}

	var prNumber int
	var prURL string
	if prRes != nil && prRes.Status != nil {
		prNumber = int(prRes.Status.Number)
		prURL = strings.TrimSpace(prRes.Status.URL)
	}

	prop := &store.LearningProposal{
		ID:            proposalID,
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		RulesFile:     eff.RulesFile,
		RulesMarkdown: distilled.Markdown,
		SignalIDs:     distilled.ConsumedSignalIDs,
		PRNumber:      prNumber,
		PRURL:         prURL,
		Status:        store.LearningProposalStatusPROpened,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.store.CreateLearningProposal(ctx, prop); err != nil {
		return nil, fmt.Errorf("learning: persist proposal: %w", err)
	}
	if err := s.store.MarkSignalsConsumed(ctx, distilled.ConsumedSignalIDs, prop.ID); err != nil {
		return nil, fmt.Errorf("learning: mark signals consumed: %w", err)
	}
	if s.metrics != nil {
		s.metrics.IncLearningProposal(store.LearningProposalStatusPROpened)
	}

	s.logger.Info("opened active learning rules pull request",
		slog.String("repository", repo.Namespace+"/"+repo.Name),
		slog.String("rules_file", eff.RulesFile),
		slog.String("proposal_id", prop.ID),
		slog.Int("added_rules", distilled.AddedCount),
		slog.Int("consumed_signals", len(distilled.ConsumedSignalIDs)),
		slog.Int("pr_number", prNumber),
		slog.String("pr_url", prURL),
	)

	return &ProposeResult{
		Status:   store.LearningProposalStatusPROpened,
		Proposal: prop,
	}, nil
}

func (s *Service) buildForge(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (forge.Forge, error) {
	if s.forgeFactory != nil {
		return s.forgeFactory(ctx, repo)
	}
	return forge.NewFromRepository(ctx, s.k8sReader, repo, s.httpClient, s.metrics, s.now)
}

// DistillResult holds the output of DistillRules.
type DistillResult struct {
	Markdown          string
	AddedCount        int
	AddedBullets      []string
	ConsumedSignalIDs []string
	CappedByMaxRules  bool
}

// DistillRules merges unconsumed LearningSignals into existing markdown rules,
// deduplicating against existing bullets and within the batch, capping total
// bullet rules at maxRules, and citing provenance for every added rule.
func DistillRules(existing string, signals []store.LearningSignal, maxRules int) DistillResult {
	if maxRules <= 0 {
		maxRules = int(faberv1alpha1.DefaultLearningMaxRules)
	}

	ordered := make([]store.LearningSignal, len(signals))
	copy(ordered, signals)
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
		}
		return ordered[i].ID < ordered[j].ID
	})

	existingCount, seen := parseExistingRules(existing)

	var (
		addedBullets []string
		consumedIDs  []string
		capped       bool
	)

	for _, sig := range ordered {
		ruleText := cleanRuleCandidate(sig.RuleCandidate)
		if ruleText == "" {
			continue
		}
		normKey := normalizeRuleKey(ruleText)
		if normKey == "" {
			continue
		}
		if _, dup := seen[normKey]; dup {
			if sig.ID != "" {
				consumedIDs = append(consumedIDs, sig.ID)
			}
			continue
		}
		if existingCount+len(addedBullets) >= maxRules {
			capped = true
			break
		}
		seen[normKey] = struct{}{}
		bullet := formatRuleBullet(ruleText, sig)
		addedBullets = append(addedBullets, bullet)
		if sig.ID != "" {
			consumedIDs = append(consumedIDs, sig.ID)
		}
	}

	if len(addedBullets) == 0 {
		return DistillResult{
			Markdown:         existing,
			CappedByMaxRules: capped && existingCount >= maxRules,
		}
	}

	var b strings.Builder
	trimmedExisting := strings.TrimRight(existing, "\r\n")
	if strings.TrimSpace(trimmedExisting) == "" {
		b.WriteString(defaultRulesHeading)
		b.WriteString("\n\n")
		b.WriteString(defaultRulesNotice)
		b.WriteString("\n\n")
	} else {
		b.WriteString(trimmedExisting)
		b.WriteString("\n")
		if !strings.HasSuffix(trimmedExisting, "\n") && !isBulletLine(lastNonEmptyLine(trimmedExisting)) {
			b.WriteString("\n")
		}
	}
	for _, bullet := range addedBullets {
		b.WriteString(bullet)
		b.WriteString("\n")
	}

	return DistillResult{
		Markdown:          b.String(),
		AddedCount:        len(addedBullets),
		AddedBullets:      addedBullets,
		ConsumedSignalIDs: consumedIDs,
		CappedByMaxRules:  capped,
	}
}

func parseExistingRules(existing string) (int, map[string]struct{}) {
	seen := make(map[string]struct{})
	count := 0
	for _, rawLine := range strings.Split(existing, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if !isBulletLine(trimmed) {
			continue
		}
		count++
		body := strings.TrimSpace(trimmed[2:])
		body = stripProvenanceSuffix(body)
		if key := normalizeRuleKey(body); key != "" {
			seen[key] = struct{}{}
		}
	}
	return count, seen
}

func isBulletLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ")
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return t
		}
	}
	return ""
}

func stripProvenanceSuffix(line string) string {
	idx := strings.LastIndex(line, " (source:")
	if idx > 0 && strings.HasSuffix(strings.TrimSpace(line), ")") {
		return strings.TrimSpace(line[:idx])
	}
	return strings.TrimSpace(line)
}

func cleanRuleCandidate(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	cleaned := strings.Join(fields, " ")
	for {
		switch {
		case strings.HasPrefix(cleaned, "- "):
			cleaned = strings.TrimSpace(cleaned[2:])
		case strings.HasPrefix(cleaned, "* "):
			cleaned = strings.TrimSpace(cleaned[2:])
		case strings.HasPrefix(cleaned, "• "):
			cleaned = strings.TrimSpace(cleaned[len("• "):])
		default:
			goto donePrefix
		}
	}
donePrefix:
	cleaned = strings.TrimSpace(cleaned)
	if len(cleaned) > maxRuleTextLength {
		cleaned = strings.TrimSpace(truncateUTF8(cleaned, maxRuleTextLength))
	}
	return cleaned
}

func normalizeRuleKey(rule string) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range strings.ToLower(strings.TrimSpace(rule)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '/' || r == '-' || r == '_' || r == '.' || r == ':' {
			b.WriteRune(r)
			lastSpace = false
		} else if unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimRight(strings.TrimSpace(b.String()), ".,:")
}

func formatRuleBullet(ruleText string, sig store.LearningSignal) string {
	var prov []string
	source := strings.TrimSpace(sig.Source)
	if source == "" {
		source = "feedback"
	}
	prov = append(prov, "source: "+source)
	if sig.PRNumber > 0 {
		prov = append(prov, fmt.Sprintf("PR #%d", sig.PRNumber))
	}
	if pol := strings.TrimSpace(sig.PolicyName); pol != "" {
		prov = append(prov, "policy "+pol)
	}
	if runID := strings.TrimSpace(sig.RunID); runID != "" {
		short := runID
		if len(short) > 12 {
			short = short[:12]
		}
		prov = append(prov, "run "+short)
	}
	if actor := strings.TrimSpace(sig.Actor); actor != "" {
		prov = append(prov, "by "+actor)
	}
	return fmt.Sprintf("- %s (%s)", ruleText, strings.Join(prov, ", "))
}

func buildLearningPRSummary(rulesFile string, distilled DistillResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Proposed %d new learned rule(s) for `%s` distilled from %d feedback signal(s):\n\n",
		distilled.AddedCount, rulesFile, len(distilled.ConsumedSignalIDs))
	for _, bullet := range distilled.AddedBullets {
		b.WriteString(bullet)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func resolveAttribution(defaults *forge.Attribution, repo *faberv1alpha1.GitOpsRepository) *forge.Attribution {
	res := &forge.Attribution{
		Enabled: true,
		Name:    forge.DefaultAttributionName,
		Email:   forge.DefaultAttributionEmail,
	}
	if defaults != nil {
		res.Enabled = defaults.Enabled
		if name := strings.TrimSpace(defaults.Name); name != "" {
			res.Name = name
		}
		if email := strings.TrimSpace(defaults.Email); email != "" {
			res.Email = email
		}
	}
	if repo != nil && repo.Spec.Attribution != nil {
		if repo.Spec.Attribution.Enabled != nil {
			res.Enabled = *repo.Spec.Attribution.Enabled
		}
		if name := strings.TrimSpace(repo.Spec.Attribution.Name); name != "" {
			res.Name = name
		}
		if email := strings.TrimSpace(repo.Spec.Attribution.Email); email != "" {
			res.Email = email
		}
	}
	return res
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n]
}
