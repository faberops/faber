package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	openshellv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	openshelltypes "github.com/ai-openshell/sdk-go/openshell/v1/types"

	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/observability"
)

const (
	defaultOpenShellWorkspace = "default"
	defaultOpenShellWorkDir   = "/workspace"
	maxOpenShellSandboxName   = 19
)

func makeOpenShellSandboxName(runID string) string {
	raw := makeClaimName(runID)
	if len(raw) <= maxOpenShellSandboxName {
		return raw
	}
	sum := sha256.Sum256([]byte(runID))
	suffix := hex.EncodeToString(sum[:])[:6]
	// Reserve "-" + 6-char hash = 7 chars; max prefix length = 12.
	prefixMax := maxOpenShellSandboxName - len(suffix) - 1
	prefix := strings.TrimRight(raw[:prefixMax], "-")
	if prefix == "" {
		prefix = "faber"
	}
	return prefix + "-" + suffix
}

// OpenShellConfig configures OpenShellProvider for CNCF/NVIDIA OpenShell
// (github.com/ai-openshell/openshell) sandboxes with kernel-level Landlock
// enforcement, declarative egress allowlists and credential brokerage.
type OpenShellConfig struct {
	// Client injects an existing OpenShell SDK client (for example fake.NewClient()
	// in unit tests or a shared gateway connection). When nil, NewOpenShellProvider
	// dials GatewayAddress using AuthToken.
	Client openshellv1.ClientInterface
	// GatewayAddress is the gRPC address of the OpenShell gateway (for example
	// "openshell-gateway.openshell.svc.cluster.local:443"). Required when Client is nil.
	GatewayAddress string
	// AuthToken is an optional static bearer token for the OpenShell gateway.
	AuthToken string
	// TLS optionally configures TLS / mTLS client credentials for dialing
	// GatewayAddress (for example CAFile, CertFile and KeyFile from the
	// OpenShell gateway mTLS bundle).
	TLS *openshelltypes.TLSConfig
	// Workspace is the OpenShell workspace name (defaults to "default").
	Workspace string
	// TemplateName optionally creates sandboxes from a pre-registered OpenShell
	// workload template instead of an inline container spec.
	TemplateName string
	// Image is the validator container image (required unless TemplateName is set).
	Image string
	// RuntimeClassName optionally selects the Kubernetes runtimeClass (for example "gvisor").
	RuntimeClassName string
	// Providers lists OpenShell credential-brokerage provider names attached to
	// the sandbox so the workload never sees raw registry or API secrets.
	Providers []string
	// EgressAllowlist optionally lists approved outbound HTTPS hosts (for example
	// "registry.npmjs.org" or "registry.terraform.io:443"). When empty, an explicit
	// empty NetworkPolicies map installs default-deny egress.
	EgressAllowlist []string
	// Policy overrides the automatically generated Landlock + NetworkPolicy config.
	Policy *openshelltypes.SandboxPolicy
	// WorkspaceDir is the absolute path inside the sandbox where the repo is extracted
	// (defaults to "/workspace").
	WorkspaceDir string
	// PolicyName is the Faber Automation/Playbook name used for metrics and logs.
	PolicyName string
	// Timeout caps per-command validation execution inside the sandbox.
	Timeout time.Duration
	// ReadyTimeout caps waiting for the OpenShell sandbox to reach Ready phase.
	ReadyTimeout time.Duration
	// RepoBundle supplies the repository archive and read-only .faber-context/ files.
	RepoBundle *RepoBundle
	// Metrics records faber_sandbox_duration_seconds when non-nil.
	Metrics *observability.Metrics
	// Logger receives structured sandbox lifecycle logs.
	Logger *slog.Logger
	// OnExec observes every command executed inside the sandbox.
	OnExec ExecObserver
	// Now overrides time.Now for deterministic testing.
	Now func() time.Time
}

// RuntimeMetadata describes sandbox runtime isolation and network policy for
// structured run step telemetry and console visualization.
type RuntimeMetadata struct {
	Runtime         string   `json:"runtime"`
	Workspace       string   `json:"workspace,omitempty"`
	Image           string   `json:"image,omitempty"`
	EgressAllowlist []string `json:"egressAllowlist,omitempty"`
	Providers       []string `json:"providers,omitempty"`
	Landlock        bool     `json:"landlock,omitempty"`
}

