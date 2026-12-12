package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
)

// SandboxBuildRequest carries resolved Tier 1 sandbox provisioning parameters.
type SandboxBuildRequest struct {
	Repository   *faberv1beta1.Repository
	Automation   *faberv1beta1.Automation
	Playbook     *faberv1beta1.Playbook
	Run          *faberv1beta1.AutomationRun
	RunID        string
	Namespace    string
	TemplateName string
	Timeout      time.Duration
	RepoBundle   *sandbox.RepoBundle
	OnExec       sandbox.ExecObserver
}

// SandboxProviderFactory creates a per-run runner.SandboxProvider for Tier 1 runs.
type SandboxProviderFactory func(ctx context.Context, req SandboxBuildRequest) (runner.SandboxProvider, error)

// Tier1ExecutionResult holds the extracted diff, offline validation output,
// independent verifier summary, sandbox class, and stored SQLite artifact IDs
// captured before sandbox teardown.
type Tier1ExecutionResult struct {
	Diff                 *sandbox.DiffResult
	Validation           *sandbox.ValidationResult
	DiffArtifactID       string
	ValidationArtifactID string
	VerifierSummary      string
	VerifierModel        string
	SandboxClass         string
	ValidatorCommand     string
	RenderedDiffSummary  string
	UpstreamSummary      string
	FanOutImpactMatrix   string
	UpstreamDiffSummary  string
}

// HasChanges reports whether the sandbox produced any file additions, deletions, or symlinks.
func (t *Tier1ExecutionResult) HasChanges() bool {
	if t == nil || t.Diff == nil {
		return false
	}
	return len(t.Diff.Additions) > 0 || len(t.Diff.Deletions) > 0 || len(t.Diff.Symlinks) > 0
}

type resolvedTier1Config struct {
	enabled            bool
	templateNamespace  string
	templateName       string
	sandboxClass       string
	validationCommands []string
	timeout            time.Duration
}

func resolveTier1Config(repo *faberv1beta1.Repository, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) resolvedTier1Config {
	enabled := repo != nil && repo.Spec.Validator != nil
	if pb != nil && pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil {
		req := pb.Spec.Requires.Validator
		if req.Required != nil {
			enabled = *req.Required
		} else {
			enabled = true
		}
	}
	if !enabled {
		return resolvedTier1Config{}
	}

	ns := ""
	if auto != nil {
		ns = auto.Namespace
	} else if repo != nil {
		ns = repo.Namespace
	}

	cfg := resolvedTier1Config{
		enabled:           true,
		templateNamespace: ns,
		sandboxClass:      "image",
		timeout:           5 * time.Minute,
	}
	if repo != nil && repo.Spec.Validator != nil {
		if repo.Spec.Validator.Mode != "" {
			cfg.sandboxClass = string(repo.Spec.Validator.Mode)
		}
		if repo.Spec.Validator.SandboxTemplateRef != nil {
			cfg.templateName = strings.TrimSpace(repo.Spec.Validator.SandboxTemplateRef.Name)
			if refNS := strings.TrimSpace(repo.Spec.Validator.SandboxTemplateRef.Namespace); refNS != "" {
				cfg.templateNamespace = refNS
			}
		}
		if repo.Spec.Validator.Timeout != nil && repo.Spec.Validator.Timeout.Duration > 0 {
			cfg.timeout = repo.Spec.Validator.Timeout.Duration
		}
	}
	// Ensure SandboxClaim shutdownTime always outlives the run's execution timeout
	// so long multi-step runs never lose their sandbox pod mid-turn.
	var runTimeout time.Duration
	if pb != nil && pb.Spec.Limits != nil && pb.Spec.Limits.Timeout != nil && pb.Spec.Limits.Timeout.Duration > 0 {
		runTimeout = pb.Spec.Limits.Timeout.Duration
	}
	if auto != nil && auto.Spec.Overrides != nil && auto.Spec.Overrides.Limits != nil &&
		auto.Spec.Overrides.Limits.Timeout != nil && auto.Spec.Overrides.Limits.Timeout.Duration > 0 {
		runTimeout = auto.Spec.Overrides.Limits.Timeout.Duration
	}
	if runTimeout > 0 {
		minSandboxTimeout := runTimeout + 2*time.Minute
		if minSandboxTimeout > cfg.timeout {
			cfg.timeout = minSandboxTimeout
		}
	}
	if pb != nil && pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil {
		variant := strings.ToLower(strings.TrimSpace(pb.Spec.Requires.Validator.Variant))
		isGenericRepoTemplate := cfg.templateName == "" || cfg.templateName == "faber-validator"
		switch variant {
		case "base":
			if cfg.templateName == "" {
				cfg.templateName = "faber-validator"
			}
		case "security":
			if isGenericRepoTemplate {
				cfg.templateName = "faber-validator-security"
			}
		case "iac":
			if isGenericRepoTemplate {
				cfg.templateName = "faber-validator-iac"
			}
		case "gitops":
			if isGenericRepoTemplate {
				cfg.templateName = "faber-validator-gitops"
			}
		}
	}
	cfg.validationCommands = ResolveValidationCommands(repo, pb)
	return cfg
}

