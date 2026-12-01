package catalog

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/faberops/faber/internal/observability"
)

const defaultCacheTTL = 15 * time.Minute

// SourceKind identifies how a catalog source is loaded.
type SourceKind string

const (
	// SourceKindEmbedded loads the built-in offline core catalog.
	SourceKindEmbedded SourceKind = "embedded"
	// SourceKindLocal loads packs from a local dir:// or filesystem path.
	SourceKindLocal SourceKind = "local"
	// SourceKindOCI pulls packs from an OCI v2 registry artifact.
	SourceKindOCI SourceKind = "oci"
)

// SourceConfig configures one external local or OCI catalog source.
type SourceConfig struct {
	Name                   string
	URL                    string
	Auth                   RegistryAuth
	AllowPrivateRegistries bool
	AllowLoopback          bool
	AllowPlainHTTP         bool
}

// SourceStatus reports the latest observed sync state for a catalog source.
type SourceStatus struct {
	Name      string     `json:"name"`
	Kind      SourceKind `json:"kind"`
	URL       string     `json:"url"`
	PackCount int        `json:"packCount"`
	LastSync  time.Time  `json:"lastSync,omitempty"`
	Digest    string     `json:"digest,omitempty"`
	LastError string     `json:"lastError,omitempty"`
}

// ManagerOptions configures a multi-source CatalogManager.
type ManagerOptions struct {
	Sources         []SourceConfig
	DisableEmbedded bool
	CacheTTL        time.Duration
	OCIOptions      OCIOptions
	Metrics         *observability.Metrics
	Now             func() time.Time
}

// SearchFilter filters catalog packs by free-text query, category, tag, tier, and source.
type SearchFilter struct {
	Query    string
	Category Category
	Tag      string
	Tier     Tier
	Source   string
}

type managedSource struct {
	name      string
	kind      SourceKind
	url       string
	localDir  string
	ociClient *OCIClient

	snapshot  *Snapshot
	digest    string
	fetchedAt time.Time
	lastError string
}

// CatalogManager merges the embedded core catalog with any configured local
// directory and OCI registry sources behind a thread-safe in-memory TTL cache.
//
//nolint:revive // CatalogManager is the canonical exported manager type name.
type CatalogManager struct {
	mu      sync.RWMutex
	syncMu  sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	metrics *observability.Metrics
	sources []*managedSource
}

// NewCatalogManager builds a multi-source CatalogManager merging embedded core
// packs with all configured local dir:// and oci:// sources.
func NewCatalogManager(opts ManagerOptions) (*CatalogManager, error) {
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var sources []*managedSource
	if !opts.DisableEmbedded {
		sources = append(sources, &managedSource{
			name: EmbeddedSourceName,
			kind: SourceKindEmbedded,
			url:  EmbeddedSourceRef,
		})
	}

	for i, cfg := range opts.Sources {
		src, err := buildManagedSource(cfg, opts.OCIOptions, i)
		if err != nil {
			return nil, err
		}
		sources = append(sources, src)
	}

	return &CatalogManager{
		ttl:     ttl,
		now:     nowFn,
		metrics: opts.Metrics,
		sources: sources,
	}, nil
}

func buildManagedSource(cfg SourceConfig, baseOCI OCIOptions, idx int) (*managedSource, error) {
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, fmt.Errorf("catalog: source[%d] URL is empty", idx)
	}
	name := strings.TrimSpace(cfg.Name)
	lower := strings.ToLower(rawURL)

	switch {
	case lower == EmbeddedSourceName || lower == EmbeddedSourceRef:
		if name == "" {
			name = EmbeddedSourceName
		}
		return &managedSource{
			name: name,
			kind: SourceKindEmbedded,
			url:  EmbeddedSourceRef,
		}, nil

	case strings.HasPrefix(lower, "oci://"):
		ref, err := ParseOCIRef(rawURL)
		if err != nil {
			return nil, fmt.Errorf("catalog: source[%d] invalid OCI URL: %w", idx, err)
		}
		if name == "" {
			name = ref.String()
		}
		ociOpts := baseOCI
		if cfg.Auth != (RegistryAuth{}) {
			ociOpts.Auth = cfg.Auth
		}
		if cfg.AllowPrivateRegistries {
			ociOpts.AllowPrivateRegistries = true
		}
		if cfg.AllowLoopback {
			ociOpts.AllowLoopback = true
		}
		if cfg.AllowPlainHTTP {
			ociOpts.AllowPlainHTTP = true
		}
		return &managedSource{
			name:      name,
			kind:      SourceKindOCI,
			url:       ref.String(),
			ociClient: NewOCIClient(ociOpts),
		}, nil

	case strings.HasPrefix(lower, "dir://"):
		localDir := filepath.Clean(rawURL[len("dir://"):])
		if localDir == "" || localDir == "." && !strings.HasPrefix(rawURL[len("dir://"):], ".") {
			return nil, fmt.Errorf("catalog: source[%d] empty dir:// path", idx)
		}
		if name == "" {
			name = "dir://" + localDir
		}
		return &managedSource{
			name:     name,
			kind:     SourceKindLocal,
			url:      "dir://" + localDir,
			localDir: localDir,
		}, nil

	case !strings.Contains(rawURL, "://"):
		localDir := filepath.Clean(rawURL)
		if name == "" {
			name = "dir://" + localDir
		}
		return &managedSource{
			name:     name,
			kind:     SourceKindLocal,
			url:      "dir://" + localDir,
			localDir: localDir,
		}, nil

	default:
		return nil, fmt.Errorf("catalog: source[%d] unsupported catalog source scheme in %q (use oci://, dir://, or a local directory path)", idx, rawURL)
	}
}

