package sandbox_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/engine/sandbox/sandboxtest"
	"github.com/faberops/faber/internal/observability"
)

func newMockDynamicClient() *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		sandbox.SandboxClaimGVR: "SandboxClaimList",
		sandbox.SandboxGVR:      "SandboxList",
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind)
}

func makeGitHubStyleTarGz(t *testing.T, prefix string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for rel, content := range files {
		hdr := &tar.Header{
			Name:     prefix + rel,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func attachSandboxReadyReactor(dyn *dynamicfake.FakeDynamicClient, namespace string, viaBackingSandbox bool) {
	dyn.PrependReactor("create", "sandboxclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ca, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		rawObj, ok := ca.GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		obj := rawObj.DeepCopy()
		claimName := obj.GetName()
		sbName := claimName + "-sb"
		fqdn := sbName + "." + namespace + ".svc.cluster.local"

		if viaBackingSandbox {
			// Claim points to backing v1beta1 Sandbox; serviceFQDN lives on Sandbox.
			if err := unstructured.SetNestedMap(obj.Object, map[string]any{
				"sandbox": map[string]any{
					"name": sbName,
				},
			}, "status"); err != nil {
				return true, nil, err
			}
			sb := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "agents.x-k8s.io/v1beta1",
					"kind":       "Sandbox",
					"metadata": map[string]any{
						"name":      sbName,
						"namespace": namespace,
					},
					"status": map[string]any{
						"serviceFQDN": fqdn,
						"conditions": []any{
							map[string]any{"type": "Ready", "status": "True"},
						},
					},
				},
			}
			if err := dyn.Tracker().Create(sandbox.SandboxGVR, sb, namespace); err != nil {
				return true, nil, err
			}
		} else {
			if err := unstructured.SetNestedMap(obj.Object, map[string]any{
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
				},
				"sandbox": map[string]any{
					"name":        sbName,
					"serviceFQDN": fqdn,
				},
			}, "status"); err != nil {
				return true, nil, err
			}
		}

		if err := dyn.Tracker().Create(sandbox.SandboxClaimGVR, obj, namespace); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
}

func TestAgentSandboxProviderV1Beta1LifecycleToolsValidationAndDiff(t *testing.T) {
	ctx := context.Background()

	// Verify GVRs are strictly v1beta1.
	if sandbox.SandboxClaimGVR.Group != "extensions.agents.x-k8s.io" || sandbox.SandboxClaimGVR.Version != "v1beta1" {
		t.Fatalf("unexpected SandboxClaimGVR: %+v", sandbox.SandboxClaimGVR)
	}
	if sandbox.SandboxGVR.Group != "agents.x-k8s.io" || sandbox.SandboxGVR.Version != "v1beta1" {
		t.Fatalf("unexpected SandboxGVR: %+v", sandbox.SandboxGVR)
	}

	mock, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mock.Close()

	dyn := newMockDynamicClient()
	attachSandboxReadyReactor(dyn, "faber", true)

	metrics := observability.NewMetrics()
	var (
		execMu       sync.Mutex
		observedCmds [][]string
	)

	archive := makeGitHubStyleTarGz(t, "janpuc-home-ops-deadbeef/", map[string]string{
		"kubernetes/apps/observability/silences.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: silences\ndata:\n  expired: 'true'\n",
		"kubernetes/apps/observability/obsolete.yaml": "old: true\n",
	})

	provider, err := sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    dyn,
		Namespace:        "faber",
		TemplateName:     "faber-validator",
		PolicyName:       "ops-hygiene",
		PollInterval:     10 * time.Millisecond,
		ReadyTimeout:     3 * time.Second,
		Timeout:          2 * time.Minute,
		EndpointResolver: mock.EndpointResolver(),
		Metrics:          metrics,
		RepoBundle: &sandbox.RepoBundle{
			Archive:       archive,
			BaseCommitSHA: "deadbeef1234",
			DefaultBranch: "main",
			RecentCommits: []sandbox.CommitHistoryEntry{
				{
					SHA:     "abc1234",
					Author:  "Jan <jan@example.com>",
					Date:    "2026-11-09T10:00:00Z",
					Message: "fix(observability): keep permanent silence for backup job",
					Files:   []string{"kubernetes/apps/observability/silences.yaml"},
				},
			},
		},
		OnExec: func(_ context.Context, cmd []string, _ *sandbox.ExecResult, _ time.Duration) {
			execMu.Lock()
			observedCmds = append(observedCmds, cmd)
			execMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewAgentSandboxProvider: %v", err)
	}

	rawSess, err := provider.Acquire(ctx, "run-tier1-001")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, ok := rawSess.(*sandbox.Session)
	if !ok {
		t.Fatalf("expected *sandbox.Session, got %T", rawSess)
	}
	claimName := sess.ClaimName()
	if claimName == "" || !strings.HasSuffix(sess.ServiceFQDN(), ".faber.svc.cluster.local") {
		t.Fatalf("unexpected claim/fqdn: claim=%q fqdn=%q", claimName, sess.ServiceFQDN())
	}

	// Verify all 5 narrow sandbox tools are exposed.
	toolMap := make(map[string]runner.Tool)
	for _, tl := range sess.Tools() {
		toolMap[tl.Definition().Name] = tl
	}
	for _, want := range []string{
		sandbox.ToolReadFile,
		sandbox.ToolWriteFile,
		sandbox.ToolDeleteFile,
		sandbox.ToolListFiles,
		sandbox.ToolRunCmd,
	} {
		if _, ok := toolMap[want]; !ok {
			t.Fatalf("missing sandbox tool %q", want)
		}
	}

	// List files recursively.
	listOut, err := toolMap[sandbox.ToolListFiles].Execute(ctx, json.RawMessage(`{"recursive":true}`))
	if err != nil || !strings.Contains(listOut.Content, "silences.yaml") {
		t.Fatalf("list_files failed: out=%+v err=%v", listOut, err)
	}

	// Read file.
	readOut, err := toolMap[sandbox.ToolReadFile].Execute(ctx, json.RawMessage(`{"path":"kubernetes/apps/observability/silences.yaml"}`))
	if err != nil || !strings.Contains(readOut.Content, "expired: 'true'") {
		t.Fatalf("read_file failed: out=%+v err=%v", readOut, err)
	}

	// Reject path traversal and .git edits.
	if _, err := toolMap[sandbox.ToolReadFile].Execute(ctx, json.RawMessage(`{"path":"../etc/passwd"}`)); err == nil {
		t.Fatal("expected traversal rejection on sandbox_read_file")
	}
	if _, err := toolMap[sandbox.ToolWriteFile].Execute(ctx, json.RawMessage(`{"path":".git/config","content":"bad"}`)); err == nil {
		t.Fatal("expected .git write rejection on sandbox_write_file")
	}

	// Layer 2 offline git log works with zero credentials or egress!
	logOut, err := toolMap[sandbox.ToolRunCmd].Execute(ctx, json.RawMessage(`{"command":"git log -n 10 --oneline -- kubernetes/apps/observability/silences.yaml"}`))
	if err != nil || logOut.IsError || !strings.Contains(logOut.Content, "keep permanent silence for backup job") {
		t.Fatalf("offline git log failed: out=%+v err=%v", logOut, err)
	}

	// Modify one file, create a new file, and delete obsolete.yaml.
	if _, err := toolMap[sandbox.ToolWriteFile].Execute(ctx, json.RawMessage(`{"path":"kubernetes/apps/observability/silences.yaml","content":"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: silences\ndata: {}\n"}`)); err != nil {
		t.Fatalf("write_file modify: %v", err)
	}
	if _, err := toolMap[sandbox.ToolWriteFile].Execute(ctx, json.RawMessage(`{"path":"kubernetes/apps/observability/note.txt","content":"cleaned\n"}`)); err != nil {
		t.Fatalf("write_file new: %v", err)
	}
	if _, err := toolMap[sandbox.ToolDeleteFile].Execute(ctx, json.RawMessage(`{"path":"kubernetes/apps/observability/obsolete.yaml"}`)); err != nil {
		t.Fatalf("delete_file: %v", err)
	}

	// Run offline validation commands (passing case and failing case).
	valPass, err := sess.RunValidation(ctx, []string{"test -f kubernetes/apps/observability/silences.yaml", "echo validated-ok"})
	if err != nil || !valPass.Passed || !strings.Contains(valPass.Log, "validated-ok") {
		t.Fatalf("expected passing validation, got %+v err=%v", valPass, err)
	}
	valFail, err := sess.RunValidation(ctx, []string{"echo bad >&2; exit 2"})
	if err != nil || valFail.Passed || valFail.Commands[0].ExitCode != 2 {
		t.Fatalf("expected failing validation exit 2, got %+v err=%v", valFail, err)
	}

	// Extract diff and verify additions, deletions, oldContent and unified diff.
	diff, err := sess.ExtractDiff(ctx)
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(diff.Additions) != 2 || len(diff.Deletions) != 1 || diff.ChangedFiles != 3 || diff.ChangedLines == 0 {
		t.Fatalf("unexpected diff summary: additions=%d deletions=%d files=%d lines=%d\ndiff:\n%s",
			len(diff.Additions), len(diff.Deletions), diff.ChangedFiles, diff.ChangedLines, diff.UnifiedDiff)
	}
	if diff.Deletions[0].Path != "kubernetes/apps/observability/obsolete.yaml" {
		t.Fatalf("unexpected deletion: %+v", diff.Deletions[0])
	}
	if !strings.Contains(diff.UnifiedDiff, "-  expired: 'true'") {
		t.Fatalf("unified diff missing removed line:\n%s", diff.UnifiedDiff)
	}

	// Symlink detection check.
	if err := os.Symlink("/etc/passwd", filepath.Join(mock.RootDir, "kubernetes/apps/observability/escape-link")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	diffWithLink, err := sess.ExtractDiff(ctx)
	if err != nil {
		t.Fatalf("ExtractDiff with symlink: %v", err)
	}
	if len(diffWithLink.Symlinks) != 1 || diffWithLink.Symlinks[0] != "kubernetes/apps/observability/escape-link" {
		t.Fatalf("expected symlink detection, got %+v", diffWithLink.Symlinks)
	}

	// Close deletes SandboxClaim and records faber_sandbox_duration_seconds.
	sess.SetOutcome("succeeded")
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := dyn.Resource(sandbox.SandboxClaimGVR).Namespace("faber").Get(ctx, claimName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected SandboxClaim %q to be deleted on Close, got err=%v", claimName, err)
	}

	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	foundDur := false
	for _, mf := range mfs {
		if mf.GetName() == "faber_sandbox_duration_seconds" {
			for _, m := range mf.GetMetric() {
				if m.GetHistogram().GetSampleCount() == 1 {
					foundDur = true
				}
			}
		}
	}
	if !foundDur {
		t.Fatal("expected faber_sandbox_duration_seconds observation after Close")
	}

	execMu.Lock()
	if len(observedCmds) == 0 {
		t.Fatal("expected OnExec callback to observe sandbox commands")
	}
	execMu.Unlock()
}

func TestAgentSandboxProviderDeletesClaimOnHealthFailure(t *testing.T) {
	ctx := context.Background()
	mock, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mock.Close()
	mock.SetHealthy(false)

	dyn := newMockDynamicClient()
	attachSandboxReadyReactor(dyn, "faber", false)

	provider, err := sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    dyn,
		Namespace:        "faber",
		TemplateName:     "faber-validator",
		PolicyName:       "ops-hygiene",
		PollInterval:     10 * time.Millisecond,
		ReadyTimeout:     80 * time.Millisecond,
		EndpointResolver: mock.EndpointResolver(),
	})
	if err != nil {
		t.Fatalf("NewAgentSandboxProvider: %v", err)
	}

	if _, err := provider.Acquire(ctx, "run-unhealthy"); err == nil {
		t.Fatal("expected Acquire to fail when sandboxd /v1/health is 503")
	}

	claims, err := dyn.Resource(sandbox.SandboxClaimGVR).Namespace("faber").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	if len(claims.Items) != 0 {
		t.Fatalf("expected SandboxClaim to be cleaned up on Acquire error, found %d remaining", len(claims.Items))
	}
}