// RuntimeMetadataProvider is optionally implemented by SandboxProviders to
// surface sandbox runtime, egress allowlist, and credential brokerage metadata.
type RuntimeMetadataProvider interface {
	RuntimeMetadata() RuntimeMetadata
}

// OpenShellProvider implements runner.SandboxProvider backed by CNCF/NVIDIA OpenShell.
type OpenShellProvider struct {
	cfg        OpenShellConfig
	client     openshellv1.ClientInterface
	ownsClient bool
}

// RuntimeMetadata returns the OpenShell isolation and egress configuration for this provider.
func (p *OpenShellProvider) RuntimeMetadata() RuntimeMetadata {
	return RuntimeMetadata{
		Runtime:         "openshell",
		Workspace:       p.cfg.Workspace,
		Image:           p.cfg.Image,
		EgressAllowlist: append([]string(nil), p.cfg.EgressAllowlist...),
		Providers:       append([]string(nil), p.cfg.Providers...),
		Landlock:        true,
	}
}

var _ runner.SandboxProvider = (*OpenShellProvider)(nil)

// NewOpenShellProvider constructs a validated OpenShellProvider.
func NewOpenShellProvider(cfg OpenShellConfig) (*OpenShellProvider, error) {
	if cfg.Client == nil && strings.TrimSpace(cfg.GatewayAddress) == "" {
		return nil, errors.New("sandbox(openshell): Client or GatewayAddress is required")
	}
	if strings.TrimSpace(cfg.Image) == "" && strings.TrimSpace(cfg.TemplateName) == "" {
		return nil, errors.New("sandbox(openshell): Image or TemplateName is required")
	}
	if strings.TrimSpace(cfg.Workspace) == "" {
		cfg.Workspace = defaultOpenShellWorkspace
	}
	cfg.WorkspaceDir = strings.TrimSpace(cfg.WorkspaceDir)
	if cfg.WorkspaceDir == "" {
		cfg.WorkspaceDir = defaultOpenShellWorkDir
	}
	if !strings.HasPrefix(cfg.WorkspaceDir, "/") {
		cfg.WorkspaceDir = "/" + cfg.WorkspaceDir
	}
	cfg.WorkspaceDir = strings.TrimRight(cfg.WorkspaceDir, "/")
	if cfg.WorkspaceDir == "" {
		cfg.WorkspaceDir = defaultOpenShellWorkDir
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultSandboxTimeout
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	client := cfg.Client
	ownsClient := false
	if client == nil {
		sdkCfg := openshellv1.Config{
			Address: strings.TrimSpace(cfg.GatewayAddress),
			TLS:     cfg.TLS,
		}
		if tok := strings.TrimSpace(cfg.AuthToken); tok != "" {
			sdkCfg.Auth = openshellv1.StaticToken(tok)
		}
		c, err := openshellv1.NewClient(sdkCfg)
		if err != nil {
			return nil, fmt.Errorf("sandbox(openshell): dial gateway %q: %w", cfg.GatewayAddress, err)
		}
		client = c
		ownsClient = true
	}

	return &OpenShellProvider{
		cfg:        cfg,
		client:     client,
		ownsClient: ownsClient,
	}, nil
}

// Close releases the underlying OpenShell gRPC client when owned by this provider.
func (p *OpenShellProvider) Close() error {
	if p.ownsClient && p.client != nil {
		return p.client.Close()
	}
	return nil
}

// BuildOpenShellPolicy constructs the default hardened OpenShell SandboxPolicy:
// Landlock filesystem confinement to the workspace plus either default-deny
// egress or an explicit HTTPS egress allowlist.
func BuildOpenShellPolicy(workspaceDir string, egressAllowlist []string) *openshelltypes.SandboxPolicy {
	wd := strings.TrimSpace(workspaceDir)
	if wd == "" {
		wd = defaultOpenShellWorkDir
	}
	netPolicies := make(map[string]openshelltypes.NetworkPolicyRule)
	var endpoints []openshelltypes.PolicyNetworkEndpoint
	for _, raw := range egressAllowlist {
		ep, ok := parseAllowlistEndpoint(raw)
		if ok {
			endpoints = append(endpoints, ep)
		}
	}
	if len(endpoints) > 0 {
		netPolicies["faber-egress-allowlist"] = openshelltypes.NetworkPolicyRule{
			Name:      "faber-egress-allowlist",
			Endpoints: endpoints,
			Binaries: []openshelltypes.PolicyNetworkBinary{
				{Path: "/usr/bin/*"},
				{Path: "/usr/local/bin/*"},
			},
		}
	}

	return &openshelltypes.SandboxPolicy{
		Filesystem: &openshelltypes.FilesystemPolicy{
			IncludeWorkdir: true,
			ReadOnly: []string{
				"/usr",
				"/lib",
				"/bin",
				"/etc",
				"/proc",
				"/var/log",
				"/dev/urandom",
			},
			ReadWrite: []string{wd, "/tmp", "/dev/null"},
		},
		Landlock: &openshelltypes.LandlockPolicy{
			Compatibility: "best_effort",
		},
		NetworkPolicies: netPolicies,
	}
}

func normalizeOpenShellProtocol(scheme string) string {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "", "https", "http", "rest":
		return "rest"
	case "ws", "wss", "websocket":
		return "websocket"
	case "tcp", "graphql", "sql", "json-rpc", "mcp":
		return strings.ToLower(strings.TrimSpace(scheme))
	default:
		return "rest"
	}
}

