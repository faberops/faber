package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/gitops/forge"
	forgegithub "github.com/faberops/faber/internal/gitops/forge/github"
	"github.com/faberops/faber/internal/gitops/github"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

// GitHubClientFactory builds a GitHub App client for a GitOpsRepository.
type GitHubClientFactory func(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*github.Client, error)

// SandboxBuildRequest carries resolved Tier 1 sandbox provisioning parameters.
type SandboxBuildRequest struct {
	Repository   *faberv1alpha1.GitOpsRepository
	Policy       *faberv1alpha1.MaintenancePolicy
	Run          *faberv1alpha1.RemediationRun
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
// independent verifier summary and stored SQLite artifact IDs captured before sandbox teardown.
type Tier1ExecutionResult struct {
	Diff                 *sandbox.DiffResult
	Validation           *sandbox.ValidationResult
	DiffArtifactID       string
	ValidationArtifactID string
	VerifierSummary      string
	VerifierModel        string
}

// HasChanges reports whether the sandbox produced any file additions, deletions or symlinks.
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
	validationCommands []string
	timeout            time.Duration
}

func resolveTier1Config(repo *faberv1alpha1.GitOpsRepository, policy *faberv1alpha1.MaintenancePolicy) resolvedTier1Config {
	if policy == nil || policy.Spec.Tools.Sandbox == nil || !policy.Spec.Tools.Sandbox.Enabled {
		return resolvedTier1Config{}
	}
	cfg := resolvedTier1Config{
		enabled:           true,
		templateNamespace: policy.Namespace,
		timeout:           5 * time.Minute,
	}
	sbCfg := policy.Spec.Tools.Sandbox
	if sbCfg.TemplateRef != nil {
		cfg.templateName = strings.TrimSpace(sbCfg.TemplateRef.Name)
		if strings.TrimSpace(sbCfg.TemplateRef.Namespace) != "" {
			cfg.templateNamespace = strings.TrimSpace(sbCfg.TemplateRef.Namespace)
		}
	}
	if cfg.templateName == "" && repo != nil && repo.Spec.Validation != nil && repo.Spec.Validation.SandboxTemplateRef != nil {
		cfg.templateName = strings.TrimSpace(repo.Spec.Validation.SandboxTemplateRef.Name)
		if strings.TrimSpace(repo.Spec.Validation.SandboxTemplateRef.Namespace) != "" {
			cfg.templateNamespace = strings.TrimSpace(repo.Spec.Validation.SandboxTemplateRef.Namespace)
		}
	}
	cfg.validationCommands = ResolveValidationCommands(repo, policy)
	if sbCfg.Timeout != nil && sbCfg.Timeout.Duration > 0 {
		cfg.timeout = sbCfg.Timeout.Duration
	} else if repo != nil && repo.Spec.Validation != nil && repo.Spec.Validation.Timeout != nil && repo.Spec.Validation.Timeout.Duration > 0 {
		cfg.timeout = repo.Spec.Validation.Timeout.Duration
	}
	return cfg
}

// ExpandValidatorProfile returns the deterministic offline-safe validation
// command(s) for a built-in ValidatorProfile preset.
func ExpandValidatorProfile(profile faberv1alpha1.ValidatorProfile) ([]string, bool) {
	switch faberv1alpha1.ValidatorProfile(strings.ToLower(strings.TrimSpace(string(profile)))) {
	case faberv1alpha1.ValidatorProfileKubeconform:
		return []string{"kubeconform -strict -ignore-missing-schemas ."}, true
	case faberv1alpha1.ValidatorProfileHelmTemplate:
		return []string{`sh -eu -c 'for f in $(find . -maxdepth 4 -name Chart.yaml | sort); do helm template "$(dirname "$f")" >/dev/null; done'`}, true
	case faberv1alpha1.ValidatorProfileKustomizeBuild:
		return []string{`sh -eu -c 'for f in $(find . -maxdepth 4 \( -name kustomization.yaml -o -name kustomization.yml \) | sort); do kustomize build "$(dirname "$f")" >/dev/null; done'`}, true
	case faberv1alpha1.ValidatorProfileKyverno:
		return []string{"kyverno apply policies --resource ."}, true
	case faberv1alpha1.ValidatorProfileConftest:
		return []string{"conftest test --policy policy ."}, true
	case faberv1alpha1.ValidatorProfileOpenTofu:
		return []string{"tofu validate -no-color"}, true
	default:
		return nil, false
	}
}

