package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestResolveAttribution(t *testing.T) {
	t.Parallel()

	boolPtr := func(v bool) *bool { return &v }

	tests := []struct {
		name     string
		defaults *forge.Attribution
		repo     *faberv1alpha1.GitOpsRepository
		want     forge.Attribution
	}{
		{
			name:     "default-on when nil defaults and nil repo attribution",
			defaults: nil,
			repo:     &faberv1alpha1.GitOpsRepository{},
			want: forge.Attribution{
				Enabled: true,
				Name:    forge.DefaultAttributionName,
				Email:   forge.DefaultAttributionEmail,
			},
		},
		{
			name: "global disable propagates when repo omits attribution",
			defaults: &forge.Attribution{
				Enabled: false,
				Name:    "FaberOps",
				Email:   "noreply@faberops.dev",
			},
			repo: &faberv1alpha1.GitOpsRepository{},
			want: forge.Attribution{
				Enabled: false,
				Name:    "FaberOps",
				Email:   "noreply@faberops.dev",
			},
		},
		{
			name: "per-repo disable overrides global enabled",
			defaults: &forge.Attribution{
				Enabled: true,
				Name:    "FaberOps",
				Email:   "noreply@faberops.dev",
			},
			repo: &faberv1alpha1.GitOpsRepository{
				Spec: faberv1alpha1.GitOpsRepositorySpec{
					Attribution: &faberv1alpha1.AttributionConfig{
						Enabled: boolPtr(false),
					},
				},
			},
			want: forge.Attribution{
				Enabled: false,
				Name:    "FaberOps",
				Email:   "noreply@faberops.dev",
			},
		},
		{
			name: "per-repo enable overrides global disable and customizes name and email",
			defaults: &forge.Attribution{
				Enabled: false,
				Name:    "Global Bot",
				Email:   "global@example.com",
			},
			repo: &faberv1alpha1.GitOpsRepository{
				Spec: faberv1alpha1.GitOpsRepositorySpec{
					Attribution: &faberv1alpha1.AttributionConfig{
						Enabled: boolPtr(true),
						Name:    "Repo Bot",
						Email:   "repo-bot@example.com",
					},
				},
			},
			want: forge.Attribution{
				Enabled: true,
				Name:    "Repo Bot",
				Email:   "repo-bot@example.com",
			},
		},
		{
			name: "per-repo partial override inherits unspecified fields from global defaults",
			defaults: &forge.Attribution{
				Enabled: true,
				Name:    "Custom Global",
				Email:   "custom-global@example.com",
			},
			repo: &faberv1alpha1.GitOpsRepository{
				Spec: faberv1alpha1.GitOpsRepositorySpec{
					Attribution: &faberv1alpha1.AttributionConfig{
						Name: "Override Name Only",
					},
				},
			},
			want: forge.Attribution{
				Enabled: true,
				Name:    "Override Name Only",
				Email:   "custom-global@example.com",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ResolveAttribution(tc.defaults, tc.repo)
			if got == nil {
				t.Fatalf("ResolveAttribution returned nil")
			}
			if *got != tc.want {
				t.Fatalf("ResolveAttribution() = %+v, want %+v", *got, tc.want)
			}
		})
	}
}

type capturingForge struct {
	lastReq forge.SyncPRRequest
}

func (c *capturingForge) Provider() faberv1alpha1.ForgeProvider {
	return faberv1alpha1.ForgeProviderGitHub
}

func (c *capturingForge) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return nil, nil
}

func (c *capturingForge) SyncPullRequest(_ context.Context, req forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	c.lastReq = req
	return &forge.SyncPRResult{
		Status: &faberv1alpha1.PullRequestStatus{
			URL:    "https://github.com/faberops/demo/pull/1",
			Number: 1,
			Branch: "agent/ops/k1",
			State:  faberv1alpha1.PullRequestStateOpen,
		},
		Action: observability.PRActionOpened,
	}, nil
}

func (c *capturingForge) GetPullRequestInfo(context.Context, int) (*forge.PRInfo, error) {
	return nil, nil
}

func (c *capturingForge) ListPullRequestReviews(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (c *capturingForge) ListPullRequestReviewComments(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, nil
}

func (c *capturingForge) ClosePullRequestWithComment(context.Context, int, string) error {
	return nil
}

func TestForgePRSinkWiresResolvedAttribution(t *testing.T) {
	t.Parallel()

	boolPtr := func(v bool) *bool { return &v }
	capForge := &capturingForge{}
	sink := &ForgePRSink{
		ForgeFactory: func(context.Context, *faberv1alpha1.GitOpsRepository) (forge.Forge, error) {
			return capForge, nil
		},
		Attribution: &forge.Attribution{
			Enabled: false,
			Name:    "Global Bot",
			Email:   "global@example.com",
		},
	}

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider: faberv1alpha1.ForgeProviderGitHub,
				Owner:    "faberops",
				Repo:     "demo",
			},
			Attribution: &faberv1alpha1.AttributionConfig{
				Enabled: boolPtr(true),
				Name:    "FaberOps Custom",
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "faber"},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{DedupeKey: "k1"},
	}

	_, err := sink.OpenOrUpdatePR(context.Background(), PRSinkRequest{
		Repository: repo,
		Policy:     pol,
		Run:        run,
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "kubernetes/apps/demo.yaml", Content: []byte("ok: true\n")}},
		},
	})
	if err != nil {
		t.Fatalf("OpenOrUpdatePR: %v", err)
	}
	if capForge.lastReq.Attribution == nil {
		t.Fatal("expected Attribution to be populated on SyncPRRequest")
	}
	want := forge.Attribution{
		Enabled: true,
		Name:    "FaberOps Custom",
		Email:   "global@example.com",
	}
	if *capForge.lastReq.Attribution != want {
		t.Fatalf("SyncPRRequest.Attribution = %+v, want %+v", *capForge.lastReq.Attribution, want)
	}
}
