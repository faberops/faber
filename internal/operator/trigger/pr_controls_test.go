package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
)

type stubPRForgeClient struct {
	mu          sync.Mutex
	perms       map[string]forge.CollaboratorPermission
	prInfos     map[int]*forge.PRInfo
	statusCalls []forge.CommitStatusRequest
	permChecks  []string
}

func (s *stubPRForgeClient) Provider() faberv1beta1.ForgeProvider {
	return faberv1beta1.ForgeProviderGitHub
}
func (s *stubPRForgeClient) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return &sandbox.RepoBundle{}, nil
}
func (s *stubPRForgeClient) SyncPullRequest(context.Context, forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	return &forge.SyncPRResult{}, nil
}
func (s *stubPRForgeClient) GetPullRequestInfo(_ context.Context, prNumber int) (*forge.PRInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.prInfos[prNumber]; ok {
		return info, nil
	}
	return &forge.PRInfo{
		State:   faberv1beta1.PullRequestStateOpen,
		HeadSHA: "hydrated-sha-999",
		HeadRef: "feature/pr-branch",
		BaseRef: "main",
		Author:  "renovate[bot]",
	}, nil
}
func (s *stubPRForgeClient) ListPullRequestReviews(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}
func (s *stubPRForgeClient) ListPullRequestReviewComments(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}
func (s *stubPRForgeClient) ClosePullRequestWithComment(context.Context, int, string) error {
	return nil
}
func (s *stubPRForgeClient) CreateIssue(context.Context, forge.CreateIssueRequest) (*forge.IssueResult, error) {
	return &forge.IssueResult{}, nil
}
func (s *stubPRForgeClient) CommentOnPR(context.Context, forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	return &forge.CommentResult{}, nil
}
func (s *stubPRForgeClient) PushToPR(context.Context, forge.PushToPRRequest) (*forge.PRResult, error) {
	return &forge.PRResult{}, nil
}
func (s *stubPRForgeClient) EnableAutoMerge(context.Context, forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	return &forge.AutoMergeResult{}, nil
}
func (s *stubPRForgeClient) MergePR(context.Context, forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	return &forge.AutoMergeResult{}, nil
}
func (s *stubPRForgeClient) CreatePRReview(context.Context, forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	return &forge.PRReviewResult{ID: 1, Event: forge.ReviewEventComment}, nil
}
func (s *stubPRForgeClient) SetCommitStatus(_ context.Context, req forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusCalls = append(s.statusCalls, req)
	return &forge.CommitStatusResult{ID: int64(len(s.statusCalls)), State: req.State}, nil
}
func (s *stubPRForgeClient) CheckCollaboratorPermission(_ context.Context, username string) (forge.CollaboratorPermission, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permChecks = append(s.permChecks, username)
	if p, ok := s.perms[username]; ok {
		return p, nil
	}
	return forge.CollaboratorPermissionNone, nil
}
func (s *stubPRForgeClient) GetPRChecks(_ context.Context, prNumber int, headSHA string) (*forge.PRChecksResult, error) {
	return &forge.PRChecksResult{
		PRNumber: int32(prNumber), // #nosec G115 -- test PR number
		HeadSHA:  headSHA,
		State:    forge.PRCheckStatePassing,
	}, nil
}
func (s *stubPRForgeClient) CreateRevertPR(_ context.Context, req forge.RevertPRRequest) (*forge.RevertPRResult, error) {
	return &forge.RevertPRResult{
		Number: int32(req.PRNumber) + 100, // #nosec G115 -- test PR number
		Branch: "faber/revert-pr",
	}, nil
}

func setupPRWebhookTest(
	t *testing.T,
	matchExpr string,
	prCtrl *faberv1beta1.PRTriggerControls,
	nowFn func() time.Time,
	forgeStub *stubPRForgeClient,
) (*WebhookHandler, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/faberops/home-ops",
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR diff.",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "github-pr",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:        "/github/pr",
						Match:       matchExpr,
						PullRequest: prCtrl,
					},
				},
			},
			Limits: &faberv1beta1.RunLimits{MaxQueuedRuns: 20},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-auto", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "pr-reviewer"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo, pb, auto).Build()
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Now:       nowFn,
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Client, error) {
			return forgeStub, nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)
	return wh, k8sClient
}

