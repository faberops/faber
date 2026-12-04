package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/observability"
)

const (
	defaultSandboxTimeout = 5 * time.Minute
	defaultReadyTimeout   = 2 * time.Minute
	defaultPollInterval   = 500 * time.Millisecond
)

var (
	// SandboxClaimGVR identifies extensions.agents.x-k8s.io/v1beta1 SandboxClaim.
	SandboxClaimGVR = schema.GroupVersionResource{
		Group:    "extensions.agents.x-k8s.io",
		Version:  "v1beta1",
		Resource: "sandboxclaims",
	}
	// SandboxGVR identifies agents.x-k8s.io/v1beta1 Sandbox.
	SandboxGVR = schema.GroupVersionResource{
		Group:    "agents.x-k8s.io",
		Version:  "v1beta1",
		Resource: "sandboxes",
	}
)

// EndpointResolver maps a Kubernetes Sandbox ServiceFQDN and ports to HTTP and
// gRPC dial addresses. Production uses ConnectivityInClusterService directly.
type EndpointResolver func(serviceFQDN string, httpPort, grpcPort int) (httpBaseURL, grpcTarget string)

// ExecObserver receives each command executed inside the sandbox (for store step recording).
type ExecObserver func(ctx context.Context, command []string, res *ExecResult, dur time.Duration)

// FileChange captures one added, modified or deleted repository file extracted from a sandbox.
type FileChange struct {
	Path       string `json:"path"`
	Content    []byte `json:"content,omitempty"`
	OldContent []byte `json:"oldContent,omitempty"`
	IsNew      bool   `json:"isNew,omitempty"`
	IsDeleted  bool   `json:"isDeleted,omitempty"`
	IsSymlink  bool   `json:"isSymlink,omitempty"`
	Mode       string `json:"mode,omitempty"`
}

// DiffResult summarizes all filesystem modifications produced inside a sandbox.
type DiffResult struct {
	Additions    []FileChange `json:"additions,omitempty"`
	Deletions    []FileChange `json:"deletions,omitempty"`
	UnifiedDiff  string       `json:"unifiedDiff,omitempty"`
	ChangedFiles int          `json:"changedFiles,omitempty"`
	ChangedLines int          `json:"changedLines,omitempty"`
	Symlinks     []string     `json:"symlinks,omitempty"`
}

// ValidationCommandResult holds the output of one offline validation command.
type ValidationCommandResult struct {
	Command  string `json:"command"`
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	Duration string `json:"duration"`
}

// ValidationResult aggregates offline validation commands run inside a sandbox.
type ValidationResult struct {
	Passed   bool                      `json:"passed"`
	Commands []ValidationCommandResult `json:"commands"`
	Log      string                    `json:"log"`
}

// Tier1Session extends runner.SandboxSession with offline validation and diff extraction.
type Tier1Session interface {
	runner.SandboxSession
	RunValidation(ctx context.Context, commands []string) (*ValidationResult, error)
	ExtractDiff(ctx context.Context) (*DiffResult, error)
	SetOutcome(outcome string)
}

// AgentSandboxConfig configures AgentSandboxProvider for kubernetes-sigs/agent-sandbox v1.0.12 (v1beta1).
type AgentSandboxConfig struct {
	DynamicClient    dynamic.Interface
	Namespace        string
	TemplateName     string
	PolicyName       string
	WorkspaceDir     string
	Timeout          time.Duration
	ReadyTimeout     time.Duration
	PollInterval     time.Duration
	HTTPPort         int
	GRPCPort         int
	RepoBundle       *RepoBundle
	EndpointResolver EndpointResolver
	Metrics          *observability.Metrics
	Logger           *slog.Logger
	OnExec           ExecObserver
	Now              func() time.Time
}

// AgentSandboxProvider provisions ephemeral v1beta1 agent-sandbox pods and connects
// directly to sandboxd over ConnectivityInClusterService (no sandbox-router pod).
type AgentSandboxProvider struct {
	cfg AgentSandboxConfig
}

