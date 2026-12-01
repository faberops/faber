package learning_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/learning"
	"github.com/faberops/faber/internal/store"
)

type fakeLearningForge struct {
	mu       sync.Mutex
	files    map[string][]byte
	syncReqs []forge.SyncPRRequest
	nextPR   int32
	syncErr  error
}

var (
	_ forge.Forge      = (*fakeLearningForge)(nil)
	_ forge.FileReader = (*fakeLearningForge)(nil)
)

func (f *fakeLearningForge) Provider() faberv1alpha1.ForgeProvider {
	return faberv1alpha1.ForgeProviderGitHub
}

func (f *fakeLearningForge) FetchFile(_ context.Context, _ string, path string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.files[path]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), raw...), true, nil
}

func (f *fakeLearningForge) FetchRepoBundle(_ context.Context, _ string, _ []string) (*sandbox.RepoBundle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files := make(map[string][]byte, len(f.files))
	for k, v := range f.files {
		files[k] = append([]byte(nil), v...)
	}
	return &sandbox.RepoBundle{Files: files}, nil
}

func (f *fakeLearningForge) SyncPullRequest(_ context.Context, req forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.syncErr != nil {
		return nil, f.syncErr
	}
	f.syncReqs = append(f.syncReqs, req)
	if f.nextPR == 0 {
		f.nextPR = 42
	}
	prNum := f.nextPR
	return &forge.SyncPRResult{
		Status: &faberv1alpha1.PullRequestStatus{
			Number: prNum,
			URL:    "https://github.com/org/repo/pull/42",
			Branch: req.BranchPrefix + req.PolicyName + "/" + req.DedupeKey,
			State:  faberv1alpha1.PullRequestStateOpen,
		},
		Action: observability.PRActionOpened,
	}, nil
}

func (f *fakeLearningForge) GetPullRequestInfo(context.Context, int) (*forge.PRInfo, error) {
	return &forge.PRInfo{State: faberv1alpha1.PullRequestStateOpen}, nil
}

