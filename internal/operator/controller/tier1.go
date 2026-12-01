package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/github"
	"github.com/faberops/faber/internal/store"
)

// GitHubClientFactory builds a GitHub App client for a Repository.
type GitHubClientFactory func(ctx context.Context, repo *faberv1beta1.Repository) (*github.Client, error)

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
		if req.Required == nil || *req.Required {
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

// ResolveValidationCommands expands ValidatorProfiles from the Playbook and
// Repository, appends explicit Repository.spec.validator.command entries, and
// deduplicates while preserving order.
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
	if pb != nil && pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil {
		expandProfiles(pb.Spec.Requires.Validator.Profiles)
	}
	if repo != nil && repo.Spec.Validator != nil {
		expandProfiles(repo.Spec.Validator.Profiles)
		for _, c := range repo.Spec.Validator.Command {
			appendUnique(c)
		}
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
	K8sReader     client.Reader
	ForgeFactory  forge.Factory
	ClientFactory GitHubClientFactory
	Metrics       *observability.Metrics
	HTTPClient    *http.Client
	Now           func() time.Time
	Attribution   *forge.Attribution
}

// GitHubPRSink is an alias for ForgePRSink.
type GitHubPRSink = ForgePRSink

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
	syncReq := forge.SyncPRRequest{
		Owner:           ef.Owner,
		Repo:            ef.Repo,
		DefaultBranch:   ef.DefaultBranch,
		BranchPrefix:    ef.BranchPrefix,
		PolicyName:      req.Automation.Name,
		DedupeKey:       req.Run.Spec.DedupeKey,
		RunID:           resolveRunID(req.Run),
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
	if s.ClientFactory != nil && repo.Spec.EffectiveForge().Provider == faberv1beta1.ForgeProviderGitHub {
		gh, err := s.ClientFactory(ctx, repo)
		if err != nil {
			return nil, err
		}
		ef := repo.Spec.EffectiveForge()
		return github.NewWithClient(gh, ef.Owner, ef.Repo, ef.DefaultBranch, ef.BranchPrefix, s.Now)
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
	if tier1Cfg.templateName == "" && r.SandboxFactory == nil {
		return nil, errors.New("sandbox enabled but no sandboxTemplateRef configured on Repository")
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
	if repo != nil && (r.ForgeFactory != nil || r.GitHubClientFactory != nil || forge.HasCredentials(repo)) {
		drv, err := r.buildForge(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("init forge client for repo bundle: %w", err)
		}

		ef := repo.Spec.EffectiveForge()
		branch := ef.DefaultBranch
		historyPaths := extractHistoryPaths(inputRaw)

		bundleStart := time.Now()
		if fbBranch := extractPRFeedbackBranch(repo, run, inputRaw); fbBranch != "" {
			fetched, branchErr := drv.FetchRepoBundle(ctx, fbBranch, historyPaths)
			if branchErr == nil {
				bundle = fetched
				branch = fbBranch
			} else if logger != nil {
				logger.Warn("fetch PR feedback branch bundle failed, falling back to default branch",
					slog.String("run_id", runID),
					slog.String("branch", fbBranch),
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
			return nil, fmt.Errorf("fetch repository bundle: %w", errBundle)
		}
	}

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
		return r.SandboxFactory(ctx, buildReq)
	}
	if r.DynamicClient == nil {
		return nil, errors.New("controller: dynamic Kubernetes client is required for agent-sandbox execution")
	}
	return sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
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
}

func (r *AutomationRunReconciler) buildForge(ctx context.Context, repo *faberv1beta1.Repository) (forge.Forge, error) {
	if r.ForgeFactory != nil {
		return r.ForgeFactory(ctx, repo)
	}
	if r.GitHubClientFactory != nil && repo.Spec.EffectiveForge().Provider == faberv1beta1.ForgeProviderGitHub {
		gh, err := r.GitHubClientFactory(ctx, repo)
		if err != nil {
			return nil, err
		}
		ef := repo.Spec.EffectiveForge()
		return github.NewWithClient(gh, ef.Owner, ef.Repo, ef.DefaultBranch, ef.BranchPrefix, r.Now)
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