func parseAllowlistEndpoint(raw string) (openshelltypes.PolicyNetworkEndpoint, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return openshelltypes.PolicyNetworkEndpoint{}, false
	}
	protocol := "rest"
	var port uint32 = 443
	hostPort := trimmed
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || strings.TrimSpace(parsed.Hostname()) == "" {
			return openshelltypes.PolicyNetworkEndpoint{}, false
		}
		scheme := strings.ToLower(parsed.Scheme)
		protocol = normalizeOpenShellProtocol(scheme)
		host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
		if parsed.Port() != "" {
			if p, err := strconv.ParseUint(parsed.Port(), 10, 32); err == nil && p > 0 && p <= 65535 {
				port = uint32(p)
			}
		} else if scheme == "http" || scheme == "ws" {
			port = 80
		}
		return openshelltypes.PolicyNetworkEndpoint{
			Host:        host,
			Port:        port,
			Protocol:    protocol,
			Enforcement: openshelltypes.NetworkEnforcementModeEnforce,
			Access:      openshelltypes.NetworkAccessPresetReadOnly,
		}, true
	}
	if h, pStr, err := net.SplitHostPort(hostPort); err == nil {
		host := strings.ToLower(strings.TrimSpace(h))
		if host == "" {
			return openshelltypes.PolicyNetworkEndpoint{}, false
		}
		if p, err := strconv.ParseUint(pStr, 10, 32); err == nil && p > 0 && p <= 65535 {
			port = uint32(p)
		}
		return openshelltypes.PolicyNetworkEndpoint{
			Host:        host,
			Port:        port,
			Protocol:    protocol,
			Enforcement: openshelltypes.NetworkEnforcementModeEnforce,
			Access:      openshelltypes.NetworkAccessPresetReadOnly,
		}, true
	}
	return openshelltypes.PolicyNetworkEndpoint{
		Host:        strings.ToLower(hostPort),
		Port:        port,
		Protocol:    protocol,
		Enforcement: openshelltypes.NetworkEnforcementModeEnforce,
		Access:      openshelltypes.NetworkAccessPresetReadOnly,
	}, true
}