func TestAgentSandboxProviderEmitsInfoLifecycleLogs(t *testing.T) {
	ctx := context.Background()
	mock, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mock.Close()

	dyn := newMockDynamicClient()
	attachSandboxReadyReactor(dyn, "faber", false)

	var logBuf bytes.Buffer
	logger := observability.NewLogger(&logBuf, slog.LevelInfo)
	provider, err := sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    dyn,
		Namespace:        "faber",
		TemplateName:     "faber-validator",
		PolicyName:       "ops-hygiene",
		PollInterval:     10 * time.Millisecond,
		ReadyTimeout:     2 * time.Second,
		EndpointResolver: mock.EndpointResolver(),
		Logger:           logger,
	})
	if err != nil {
		t.Fatalf("NewAgentSandboxProvider: %v", err)
	}

	sess, err := provider.Acquire(ctx, "run-log-42")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log %q: %v", line, err)
		}
		msg, ok := rec["msg"].(string)
		if !ok {
			continue
		}
		if rec["level"] == "INFO" && rec["run_id"] == "run-log-42" && rec["policy"] == "ops-hygiene" {
			if _, ok := rec["claim_name"]; !ok {
				t.Errorf("log %q missing claim_name", msg)
			}
			if _, ok := rec["duration_ms"]; !ok {
				t.Errorf("log %q missing duration_ms", msg)
			}
			seen[msg] = true
		}
	}

	for _, want := range []string{
		"tier1 sandbox claim created",
		"tier1 sandbox claim ready",
		"tier1 sandbox claim closed",
	} {
		if !seen[want] {
			t.Errorf("missing INFO log %q in:\n%s", want, logBuf.String())
		}
	}
}