// Invalidate clears the in-memory TTL cache across all sources so the next
// query or Sync reloads from disk and OCI registries.
func (m *CatalogManager) Invalidate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, src := range m.sources {
		src.fetchedAt = time.Time{}
	}
}

// Sync refreshes all configured catalog sources regardless of TTL, updates
// observability metrics, and returns any joined per-source errors while
// keeping healthy sources available.
func (m *CatalogManager) Sync(ctx context.Context) error {
	return m.refresh(ctx, true)
}

func (m *CatalogManager) ensureFresh(ctx context.Context) error {
	now := m.now()
	m.mu.RLock()
	needsRefresh := false
	for _, src := range m.sources {
		if src.snapshot == nil || src.fetchedAt.IsZero() || now.Sub(src.fetchedAt) >= m.ttl {
			needsRefresh = true
			break
		}
	}
	m.mu.RUnlock()
	if !needsRefresh {
		return nil
	}
	return m.refresh(ctx, false)
}

func (m *CatalogManager) refresh(ctx context.Context, force bool) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	now := m.now()
	type refreshTarget struct {
		idx int
		src *managedSource
	}

	m.mu.RLock()
	var targets []refreshTarget
	for i, src := range m.sources {
		if force || src.snapshot == nil || src.fetchedAt.IsZero() || now.Sub(src.fetchedAt) >= m.ttl {
			targets = append(targets, refreshTarget{idx: i, src: src})
		}
	}
	m.mu.RUnlock()

	var syncErrs []error
	for _, t := range targets {
		snap, digest, err := loadSourceSnapshot(ctx, t.src)
		syncTime := m.now()

		m.mu.Lock()
		if err != nil {
			t.src.lastError = err.Error()
			// Record failed sync attempt time so rapid callers do not hammer failing registries when stale snapshot exists.
			if t.src.snapshot != nil {
				t.src.fetchedAt = syncTime
			}
			m.mu.Unlock()
			m.metrics.IncCatalogSync(t.src.name, "error")
			syncErrs = append(syncErrs, fmt.Errorf("catalog source %s: %w", t.src.name, err))
			continue
		}
		t.src.snapshot = snap
		t.src.digest = digest
		t.src.fetchedAt = syncTime
		t.src.lastError = ""
		m.mu.Unlock()

		m.metrics.IncCatalogSync(t.src.name, "ok")
	}

	m.recordLoadedPackMetrics()
	return errors.Join(syncErrs...)
}

func loadSourceSnapshot(ctx context.Context, src *managedSource) (*Snapshot, string, error) {
	switch src.kind {
	case SourceKindEmbedded:
		snap := EmbeddedCoreCatalog()
		return snap, "", nil

	case SourceKindLocal:
		bundles, idx, err := LoadCatalogDir(src.localDir)
		if err != nil {
			return nil, "", err
		}
		for _, b := range bundles {
			b.Source = src.name
			b.SourceRef = formatPackSourceRef(src.url, b.Pack)
		}
		idx = BuildIndex(src.name, idx.Version, bundles)
		for i := range idx.Packs {
			idx.Packs[i].Source = src.name
		}
		return &Snapshot{Index: idx, Bundles: bundles}, "", nil

	case SourceKindOCI:
		snap, digest, err := src.ociClient.PullCatalogBundle(ctx, src.url)
		if err != nil {
			return nil, "", err
		}
		for _, b := range snap.Bundles {
			b.Source = src.name
		}
		for i := range snap.Index.Packs {
			snap.Index.Packs[i].Source = src.name
		}
		return snap, digest, nil

	default:
		return nil, "", fmt.Errorf("unsupported source kind %q", src.kind)
	}
}