// Acquire provisions an ephemeral OpenShell sandbox, uploads the sanitized
// repository snapshot and read-only .faber-context/ directory, initializes
// offline git history, and returns a Tier1Session.
func (p *OpenShellProvider) Acquire(ctx context.Context, runID string) (runner.SandboxSession, error) {
	startedAt := p.cfg.Now()
	sandboxName := makeOpenShellSandboxName(runID)

	policy := p.cfg.Policy
	if policy == nil {
		policy = BuildOpenShellPolicy(p.cfg.WorkspaceDir, p.cfg.EgressAllowlist)
	}

	spec := &openshelltypes.SandboxSpec{
		Providers: append([]string(nil), p.cfg.Providers...),
		Policy:    policy,
	}
	if strings.TrimSpace(p.cfg.Image) != "" || strings.TrimSpace(p.cfg.RuntimeClassName) != "" {
		spec.Template = &openshelltypes.SandboxTemplate{
			Image:            strings.TrimSpace(p.cfg.Image),
			RuntimeClassName: strings.TrimSpace(p.cfg.RuntimeClassName),
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "faber",
				"faber.faberops.dev/run-id":    sanitizeLabelValue(runID),
			},
		}
	}

	var (
		sb  *openshelltypes.Sandbox
		err error
	)
	if tmpl := strings.TrimSpace(p.cfg.TemplateName); tmpl != "" {
		sb, err = p.client.CreateSandboxFromTemplate(ctx, p.cfg.Workspace, sandboxName, tmpl, spec)
	} else {
		sb, err = p.client.Sandboxes().Create(ctx, p.cfg.Workspace, sandboxName, spec)
	}
	if err != nil {
		return nil, fmt.Errorf("sandbox(openshell): create sandbox %q: %w", sandboxName, err)
	}
	if sb != nil && strings.TrimSpace(sb.Name) != "" {
		sandboxName = sb.Name
	}

	cleanupOnErr := func(parentCtx context.Context) {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 15*time.Second)
		defer cancel()
		if _, delErr := p.client.Sandboxes().Delete(delCtx, p.cfg.Workspace, sandboxName); delErr != nil {
			p.cfg.Logger.Warn("openshell cleanup delete failed", slog.String("sandbox_name", sandboxName), slog.Any("error", delErr))
		}
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, p.cfg.ReadyTimeout)
	_, err = p.client.Sandboxes().WaitReady(waitCtx, p.cfg.Workspace, sandboxName)
	waitCancel()
	if err != nil {
		cleanupOnErr(ctx)
		return nil, fmt.Errorf("sandbox(openshell): wait ready %q: %w", sandboxName, err)
	}

	sbClient := &openShellSandboxClient{
		exec:         p.client.Exec(),
		workspace:    p.cfg.Workspace,
		sandboxName:  sandboxName,
		workspaceDir: p.cfg.WorkspaceDir,
	}

	if err := sbClient.ensureWorkspaceDir(ctx); err != nil {
		cleanupOnErr(ctx)
		return nil, fmt.Errorf("sandbox(openshell): prepare workspace dir: %w", err)
	}

	var prepared *PreparedBundle
	if p.cfg.RepoBundle != nil {
		prepared, err = PrepareRepoBundle(p.cfg.RepoBundle)
		if err != nil {
			cleanupOnErr(ctx)
			return nil, fmt.Errorf("sandbox(openshell): prepare repo bundle: %w", err)
		}
		if len(prepared.TarGz) > 0 {
			if err := sbClient.ExtractTar(ctx, "", prepared.TarGz); err != nil {
				cleanupOnErr(ctx)
				return nil, fmt.Errorf("sandbox(openshell): extract repo archive: %w", err)
			}
		}
		if len(prepared.ContextTarGz) > 0 {
			if err := sbClient.ExtractTar(ctx, "", prepared.ContextTarGz); err != nil {
				cleanupOnErr(ctx)
				return nil, fmt.Errorf("sandbox(openshell): extract context archive: %w", err)
			}
		}
	}

	baseFiles := make(map[string][]byte)
	hasGitDir := false
	hasContextFiles := false
	if prepared != nil {
		baseFiles = prepared.BaseFiles
		hasGitDir = prepared.HasGitDir
		hasContextFiles = len(prepared.ContextTarGz) > 0
	}

	sess := &Session{
		runID:        runID,
		claimName:    sandboxName,
		sandboxName:  sandboxName,
		serviceFQDN:  "openshell://" + p.cfg.Workspace + "/" + sandboxName,
		workspaceDir: "",
		client:       sbClient,
		baseFiles:    baseFiles,
		startedAt:    startedAt,
		timeout:      p.cfg.Timeout,
		onExec:       p.cfg.OnExec,
		nowFn:        p.cfg.Now,
		outcome:      "completed",
		onClose: func(closeCtx context.Context, outcome string, dur time.Duration) error {
			delCtx := closeCtx
			if delCtx == nil {
				var cancel context.CancelFunc
				delCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
			} else if delCtx.Err() != nil {
				var cancel context.CancelFunc
				delCtx, cancel = context.WithTimeout(context.WithoutCancel(delCtx), 15*time.Second)
				defer cancel()
			}
			_, delErr := p.client.Sandboxes().Delete(delCtx, p.cfg.Workspace, sandboxName)
			if p.cfg.Metrics != nil && p.cfg.PolicyName != "" {
				p.cfg.Metrics.ObserveSandboxDuration(p.cfg.PolicyName, outcome, dur)
			}
			p.cfg.Logger.Info("openshell sandbox closed",
				slog.String("run_id", runID),
				slog.String("policy", p.cfg.PolicyName),
				slog.String("workspace", p.cfg.Workspace),
				slog.String("sandbox_name", sandboxName),
				slog.String("outcome", outcome),
				slog.Int64("duration_ms", dur.Milliseconds()),
			)
			return delErr
		},
	}

	if err := sess.initOfflineGit(ctx, hasGitDir, p.cfg.RepoBundle); err != nil {
		if closeErr := sess.Close(ctx); closeErr != nil {
			p.cfg.Logger.Warn("openshell close after git init failure", slog.Any("error", closeErr))
		}
		return nil, fmt.Errorf("sandbox(openshell): initialize offline git: %w", err)
	}
	if hasContextFiles {
		if err := sess.lockReadOnlyContextDir(ctx); err != nil {
			if closeErr := sess.Close(ctx); closeErr != nil {
				p.cfg.Logger.Warn("openshell close after context lock failure", slog.Any("error", closeErr))
			}
			return nil, fmt.Errorf("sandbox(openshell): lock read-only context dir: %w", err)
		}
	}

	p.cfg.Logger.Info("openshell sandbox acquired",
		slog.String("run_id", runID),
		slog.String("policy", p.cfg.PolicyName),
		slog.String("workspace", p.cfg.Workspace),
		slog.String("sandbox_name", sandboxName),
		slog.Int("providers", len(p.cfg.Providers)),
		slog.Int("egress_allowlist", len(p.cfg.EgressAllowlist)),
	)

	return sess, nil
}