// ExpandValidatorProfile returns the deterministic offline-safe validation
// command(s) for a built-in ValidatorProfile preset.
func ExpandValidatorProfile(profile faberv1beta1.ValidatorProfile) ([]string, bool) {
	switch faberv1beta1.ValidatorProfile(strings.ToLower(strings.TrimSpace(string(profile)))) {
	case faberv1beta1.ValidatorProfileKubeconform:
		return []string{"kubeconform -strict -ignore-missing-schemas -summary ."}, true
	case faberv1beta1.ValidatorProfileHelmTemplate:
		return []string{"helm template ."}, true
	case faberv1beta1.ValidatorProfileKustomizeBuild:
		return []string{"kustomize build ."}, true
	case faberv1beta1.ValidatorProfileKyverno:
		return []string{"kyverno apply . --resource ."}, true
	case faberv1beta1.ValidatorProfileConftest:
		return []string{"conftest test ."}, true
	case faberv1beta1.ValidatorProfileOpenTofu:
		return []string{"tofu validate"}, true
	default:
		return nil, false
	}
}

// ResolveValidationCommands returns the deduplicated offline validation commands
// for a run. When the Repository explicitly declares validator.profiles or
// validator.command, the repository configuration overrides the Playbook's
// default validator.profiles so repo-scoped validators are not broken by
// unscoped root commands. Otherwise Playbook profiles apply as fallback.
func ResolveValidationCommands(repo *faberv1beta1.Repository, pb *faberv1beta1.Playbook) []string {
	var out []string
	appendUnique := func(cmd string) {
		trimmed := strings.TrimSpace(cmd)
		if trimmed == "" || slices.Contains(out, trimmed) {
			return
		}
		out = append(out, trimmed)
	}
	expandProfiles := func(profiles []faberv1beta1.ValidatorProfile) {
		for _, p := range profiles {
			if cmds, ok := ExpandValidatorProfile(p); ok {
				for _, c := range cmds {
					appendUnique(c)
				}
			}
		}
	}
	repoOverrides := repo != nil && repo.Spec.Validator != nil &&
		(len(repo.Spec.Validator.Profiles) > 0 || len(repo.Spec.Validator.Command) > 0)
	if repoOverrides {
		expandProfiles(repo.Spec.Validator.Profiles)
		for _, c := range repo.Spec.Validator.Command {
			appendUnique(c)
		}
		return out
	}
	if pb != nil && pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil {
		expandProfiles(pb.Spec.Requires.Validator.Profiles)
	}
	return out
}

// ResolveAttribution merges controller defaults into a copy of forge.Attribution.
func ResolveAttribution(defaults *forge.Attribution, _ *faberv1beta1.Repository) *forge.Attribution {
	if defaults == nil {
		return nil
	}
	cp := *defaults
	return &cp
}

