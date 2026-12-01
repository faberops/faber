package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestResolveAttributionAndForgePRSinkWiring(t *testing.T) {
	defaults := &forge.Attribution{
		Enabled: true,
		Name:    "FaberOps",
		Email:   "noreply@faberops.dev",
	}
	repo := makeTestRepository("ops", "home-ops")

	got := ResolveAttribution(defaults, repo)
	if got == nil || !got.Enabled || got.Name != "FaberOps" || got.Email != "noreply@faberops.dev" {
		t.Fatalf("unexpected resolved attribution: %+v", got)
	}
	// Mutating returned copy must not mutate defaults.
	got.Name = "Other"
	if defaults.Name != "FaberOps" {
		t.Fatalf("expected ResolveAttribution to return defensive copy")
	}
	if ResolveAttribution(nil, repo) != nil {
		t.Fatalf("expected nil attribution when defaults is nil")
	}

	fc := &fakeForgeClient{}
	sink := &ForgePRSink{
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		Attribution:  defaults,
	}
	st, err := sink.OpenOrUpdatePR(context.Background(), PRSinkRequest{
		Repository: repo,
		Automation: &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "auto-attr"}},
		Run:        &faberv1beta1.AutomationRun{ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "run-attr"}, Spec: faberv1beta1.AutomationRunSpec{DedupeKey: "k1"}},
		Output:     []byte(`{"title":"Update chart","summary":"bump version"}`),
		Diff:       validSampleDiff(),
	})
	if err != nil {
		t.Fatalf("OpenOrUpdatePR: %v", err)
	}
	if st == nil || st.Number != 77 {
		t.Fatalf("expected PR #77, got %+v", st)
	}
	if len(fc.prCalls) != 1 || fc.prCalls[0].Attribution == nil || fc.prCalls[0].Attribution.Email != "noreply@faberops.dev" {
		t.Fatalf("expected ForgePRSink to forward attribution, got %+v", fc.prCalls)
	}
}
