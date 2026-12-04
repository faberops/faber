package trigger

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
	"github.com/faberops/faber/internal/upgrades/datasource"
)

func TestSelectNewestMaturedFallbackPreventsSoakStarvation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "soak-fallback.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	pub201 := now.Add(-96 * time.Hour) // 4d old -> matured past 72h patch soak
	pub202 := now.Add(-2 * time.Hour)  // 2h old -> still soaking

	poller := &DependencyScanPoller{upgradeStore: st}
	dep := upgrades.Dependency{
		Manager:      "flux-oci",
		PackageName:  "ghcr.io/acme/app",
		CurrentValue: "2.0.0",
		Versioning:   "semver",
	}
	dsRes := DatasourceResolution{
		Releases: []datasource.Release{
			{Version: "2.0.0", PublishedAt: &pub201},
			{Version: "2.0.1", PublishedAt: &pub201},
			{Version: "2.0.2", PublishedAt: &pub202},
		},
	}
	minAge := &faberv1beta1.MinimumReleaseAgeConfig{
		Patch: &metav1.Duration{Duration: 72 * time.Hour},
	}

	ver, _, _, _, ok := poller.selectNewestMaturedFallback(ctx, "faber", "acme/home-ops", dep, dsRes, "2.0.2", minAge, now)
	if !ok {
		t.Fatalf("expected matured fallback 2.0.1 when 2.0.2 is still soaking")
	}
	if ver != "2.0.1" {
		t.Fatalf("fallback version = %q, want 2.0.1", ver)
	}

	// If 2.0.1 is quarantined, fallback must NOT pick it.
	if err := st.AddVersionQuarantine(ctx, &store.VersionQuarantine{
		TenantNamespace: "faber",
		Repo:            "acme/home-ops",
		PackageName:     dep.PackageName,
		Version:         "2.0.1",
		Reason:          "reverted after crash",
		CreatedAt:       now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("AddVersionQuarantine: %v", err)
	}
	ver, _, _, _, ok = poller.selectNewestMaturedFallback(ctx, "faber", "acme/home-ops", dep, dsRes, "2.0.2", minAge, now)
	if ok {
		t.Fatalf("expected quarantined 2.0.1 to be skipped, got %q", ver)
	}
}