// ForgePRSink opens or updates pull/merge requests through internal/operator/forge.
type ForgePRSink struct {
	K8sReader    client.Reader
	ForgeFactory forge.Factory
	Metrics      *observability.Metrics
	HTTPClient   *http.Client
	Now          func() time.Time
	Attribution  *forge.Attribution
}

// OpenOrUpdatePR creates or updates a pull request for req on the bound Repository.
func (s *ForgePRSink) OpenOrUpdatePR(ctx context.Context, req PRSinkRequest) (*faberv1beta1.PullRequestStatus, error) {
	if req.Repository == nil {
		return nil, errors.New("controller: Repository is required to open a pull request")
	}
	if req.Automation == nil || req.Run == nil {
		return nil, errors.New("controller: Automation and AutomationRun are required to open a pull request")
	}
	drv, err := s.resolveForge(ctx, req.Repository)
	if err != nil {
		return nil, err
	}

	ef := req.Repository.Spec.EffectiveForge()
	title, summary, rootCause, lesson, suggestedRule := parsePROutputFields(req.Output)
	if strings.TrimSpace(req.Title) != "" {
		title = strings.TrimSpace(req.Title)
	}
	branchDedupeKey := req.Run.Spec.DedupeKey
	labels := append([]string(nil), req.Labels...)
	isUpgrade := false
	if req.Run.Spec.Input != nil {
		if in, ok := upgrades.ParseRunInput(req.Run.Spec.Input.Raw); ok {
			isUpgrade = true
			branchDedupeKey = upgrades.BranchDedupeKey(in, branchDedupeKey)
			title = upgrades.FormatUpgradePRTitle(in)
			labels = appendUpgradePRLabels(labels, in)
		}
	}
	if !isUpgrade {
		title = forgetypes.NormalizePRTitle(title, req.Automation.Name, summary)
	}
	syncReq := forge.SyncPRRequest{
		Owner:               ef.Owner,
		Repo:                ef.Repo,
		DefaultBranch:       ef.DefaultBranch,
		BranchPrefix:        ef.BranchPrefix,
		PolicyName:          req.Automation.Name,
		DedupeKey:           branchDedupeKey,
		RunID:               resolveRunID(req.Run),
		DryRun:              req.Run.Spec.DryRun,
		Draft:               req.Draft,
		Labels:              labels,
		Title:               title,
		Summary:             summary,
		RootCause:           rootCause,
		Lesson:              lesson,
		SuggestedRule:       suggestedRule,
		VerifierSummary:     req.VerifierSummary,
		VerifierModel:       req.VerifierModel,
		VerifiedRunName:     req.VerifiedRunName,
		VerdictDigest:       req.VerdictDigest,
		RenderedDiffSummary: req.RenderedDiffSummary,
		UpstreamSummary:     req.UpstreamSummary,
		FanOutImpactMatrix:  req.FanOutImpactMatrix,
		Diff:                req.Diff,
		Validation:          req.Validation,
		Attribution:         ResolveAttribution(s.Attribution, req.Repository),
	}
	res, err := drv.SyncPullRequest(ctx, syncReq)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return res.Status, nil
}

func (s *ForgePRSink) resolveForge(ctx context.Context, repo *faberv1beta1.Repository) (forge.Forge, error) {
	if s.ForgeFactory != nil {
		return s.ForgeFactory(ctx, repo)
	}
	return forge.NewFromRepository(ctx, s.K8sReader, repo, s.HTTPClient, s.Metrics, s.Now)
}