func postGitHubWebhook(t *testing.T, h http.Handler, eventType string, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github/pr", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", eventType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPRWebhookSettleDebounceCoalescesRapidPushes(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return current }
	forgeStub := &stubPRForgeClient{}

	wh, k8sClient := setupPRWebhookTest(t, "", &faberv1beta1.PRTriggerControls{
		Settle: &metav1.Duration{Duration: 15 * time.Minute},
	}, nowFn, forgeStub)

	// Push 1 at t=0 -> creates one settling run with sha-1 and settleUntil=t+15m.
	rec1 := postGitHubWebhook(t, wh, "pull_request", map[string]any{
		"action": "opened",
		"pull_request": map[string]any{
			"number": 42,
			"title":  "Bump chart",
			"user":   map[string]any{"login": "janpuc"},
			"head":   map[string]any{"sha": "sha-1", "ref": "feat/chart"},
			"base":   map[string]any{"ref": "main"},
		},
	})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("push 1 status = %d, want 201: %s", rec1.Code, rec1.Body.String())
	}

	// Push 2 at t+5m -> coalesces into the SAME run, updates headSHA to sha-2 and extends settleUntil to t+20m.
	current = current.Add(5 * time.Minute)
	rec2 := postGitHubWebhook(t, wh, "pull_request", map[string]any{
		"action": "synchronize",
		"pull_request": map[string]any{
			"number": 42,
			"title":  "Bump chart",
			"user":   map[string]any{"login": "janpuc"},
			"head":   map[string]any{"sha": "sha-2", "ref": "feat/chart"},
			"base":   map[string]any{"ref": "main"},
		},
	})
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("push 2 status = %d, want 202 coalesced: %s", rec2.Code, rec2.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected rapid pushes to coalesce into 1 run, got %d", len(runs.Items))
	}
	run := runs.Items[0]
	if got := run.Annotations[faberv1beta1.AnnotationPRHeadSHA]; got != "sha-2" {
		t.Fatalf("coalesced headSHA = %q, want sha-2", got)
	}
	wantDeadline := time.Date(2026, 12, 2, 10, 20, 0, 0, time.UTC)
	gotDeadline, err := time.Parse(time.RFC3339Nano, run.Annotations[faberv1beta1.AnnotationPRSettleUntil])
	if err != nil {
		t.Fatalf("parse settleUntil: %v", err)
	}
	if !gotDeadline.Equal(wantDeadline) {
		t.Fatalf("coalesced settleUntil = %s, want %s", gotDeadline, wantDeadline)
	}
}

