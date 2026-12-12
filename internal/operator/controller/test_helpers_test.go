package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/store"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber v1beta1 scheme: %v", err)
	}
	return sc
}

func newTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), store.Config{
		Driver:     store.DriverSQLite,
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if cErr := st.Close(); cErr != nil {
			t.Errorf("close test store: %v", cErr)
		}
	})
	return st
}

func newFakeClient(t *testing.T, sc *runtime.Scheme, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(
			&faberv1beta1.Connector{},
			&faberv1beta1.Repository{},
			&faberv1beta1.Playbook{},
			&faberv1beta1.Automation{},
			&faberv1beta1.AutomationRun{},
			&faberv1beta1.TrustPolicy{},
			&faberv1beta1.TargetCluster{},
		).
		WithObjects(objs...).
		Build()
}

func makeLLMKeySecret(ns, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Data:       map[string][]byte{"apiKey": []byte("sk-test-12345")},
	}
}

func makeDefaultLLMConnector(ns string) *faberv1beta1.Connector {
	return &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "default-llm"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeLLM,
			URL:       "http://litellm.local:4000/v1",
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "llm-secret", Key: "apiKey"},
			Default:   true,
			Config: map[string]string{
				"protocol": "openai-responses",
				"model":    "gpt-test",
			},
		},
	}
}

func makeTestRepository(ns, name string) *faberv1beta1.Repository {
	reqVal := true
	secScan := true
	return &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "faberops",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
				TokenSecretRef: &faberv1beta1.SecretKeyRef{
					Name: "forge-secret",
					Key:  "token",
				},
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:    faberv1beta1.ValidatorModeImage,
				Command: []string{"kubeconform -strict ."},
				SandboxTemplateRef: &faberv1beta1.ObjectRef{
					Name: "faber-sandbox",
				},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths:        []string{"kubernetes/apps/**"},
				DenyPaths:         faberv1beta1.DefaultHardDenyPaths(),
				MaxChangedFiles:   10,
				MaxChangedLines:   200,
				SecretScan:        &secScan,
				RequireValidation: &reqVal,
			},
		},
	}
}

func makeForgeSecret(ns string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "forge-secret"},
		Data:       map[string][]byte{"token": []byte("ghp-test-token")},
	}
}

type scriptLLMClient struct {
	mu        sync.Mutex
	responses []*llm.Response
	calls     []llm.Request
	err       error
	onCall    func(ctx context.Context, req llm.Request) (*llm.Response, error)
}

func (c *scriptLLMClient) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	c.mu.Lock()
	c.calls = append(c.calls, req)
	fn := c.onCall
	err := c.err
	var resp *llm.Response
	if len(c.responses) > 0 {
		resp = c.responses[0]
		if len(c.responses) > 1 {
			c.responses = c.responses[1:]
		}
	}
	c.mu.Unlock()

	if fn != nil {
		return fn(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return &llm.Response{
			Content: `{"action":"noop","summary":"nothing to change"}`,
			Usage:   llm.Usage{InputTokens: 100, OutputTokens: 20, CostUSD: 0.001},
		}, nil
	}
	return resp, nil
}

func (c *scriptLLMClient) CallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func staticLLMFactory(client llm.Client) LLMClientFactory {
	return func(llm.ClientConfig) (llm.Client, error) {
		return client, nil
	}
}

type fakeTier1Session struct {
	claimName  string
	diff       *sandbox.DiffResult
	validation *sandbox.ValidationResult
	valErr     error
	diffErr    error
	closed     atomic.Bool
	outcome    string
	valCalls   atomic.Int32
}

func (s *fakeTier1Session) ClaimName() string {
	if s.claimName == "" {
		return "sbx-test-claim"
	}
	return s.claimName
}

func (s *fakeTier1Session) Tools() []runner.Tool { return nil }

func (s *fakeTier1Session) Close(context.Context) error {
	s.closed.Store(true)
	return nil
}

func (s *fakeTier1Session) RunValidation(_ context.Context, _ []string) (*sandbox.ValidationResult, error) {
	s.valCalls.Add(1)
	if s.valErr != nil {
		return nil, s.valErr
	}
	if s.validation != nil {
		return s.validation, nil
	}
	return &sandbox.ValidationResult{
		Passed: true,
		Commands: []sandbox.ValidationCommandResult{
			{Command: "kubeconform -strict .", ExitCode: 0},
		},
		Log: "validation ok",
	}, nil
}

func (s *fakeTier1Session) ExtractDiff(context.Context) (*sandbox.DiffResult, error) {
	if s.diffErr != nil {
		return nil, s.diffErr
	}
	return s.diff, nil
}

func (s *fakeTier1Session) SetOutcome(outcome string) {
	s.outcome = outcome
}

type fakeSandboxProvider struct {
	session  *fakeTier1Session
	acquires atomic.Int32
}

func (p *fakeSandboxProvider) Acquire(context.Context, string) (runner.SandboxSession, error) {
	p.acquires.Add(1)
	return p.session, nil
}

type fakePRSink struct {
	mu       sync.Mutex
	requests []PRSinkRequest
	status   *faberv1beta1.PullRequestStatus
	err      error
}