func parsePROutputFields(raw []byte) (title, summary, rootCause, lesson, suggestedRule string) {
	if len(raw) == 0 {
		return "", "", "", "", ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return "", "", "", "", ""
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	title = str("title", "prTitle", "headline")
	summary = str("summary", "description", "explanation")
	rootCause = str("rootCause", "root_cause")
	lesson = str("lesson")
	suggestedRule = str("suggestedRule", "suggested_rule")
	return title, summary, rootCause, lesson, suggestedRule
}

func (r *AutomationRunReconciler) resolveSandboxProvider(
	ctx context.Context,
	repo *faberv1beta1.Repository,
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	run *faberv1beta1.AutomationRun,
	runID string,
	inputRaw []byte,
	preCollectedUpstreamMD []byte,
	tier1Cfg resolvedTier1Config,
	nextSeq func() int,
	logger *slog.Logger,
) (runner.SandboxProvider, string, error) {
	if r.SandboxProvider != nil {
		return r.SandboxProvider, string(preCollectedUpstreamMD), nil
	}
	if !tier1Cfg.enabled {
		return nil, string(preCollectedUpstreamMD), nil
	}
	if tier1Cfg.templateName == "" && r.SandboxFactory == nil {
		return nil, "", errors.New("sandbox enabled but no sandboxTemplateRef configured on Repository")
	}

	var runtimeMeta *sandbox.RuntimeMetadata
	onExec := func(execCtx context.Context, cmd []string, res *sandbox.ExecResult, dur time.Duration) {
		if r.Store == nil || runID == "" {
			return
		}
		payloadMap := map[string]any{
			"command": cmd,
		}
		if runtimeMeta != nil {
			if runtimeMeta.Runtime != "" {
				payloadMap["sandbox"] = runtimeMeta.Runtime
			}
			if len(runtimeMeta.EgressAllowlist) > 0 {
				payloadMap["egressAllowlist"] = runtimeMeta.EgressAllowlist
			}
			if len(runtimeMeta.Providers) > 0 {
				payloadMap["providers"] = runtimeMeta.Providers
			}
			if runtimeMeta.Landlock {
				payloadMap["landlock"] = true
			}
		} else if tier1Cfg.sandboxClass != "" {
			payloadMap["sandbox"] = tier1Cfg.sandboxClass
		}
		if res != nil {
			payloadMap["exitCode"] = res.ExitCode
			payloadMap["stdout"] = truncateStatusText(res.Stdout)
			payloadMap["stderr"] = truncateStatusText(res.Stderr)
			if runtimeMeta != nil && runtimeMeta.Runtime == "openshell" &&
				(strings.Contains(res.Stderr, "connect:errno=13") || strings.Contains(res.Stdout, "connect:errno=13")) {
				payloadMap["egressBlocked"] = true
			}
		}
		appendStepAndPublish(execCtx, r.Store, logger, auto.Name, &store.RunStep{
			RunID:       runID,
			Seq:         nextSeq(),
			Kind:        store.StepKindSandboxExec,
			Name:        strings.Join(cmd, " "),
			PayloadJSON: marshalJSONOrEmpty(payloadMap),
			DurationMs:  dur.Milliseconds(),
		})
	}

	var bundle *sandbox.RepoBundle
	var prForge forge.Forge
	if repo != nil && (r.ForgeFactory != nil || forge.HasCredentials(repo)) {
		drv, err := r.buildForge(ctx, repo)
		if err != nil {
			return nil, "", fmt.Errorf("init forge client for repo bundle: %w", err)
		}
		prForge = drv

		ef := repo.Spec.EffectiveForge()
		branch := ef.DefaultBranch
		historyPaths := extractHistoryPaths(inputRaw)

		bundleStart := time.Now()
		targetRef := extractPRFeedbackBranch(repo, run, inputRaw)
		if targetRef == "" {
			targetRef = extractPRHeadRef(run, inputRaw)
		}
		if targetRef != "" {
			fetched, branchErr := drv.FetchRepoBundle(ctx, targetRef, historyPaths)
			if branchErr == nil {
				bundle = fetched
				branch = targetRef
			} else if logger != nil {
				logger.Warn("fetch PR head ref bundle failed, falling back to default branch",
					slog.String("run_id", runID),
					slog.String("ref", targetRef),
					slog.String("default_branch", branch),
					slog.Any("error", branchErr),
				)
			}
		}
		var errBundle error
		if bundle == nil {
			bundle, errBundle = drv.FetchRepoBundle(ctx, branch, historyPaths)
		}
		bundleDur := time.Since(bundleStart)
		appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
			RunID: runID,
			Seq:   nextSeq(),
			Kind:  store.StepKindSandboxExec,
			Name:  "fetch_repo_bundle",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"repository": repo.Name,
				"branch":     branch,
				"durationMs": bundleDur.Milliseconds(),
				"error":      errStringOrEmpty(errBundle),
			}),
			DurationMs: bundleDur.Milliseconds(),
		})
		if errBundle != nil {
			return nil, "", fmt.Errorf("fetch repository bundle: %w", errBundle)
		}
	}

	var upstreamSections []string
	if prNum := extractPRNumberForDiff(run, inputRaw); prNum > 0 && prForge != nil {
		if dp, ok := prForge.(forge.PRDiffProvider); ok {
			diffStart := time.Now()
			prDiff, diffErr := dp.GetPullRequestDiff(ctx, prNum)
			diffDur := time.Since(diffStart)
			appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
				RunID: runID,
				Seq:   nextSeq(),
				Kind:  store.StepKindSandboxExec,
				Name:  "fetch_pr_diff",
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"prNumber":   prNum,
					"bytes":      len(prDiff),
					"durationMs": diffDur.Milliseconds(),
					"error":      errStringOrEmpty(diffErr),
				}),
				DurationMs: diffDur.Milliseconds(),
			})
			if diffErr == nil && strings.TrimSpace(prDiff) != "" {
				if bundle == nil {
					bundle = &sandbox.RepoBundle{}
				}
				if bundle.ReadOnlyContextFiles == nil {
					bundle.ReadOnlyContextFiles = map[string][]byte{}
				}
				bundle.ReadOnlyContextFiles["pr-diff.patch"] = []byte(prDiff)
				upstreamSections = append(upstreamSections, formatPRDiffContextSection(prNum, prDiff))
			} else if diffErr != nil && logger != nil {
				logger.Warn("fetch PR diff failed, continuing without pr-diff.patch",
					slog.String("run_id", runID),
					slog.Int("pr_number", prNum),
					slog.Any("error", diffErr),
				)
			}
		}
	}
	if pb != nil && pb.Spec.Evidence != nil && pb.Spec.Evidence.FetchReleaseNotes {
		if rnMarkdown := r.collectReleaseNotesEvidence(ctx, repo, pb.Spec.Evidence, inputRaw, auto.Name, runID, nextSeq, logger); len(rnMarkdown) > 0 {
			if bundle == nil {
				bundle = &sandbox.RepoBundle{}
			}
			if bundle.ReadOnlyContextFiles == nil {
				bundle.ReadOnlyContextFiles = map[string][]byte{}
			}
			bundle.ReadOnlyContextFiles["release-notes.md"] = rnMarkdown
			upstreamSections = append(upstreamSections, string(rnMarkdown))
		}
	}

	if len(preCollectedUpstreamMD) > 0 {
		if bundle == nil {
			bundle = &sandbox.RepoBundle{}
		}
		if bundle.ReadOnlyContextFiles == nil {
			bundle.ReadOnlyContextFiles = map[string][]byte{}
		}
		bundle.ReadOnlyContextFiles["upstream-diff.md"] = preCollectedUpstreamMD
		upstreamSections = append(upstreamSections, string(preCollectedUpstreamMD))
	} else if upgradeIn, isUpgrade := upgrades.ParseRunInput(inputRaw); isUpgrade {
		if _, upMarkdown := r.collectUpstreamDiffEvidence(ctx, repo, auto, pb, upgradeIn, runID, nextSeq, logger); len(upMarkdown) > 0 {
			if bundle == nil {
				bundle = &sandbox.RepoBundle{}
			}
			if bundle.ReadOnlyContextFiles == nil {
				bundle.ReadOnlyContextFiles = map[string][]byte{}
			}
			bundle.ReadOnlyContextFiles["upstream-diff.md"] = upMarkdown
			upstreamSections = append(upstreamSections, string(upMarkdown))
		}
	}
	upstreamSummary := strings.Join(upstreamSections, "\n\n")

	buildReq := SandboxBuildRequest{
		Repository:   repo,
		Automation:   auto,
		Playbook:     pb,
		Run:          run,
		RunID:        runID,
		Namespace:    tier1Cfg.templateNamespace,
		TemplateName: tier1Cfg.templateName,
		Timeout:      tier1Cfg.timeout,
		RepoBundle:   bundle,
		OnExec:       onExec,
	}

	if r.SandboxFactory != nil {
		prov, provErr := r.SandboxFactory(ctx, buildReq)
		if provErr == nil && prov != nil {
			if mp, ok := prov.(sandbox.RuntimeMetadataProvider); ok {
				m := mp.RuntimeMetadata()
				runtimeMeta = &m
			}
		}
		return prov, upstreamSummary, provErr
	}
	if r.DynamicClient == nil {
		return nil, "", errors.New("controller: dynamic Kubernetes client is required for agent-sandbox execution")
	}
	prov, provErr := sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    r.DynamicClient,
		Namespace:        buildReq.Namespace,
		TemplateName:     buildReq.TemplateName,
		PolicyName:       auto.Name,
		Timeout:          buildReq.Timeout,
		RepoBundle:       bundle,
		EndpointResolver: r.SandboxEndpointResolver,
		Metrics:          r.Metrics,
		OnExec:           onExec,
		Logger:           logger,
		Now:              r.Now,
	})
	return prov, upstreamSummary, provErr
}