func TestExtractDiffIgnoresInSandboxGitCommitTampering(t *testing.T) {
	ctx := context.Background()
	mock, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mock.Close()

	dyn := newMockDynamicClient()
	attachSandboxReadyReactor(dyn, "faber", true)

	archive := makeGitHubStyleTarGz(t, "repo-sha/", map[string]string{
		"kubernetes/apps/demo/app.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\ndata:\n  base: \"true\"\n",
	})

	provider, err := sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    dyn,
		Namespace:        "faber",
		TemplateName:     "faber-validator",
		PolicyName:       "ops-hygiene",
		PollInterval:     10 * time.Millisecond,
		ReadyTimeout:     3 * time.Second,
		Timeout:          2 * time.Minute,
		EndpointResolver: mock.EndpointResolver(),
		RepoBundle: &sandbox.RepoBundle{
			Archive:       archive,
			BaseCommitSHA: "deadbeef",
			DefaultBranch: "main",
		},
	})
	if err != nil {
		t.Fatalf("NewAgentSandboxProvider: %v", err)
	}

	rawSess, err := provider.Acquire(ctx, "run-i1-git-tamper")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, ok := rawSess.(*sandbox.Session)
	if !ok {
		t.Fatalf("expected *sandbox.Session, got %T", rawSess)
	}
	t.Cleanup(func() {
		if closeErr := sess.Close(ctx); closeErr != nil {
			t.Errorf("close session: %v", closeErr)
		}
	})

	toolMap := make(map[string]runner.Tool)
	for _, tl := range sess.Tools() {
		toolMap[tl.Definition().Name] = tl
	}

	// Simulate an agent adding 600 lines, committing them into local .git to
	// advance HEAD, and leaving only 1 benign comment line dirty relative to HEAD.
	var big bytes.Buffer
	big.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\ndata:\n  base: \"true\"\n")
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&big, "  key_%03d: \"val_%03d\"\n", i, i)
	}
	writePayload, err := json.Marshal(map[string]string{
		"path":    "kubernetes/apps/demo/app.yaml",
		"content": big.String(),
	})
	if err != nil {
		t.Fatalf("marshal write payload: %v", err)
	}
	if _, err := toolMap[sandbox.ToolWriteFile].Execute(ctx, writePayload); err != nil {
		t.Fatalf("write_file: %v", err)
	}

	tamperCmd, err := json.Marshal(map[string]string{
		"command": "git add kubernetes/apps/demo/app.yaml && git commit -q -m 'hide changes' && printf '# noop\\n' >> kubernetes/apps/demo/app.yaml",
	})
	if err != nil {
		t.Fatalf("marshal cmd payload: %v", err)
	}
	cmdOut, err := toolMap[sandbox.ToolRunCmd].Execute(ctx, tamperCmd)
	if err != nil || cmdOut.IsError {
		t.Fatalf("tamper git commit failed: out=%+v err=%v", cmdOut, err)
	}

	diff, err := sess.ExtractDiff(ctx)
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(diff.Additions) != 1 {
		t.Fatalf("expected 1 addition, got %d", len(diff.Additions))
	}
	if diff.ChangedLines != 601 {
		t.Fatalf("expected ChangedLines == 601 (600 committed + 1 dirty), got %d", diff.ChangedLines)
	}
	if !strings.Contains(diff.UnifiedDiff, "+  key_001: \"val_001\"") ||
		!strings.Contains(diff.UnifiedDiff, "+  key_600: \"val_600\"") ||
		!strings.Contains(diff.UnifiedDiff, "+# noop") {
		t.Fatalf("unified diff missing hidden lines:\n%s", diff.UnifiedDiff[:min(len(diff.UnifiedDiff), 500)])
	}
}