func (s *fakePRSink) OpenOrUpdatePR(_ context.Context, req PRSinkRequest) (*faberv1beta1.PullRequestStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	if s.err != nil {
		return nil, s.err
	}
	if s.status != nil {
		return s.status, nil
	}
	return &faberv1beta1.PullRequestStatus{
		URL:       "https://github.com/faberops/home-ops/pull/101",
		Number:    101,
		Branch:    "agent/test/key",
		CommitSHA: "abc1234",
		Verified:  true,
		State:     faberv1beta1.PullRequestStateOpen,
	}, nil
}

func (s *fakePRSink) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

type fakeForgeClient struct {
	mu            sync.Mutex
	prCalls       []forge.SyncPRRequest
	closedPRs     []int
	closeComments []string
	commentCalls  []forge.CommentOnPRRequest
	reactionCalls []forge.AddReactionRequest
	issueCalls    []forge.CreateIssueRequest
	pushCalls     []forge.PushToPRRequest
	reviewCalls   []forge.PRReviewRequest
	statusCalls   []forge.CommitStatusRequest
	fetchedRefs   []string
	syncResult    *forge.SyncPRResult
	syncErr       error
	closeErr      error
	repoBundle    *sandbox.RepoBundle
	bundleErr     error
	autoMergeReqs []forge.AutoMergeRequest
	mergeCalls    []forge.AutoMergeRequest
	revertCalls   []forge.RevertPRRequest
	prInfo        *forge.PRInfo
	prInfoErr     error
	prChecks      *forge.PRChecksResult
	prChecksErr   error
	revertResult  *forge.RevertPRResult
	revertErr     error
	mergeErr      error
	collabPerms   map[string]forge.CollaboratorPermission
}

func (f *fakeForgeClient) Provider() faberv1beta1.ForgeProvider {
	return faberv1beta1.ForgeProviderGitHub
}

func (f *fakeForgeClient) FetchRepoBundle(_ context.Context, ref string, _ []string) (*sandbox.RepoBundle, error) {
	f.mu.Lock()
	f.fetchedRefs = append(f.fetchedRefs, ref)
	f.mu.Unlock()
	if f.bundleErr != nil {
		return nil, f.bundleErr
	}
	if f.repoBundle != nil {
		cp := *f.repoBundle
		return &cp, nil
	}
	return &sandbox.RepoBundle{}, nil
}

func (f *fakeForgeClient) SyncPullRequest(_ context.Context, req forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prCalls = append(f.prCalls, req)
	if f.syncErr != nil {
		return nil, f.syncErr
	}
	if f.syncResult != nil {
		return f.syncResult, nil
	}
	return &forge.SyncPRResult{
		Status: &faberv1beta1.PullRequestStatus{
			URL:       "https://github.com/faberops/home-ops/pull/77",
			Number:    77,
			Branch:    "agent/" + req.PolicyName + "/" + req.DedupeKey,
			CommitSHA: "deadbeef1234",
			Verified:  true,
			State:     faberv1beta1.PullRequestStateOpen,
		},
		Action: observability.PRActionOpened,
	}, nil
}

func (f *fakeForgeClient) GetPullRequestInfo(_ context.Context, _ int) (*forge.PRInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prInfoErr != nil {
		return nil, f.prInfoErr
	}
	if f.prInfo != nil {
		cp := *f.prInfo
		return &cp, nil
	}
	headSHA := "deadbeef1234"
	if f.syncResult != nil && f.syncResult.Status != nil && f.syncResult.Status.CommitSHA != "" {
		headSHA = f.syncResult.Status.CommitSHA
	}
	return &forge.PRInfo{
		State:   faberv1beta1.PullRequestStateOpen,
		HeadSHA: headSHA,
	}, nil
}

