package forge_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	forgegitea "github.com/faberops/faber/internal/operator/forge/gitea"
	forgegithub "github.com/faberops/faber/internal/operator/forge/github"
	forgegitlab "github.com/faberops/faber/internal/operator/forge/gitlab"
	"github.com/faberops/faber/internal/store"
)

type learningTestForge struct {
	prInfo   map[int]forge.PRInfo
	reviews  map[int][]forge.PRReviewFeedback
	comments map[int][]forge.PRReviewFeedback
	bundle   *sandbox.RepoBundle
}

func (f *learningTestForge) Provider() faberv1beta1.ForgeProvider {
	return faberv1beta1.ForgeProviderGitHub
}

func (f *learningTestForge) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return f.bundle, nil
}

func (f *learningTestForge) SyncPullRequest(context.Context, forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	return nil, nil
}

func (f *learningTestForge) GetPullRequestInfo(_ context.Context, prNumber int) (*forge.PRInfo, error) {
	info := f.prInfo[prNumber]
	return &info, nil
}

func (f *learningTestForge) ListPullRequestReviews(_ context.Context, prNumber int) ([]forge.PRReviewFeedback, error) {
	return f.reviews[prNumber], nil
}

func (f *learningTestForge) ListPullRequestReviewComments(_ context.Context, prNumber int) ([]forge.PRReviewFeedback, error) {
	return f.comments[prNumber], nil
}

func (f *learningTestForge) ClosePullRequestWithComment(context.Context, int, string) error {
	return nil
}