func (r *AutomationRunReconciler) buildForge(ctx context.Context, repo *faberv1beta1.Repository) (forge.Forge, error) {
	if r.ForgeFactory != nil {
		return r.ForgeFactory(ctx, repo)
	}
	return forge.NewFromRepository(ctx, r.Client, repo, r.HTTPClient, r.Metrics, r.Now)
}

func extractPRFeedbackBranch(repo *faberv1beta1.Repository, run *faberv1beta1.AutomationRun, inputRaw []byte) string {
	if run == nil || !strings.EqualFold(strings.TrimSpace(run.Spec.TriggerSource), faberv1beta1.TriggerSourcePRFeedback) {
		return ""
	}
	if len(inputRaw) == 0 {
		return ""
	}
	var parsed struct {
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(inputRaw, &parsed); err != nil {
		return ""
	}
	branch := strings.TrimSpace(parsed.Branch)
	if branch == "" || repo == nil {
		return branch
	}
	prefix := repo.Spec.EffectiveForge().BranchPrefix
	if prefix != "" && !strings.HasPrefix(branch, prefix) {
		return ""
	}
	return branch
}

const maxPromptPRDiffChars = 24 * 1024

func extractPRNumberForDiff(run *faberv1beta1.AutomationRun, inputRaw []byte) int {
	if run != nil && run.Annotations != nil {
		if raw := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRNumber]); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				return n
			}
		}
	}
	if len(inputRaw) == 0 {
		return 0
	}
	var parsed struct {
		PRNumber int `json:"prNumber"`
		Number   int `json:"number"`
		PR       *struct {
			Number int `json:"number"`
		} `json:"pr"`
	}
	if err := json.Unmarshal(inputRaw, &parsed); err != nil {
		return 0
	}
	if parsed.PRNumber > 0 {
		return parsed.PRNumber
	}
	if parsed.Number > 0 {
		return parsed.Number
	}
	if parsed.PR != nil && parsed.PR.Number > 0 {
		return parsed.PR.Number
	}
	return 0
}

