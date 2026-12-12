package controller

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
	"github.com/faberops/faber/internal/upgrades/datasource"
)

type fakeUpgradeSandboxSession struct {
	claimName     string
	baseFiles     map[string][]byte
	files         map[string][]byte
	validateFn    func(files map[string][]byte, cmds []string) *sandbox.ValidationResult
	closedOutcome string
}

func (s *fakeUpgradeSandboxSession) ClaimName() string { return s.claimName }
func (s *fakeUpgradeSandboxSession) Tools() []runner.Tool {
	return []runner.Tool{
		runner.FuncTool{
			Def: llm.ToolDefinition{Name: sandbox.ToolWriteFile},
			Fn: func(_ context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
				var args struct {
					Path    string `json:"path"`
					Content string `json:"content"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return runner.ToolOutput{IsError: true, Content: err.Error()}, err
				}
				s.files[args.Path] = []byte(args.Content)
				return runner.ToolOutput{Content: "ok"}, nil
			},
		},
	}
}
func (s *fakeUpgradeSandboxSession) Close(context.Context) error { return nil }
func (s *fakeUpgradeSandboxSession) SetOutcome(outcome string)   { s.closedOutcome = outcome }
func (s *fakeUpgradeSandboxSession) ReadWorkspaceFile(_ context.Context, relPath string) ([]byte, error) {
	b, ok := s.files[relPath]
	if !ok {
		return nil, errors.New("file not found")
	}
	return append([]byte(nil), b...), nil
}
func (s *fakeUpgradeSandboxSession) WriteWorkspaceFile(_ context.Context, relPath string, content []byte) error {
	s.files[relPath] = append([]byte(nil), content...)
	return nil
}
func (s *fakeUpgradeSandboxSession) RunValidation(_ context.Context, cmds []string) (*sandbox.ValidationResult, error) {
	if s.validateFn != nil {
		return s.validateFn(s.files, cmds), nil
	}
	cmdRes := make([]sandbox.ValidationCommandResult, 0, len(cmds))
	for _, c := range cmds {
		cmdRes = append(cmdRes, sandbox.ValidationCommandResult{Command: c, ExitCode: 0, Duration: "10ms"})
	}
	return &sandbox.ValidationResult{Passed: true, Commands: cmdRes, Log: "flate ok\nkubeconform ok"}, nil
}
func (s *fakeUpgradeSandboxSession) ExtractDiff(_ context.Context) (*sandbox.DiffResult, error) {
	diff := &sandbox.DiffResult{}
	for p, cur := range s.files {
		if strings.HasPrefix(p, sandbox.FaberContextDir+"/") {
			continue
		}
		orig := s.baseFiles[p]
		if string(orig) != string(cur) {
			diff.Additions = append(diff.Additions, sandbox.FileChange{
				Path:       p,
				Content:    append([]byte(nil), cur...),
				OldContent: append([]byte(nil), orig...),
			})
			diff.ChangedFiles++
			diff.ChangedLines += 2
			diff.UnifiedDiff += "--- a/" + p + "\n+++ b/" + p + "\n-old\n+new\n"
		}
	}
	return diff, nil
}

type fakeUpgradeSandboxProvider struct {
	acquireCount atomic.Int32
	baseFiles    map[string][]byte
	validateFn   func(attempt int32, files map[string][]byte, cmds []string) *sandbox.ValidationResult
}

func (p *fakeUpgradeSandboxProvider) Acquire(_ context.Context, runID string) (runner.SandboxSession, error) {
	n := p.acquireCount.Add(1)
	clonedBase := make(map[string][]byte, len(p.baseFiles))
	clonedCur := make(map[string][]byte, len(p.baseFiles))
	for k, v := range p.baseFiles {
		clonedBase[k] = append([]byte(nil), v...)
		clonedCur[k] = append([]byte(nil), v...)
	}
	return &fakeUpgradeSandboxSession{
		claimName: "claim-" + runID,
		baseFiles: clonedBase,
		files:     clonedCur,
		validateFn: func(files map[string][]byte, cmds []string) *sandbox.ValidationResult {
			if p.validateFn != nil {
				return p.validateFn(n, files, cmds)
			}
			cmdRes := make([]sandbox.ValidationCommandResult, 0, len(cmds))
			for _, c := range cmds {
				cmdRes = append(cmdRes, sandbox.ValidationCommandResult{Command: c, ExitCode: 0, Duration: "10ms"})
			}
			return &sandbox.ValidationResult{Passed: true, Commands: cmdRes, Log: "validation ok"}
		},
	}, nil
}

type recordingUpgradePRSink struct {
	reqs []PRSinkRequest
}

func (s *recordingUpgradePRSink) OpenOrUpdatePR(_ context.Context, req PRSinkRequest) (*faberv1beta1.PullRequestStatus, error) {
	s.reqs = append(s.reqs, req)
	return &faberv1beta1.PullRequestStatus{
		URL:       "https://github.com/acme/gitops/pull/42",
		Number:    42,
		Branch:    "agent/dep-upgrader/upgrade-app",
		CommitSHA: "abc1234567890",
		Verified:  true,
		State:     faberv1beta1.PullRequestStateOpen,
	}, nil
}

type countingMockLLM struct {
	calls        atomic.Int32
	lastMessages []llm.Message
	fn           func(call int32, req llm.Request) (*llm.Response, error)
}

func (m *countingMockLLM) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	n := m.calls.Add(1)
	m.lastMessages = append([]llm.Message(nil), req.Messages...)
	if m.fn != nil {
		return m.fn(n, req)
	}
	return &llm.Response{
		Content: `{"action":"open_pr","title":"chore(deps): migrate app","summary":"Migrated breaking value key cleanly."}`,
	}, nil
}

func makeUpgradeTestObjects(t *testing.T, trustLevel faberv1beta1.TrustLevel, runInput upgrades.RunInput) (
	*runtime.Scheme,
	*faberv1beta1.Connector,
	*faberv1beta1.Repository,
	*faberv1beta1.Playbook,
	*faberv1beta1.Automation,
	*faberv1beta1.AutomationRun,
) {
	t.Helper()
	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}

	llmConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-default", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:    faberv1beta1.ConnectorTypeLLM,
			Default: true,
			URL:     "http://litellm.local:4000/v1",
			Config: map[string]string{
				"protocol": "openai-responses",
				"model":    "mock-model",
			},
		},
	}

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:    faberv1beta1.ValidatorModeImage,
				Command: []string{"flate && kubeconform"},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
		},
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Apply dependency upgrades safely.",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{Variant: "gitops"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "open-upgrade-pr",
					Kind:    faberv1beta1.ActionKindOpenPR,
					Ceiling: faberv1beta1.TrustLevelAuto,
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{
					Name:   "pr-route",
					When:   `output.action == "open_pr"`,
					Action: "open-upgrade-pr",
				},
			},
		},
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			Trust:          trustLevel,
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "gitops-upgrader"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "gitops"}},
			ConnectorRefs:  []faberv1beta1.LocalObjectRef{{Name: "llm-default"}},
		},
	}

	rawInput, err := json.Marshal(upgrades.BuildRunInputMap(runInput))
	if err != nil {
		t.Fatalf("marshal run input: %v", err)
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade-run-1", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "dep-upgrader"},
			TriggerSource: "dependency_scan",
			DedupeKey:     "upgrade-demo-app",
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	return sch, llmConn, repo, pb, auto, run
}

func TestUpgradeFastPathZeroLLMCallsAndVerifiedPRMarker(t *testing.T) {
	t.Parallel()

	manifest := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: demo\nspec:\n  values:\n    image:\n      repository: ghcr.io/acme/demo\n      tag: 1.2.3\n"
	deps, err := upgrades.ExtractRepository(map[string][]byte{
		"kubernetes/apps/default/demo/helmrelease.yaml": []byte(manifest),
	}, upgrades.ScanOptions{})
	if err != nil || len(deps) != 1 {
		t.Fatalf("ExtractRepository got %d deps, err=%v", len(deps), err)
	}

	runIn := upgrades.RunInput{
		Repo:             "acme/gitops",
		Key:              "ghcr.io/acme/demo@1.2.4",
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      "ghcr.io/acme/demo",
		UpdateType:       upgrades.UpdateTypePatch,
		FastPathEligible: true,
		Changes: []upgrades.VersionChange{
			{Dependency: deps[0], NewVersion: "1.2.4"},
		},
		PreflightSignals: upgrades.PreflightSignals{Healthy: true},
	}

	sch, llmConn, repo, pb, auto, run := makeUpgradeTestObjects(t, faberv1beta1.TrustLevelAuto, runIn)
	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(llmConn, repo, pb, auto, run).
		Build()

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "fastpath.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	llmMock := &countingMockLLM{}
	prSink := &recordingUpgradePRSink{}
	sbProv := &fakeUpgradeSandboxProvider{
		baseFiles: map[string][]byte{
			"kubernetes/apps/default/demo/helmrelease.yaml": []byte(manifest),
		},
	}

	reconciler := &AutomationRunReconciler{
		Client:          k8sClient,
		Scheme:          sch,
		Store:           st,
		SandboxProvider: sbProv,
		RouteExecutor:   &RouteExecutor{K8sClient: k8sClient, PRSink: prSink},
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return llmMock, nil
		},
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile fast path: %v", err)
	}

	// Must execute with strictly 0 LLM calls!
	if gotCalls := llmMock.calls.Load(); gotCalls != 0 {
		t.Fatalf("expected 0 LLM calls on fast path, got %d", gotCalls)
	}

	var updated faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval (HITL default) phase, got %s (err=%q)", updated.Status.Phase, updated.Status.Error)
	}
	if updated.Status.Evidence == nil || updated.Status.Evidence.VerdictDigest == "" {
		t.Fatalf("expected sealed SHA-256 verdict digest before approval, got %+v", updated.Status.Evidence)
	}

	// Approve the HITL checkpoint and reconcile to open the verified PR (still 0 LLM calls!).
	if _, err := st.DecideCheckpoint(context.Background(), updated.Status.TranscriptRef, store.ApprovalDecisionApproved, "alice", "approved", time.Now().UTC()); err != nil {
		t.Fatalf("DecideCheckpoint: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile after approval: %v", err)
	}
	if gotCalls := llmMock.calls.Load(); gotCalls != 0 {
		t.Fatalf("expected 0 LLM calls after HITL resume on fast path, got %d", gotCalls)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}, &updated); err != nil {
		t.Fatalf("get final run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded phase after approval, got %s (err=%q)", updated.Status.Phase, updated.Status.Error)
	}

	if len(prSink.reqs) != 1 {
		t.Fatalf("expected 1 PR sync call, got %d", len(prSink.reqs))
	}
	prReq := prSink.reqs[0]
	if prReq.Title != "chore(deps): update demo 1.2.3 to 1.2.4" {
		t.Fatalf("Title = %q, want chore(deps): update demo 1.2.3 to 1.2.4", prReq.Title)
	}
	if prReq.VerifiedRunName != "upgrade-run-1" {
		t.Fatalf("VerifiedRunName = %q, want upgrade-run-1", prReq.VerifiedRunName)
	}
	if prReq.VerdictDigest != updated.Status.Evidence.VerdictDigest {
		t.Fatalf("VerdictDigest = %q, want %q", prReq.VerdictDigest, updated.Status.Evidence.VerdictDigest)
	}
	if strings.TrimSpace(prReq.UpstreamSummary) == "" {
		t.Fatalf("expected UpstreamSummary populated on fast-path upgrade PR")
	}
	for _, wantLabel := range []string{"faber", "dependencies", "patch", upgrades.VerifiedUpgradeLabel} {
		hasLabel := false
		for _, l := range prReq.Labels {
			if l == wantLabel {
				hasLabel = true
				break
			}
		}
		if !hasLabel {
			t.Fatalf("expected label %q on upgrade PR, got %v", wantLabel, prReq.Labels)
		}
	}

	body := forgetypes.BuildPRBody(forge.SyncPRRequest{
		PolicyName:          auto.Name,
		RunID:               updated.Name,
		Summary:             "Updated demo",
		VerifiedRunName:     prReq.VerifiedRunName,
		VerdictDigest:       prReq.VerdictDigest,
		RenderedDiffSummary: prReq.RenderedDiffSummary,
		UpstreamSummary:     prReq.UpstreamSummary,
		Diff:                prReq.Diff,
		Validation:          prReq.Validation,
	})
	if !strings.Contains(body, "### What Changed Upstream") {
		t.Fatalf("PR body missing What Changed Upstream section:\n%s", body)
	}
	wantMarker := upgrades.FormatVerifiedRunMarker("upgrade-run-1", updated.Status.Evidence.VerdictDigest)
	if !strings.Contains(body, wantMarker) {
		t.Fatalf("PR body missing verified-run marker %q:\n%s", wantMarker, body)
	}
}

func TestUpgradeFastPathFailureEscalatesInsideSameRun(t *testing.T) {
	t.Parallel()

	manifest := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: demo\nspec:\n  values:\n    image:\n      repository: ghcr.io/acme/demo\n      tag: 1.2.3\n    oldKey: true\n"
	deps, err := upgrades.ExtractRepository(map[string][]byte{
		"kubernetes/apps/default/demo/helmrelease.yaml": []byte(manifest),
	}, upgrades.ScanOptions{})
	if err != nil || len(deps) != 1 {
		t.Fatalf("ExtractRepository got %d deps, err=%v", len(deps), err)
	}

	runIn := upgrades.RunInput{
		Repo:             "acme/gitops",
		Key:              "ghcr.io/acme/demo@1.2.4",
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      "ghcr.io/acme/demo",
		UpdateType:       upgrades.UpdateTypePatch,
		FastPathEligible: true,
		Changes: []upgrades.VersionChange{
			{Dependency: deps[0], NewVersion: "1.2.4"},
		},
		PreflightSignals: upgrades.PreflightSignals{Healthy: true},
	}

	sch, llmConn, repo, pb, auto, run := makeUpgradeTestObjects(t, faberv1beta1.TrustLevelAuto, runIn)
	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(llmConn, repo, pb, auto, run).
		Build()

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "escalate.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	// Attempt 1 (fast path) fails schema validation; Attempt 2 (escalated AI) succeeds after migration!
	sbProv := &fakeUpgradeSandboxProvider{
		baseFiles: map[string][]byte{
			"kubernetes/apps/default/demo/helmrelease.yaml": []byte(manifest),
		},
		validateFn: func(attempt int32, files map[string][]byte, cmds []string) *sandbox.ValidationResult {
			content := string(files["kubernetes/apps/default/demo/helmrelease.yaml"])
			cmd := "flate && kubeconform"
			if len(cmds) > 0 {
				cmd = cmds[0]
			}
			if attempt == 1 || strings.Contains(content, "oldKey:") {
				return &sandbox.ValidationResult{
					Passed:   false,
					Commands: []sandbox.ValidationCommandResult{{Command: cmd, ExitCode: 1, Duration: "10ms"}},
					Log:      "schema error: oldKey was removed in 1.2.4, migrate to newKey",
				}
			}
			return &sandbox.ValidationResult{
				Passed:   true,
				Commands: []sandbox.ValidationCommandResult{{Command: cmd, ExitCode: 0, Duration: "10ms"}},
				Log:      "flate ok\nkubeconform ok",
			}
		},
	}

	llmMock := &countingMockLLM{
		fn: func(call int32, _ llm.Request) (*llm.Response, error) {
			if call == 1 {
				migrated := strings.ReplaceAll(strings.ReplaceAll(manifest, "1.2.3", "1.2.4"), "oldKey: true", "newKey: true")
				args, merr := json.Marshal(map[string]string{
					"path":    "kubernetes/apps/default/demo/helmrelease.yaml",
					"content": migrated,
				})
				if merr != nil {
					return nil, merr
				}
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{ID: "tc-1", Name: sandbox.ToolWriteFile, Arguments: args}},
				}, nil
			}
			return &llm.Response{
				Content: `{"action":"open_pr","title":"chore(deps): migrate demo to 1.2.4","summary":"Migrated oldKey to newKey after fast-path validation caught schema break."}`,
			}, nil
		},
	}

	prSink := &recordingUpgradePRSink{}
	var capturedBundle *sandbox.RepoBundle
	var briefCalled atomic.Bool

	reconciler := &AutomationRunReconciler{
		Client:        k8sClient,
		Scheme:        sch,
		Store:         st,
		RouteExecutor: &RouteExecutor{K8sClient: k8sClient, PRSink: prSink},
		SandboxFactory: func(_ context.Context, req SandboxBuildRequest) (runner.SandboxProvider, error) {
			capturedBundle = req.RepoBundle
			return sbProv, nil
		},
		UpstreamBriefBuilder: func(_ context.Context, req upgrades.UpstreamBriefRequest) (*upgrades.UpstreamBrief, error) {
			briefCalled.Store(true)
			return &upgrades.UpstreamBrief{
				PackageName:   req.Dependency.PackageName,
				UpstreamOwner: "acme",
				UpstreamRepo:  "demo",
				OldTag:        req.OldTag,
				NewTag:        req.NewTag,
				Releases: []datasource.Release{
					{Version: "1.2.4", Title: "1.2.4", Body: "Renamed oldKey to newKey."},
				},
			}, nil
		},
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return llmMock, nil
		},
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile escalated path: %v", err)
	}

	if !briefCalled.Load() {
		t.Fatal("expected controller-side UpstreamBriefBuilder to run")
	}
	if capturedBundle == nil || len(capturedBundle.ReadOnlyContextFiles["upstream-diff.md"]) == 0 {
		t.Fatalf("expected /workspace/.faber-context/upstream-diff.md mounted read-only in RepoBundle, got %+v", capturedBundle)
	}
	// Verify PrepareRepoBundle packs upstream-diff.md separately and excludes it from BaseFiles.
	prepared, err := sandbox.PrepareRepoBundle(capturedBundle)
	if err != nil {
		t.Fatalf("PrepareRepoBundle: %v", err)
	}
	if _, leaked := prepared.BaseFiles[".faber-context/upstream-diff.md"]; leaked {
		t.Fatal("upstream-diff.md must be excluded from BaseFiles")
	}
	if len(prepared.ContextTarGz) == 0 {
		t.Fatal("expected ContextTarGz containing read-only upstream-diff.md")
	}

	// Fast path failed (attempt 1), then escalated to LLM (attempt 2) inside the SAME AutomationRun!
	if llmMock.calls.Load() == 0 {
		t.Fatal("expected LLM to run after fast-path validation failure")
	}
	var updated faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval after escalation, got %s (err=%q)", updated.Status.Phase, updated.Status.Error)
	}
	if _, err := st.DecideCheckpoint(context.Background(), updated.Status.TranscriptRef, store.ApprovalDecisionApproved, "alice", "approved", time.Now().UTC()); err != nil {
		t.Fatalf("DecideCheckpoint escalated: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile escalated after approval: %v", err)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}, &updated); err != nil {
		t.Fatalf("get final escalated run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded after approval, got %s (err=%q)", updated.Status.Phase, updated.Status.Error)
	}
	if len(prSink.reqs) != 1 {
		t.Fatalf("expected ONE clean verified PR after escalation, got %d", len(prSink.reqs))
	}
}

func TestFanOutTriageAndImpactMatrix(t *testing.T) {
	t.Parallel()

	runIn := &upgrades.RunInput{
		PackageName: "ghcr.io/bjw-s-labs/helm/app-template",
		UpdateType:  upgrades.UpdateTypeMajor,
		Kind:        upgrades.UpgradeKindSharedOCIAtomic,
		FanOut: &upgrades.FanOutInfo{
			Strategy:         upgrades.FanOutStrategyAtomicHITL,
			Threshold:        3,
			AffectedReleases: []string{"sonarr", "radarr", "postgres-cnpg"},
		},
		Changes: []upgrades.VersionChange{
			{
				Dependency: upgrades.Dependency{
					File:             "kubernetes/apps/shared/app-template-oci.yaml",
					Manager:          faberv1beta1.DependencyManagerFluxOCI,
					PackageName:      "ghcr.io/bjw-s-labs/helm/app-template",
					AffectedReleases: []string{"sonarr", "radarr", "postgres-cnpg"},
				},
				NewVersion: "4.0.0",
			},
		},
	}

	triage := TriageFanOutApps(context.Background(), FanOutTriageInput{
		Upgrade:        runIn,
		ProtectedPaths: []string{"kubernetes/apps/database/**"},
		FailingApps: map[string]string{
			"radarr": "values.persistence.config.mountPath moved to globalMounts",
		},
	})
	if len(triage) != 3 {
		t.Fatalf("triage count = %d, want 3: %+v", len(triage), triage)
	}
	byApp := make(map[string]upgrades.AppTriageResult, len(triage))
	for _, it := range triage {
		byApp[it.App] = it
	}
	if byApp["sonarr"].Category != upgrades.TriageCategoryClean {
		t.Fatalf("expected sonarr to be %q, got %q", upgrades.TriageCategoryClean, byApp["sonarr"].Category)
	}
	if byApp["radarr"].Category != upgrades.TriageCategoryMigrationNeeded {
		t.Fatalf("expected radarr to be %q, got %q", upgrades.TriageCategoryMigrationNeeded, byApp["radarr"].Category)
	}
	if byApp["postgres-cnpg"].Category != upgrades.TriageCategoryProtected {
		t.Fatalf("expected postgres-cnpg to be %q, got %q", upgrades.TriageCategoryProtected, byApp["postgres-cnpg"].Category)
	}

	prompt, matrix := BuildEscalatedUpgradePrompt(runIn, triage, "shared OCI chart major bump")
	if !strings.Contains(prompt, upgrades.UpstreamDiffMountPath) {
		t.Fatalf("expected prompt to reference %s:\n%s", upgrades.UpstreamDiffMountPath, prompt)
	}
	if !strings.Contains(prompt, "`radarr`") {
		t.Fatalf("expected failing app radarr in prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "- `sonarr`") {
		t.Fatalf("expected clean app sonarr to be omitted from LLM migration list:\n%s", prompt)
	}
	for _, want := range []string{"| `sonarr` |", "Zero-diff / clean", "| `radarr` |", "Migration needed", "| `postgres-cnpg` |", "Protected / stateful"} {
		if !strings.Contains(matrix, want) {
			t.Fatalf("impact matrix missing %q:\n%s", want, matrix)
		}
	}
}

func TestUpgradeFastPathObserveModeZeroLLMAndBypassSoak(t *testing.T) {
	t.Parallel()

	manifest := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: plex-next\nspec:\n  values:\n    controllers:\n      plex:\n        containers:\n          app:\n            image:\n              repository: ghcr.io/home-operations/plex\n              tag: 1.43.0\n"
	deps, err := upgrades.ExtractRepository(map[string][]byte{
		"kubernetes/apps/media/plex-next/app/helmrelease.yaml": []byte(manifest),
	}, upgrades.ScanOptions{})
	if err != nil || len(deps) != 1 {
		t.Fatalf("ExtractRepository got %d deps, err=%v", len(deps), err)
	}

	// Simulate an externally exposed k8s-image patch with BypassSoak=true running in Observe mode,
	// even if FastPathEligible was not pre-populated and validation logs print unchanged PVC manifests.
	runIn := upgrades.RunInput{
		Repo:             "acme/gitops",
		Key:              "ghcr.io/home-operations/plex@1.43.1",
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      "ghcr.io/home-operations/plex",
		UpdateType:       upgrades.UpdateTypePatch,
		FastPathEligible: false,
		SoakBypassed:     true,
		BypassSoakReason: "external_exposure",
		Changes: []upgrades.VersionChange{
			{Dependency: deps[0], NewVersion: "1.43.1"},
		},
		PreflightSignals: upgrades.PreflightSignals{
			Healthy:           true,
			ExternallyExposed: true,
			BypassSoak:        true,
			BypassSoakReason:  "external_exposure",
		},
	}

	sch, llmConn, repo, pb, auto, run := makeUpgradeTestObjects(t, faberv1beta1.TrustLevelObserve, runIn)
	// Match gitops-dependency-upgrader route condition (checking destructive & injectionDetected).
	pb.Spec.Routes[0].When = `output.action == "open_pr" && (!has(output.destructive) || !output.destructive) && (!has(output.injectionDetected) || !output.injectionDetected)`

	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(llmConn, repo, pb, auto, run).
		Build()

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "observe-fastpath.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	llmMock := &countingMockLLM{}
	prSink := &recordingUpgradePRSink{}
	sbProv := &fakeUpgradeSandboxProvider{
		baseFiles: map[string][]byte{
			"kubernetes/apps/media/plex-next/app/helmrelease.yaml": []byte(manifest),
		},
		validateFn: func(_ int32, _ map[string][]byte, cmds []string) *sandbox.ValidationResult {
			cmd := "flate && kubeconform"
			if len(cmds) > 0 {
				cmd = cmds[0]
			}
			// Simulate rendered chart/validator output mentioning an unchanged PVC & ClusterRole
			// to ensure inspectFastPathRenderedDiff does not falsely escalate.
			return &sandbox.ValidationResult{
				Passed:   true,
				Commands: []sandbox.ValidationCommandResult{{Command: cmd, ExitCode: 0, Duration: "12ms"}},
				Log:      "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: plex-config\n---\nkind: ClusterRole\nkubeconform summary: 12 valid",
			}
		},
	}

	reconciler := &AutomationRunReconciler{
		Client:          k8sClient,
		Scheme:          sch,
		Store:           st,
		SandboxProvider: sbProv,
		RouteExecutor:   &RouteExecutor{K8sClient: k8sClient, PRSink: prSink},
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return llmMock, nil
		},
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile Observe fast path: %v", err)
	}

	// Must complete cleanly at $0 with strictly 0 LLM calls and 0 PRs opened!
	if gotCalls := llmMock.calls.Load(); gotCalls != 0 {
		t.Fatalf("expected 0 LLM calls on Observe fast path, got %d", gotCalls)
	}
	if len(prSink.reqs) != 0 {
		t.Fatalf("expected 0 PR writes in Observe mode, got %d", len(prSink.reqs))
	}

	var updated faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded in Observe mode, got %s (err=%q)", updated.Status.Phase, updated.Status.Error)
	}
	if updated.Status.Steps != 0 {
		t.Fatalf("expected 0 LLM steps, got %d", updated.Status.Steps)
	}
	if updated.Status.Evidence == nil || updated.Status.Evidence.VerdictDigest == "" || updated.Status.Evidence.DiffFiles != 1 {
		t.Fatalf("expected sealed status.evidence on Observe fast path, got %+v", updated.Status.Evidence)
	}
	if updated.Status.TrustDecision == nil || updated.Status.TrustDecision.Effective != faberv1beta1.TrustLevelObserve {
		t.Fatalf("expected Observe trust decision, got %+v", updated.Status.TrustDecision)
	}
	if len(updated.Status.ActionResults) != 1 || updated.Status.ActionResults[0].Status != "observe" {
		t.Fatalf("expected observe action result, got %+v", updated.Status.ActionResults)
	}
	if updated.Status.Output == nil || !strings.Contains(string(updated.Status.Output.Raw), `"upgradeMode":"fast_path"`) ||
		!strings.Contains(string(updated.Status.Output.Raw), `"renderedDiffSummary"`) {
		t.Fatalf("expected fast-path rendered diff summary in status.output, got %+v", updated.Status.Output)
	}
}

func TestUpgradeFastPathEscalatesWhenPinnedImageMissingNewDigest(t *testing.T) {
	t.Parallel()

	const manifestPath = "kubernetes/apps/media/plex/app/helmrelease.yaml"
	const originalManifest = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: plex
  namespace: media
spec:
  values:
    controllers:
      plex:
        containers:
          app:
            image:
              repository: ghcr.io/home-operations/plex-next
              tag: 1.43.5.11079@sha256:4f9aa7fd981d03eca29a98e29159b5273ed411f4a61ec8c70a57c11343355d04
`
	deps, err := upgrades.ExtractRepository(map[string][]byte{manifestPath: []byte(originalManifest)}, upgrades.ScanOptions{})
	if err != nil || len(deps) != 1 {
		t.Fatalf("ExtractRepository = (%d, %v), want 1", len(deps), err)
	}

	upgradeIn := upgrades.RunInput{
		Repo:             "janpuc/home-ops",
		Key:              "plex-next-missing-digest",
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      deps[0].PackageName,
		UpdateType:       upgrades.UpdateTypePatch,
		FastPathEligible: true,
		Changes: []upgrades.VersionChange{{
			Dependency: deps[0],
			NewVersion: "1.43.6.11212",
			NewDigest:  "", // intentionally empty on a digest-pinned image
		}},
	}
	sch, llmConn, repo, pb, auto, run := makeUpgradeTestObjects(t, faberv1beta1.TrustLevelObserve, upgradeIn)
	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
		WithObjects(llmConn, repo, pb, auto, run).
		Build()

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "missing-digest.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	llmMock := &countingMockLLM{
		fn: func(_ int32, _ llm.Request) (*llm.Response, error) {
			return &llm.Response{
				Model: "test-model",
				ToolCalls: []llm.ToolCall{{
					ID:   "call-submit",
					Name: "submit_result",
					Arguments: json.RawMessage(`{
						"action": "noop",
						"summary": "Escalated cleanly because NewDigest was empty"
					}`),
				}},
			}, nil
		},
	}
	var validatedFastPath atomic.Bool
	sbProv := &fakeUpgradeSandboxProvider{
		baseFiles: map[string][]byte{manifestPath: []byte(originalManifest)},
		validateFn: func(attempt int32, _ map[string][]byte, _ []string) *sandbox.ValidationResult {
			if attempt == 1 {
				validatedFastPath.Store(true)
			}
			return &sandbox.ValidationResult{Passed: true}
		},
	}
	reconciler := &AutomationRunReconciler{
		Client:          k8sClient,
		Scheme:          sch,
		Store:           st,
		SandboxProvider: sbProv,
		RouteExecutor:   &RouteExecutor{K8sClient: k8sClient},
		LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
			return llmMock, nil
		},
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
	}); err != nil {
		t.Fatalf("Reconcile missing-digest escalation: %v", err)
	}

	if gotCalls := llmMock.calls.Load(); gotCalls != 1 {
		t.Fatalf("expected escalation to 1 LLM call when pinned image misses NewDigest, got %d", gotCalls)
	}
	if validatedFastPath.Load() {
		t.Fatal("expected fast path to bail before writing or validating mismatched tag@old-digest")
	}
}

func TestUpgradeFastPathEscalatesOnUpstreamCodeOrOCIChanges(t *testing.T) {
	t.Parallel()

	manifest := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: demo\nspec:\n  values:\n    image:\n      repository: ghcr.io/acme/demo\n      tag: 1.2.3\n"
	deps, err := upgrades.ExtractRepository(map[string][]byte{
		"kubernetes/apps/default/demo/helmrelease.yaml": []byte(manifest),
	}, upgrades.ScanOptions{})
	if err != nil || len(deps) != 1 {
		t.Fatalf("ExtractRepository got %d deps, err=%v", len(deps), err)
	}

	cases := []struct {
		name  string
		brief *upgrades.UpstreamBrief
	}{
		{
			name: "deployed key hit escalates",
			brief: &upgrades.UpstreamBrief{
				PackageName:   "ghcr.io/acme/demo",
				UpstreamOwner: "acme",
				UpstreamRepo:  "demo",
				OldTag:        "1.2.3",
				NewTag:        "1.2.4",
				CompareURL:    "https://github.com/acme/demo/compare/1.2.3...1.2.4",
				DeployedKeyHits: []upgrades.UpstreamFileMatch{{
					Filename:       "cmd/main.go",
					Status:         "modified",
					MatchedEnvKeys: []string{"DEMO_TOKEN"},
				}},
			},
		},
		{
			name: "OCI runtime diff escalates",
			brief: &upgrades.UpstreamBrief{
				PackageName:   "ghcr.io/acme/demo",
				UpstreamOwner: "acme",
				UpstreamRepo:  "demo",
				OldTag:        "1.2.3",
				NewTag:        "1.2.4",
				OCIDiff: &upgrades.OCIConfigDiff{
					UserChanged: true,
					OldUser:     "0",
					NewUser:     "65532",
				},
			},
		},
		{
			name: "relevant upstream config file escalates",
			brief: &upgrades.UpstreamBrief{
				PackageName:   "ghcr.io/acme/demo",
				UpstreamOwner: "acme",
				UpstreamRepo:  "demo",
				OldTag:        "1.2.3",
				NewTag:        "1.2.4",
				RelevantFiles: []upgrades.UpstreamFileMatch{{
					Filename: "charts/demo/values.yaml",
					Status:   "modified",
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runIn := upgrades.RunInput{
				Repo:             "acme/gitops",
				Key:              "ghcr.io/acme/demo@1.2.4",
				Kind:             upgrades.UpgradeKindSingle,
				PackageName:      "ghcr.io/acme/demo",
				UpdateType:       upgrades.UpdateTypePatch,
				FastPathEligible: true,
				Changes: []upgrades.VersionChange{
					{Dependency: deps[0], NewVersion: "1.2.4"},
				},
				PreflightSignals: upgrades.PreflightSignals{Healthy: true},
			}

			sch, llmConn, repo, pb, auto, run := makeUpgradeTestObjects(t, faberv1beta1.TrustLevelAuto, runIn)
			k8sClient := fake.NewClientBuilder().
				WithScheme(sch).
				WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
				WithObjects(llmConn, repo, pb, auto, run).
				Build()

			st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "esc.db")})
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			defer func() {
				if closeErr := st.Close(); closeErr != nil {
					t.Errorf("close sqlite: %v", closeErr)
				}
			}()

			sbProv := &fakeUpgradeSandboxProvider{
				baseFiles: map[string][]byte{
					"kubernetes/apps/default/demo/helmrelease.yaml": []byte(manifest),
				},
			}
			llmMock := &countingMockLLM{
				fn: func(call int32, _ llm.Request) (*llm.Response, error) {
					if call == 1 {
						updated := strings.ReplaceAll(manifest, "1.2.3", "1.2.4")
						args, merr := json.Marshal(map[string]string{
							"path":    "kubernetes/apps/default/demo/helmrelease.yaml",
							"content": updated,
						})
						if merr != nil {
							return nil, merr
						}
						return &llm.Response{
							ToolCalls: []llm.ToolCall{{ID: "tc-1", Name: sandbox.ToolWriteFile, Arguments: args}},
						}, nil
					}
					// Intentionally return a noisy non-standard LLM title to prove deterministic override.
					return &llm.Response{
						Content: `{"action":"open_pr","title":"Bump ghcr.io/acme/demo 1.2.3 \u2192 1.2.4!!","summary":"Checked upstream changes and updated demo."}`,
					}, nil
				},
			}
			prSink := &recordingUpgradePRSink{}
			var briefCalls atomic.Int32

			reconciler := &AutomationRunReconciler{
				Client:          k8sClient,
				Scheme:          sch,
				Store:           st,
				SandboxProvider: sbProv,
				RouteExecutor:   &RouteExecutor{K8sClient: k8sClient, PRSink: prSink},
				UpstreamBriefBuilder: func(_ context.Context, _ upgrades.UpstreamBriefRequest) (*upgrades.UpstreamBrief, error) {
					briefCalls.Add(1)
					return tc.brief, nil
				},
				LLMClientFactory: func(llm.ClientConfig) (llm.Client, error) {
					return llmMock, nil
				},
			}

			if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
			}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			if got := briefCalls.Load(); got != 1 {
				t.Fatalf("expected UpstreamBriefBuilder called exactly once, got %d", got)
			}
			if llmMock.calls.Load() == 0 {
				t.Fatal("expected fast path to escalate to LLM on upstream code/OCI changes")
			}

			var waiting faberv1beta1.AutomationRun
			if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"}, &waiting); err != nil {
				t.Fatalf("get waiting run: %v", err)
			}
			steps, err := st.ListSteps(context.Background(), waiting.Status.TranscriptRef)
			if err != nil {
				t.Fatalf("ListSteps: %v", err)
			}
			foundEsc := false
			for _, step := range steps {
				if step.Name == "upgrade_escalated" && strings.Contains(step.PayloadJSON, "upstream_code_changes_detected") {
					foundEsc = true
				}
			}
			if !foundEsc {
				t.Fatalf("expected upgrade_escalated step with reason upstream_code_changes_detected, got steps: %+v", steps)
			}

			if _, err := st.DecideCheckpoint(context.Background(), waiting.Status.TranscriptRef, store.ApprovalDecisionApproved, "alice", "approved", time.Now().UTC()); err != nil {
				t.Fatalf("DecideCheckpoint: %v", err)
			}
			if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: "faber", Name: "upgrade-run-1"},
			}); err != nil {
				t.Fatalf("Reconcile after approval: %v", err)
			}

			if len(prSink.reqs) != 1 {
				t.Fatalf("expected 1 PR sync call, got %d", len(prSink.reqs))
			}
			prReq := prSink.reqs[0]
			if prReq.Title != "chore(deps): update demo 1.2.3 to 1.2.4" {
				t.Fatalf("LLM PR title was not deterministically normalized: got %q", prReq.Title)
			}
			if strings.TrimSpace(prReq.UpstreamSummary) == "" {
				t.Fatal("expected UpstreamSummary preserved across HITL checkpoint and passed to PR")
			}
			for _, wantLabel := range []string{"faber", "dependencies", "patch", upgrades.VerifiedUpgradeLabel} {
				found := false
				for _, l := range prReq.Labels {
					if l == wantLabel {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected label %q on upgrade PR, got %v", wantLabel, prReq.Labels)
				}
			}
		})
	}
}