// NewAgentSandboxProvider constructs an AgentSandboxProvider.
func NewAgentSandboxProvider(cfg AgentSandboxConfig) (*AgentSandboxProvider, error) {
	if cfg.DynamicClient == nil {
		return nil, errors.New("sandbox: DynamicClient is required")
	}
	if strings.TrimSpace(cfg.Namespace) == "" {
		return nil, errors.New("sandbox: Namespace is required")
	}
	if strings.TrimSpace(cfg.TemplateName) == "" {
		return nil, errors.New("sandbox: TemplateName is required")
	}
	cfg.WorkspaceDir = strings.Trim(strings.TrimSpace(cfg.WorkspaceDir), "/")
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultSandboxTimeout
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.HTTPPort <= 0 {
		cfg.HTTPPort = DefaultHTTPPort
	}
	if cfg.GRPCPort <= 0 {
		cfg.GRPCPort = DefaultGRPCPort
	}
	if cfg.EndpointResolver == nil {
		cfg.EndpointResolver = func(serviceFQDN string, httpPort, grpcPort int) (string, string) {
			return fmt.Sprintf("http://%s:%d", serviceFQDN, httpPort), fmt.Sprintf("%s:%d", serviceFQDN, grpcPort)
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &AgentSandboxProvider{cfg: cfg}, nil
}

// Acquire creates a v1beta1 SandboxClaim, waits for the backing Sandbox ServiceFQDN
// and sandboxd /v1/health readiness, injects the repository archive and offline git
// history into /workspace, and returns a live Session. On any setup error the
// SandboxClaim is deleted immediately.
func (p *AgentSandboxProvider) Acquire(ctx context.Context, runID string) (runner.SandboxSession, error) {
	startedAt := p.cfg.Now()
	claimName := makeClaimName(runID)

	prepared, err := PrepareRepoBundle(p.cfg.RepoBundle)
	if err != nil {
		p.observeDuration("acquire_failed", p.cfg.Now().Sub(startedAt))
		return nil, err
	}

	if err := p.createClaim(ctx, claimName, startedAt); err != nil {
		p.observeDuration("acquire_failed", p.cfg.Now().Sub(startedAt))
		return nil, err
	}
	p.cfg.Logger.Info("tier1 sandbox claim created",
		slog.String("run_id", runID),
		slog.String("policy", p.cfg.PolicyName),
		slog.String("namespace", p.cfg.Namespace),
		slog.String("template", p.cfg.TemplateName),
		slog.String("claim_name", claimName),
		slog.Int64("duration_ms", p.cfg.Now().Sub(startedAt).Milliseconds()),
	)

	cleanupOnErr := func(outcome string, cause error) (runner.SandboxSession, error) {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if delErr := p.deleteClaim(delCtx, claimName); delErr != nil {
			p.cfg.Logger.Warn("cleanup SandboxClaim failed", slog.String("claim", claimName), slog.Any("error", delErr))
		}
		dur := p.cfg.Now().Sub(startedAt)
		p.observeDuration(outcome, dur)
		p.cfg.Logger.Info("tier1 sandbox claim closed",
			slog.String("run_id", runID),
			slog.String("policy", p.cfg.PolicyName),
			slog.String("claim_name", claimName),
			slog.String("outcome", outcome),
			slog.Int64("duration_ms", dur.Milliseconds()),
		)
		return nil, cause
	}

	sandboxName, serviceFQDN, err := p.waitForClaimReady(ctx, claimName)
	if err != nil {
		return cleanupOnErr("ready_timeout", err)
	}

	httpBase, grpcTarget := p.cfg.EndpointResolver(serviceFQDN, p.cfg.HTTPPort, p.cfg.GRPCPort)
	client, err := NewSandboxdClient(SandboxdClientConfig{
		HTTPBaseURL: httpBase,
		GRPCTarget:  grpcTarget,
	})
	if err != nil {
		return cleanupOnErr("connect_failed", err)
	}

	if err := p.waitForHealth(ctx, client); err != nil {
		if closeErr := client.Close(); closeErr != nil {
			p.cfg.Logger.Warn("close unhealthy sandboxd client failed", slog.Any("error", closeErr))
		}
		return cleanupOnErr("health_failed", err)
	}

	sess := &Session{
		provider:     p,
		runID:        runID,
		claimName:    claimName,
		sandboxName:  sandboxName,
		serviceFQDN:  serviceFQDN,
		workspaceDir: p.cfg.WorkspaceDir,
		client:       client,
		baseFiles:    prepared.BaseFiles,
		startedAt:    startedAt,
		outcome:      "completed",
	}

	if len(prepared.TarGz) > 0 {
		if err := client.ExtractTar(ctx, sess.workspaceDir, prepared.TarGz); err != nil {
			if closeErr := sess.Close(context.WithoutCancel(ctx)); closeErr != nil {
				p.cfg.Logger.Warn("close sandbox after archive inject failure", slog.Any("error", closeErr))
			}
			return nil, fmt.Errorf("sandbox: inject repository archive: %w", err)
		}
		if err := sess.initOfflineGit(ctx, prepared.HasGitDir, p.cfg.RepoBundle); err != nil {
			if closeErr := sess.Close(context.WithoutCancel(ctx)); closeErr != nil {
				p.cfg.Logger.Warn("close sandbox after git init failure", slog.Any("error", closeErr))
			}
			return nil, fmt.Errorf("sandbox: initialize offline git workspace: %w", err)
		}
	}

	if len(prepared.ContextTarGz) > 0 {
		if err := client.ExtractTar(ctx, sess.workspaceDir, prepared.ContextTarGz); err != nil {
			if closeErr := sess.Close(context.WithoutCancel(ctx)); closeErr != nil {
				p.cfg.Logger.Warn("close sandbox after context archive inject failure", slog.Any("error", closeErr))
			}
			return nil, fmt.Errorf("sandbox: inject read-only context archive: %w", err)
		}
		if err := sess.lockReadOnlyContextDir(ctx); err != nil {
			if closeErr := sess.Close(context.WithoutCancel(ctx)); closeErr != nil {
				p.cfg.Logger.Warn("close sandbox after context lock failure", slog.Any("error", closeErr))
			}
			return nil, fmt.Errorf("sandbox: protect read-only context directory: %w", err)
		}
	}

	p.cfg.Logger.Info("tier1 sandbox claim ready",
		slog.String("run_id", runID),
		slog.String("policy", p.cfg.PolicyName),
		slog.String("claim_name", claimName),
		slog.String("sandbox_name", sandboxName),
		slog.Int64("duration_ms", p.cfg.Now().Sub(startedAt).Milliseconds()),
	)

	return sess, nil
}

func (p *AgentSandboxProvider) createClaim(ctx context.Context, claimName string, now time.Time) error {
	shutdownTime := now.UTC().Add(p.cfg.Timeout).Format(time.RFC3339)
	claim := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": SandboxClaimGVR.Group + "/" + SandboxClaimGVR.Version,
			"kind":       "SandboxClaim",
			"metadata": map[string]any{
				"name":      claimName,
				"namespace": p.cfg.Namespace,
				"labels": map[string]any{
					"app.kubernetes.io/managed-by": "faber",
					"faberops.dev/policy":          sanitizeLabelValue(p.cfg.PolicyName),
				},
			},
			"spec": map[string]any{
				"warmPoolRef": map[string]any{
					"name": p.cfg.TemplateName,
				},
				"lifecycle": map[string]any{
					"shutdownTime":   shutdownTime,
					"shutdownPolicy": "Delete",
				},
			},
		},
	}

	_, err := p.cfg.DynamicClient.Resource(SandboxClaimGVR).Namespace(p.cfg.Namespace).Create(ctx, claim, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("sandbox: create v1beta1 SandboxClaim %s/%s: %w", p.cfg.Namespace, claimName, err)
	}
	return nil
}