func (f *fakeLearningForge) ListPullRequestReviews(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (f *fakeLearningForge) ListPullRequestReviewComments(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (f *fakeLearningForge) ClosePullRequestWithComment(context.Context, int, string) error {
	return nil
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	return scheme
}

func newTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "learning.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})
	return st
}

func boolPtr(v bool) *bool { return &v }

func TestDistillRulesDeduplicationProvenanceAndCap(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	existing := strings.Join([]string{
		"# Faber Learned Rules",
		"",
		"- Never edit Flux kustomization patches directly (source: pr_review, PR #10, by alice)",
		"",
	}, "\n")

	signals := []store.LearningSignal{
		{
			ID:            "sig-dup-existing",
			Source:        store.LearningSignalSourcePRReview,
			PRNumber:      15,
			Actor:         "bob",
			RuleCandidate: "Never edit Flux kustomization patches directly.",
			CreatedAt:     t0,
		},
		{
			ID:            "sig-new-1",
			Source:        store.LearningSignalSourceHITLRejection,
			PolicyName:    "cert-watch",
			RunID:         "run-abcdef1234567890",
			Actor:         "carol",
			RuleCandidate: "Keep cert-manager ClusterIssuer names unchanged",
			CreatedAt:     t0.Add(time.Minute),
		},
		{
			ID:            "sig-dup-batch",
			Source:        store.LearningSignalSourceSuggestedRule,
			PolicyName:    "cert-watch",
			RuleCandidate: "- keep cert-manager clusterissuer names unchanged!",
			CreatedAt:     t0.Add(2 * time.Minute),
		},
		{
			ID:            "sig-new-2-capped",
			Source:        store.LearningSignalSourcePRClosed,
			PRNumber:      21,
			Actor:         "dave",
			RuleCandidate: "Preserve PodDisruptionBudget minAvailable on core ingress",
			CreatedAt:     t0.Add(3 * time.Minute),
		},
	}

	// Existing has 1 bullet, maxRules=2 allows only 1 new bullet.
	res := learning.DistillRules(existing, signals, 2)
	if res.AddedCount != 1 {
		t.Fatalf("AddedCount = %d, want 1", res.AddedCount)
	}
	if !res.CappedByMaxRules {
		t.Fatal("expected CappedByMaxRules=true")
	}
	if !strings.Contains(res.Markdown, "Keep cert-manager ClusterIssuer names unchanged (source: hitl_rejection, policy cert-watch, run run-abcdef12, by carol)") {
		t.Fatalf("unexpected distilled markdown:\n%s", res.Markdown)
	}
	if strings.Contains(res.Markdown, "PodDisruptionBudget") {
		t.Fatalf("expected capped rule not to be added:\n%s", res.Markdown)
	}
	// sig-dup-existing, sig-new-1, and sig-dup-batch were evaluated before hitting the cap.
	if len(res.ConsumedSignalIDs) != 3 {
		t.Fatalf("ConsumedSignalIDs = %v, want 3 IDs", res.ConsumedSignalIDs)
	}
}

func TestServiceProposeLifecycleCooldownMinSignalsAndForce(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	nowMu := sync.Mutex{}
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider:      faberv1alpha1.ForgeProviderGitHub,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
			},
			Learning: &faberv1alpha1.LearningConfig{
				Enabled:    boolPtr(true),
				RulesFile:  ".faber/rules.md",
				Cooldown:   &metav1.Duration{Duration: 24 * time.Hour},
				MinSignals: 2,
				MaxRules:   50,
				Draft:      boolPtr(true),
				PRLabels:   []string{"learning", "automated"},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(repo).Build()
	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	fakeForge := &fakeLearningForge{files: map[string][]byte{}}
	svc, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       cl,
		ForgeFactory:    func(context.Context, *faberv1alpha1.GitOpsRepository) (forge.Forge, error) { return fakeForge, nil },
		Metrics:         metrics,
		LearningEnabled: true,
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Missing repo returns ErrRepositoryNotFound.
	if _, err := svc.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "missing"}); !errors.Is(err, learning.ErrRepositoryNotFound) {
		t.Fatalf("expected ErrRepositoryNotFound, got %v", err)
	}

	// Only 1 signal < minSignals(2) -> noop without Force.
	if _, err := st.RecordLearningSignal(ctx, &store.LearningSignal{
		ID:            "sig-1",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		PolicyName:    "ops-hygiene",
		Source:        store.LearningSignalSourcePRReview,
		PRNumber:      7,
		Actor:         "jan",
		Summary:       "PR #7 review",
		RuleCandidate: "Do not remove pinned Helm chart digests",
		Fingerprint:   "fp-1",
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("RecordLearningSignal 1: %v", err)
	}

	res, err := svc.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "home-ops"})
	if err != nil {
		t.Fatalf("ProposeForRepository minSignals: %v", err)
	}
	if res.Status != "noop" || !strings.Contains(res.Reason, "at least 2") {
		t.Fatalf("expected minSignals noop, got %+v", res)
	}

	// Add 2nd signal -> opens draft PR on branch agent/learning/rules-update.
	if _, err := st.RecordLearningSignal(ctx, &store.LearningSignal{
		ID:            "sig-2",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		PolicyName:    "ops-hygiene",
		Source:        store.LearningSignalSourceHITLRejection,
		RunID:         "run-999",
		Actor:         "jan",
		Summary:       "Rejected change",
		RuleCandidate: "Never modify GPU pod resource requests",
		Fingerprint:   "fp-2",
		CreatedAt:     now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("RecordLearningSignal 2: %v", err)
	}

	res, err = svc.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "home-ops"})
	if err != nil {
		t.Fatalf("ProposeForRepository open: %v", err)
	}
	if res.Status != store.LearningProposalStatusPROpened || res.Proposal == nil {
		t.Fatalf("expected pr_opened with proposal, got %+v", res)
	}
	if res.Proposal.PRNumber != 42 || res.Proposal.PRURL == "" {
		t.Fatalf("unexpected PR metadata: %+v", res.Proposal)
	}
	if len(fakeForge.syncReqs) != 1 {
		t.Fatalf("expected 1 SyncPullRequest call, got %d", len(fakeForge.syncReqs))
	}
	prReq := fakeForge.syncReqs[0]
	if prReq.BranchPrefix+prReq.PolicyName+"/"+prReq.DedupeKey != "agent/learning/rules-update" {
		t.Fatalf("branch = %s%s/%s, want agent/learning/rules-update", prReq.BranchPrefix, prReq.PolicyName, prReq.DedupeKey)
	}
	if !prReq.Draft {
		t.Fatal("expected draft PR")
	}
	if len(prReq.Labels) != 2 || prReq.Labels[0] != "learning" {
		t.Fatalf("unexpected labels: %v", prReq.Labels)
	}
	if prReq.Attribution == nil || !prReq.Attribution.Enabled || prReq.Attribution.Email != forge.DefaultAttributionEmail {
		t.Fatalf("expected default FaberOps attribution, got %+v", prReq.Attribution)
	}
	if got := testutil.ToFloat64(metrics.LearningProposalsTotal.WithLabelValues(store.LearningProposalStatusPROpened)); got != 1 {
		t.Fatalf("LearningProposalsTotal = %v, want 1", got)
	}

	// Signals are now consumed.
	unconsumed, err := st.ListLearningSignals(ctx, store.LearningSignalFilter{RepoNamespace: "faber", RepoName: "home-ops", UnconsumedOnly: true})
	if err != nil {
		t.Fatalf("ListLearningSignals: %v", err)
	}
	if len(unconsumed) != 0 {
		t.Fatalf("expected 0 unconsumed signals, got %d", len(unconsumed))
	}

	// Record a new signal immediately: cooldown blocks normal propose, Force=true bypasses cooldown & minSignals.
	if _, err := st.RecordLearningSignal(ctx, &store.LearningSignal{
		ID:            "sig-3",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		Source:        store.LearningSignalSourceSuggestedRule,
		RuleCandidate: "Keep CiliumNetworkPolicy egress blocks sorted",
		Fingerprint:   "fp-3",
		CreatedAt:     now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("RecordLearningSignal 3: %v", err)
	}

	res, err = svc.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "home-ops"})
	if err != nil {
		t.Fatalf("ProposeForRepository cooldown: %v", err)
	}
	if res.Status != "noop" || !strings.Contains(res.Reason, "cooldown") {
		t.Fatalf("expected cooldown noop, got %+v", res)
	}

	fakeForge.files[".faber/rules.md"] = prReq.Diff.Additions[0].Content
	res, err = svc.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "home-ops", Force: true})
	if err != nil {
		t.Fatalf("ProposeForRepository force: %v", err)
	}
	if res.Status != store.LearningProposalStatusPROpened {
		t.Fatalf("expected Force=true to open/update PR, got %+v", res)
	}
	if !strings.Contains(res.Proposal.RulesMarkdown, "Keep CiliumNetworkPolicy egress blocks sorted") {
		t.Fatalf("missing forced rule in markdown:\n%s", res.Proposal.RulesMarkdown)
	}

	// Force=true with no unconsumed signals still returns noop.
	res, err = svc.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "home-ops", Force: true})
	if err != nil {
		t.Fatalf("ProposeForRepository force empty: %v", err)
	}
	if res.Status != "noop" {
		t.Fatalf("expected noop when no unconsumed signals exist, got %+v", res)
	}
}