func (m *CatalogManager) recordLoadedPackMetrics() {
	if m.metrics == nil {
		return
	}
	merged := m.mergedBundles()
	counts := map[Category]int{
		CategoryPlaybooks:  0,
		CategoryConnectors: 0,
		CategorySignatures: 0,
		CategoryValidators: 0,
	}
	for _, b := range merged {
		counts[b.Pack.Metadata.Category]++
	}
	for _, cat := range AllCategories() {
		m.metrics.SetCatalogPacksLoaded(string(cat), counts[cat])
	}
}

// mergedBundles layers configured sources on top of embedded so later sources
// can add new packs or override older versions cleanly.
func (m *CatalogManager) mergedBundles() []*PackBundle {
	m.mu.RLock()
	defer m.mu.RUnlock()

	byID := make(map[string]*PackBundle)
	for _, src := range m.sources {
		if src.snapshot == nil {
			continue
		}
		for _, b := range src.snapshot.Bundles {
			byID[b.Pack.ID()] = b
		}
	}

	out := make([]*PackBundle, 0, len(byID))
	for _, b := range byID {
		out = append(out, b.Clone())
	}
	sortBundles(out)
	return out
}

// List returns all merged catalog index entries across embedded and configured sources.
func (m *CatalogManager) List(ctx context.Context) ([]IndexEntry, error) {
	return m.Search(ctx, SearchFilter{})
}

// Search queries merged catalog packs filtered by free-text query, category,
// tag, tier, and source.
func (m *CatalogManager) Search(ctx context.Context, filter SearchFilter) ([]IndexEntry, error) {
	syncErr := m.ensureFresh(ctx)
	bundles := m.mergedBundles()
	if len(bundles) == 0 && syncErr != nil {
		return nil, syncErr
	}

	query := strings.ToLower(strings.TrimSpace(filter.Query))
	tag := strings.ToLower(strings.TrimSpace(filter.Tag))
	sourceFilter := strings.ToLower(strings.TrimSpace(filter.Source))

	var out []IndexEntry
	for _, b := range bundles {
		entry := IndexEntryFromBundle(b)
		if filter.Category != "" && entry.Category != filter.Category {
			continue
		}
		if filter.Tier != "" && entry.Tier != filter.Tier {
			continue
		}
		if sourceFilter != "" &&
			!strings.EqualFold(entry.Source, sourceFilter) &&
			!strings.Contains(strings.ToLower(entry.Source), sourceFilter) {
			continue
		}
		if tag != "" && !hasTagCaseInsensitive(entry.Tags, tag) {
			continue
		}
		if query != "" && !matchesQuery(entry, query) {
			continue
		}
		out = append(out, entry)
	}
	sortIndexEntries(out)
	return out, nil
}

// GetPack resolves a pack by "<category>/<name>" ID (or unambiguous bare name)
// across all merged sources.
func (m *CatalogManager) GetPack(ctx context.Context, packID string) (*PackBundle, error) {
	syncErr := m.ensureFresh(ctx)
	bundles := m.mergedBundles()
	if len(bundles) == 0 && syncErr != nil {
		return nil, syncErr
	}

	norm := NormalizePackID(packID)
	for _, b := range bundles {
		if b.Pack.ID() == norm {
			return b, nil
		}
	}

	var match *PackBundle
	for _, b := range bundles {
		if b.Pack.Metadata.Name == norm {
			if match != nil {
				return nil, fmt.Errorf("catalog: pack name %q is ambiguous across multiple categories; specify <category>/<name>", packID)
			}
			match = b
		}
	}
	if match != nil {
		return match, nil
	}
	return nil, fmt.Errorf("catalog: pack %q not found", packID)
}

// Sources returns a snapshot of the configured catalog sources and their sync state.
func (m *CatalogManager) Sources() []SourceStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]SourceStatus, 0, len(m.sources))
	for _, src := range m.sources {
		st := SourceStatus{
			Name:      src.name,
			Kind:      src.kind,
			URL:       src.url,
			LastSync:  src.fetchedAt,
			Digest:    src.digest,
			LastError: src.lastError,
		}
		if src.snapshot != nil {
			st.PackCount = len(src.snapshot.Bundles)
		}
		out = append(out, st)
	}
	return out
}

func hasTagCaseInsensitive(tags []string, want string) bool {
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), want) {
			return true
		}
	}
	return false
}

func matchesQuery(entry IndexEntry, query string) bool {
	if strings.Contains(strings.ToLower(entry.ID), query) ||
		strings.Contains(strings.ToLower(entry.Name), query) ||
		strings.Contains(strings.ToLower(entry.Title), query) ||
		strings.Contains(strings.ToLower(entry.Description), query) ||
		strings.Contains(strings.ToLower(string(entry.Category)), query) ||
		strings.Contains(strings.ToLower(string(entry.Tier)), query) {
		return true
	}
	for _, t := range entry.Tags {
		if strings.Contains(strings.ToLower(t), query) {
			return true
		}
	}
	return false
}