func TestAITLGatekeeperPromptIncludesUpstreamSummaryAndRevertTitleFormat(t *testing.T) {
	t.Parallel()

	prompt := buildAITLGatekeeperPrompt(AITLGatekeeperRequest{
		PRNumber:        42,
		VerifiedHeadSHA: "abcdef123456",
		UpstreamSummary: "- Source diff: [Compare `0.2.0...0.2.1`](https://github.com/spegel-org/spegel/compare/v0.2.0...v0.2.1) (2 commits)\n- OCI image runtime: No OCI image runtime changes",
		Diff:            &sandbox.DiffResult{UnifiedDiff: "--- a/hr.yaml\n+++ b/hr.yaml\n-tag: 0.2.0\n+tag: 0.2.1\n"},
	}, &forge.PRChecksResult{State: forge.PRCheckStatePassing, Summary: "passing"})

	for _, want := range []string{
		"### What Changed Upstream",
		"Compare `0.2.0...0.2.1`",
		"No OCI image runtime changes",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("AITL prompt missing %q:\n%s", want, prompt)
		}
	}

	rawInput, err := json.Marshal(upgrades.BuildRunInputMap(upgrades.RunInput{
		PackageName: "ghcr.io/spegel-org/spegel",
		UpdateType:  upgrades.UpdateTypePatch,
	}))
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	run := &faberv1beta1.AutomationRun{
		Spec: faberv1beta1.AutomationRunSpec{
			Input: &apiextensionsv1.JSON{Raw: rawInput},
		},
		Status: faberv1beta1.AutomationRunStatus{
			PR: &faberv1beta1.PullRequestStatus{Number: 42},
		},
	}
	revTitle := buildRevertPRTitle(run, "gitops-dependency-upgrader", "pod kube-system/spegel-0 container app waiting: CrashLoopBackOff")
	if revTitle != "revert(spegel): undo PR #42 (pod kube-system/spegel-0 container app waiting: CrashLoopBackOff)" {
		t.Fatalf("buildRevertPRTitle = %q", revTitle)
	}
}
