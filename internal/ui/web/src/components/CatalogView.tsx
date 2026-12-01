import { useMemo, useRef, type KeyboardEvent } from 'react';
import {
  formatRelativeTime,
  formatTimestamp,
  type CatalogFilterState,
} from '../api';
import type {
  CatalogCategory,
  CatalogIndexEntry,
  CatalogListResponse,
  CatalogTierFilter,
} from '../types';
import {
  CatalogCategoryBadge,
  CatalogSourceKindBadge,
  CatalogTierBadge,
  StatusDot,
  catalogCategoryPluralLabel,
} from './Badges';
import { CatalogPackDrawer, type SelectedCatalogPack } from './CatalogPackDrawer';
import { IconRefresh, IconSearch, IconShield } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

const TAB_ORDER: CatalogCategory[] = ['recipes', 'inputs', 'tools', 'outputs'];

const TAB_DESCRIPTIONS: Record<CatalogCategory, string> = {
  recipes: 'End-to-end MaintenancePolicy and PolicyTemplate blueprints ready for GitOps deployment.',
  inputs: 'Reusable trigger, pre-check, and incident signature fragments for cluster signals.',
  tools: 'Reusable ToolProfile bundles combining MCP servers, read-only Kubernetes scopes, and sandboxes.',
  outputs: 'Reusable ActionProfile and NotificationProfile bundles for PRs, notifications, and bounded cluster actions.',
};

function matchesTierFilter(pack: CatalogIndexEntry, tierFilter: CatalogTierFilter): boolean {
  if (tierFilter === 'all') return true;
  if (tierFilter === 'rw') return pack.tier === 'rw';
  return pack.tier === 'readonly' || pack.tier === 'gitops-pr';
}

function matchesSourceFilter(pack: CatalogIndexEntry, sourceFilter: string): boolean {
  const needle = sourceFilter.trim().toLowerCase();
  if (!needle) return true;
  const src = (pack.source ?? '').trim().toLowerCase();
  const ref = (pack.sourceRef ?? '').trim().toLowerCase();
  return src === needle || ref === needle || src.includes(needle) || ref.includes(needle);
}

function matchesSearchQuery(pack: CatalogIndexEntry, query: string): boolean {
  const needle = query.trim().toLowerCase();
  if (!needle) return true;
  const fields = [
    pack.id,
    pack.name,
    pack.title,
    pack.description,
    pack.category,
    pack.tier,
    pack.defaultTrustMode ?? '',
    pack.source ?? '',
    ...(pack.tags ?? []),
  ];
  return fields.some((field) => field.toLowerCase().includes(needle));
}

function parseSelectedPack(
  rawPack: string | undefined,
  items: CatalogIndexEntry[],
): SelectedCatalogPack | null {
  if (!rawPack) return null;
  const trimmed = rawPack.trim();
  const slashIdx = trimmed.indexOf('/');
  if (slashIdx <= 0 || slashIdx >= trimmed.length - 1) return null;
  const cat = trimmed.slice(0, slashIdx).toLowerCase() as CatalogCategory;
  const name = trimmed.slice(slashIdx + 1);
  if (!TAB_ORDER.includes(cat) || !name) return null;
  const matched = items.find((item) => item.category === cat && item.name === name);
  return {
    category: cat,
    name,
    source: matched?.source,
  };
}

function shortDigest(digest?: string): string {
  if (!digest) return '';
  const trimmed = digest.trim();
  if (trimmed.length <= 19) return trimmed;
  return trimmed.slice(0, 19);
}