func TestServiceRespectsGlobalAndRepoDisable(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := newTestStore(t)
	disabledRepo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "disabled-repo", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Learning: &faberv1alpha1.LearningConfig{Enabled: boolPtr(false)},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(disabledRepo).Build()

	svcOff, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       cl,
		LearningEnabled: false,
	})
	if err != nil {
		t.Fatalf("NewService off: %v", err)
	}
	res, err := svcOff.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "disabled-repo", Force: true})
	if err != nil || res.Status != "noop" || !strings.Contains(res.Reason, "globally") {
		t.Fatalf("expected global disabled noop, got (%+v, %v)", res, err)
	}

	svcOn, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       cl,
		LearningEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewService on: %v", err)
	}
	res, err = svcOn.ProposeForRepository(ctx, learning.ProposeRequest{RepoNamespace: "faber", RepoName: "disabled-repo", Force: true})
	if err != nil || res.Status != "noop" || !strings.Contains(res.Reason, "repository") {
		t.Fatalf("expected repo disabled noop, got (%+v, %v)", res, err)
	}
}

func TestLearningSweeperLeaderElectionAndSweepOnce(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider: faberv1alpha1.ForgeProviderGitHub,
				Owner:    "org",
				Repo:     "fleet",
			},
			Learning: &faberv1alpha1.LearningConfig{
				MinSignals: 1,
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(repo).Build()
	fakeForge := &fakeLearningForge{files: map[string][]byte{}}

	if _, err := st.RecordLearningSignal(ctx, &store.LearningSignal{
		ID:            "sweep-sig-1",
		RepoNamespace: "faber",
		RepoName:      "fleet",
		Source:        store.LearningSignalSourceSuggestedRule,
		RuleCandidate: "Use explicit resource limits on sidecars",
		Fingerprint:   "sweep-fp-1",
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("RecordLearningSignal: %v", err)
	}

	svc, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       cl,
		ForgeFactory:    func(context.Context, *faberv1alpha1.GitOpsRepository) (forge.Forge, error) { return fakeForge, nil },
		LearningEnabled: true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	sweeper, err := learning.NewSweeper(learning.SweeperConfig{
		Service:         svc,
		K8sReader:       cl,
		WatchNamespaces: []string{"faber"},
		Interval:        learning.DefaultSweepInterval,
		Enabled:         true,
		Audit:           audit,
	})
	if err != nil {
		t.Fatalf("NewSweeper: %v", err)
	}
	if !sweeper.NeedLeaderElection() {
		t.Fatal("expected LearningSweeper.NeedLeaderElection() == true")
	}

	if err := sweeper.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(fakeForge.syncReqs) != 1 {
		t.Fatalf("expected 1 PR from sweeper, got %d", len(fakeForge.syncReqs))
	}
	events, err := audit.Query(observability.AuditQuery{EventType: observability.AuditEventLearningProposed})
	if err != nil {
		t.Fatalf("audit.Query: %v", err)
	}
	if len(events) != 1 || events[0].Actor != "learning-sweeper" {
		t.Fatalf("expected 1 learning.proposed audit event from learning-sweeper, got %+v", events)
	}

	// Disabled or interval<=0 Start returns immediately on cancel.
	disabledSweeper, err := learning.NewSweeper(learning.SweeperConfig{
		Service:   svc,
		K8sReader: cl,
		Interval:  0,
		Enabled:   false,
	})
	if err != nil {
		t.Fatalf("NewSweeper disabled: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := disabledSweeper.Start(cancelCtx); err != nil {
		t.Fatalf("disabled Start: %v", err)
	}
}
