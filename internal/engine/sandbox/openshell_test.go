package sandbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openshellv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	openshellfake "github.com/ai-openshell/sdk-go/openshell/v1/fake"
	openshelltypes "github.com/ai-openshell/sdk-go/openshell/v1/types"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

// localOpenShellClient wraps openshellfake.Client and executes commands inside
// an isolated temp directory per sandbox so tests exercise the full Tier1Session
// lifecycle (bundle extraction, offline git, .faber-context lock, validation, diff).
type localOpenShellClient struct {
	*openshellfake.Client
	rootDir string
}

func (c *localOpenShellClient) Exec() openshellv1.ExecInterface {
	return &localOpenShellExec{rootDir: c.rootDir}
}

type localOpenShellExec struct {
	rootDir string
}

func (e *localOpenShellExec) Run(ctx context.Context, _, sandboxName string, command []string, opts ...openshellv1.ExecOptions) (*openshellv1.ExecResult, error) {
	if len(command) == 0 {
		return &openshellv1.ExecResult{ExitCode: 0}, nil
	}
	var opt openshellv1.ExecOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	sbRoot := filepath.Join(e.rootDir, sandboxName)
	workDir := sbRoot
	if wd := strings.TrimSpace(opt.WorkDir); wd != "" && wd != "/" {
		rel := strings.TrimPrefix(wd, "/")
		workDir = filepath.Join(sbRoot, rel)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}

	// Rewrite references to "/workspace" in shell commands into sbRoot/workspace for local execution.
	args := make([]string, len(command))
	localWS := filepath.Join(sbRoot, "workspace")
	for i, a := range command {
		args[i] = strings.ReplaceAll(a, "/workspace", localWS)
	}

	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "HOME="+sbRoot, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	for k, v := range opt.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if ok := errorAs(err, &exitErr); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, err
		}
	}
	return &openshellv1.ExecResult{
		ExitCode: exitCode,
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
	}, nil
}

func (e *localOpenShellExec) Stream(context.Context, string, string, []string, ...openshellv1.ExecOptions) (openshellv1.ExecStream, error) {
	return nil, nil
}

func (e *localOpenShellExec) Interactive(context.Context, string, string, []string, uint32, uint32, ...openshellv1.ExecOptions) (openshellv1.InteractiveSession, error) {
	return nil, nil
}

func errorAs[T any](err error, target *T) bool {
	if err == nil {
		return false
	}
	if v, ok := err.(T); ok {
		*target = v
		return true
	}
	return false
}

func TestOpenShellPolicyDefaultsAndAllowlist(t *testing.T) {
	t.Parallel()

	denyPol := sandbox.BuildOpenShellPolicy("/workspace", nil)
	if denyPol.Landlock == nil || denyPol.Filesystem == nil || !denyPol.Filesystem.IncludeWorkdir {
		t.Fatalf("expected Landlock and workspace filesystem policy, got %+v", denyPol)
	}
	for _, wantRO := range []string{"/usr", "/lib", "/bin", "/etc", "/proc", "/var/log", "/dev/urandom"} {
		if !containsString(denyPol.Filesystem.ReadOnly, wantRO) {
			t.Fatalf("expected %q in ReadOnly paths, got %+v", wantRO, denyPol.Filesystem.ReadOnly)
		}
	}
	for _, wantRW := range []string{"/workspace", "/tmp", "/dev/null"} {
		if !containsString(denyPol.Filesystem.ReadWrite, wantRW) {
			t.Fatalf("expected %q in ReadWrite paths, got %+v", wantRW, denyPol.Filesystem.ReadWrite)
		}
	}
	if denyPol.NetworkPolicies == nil || len(denyPol.NetworkPolicies) != 0 {
		t.Fatalf("expected explicit empty default-deny NetworkPolicies map, got %+v", denyPol.NetworkPolicies)
	}

	allowPol := sandbox.BuildOpenShellPolicy("/workspace", []string{
		"registry.npmjs.org",
		"https://registry.terraform.io:443",
		"http://internal.proxy.local:8080",
	})
	rule, ok := allowPol.NetworkPolicies["faber-egress-allowlist"]
	if !ok || len(rule.Endpoints) != 3 {
		t.Fatalf("expected 3 allowlisted endpoints, got %+v", allowPol.NetworkPolicies)
	}
	if rule.Endpoints[0].Host != "registry.npmjs.org" || rule.Endpoints[0].Port != 443 || rule.Endpoints[0].Protocol != "rest" || rule.Endpoints[0].Enforcement != openshelltypes.NetworkEnforcementModeEnforce || rule.Endpoints[0].Access != openshelltypes.NetworkAccessPresetReadOnly {
		t.Fatalf("unexpected endpoint[0]: %+v", rule.Endpoints[0])
	}
	if rule.Endpoints[2].Host != "internal.proxy.local" || rule.Endpoints[2].Port != 8080 || rule.Endpoints[2].Protocol != "rest" {
		t.Fatalf("unexpected endpoint[2]: %+v", rule.Endpoints[2])
	}
	if len(rule.Binaries) == 0 {
		t.Fatalf("expected allowlisted binaries for OpenShell network policy, got empty")
	}
}

