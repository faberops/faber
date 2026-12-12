package controller

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

func setupHITLAutoMergeHarness(t *testing.T, prChecks *forge.PRChecksResult) (*AutomationRunReconciler, *fakeForgeClient, store.Store, types.NamespacedName) {
	t.Helper()

	ctx := context.Background()
	ns := "faber"
	sc := newTestScheme(t)
	baseNow := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber-hitl-pr.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	llmConn := makeDefaultLLMConnector(ns)
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "home-ops"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:               faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator-gitops"},
				Command:            []string{"kubeconform -strict ."},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
		},
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Upgrade dependencies safely.",
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{Variant: "gitops"},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:      "open-upgrade-pr",
					Kind:      faberv1beta1.ActionKindOpenPR,
					Ceiling:   faberv1beta1.TrustLevelAITL,
					AutoMerge: true,
					Rollback: &faberv1beta1.ActionRollback{
						VerificationWindow: &metav1.Duration{Duration: 15 * time.Minute},
						OnFailure:          faberv1beta1.PostCheckFailureAction("rollback_and_demote"),
					},
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{
					Name:   "open-upgrade-pr",
					When:   `output.action == "open_pr"`,
					Action: "open-upgrade-pr",
				},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	upgradeInput, err := json.Marshal(map[string]any{
		"upgradeKey":     "ghcr.io/home-operations/plex-next@1.43.7",
		"packageName":    "ghcr.io/home-operations/plex-next",
		"currentVersion": "1.43.6",
		"targetVersion":  "1.43.7",
		"updateType":     "patch",
		"fastPath":       true,
		"paths":          []string{"kubernetes/apps/media/plex/app/helmrelease.yaml"},
	})
	if err != nil {
		t.Fatalf("marshal upgradeInput: %v", err)
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "run-hitl-pr-merge",
			Labels: map[string]string{
				trigger.LabelAutomation:    auto.Name,
				trigger.LabelTriggerSource: trigger.TriggerSourceDependencyScan,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: trigger.TriggerSourceDependencyScan,
			DedupeKey:     "upgrade/plex-next@1.43.7",
			Input:         &apiextensionsv1.JSON{Raw: upgradeInput},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}, &faberv1beta1.Playbook{}).
		WithObjects(makeLLMKeySecret(ns, "llm-secret"), llmConn, repo, pb, auto, run).
		Build()

	forgeClient := &fakeForgeClient{
		repoBundle: &sandbox.RepoBundle{
			Files: map[string][]byte{
				"kubernetes/apps/media/plex/app/helmrelease.yaml": []byte("tag: 1.43.6\n"),
			},
		},
		syncResult: &forge.SyncPRResult{
			Action: "created",
			Status: &faberv1beta1.PullRequestStatus{
				Number:    77,
				URL:       "https://github.com/acme/home-ops/pull/77",
				Branch:    "agent/gitops-dependency-upgrader/plex-next",
				CommitSHA: "abc1234567890",
				State:     faberv1beta1.PullRequestStateOpen,
				Verified:  true,
			},
		},
		prChecks: prChecks,
		collabPerms: map[string]forge.CollaboratorPermission{
			"janpuc":   forge.CollaboratorPermissionAdmin,
			"outsider": forge.CollaboratorPermissionRead,
		},
	}

	sbxProvider := &fakeSandboxProvider{
		session: &fakeTier1Session{
			diff: &sandbox.DiffResult{
				Additions: []sandbox.FileChange{
					{Path: "kubernetes/apps/media/plex/app/helmrelease.yaml", Content: []byte("tag: 1.43.7\n")},
				},
				UnifiedDiff:  "--- a/kubernetes/apps/media/plex/app/helmrelease.yaml\n+++ b/kubernetes/apps/media/plex/app/helmrelease.yaml\n-tag: 1.43.6\n+tag: 1.43.7\n",
				ChangedFiles: 1,
				ChangedLines: 2,
			},
			validation: &sandbox.ValidationResult{
				Passed: true,
				Commands: []sandbox.ValidationCommandResult{
					{Command: "kubeconform -strict .", ExitCode: 0, Stdout: "ok", Duration: "12ms"},
				},
				Log: "ok",
			},
		},
	}

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := audit.Close(); err != nil {
			t.Errorf("close audit: %v", err)
		}
	})

	llmClient := &scriptLLMClient{
		responses: []*llm.Response{
			{
				Content: `{"action":"open_pr","summary":"Bump plex-next to 1.43.7","prTitle":"chore(media): bump plex-next to 1.43.7","prBody":"Validated in gVisor."}`,
				Model:   "test-model",
				Usage:   llm.Usage{InputTokens: 100, OutputTokens: 30, CostUSD: 0.001},
			},
		},
	}

	reconciler := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		Audit:            audit,
		Now:              func() time.Time { return baseNow },
		ForgeFactory:     func(_ context.Context, _ *faberv1beta1.Repository) (forge.Forge, error) { return forgeClient, nil },
		LLMClientFactory: staticLLMFactory(llmClient),
		SandboxFactory: func(context.Context, SandboxBuildRequest) (runner.SandboxProvider, error) {
			return sbxProvider, nil
		},
	}

	return reconciler, forgeClient, st, types.NamespacedName{Namespace: ns, Name: run.Name}
}

