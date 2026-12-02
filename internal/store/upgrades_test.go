package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpgradeStoreContract_SQLite(t *testing.T) {
	t.Parallel()
	runUpgradeStoreContractTests(t, func(t *testing.T) Store {
		t.Helper()
		ctx := context.Background()
		st, err := Open(ctx, Config{
			Driver:     DriverSQLite,
			SQLitePath: filepath.Join(t.TempDir(), "upgrades-contract.db"),
		})
		if err != nil {
			t.Fatalf("Open(sqlite): %v", err)
		}
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Errorf("close sqlite store: %v", err)
			}
		})
		return st
	})
}

func TestUpgradeStoreContract_Postgres(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(testPostgresDSNEnv))
	if baseDSN == "" {
		t.Skipf("skipping PostgreSQL upgrades contract tests: %s is unset", testPostgresDSNEnv)
	}
	runUpgradeStoreContractTests(t, func(t *testing.T) Store {
		t.Helper()
		dsn, _ := newIsolatedPostgresSchema(t, baseDSN)
		st, err := Open(context.Background(), Config{
			Driver:      DriverPostgres,
			PostgresDSN: dsn,
		})
		if err != nil {
			t.Fatalf("Open(postgres): %v", err)
		}
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Errorf("close postgres store: %v", err)
			}
		})
		return st
	})
}