func TestPRFeedbackSyncerCapturesAllLearningSignals(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "feedback-learning.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)

	// 1) Open PR with CHANGES_REQUESTED review and inline comment (policy RespondToPRFeedback=false still captures signal!).
	// 2) Closed unmerged PR with reviewer rationale.
	// 3) Merged PR where head SHA advanced past Faber's commit SHA (human edit).
	// 4) Merged PR where head SHA matches Faber's commit SHA (NO human edit signal).
	runs := []store.Run{
		{
			ID: "run-review", Namespace: "faber", Name: "run-review", PolicyName: "ops-hygiene",
			RepoName: "home-ops", Phase: "Succeeded", PRNumber: 101, PRState: "open",
			PRBranch: "faber/ops-hygiene/k1", PRCommitSHA: "aaa111", StartedAt: now,
		},
		{
			ID: "run-closed", Namespace: "faber", Name: "run-closed", PolicyName: "ops-hygiene",
			RepoName: "home-ops", Phase: "Succeeded", PRNumber: 102, PRState: "open",
			PRBranch: "faber/ops-hygiene/k2", PRCommitSHA: "bbb222", TargetPath: "kubernetes/apps/app/helmrelease.yaml", StartedAt: now,
		},
		{
			ID: "run-human-edit", Namespace: "faber", Name: "run-human-edit", PolicyName: "ops-hygiene",
			RepoName: "home-ops", Phase: "Succeeded", PRNumber: 103, PRState: "open",
			PRBranch: "faber/ops-hygiene/k3", PRCommitSHA: "ccc333", TargetPath: "kubernetes/apps/web/values.yaml", StartedAt: now,
		},
		{
			ID: "run-clean-merge", Namespace: "faber", Name: "run-clean-merge", PolicyName: "ops-hygiene",
			RepoName: "home-ops", Phase: "Succeeded", PRNumber: 104, PRState: "open",
			PRBranch: "faber/ops-hygiene/k4", PRCommitSHA: "ddd444", StartedAt: now,
		},
	}
	for i := range runs {
		if err := st.CreateRun(ctx, &runs[i]); err != nil {
			t.Fatalf("CreateRun %s: %v", runs[i].ID, err)
		}
	}

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Forge: faberv1beta1.ForgeConfig{Provider: faberv1beta1.ForgeProviderGitHub, Owner: "janpuc", Repo: "home-ops"},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			Memory:      true,
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo, auto).Build()

	drv := &learningTestForge{
		prInfo: map[int]forge.PRInfo{
			101: {State: faberv1beta1.PullRequestStateOpen, HeadSHA: "aaa111", HeadRef: "faber/ops-hygiene/k1"},
			102: {State: faberv1beta1.PullRequestStateClosed, HeadSHA: "bbb222", HeadRef: "faber/ops-hygiene/k2"},
			103: {State: faberv1beta1.PullRequestStateMerged, HeadSHA: "eee999", HeadRef: "faber/ops-hygiene/k3"},
			104: {State: faberv1beta1.PullRequestStateMerged, HeadSHA: "ddd444", HeadRef: "faber/ops-hygiene/k4"},
		},
		reviews: map[int][]forge.PRReviewFeedback{
			101: {
				{ReviewID: 10, Author: "alice", State: "CHANGES_REQUESTED", Body: "/faber remember: Always keep PodDisruptionBudget intact", HeadCommitSHA: "aaa111", SubmittedAt: now},
				{ReviewID: 11, Author: "dave", State: "CHANGES_REQUESTED", Body: "Offhand nit: rename variable foo to bar", HeadCommitSHA: "aaa111", SubmittedAt: now},
			},
			102: {{ReviewID: 20, Author: "bob", State: "COMMENTED", Body: "This namespace is managed by Terraform", SubmittedAt: now}},
			103: {{ReviewID: 30, Author: "carol", State: "APPROVED", Body: "Bumped memory limit to 512Mi before merge", SubmittedAt: now}},
		},
		comments: map[int][]forge.PRReviewFeedback{
			101: {
				{ReviewID: 10, CommentID: 1001, Author: "alice", Path: "kubernetes/apps/api/pdb.yaml", Line: 12, Body: "/faber remember: Do not delete minAvailable", HeadCommitSHA: "aaa111", SubmittedAt: now},
				{ReviewID: 11, CommentID: 1002, Author: "dave", Path: "kubernetes/apps/api/pdb.yaml", Line: 15, Body: "Offhand remark without explicit marker", HeadCommitSHA: "aaa111", SubmittedAt: now},
			},
		},
	}

	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	syncer, err := forge.NewPRFeedbackSyncer(forge.PRFeedbackSyncerConfig{
		Store:           st,
		K8sClient:       k8sClient,
		ForgeFactory:    func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return drv, nil },
		Metrics:         metrics,
		LearningEnabled: true,
		MemoryEnabled:   true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPRFeedbackSyncer: %v", err)
	}

	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce 1: %v", err)
	}
	// Second poll must be idempotent for still-open PR #101.
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce 2: %v", err)
	}

	signals, err := st.ListLearningSignals(ctx, store.LearningSignalFilter{RepoNamespace: "faber", RepoName: "home-ops"})
	if err != nil {
		t.Fatalf("ListLearningSignals: %v", err)
	}
	bySource := map[string][]store.LearningSignal{}
	for _, sig := range signals {
		bySource[sig.Source] = append(bySource[sig.Source], sig)
	}

	if len(bySource[store.LearningSignalSourcePRReview]) != 2 {
		t.Fatalf("pr_review count = %d, want 2 (only /faber remember comments) (%+v)", len(bySource[store.LearningSignalSourcePRReview]), bySource[store.LearningSignalSourcePRReview])
	}
	for _, sig := range bySource[store.LearningSignalSourcePRReview] {
		if strings.Contains(sig.RuleCandidate, "Offhand") {
			t.Fatalf("offhand PR comment leaked into sticky constraint: %+v", sig)
		}
	}

	memEntries, err := st.ListMemoryEntries(ctx, store.MemoryListFilter{TenantNamespace: "faber"})
	if err != nil {
		t.Fatalf("ListMemoryEntries: %v", err)
	}
	if len(memEntries) != 2 {
		t.Fatalf("expected 2 Gold memory entries from /faber remember comments, got %d (%+v)", len(memEntries), memEntries)
	}
	for _, me := range memEntries {
		if me.Tier != store.MemoryTierGold || strings.Contains(me.Content, "Offhand") {
			t.Fatalf("unexpected PR memory entry: %+v", me)
		}
	}
	if len(bySource[store.LearningSignalSourcePRClosed]) != 1 {
		t.Fatalf("pr_closed count = %d, want 1", len(bySource[store.LearningSignalSourcePRClosed]))
	}
	if !strings.Contains(bySource[store.LearningSignalSourcePRClosed][0].RuleCandidate, "Terraform") {
		t.Fatalf("expected pr_closed signal to capture reviewer rationale, got %q", bySource[store.LearningSignalSourcePRClosed][0].RuleCandidate)
	}
	if len(bySource[store.LearningSignalSourcePRHumanEdit]) != 1 {
		t.Fatalf("pr_human_edit count = %d, want 1 (PR #104 should not trigger)", len(bySource[store.LearningSignalSourcePRHumanEdit]))
	}
	if bySource[store.LearningSignalSourcePRHumanEdit][0].PRNumber != 103 {
		t.Fatalf("pr_human_edit PRNumber = %d, want 103", bySource[store.LearningSignalSourcePRHumanEdit][0].PRNumber)
	}

	if got := testutil.ToFloat64(metrics.LearningSignalsTotal.WithLabelValues(store.LearningSignalSourcePRReview)); got != 2 {
		t.Fatalf("pr_review metric = %v, want 2", got)
	}
	if got := testutil.ToFloat64(metrics.LearningSignalsTotal.WithLabelValues(store.LearningSignalSourcePRClosed)); got != 1 {
		t.Fatalf("pr_closed metric = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.LearningSignalsTotal.WithLabelValues(store.LearningSignalSourcePRHumanEdit)); got != 1 {
		t.Fatalf("pr_human_edit metric = %v, want 1", got)
	}
}

func TestReadRepoFileDriversAndArchiveFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. Archive fallback when driver does not implement FileReader.
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	content := []byte("# Rules\n- Keep digests pinned\n")
	if err := tw.WriteHeader(&tar.Header{Name: "repo-main/.faber/rules.md", Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}

	fallbackDrv := &learningTestForge{bundle: &sandbox.RepoBundle{Archive: buf.Bytes()}}
	got, found, err := forge.ReadRepoFile(ctx, fallbackDrv, "main", ".faber/rules.md")
	if err != nil || !found || string(got) != string(content) {
		t.Fatalf("ReadRepoFile archive fallback = (%q, %v, %v)", string(got), found, err)
	}
	_, found, err = forge.ReadRepoFile(ctx, fallbackDrv, "main", ".faber/missing.md")
	if err != nil || found {
		t.Fatalf("ReadRepoFile missing = (found=%v, err=%v), want (false, nil)", found, err)
	}

	// 2. GitHub, GitLab, and Gitea HTTP FetchFile including 404.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "missing.md"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
			if _, writeErr := w.Write(content); writeErr != nil {
				t.Errorf("write response: %v", writeErr)
			}
		}
	}))
	defer srv.Close()

	ghDrv, err := forgegithub.New(forgegithub.Config{Owner: "org", Repo: "repo", Token: "tok", APIBaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	glDrv, err := forgegitlab.New(forgegitlab.Config{Owner: "org", Repo: "repo", Token: "tok", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	gtDrv, err := forgegitea.New(forgegitea.Config{Owner: "org", Repo: "repo", Token: "tok", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}

	for _, drv := range []forge.Forge{ghDrv, glDrv, gtDrv} {
		data, ok, err := forge.ReadRepoFile(ctx, drv, "main", ".faber/rules.md")
		if err != nil || !ok || string(data) != string(content) {
			t.Fatalf("%s ReadRepoFile found = (%q, %v, %v)", drv.Provider(), string(data), ok, err)
		}
		_, ok, err = forge.ReadRepoFile(ctx, drv, "main", ".faber/missing.md")
		if err != nil || ok {
			t.Fatalf("%s ReadRepoFile missing = (found=%v, err=%v)", drv.Provider(), ok, err)
		}
	}
}