func TestPRWebhookMaxRunsPerPRDefaultThreeVsExplicitZeroUnlimited(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	forgeStub := &stubPRForgeClient{
		perms: map[string]forge.CollaboratorPermission{
			"maintainer": forge.CollaboratorPermissionWrite,
		},
	}

	// Case 1: nil MaxRunsPerPR defaults to 3, 4th automatic push is skipped,
	// while authorized @faberops-bot review bypasses the cap.
	whDefault, k8sDefault := setupPRWebhookTest(t, "", &faberv1beta1.PRTriggerControls{
		Settle:          &metav1.Duration{Duration: 0},
		CommentCommands: []string{"@faberops-bot review", "@faberops-bot fix"},
	}, nowFn, forgeStub)

	for i := 1; i <= 3; i++ {
		rec := postGitHubWebhook(t, whDefault, "pull_request", map[string]any{
			"action": "synchronize",
			"pull_request": map[string]any{
				"number": 77,
				"user":   map[string]any{"login": "janpuc"},
				"head":   map[string]any{"sha": "sha-run", "ref": "feat/x"},
				"base":   map[string]any{"ref": "main"},
			},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("run %d status = %d, want 201: %s", i, rec.Code, rec.Body.String())
		}
	}

	rec4 := postGitHubWebhook(t, whDefault, "pull_request", map[string]any{
		"action": "synchronize",
		"pull_request": map[string]any{
			"number": 77,
			"user":   map[string]any{"login": "janpuc"},
			"head":   map[string]any{"sha": "sha-run-4", "ref": "feat/x"},
			"base":   map[string]any{"ref": "main"},
		},
	})
	if rec4.Code != http.StatusAccepted {
		t.Fatalf("run 4 status = %d, want 202 skipped: %s", rec4.Code, rec4.Body.String())
	}
	if !bytes.Contains(rec4.Body.Bytes(), []byte("max_runs_per_pr_reached")) {
		t.Fatalf("expected max_runs_per_pr_reached in response, got %s", rec4.Body.String())
	}

	// Authorized @faberops-bot review bypasses maxRunsPerPR=3!
	recCmd := postGitHubWebhook(t, whDefault, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       77,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/77"},
		},
		"comment": map[string]any{
			"body": "@faberops-bot review",
			"user": map[string]any{"login": "maintainer"},
		},
	})
	if recCmd.Code != http.StatusCreated {
		t.Fatalf("authorized @faberops-bot review status = %d, want 201: %s", recCmd.Code, recCmd.Body.String())
	}

	var defaultRuns faberv1beta1.AutomationRunList
	if err := k8sDefault.List(context.Background(), &defaultRuns, client.InNamespace("faber")); err != nil {
		t.Fatalf("list default runs: %v", err)
	}
	if len(defaultRuns.Items) != 4 {
		t.Fatalf("expected 4 runs (3 automatic + 1 command bypass), got %d", len(defaultRuns.Items))
	}

	// Case 2: explicit MaxRunsPerPR=0 means unlimited (5 automatic pushes all accepted).
	zero := int32(0)
	whUnlimited, k8sUnlimited := setupPRWebhookTest(t, "", &faberv1beta1.PRTriggerControls{
		Settle:       &metav1.Duration{Duration: 0},
		MaxRunsPerPR: &zero,
	}, nowFn, forgeStub)

	for i := 1; i <= 5; i++ {
		rec := postGitHubWebhook(t, whUnlimited, "pull_request", map[string]any{
			"action": "synchronize",
			"pull_request": map[string]any{
				"number": 88,
				"user":   map[string]any{"login": "janpuc"},
				"head":   map[string]any{"sha": "sha-unlimited", "ref": "feat/u"},
				"base":   map[string]any{"ref": "main"},
			},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("unlimited run %d status = %d, want 201: %s", i, rec.Code, rec.Body.String())
		}
	}
	var unlimitedRuns faberv1beta1.AutomationRunList
	if err := k8sUnlimited.List(context.Background(), &unlimitedRuns, client.InNamespace("faber")); err != nil {
		t.Fatalf("list unlimited runs: %v", err)
	}
	if len(unlimitedRuns.Items) != 5 {
		t.Fatalf("expected 5 runs with maxRunsPerPR=0, got %d", len(unlimitedRuns.Items))
	}
}

