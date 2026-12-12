package controller

import (
	"context"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/upgrades"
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

func TestForgePRSinkUsesPackageSlotBranchKeyForUpgrades(t *testing.T) {
	repo := makeTestRepository("ops", "home-ops")
	fc := &fakeForgeClient{}
	sink := &ForgePRSink{
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
	}
	mkRun := func(name, version, suffix string) *faberv1beta1.AutomationRun {
		key := "kubernetes/apps/media/plex/app/helmrelease.yaml:ghcr.io/home-operations/plex-next@" + version
		raw := `{"upgrade":{"key":"` + key + `","kind":"single","packageName":"ghcr.io/home-operations/plex-next","updateType":"patch"}}`
		return &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: name},
			Spec: faberv1beta1.AutomationRunSpec{
				DedupeKey: "upgrade/" + key + suffix,
				Input:     &apiextensionsv1.JSON{Raw: []byte(raw)},
			},
		}
	}

	auto := &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "gitops-dependency-upgrader"}}
	for _, run := range []*faberv1beta1.AutomationRun{
		mkRun("run-1", "1.43.6", "#hitl-demo-1"),
		mkRun("run-2", "1.43.7", ""),
	} {
		if _, err := sink.OpenOrUpdatePR(context.Background(), PRSinkRequest{
			Repository: repo,
			Automation: auto,
			Run:        run,
			Output:     []byte(`{"title":"Update plex","summary":"bump tag"}`),
			Diff:       validSampleDiff(),
		}); err != nil {
			t.Fatalf("OpenOrUpdatePR(%s): %v", run.Name, err)
		}
	}

	if len(fc.prCalls) != 2 {
		t.Fatalf("expected 2 PR sync calls, got %d", len(fc.prCalls))
	}
	if fc.prCalls[0].DedupeKey != "deps/plex-next-1.43.6" || fc.prCalls[1].DedupeKey != "deps/plex-next-1.43.7" {
		t.Fatalf("expected short deps branch keys, got %q and %q", fc.prCalls[0].DedupeKey, fc.prCalls[1].DedupeKey)
	}
	if fc.prCalls[0].Title != "chore(deps): update plex-next to 1.43.6" {
		t.Fatalf("expected deterministic upgrade title, got %q", fc.prCalls[0].Title)
	}
	if got := upgrades.PackageSlotKey("package.json:@types/node@22.1.0"); got != "package.json:@types/node" {
		t.Fatalf("expected scoped package slot preserved, got %q", got)
	}
}