// ResolveValidationCommands expands built-in ValidationProfiles and merges them
// cleanly with explicit custom validationCommands, deduplicated and preserving
// declaration order. Policy-level sandbox validation overrides repository-level
// validation when either validationProfiles or validationCommands is set on the
// policy, keeping existing validationCommands unchanged.
func ResolveValidationCommands(repo *faberv1alpha1.GitOpsRepository, policy *faberv1alpha1.MaintenancePolicy) []string {
	var (
		profiles []faberv1alpha1.ValidatorProfile
		explicit []string
	)
	if policy != nil && policy.Spec.Tools.Sandbox != nil &&
		(len(policy.Spec.Tools.Sandbox.ValidationProfiles) > 0 || len(policy.Spec.Tools.Sandbox.ValidationCommands) > 0) {
		profiles = policy.Spec.Tools.Sandbox.ValidationProfiles
		explicit = policy.Spec.Tools.Sandbox.ValidationCommands
	} else if repo != nil && repo.Spec.Validation != nil {
		profiles = repo.Spec.Validation.ValidationProfiles
		explicit = repo.Spec.Validation.Commands
	}

	seen := make(map[string]struct{}, len(profiles)+len(explicit))
	out := make([]string, 0, len(profiles)+len(explicit))
	appendUnique := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if _, exists := seen[trimmed]; exists {
			return
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	for _, p := range profiles {
		if cmds, ok := ExpandValidatorProfile(p); ok {
			for _, cmd := range cmds {
				appendUnique(cmd)
			}
		}
	}
	for _, cmd := range explicit {
		appendUnique(cmd)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ResolveAttribution computes effective PR and commit attribution by layering
// per-repository GitOpsRepository.spec.attribution overrides on top of controller
// defaults. When defaults is nil, attribution defaults to enabled with
// FaberOps <noreply@faberops.dev>.
func ResolveAttribution(defaults *forge.Attribution, repo *faberv1alpha1.GitOpsRepository) *forge.Attribution {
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

// ForgePRSink implements PRSink using any configured internal/gitops/forge
// provider (GitHub, GitLab, Forgejo, or Gitea).
type ForgePRSink struct {
	K8sReader     client.Reader
	ForgeFactory  forge.Factory
	ClientFactory GitHubClientFactory
	Metrics       *observability.Metrics
	HTTPClient    *http.Client
	Now           func() time.Time
	Attribution   *forge.Attribution
}

// GitHubPRSink is a backwards-compatible alias for ForgePRSink.
type GitHubPRSink = ForgePRSink

// OpenOrUpdatePR creates or updates the single open pull or merge request for
// the run's deterministic branch via the repository's configured forge driver.
func (s *ForgePRSink) OpenOrUpdatePR(ctx context.Context, req PRSinkRequest) (*faberv1alpha1.PullRequestStatus, error) {
	if req.Repository == nil || req.Policy == nil || req.Run == nil {
		return nil, errors.New("forge pr sink: repository, policy and run are required")
	}

	drv, err := s.resolveForge(ctx, req.Repository)
	if err != nil {
		if s.Metrics != nil {
			s.Metrics.IncPR(req.Policy.Name, observability.PRActionFailed, false)
		}
		return nil, err
	}

	ef := req.Repository.Spec.EffectiveForge()
	title, summary, rootCause, lesson, suggestedRule := parsePROutputFields(req.Output)
	if suggestedRule == "" {
		suggestedRule = req.Run.Status.SuggestedRule
	}

	syncRes, err := drv.SyncPullRequest(ctx, forge.SyncPRRequest{
		Owner:           ef.Owner,
		Repo:            ef.Repo,
		DefaultBranch:   ef.DefaultBranch,
		BranchPrefix:    ef.BranchPrefix,
		PolicyName:      req.Policy.Name,
		DedupeKey:       req.Run.Spec.DedupeKey,
		RunID:           req.Run.Status.TranscriptRef,
		DryRun:          req.Run.Spec.DryRun,
		Draft:           req.Draft,
		Labels:          append([]string(nil), req.Labels...),
		Title:           title,
		Summary:         summary,
		RootCause:       rootCause,
		Lesson:          lesson,
		SuggestedRule:   suggestedRule,
		VerifierSummary: req.VerifierSummary,
		VerifierModel:   req.VerifierModel,
		Diff:            req.Diff,
		Validation:      req.Validation,
		Attribution:     ResolveAttribution(s.Attribution, req.Repository),
	})
	if err != nil {
		return nil, err
	}
	return syncRes.Status, nil
}

func (s *ForgePRSink) resolveForge(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (forge.Forge, error) {
	if s.ForgeFactory != nil {
		return s.ForgeFactory(ctx, repo)
	}
	if s.ClientFactory != nil {
		ghClient, err := s.ClientFactory(ctx, repo)
		if err != nil {
			return nil, err
		}
		ef := repo.Spec.EffectiveForge()
		return forgegithub.NewWithClient(ghClient, ef.Owner, ef.Repo, ef.DefaultBranch, ef.BranchPrefix, s.Now)
	}
	return forge.NewFromRepository(ctx, s.K8sReader, repo, s.HTTPClient, s.Metrics, s.Now)
}

func parsePROutputFields(raw []byte) (title, summary, rootCause, lesson, suggestedRule string) {
	if len(raw) == 0 {
		return "", "", "", "", ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", "", "", "", ""
	}
	if s, ok := m["prTitle"].(string); ok && strings.TrimSpace(s) != "" {
		title = strings.TrimSpace(s)
	} else if s, ok := m["title"].(string); ok && strings.TrimSpace(s) != "" {
		title = strings.TrimSpace(s)
	}
	if s, ok := m["summary"].(string); ok {
		summary = strings.TrimSpace(s)
	}
	if s, ok := m["rootCause"].(string); ok {
		rootCause = strings.TrimSpace(s)
	}
	if s, ok := m["lesson"].(string); ok {
		lesson = strings.TrimSpace(s)
	}
	if s, ok := m["suggestedRule"].(string); ok {
		suggestedRule = strings.TrimSpace(s)
	}
	return title, summary, rootCause, lesson, suggestedRule
}

func (r *RemediationRunReconciler) resolveSandboxProvider(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	inputRaw []byte,
	tier1Cfg resolvedTier1Config,
	nextSeq func() int,
	logger *slog.Logger,
) (runner.SandboxProvider, error) {
	if r.SandboxProvider != nil {
		return r.SandboxProvider, nil
	}
	if !tier1Cfg.enabled {
		return nil, nil
	}
	if tier1Cfg.templateName == "" {
		return nil, errors.New("sandbox enabled but no templateRef configured on policy or repository")
	}

	onExec := func(execCtx context.Context, cmd []string, res *sandbox.ExecResult, dur time.Duration) {
		if r.Store == nil || runID == "" {
			return
		}
		payloadMap := map[string]any{
			"command": cmd,
		}
		if res != nil {
			payloadMap["exitCode"] = res.ExitCode
			payloadMap["stdout"] = truncateStatusText(res.Stdout)
			payloadMap["stderr"] = truncateStatusText(res.Stderr)
		}
		appendStepAndPublish(execCtx, r.Store, logger, policy.Name, &store.RunStep{
			RunID:       runID,
			Seq:         nextSeq(),
			Kind:        store.StepKindSandboxExec,
			Name:        strings.Join(cmd, " "),
			PayloadJSON: marshalJSONOrEmpty(payloadMap),
			DurationMs:  dur.Milliseconds(),
		})
	}

	var bundle *sandbox.RepoBundle
	if repo != nil && (r.ForgeFactory != nil || r.GitHubClientFactory != nil || forge.HasCredentials(repo)) {
		drv, err := r.buildForge(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("init forge driver for sandbox bundle: %w", err)
		}
		ef := repo.Spec.EffectiveForge()
		historyPaths := extractHistoryPaths(inputRaw)
		fetchBranch := ef.DefaultBranch
		if prBranch := extractPRFeedbackBranch(repo, run, inputRaw); prBranch != "" {
			fetched, branchErr := drv.FetchRepoBundle(ctx, prBranch, historyPaths)
			if branchErr == nil {
				bundle = fetched
			} else if logger != nil {
				logger.Warn("fetch PR feedback branch bundle failed, falling back to default branch",
					slog.String("run_id", runID),
					slog.String("provider", string(drv.Provider())),
					slog.String("branch", prBranch),
					slog.String("default_branch", fetchBranch),
					slog.Any("error", branchErr),
				)
			}
		}
		if bundle == nil {
			fetched, err := drv.FetchRepoBundle(ctx, fetchBranch, historyPaths)
			if err != nil {
				return nil, fmt.Errorf("fetch repository archive for sandbox: %w", err)
			}
			bundle = fetched
		}
	}

	if logger != nil {
		logger.Info("tier1 sandbox provider prepared",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.String("namespace", tier1Cfg.templateNamespace),
			slog.String("template", tier1Cfg.templateName),
			slog.Int64("timeout_ms", tier1Cfg.timeout.Milliseconds()),
		)
	}

	if r.SandboxFactory != nil {
		return r.SandboxFactory(ctx, SandboxBuildRequest{
			Repository:   repo,
			Policy:       policy,
			Run:          run,
			RunID:        runID,
			Namespace:    tier1Cfg.templateNamespace,
			TemplateName: tier1Cfg.templateName,
			Timeout:      tier1Cfg.timeout,
			RepoBundle:   bundle,
			OnExec:       onExec,
		})
	}

	return sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    r.DynamicClient,
		Namespace:        tier1Cfg.templateNamespace,
		TemplateName:     tier1Cfg.templateName,
		PolicyName:       policy.Name,
		Timeout:          tier1Cfg.timeout,
		RepoBundle:       bundle,
		EndpointResolver: r.SandboxEndpointResolver,
		Metrics:          r.Metrics,
		Logger:           logger,
		OnExec:           onExec,
		Now:              r.Now,
	})
}

func (r *RemediationRunReconciler) buildForge(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (forge.Forge, error) {
	if r.ForgeFactory != nil {
		return r.ForgeFactory(ctx, repo)
	}
	if r.GitHubClientFactory != nil {
		ghClient, err := r.GitHubClientFactory(ctx, repo)
		if err != nil {
			return nil, err
		}
		ef := repo.Spec.EffectiveForge()
		return forgegithub.NewWithClient(ghClient, ef.Owner, ef.Repo, ef.DefaultBranch, ef.BranchPrefix, r.Now)
	}
	return forge.NewFromRepository(ctx, r.Client, repo, r.HTTPClient, r.Metrics, r.Now)
}

func extractPRFeedbackBranch(repo *faberv1alpha1.GitOpsRepository, run *faberv1alpha1.RemediationRun, inputRaw []byte) string {
	if repo == nil || run == nil || len(inputRaw) == 0 {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(run.Spec.TriggerSource), faberv1alpha1.TriggerSourcePRFeedback) {
		return ""
	}
	var parsed struct {
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(inputRaw, &parsed); err != nil {
		return ""
	}
	branch := strings.TrimSpace(parsed.Branch)
	if branch == "" {
		return ""
	}
	ef := repo.Spec.EffectiveForge()
	prefix := forge.NormalizeBranchPrefix(ef.BranchPrefix)
	if !strings.HasPrefix(branch, prefix) {
		return ""
	}
	if err := forge.ValidateTargetBranch(branch, ef.DefaultBranch); err != nil {
		return ""
	}
	return branch
}

func extractHistoryPaths(inputRaw []byte) []string {
	if len(inputRaw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(inputRaw, &m); err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	addPath := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, key := range []string{"path", "targetPath", "file"} {
		if s, ok := m[key].(string); ok {
			addPath(s)
		}
	}
	if arr, ok := m["paths"].([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok {
				addPath(s)
			}
		}
	}
	if fbArr, ok := m["reviewFeedback"].([]any); ok {
		for _, item := range fbArr {
			if obj, ok := item.(map[string]any); ok {
				if s, ok := obj["path"].(string); ok {
					addPath(s)
				}
			}
		}
	}
	return out
}

func appendStepAndPublish(
	ctx context.Context,
	st store.Store,
	logger *slog.Logger,
	policyName string,
	step *store.RunStep,
) {
	if st == nil || step == nil || step.RunID == "" {
		return
	}
	if err := st.AppendStep(ctx, step); err != nil && logger != nil {
		logger.Warn("append step failed", slog.String("run_id", step.RunID), slog.String("kind", string(step.Kind)), slog.Any("error", err))
	}
	if _, err := st.Publish(ctx, store.RunEvent{
		RunID:      step.RunID,
		PolicyName: policyName,
		Type:       "run.step",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"seq":       step.Seq,
			"kind":      step.Kind,
			"name":      step.Name,
			"rawBlobId": step.RawBlobID,
		}),
	}); err != nil && logger != nil {
		logger.Warn("publish step event failed", slog.String("run_id", step.RunID), slog.Any("error", err))
	}
}

func marshalJSONOrEmpty(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