func (p *AgentSandboxProvider) deleteClaim(ctx context.Context, claimName string) error {
	err := p.cfg.DynamicClient.Resource(SandboxClaimGVR).Namespace(p.cfg.Namespace).Delete(ctx, claimName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("sandbox: delete v1beta1 SandboxClaim %s/%s: %w", p.cfg.Namespace, claimName, err)
	}
	return nil
}

func (p *AgentSandboxProvider) waitForClaimReady(ctx context.Context, claimName string) (sandboxName, serviceFQDN string, err error) {
	waitCtx, cancel := context.WithTimeout(ctx, p.cfg.ReadyTimeout)
	defer cancel()

	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()

	for {
		sbName, fqdn, ready, pollErr := p.inspectClaimAndSandbox(waitCtx, claimName)
		if pollErr != nil {
			return "", "", pollErr
		}
		if ready && fqdn != "" {
			return sbName, fqdn, nil
		}

		select {
		case <-waitCtx.Done():
			return "", "", fmt.Errorf("sandbox: timed out waiting for SandboxClaim %s/%s readiness: %w", p.cfg.Namespace, claimName, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (p *AgentSandboxProvider) inspectClaimAndSandbox(ctx context.Context, claimName string) (sandboxName, serviceFQDN string, ready bool, err error) {
	claimObj, err := p.cfg.DynamicClient.Resource(SandboxClaimGVR).Namespace(p.cfg.Namespace).Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		return "", "", false, fmt.Errorf("sandbox: get SandboxClaim %s/%s: %w", p.cfg.Namespace, claimName, err)
	}

	claimReady := hasReadyCondition(claimObj.Object)
	if name, found, nErr := unstructured.NestedString(claimObj.Object, "status", "sandbox", "name"); nErr == nil && found {
		sandboxName = name
	}
	if fqdn, found, nErr := unstructured.NestedString(claimObj.Object, "status", "sandbox", "serviceFQDN"); nErr == nil && found {
		serviceFQDN = fqdn
	}

	if claimReady && serviceFQDN != "" {
		return sandboxName, serviceFQDN, true, nil
	}

	// Fall back to inspecting the bound agents.x-k8s.io/v1beta1 Sandbox when
	// SandboxClaim.status.sandbox.serviceFQDN lags by a reconcile.
	if sandboxName != "" {
		sbObj, sbErr := p.cfg.DynamicClient.Resource(SandboxGVR).Namespace(p.cfg.Namespace).Get(ctx, sandboxName, metav1.GetOptions{})
		if sbErr != nil {
			if apierrors.IsNotFound(sbErr) {
				return sandboxName, "", false, nil
			}
			return "", "", false, fmt.Errorf("sandbox: get v1beta1 Sandbox %s/%s: %w", p.cfg.Namespace, sandboxName, sbErr)
		}
		sbReady := hasReadyCondition(sbObj.Object)
		if sbFQDN, found, nErr := unstructured.NestedString(sbObj.Object, "status", "serviceFQDN"); nErr == nil && found && sbFQDN != "" {
			serviceFQDN = sbFQDN
		}
		if (claimReady || sbReady) && serviceFQDN != "" {
			return sandboxName, serviceFQDN, true, nil
		}
	}

	return sandboxName, serviceFQDN, false, nil
}

func (p *AgentSandboxProvider) waitForHealth(ctx context.Context, client SandboxClient) error {
	waitCtx, cancel := context.WithTimeout(ctx, p.cfg.ReadyTimeout)
	defer cancel()

	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()

	var lastErr error
	for {
		if err := client.Health(waitCtx); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("sandbox: sandboxd health check failed: %w (last error: %w)", waitCtx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

func (p *AgentSandboxProvider) observeDuration(outcome string, dur time.Duration) {
	if p.cfg.Metrics != nil && p.cfg.PolicyName != "" {
		p.cfg.Metrics.ObserveSandboxDuration(p.cfg.PolicyName, outcome, dur)
	}
}

// Session represents one active ephemeral sandbox bound to an AutomationRun.
type Session struct {
	provider     *AgentSandboxProvider
	runID        string
	claimName    string
	sandboxName  string
	serviceFQDN  string
	workspaceDir string
	client       SandboxClient
	baseFiles    map[string][]byte
	startedAt    time.Time

	// Optional backend hooks used by non-AgentSandbox providers (for example OpenShell).
	timeout   time.Duration
	onExec    ExecObserver
	onClose   func(ctx context.Context, outcome string, dur time.Duration) error
	nowFn     func() time.Time

	mu        sync.Mutex
	outcome   string
	closeOnce sync.Once
	closeErr  error
}

// ClaimName returns the Kubernetes v1beta1 SandboxClaim name.
func (s *Session) ClaimName() string { return s.claimName }

// SandboxName returns the backing Kubernetes v1beta1 Sandbox name.
func (s *Session) SandboxName() string { return s.sandboxName }

// ServiceFQDN returns the in-cluster headless Service FQDN of the sandbox.
func (s *Session) ServiceFQDN() string { return s.serviceFQDN }

// Tools returns the narrow sandbox tools exposed to internal/engine/runner.
func (s *Session) Tools() []runner.Tool { return s.buildTools() }

// SetOutcome sets the outcome label recorded on faber_sandbox_duration_seconds at Close.
func (s *Session) SetOutcome(outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(outcome) != "" {
		s.outcome = outcome
	}
}

// ReadWorkspaceFile reads raw bytes of a repository-relative file inside the sandbox workspace.
func (s *Session) ReadWorkspaceFile(ctx context.Context, relPath string) ([]byte, error) {
	rel, err := sanitizeRepoRelPath(relPath)
	if err != nil {
		return nil, err
	}
	return s.client.ReadFile(ctx, s.workspacePath(rel))
}

// WriteWorkspaceFile writes raw bytes to a repository-relative file inside the sandbox workspace.
func (s *Session) WriteWorkspaceFile(ctx context.Context, relPath string, content []byte) error {
	rel, err := sanitizeRepoRelPath(relPath)
	if err != nil {
		return err
	}
	if rel == FaberContextDir || strings.HasPrefix(rel, FaberContextDir+"/") {
		return errors.New("sandbox: .faber-context is read-only")
	}
	return s.client.WriteFile(ctx, s.workspacePath(rel), content)
}

// Close closes the sandboxd transport, deletes the v1beta1 SandboxClaim and records
// faber_sandbox_duration_seconds. Close is idempotent and always attempts claim deletion.
func (s *Session) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		var errs []error
		if s.client != nil {
			if err := s.client.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if s.provider != nil && s.claimName != "" {
			if err := s.provider.deleteClaim(ctx, s.claimName); err != nil {
				errs = append(errs, err)
			}
		}
		s.mu.Lock()
		outcome := s.outcome
		s.mu.Unlock()
		if s.provider != nil {
			dur := s.provider.cfg.Now().Sub(s.startedAt)
			s.provider.observeDuration(outcome, dur)
			s.provider.cfg.Logger.Info("tier1 sandbox claim closed",
				slog.String("run_id", s.runID),
				slog.String("policy", s.provider.cfg.PolicyName),
				slog.String("claim_name", s.claimName),
				slog.String("outcome", outcome),
				slog.Int64("duration_ms", dur.Milliseconds()),
			)
		} else if s.onClose != nil {
			nowFn := s.nowFn
			if nowFn == nil {
				nowFn = time.Now
			}
			dur := nowFn().Sub(s.startedAt)
			if err := s.onClose(ctx, outcome, dur); err != nil {
				errs = append(errs, err)
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// RunValidation executes all configured offline validation commands inside /workspace.
// Validation passes only when every command exits with status 0. When commands is
// empty, Commands is empty and policy.Evaluate rejects the result whenever
// requireValidation is true (preventing vacuous validation passes).
func (s *Session) RunValidation(ctx context.Context, commands []string) (*ValidationResult, error) {
	res := &ValidationResult{
		Passed:   true,
		Commands: make([]ValidationCommandResult, 0, len(commands)),
	}
	var logBuf strings.Builder
	for _, rawCmd := range commands {
		cmdStr := strings.TrimSpace(rawCmd)
		if cmdStr == "" {
			continue
		}
		timeout := defaultSandboxTimeout
		if s.provider != nil && s.provider.cfg.Timeout > 0 {
			timeout = s.provider.cfg.Timeout
		} else if s.timeout > 0 {
			timeout = s.timeout
		}
		execRes, err := s.execAndRecord(ctx, ExecRequest{
			Command: []string{"sh", "-c", cmdStr},
			Cwd:     s.processCwd(""),
			Timeout: timeout,
		})
		if err != nil {
			res.Passed = false
			res.Commands = append(res.Commands, ValidationCommandResult{
				Command:  cmdStr,
				ExitCode: -1,
				Stderr:   err.Error(),
			})
			fmt.Fprintf(&logBuf, "$ %s\nERROR: %v\n\n", cmdStr, err)
			res.Log = logBuf.String()
			return res, err
		}
		res.Commands = append(res.Commands, ValidationCommandResult{
			Command:  cmdStr,
			ExitCode: execRes.ExitCode,
			Stdout:   execRes.Stdout,
			Stderr:   execRes.Stderr,
			Duration: execRes.Duration.Round(time.Millisecond).String(),
		})
		fmt.Fprintf(&logBuf, "$ %s\nexit_code: %d\n", cmdStr, execRes.ExitCode)
		if execRes.Stdout != "" {
			logBuf.WriteString(execRes.Stdout)
			if !strings.HasSuffix(execRes.Stdout, "\n") {
				logBuf.WriteByte('\n')
			}
		}
		if execRes.Stderr != "" {
			logBuf.WriteString(execRes.Stderr)
			if !strings.HasSuffix(execRes.Stderr, "\n") {
				logBuf.WriteByte('\n')
			}
		}
		logBuf.WriteByte('\n')
		if execRes.ExitCode != 0 {
			res.Passed = false
		}
	}
	res.Log = logBuf.String()
	return res, nil
}

// ExtractDiff inspects the sandbox workspace against the operator-held baseline
// and returns file additions, deletions, unified diff, changed line count and
// any symlinks present in the workspace. It never trusts in-sandbox git state.
func (s *Session) ExtractDiff(ctx context.Context) (*DiffResult, error) {
	diffRes := &DiffResult{}

	// 1. Detect symlinks anywhere in /workspace (excluding .git) so policy gates can
	//    unconditionally reject symlink escapes. Fail closed if traversal fails.
	symlinkSet := make(map[string]struct{})
	findRes, findErr := s.client.Exec(ctx, ExecRequest{
		Command: []string{"sh", "-c", `find . -path './.git' -prune -o -type l -print`},
		Cwd:     s.processCwd(""),
		Timeout: 15 * time.Second,
	})
	if findRes != nil && strings.TrimSpace(findRes.Stdout) != "" {
		for _, line := range strings.Split(strings.TrimSpace(findRes.Stdout), "\n") {
			p := normalizeRelDiffPath(line)
			if p == "" || p == "." || p == ".git" || strings.HasPrefix(p, ".git/") {
				continue
			}
			symlinkSet[p] = struct{}{}
		}
	}
	if findErr != nil {
		return nil, fmt.Errorf("sandbox: symlink scan failed: %w", findErr)
	}
	if findRes.ExitCode != 0 {
		return nil, fmt.Errorf("sandbox: symlink scan failed (exit %d): %s", findRes.ExitCode, strings.TrimSpace(findRes.Stderr))
	}

	// 2. Compute diff strictly operator-side against s.baseFiles using sandboxd
	//    file listing and file reads so in-sandbox .git tampering cannot hide edits.
	if err := s.populateDiffFromListing(ctx, symlinkSet, diffRes); err != nil {
		return nil, err
	}
	return diffRes, nil
}

func normalizeRelDiffPath(raw string) string {
	p := strings.TrimSpace(raw)
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimPrefix(p, "/")
	return p
}

func isEntrySymlink(e FileEntry) bool {
	t := strings.ToLower(strings.TrimSpace(e.Type))
	if t == "symlink" || t == "link" {
		return true
	}
	m := strings.TrimSpace(e.Mode)
	return strings.HasPrefix(m, "l") || strings.HasPrefix(m, "L")
}

func (s *Session) populateDiffFromListing(ctx context.Context, symlinkSet map[string]struct{}, out *DiffResult) error {
	entries, err := s.client.ListFiles(ctx, s.workspaceDir, true)
	if err != nil {
		return fmt.Errorf("sandbox: list workspace files for diff: %w", err)
	}

	type normalizedEntry struct {
		rel   string
		entry FileEntry
	}
	normEntries := make([]normalizedEntry, 0, len(entries))
	for _, e := range entries {
		rel := normalizeRelDiffPath(e.Name)
		if rel == "" || rel == "." || rel == ".git" || strings.HasPrefix(rel, ".git/") {
			continue
		}
		normEntries = append(normEntries, normalizedEntry{rel: rel, entry: e})
	}
	sort.Slice(normEntries, func(i, j int) bool { return normEntries[i].rel < normEntries[j].rel })

	seen := make(map[string]struct{}, len(normEntries))
	var unified strings.Builder

	for _, item := range normEntries {
		rel := item.rel
		e := item.entry
		_, inFindSet := symlinkSet[rel]
		isSymlink := inFindSet || isEntrySymlink(e)
		if isSymlink {
			symlinkSet[rel] = struct{}{}
			seen[rel] = struct{}{}
			oldContent, existed := s.baseFiles[rel]
			out.Additions = append(out.Additions, FileChange{
				Path:       rel,
				OldContent: oldContent,
				IsNew:      !existed,
				IsSymlink:  true,
				Mode:       e.Mode,
			})
			continue
		}
		if rel == FaberContextDir || strings.HasPrefix(rel, FaberContextDir+"/") {
			continue
		}
		if e.Type != "file" {
			continue
		}
		seen[rel] = struct{}{}
		content, readErr := s.client.ReadFile(ctx, s.workspacePath(rel))
		if readErr != nil {
			return fmt.Errorf("sandbox: read file %q during diff: %w", rel, readErr)
		}
		oldContent, existed := s.baseFiles[rel]
		if existed && bytes.Equal(oldContent, content) {
			continue
		}
		out.Additions = append(out.Additions, FileChange{
			Path:       rel,
			Content:    content,
			OldContent: oldContent,
			IsNew:      !existed,
			IsSymlink:  false,
			Mode:       e.Mode,
		})
		unified.WriteString(formatUnifiedDiff(rel, oldContent, content, !existed))
	}

	// Ensure any symlink discovered by find but omitted from ListFiles (for example
	// a broken symlink or directory symlink) is still reported in Additions and Symlinks.
	extraSymlinks := make([]string, 0, len(symlinkSet))
	for p := range symlinkSet {
		if _, ok := seen[p]; !ok {
			extraSymlinks = append(extraSymlinks, p)
		}
	}
	sort.Strings(extraSymlinks)
	for _, p := range extraSymlinks {
		seen[p] = struct{}{}
		oldContent, existed := s.baseFiles[p]
		out.Additions = append(out.Additions, FileChange{
			Path:       p,
			OldContent: oldContent,
			IsNew:      !existed,
			IsSymlink:  true,
		})
	}

	out.Symlinks = make([]string, 0, len(symlinkSet))
	for p := range symlinkSet {
		out.Symlinks = append(out.Symlinks, p)
	}
	sort.Strings(out.Symlinks)

	var delPaths []string
	for p := range s.baseFiles {
		if _, ok := seen[p]; !ok {
			delPaths = append(delPaths, p)
		}
	}
	sort.Strings(delPaths)
	for _, p := range delPaths {
		out.Deletions = append(out.Deletions, FileChange{
			Path:       p,
			OldContent: s.baseFiles[p],
			IsDeleted:  true,
		})
		unified.WriteString(formatDeletedFileUnifiedDiff(p, s.baseFiles[p]))
	}

	sort.Slice(out.Additions, func(i, j int) bool { return out.Additions[i].Path < out.Additions[j].Path })
	out.UnifiedDiff = unified.String()
	out.ChangedFiles = len(out.Additions) + len(out.Deletions)
	out.ChangedLines = countUnifiedDiffLines(out.UnifiedDiff)
	return nil
}

// initOfflineGit sets up a local offline git repository inside /workspace so
// Layer 2 git log and git diff work with zero credentials and zero egress.
func (s *Session) initOfflineGit(ctx context.Context, hasGitDir bool, bundle *RepoBundle) error {
	if hasGitDir {
		return nil
	}
	var script strings.Builder
	branch := "main"
	if bundle != nil && strings.TrimSpace(bundle.DefaultBranch) != "" {
		branch = shellQuote(strings.TrimSpace(bundle.DefaultBranch))
	}
	script.WriteString("set -e\n")
	// Kubernetes emptyDir volumes mount owned by root while sandboxd runs as
	// non-root uid 1000, so mark the workspace safe before running git commands.
	// Skip writing $HOME/.gitconfig when HOME equals the workspace directory so
	// offline git setup never leaves an untracked .gitconfig file in /workspace.
	script.WriteString("if [ \"$HOME\" != \"$(pwd)\" ]; then git config --global --add safe.directory \"$(pwd)\" 2>/dev/null || true; fi\n")
	fmt.Fprintf(&script, "git -c safe.directory=\"$(pwd)\" init -q -b %s 2>/dev/null || (git -c safe.directory=\"$(pwd)\" init -q && git -c safe.directory=\"$(pwd)\" symbolic-ref HEAD refs/heads/%s)\n", branch, branch)
	script.WriteString("git config user.name 'faber-sandbox'\n")
	script.WriteString("git config user.email 'faber-sandbox@local'\n")

	// Replay recent commit rationale (oldest to newest) before the baseline
	// tree commit so `git log -n 10 -- <path>` surfaces Layer 2 commit history
	// offline inside the sandbox.
	if bundle != nil && len(bundle.RecentCommits) > 0 {
		// Reconstruct oldest-first order (GitHub returns newest-first).
		for i := len(bundle.RecentCommits) - 1; i >= 0; i-- {
			c := bundle.RecentCommits[i]
			msg := strings.TrimSpace(c.Message)
			if msg == "" {
				continue
			}
			author := strings.TrimSpace(c.Author)
			if author == "" {
				author = "faber-history <history@local>"
			} else if !strings.Contains(author, "<") {
				author += " <history@local>"
			}
			// Touch referenced paths via an empty marker commit or stage only
			// referenced existing files if present, so git log -- <path> matches.
			for _, f := range c.Files {
				if clean, err := sanitizeRepoRelPath(f); err == nil {
					fmt.Fprintf(&script, "if [ -f %s ]; then git add -f %s; fi\n", shellQuote(clean), shellQuote(clean))
				}
			}
			envPrefix := ""
			if strings.TrimSpace(c.Date) != "" {
				envPrefix = fmt.Sprintf("GIT_AUTHOR_DATE=%s GIT_COMMITTER_DATE=%s ", shellQuote(c.Date), shellQuote(c.Date))
			}
			fmt.Fprintf(&script, "%sgit commit -q --allow-empty --author=%s -m %s\n",
				envPrefix, shellQuote(author), shellQuote(msg))
		}
	}

	baseMsg := "faber baseline snapshot"
	if bundle != nil && strings.TrimSpace(bundle.BaseCommitSHA) != "" {
		baseMsg = fmt.Sprintf("faber baseline snapshot (%s)", strings.TrimSpace(bundle.BaseCommitSHA))
	}
	script.WriteString("git add -A\n")
	fmt.Fprintf(&script, "git commit -q --allow-empty -m %s\n", shellQuote(baseMsg))

	res, err := s.client.Exec(ctx, ExecRequest{
		Command: []string{"sh", "-c", script.String()},
		Cwd:     s.processCwd(""),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("git init exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// lockReadOnlyContextDir adds .faber-context/ to offline git excludes and removes
// write permissions on mounted controller-fetched evidence files.
func (s *Session) lockReadOnlyContextDir(ctx context.Context) error {
	script := "if [ -d .git/info ]; then grep -qxF '.faber-context/' .git/info/exclude 2>/dev/null || printf '.faber-context/\\n' >> .git/info/exclude; fi\n" +
		"if [ -d .faber-context ]; then find .faber-context -type f -exec chmod 0444 {} + && chmod 0555 .faber-context; fi\n"
	res, err := s.client.Exec(ctx, ExecRequest{
		Command: []string{"sh", "-c", script},
		Cwd:     s.processCwd(""),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("lock read-only context dir exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (s *Session) execAndRecord(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	start := time.Now()
	res, err := s.client.Exec(ctx, req)
	dur := time.Since(start)
	execObs := s.onExec
	if execObs == nil && s.provider != nil {
		execObs = s.provider.cfg.OnExec
	}
	if execObs != nil {
		recRes := res
		if recRes == nil && err != nil {
			recRes = &ExecResult{ExitCode: -1, Stderr: err.Error(), Duration: dur}
		}
		execObs(ctx, req.Command, recRes, dur)
	}
	return res, err
}

func (s *Session) workspacePath(rel string) string {
	trimmed := strings.TrimPrefix(rel, "/")
	if s.workspaceDir == "" {
		return trimmed
	}
	if trimmed == "" {
		return s.workspaceDir
	}
	return s.workspaceDir + "/" + trimmed
}

func (s *Session) processCwd(rel string) string {
	trimmed := strings.Trim(strings.TrimSpace(rel), "/")
	switch {
	case s.workspaceDir == "" && trimmed == "":
		return ""
	case s.workspaceDir == "":
		return trimmed
	case trimmed == "":
		return s.workspaceDir
	default:
		return s.workspaceDir + "/" + trimmed
	}
}

func hasReadyCondition(obj map[string]any) bool {
	conds, found, err := unstructured.NestedSlice(obj, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, item := range conds {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if m["type"] == "Ready" && m["status"] == "True" {
			return true
		}
	}
	return false
}

func makeClaimName(runID string) string {
	var b strings.Builder
	b.WriteString("faber-")
	for _, r := range strings.ToLower(strings.TrimSpace(runID)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.TrimRight(b.String(), "-")
	if name == "faber" || name == "" {
		name = fmt.Sprintf("faber-%d", time.Now().UTC().UnixNano())
	}
	// Sandbox with spec.service=true enforces metadata.name <= 63 chars.
	if len(name) > 55 {
		name = strings.TrimRight(name[:55], "-")
	}
	return name
}

func sanitizeLabelValue(v string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(v)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_.")
	if len(out) > 63 {
		out = strings.TrimRight(out[:63], "-_.")
	}
	if out == "" {
		return "unknown"
	}
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