func runUpgradeStoreContractTests(t *testing.T, newStore func(t *testing.T) Store) {
	t.Run("PackageObservationsEarliestFirstSeenAndTenantIsolation", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(6 * time.Hour)
		tEarlier := t0.Add(-2 * time.Hour)
		pub := t0.Add(-24 * time.Hour)

		// Fail-closed on empty tenant_namespace.
		if _, err := st.RecordPackageObservation(ctx, &PackageObservation{
			Repo: "org/gitops", Manager: "flux-oci", PackageName: "ghcr.io/org/chart", Version: "1.2.3",
		}); err == nil {
			t.Fatal("expected error recording observation without tenant_namespace")
		}
		if _, err := st.ListPackageObservations(ctx, PackageObservationFilter{}); err == nil {
			t.Fatal("expected error listing observations without tenant_namespace")
		}
		if _, err := st.GetPackageObservation(ctx, "team-a", "org/gitops", "flux-oci", "missing", "1.0.0"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for missing observation, got %v", err)
		}

		// Record initial observation at t0.
		got1, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			Manager:         "flux-oci",
			PackageName:     "ghcr.io/org/chart",
			Version:         "1.2.3",
			Digest:          "sha256:aaa",
			FirstSeenAt:     t0,
			UpdatedAt:       t0,
		})
		if err != nil {
			t.Fatalf("RecordPackageObservation initial: %v", err)
		}
		if !got1.FirstSeenAt.Equal(t0) || got1.Digest != "sha256:aaa" || got1.ReleasePublishedAt != nil {
			t.Fatalf("unexpected initial observation: %+v", got1)
		}

		// Re-record later at t1 with release_published_at and empty digest: preserves t0 first_seen_at and sha256:aaa.
		got2, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace:    "team-a",
			Repo:               "org/gitops",
			Manager:            "flux-oci",
			PackageName:        "ghcr.io/org/chart",
			Version:            "1.2.3",
			FirstSeenAt:        t1,
			ReleasePublishedAt: &pub,
			UpdatedAt:          t1,
		})
		if err != nil {
			t.Fatalf("RecordPackageObservation second: %v", err)
		}
		if !got2.FirstSeenAt.Equal(t0) {
			t.Fatalf("first_seen_at regressed: got %v, want %v", got2.FirstSeenAt, t0)
		}
		if got2.Digest != "sha256:aaa" {
			t.Fatalf("digest lost on empty update: got %q, want sha256:aaa", got2.Digest)
		}
		if got2.ReleasePublishedAt == nil || !got2.ReleasePublishedAt.Equal(pub) {
			t.Fatalf("release_published_at mismatch: got %v, want %v", got2.ReleasePublishedAt, pub)
		}

		// Backfill an even earlier first_seen_at: moves earliest timestamp backward.
		got3, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			Manager:         "flux-oci",
			PackageName:     "ghcr.io/org/chart",
			Version:         "1.2.3",
			Digest:          "sha256:bbb",
			FirstSeenAt:     tEarlier,
			UpdatedAt:       t1.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("RecordPackageObservation backfill: %v", err)
		}
		if !got3.FirstSeenAt.Equal(tEarlier) || got3.Digest != "sha256:bbb" {
			t.Fatalf("expected backfilled first_seen_at=%v and digest=sha256:bbb, got %+v", tEarlier, got3)
		}
		if got3.ReleasePublishedAt == nil || !got3.ReleasePublishedAt.Equal(pub) {
			t.Fatalf("existing release_published_at should be preserved when nil passed: %+v", got3)
		}

		// Separate tenant cannot see team-a observations.
		if _, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace: "team-b",
			Repo:            "org/gitops",
			Manager:         "flux-oci",
			PackageName:     "ghcr.io/org/chart",
			Version:         "1.2.3",
			FirstSeenAt:     t1,
			UpdatedAt:       t1,
		}); err != nil {
			t.Fatalf("RecordPackageObservation team-b: %v", err)
		}

		listA, err := st.ListPackageObservations(ctx, PackageObservationFilter{TenantNamespace: "team-a", Repo: "org/gitops"})
		if err != nil {
			t.Fatalf("ListPackageObservations team-a: %v", err)
		}
		if len(listA) != 1 || listA[0].TenantNamespace != "team-a" {
			t.Fatalf("unexpected team-a observations: %+v", listA)
		}

		fetched, err := st.GetPackageObservation(ctx, "team-a", "org/gitops", "flux-oci", "ghcr.io/org/chart", "1.2.3")
		if err != nil {
			t.Fatalf("GetPackageObservation: %v", err)
		}
		if !fetched.FirstSeenAt.Equal(tEarlier) {
			t.Fatalf("GetPackageObservation first_seen_at = %v, want %v", fetched.FirstSeenAt, tEarlier)
		}

		// Record scan metadata, then verify nil-metadata updates preserve it and explicit updates replace it.
		readyAt := t1.Add(48 * time.Hour)
		withMeta, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			Manager:         "flux-oci",
			PackageName:     "ghcr.io/org/chart",
			Version:         "1.2.3",
			FirstSeenAt:     t1,
			UpdatedAt:       t1.Add(2 * time.Minute),
			Metadata: &PackageObservationMetadata{
				AutomationName:    "gitops-upgrades",
				CurrentVersion:    "1.2.2",
				UpdateType:        "patch",
				SoakReadyAt:       &readyAt,
				ClusterHealth:     "healthy",
				ExternallyExposed: true,
				ActiveCVEs:        []string{"CVE-2026-12345"},
			},
		})
		if err != nil {
			t.Fatalf("RecordPackageObservation with metadata: %v", err)
		}
		if withMeta.Metadata == nil || withMeta.Metadata.CurrentVersion != "1.2.2" || withMeta.Metadata.UpdateType != "patch" ||
			withMeta.Metadata.ClusterHealth != "healthy" || withMeta.Metadata.AutomationName != "gitops-upgrades" ||
			withMeta.Metadata.SoakReadyAt == nil || !withMeta.Metadata.SoakReadyAt.Equal(readyAt) {
			t.Fatalf("unexpected persisted observation metadata: %+v", withMeta.Metadata)
		}

		// A planner-style call without Metadata must preserve the previously persisted metadata.
		preserved, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			Manager:         "flux-oci",
			PackageName:     "ghcr.io/org/chart",
			Version:         "1.2.3",
			FirstSeenAt:     t1,
			UpdatedAt:       t1.Add(3 * time.Minute),
		})
		if err != nil {
			t.Fatalf("RecordPackageObservation nil metadata: %v", err)
		}
		if preserved.Metadata == nil || preserved.Metadata.UpdateType != "patch" || preserved.Metadata.SoakReadyAt == nil || !preserved.Metadata.SoakReadyAt.Equal(readyAt) {
			t.Fatalf("expected existing metadata preserved on nil update, got %+v", preserved.Metadata)
		}

		// A fresh scan with updated Metadata replaces previous values cleanly.
		replaced, err := st.RecordPackageObservation(ctx, &PackageObservation{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			Manager:         "flux-oci",
			PackageName:     "ghcr.io/org/chart",
			Version:         "1.2.3",
			FirstSeenAt:     t1,
			UpdatedAt:       t1.Add(4 * time.Minute),
			Metadata: &PackageObservationMetadata{
				AutomationName:    "gitops-upgrades",
				CurrentVersion:    "1.2.2",
				UpdateType:        "patch",
				ClusterHealth:     "unhealthy",
				PreflightDeferred: true,
				PreflightReason:   "unhealthy pod",
			},
		})
		if err != nil {
			t.Fatalf("RecordPackageObservation replace metadata: %v", err)
		}
		if replaced.Metadata == nil || replaced.Metadata.ClusterHealth != "unhealthy" || !replaced.Metadata.PreflightDeferred || replaced.Metadata.SoakReadyAt != nil {
			t.Fatalf("expected metadata replaced cleanly, got %+v", replaced.Metadata)
		}

		if err := st.DeletePackageObservation(ctx, "team-a", "org/gitops", "flux-oci", "ghcr.io/org/chart", "1.2.3"); err != nil {
			t.Fatalf("DeletePackageObservation: %v", err)
		}
		if _, err := st.GetPackageObservation(ctx, "team-a", "org/gitops", "flux-oci", "ghcr.io/org/chart", "1.2.3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound after delete, got %v", err)
		}
		if err := st.DeletePackageObservation(ctx, "team-a", "org/gitops", "flux-oci", "ghcr.io/org/chart", "1.2.3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound deleting absent observation, got %v", err)
		}
	})

	t.Run("VersionQuarantinesExpiryRemovalAndTenantIsolation", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		future := now.Add(7 * 24 * time.Hour)
		past := now.Add(-time.Hour)

		// Permanent quarantine in team-a.
		qPerm := &VersionQuarantine{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			PackageName:     "ghcr.io/org/app",
			Version:         "2.0.0",
			Reason:          "post-merge CrashLoopBackOff",
			RunID:           "run-101",
			CreatedAt:       now,
		}
		if err := st.AddVersionQuarantine(ctx, qPerm); err != nil {
			t.Fatalf("AddVersionQuarantine permanent: %v", err)
		}
		if qPerm.ID == "" {
			t.Fatal("expected generated quarantine ID")
		}

		// Expiring quarantine in team-a (active at now, expired after future).
		qTemp := &VersionQuarantine{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			PackageName:     "ghcr.io/org/app",
			Version:         "2.0.1",
			Reason:          "flaky chart migration",
			CreatedAt:       now,
			ExpiresAt:       &future,
		}
		if err := st.AddVersionQuarantine(ctx, qTemp); err != nil {
			t.Fatalf("AddVersionQuarantine temp: %v", err)
		}

		// Already-expired quarantine in team-a.
		qExp := &VersionQuarantine{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			PackageName:     "ghcr.io/org/app",
			Version:         "1.9.9",
			Reason:          "old issue",
			CreatedAt:       past.Add(-time.Hour),
			ExpiresAt:       &past,
		}
		if err := st.AddVersionQuarantine(ctx, qExp); err != nil {
			t.Fatalf("AddVersionQuarantine expired: %v", err)
		}

		// Active checks.
		active, got, err := st.IsVersionQuarantined(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "2.0.0", now)
		if err != nil || !active || got == nil || got.Reason != "post-merge CrashLoopBackOff" {
			t.Fatalf("expected 2.0.0 quarantined, got active=%v q=%+v err=%v", active, got, err)
		}
		active, _, err = st.IsVersionQuarantined(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "2.0.1", now)
		if err != nil || !active {
			t.Fatalf("expected 2.0.1 active before expiry, got active=%v err=%v", active, err)
		}
		active, _, err = st.IsVersionQuarantined(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "2.0.1", future.Add(time.Second))
		if err != nil || active {
			t.Fatalf("expected 2.0.1 inactive after expiry, got active=%v err=%v", active, err)
		}
		active, _, err = st.IsVersionQuarantined(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "1.9.9", now)
		if err != nil || active {
			t.Fatalf("expected 1.9.9 expired, got active=%v err=%v", active, err)
		}
		// Tenant isolation: team-b is not quarantined.
		active, _, err = st.IsVersionQuarantined(ctx, "team-b", "org/gitops", "ghcr.io/org/app", "2.0.0", now)
		if err != nil || active {
			t.Fatalf("expected team-b not quarantined, got active=%v err=%v", active, err)
		}

		// List active vs include expired.
		activeList, err := st.ListVersionQuarantines(ctx, VersionQuarantineFilter{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			Now:             now,
		})
		if err != nil {
			t.Fatalf("ListVersionQuarantines active: %v", err)
		}
		if len(activeList) != 2 {
			t.Fatalf("expected 2 active quarantines, got %d: %+v", len(activeList), activeList)
		}
		allList, err := st.ListVersionQuarantines(ctx, VersionQuarantineFilter{
			TenantNamespace: "team-a",
			Repo:            "org/gitops",
			IncludeExpired:  true,
		})
		if err != nil {
			t.Fatalf("ListVersionQuarantines all: %v", err)
		}
		if len(allList) != 3 {
			t.Fatalf("expected 3 total quarantines, got %d", len(allList))
		}

		// Remove quarantine and verify ErrNotFound on second delete.
		if err := st.RemoveVersionQuarantine(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "2.0.0"); err != nil {
			t.Fatalf("RemoveVersionQuarantine: %v", err)
		}
		if err := st.RemoveVersionQuarantine(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "2.0.0"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound on second remove, got %v", err)
		}
		active, _, err = st.IsVersionQuarantined(ctx, "team-a", "org/gitops", "ghcr.io/org/app", "2.0.0", now)
		if err != nil || active {
			t.Fatalf("expected 2.0.0 unquarantined after removal, got active=%v err=%v", active, err)
		}
	})

	t.Run("DatasourceCacheGetPutAndUpsert", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

		if _, err := st.GetDatasourceCache(ctx, "missing-key"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for missing cache key, got %v", err)
		}
		if err := st.PutDatasourceCache(ctx, &DatasourceCacheEntry{}); err == nil {
			t.Fatal("expected error for empty cache_key")
		}

		entry := &DatasourceCacheEntry{
			CacheKey:     "github-releases:fluxcd/flux2",
			ETag:         `W/"abc123"`,
			LastModified: "Tue, 02 Dec 2026 10:00:00 GMT",
			BodyJSON:     `[{"tag_name":"v2.5.0"}]`,
			FetchedAt:    now,
		}
		if err := st.PutDatasourceCache(ctx, entry); err != nil {
			t.Fatalf("PutDatasourceCache initial: %v", err)
		}
		got, err := st.GetDatasourceCache(ctx, entry.CacheKey)
		if err != nil {
			t.Fatalf("GetDatasourceCache: %v", err)
		}
		if got.ETag != entry.ETag || got.BodyJSON != entry.BodyJSON || !got.FetchedAt.Equal(now) {
			t.Fatalf("unexpected cached entry: %+v", got)
		}

		// Upsert updates ETag, body, and fetched_at.
		entry.ETag = `W/"def456"`
		entry.BodyJSON = `[{"tag_name":"v2.5.1"}]`
		entry.FetchedAt = now.Add(time.Hour)
		if err := st.PutDatasourceCache(ctx, entry); err != nil {
			t.Fatalf("PutDatasourceCache update: %v", err)
		}
		got2, err := st.GetDatasourceCache(ctx, entry.CacheKey)
		if err != nil {
			t.Fatalf("GetDatasourceCache after upsert: %v", err)
		}
		if got2.ETag != `W/"def456"` || got2.BodyJSON != `[{"tag_name":"v2.5.1"}]` || !got2.FetchedAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("unexpected upserted entry: %+v", got2)
		}
	})

	t.Run("quarantine_get_and_remove_by_id", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		q := &VersionQuarantine{
			TenantNamespace: "team-id",
			Repo:            "acme/gitops",
			PackageName:     "ghcr.io/acme/api",
			Version:         "2.0.0",
			Reason:          "crashloop",
		}
		if err := st.AddVersionQuarantine(ctx, q); err != nil {
			t.Fatalf("AddVersionQuarantine: %v", err)
		}
		got, err := st.GetVersionQuarantine(ctx, q.ID)
		if err != nil {
			t.Fatalf("GetVersionQuarantine: %v", err)
		}
		if got.ID != q.ID || got.TenantNamespace != "team-id" || got.Version != "2.0.0" {
			t.Fatalf("unexpected GetVersionQuarantine: %+v", got)
		}
		if err := st.RemoveVersionQuarantineByID(ctx, q.ID); err != nil {
			t.Fatalf("RemoveVersionQuarantineByID: %v", err)
		}
		if _, err := st.GetVersionQuarantine(ctx, q.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound after delete, got %v", err)
		}
	})
}