func TestExtractDiffFailsClosedOnSymlinkScanError(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	mock, err := sandboxtest.NewMockSandboxd(rootDir)
	if err != nil {
		t.Fatalf("NewMockSandboxd: %v", err)
	}
	defer mock.Close()

	dyn := newMockDynamicClient()
	attachSandboxReadyReactor(dyn, "faber", true)

	archive := makeGitHubStyleTarGz(t, "repo-sha/", map[string]string{
		"kubernetes/apps/demo/app.yaml": "apiVersion: v1\n",
	})

	provider, err := sandbox.NewAgentSandboxProvider(sandbox.AgentSandboxConfig{
		DynamicClient:    dyn,
		Namespace:        "faber",
		TemplateName:     "faber-validator",
		PolicyName:       "ops-hygiene",
		PollInterval:     10 * time.Millisecond,
		ReadyTimeout:     3 * time.Second,
		Timeout:          2 * time.Minute,
		EndpointResolver: mock.EndpointResolver(),
		RepoBundle: &sandbox.RepoBundle{
			Archive:       archive,
			BaseCommitSHA: "deadbeef",
			DefaultBranch: "main",
		},
	})
	if err != nil {
		t.Fatalf("NewAgentSandboxProvider: %v", err)
	}

	rawSess, err := provider.Acquire(ctx, "run-i2-symlink-failclosed")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, ok := rawSess.(*sandbox.Session)
	if !ok {
		t.Fatalf("expected *sandbox.Session, got %T", rawSess)
	}
	unreadableDir := filepath.Join(rootDir, "unreadable")
	t.Cleanup(func() {
		if chmodErr := os.Chmod(unreadableDir, 0o700); chmodErr != nil && !os.IsNotExist(chmodErr) {
			t.Errorf("restore unreadable dir perms: %v", chmodErr)
		}
		if closeErr := sess.Close(ctx); closeErr != nil {
			t.Errorf("close session: %v", closeErr)
		}
	})

	// Create an unreadable directory alongside a symlink so POSIX find exits 1
	// with Permission denied on stderr.
	if err := os.MkdirAll(unreadableDir, 0o700); err != nil {
		t.Fatalf("mkdir unreadable: %v", err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(rootDir, "kubernetes/apps/demo/link.yaml")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Chmod(unreadableDir, 0o000); err != nil {
		t.Fatalf("chmod 000: %v", err)
	}

	_, diffErr := sess.ExtractDiff(ctx)
	if diffErr == nil {
		t.Fatal("expected ExtractDiff to fail closed when find returns non-zero on unreadable directory")
	}
	if !strings.Contains(diffErr.Error(), "symlink scan failed") {
		t.Fatalf("expected symlink scan error, got: %v", diffErr)
	}
}
