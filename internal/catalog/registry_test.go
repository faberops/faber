package catalog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/faberops/faber/internal/observability"
)

func TestCatalogManagerMultiSourceMergeSearchAndMetrics(t *testing.T) {
	t.Parallel()

	// 1. Local dir:// catalog adding a custom connector and overriding embedded flux-failure-fixer.
	localDir := t.TempDir()
	customConnDir := filepath.Join(localDir, "connectors", "custom-loki")
	if err := os.MkdirAll(customConnDir, 0o750); err != nil {
		t.Fatalf("mkdir custom-loki: %v", err)
	}
	if err := os.WriteFile(filepath.Join(customConnDir, "pack.yaml"), []byte(`apiVersion: catalog.faberops.dev/v2
kind: CatalogPack
metadata:
  name: custom-loki
  category: connectors
  version: 2.0.0
  title: Custom Loki Connector
  description: Private Loki log search connector.
  tags: [loki, logs, private]
  maintainers: [acme]
spec:
  minFaberVersion: v2.0.0
  tier: community
  manifests:
    - connector.yaml
  connector:
    type: loki
    priority: P1
    capabilities:
      - read
  parameters:
    - name: namespace
      default: faber
`), 0o600); err != nil {
		t.Fatalf("write custom-loki pack.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(customConnDir, "connector.yaml"), []byte(`apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: custom-loki
  namespace: {{ .namespace }}
spec:
  type: loki
  url: http://loki.monitoring.svc.cluster.local:3100
  capabilities:
    - read
`), 0o600); err != nil {
		t.Fatalf("write custom-loki connector.yaml: %v", err)
	}

	overrideDir := filepath.Join(localDir, "playbooks", "flux-failure-fixer")
	if err := os.MkdirAll(overrideDir, 0o750); err != nil {
		t.Fatalf("mkdir override: %v", err)
	}
	if err := os.WriteFile(filepath.Join(overrideDir, "pack.yaml"), []byte(`apiVersion: catalog.faberops.dev/v2
kind: CatalogPack
metadata:
  name: flux-failure-fixer
  category: playbooks
  version: 2.1.0
  title: Flux Failure Fixer (Org Override)
  description: Custom organization override for Flux failure remediation.
  tags: [flux, gitops, org-override]
  maintainers: [acme]
spec:
  minFaberVersion: v2.0.0
  tier: verified
  manifests:
    - playbook.yaml
  safety:
    ceiling: HITL
    defaultTrust: HITL
    rollback:
      strategy: revert-pr
      description: Revert pull request on failure.
  parameters:
    - name: namespace
      default: faber
    - name: repositoryRef
      required: true
      default: cluster-gitops
`), 0o600); err != nil {
		t.Fatalf("write override pack.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(overrideDir, "playbook.yaml"), []byte(`apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: flux-failure-fixer
  namespace: {{ .namespace }}
spec:
  playbook:
    oci: ghcr.io/faberops/catalog/playbooks/flux-failure-fixer:2
  trust: HITL
  repositoryRefs:
    - name: {{ .repositoryRef }}
`), 0o600); err != nil {
		t.Fatalf("write override playbook.yaml: %v", err)
	}

	// 2. OCI registry source hosting a scaffolded Catalog v2 repo.
	ociSrcDir := t.TempDir()
	if err := InitCatalogRepo(ociSrcDir, "oci-community"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	reg := newMockOCIRegistry(t, false)
	ociRef := fmt.Sprintf("oci://%s/faberops/community:v2.0.0", reg.host(t))
	pushClient := NewOCIClient(OCIOptions{AllowLoopback: true, AllowPlainHTTP: true})
	if _, err := pushClient.PushCatalogBundle(context.Background(), ociSrcDir, ociRef, RegistryAuth{}); err != nil {
		t.Fatalf("PushCatalogBundle: %v", err)
	}

	metrics := observability.NewMetrics()
	mgr, err := NewCatalogManager(ManagerOptions{
		Sources: []SourceConfig{
			{Name: "local-org", URL: "dir://" + localDir},
			{Name: "oci-community", URL: ociRef, AllowLoopback: true, AllowPlainHTTP: true},
		},
		Metrics: metrics,
	})
	if err != nil {
		t.Fatalf("NewCatalogManager: %v", err)
	}

	if err := mgr.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	fluxPack, err := mgr.GetPack(context.Background(), "playbooks/flux-failure-fixer")
	if err != nil {
		t.Fatalf("GetPack flux-failure-fixer: %v", err)
	}
	if fluxPack.Pack.Metadata.Version != "2.1.0" || fluxPack.Source != "local-org" {
		t.Fatalf("expected local-org override v2.1.0, got version=%q source=%q", fluxPack.Pack.Metadata.Version, fluxPack.Source)
	}

	lokiHits, err := mgr.Search(context.Background(), SearchFilter{
		Query:    "loki",
		Category: CategoryConnectors,
		Tag:      "private",
		Tier:     TierCommunity,
	})
	if err != nil {
		t.Fatalf("Search loki: %v", err)
	}
	if len(lokiHits) != 1 || lokiHits[0].ID != "connectors/custom-loki" {
		t.Fatalf("unexpected loki search hits: %+v", lokiHits)
	}

	ociHits, err := mgr.Search(context.Background(), SearchFilter{Source: "oci-community"})
	if err != nil {
		t.Fatalf("Search oci-community: %v", err)
	}
	if len(ociHits) != 4 {
		t.Fatalf("unexpected oci-community search hits count=%d: %+v", len(ociHits), ociHits)
	}

	verifiedHits, err := mgr.Search(context.Background(), SearchFilter{Tier: TierVerified})
	if err != nil {
		t.Fatalf("Search verified: %v", err)
	}
	if len(verifiedHits) == 0 {
		t.Fatal("expected at least one verified pack in merged catalog")
	}

	if got := testutil.ToFloat64(metrics.CatalogSyncTotal.WithLabelValues("embedded", "ok")); got != 1 {
		t.Errorf("faber_catalog_sync_total{embedded,ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.CatalogSyncTotal.WithLabelValues("local-org", "ok")); got != 1 {
		t.Errorf("faber_catalog_sync_total{local-org,ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.CatalogSyncTotal.WithLabelValues("oci-community", "ok")); got != 1 {
		t.Errorf("faber_catalog_sync_total{oci-community,ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.CatalogPacksLoaded.WithLabelValues("playbooks")); got < 6 {
		t.Errorf("faber_catalog_packs_loaded{playbooks} = %v, want >= 6", got)
	}
}

func TestCatalogManagerTTLCacheAndConcurrency(t *testing.T) {
	t.Parallel()

	ociSrcDir := t.TempDir()
	if err := InitCatalogRepo(ociSrcDir, "ttl-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	reg := newMockOCIRegistry(t, false)
	ociRef := fmt.Sprintf("oci://%s/faberops/ttl-cat:v2", reg.host(t))
	pushClient := NewOCIClient(OCIOptions{AllowLoopback: true, AllowPlainHTTP: true})
	if _, err := pushClient.PushCatalogBundle(context.Background(), ociSrcDir, ociRef, RegistryAuth{}); err != nil {
		t.Fatalf("PushCatalogBundle: %v", err)
	}
	reg.pullCount.Store(0)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	mgr, err := NewCatalogManager(ManagerOptions{
		Sources: []SourceConfig{
			{Name: "oci-ttl", URL: ociRef, AllowLoopback: true, AllowPlainHTTP: true},
		},
		CacheTTL: 10 * time.Minute,
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("NewCatalogManager: %v", err)
	}

	if _, err := mgr.List(context.Background()); err != nil {
		t.Fatalf("List 1: %v", err)
	}
	if got := reg.pullCount.Load(); got != 1 {
		t.Fatalf("expected 1 OCI pull on initial List, got %d", got)
	}

	clockMu.Lock()
	curTime = curTime.Add(5 * time.Minute)
	clockMu.Unlock()
	if _, err := mgr.List(context.Background()); err != nil {
		t.Fatalf("List 2: %v", err)
	}
	if got := reg.pullCount.Load(); got != 1 {
		t.Fatalf("expected TTL cache hit (still 1 pull), got %d", got)
	}

	clockMu.Lock()
	curTime = curTime.Add(6 * time.Minute)
	clockMu.Unlock()
	if _, err := mgr.List(context.Background()); err != nil {
		t.Fatalf("List 3: %v", err)
	}
	if got := reg.pullCount.Load(); got != 2 {
		t.Fatalf("expected 2 OCI pulls after TTL expiry, got %d", got)
	}

	mgr.Invalidate()
	if _, err := mgr.List(context.Background()); err != nil {
		t.Fatalf("List 4: %v", err)
	}
	if got := reg.pullCount.Load(); got != 3 {
		t.Fatalf("expected 3 OCI pulls after Invalidate, got %d", got)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			switch id % 4 {
			case 0:
				if _, searchErr := mgr.Search(ctx, SearchFilter{Query: "sample"}); searchErr != nil {
					errCh <- searchErr
				}
			case 1:
				if _, getErr := mgr.GetPack(ctx, "playbooks/sample-health-watch"); getErr != nil {
					errCh <- getErr
				}
			case 2:
				_ = mgr.Sources()
			case 3:
				if syncErr := mgr.Sync(ctx); syncErr != nil {
					errCh <- syncErr
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent manager call failed: %v", err)
	}
}