// openShellSandboxClient adapts openshellv1.ExecInterface to Faber's narrow
// SandboxClient transport interface so Session reuses identical diff extraction,
// read-only context enforcement and offline validation logic.
type openShellSandboxClient struct {
	exec         openshellv1.ExecInterface
	workspace    string
	sandboxName  string
	workspaceDir string
}

var _ SandboxClient = (*openShellSandboxClient)(nil)

func (c *openShellSandboxClient) run(ctx context.Context, cmd []string, cwd string, env map[string]string, timeout time.Duration) (*ExecResult, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	workDir := c.workspaceDir
	if trimmed := strings.TrimSpace(cwd); trimmed != "" {
		if strings.HasPrefix(trimmed, "/") {
			workDir = trimmed
		} else if rel := strings.Trim(trimmed, "/"); rel != "" {
			workDir = c.workspaceDir + "/" + rel
		}
	}
	start := time.Now()
	res, err := c.exec.Run(runCtx, c.workspace, c.sandboxName, cmd, openshellv1.ExecOptions{
		WorkDir:      workDir,
		Env:          env,
		NoLoginShell: true,
	})
	dur := time.Since(start)
	if err != nil {
		return nil, err
	}
	return &ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   string(res.Stdout),
		Stderr:   string(res.Stderr),
		Duration: dur,
	}, nil
}