func TestPRCommentCommandPermissionChecksAndFaberFixWiring(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	forgeStub := &stubPRForgeClient{
		perms: map[string]forge.CollaboratorPermission{
			"external-user": forge.CollaboratorPermissionRead,
			"triager":       forge.CollaboratorPermissionTriage,
			"janpuc":        forge.CollaboratorPermissionAdmin,
		},
		prInfos: map[int]*forge.PRInfo{
			99: {
				State:   faberv1beta1.PullRequestStateOpen,
				HeadSHA: "fix-sha-99",
				HeadRef: "renovate/app-1.2.3",
				BaseRef: "main",
				Author:  "renovate[bot]",
			},
		},
	}

	wh, k8sClient := setupPRWebhookTest(t, "!('skip-review' in pr.labels)", &faberv1beta1.PRTriggerControls{
		Settle:          &metav1.Duration{Duration: 15 * time.Minute},
		CommentCommands: []string{"@faberops-bot review", "@faberops-bot fix"},
	}, func() time.Time { return now }, forgeStub)

	// 1. External read-only user is rejected with 403.
	recExternal := postGitHubWebhook(t, wh, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       99,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/99"},
		},
		"comment": map[string]any{
			"body": "@faberops-bot fix",
			"user": map[string]any{"login": "external-user"},
		},
	})
	if recExternal.Code != http.StatusForbidden {
		t.Fatalf("external commenter status = %d, want 403: %s", recExternal.Code, recExternal.Body.String())
	}

	// 2. Triage user is also rejected with 403 (only write/maintain/admin qualify).
	recTriage := postGitHubWebhook(t, wh, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       99,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/99"},
		},
		"comment": map[string]any{
			"body": "@faberops-bot review",
			"user": map[string]any{"login": "triager"},
		},
	})
	if recTriage.Code != http.StatusForbidden {
		t.Fatalf("triage commenter status = %d, want 403: %s", recTriage.Code, recTriage.Body.String())
	}

	// 3. Quoted command inside a markdown blockquote is ignored.
	recQuoted := postGitHubWebhook(t, wh, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       99,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/99"},
		},
		"comment": map[string]any{
			"body": "> @faberops-bot fix\nThanks for explaining.",
			"user": map[string]any{"login": "janpuc"},
		},
	})
	if recQuoted.Code != http.StatusAccepted || !bytes.Contains(recQuoted.Body.Bytes(), []byte("no_matching_command")) {
		t.Fatalf("quoted command should be ignored, got %d: %s", recQuoted.Code, recQuoted.Body.String())
	}

	// 4. Authorized admin issuing @faberops-bot fix succeeds immediately (no settle annotation),
	//    hydrates headSHA/headRef, and sets mode=fix + requestedAction=push_to_pr.
	recFix := postGitHubWebhook(t, wh, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       99,
			"labels":       []map[string]any{{"name": "skip-review"}},
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/99"},
		},
		"comment": map[string]any{
			"body": "@faberops-bot fix please update the values schema",
			"user": map[string]any{"login": "janpuc"},
		},
	})
	if recFix.Code != http.StatusCreated {
		t.Fatalf("authorized @faberops-bot fix status = %d, want 201: %s", recFix.Code, recFix.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected exactly 1 run created for authorized @faberops-bot fix, got %d", len(runs.Items))
	}
	run := runs.Items[0]
	if run.Annotations[faberv1beta1.AnnotationPRCommand] != "@faberops-bot fix" {
		t.Fatalf("command annotation = %q, want @faberops-bot fix", run.Annotations[faberv1beta1.AnnotationPRCommand])
	}
	if run.Annotations[faberv1beta1.AnnotationPRCommandActor] != "janpuc" {
		t.Fatalf("command actor = %q, want janpuc", run.Annotations[faberv1beta1.AnnotationPRCommandActor])
	}
	if run.Annotations[faberv1beta1.AnnotationPRHeadSHA] != "fix-sha-99" {
		t.Fatalf("hydrated headSHA = %q, want fix-sha-99", run.Annotations[faberv1beta1.AnnotationPRHeadSHA])
	}
	if run.Annotations[faberv1beta1.AnnotationPRHeadRef] != "renovate/app-1.2.3" {
		t.Fatalf("hydrated headRef = %q, want renovate/app-1.2.3", run.Annotations[faberv1beta1.AnnotationPRHeadRef])
	}
	if _, hasSettle := run.Annotations[faberv1beta1.AnnotationPRSettleUntil]; hasSettle {
		t.Fatal("authorized @faberops-bot fix must bypass PR settle debounce")
	}
	var inputMap map[string]any
	if err := json.Unmarshal(run.Spec.Input.Raw, &inputMap); err != nil {
		t.Fatalf("unmarshal run input: %v", err)
	}
	if inputMap["mode"] != "fix" || inputMap["requestedAction"] != "push_to_pr" {
		t.Fatalf("unexpected @faberops-bot fix input fields: mode=%v requestedAction=%v", inputMap["mode"], inputMap["requestedAction"])
	}
}

func TestMatchCommentCommand(t *testing.T) {
	t.Parallel()

	configured := []string{"@faberops-bot review", "@faberops-bot fix"}
	legacyReview := "@" + "faber review"

	cases := []struct {
		name        string
		body        string
		allowed     []string
		wantCommand string
		wantVerb    string
		wantOK      bool
	}{
		{
			name:        "bot review matches when configured",
			body:        "@faberops-bot review",
			allowed:     configured,
			wantCommand: "@faberops-bot review",
			wantVerb:    "review",
			wantOK:      true,
		},
		{
			name:        "bot fix with instruction matches when configured",
			body:        "@faberops-bot fix update the Helm values schema",
			allowed:     configured,
			wantCommand: "@faberops-bot fix",
			wantVerb:    "fix",
			wantOK:      true,
		},
		{
			name:    "bot reviewing does not match review",
			body:    "@faberops-bot reviewing",
			allowed: configured,
			wantOK:  false,
		},
		{
			name:        "legacy configured command keeps matching",
			body:        legacyReview,
			allowed:     []string{legacyReview},
			wantCommand: legacyReview,
			wantVerb:    "review",
			wantOK:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd, verb, ok := matchCommentCommand(tc.body, tc.allowed)
			if ok != tc.wantOK || cmd != tc.wantCommand || verb != tc.wantVerb {
				t.Fatalf("matchCommentCommand(%q, %v) = (%q, %q, %v), want (%q, %q, %v)",
					tc.body, tc.allowed, cmd, verb, ok, tc.wantCommand, tc.wantVerb, tc.wantOK)
			}
		})
	}
}

