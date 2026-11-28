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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/runner"
	"github.com/janpuc/faber/internal/engine/sandbox"
	"github.com/janpuc/faber/internal/gitops/github"
	"github.com/janpuc/faber/internal/observability"
	"github.com/janpuc/faber/internal/store"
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
	if len(sbCfg.ValidationCommands) > 0 {
		cfg.validationCommands = append([]string(nil), sbCfg.ValidationCommands...)
	} else if repo != nil && repo.Spec.Validation != nil && len(repo.Spec.Validation.Commands) > 0 {
		cfg.validationCommands = append([]string(nil), repo.Spec.Validation.Commands...)
	}
	if sbCfg.Timeout != nil && sbCfg.Timeout.Duration > 0 {
		cfg.timeout = sbCfg.Timeout.Duration
	} else if repo != nil && repo.Spec.Validation != nil && repo.Spec.Validation.Timeout != nil && repo.Spec.Validation.Timeout.Duration > 0 {
		cfg.timeout = repo.Spec.Validation.Timeout.Duration
	}
	return cfg
}

// GitHubPRSink implements PRSink using internal/gitops/github's signed GraphQL
// createCommitOnBranch PR workflow.
type GitHubPRSink struct {
	K8sReader     client.Reader
	ClientFactory GitHubClientFactory
	Metrics       *observability.Metrics
	HTTPClient    *http.Client
	Now           func() time.Time
}

// OpenOrUpdatePR creates or updates the single open pull request for the run's
// deterministic branch using a fresh 1-hour GitHub App installation token.
func (s *GitHubPRSink) OpenOrUpdatePR(ctx context.Context, req PRSinkRequest) (*faberv1alpha1.PullRequestStatus, error) {
	if req.Repository == nil || req.Policy == nil || req.Run == nil {
		return nil, errors.New("github pr sink: repository, policy and run are required")
	}

	ghClient, err := s.resolveClient(ctx, req.Repository)
	if err != nil {
		if s.Metrics != nil {
			s.Metrics.IncPR(req.Policy.Name, observability.PRActionFailed, false)
		}
		return nil, err
	}

	title, summary, rootCause, lesson, suggestedRule := parsePROutputFields(req.Output)
	if suggestedRule == "" {
		suggestedRule = req.Run.Status.SuggestedRule
	}

	syncRes, err := ghClient.SyncPullRequest(ctx, github.SyncPRRequest{
		Owner:           req.Repository.Spec.GitHub.Owner,
		Repo:            req.Repository.Spec.GitHub.Repo,
		DefaultBranch:   req.Repository.Spec.GitHub.DefaultBranch,
		BranchPrefix:    req.Repository.Spec.GitHub.BranchPrefix,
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
	})
	if err != nil {
		return nil, err
	}
	return syncRes.Status, nil
}

func (s *GitHubPRSink) resolveClient(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*github.Client, error) {
	if s.ClientFactory != nil {
		return s.ClientFactory(ctx, repo)
	}
	return newGitHubClientFromRepo(ctx, s.K8sReader, repo, s.HTTPClient, s.Metrics, s.Now)
}

func newGitHubClientFromRepo(
	ctx context.Context,
	reader client.Reader,
	repo *faberv1alpha1.GitOpsRepository,
	httpClient *http.Client,
	metrics *observability.Metrics,
	nowFn func() time.Time,
) (*github.Client, error) {
	if reader == nil {
		return nil, errors.New("controller: kubernetes reader is required to load GitHub App private key")
	}
	ref := repo.Spec.GitHub.PrivateKeySecretRef
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: ref.Name}, &sec); err != nil {
		return nil, fmt.Errorf("read GitHub App private key secret %s/%s: %w", repo.Namespace, ref.Name, err)
	}
	pemBytes, ok := sec.Data[ref.Key]
	if !ok || len(pemBytes) == 0 {
		return nil, fmt.Errorf("GitHub App secret %s/%s missing key %q", repo.Namespace, ref.Name, ref.Key)
	}
	return github.NewClient(github.ClientConfig{
		AppID:          repo.Spec.GitHub.AppID,
		InstallationID: repo.Spec.GitHub.InstallationID,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     repo.Spec.GitHub.APIBaseURL,
		HTTPClient:     httpClient,
		Metrics:        metrics,
		Now:            nowFn,
	})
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
	if repo != nil && (r.GitHubClientFactory != nil || repo.Spec.GitHub.PrivateKeySecretRef.Name != "") {
		ghClient, err := r.buildGitHubClient(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("init github client for sandbox bundle: %w", err)
		}
		historyPaths := extractHistoryPaths(inputRaw)
		fetchBranch := repo.Spec.GitHub.DefaultBranch
		if prBranch := extractPRFeedbackBranch(repo, run, inputRaw); prBranch != "" {
			fetched, branchErr := ghClient.FetchRepoBundle(
				ctx,
				repo.Spec.GitHub.Owner,
				repo.Spec.GitHub.Repo,
				prBranch,
				historyPaths,
			)
			if branchErr == nil {
				bundle = fetched
			} else if logger != nil {
				logger.Warn("fetch PR feedback branch bundle failed, falling back to default branch",
					slog.String("run_id", runID),
					slog.String("branch", prBranch),
					slog.String("default_branch", fetchBranch),
					slog.Any("error", branchErr),
				)
			}
		}
		if bundle == nil {
			fetched, err := ghClient.FetchRepoBundle(
				ctx,
				repo.Spec.GitHub.Owner,
				repo.Spec.GitHub.Repo,
				fetchBranch,
				historyPaths,
			)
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

func (r *RemediationRunReconciler) buildGitHubClient(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*github.Client, error) {
	if r.GitHubClientFactory != nil {
		return r.GitHubClientFactory(ctx, repo)
	}
	return newGitHubClientFromRepo(ctx, r.Client, repo, r.HTTPClient, r.Metrics, r.Now)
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
	prefix := strings.TrimSpace(repo.Spec.GitHub.BranchPrefix)
	if prefix == "" {
		prefix = "agent/"
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if !strings.HasPrefix(branch, prefix) {
		return ""
	}
	if err := github.ValidateTargetBranch(branch, repo.Spec.GitHub.DefaultBranch); err != nil {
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