func TestOpenShellProviderFullLifecycle(t *testing.T) {
	t.Parallel()

	fc := openshellfake.NewClient()
	rootDir := t.TempDir()
	t.Cleanup(func() {
		if walkErr := filepath.Walk(rootDir, func(p string, info os.FileInfo, err error) error {
			if err == nil && info != nil {
				if info.IsDir() {
					if chErr := os.Chmod(p, 0o700); chErr != nil {
						return chErr
					}
				} else {
					if chErr := os.Chmod(p, 0o600); chErr != nil {
						return chErr
					}
				}
			}
			return nil
		}); walkErr != nil {
			t.Errorf("cleanup chmod walk: %v", walkErr)
		}
	})
	client := &localOpenShellClient{
		Client:  fc,
		rootDir: rootDir,
	}
	metrics := observability.NewMetrics()
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)

	prov, err := sandbox.NewOpenShellProvider(sandbox.OpenShellConfig{
		Client:           client,
		Workspace:        "faber-prod",
		Image:            "ghcr.io/faberops/faber-sandbox-gitops:v2.4.3",
		RuntimeClassName: "gvisor",
		Providers:        []string{"npm-registry-broker"},
		EgressAllowlist:  []string{"registry.npmjs.org"},
		PolicyName:       "app-dependency-lockfile-upgrader",
		Metrics:          metrics,
		Now:              func() time.Time { return now },
		RepoBundle: &sandbox.RepoBundle{
			DefaultBranch: "main",
			BaseCommitSHA: "deadbeef1234",
			Files: map[string][]byte{
				"kubernetes/app/deployment.yaml": []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: demo\n"),
			},
			ReadOnlyContextFiles: map[string][]byte{
				"events.json": []byte(`{"reason":"OOMKilled"}`),
			},
		},
	})
	if err != nil {
		t.Fatalf("NewOpenShellProvider: %v", err)
	}

	meta := prov.RuntimeMetadata()
	if meta.Runtime != "openshell" || !meta.Landlock || len(meta.Providers) != 1 || meta.Providers[0] != "npm-registry-broker" || len(meta.EgressAllowlist) != 1 || meta.EgressAllowlist[0] != "registry.npmjs.org" {
		t.Fatalf("unexpected OpenShell RuntimeMetadata: %+v", meta)
	}

	ctx := context.Background()
	rawSess, err := prov.Acquire(ctx, "run-openshell-1")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, ok := rawSess.(sandbox.Tier1Session)
	if !ok {
		t.Fatalf("expected sandbox.Tier1Session, got %T", rawSess)
	}

	// Verify sandbox was registered in OpenShell fake store with Landlock + allowlist + brokered provider.
	sb, err := fc.Sandboxes().Get(ctx, "faber-prod", sess.ClaimName())
	if err != nil {
		t.Fatalf("fake Sandboxes().Get: %v", err)
	}
	if sb.Status.Phase != openshelltypes.SandboxReady {
		t.Fatalf("expected SandboxReady, got %s", sb.Status.Phase)
	}
	if len(sb.Spec.Providers) != 1 || sb.Spec.Providers[0] != "npm-registry-broker" {
		t.Fatalf("expected brokered provider attached, got %+v", sb.Spec.Providers)
	}
	if sb.Spec.Policy == nil || len(sb.Spec.Policy.NetworkPolicies["faber-egress-allowlist"].Endpoints) != 1 {
		t.Fatalf("expected OpenShell egress allowlist policy, got %+v", sb.Spec.Policy)
	}

	// Exercise sandbox tools: write an updated manifest and reject writing to .faber-context.
	toolsByName := make(map[string]func(context.Context, json.RawMessage) (string, bool, error))
	for _, tool := range sess.Tools() {
		tl := tool
		toolsByName[tl.Definition().Name] = func(c context.Context, raw json.RawMessage) (string, bool, error) {
			out, e := tl.Execute(c, raw)
			return out.Content, out.IsError, e
		}
	}

	writePayload, err := json.Marshal(map[string]string{
		"path":    "kubernetes/app/deployment.yaml",
		"content": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: demo\n  labels:\n    pqc: enabled\n",
	})
	if err != nil {
		t.Fatalf("marshal writePayload: %v", err)
	}
	if out, isErr, err := toolsByName[sandbox.ToolWriteFile](ctx, writePayload); err != nil || isErr {
		t.Fatalf("sandbox_write_file failed: out=%q isErr=%v err=%v", out, isErr, err)
	}

	// Read-only .faber-context/ must reject writes.
	badCtxWrite, err := json.Marshal(map[string]string{
		"path":    ".faber-context/events.json",
		"content": "tampered",
	})
	if err != nil {
		t.Fatalf("marshal badCtxWrite: %v", err)
	}
	if _, isErr, err := toolsByName[sandbox.ToolWriteFile](ctx, badCtxWrite); err == nil && !isErr {
		t.Fatal("expected write to .faber-context/events.json to fail")
	}

	// Run offline validation inside the OpenShell sandbox.
	valRes, err := sess.RunValidation(ctx, []string{"test -f kubernetes/app/deployment.yaml"})
	if err != nil || !valRes.Passed {
		t.Fatalf("RunValidation failed: passed=%v err=%v log=%s", valRes.Passed, err, valRes.Log)
	}

	// ExtractDiff must include only the edited manifest and exclude .faber-context/.
	diffRes, err := sess.ExtractDiff(ctx)
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if diffRes.ChangedFiles != 1 || len(diffRes.Additions) != 1 || diffRes.Additions[0].Path != "kubernetes/app/deployment.yaml" {
		t.Fatalf("unexpected diff: changedFiles=%d additions=%+v deletions=%+v", diffRes.ChangedFiles, diffRes.Additions, diffRes.Deletions)
	}
	if !strings.Contains(diffRes.UnifiedDiff, "+    pqc: enabled") {
		t.Fatalf("expected unified diff to contain new label, got:\n%s", diffRes.UnifiedDiff)
	}

	// Close must delete the OpenShell sandbox cleanly.
	now = now.Add(4 * time.Second)
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := fc.Sandboxes().Get(ctx, "faber-prod", sess.ClaimName()); err == nil {
		t.Fatalf("expected OpenShell sandbox %q to be deleted on Close", sess.ClaimName())
	}
}