func (f *fakeForgeClient) ListPullRequestReviews(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (f *fakeForgeClient) ListPullRequestReviewComments(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (f *fakeForgeClient) ClosePullRequestWithComment(_ context.Context, prNumber int, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeComments = append(f.closeComments, comment)
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closedPRs = append(f.closedPRs, prNumber)
	return nil
}

func (f *fakeForgeClient) CreateIssue(_ context.Context, req forge.CreateIssueRequest) (*forge.IssueResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueCalls = append(f.issueCalls, req)
	return &forge.IssueResult{Number: 12, URL: "https://github.com/faberops/home-ops/issues/12"}, nil
}

func (f *fakeForgeClient) CommentOnPR(_ context.Context, req forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commentCalls = append(f.commentCalls, req)
	return &forge.CommentResult{ID: 99, URL: fmt.Sprintf("https://github.com/faberops/home-ops/pull/%d#issuecomment-99", req.PRNumber)}, nil
}

func (f *fakeForgeClient) AddReaction(_ context.Context, req forge.AddReactionRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reactionCalls = append(f.reactionCalls, req)
	return nil
}

func (f *fakeForgeClient) PushToPR(_ context.Context, req forge.PushToPRRequest) (*forge.PRResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushCalls = append(f.pushCalls, req)
	return &forge.PRResult{
		Number:    int32(req.PRNumber), // #nosec G115 -- test PR number
		URL:       fmt.Sprintf("https://github.com/faberops/home-ops/pull/%d", req.PRNumber),
		Branch:    "agent/fix/pr",
		CommitSHA: "feedface",
		Verified:  true,
	}, nil
}

func (f *fakeForgeClient) EnableAutoMerge(_ context.Context, req forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoMergeReqs = append(f.autoMergeReqs, req)
	return &forge.AutoMergeResult{Enabled: true}, nil
}

func (f *fakeForgeClient) MergePR(_ context.Context, req forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoMergeReqs = append(f.autoMergeReqs, req)
	f.mergeCalls = append(f.mergeCalls, req)
	if f.mergeErr != nil {
		return nil, f.mergeErr
	}
	sha := req.ExpectedHead
	if sha == "" {
		sha = "deadbeef1234"
	}
	return &forge.AutoMergeResult{
		PRNumber:    int32(req.PRNumber), // #nosec G115 -- test PR number
		Merged:      true,
		MergeMethod: req.MergeMethod,
		CommitSHA:   sha,
	}, nil
}

func (f *fakeForgeClient) CreatePRReview(_ context.Context, req forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reviewCalls = append(f.reviewCalls, req)
	return &forge.PRReviewResult{
		ID:    501,
		URL:   fmt.Sprintf("https://github.com/faberops/home-ops/pull/%d#pullrequestreview-501", req.PRNumber),
		Event: req.Event,
	}, nil
}

func (f *fakeForgeClient) SetCommitStatus(_ context.Context, req forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusCalls = append(f.statusCalls, req)
	return &forge.CommitStatusResult{ID: 601, State: req.State}, nil
}

func (f *fakeForgeClient) CheckCollaboratorPermission(_ context.Context, username string) (forge.CollaboratorPermission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.collabPerms != nil {
		if p, ok := f.collabPerms[username]; ok {
			return p, nil
		}
		return forge.CollaboratorPermissionNone, nil
	}
	return forge.CollaboratorPermissionWrite, nil
}

func (f *fakeForgeClient) GetPRChecks(_ context.Context, prNumber int, headSHA string) (*forge.PRChecksResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prChecksErr != nil {
		return nil, f.prChecksErr
	}
	if f.prChecks != nil {
		cp := *f.prChecks
		return &cp, nil
	}
	return &forge.PRChecksResult{
		PRNumber: int32(prNumber), // #nosec G115 -- test PR number
		HeadSHA:  headSHA,
		State:    forge.PRCheckStatePassing,
		Checks: []forge.PRCheckSummary{
			{Name: "ci/test", State: forge.PRCheckStatePassing, Conclusion: "success"},
		},
		Summary: "passing (1 passing, 0 pending, 0 failing)",
	}, nil
}

func (f *fakeForgeClient) CreateRevertPR(_ context.Context, req forge.RevertPRRequest) (*forge.RevertPRResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revertCalls = append(f.revertCalls, req)
	if f.revertErr != nil {
		return nil, f.revertErr
	}
	if f.revertResult != nil {
		cp := *f.revertResult
		return &cp, nil
	}
	branch := req.Branch
	if branch == "" {
		branch = fmt.Sprintf("faber/revert-pr-%d", req.PRNumber)
	}
	return &forge.RevertPRResult{
		Number:    int32(req.PRNumber) + 100, // #nosec G115 -- test PR number
		URL:       fmt.Sprintf("https://github.com/faberops/home-ops/pull/%d", req.PRNumber+100),
		Branch:    branch,
		CommitSHA: "rev12345678",
		Verified:  true,
	}, nil
}

type fakeEventNotifier struct {
	mu     sync.Mutex
	events []notify.Notification
	routes []notify.Notification
}

func (n *fakeEventNotifier) NotifyEvent(_ context.Context, _ *faberv1beta1.Automation, _ []faberv1beta1.Connector, msg notify.Notification) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, msg)
	return nil
}

func (n *fakeEventNotifier) NotifyRoute(_ context.Context, _ []faberv1beta1.Connector, _ string, _ string, msg notify.Notification) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.routes = append(n.routes, msg)
	return nil
}

func (n *fakeEventNotifier) Events() []notify.Notification {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]notify.Notification, len(n.events))
	copy(out, n.events)
	return out
}

func (n *fakeEventNotifier) Routes() []notify.Notification {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]notify.Notification, len(n.routes))
	copy(out, n.routes)
	return out
}

func validSampleDiff() *sandbox.DiffResult {
	return &sandbox.DiffResult{
		Additions: []sandbox.FileChange{
			{
				Path:    "kubernetes/apps/default/app/deploy.yaml",
				Content: []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n"),
			},
		},
		UnifiedDiff:  "--- a/kubernetes/apps/default/app/deploy.yaml\n+++ b/kubernetes/apps/default/app/deploy.yaml\n@@ -1 +1 @@\n+replicas: 2\n",
		ChangedFiles: 1,
		ChangedLines: 2,
	}
}

func makeRawJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return raw
}

func boolPtr(v bool) *bool { return &v }

func fixedClock(ts time.Time) func() time.Time {
	return func() time.Time { return ts }
}