func TestHITLOpenPRAutoMergeOnGitHubApproval(t *testing.T) {
	ctx := context.Background()
	reconciler, forgeClient, _, key := setupHITLAutoMergeHarness(t, &forge.PRChecksResult{
		State:   forge.PRCheckStatePassing,
		Summary: "2/2 checks passed",
	})

	// 1. Initial reconcile under HITL + AutoMerge opens the PR immediately and pauses in WaitingApproval.
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}
	var gotRun faberv1beta1.AutomationRun
	if err := reconciler.Get(ctx, key, &gotRun); err != nil {
		t.Fatalf("get run after initial reconcile: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseWaitingApproval {
		t.Fatalf("expected WaitingApproval after opening PR, got phase=%s err=%q", gotRun.Status.Phase, gotRun.Status.Error)
	}
	if gotRun.Status.PR == nil || gotRun.Status.PR.Number != 77 || gotRun.Status.PR.State != faberv1beta1.PullRequestStateOpen {
		t.Fatalf("expected open PR #77 attached during WaitingApproval, got %+v", gotRun.Status.PR)
	}
	if len(forgeClient.prCalls) != 1 || len(forgeClient.mergeCalls) != 0 || len(forgeClient.autoMergeReqs) != 0 {
		t.Fatalf("expected 1 open PR and 0 merges before approval, got pr=%d merge=%d autoMerge=%d",
			len(forgeClient.prCalls), len(forgeClient.mergeCalls), len(forgeClient.autoMergeReqs))
	}

	// 2. Unauthorized read-only reviewer MUST be ignored fail-closed.
	handled, err := reconciler.HandlePRReviewApproval(ctx, forge.PRApprovalEvent{
		Namespace: key.Namespace,
		RepoOwner: "acme",
		RepoName:  "home-ops",
		PRNumber:  77,
		HeadSHA:   "abc1234567890",
		Reviewer:  "outsider",
		State:     "APPROVED",
	})
	if err != nil {
		t.Fatalf("HandlePRReviewApproval (outsider): %v", err)
	}
	if handled {
		t.Fatalf("expected read-only reviewer approval to be rejected")
	}

	// 3. Authorized repo admin approval records checkpoint approval and wakes the run.
	handled, err = reconciler.HandlePRReviewApproval(ctx, forge.PRApprovalEvent{
		Namespace: key.Namespace,
		RepoOwner: "acme",
		RepoName:  "home-ops",
		PRNumber:  77,
		HeadSHA:   "abc1234567890",
		Reviewer:  "janpuc",
		State:     "APPROVED",
		Body:      "LGTM",
	})
	if err != nil {
		t.Fatalf("HandlePRReviewApproval (admin): %v", err)
	}
	if !handled {
		t.Fatalf("expected admin reviewer approval to be accepted")
	}

	// 4. Reconciling WaitingApproval merges the PR and queues PostMergeVerifier without re-opening the PR.
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("post-approval Reconcile: %v", err)
	}
	if err := reconciler.Get(ctx, key, &gotRun); err != nil {
		t.Fatalf("get run after approval reconcile: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("expected Succeeded after PR merge, got phase=%s err=%q", gotRun.Status.Phase, gotRun.Status.Error)
	}
	if gotRun.Status.PR == nil || gotRun.Status.PR.State != faberv1beta1.PullRequestStateMerged {
		t.Fatalf("expected merged PR status, got %+v", gotRun.Status.PR)
	}
	if len(forgeClient.prCalls) != 1 || len(forgeClient.mergeCalls) != 1 {
		t.Fatalf("expected PR not re-opened and merged once, got pr=%d merge=%d", len(forgeClient.prCalls), len(forgeClient.mergeCalls))
	}
	if gotRun.Status.Verification == nil || gotRun.Status.Verification.State != faberv1beta1.VerificationStatePending {
		t.Fatalf("expected PostMergeVerifier state Pending after merge, got %+v", gotRun.Status.Verification)
	}
}