func (c *openShellSandboxClient) ensureWorkspaceDir(ctx context.Context) error {
	res, err := c.run(ctx, []string{"sh", "-c", "mkdir -p " + shellQuote(c.workspaceDir)}, "/", nil, 15*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("mkdir %s exited %d: %s", c.workspaceDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (c *openShellSandboxClient) Health(ctx context.Context) error {
	res, err := c.run(ctx, []string{"true"}, "", nil, 10*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("openshell health probe exited %d", res.ExitCode)
	}
	return nil
}

func (c *openShellSandboxClient) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	clean, err := sanitizeRepoRelPath(relPath)
	if err != nil {
		return nil, err
	}
	script := fmt.Sprintf("base64 < %s | tr -d '\\r\\n'", shellQuote(clean))
	res, err := c.run(ctx, []string{"sh", "-c", script}, "", nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("read %q failed (exit %d): %s", clean, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return nil, fmt.Errorf("decode base64 for %q: %w", clean, err)
	}
	return data, nil
}

func (c *openShellSandboxClient) WriteFile(ctx context.Context, relPath string, data []byte) error {
	clean, err := sanitizeRepoRelPath(relPath)
	if err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	script := fmt.Sprintf(
		"mkdir -p \"$(dirname %s)\" && printf '%%s' %s | base64 -d > %s",
		shellQuote(clean),
		shellQuote(encoded),
		shellQuote(clean),
	)
	res, err := c.run(ctx, []string{"sh", "-c", script}, "", nil, 30*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("write %q failed (exit %d): %s", clean, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (c *openShellSandboxClient) DeleteFile(ctx context.Context, relPath string) error {
	clean, err := sanitizeRepoRelPath(relPath)
	if err != nil {
		return err
	}
	script := fmt.Sprintf("rm -f -- %s", shellQuote(clean))
	res, err := c.run(ctx, []string{"sh", "-c", script}, "", nil, 15*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("delete %q failed (exit %d): %s", clean, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (c *openShellSandboxClient) ListFiles(ctx context.Context, relPath string, recursive bool) ([]FileEntry, error) {
	target := "."
	if trimmed := strings.Trim(strings.TrimSpace(relPath), "/"); trimmed != "" && trimmed != "." {
		clean, err := sanitizeRepoRelPath(trimmed)
		if err != nil {
			return nil, err
		}
		target = clean
	}
	depthArg := "-maxdepth 1"
	if recursive {
		depthArg = ""
	}
	// Emit tab-separated: type(f|d|l)\tsize\tpath for portable POSIX + GNU find parsing.
	script := fmt.Sprintf(
		`find %s %s -mindepth 1 -not -path './.git' -not -path './.git/*' -not -path '.git' -not -path '.git/*' | while IFS= read -r p; do
  if [ -L "$p" ]; then t="symlink"; sz=0;
  elif [ -d "$p" ]; then t="directory"; sz=0;
  else t="file"; sz=$(wc -c < "$p" 2>/dev/null || echo 0); fi
  printf '%%s\t%%s\t%%s\n' "$t" "$sz" "$p"
done`,
		shellQuote(target),
		depthArg,
	)
	res, err := c.run(ctx, []string{"sh", "-c", script}, "", nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("list %q failed (exit %d): %s", target, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var entries []FileEntry
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		var sz int64
		if parsed, parseErr := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64); parseErr == nil {
			sz = parsed
		}
		name := normalizeRelDiffPath(parts[2])
		if name == "" || name == "." {
			continue
		}
		entries = append(entries, FileEntry{
			Name: name,
			Size: sz,
			Type: strings.TrimSpace(parts[0]),
		})
	}
	return entries, nil
}

func (c *openShellSandboxClient) ExtractTar(ctx context.Context, destDir string, tarData []byte) error {
	target := c.workspaceDir
	if trimmed := strings.Trim(strings.TrimSpace(destDir), "/"); trimmed != "" {
		clean, err := sanitizeRepoRelPath(trimmed)
		if err != nil {
			return err
		}
		target = c.workspaceDir + "/" + clean
	}
	encoded := base64.StdEncoding.EncodeToString(tarData)
	script := fmt.Sprintf(
		"mkdir -p %s && printf '%%s' %s | base64 -d | tar -xzf - -C %s",
		shellQuote(target),
		shellQuote(encoded),
		shellQuote(target),
	)
	res, err := c.run(ctx, []string{"sh", "-c", script}, "/", nil, 60*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("extract tar to %q failed (exit %d): %s", target, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (c *openShellSandboxClient) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	return c.run(ctx, req.Command, req.Cwd, req.Env, req.Timeout)
}

func (c *openShellSandboxClient) Close() error {
	return nil
}