func formatPRDiffContextSection(prNum int, diff string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Pull Request #%d Unified Diff\n\n", prNum)
	b.WriteString("The workspace contains a snapshot of the PR head commit (its local git history is synthetic). ")
	b.WriteString("Use the authoritative base..head unified diff below or read `/workspace/.faber-context/pr-diff.patch` directly rather than running `git diff` against synthetic commits.\n\n")
	trimmed := strings.TrimRight(diff, "\n")
	if len(trimmed) > maxPromptPRDiffChars {
		trimmed = trimmed[:maxPromptPRDiffChars] + "\n... [truncated in prompt; read /workspace/.faber-context/pr-diff.patch for full diff]"
	}
	b.WriteString("```diff\n")
	b.WriteString(trimmed)
	b.WriteString("\n```\n")
	return b.String()
}

// extractPRHeadRef resolves a pull request head branch or commit SHA for PR review
// and @faberops-bot fix runs so the Tier 1 sandbox checks out the PR head revision.
func extractPRHeadRef(run *faberv1beta1.AutomationRun, inputRaw []byte) string {
	if run != nil && run.Annotations != nil {
		if ref := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRHeadRef]); ref != "" {
			return ref
		}
		if sha := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRHeadSHA]); sha != "" {
			return sha
		}
	}
	if len(inputRaw) == 0 {
		return ""
	}
	inputMap := parseJSONMap(inputRaw)
	if ref := firstNonEmptyString(
		stringFromMap(inputMap, "headRef"),
		stringFromMap(inputMap, "head_ref"),
		stringFromMap(inputMap, "headSHA"),
		stringFromMap(inputMap, "head_sha"),
	); ref != "" {
		return ref
	}
	if prMap, ok := inputMap["pr"].(map[string]any); ok && prMap != nil {
		return firstNonEmptyString(
			stringFromMap(prMap, "headRef"),
			stringFromMap(prMap, "head_ref"),
			stringFromMap(prMap, "headSHA"),
			stringFromMap(prMap, "head_sha"),
		)
	}
	return ""
}