export function CatalogView({
  data,
  whoamiCatalogSources = [],
  defaultNamespace,
  filter,
  loading,
  refreshing,
  error,
  onChangeFilter,
  onRefresh,
  onCopied,
}: {
  data: CatalogListResponse | null;
  whoamiCatalogSources?: string[];
  defaultNamespace?: string;
  filter: CatalogFilterState;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  onChangeFilter: (
    next: CatalogFilterState | ((prev: CatalogFilterState) => CatalogFilterState),
  ) => void;
  onRefresh: (forceSync: boolean) => void;
  onCopied: (label: string) => void;
}) {
  const tabRefs = useRef<Record<CatalogCategory, HTMLButtonElement | null>>({
    recipes: null,
    inputs: null,
    tools: null,
    outputs: null,
  });

  const activeTab: CatalogCategory = filter.tab ?? 'recipes';
  const query = filter.q ?? '';
  const tierFilter: CatalogTierFilter = filter.tier ?? 'all';
  const sourceFilter = filter.source ?? '';

  const items = useMemo(() => data?.items ?? [], [data?.items]);
  const sources = useMemo(() => data?.sources ?? [], [data?.sources]);

  const sourceOptions = useMemo(() => {
    const map = new Map<string, string>();
    for (const src of sources) {
      if (src.name) {
        map.set(src.name, src.kind === 'embedded' ? `${src.name} (core)` : src.name);
      }
    }
    for (const item of items) {
      if (item.source && !map.has(item.source)) {
        map.set(item.source, item.source);
      }
    }
    for (const rawUrl of whoamiCatalogSources) {
      const trimmed = rawUrl.trim();
      if (trimmed && !sources.some((s) => s.url === trimmed) && !map.has(trimmed)) {
        map.set(trimmed, trimmed);
      }
    }
    return Array.from(map.entries());
  }, [sources, items, whoamiCatalogSources]);

  const filteredAcrossTabs = useMemo(() => {
    return items.filter(
      (pack) =>
        matchesTierFilter(pack, tierFilter) &&
        matchesSourceFilter(pack, sourceFilter) &&
        matchesSearchQuery(pack, query),
    );
  }, [items, tierFilter, sourceFilter, query]);

  const countsByTab = useMemo(() => {
    const counts: Record<CatalogCategory, number> = {
      recipes: 0,
      inputs: 0,
      tools: 0,
      outputs: 0,
    };
    for (const pack of filteredAcrossTabs) {
      if (pack.category in counts) {
        counts[pack.category] += 1;
      }
    }
    return counts;
  }, [filteredAcrossTabs]);

  const visiblePacks = useMemo(
    () => filteredAcrossTabs.filter((pack) => pack.category === activeTab),
    [filteredAcrossTabs, activeTab],
  );

  const selectedPack = useMemo(
    () => parseSelectedPack(filter.pack, items),
    [filter.pack, items],
  );

  const hasActiveFilters = Boolean(query.trim() || tierFilter !== 'all' || sourceFilter.trim());

  const handleTabKeyDown = (e: KeyboardEvent<HTMLButtonElement>, current: CatalogCategory) => {
    const idx = TAB_ORDER.indexOf(current);
    let nextIdx = -1;
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % TAB_ORDER.length;
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + TAB_ORDER.length) % TAB_ORDER.length;
    else if (e.key === 'Home') nextIdx = 0;
    else if (e.key === 'End') nextIdx = TAB_ORDER.length - 1;
    if (nextIdx >= 0) {
      e.preventDefault();
      const next = TAB_ORDER[nextIdx];
      onChangeFilter((prev) => ({ ...prev, tab: next }));
      tabRefs.current[next]?.focus();
    }
  };

  const openPackDrawer = (pack: SelectedCatalogPack) => {
    onChangeFilter((prev) => ({
      ...prev,
      tab: pack.category,
      pack: `${pack.category}/${pack.name}`,
    }));
  };

  const closePackDrawer = () => {
    onChangeFilter((prev) => {
      if (!prev.pack) return prev;
      const next = { ...prev };
      delete next.pack;
      return next;
    });
  };

  const otherTabMatches = TAB_ORDER.filter(
    (cat) => cat !== activeTab && countsByTab[cat] > 0,
  );

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Catalog</h1>
            <span className="meta mono tabular-nums">{filteredAcrossTabs.length}</span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">
            Browse composable Recipes, Inputs, Tools, and Outputs and render provenance-pinned GitOps YAML.
          </p>
        </div>
        <div className="row">
          <button
            type="button"
            className="btn quiet sm"
            onClick={() => onRefresh(true)}
            disabled={refreshing}
          >
            <IconRefresh size={13} className="icon-sm" />
            <span>{refreshing ? 'Syncing' : 'Refresh'}</span>
          </button>
        </div>
      </header>

      {/* Source status strip */}
      {(sources.length > 0 || whoamiCatalogSources.length > 0) && (
        <section className="catalog-sources-strip" aria-label="Configured catalog sources">
          {sources.length > 0
            ? sources.map((src) => {
                const hasErr = Boolean(src.lastError && src.lastError.trim());
                return (
                  <div
                    key={`${src.kind}-${src.name}-${src.url}`}
                    className={`catalog-source-pill ${hasErr ? 'catalog-source-error' : ''}`}
                  >
                    <div className="row row-tight min-w-0">
                      <StatusDot tone={hasErr ? 'block' : 'pass'} />
                      <span className="label-xs-strong truncate">{src.name}</span>
                      <CatalogSourceKindBadge kind={src.kind} />
                      <span className="meta mono tabular-nums">
                        {src.packCount} {src.packCount === 1 ? 'pack' : 'packs'}
                      </span>
                    </div>
                    <div className="meta meta-pairs mono catalog-source-meta">
                      <span className="truncate" title={src.url}>
                        {src.url}
                      </span>
                      {src.digest && <span title={src.digest}>{shortDigest(src.digest)}</span>}
                      {src.lastSync && (
                        <time
                          dateTime={src.lastSync}
                          title={`Last synced ${formatTimestamp(src.lastSync)}`}
                          className="tabular-nums"
                        >
                          synced {formatRelativeTime(src.lastSync)}
                        </time>
                      )}
                    </div>
                    {hasErr && (
                      <div className="catalog-source-err-msg" role="status">
                        {src.lastError}
                      </div>
                    )}
                  </div>
                );
              })
            : whoamiCatalogSources.map((srcUrl) => (
                <div key={srcUrl} className="catalog-source-pill">
                  <div className="row row-tight min-w-0">
                    <StatusDot tone="neutral" />
                    <span className="mono meta truncate" title={srcUrl}>
                      {srcUrl}
                    </span>
                  </div>
                </div>
              ))}
        </section>
      )}

      {data?.syncWarning && (
        <div className="callout callout-warn" role="status" aria-live="polite">
          <div className="stack-xs">
            <span className="label-xs-strong">Partial catalog sync warning</span>
            <span className="body-sm">{data.syncWarning}</span>
            <span className="meta">
              Embedded core packs and previously cached sources remain available below.
            </span>
          </div>
        </div>
      )}

      {error && (
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <span className="body-sm">{error}</span>
            <button
              type="button"
              className="btn quiet sm"
              onClick={() => onRefresh(false)}
            >
              Retry
            </button>
          </div>
        </div>
      )}

      {/* 4-tab bar */}
      <div className="spread catalog-tabs-row">
        <div
          className="segmented segmented-scroll"
          role="tablist"
          aria-label="Catalog pack categories"
        >
          {TAB_ORDER.map((cat) => {
            const isSelected = activeTab === cat;
            return (
              <button
                key={cat}
                ref={(el) => {
                  tabRefs.current[cat] = el;
                }}
                id={`tab-catalog-${cat}`}
                type="button"
                role="tab"
                aria-selected={isSelected}
                aria-controls={`panel-catalog-${cat}`}
                tabIndex={isSelected ? 0 : -1}
                className="seg-btn"
                onClick={() => onChangeFilter((prev) => ({ ...prev, tab: cat }))}
                onKeyDown={(e) => handleTabKeyDown(e, cat)}
              >
                <span>{catalogCategoryPluralLabel(cat)}</span>{' '}
                <span className="catalog-tab-count mono tabular-nums">({countsByTab[cat]})</span>
              </button>
            );
          })}
        </div>
        <span className="meta catalog-tab-hint">{TAB_DESCRIPTIONS[activeTab]}</span>
      </div>

      {/* Filter bar */}
      <div className="filter-bar" role="search" aria-label="Filter catalog packs">
        <div className="filter-field filter-field-grow">
          <label className="filter-label" htmlFor="catalog-search">
            Search
          </label>
          <div className="catalog-search-wrap">
            <IconSearch size={14} className="catalog-search-icon" />
            <input
              id="catalog-search"
              type="search"
              value={query}
              placeholder="Search title, name, tags, or description"
              onChange={(e) => {
                const val = e.target.value;
                onChangeFilter((prev) => ({ ...prev, q: val }));
              }}
            />
          </div>
        </div>

        <div className="filter-field">
          <label className="filter-label" htmlFor="catalog-tier">
            Tier
          </label>
          <select
            id="catalog-tier"
            value={tierFilter}
            onChange={(e) => {
              const val = e.target.value as CatalogTierFilter;
              onChangeFilter((prev) => ({ ...prev, tier: val }));
            }}
          >
            <option value="all">All tiers</option>
            <option value="ro">RO (read-only and GitOps PR)</option>
            <option value="rw">RW (live cluster actions)</option>
          </select>
        </div>

        <div className="filter-field">
          <label className="filter-label" htmlFor="catalog-source">
            Source
          </label>
          <select
            id="catalog-source"
            value={sourceFilter}
            onChange={(e) => {
              const val = e.target.value;
              onChangeFilter((prev) => ({ ...prev, source: val }));
            }}
          >
            <option value="">All sources</option>
            {sourceOptions.map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
        </div>

        {hasActiveFilters && (
          <button
            type="button"
            className="btn quiet sm"
            onClick={() =>
              onChangeFilter((prev) => ({
                tab: prev.tab ?? activeTab,
                pack: prev.pack,
              }))
            }
          >
            Clear filters
          </button>
        )}
      </div>

      {/* Active tab panel */}
      <section
        id={`panel-catalog-${activeTab}`}
        role="tabpanel"
        aria-labelledby={`tab-catalog-${activeTab}`}
        className="stack-md"
      >
        {loading && !data ? (
          <PoliciesSkeleton />
        ) : visiblePacks.length === 0 ? (
          <div className="panel">
            <div className="panel-body stack-sm">
              <h3>No matching {catalogCategoryPluralLabel(activeTab).toLowerCase()}</h3>
              <p className="meta">
                {hasActiveFilters
                  ? 'No packs in this tab match the active search, tier, or source filters.'
                  : `No ${catalogCategoryPluralLabel(activeTab).toLowerCase()} packs are available from the configured catalog sources.`}
              </p>
              <div className="row row-tight">
                {hasActiveFilters && (
                  <button
                    type="button"
                    className="btn quiet sm"
                    onClick={() => onChangeFilter({ tab: activeTab })}
                  >
                    Reset filters
                  </button>
                )}
                {otherTabMatches.map((cat) => (
                  <button
                    key={cat}
                    type="button"
                    className="btn quiet sm"
                    onClick={() => onChangeFilter((prev) => ({ ...prev, tab: cat }))}
                  >
                    View {catalogCategoryPluralLabel(cat)} ({countsByTab[cat]})
                  </button>
                ))}
              </div>
            </div>
          </div>
        ) : (
          <div className="catalog-grid">
            {visiblePacks.map((pack) => {
              const isRW = pack.tier === 'rw';
              const effectiveTrust = pack.defaultTrustMode || (isRW ? 'HITL' : 'Observe');
              const secretsCount = pack.requiredSecrets?.length ?? 0;
              const writeRbacCount = pack.requiredRBAC?.write?.length ?? 0;
              return (
                <article
                  key={`${pack.source || 'core'}:${pack.id}`}
                  className={`catalog-card ${isRW ? 'catalog-card-rw' : ''}`}
                >
                  <div className="catalog-card-head">
                    <div className="stack-xs min-w-0">
                      <h2 className="catalog-card-title">
                        <button
                          type="button"
                          className="catalog-card-trigger"
                          onClick={() =>
                            openPackDrawer({
                              category: pack.category,
                              name: pack.name,
                              source: pack.source,
                            })
                          }
                        >
                          {pack.title}
                        </button>
                      </h2>
                      <div className="meta meta-pairs mono">
                        <span>{pack.id}</span>
                        <span>v{pack.version}</span>
                        {pack.source && <span>{pack.source}</span>}
                      </div>
                    </div>
                  </div>

                  <div className="row row-snug">
                    <CatalogCategoryBadge category={pack.category} />
                    <CatalogTierBadge tier={pack.tier} defaultTrustMode={pack.defaultTrustMode} />
                  </div>

                  {isRW && (
                    <div className="catalog-rw-note">
                      <IconShield size={12} className="icon-xs" />
                      <span>
                        Live mutations default to {effectiveTrust} and require review before cluster writes
                      </span>
                    </div>
                  )}

                  <p className="body-sm catalog-card-desc">{pack.description}</p>

                  <div className="catalog-card-foot">
                    <div className="row row-tight min-w-0">
                      {(pack.tags ?? []).slice(0, 5).map((tag) => (
                        <span key={tag} className="subtle-tag mono">
                          #{tag}
                        </span>
                      ))}
                      {secretsCount > 0 && (
                        <span className="subtle-tag mono catalog-secret-tag">
                          {secretsCount} {secretsCount === 1 ? 'secret' : 'secrets'}
                        </span>
                      )}
                      {writeRbacCount > 0 && (
                        <span className="subtle-tag mono catalog-verb-write">
                          Write RBAC
                        </span>
                      )}
                    </div>
                    <span className="catalog-card-cta" aria-hidden="true">
                      Inspect &amp; render
                    </span>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </section>

      <CatalogPackDrawer
        selected={selectedPack}
        defaultNamespace={defaultNamespace}
        onClose={closePackDrawer}
        onSelectPack={openPackDrawer}
        onCopied={onCopied}
      />
    </div>
  );
}