func TestAbandonedUpgradePRClosure(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		expire, fail bool
	}{
		{name: "expiry", reason: "approval expired without human decision", expire: true},
		{name: "cancellation", reason: "cancelled by operator"},
		{name: "forge failure", reason: "approval expired without human decision", expire: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rec, fc, st, key := setupHITLAutoMergeHarness(t, nil)
			request := ctrl.Request{NamespacedName: key}
			reconcile := func() {
				t.Helper()
				if _, err := rec.Reconcile(ctx, request); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			var run faberv1beta1.AutomationRun
			if err := rec.Get(ctx, key, &run); err != nil {
				t.Fatal(err)
			}
			if tc.fail {
				fc.closeErr = errors.New("forge unavailable")
			}
			if tc.expire {
				rec.Now = fixedClock(run.Status.Approval.ExpiresAt.Add(time.Minute))
			} else {
				if run.Annotations == nil {
					run.Annotations = map[string]string{}
				}
				run.Annotations[faberv1beta1.AnnotationCancelRequested] = "true"
				if err := rec.Update(ctx, &run); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			reconcile()
			if err := rec.Get(ctx, key, &run); err != nil {
				t.Fatal(err)
			}
			expectedState := faberv1beta1.PullRequestStateClosed
			if tc.fail {
				expectedState = faberv1beta1.PullRequestStateOpen
			}
			if run.Status.Phase != faberv1beta1.RunPhaseCancelled || run.Status.PR.State != expectedState {
				t.Fatalf("unexpected abandoned run status: %+v", run.Status)
			}
			stRun, err := st.GetRun(ctx, resolveRunID(&run))
			if err != nil || stRun.PRState != string(expectedState) || stRun.PRNumber != 77 {
				t.Fatalf("unexpected abandoned store run: %+v, %v", stRun, err)
			}
			if len(fc.closeComments) != 1 || !strings.Contains(fc.closeComments[0], tc.reason) {
				t.Fatalf("expected one close comment with %q, got %v", tc.reason, fc.closeComments)
			}
		})
	}
}

