package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

type deferMergeForgeStub struct {
	*fakeForgeClient
	checksState  forge.PRCheckState
	mergeErr     error
	autoMergeErr error
	mergeCalls   int
	autoCalls    int
}

func (f *deferMergeForgeStub) GetPRChecks(_ context.Context, _ int, _ string) (*forge.PRChecksResult, error) {
	return &forge.PRChecksResult{State: f.checksState, Summary: string(f.checksState)}, nil
}

func (f *deferMergeForgeStub) MergePR(_ context.Context, req forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	f.mergeCalls++
	if f.mergeErr != nil {
		return nil, f.mergeErr
	}
	return &forge.AutoMergeResult{PRNumber: int32(req.PRNumber), Merged: true, CommitSHA: "deadbeef1234"}, nil
}

func (f *deferMergeForgeStub) EnableAutoMerge(_ context.Context, _ forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	f.autoCalls++
	if f.autoMergeErr != nil {
		return nil, f.autoMergeErr
	}
	return &forge.AutoMergeResult{Enabled: true}, nil
}

func TestMaybeMergeAlreadyOpenPRDefersWhenAutoMergeUnavailableAndChecksPending(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	decidedAt := now.Add(-2 * time.Minute)

	stub := &deferMergeForgeStub{
		fakeForgeClient: &fakeForgeClient{},
		checksState:     forge.PRCheckStatePassing,
		mergeErr:        errors.Join(errors.New("github: merge PR #2087 returned HTTP 405 (Pull Request is not mergeable)"), forge.ErrMergeNotReady),
		autoMergeErr:    errors.New("auto-merge is not allowed for this repository"),
	}
	r := &AutomationRunReconciler{
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return stub, nil
		},
	}

	resolved := &ResolvedAutomation{
		PrimaryRepo: &faberv1beta1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"}},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "faber"},
		Status: faberv1beta1.AutomationRunStatus{
			PR: &faberv1beta1.PullRequestStatus{
				Number:    2087,
				URL:       "https://github.com/example/home-ops/pull/2087",
				State:     faberv1beta1.PullRequestStateOpen,
				CommitSHA: "abc1234",
			},
		},
	}
	routes := []MatchedPlaybookRoute{{
		Route:  faberv1beta1.PlaybookRoute{Name: "open-upgrade-pr", Action: "open-upgrade-pr"},
		Action: faberv1beta1.PlaybookAction{Name: "open-upgrade-pr", Kind: faberv1beta1.ActionKindOpenPR, AutoMerge: true},
	}}
	cp := &store.Checkpoint{DecidedBy: "jan", DecidedAt: &decidedAt}

	// First attempt hits HTTP 405 ErrMergeNotReady + auto-merge disabled -> must defer instead of failing!
	_, _, err := r.maybeMergeAlreadyOpenPR(context.Background(), resolved, run, routes, cp, now, nil)
	if !errors.Is(err, errPRMergeDeferred) {
		t.Fatalf("expected errPRMergeDeferred on transient HTTP 405, got %v", err)
	}

	// Next reconcile once PR is mergeable -> merges cleanly!
	stub.mergeErr = nil
	rem, handled, err := r.maybeMergeAlreadyOpenPR(context.Background(), resolved, run, routes, cp, now.Add(30*time.Second), nil)
	if err != nil || !handled || len(rem) != 0 {
		t.Fatalf("expected clean merge on retry, got rem=%d handled=%v err=%v", len(rem), handled, err)
	}
	if run.Status.PR.State != faberv1beta1.PullRequestStateMerged {
		t.Fatalf("expected PR state Merged, got %q", run.Status.PR.State)
	}
}