func TestOpenShellProviderTruncatesLongSandboxNames(t *testing.T) {
	t.Parallel()

	fc := openshellfake.NewClient()
	client := &localOpenShellClient{
		Client:  fc,
		rootDir: t.TempDir(),
	}
	prov, err := sandbox.NewOpenShellProvider(sandbox.OpenShellConfig{
		Client:    client,
		Workspace: "default",
		Image:     "ghcr.io/faberops/faber-sandbox:v2.4.9",
	})
	if err != nil {
		t.Fatalf("NewOpenShellProvider: %v", err)
	}

	ctx := context.Background()
	rawA, err := prov.Acquire(ctx, "automationrun-checkout-api-fix-20261209-alpha")
	if err != nil {
		t.Fatalf("Acquire A: %v", err)
	}
	defer func() {
		if cerr := rawA.Close(ctx); cerr != nil {
			t.Errorf("Close A: %v", cerr)
		}
	}()
	sessA, ok := rawA.(sandbox.Tier1Session)
	if !ok {
		t.Fatalf("expected sandbox.Tier1Session for A, got %T", rawA)
	}

	rawB, err := prov.Acquire(ctx, "automationrun-checkout-api-fix-20261209-bravo")
	if err != nil {
		t.Fatalf("Acquire B: %v", err)
	}
	defer func() {
		if cerr := rawB.Close(ctx); cerr != nil {
			t.Errorf("Close B: %v", cerr)
		}
	}()
	sessB, ok := rawB.(sandbox.Tier1Session)
	if !ok {
		t.Fatalf("expected sandbox.Tier1Session for B, got %T", rawB)
	}

	if len(sessA.ClaimName()) > 19 {
		t.Fatalf("expected sandbox name A <= 19 chars, got %q (%d)", sessA.ClaimName(), len(sessA.ClaimName()))
	}
	if len(sessB.ClaimName()) > 19 {
		t.Fatalf("expected sandbox name B <= 19 chars, got %q (%d)", sessB.ClaimName(), len(sessB.ClaimName()))
	}
	if sessA.ClaimName() == sessB.ClaimName() {
		t.Fatalf("expected distinct sandbox names for distinct long runIDs, both got %q", sessA.ClaimName())
	}
}

func TestOpenShellProviderForwardsTLSConfig(t *testing.T) {
	t.Parallel()

	_, err := sandbox.NewOpenShellProvider(sandbox.OpenShellConfig{
		GatewayAddress: "https://127.0.0.1:17670",
		Image:          "ghcr.io/faberops/faber-sandbox:v2.4.9",
		TLS: &openshelltypes.TLSConfig{
			CAFile: filepath.Join(t.TempDir(), "nonexistent-ca.crt"),
		},
	})
	if err == nil {
		t.Fatal("expected error when TLS CAFile does not exist")
	}
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