func TestApprovedUpgradeMergeRefusal(t *testing.T) {
	for _, outcome := range []string{"retry succeeds", "human merges", "human merges amended head", "deadline"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			rec, fc, st, key := setupHITLAutoMergeHarness(t, &forge.PRChecksResult{State: forge.PRCheckStatePassing})
			now := rec.Now()
			rec.Now = func() time.Time { return now }
			notifier := &fakeEventNotifier{}
			rec.Notifier = notifier
			request := ctrl.Request{NamespacedName: key}
			reconcile := func() ctrl.Result {
				t.Helper()
				result, err := rec.Reconcile(ctx, request)
				if err != nil {
					t.Fatalf("reconcile at %s: %v", now, err)
				}
				return result
			}
			readRun := func() *faberv1beta1.AutomationRun {
				t.Helper()
				var run faberv1beta1.AutomationRun
				if err := rec.Get(ctx, key, &run); err != nil {
					t.Fatal(err)
				}
				return &run
			}
			reconcile()
			handled, err := rec.HandlePRReviewApproval(ctx, forge.PRApprovalEvent{
				Namespace: key.Namespace, RepoOwner: "acme", RepoName: "home-ops",
				PRNumber: 77, HeadSHA: "abc1234567890", Reviewer: "janpuc", State: "APPROVED",
			})
			if err != nil || !handled {
				t.Fatalf("approve PR: handled=%t err=%v", handled, err)
			}
			const cause = "Repository rule violations found"
			refusal := errors.Join(forge.ErrMergeNotReady, errors.New(cause))
			fc.mergeErr = refusal
			result := reconcile()
			run := readRun()
			if run.Status.Phase != faberv1beta1.RunPhaseWaitingApproval || run.Status.PR.State != faberv1beta1.PullRequestStateOpen ||
				run.Status.Approval.State != faberv1beta1.ApprovalStateApproved || !strings.Contains(run.Status.Error, cause) ||
				run.Status.PRMergeRetry == nil || result.RequeueAfter != prMergeRetryInterval {
				t.Fatalf("expected blocked approved run, got %+v and %+v", run.Status, result)
			}
			reconcile()
			if len(fc.mergeCalls) != 1 {
				t.Fatalf("reconcile before retry attempted another merge: %d calls", len(fc.mergeCalls))
			}
			for _, mergeErr := range []error{errors.New("forge temporarily unavailable"), refusal} {
				fc.mergeErr = mergeErr
				now = readRun().Status.PRMergeRetry.NextAttemptAt.Time
				result = reconcile()
			}
			if len(fc.mergeCalls) != 3 || result.RequeueAfter <= prMergeRetryInterval || len(fc.autoMergeReqs) != len(fc.mergeCalls) {
				t.Fatalf("expected direct retries with backoff, got %d merge calls, %d auto-merge calls and %+v", len(fc.mergeCalls), len(fc.autoMergeReqs), result)
			}
			switch outcome {
			case "retry succeeds":
				now = readRun().Status.PRMergeRetry.NextAttemptAt.Time
				fc.mergeErr = nil
			case "human merges", "human merges amended head":
				head := "abc1234567890"
				if outcome == "human merges amended head" {
					head = "amended-head"
				}
				fc.prInfo = &forge.PRInfo{State: faberv1beta1.PullRequestStateMerged, HeadSHA: head, MergeCommitSHA: "external-merge"}
				syncer, err := forge.NewPRFeedbackSyncer(forge.PRFeedbackSyncerConfig{
					Store: st, K8sClient: rec.Client, ForgeFactory: rec.ForgeFactory, Now: rec.Now,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := syncer.SyncOnce(ctx); err != nil || readRun().Status.PR.State != faberv1beta1.PullRequestStateMerged {
					t.Fatalf("sync external merge: %v", err)
				}
			case "deadline":
				now = readRun().Status.PRMergeRetry.StartedAt.Add(upgradeMergeRetryWindow)
			}
			reconcile()
			run = readRun()
			if run.Status.PRMergeRetry != nil {
				t.Fatal("terminal run retained merge retry")
			}
			if outcome == "deadline" {
				if run.Status.Phase != faberv1beta1.RunPhaseFailed || run.Status.PR.State != faberv1beta1.PullRequestStateOpen ||
					!strings.Contains(run.Status.Error, "still blocked after 24 hours") || !strings.Contains(run.Status.Error, cause) || len(fc.mergeCalls) != 3 {
					t.Fatalf("unexpected timeout: %+v", run.Status)
				}
			} else {
				wantVerification := faberv1beta1.VerificationStatePending
				if outcome == "human merges amended head" {
					wantVerification = faberv1beta1.VerificationStateSkipped
				}
				if run.Status.Phase != faberv1beta1.RunPhaseSucceeded || run.Status.PR.State != faberv1beta1.PullRequestStateMerged ||
					run.Status.Verification == nil || run.Status.Verification.State != wantVerification {
					t.Fatalf("expected successful merge with verification %s: %+v", wantVerification, run.Status)
				}
				if strings.HasPrefix(outcome, "human merges") && (len(fc.mergeCalls) != 3 || run.Status.Verification.CommitSHA != "external-merge") {
					t.Fatalf("human merge not reused, calls=%d verification=%+v", len(fc.mergeCalls), run.Status.Verification)
				}
			}
			const fix = "add the faber github app as a bypass actor on the branch ruleset, or merge the pr by hand"
			if len(fc.commentCalls) != 1 || !strings.Contains(fc.commentCalls[0].Body, cause) ||
				!strings.Contains(strings.ToLower(fc.commentCalls[0].Body), fix) {
				t.Fatalf("expected one actionable comment, got %+v", fc.commentCalls)
			}
			var blockedNotices int
			for _, n := range notifier.Events() {
				if n.Event == notify.EventFailed {
					t.Fatalf("sent redundant failure notice: %s", n.Summary)
				}
				if n.Event == notify.EventPRMergeBlocked {
					blockedNotices++
					if !strings.Contains(n.Summary, cause) || !strings.Contains(strings.ToLower(n.Summary), fix) {
						t.Fatalf("unexpected merge blocked notice: %+v", n)
					}
				}
			}
			if blockedNotices != 1 {
				t.Fatalf("blocked notices = %d, want 1", blockedNotices)
			}
		})
	}
}