// collectReleaseNotesEvidence runs a bounded controller-side read-only fetch of
// upstream release notes and returns markdown bytes ready for read-only mount at
// /workspace/.faber-context/release-notes.md. Never exposes credentials or network
// egress to the sandbox.
func (r *AutomationRunReconciler) collectReleaseNotesEvidence(
	ctx context.Context,
	repo *faberv1beta1.Repository,
	cfg *faberv1beta1.EvidenceFetchConfig,
	inputRaw []byte,
	automationName, runID string,
	nextSeq func() int,
	logger *slog.Logger,
) []byte {
	req, ok := extractReleaseNotesRequest(repo, cfg, inputRaw)
	if !ok {
		return nil
	}

	start := time.Now()
	var (
		notes *forge.ReleaseNotes
		err   error
	)
	if r.ReleaseNotesFetcher != nil {
		notes, err = r.ReleaseNotesFetcher(ctx, req)
	} else {
		notes, err = forge.FetchReleaseNotes(ctx, r.HTTPClient, req)
	}
	dur := time.Since(start)

	if err != nil {
		notes = &forge.ReleaseNotes{
			Owner:    req.Owner,
			Repo:     req.Repo,
			FromTag:  req.FromTag,
			ToTag:    req.ToTag,
			MaxBytes: req.MaxBytes,
			Degraded: true,
			Reason:   err.Error(),
		}
	}
	if notes == nil {
		return nil
	}

	md := notes.Markdown()
	appendStepAndPublish(ctx, r.Store, logger, automationName, &store.RunStep{
		RunID: runID,
		Seq:   nextSeq(),
		Kind:  store.StepKindPreCheck,
		Name:  "fetch_release_notes",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"owner":      notes.Owner,
			"repo":       notes.Repo,
			"fromTag":    notes.FromTag,
			"toTag":      notes.ToTag,
			"releases":   len(notes.Releases),
			"truncated":  notes.Truncated,
			"degraded":   notes.Degraded,
			"reason":     notes.Reason,
			"mountPath":  forge.ReleaseNotesMountPath,
			"bytes":      len(md),
			"durationMs": dur.Milliseconds(),
		}),
		DurationMs: dur.Milliseconds(),
	})
	return []byte(md)
}

