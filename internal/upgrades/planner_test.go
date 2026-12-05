package upgrades

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

func openPlannerTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), store.Config{
		Driver:     store.DriverSQLite,
		SQLitePath: filepath.Join(t.TempDir(), "planner.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})
	return st
}

func TestPlanUpgradesSoakQuarantineIgnoreBypassAndLockstep(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openPlannerTestStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	tenant := "faber"
	repo := "org/gitops"

	// Quarantine ghcr.io/org/bad-app@1.2.4.
	if err := st.AddVersionQuarantine(ctx, &store.VersionQuarantine{
		TenantNamespace: tenant,
		Repo:            repo,
		PackageName:     "ghcr.io/org/bad-app",
		Version:         "1.2.4",
		Reason:          "reverted due to CrashLoopBackOff",
		CreatedAt:       now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("AddVersionQuarantine: %v", err)
	}

	// Pre-seed observation 4 days ago for a package without release_published_at (first_seen_at fallback).
	if _, err := st.RecordPackageObservation(ctx, &store.PackageObservation{
		TenantNamespace: tenant,
		Repo:            repo,
		Manager:         string(faberv1beta1.DependencyManagerK8sImage),
		PackageName:     "ghcr.io/org/aged-first-seen",
		Version:         "1.0.2",
		FirstSeenAt:     now.Add(-96 * time.Hour),
		UpdatedAt:       now.Add(-96 * time.Hour),
	}); err != nil {
		t.Fatalf("RecordPackageObservation pre-seed: %v", err)
	}

	pubFresh := now.Add(-12 * time.Hour)
	pubOld := now.Add(-10 * 24 * time.Hour)
	minGroup2 := int32(2)
	maxPRs := int32(10)

	trigger := &faberv1beta1.DependencyScanTrigger{
		MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
			Default: &metav1.Duration{Duration: 72 * time.Hour},
			Patch:   &metav1.Duration{Duration: 72 * time.Hour},
			Minor:   &metav1.Duration{Duration: 168 * time.Hour},
		},
		Groups: []faberv1beta1.DependencyGroup{
			{
				Name:             "flux-operator",
				MatchPackages:    []string{"ghcr.io/controlplaneio-fluxcd/*"},
				MinimumGroupSize: &minGroup2,
			},
			{
				Name:             "incomplete-k8s",
				MatchPackages:    []string{"registry.k8s.io/kube-*"},
				MinimumGroupSize: &minGroup2,
			},
		},
		IgnorePatterns:   []string{`^internal/`},
		ProtectedPaths:   []string{"kubernetes/bootstrap/**"},
		MaxConcurrentPRs: &maxPRs,
	}

	res, err := PlanUpgrades(ctx, PlanRequest{
		TenantNamespace: tenant,
		Repo:            repo,
		Trigger:         trigger,
		Store:           st,
		Now:             now,
		Candidates: []UpdateCandidate{
			// Ignored package.
			{
				Dependency: Dependency{File: "apps/a.yaml", Manager: faberv1beta1.DependencyManagerK8sImage, PackageName: "internal/private-tool", CurrentValue: "1.0.0"},
				NewVersion: "1.0.1",
			},
			// Quarantined version.
			{
				Dependency:         Dependency{File: "apps/bad.yaml", Manager: faberv1beta1.DependencyManagerK8sImage, PackageName: "ghcr.io/org/bad-app", CurrentValue: "1.2.3"},
				NewVersion:         "1.2.4",
				ReleasePublishedAt: &pubOld,
			},
			// Fresh patch still soaking (12h < 72h).
			{
				Dependency:         Dependency{File: "apps/soak.yaml", Manager: faberv1beta1.DependencyManagerK8sImage, PackageName: "ghcr.io/org/soaking", CurrentValue: "1.2.3"},
				NewVersion:         "1.2.4",
				ReleasePublishedAt: &pubFresh,
			},
			// Fresh patch with explicit BypassSoak (CVE signal) -> planned first!
			{
				Dependency:         Dependency{File: "apps/cve.yaml", Manager: faberv1beta1.DependencyManagerK8sImage, PackageName: "ghcr.io/org/exposed-api", CurrentValue: "1.2.3"},
				NewVersion:         "1.2.4",
				ReleasePublishedAt: &pubFresh,
				BypassSoak:         true,
				BypassSoakReason:   "CVE-2026-0001 on externally exposed HTTPRoute",
			},
			// First-seen-at fallback (96h > 72h) -> ready!
			{
				Dependency: Dependency{File: "apps/aged.yaml", Manager: faberv1beta1.DependencyManagerK8sImage, PackageName: "ghcr.io/org/aged-first-seen", CurrentValue: "1.0.1"},
				NewVersion: "1.0.2",
			},
			// Complete 2-member lockstep group -> combined into 1 atomic PR.
			{
				Dependency:         Dependency{File: "kubernetes/flux/op.yaml", Manager: faberv1beta1.DependencyManagerFluxHelm, PackageName: "ghcr.io/controlplaneio-fluxcd/flux-operator", CurrentValue: "0.10.0"},
				NewVersion:         "0.10.1",
				ReleasePublishedAt: &pubOld,
			},
			{
				Dependency:         Dependency{File: "kubernetes/flux/inst.yaml", Manager: faberv1beta1.DependencyManagerFluxHelm, PackageName: "ghcr.io/controlplaneio-fluxcd/flux-instance", CurrentValue: "0.10.0"},
				NewVersion:         "0.10.1",
				ReleasePublishedAt: &pubOld,
			},
			// Incomplete 1-of-2 lockstep group -> deferred!
			{
				Dependency:         Dependency{File: "kubernetes/bootstrap/k8s.yaml", Manager: faberv1beta1.DependencyManagerTalos, PackageName: "registry.k8s.io/kube-apiserver", CurrentValue: "v1.32.0"},
				NewVersion:         "v1.32.1",
				ReleasePublishedAt: &pubOld,
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanUpgrades: %v", err)
	}

	if len(res.Skipped) != 2 {
		t.Fatalf("expected 2 skipped (ignored + quarantined), got %d: %+v", len(res.Skipped), res.Skipped)
	}
	if len(res.Soaking) != 1 || res.Soaking[0].Candidate.Dependency.PackageName != "ghcr.io/org/soaking" {
		t.Fatalf("expected 1 soaking package, got %+v", res.Soaking)
	}
	if len(res.DeferredGroups) != 1 || res.DeferredGroups[0].GroupName != "incomplete-k8s" {
		t.Fatalf("expected 1 deferred lockstep group incomplete-k8s, got %+v", res.DeferredGroups)
	}
	if len(res.Planned) != 3 {
		t.Fatalf("expected 3 planned upgrades (CVE bypass, aged first-seen, flux-operator lockstep), got %d: %+v", len(res.Planned), res.Planned)
	}
	// CVE bypass must be prioritized first.
	if res.Planned[0].PackageName != "ghcr.io/org/exposed-api" || !res.Planned[0].SoakBypassed {
		t.Fatalf("expected CVE bypass prioritized first, got %+v", res.Planned[0])
	}
	// Verify lockstep group merged 2 changes.
	var foundLockstep bool
	for _, p := range res.Planned {
		if p.Kind == UpgradeKindLockstep && p.GroupName == "flux-operator" {
			foundLockstep = true
			if len(p.Changes) != 2 {
				t.Fatalf("expected 2 changes in flux-operator lockstep group, got %d", len(p.Changes))
			}
		}
	}
	if !foundLockstep {
		t.Fatalf("flux-operator lockstep upgrade missing from %+v", res.Planned)
	}
}

func TestPlanUpgradesFanOutSharedOCIAndPerAppWavesAndConcurrencyCap(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	threshold := int32(3)
	canary := int32(1)
	maxPRs := int32(3)

	trigger := &faberv1beta1.DependencyScanTrigger{
		ProtectedPaths:   []string{"kubernetes/apps/security/**"},
		FanOutThreshold:  &threshold,
		CanaryCount:      &canary,
		MaxConcurrentPRs: &maxPRs,
	}

	candidates := []UpdateCandidate{
		// Shared OCIRepository with 4 consumer releases -> Atomic HITL.
		{
			Dependency: Dependency{
				File:             "kubernetes/flux/oci/app-template.yaml",
				Manager:          faberv1beta1.DependencyManagerFluxOCI,
				PackageName:      "ghcr.io/bjw-s-labs/helm/app-template",
				CurrentValue:     "3.7.2",
				AffectedReleases: []string{"media/app1", "media/app2", "media/app3", "media/app4"},
			},
			NewVersion: "3.7.3",
		},
		// Per-app repeated chart bump across 4 apps (3 regular + 1 protected) -> Wave 1 Canary (1), Wave 2 Bulk (2), Wave 3 Protected (1).
		{
			Dependency: Dependency{File: "kubernetes/apps/default/alpha/hr.yaml", Manager: faberv1beta1.DependencyManagerFluxHelm, PackageName: "common-chart", CurrentValue: "1.0.0", WorkloadName: "default/alpha"},
			NewVersion: "1.0.1",
		},
		{
			Dependency: Dependency{File: "kubernetes/apps/default/beta/hr.yaml", Manager: faberv1beta1.DependencyManagerFluxHelm, PackageName: "common-chart", CurrentValue: "1.0.0", WorkloadName: "default/beta"},
			NewVersion: "1.0.1",
		},
		{
			Dependency: Dependency{File: "kubernetes/apps/default/gamma/hr.yaml", Manager: faberv1beta1.DependencyManagerFluxHelm, PackageName: "common-chart", CurrentValue: "1.0.0", WorkloadName: "default/gamma"},
			NewVersion: "1.0.1",
		},
		{
			Dependency: Dependency{File: "kubernetes/apps/security/vault/hr.yaml", Manager: faberv1beta1.DependencyManagerFluxHelm, PackageName: "common-chart", CurrentValue: "1.0.0", WorkloadName: "security/vault"},
			NewVersion: "1.0.1",
		},
	}

	res, err := PlanUpgrades(ctx, PlanRequest{
		TenantNamespace: "faber",
		Repo:            "org/gitops",
		Trigger:         trigger,
		Now:             now,
		OpenPRCount:     0,
		Candidates:      candidates,
	})
	if err != nil {
		t.Fatalf("PlanUpgrades fan-out: %v", err)
	}

	// Total proposals = 4 (shared OCI atomic + Wave 1 Canary + Wave 2 Bulk + Wave 3 Protected).
	// With MaxConcurrentPRs=3, 3 are Planned and 1 (Wave 3 Protected) is DeferredByConcurrency!
	if len(res.Planned) != 3 || len(res.DeferredByConcurrency) != 1 {
		t.Fatalf("expected 3 planned + 1 deferred by concurrency, got planned=%d deferred=%d", len(res.Planned), len(res.DeferredByConcurrency))
	}

	all := append(append([]PlannedUpgrade(nil), res.Planned...), res.DeferredByConcurrency...)
	var gotAtomic, gotCanary, gotBulk, gotProtected bool
	for _, p := range all {
		switch {
		case p.Kind == UpgradeKindSharedOCIAtomic:
			gotAtomic = true
			if p.FanOutStrategy != FanOutStrategyAtomicHITL || !p.RequiresHITL || p.FastPathEligible || len(p.AffectedReleases) != 4 {
				t.Fatalf("unexpected shared OCI atomic upgrade: %+v", p)
			}
		case p.Wave == 1 && p.WaveLabel == "canary":
			gotCanary = true
			if len(p.Changes) != 1 || p.ProtectedPath || !p.FastPathEligible {
				t.Fatalf("unexpected Wave 1 canary: %+v", p)
			}
		case p.Wave == 2 && p.WaveLabel == "bulk":
			gotBulk = true
			if len(p.Changes) != 2 || p.ProtectedPath {
				t.Fatalf("unexpected Wave 2 bulk: %+v", p)
			}
		case p.Wave == 3 && p.WaveLabel == "protected":
			gotProtected = true
			if len(p.Changes) != 1 || !p.ProtectedPath || !p.RequiresHITL || p.FastPathEligible {
				t.Fatalf("unexpected Wave 3 protected: %+v", p)
			}
		}
	}
	if !gotAtomic || !gotCanary || !gotBulk || !gotProtected {
		t.Fatalf("missing expected fan-out strategies: atomic=%v canary=%v bulk=%v protected=%v", gotAtomic, gotCanary, gotBulk, gotProtected)
	}
}

func TestPlanUpgradesDropsFilesOutsidePolicyAllowPaths(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	oldPub := now.Add(-10 * 24 * time.Hour)
	allowPaths := []string{"kubernetes/apps/**", "deploy/**"}

	tests := []struct {
		name        string
		file        string
		pkg         string
		wantPlanned bool
	}{
		{
			name:        "in scope app file is kept",
			file:        "kubernetes/apps/media/plex/app/helmrelease.yaml",
			pkg:         "ghcr.io/home-operations/plex-next",
			wantPlanned: true,
		},
		{
			name:        "in scope deploy file is kept",
			file:        "deploy/values.yaml",
			pkg:         "ghcr.io/home-operations/deployed",
			wantPlanned: true,
		},
		{
			name: "kritika inline annotation is dropped",
			file: ".kritika.yaml",
			pkg:  "home-operations/flate",
		},
		{
			name: "github workflow is dropped",
			file: ".github/workflows/ci.yaml",
			pkg:  "actions/checkout",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, openErr := store.Open(ctx, store.Config{
				Driver:     store.DriverSQLite,
				SQLitePath: filepath.Join(t.TempDir(), "planner.db"),
			})
			if openErr != nil {
				t.Fatalf("open sqlite store: %v", openErr)
			}
			t.Cleanup(func() {
				if closeErr := st.Close(); closeErr != nil {
					t.Errorf("close sqlite store: %v", closeErr)
				}
			})
			res, err := PlanUpgrades(ctx, PlanRequest{
				TenantNamespace: "faber",
				Repo:            "org/gitops",
				Trigger: &faberv1beta1.DependencyScanTrigger{
					MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
						Default: &metav1.Duration{Duration: 72 * time.Hour},
					},
				},
				Store:      st,
				Now:        now,
				AllowPaths: allowPaths,
				Candidates: []UpdateCandidate{
					{
						Dependency: Dependency{
							File:         tc.file,
							Manager:      faberv1beta1.DependencyManagerK8sImage,
							PackageName:  tc.pkg,
							CurrentValue: "1.0.0",
						},
						NewVersion:         "1.0.1",
						ReleasePublishedAt: &oldPub,
					},
				},
			})
			if err != nil {
				t.Fatalf("PlanUpgrades: %v", err)
			}

			if tc.wantPlanned {
				if len(res.Planned) != 1 {
					t.Fatalf("expected 1 planned upgrade for %s, got %d: %+v", tc.file, len(res.Planned), res.Planned)
				}
				return
			}

			if len(res.Planned) != 0 {
				t.Fatalf("expected no planned upgrade for out of scope file %s, got %+v", tc.file, res.Planned)
			}
			if len(res.Skipped) != 1 || res.Skipped[0].Reason != SkipReasonOutOfScope {
				t.Fatalf("expected 1 out of scope skip, got %+v", res.Skipped)
			}
			obs, listErr := st.ListPackageObservations(ctx, store.PackageObservationFilter{
				TenantNamespace: "faber",
				Repo:            "org/gitops",
			})
			if listErr != nil {
				t.Fatalf("ListPackageObservations: %v", listErr)
			}
			if len(obs) != 0 {
				t.Fatalf("out of scope dependency must not be stored as observation, got %+v", obs)
			}
		})
	}
}

func TestPlanUpgradesTrimsMixedLockstepGroupToAllowedFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	oldPub := now.Add(-10 * 24 * time.Hour)
	trigger := &faberv1beta1.DependencyScanTrigger{
		MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
			Default: &metav1.Duration{Duration: 72 * time.Hour},
		},
		Groups: []faberv1beta1.DependencyGroup{
			{Name: "flux-operator", MatchPackages: []string{"ghcr.io/controlplaneio-fluxcd/*"}},
		},
	}

	res, err := PlanUpgrades(ctx, PlanRequest{
		TenantNamespace: "faber",
		Repo:            "org/gitops",
		Trigger:         trigger,
		Now:             now,
		AllowPaths:      []string{"kubernetes/apps/**"},
		Candidates: []UpdateCandidate{
			{
				Dependency: Dependency{
					File:         "kubernetes/apps/flux/operator/app/helmrelease.yaml",
					Manager:      faberv1beta1.DependencyManagerFluxHelm,
					PackageName:  "ghcr.io/controlplaneio-fluxcd/flux-operator",
					CurrentValue: "0.10.0",
				},
				NewVersion:         "0.10.1",
				ReleasePublishedAt: &oldPub,
			},
			{
				Dependency: Dependency{
					File:         ".github/workflows/flux.yaml",
					Manager:      faberv1beta1.DependencyManagerFluxHelm,
					PackageName:  "ghcr.io/controlplaneio-fluxcd/flux-instance",
					CurrentValue: "0.10.0",
				},
				NewVersion:         "0.10.1",
				ReleasePublishedAt: &oldPub,
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanUpgrades: %v", err)
	}

	if len(res.Planned) != 1 {
		t.Fatalf("expected 1 planned lockstep upgrade, got %+v", res.Planned)
	}
	planned := res.Planned[0]
	if planned.Kind != UpgradeKindLockstep || planned.GroupName != "flux-operator" {
		t.Fatalf("expected trimmed lockstep group, got %+v", planned)
	}
	if len(planned.Changes) != 1 {
		t.Fatalf("expected lockstep group trimmed to 1 allowed change, got %+v", planned.Changes)
	}
	if planned.Changes[0].Dependency.File != "kubernetes/apps/flux/operator/app/helmrelease.yaml" {
		t.Fatalf("expected the in scope file to survive, got %+v", planned.Changes[0].Dependency.File)
	}
}

func TestPlanUpgradesDropsLockstepGroupWithNoAllowedFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	oldPub := now.Add(-10 * 24 * time.Hour)

	res, err := PlanUpgrades(ctx, PlanRequest{
		TenantNamespace: "faber",
		Repo:            "org/gitops",
		Trigger: &faberv1beta1.DependencyScanTrigger{
			MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
				Default: &metav1.Duration{Duration: 72 * time.Hour},
			},
			Groups: []faberv1beta1.DependencyGroup{
				{Name: "flux-operator", MatchPackages: []string{"ghcr.io/controlplaneio-fluxcd/*"}},
			},
		},
		Now:        now,
		AllowPaths: []string{"kubernetes/apps/**"},
		Candidates: []UpdateCandidate{
			{
				Dependency: Dependency{
					File:         ".github/workflows/flux.yaml",
					Manager:      faberv1beta1.DependencyManagerFluxHelm,
					PackageName:  "ghcr.io/controlplaneio-fluxcd/flux-operator",
					CurrentValue: "0.10.0",
				},
				NewVersion:         "0.10.1",
				ReleasePublishedAt: &oldPub,
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanUpgrades: %v", err)
	}
	if len(res.Planned) != 0 {
		t.Fatalf("expected no planned upgrade when every group member is out of scope, got %+v", res.Planned)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != SkipReasonOutOfScope {
		t.Fatalf("expected 1 out of scope skip, got %+v", res.Skipped)
	}
}

func TestPlanUpgradesPersistsSoakDeadlineInObservationMetadata(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openPlannerTestStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	oldPub := now.Add(-10 * 24 * time.Hour)

	_, err := PlanUpgrades(ctx, PlanRequest{
		TenantNamespace: "faber",
		Repo:            "org/gitops",
		Trigger: &faberv1beta1.DependencyScanTrigger{
			MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
				Default: &metav1.Duration{Duration: 72 * time.Hour},
			},
		},
		Store:          st,
		Now:            now,
		AutomationName: "gitops-dependency-upgrader",
		Candidates: []UpdateCandidate{
			{
				Dependency: Dependency{
					File:         "kubernetes/apps/media/plex/app/helmrelease.yaml",
					Manager:      faberv1beta1.DependencyManagerK8sImage,
					PackageName:  "ghcr.io/home-operations/plex-next",
					CurrentValue: "1.43.5",
				},
				NewVersion:         "1.43.6",
				ReleasePublishedAt: &oldPub,
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanUpgrades: %v", err)
	}

	obs, err := st.GetPackageObservation(ctx, "faber", "org/gitops", string(faberv1beta1.DependencyManagerK8sImage), "ghcr.io/home-operations/plex-next", "1.43.6")
	if err != nil {
		t.Fatalf("GetPackageObservation: %v", err)
	}
	if obs.Metadata == nil {
		t.Fatal("expected observation metadata to be persisted")
	}
	if obs.Metadata.CurrentVersion != "1.43.5" {
		t.Fatalf("observation currentVersion = %q, want 1.43.5", obs.Metadata.CurrentVersion)
	}
	if obs.Metadata.AutomationName != "gitops-dependency-upgrader" {
		t.Fatalf("observation automationName = %q, want gitops-dependency-upgrader", obs.Metadata.AutomationName)
	}
	if obs.Metadata.SoakReadyAt == nil {
		t.Fatal("expected observation to carry a soakReadyAt so it is never reported ready without a deadline")
	}
}