func TestHITLOpenPRPendingCIEnablesAutoMerge(t *testing.T) {
	ctx := context.Background()
	reconciler, forgeClient, _, key := setupHITLAutoMergeHarness(t, &forge.PRChecksResult{
		State:   forge.PRCheckStatePending,
		Summary: "1/2 checks pending",
	})

	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}
	handled, err := reconciler.HandlePRReviewApproval(ctx, forge.PRApprovalEvent{
		Namespace: key.Namespace,
		RepoOwner: "acme",
		RepoName:  "home-ops",
		PRNumber:  77,
		HeadSHA:   "abc1234567890",
		Reviewer:  "janpuc",
		State:     "APPROVED",
	})
	if err != nil || !handled {
		t.Fatalf("expected admin approval handled=true err=nil, got handled=%v err=%v", handled, err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("post-approval Reconcile: %v", err)
	}
	if len(forgeClient.mergeCalls) != 0 || len(forgeClient.autoMergeReqs) != 1 {
		t.Fatalf("expected EnableAutoMerge when CI is pending, got merge=%d autoMerge=%d", len(forgeClient.mergeCalls), len(forgeClient.autoMergeReqs))
	}
}

func TestHITLOpenPRFailingCIRefusesMerge(t *testing.T) {
	ctx := context.Background()
	reconciler, forgeClient, _, key := setupHITLAutoMergeHarness(t, &forge.PRChecksResult{
		State:   forge.PRCheckStateFailing,
		Summary: "kubeconform check failed",
	})

	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}
	handled, err := reconciler.HandlePRReviewApproval(ctx, forge.PRApprovalEvent{
		Namespace: key.Namespace,
		RepoOwner: "acme",
		RepoName:  "home-ops",
		PRNumber:  77,
		HeadSHA:   "abc1234567890",
		Reviewer:  "janpuc",
		State:     "APPROVED",
	})
	if err != nil || !handled {
		t.Fatalf("expected admin approval handled=true err=nil, got handled=%v err=%v", handled, err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("post-approval Reconcile: %v", err)
	}
	var gotRun faberv1beta1.AutomationRun
	if err := reconciler.Get(ctx, key, &gotRun); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.Status.Phase != faberv1beta1.RunPhaseFailed {
		t.Fatalf("expected Failed when CI checks are failing, got phase=%s", gotRun.Status.Phase)
	}
	if len(forgeClient.mergeCalls) != 0 || len(forgeClient.autoMergeReqs) != 0 {
		t.Fatalf("expected 0 merge/autoMerge calls on failing CI, got merge=%d autoMerge=%d", len(forgeClient.mergeCalls), len(forgeClient.autoMergeReqs))
	}
}