func extractReleaseNotesRequest(
	repo *faberv1beta1.Repository,
	cfg *faberv1beta1.EvidenceFetchConfig,
	inputRaw []byte,
) (forge.ReleaseNotesRequest, bool) {
	inputMap := parseJSONMap(inputRaw)

	var (
		owner   string
		upRepo  string
		fromTag string
		toTag   string
		baseURL string
	)
	readFrom := func(m map[string]any) {
		if m == nil {
			return
		}
		if owner == "" {
			owner = firstNonEmptyString(stringFromMap(m, "owner"), stringFromMap(m, "upstreamOwner"), stringFromMap(m, "releaseOwner"))
		}
		if upRepo == "" {
			upRepo = firstNonEmptyString(stringFromMap(m, "repo"), stringFromMap(m, "upstreamRepo"), stringFromMap(m, "releaseRepo"))
		}
		if fromTag == "" {
			fromTag = firstNonEmptyString(stringFromMap(m, "fromTag"), stringFromMap(m, "from_tag"), stringFromMap(m, "fromVersion"), stringFromMap(m, "currentVersion"))
		}
		if toTag == "" {
			toTag = firstNonEmptyString(stringFromMap(m, "toTag"), stringFromMap(m, "to_tag"), stringFromMap(m, "toVersion"), stringFromMap(m, "newVersion"))
		}
		if baseURL == "" {
			baseURL = firstNonEmptyString(stringFromMap(m, "baseURL"), stringFromMap(m, "baseUrl"), stringFromMap(m, "apiBaseURL"))
		}
	}

	if rnMap, ok := inputMap["releaseNotes"].(map[string]any); ok {
		readFrom(rnMap)
	}
	if upMap, ok := inputMap["upstream"].(map[string]any); ok {
		readFrom(upMap)
	}
	readFrom(inputMap)

	if (owner == "" || upRepo == "") && (fromTag != "" || toTag != "") && repo != nil {
		ef := repo.Spec.EffectiveForge()
		if owner == "" {
			owner = ef.Owner
		}
		if upRepo == "" {
			upRepo = ef.Repo
		}
	}
	if owner == "" || upRepo == "" {
		return forge.ReleaseNotesRequest{}, false
	}

	req := forge.ReleaseNotesRequest{
		Owner:   owner,
		Repo:    upRepo,
		FromTag: fromTag,
		ToTag:   toTag,
		BaseURL: baseURL,
	}
	if cfg != nil {
		if len(cfg.AllowedHosts) > 0 {
			req.AllowedHosts = append([]string(nil), cfg.AllowedHosts...)
		}
		if cfg.MaxBytes > 0 {
			req.MaxBytes = cfg.MaxBytes
		}
		if cfg.Timeout != nil && cfg.Timeout.Duration > 0 {
			req.Timeout = cfg.Timeout.Duration
		}
	}
	return req, true
}

func extractHistoryPaths(inputRaw []byte) []string {
	if len(inputRaw) == 0 {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(inputRaw, &parsed); err != nil || parsed == nil {
		return nil
	}
	var paths []string
	add := func(p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" && !slices.Contains(paths, trimmed) {
			paths = append(paths, trimmed)
		}
	}
	if p, ok := parsed["targetPath"].(string); ok {
		add(p)
	}
	if p, ok := parsed["path"].(string); ok {
		add(p)
	}
	if list, ok := parsed["paths"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	}
	return paths
}

func appendStepAndPublish(
	ctx context.Context,
	st store.Store,
	logger *slog.Logger,
	automationName string,
	step *store.RunStep,
) {
	if st == nil || step == nil || step.RunID == "" {
		return
	}
	if err := st.AppendStep(ctx, step); err != nil && logger != nil {
		logger.Warn("append run step failed",
			slog.String("run_id", step.RunID),
			slog.String("kind", string(step.Kind)),
			slog.Any("error", err),
		)
	}
	if _, err := st.Publish(ctx, store.RunEvent{
		RunID:       step.RunID,
		PolicyName:  automationName,
		Type:        "run.step",
		PayloadJSON: step.PayloadJSON,
	}); err != nil && logger != nil {
		logger.Warn("publish run step event failed",
			slog.String("run_id", step.RunID),
			slog.Any("error", err),
		)
	}
}

func marshalJSONOrEmpty(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}