func TestPRCommentCommandLegacyAutomationStillTriggersRun(t *testing.T) {
	t.Parallel()

	legacyReview := "@" + "faber review"
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	forgeStub := &stubPRForgeClient{
		perms: map[string]forge.CollaboratorPermission{
			"janpuc": forge.CollaboratorPermissionAdmin,
		},
		prInfos: map[int]*forge.PRInfo{
			101: {
				State:   faberv1beta1.PullRequestStateOpen,
				HeadSHA: "legacy-sha-101",
				HeadRef: "renovate/app-2.0.0",
				BaseRef: "main",
				Author:  "renovate[bot]",
			},
		},
	}

	wh, k8sClient := setupPRWebhookTest(t, "", &faberv1beta1.PRTriggerControls{
		Settle:          &metav1.Duration{Duration: 15 * time.Minute},
		CommentCommands: []string{legacyReview},
	}, func() time.Time { return now }, forgeStub)

	rec := postGitHubWebhook(t, wh, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       101,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/101"},
		},
		"comment": map[string]any{
			"body": legacyReview,
			"user": map[string]any{"login": "janpuc"},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("authorized legacy review comment status = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected exactly 1 run created for legacy review command, got %d", len(runs.Items))
	}
	run := runs.Items[0]
	if run.Annotations[faberv1beta1.AnnotationPRCommand] != legacyReview {
		t.Fatalf("command annotation = %q, want %q", run.Annotations[faberv1beta1.AnnotationPRCommand], legacyReview)
	}
	if run.Annotations[faberv1beta1.AnnotationPRCommandActor] != "janpuc" {
		t.Fatalf("command actor = %q, want janpuc", run.Annotations[faberv1beta1.AnnotationPRCommandActor])
	}
	if run.Annotations[faberv1beta1.AnnotationPRHeadSHA] != "legacy-sha-101" {
		t.Fatalf("hydrated headSHA = %q, want legacy-sha-101", run.Annotations[faberv1beta1.AnnotationPRHeadSHA])
	}
	if run.Annotations[faberv1beta1.AnnotationPRHeadRef] != "renovate/app-2.0.0" {
		t.Fatalf("hydrated headRef = %q, want renovate/app-2.0.0", run.Annotations[faberv1beta1.AnnotationPRHeadRef])
	}
}

func TestPRWebhookExcludedByCELPostsSkippedCommitStatus(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	forgeStub := &stubPRForgeClient{}

	wh, k8sClient := setupPRWebhookTest(
		t,
		"!('skip-review' in pr.labels) && pr.author != 'renovate[bot]'",
		&faberv1beta1.PRTriggerControls{
			PostSkippedStatus: true,
		},
		func() time.Time { return now },
		forgeStub,
	)

	rec := postGitHubWebhook(t, wh, "pull_request", map[string]any{
		"action": "opened",
		"pull_request": map[string]any{
			"number": 55,
			"user":   map[string]any{"login": "renovate[bot]"},
			"labels": []map[string]any{{"name": "dependencies"}},
			"head":   map[string]any{"sha": "skip-sha-55", "ref": "renovate/patch"},
			"base":   map[string]any{"ref": "main"},
		},
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("excluded PR status = %d, want 202: %s", rec.Code, rec.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 0 {
		t.Fatalf("expected 0 runs created for excluded PR, got %d", len(runs.Items))
	}
	if len(forgeStub.statusCalls) != 1 {
		t.Fatalf("expected 1 skipped commit status call, got %d", len(forgeStub.statusCalls))
	}
	st := forgeStub.statusCalls[0]
	if st.SHA != "skip-sha-55" || st.Context != "faber/review" || st.State != forge.CommitStatusStateSuccess || st.Description != "skipped" {
		t.Fatalf("unexpected skipped commit status: %+v", st)
	}
}
