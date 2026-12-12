import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent, type MouseEvent, type ReactNode } from 'react';
import { api, describeAPIError } from '../api';
import {
  CATALOG_ECOSYSTEMS,
  CATALOG_SORTS,
  categoryLabel,
  countCatalogEcosystems,
  filterCatalogPacks,
  normalizeCatalogSort,
  normalizeEcosystem,
  primaryEcosystemLabel,
  sortCatalogPacks,
} from '../catalogModel';
import { Badge, Ready, TrustLabel } from '../components/Badge';
import type { SelectedResource } from '../components/DetailSheet';
import { ErrorState } from '../components/ErrorState';
import { GuidedEmpty } from '../components/GuidedEmpty';
import { absTime, ago, host, safeHttpUrl, safeUrlPath, usd } from '../format';
import type { RouteState, ViewKey } from '../urlState';
import { invalidateUpgradesCache, preloadUpgrades } from './Upgrades';
import type {
  AuditEvent,
  Automation,
  CatalogEntry,
  Connector,
  MemoryEntry,
  Repository,
  Scorecard,
  TrustPolicy,
} from '../types';

interface Column<T> {
  head: string;
  num?: boolean;
  priority?: boolean;
  hideWhenInspector?: boolean;
  primary?: boolean;
  cell: (row: T) => ReactNode;
}

type Load<T> = { state: 'loading' } | { state: 'error'; error: string } | { state: 'ok'; data: T };

const items = <T,>(p: Promise<{ items: T[] }>) => p.then((r) => r.items ?? []);

const loaders = {
  automations: (signal?: AbortSignal) => items<Automation>(api.automations(signal)),
  scorecard: (signal?: AbortSignal) => api.scorecard(7, signal),
  memory: (signal?: AbortSignal) => api.memory({}, signal),
  audit: (signal?: AbortSignal) => items<AuditEvent>(api.audit({ limit: 200 }, signal)),
  catalog: (signal?: AbortSignal) => items<CatalogEntry>(api.catalog(signal)),
  connectors: (signal?: AbortSignal) => items<Connector>(api.connectors(signal)),
  repositories: (signal?: AbortSignal) => items<Repository>(api.repositories(signal)),
  trustpolicies: (signal?: AbortSignal) => items<TrustPolicy>(api.trustPolicies(signal)),
  targetclusters: (signal?: AbortSignal) => api.clusters(signal),
  fleet: (signal?: AbortSignal) => api.fleetClusters(signal),
};
type LoaderKey = keyof typeof loaders;
type Loaded<K extends LoaderKey> = Awaited<ReturnType<(typeof loaders)[K]>>;

const cache = new Map<LoaderKey, Load<unknown>>();

function settle<K extends LoaderKey>(key: K, signal?: AbortSignal): Promise<Load<Loaded<K>>> {
  return (loaders[key](signal) as Promise<Loaded<K>>).then(
    (data) => ({ state: 'ok', data }) as const,
    (e: unknown) => ({ state: 'error', error: describeAPIError(e).message }) as const,
  );
}

/** Loads a view's data into the cache. Used before the first render. */
export async function preload(key: string): Promise<void> {
  if (key === 'upgrades') {
    await preloadUpgrades();
    return;
  }
  if (!(key in loaders)) return;
  const k = key as LoaderKey;
  cache.set(k, await settle(k));
}

export function invalidateCache(key: LoaderKey | 'upgrades') {
  if (key === 'upgrades') {
    invalidateUpgradesCache();
    return;
  }
  cache.delete(key);
}

function useLoad<K extends LoaderKey>(key: K, rev = 0): Load<Loaded<K>> & { reload: () => void } {
  const [s, set] = useState<Load<Loaded<K>>>(
    () => (cache.get(key) as Load<Loaded<K>> | undefined) ?? { state: 'loading' },
  );
  const mountedRef = useRef(true);
  const seqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      abortRef.current?.abort();
    };
  }, []);

  const runFetch = useCallback(
    (showSkeleton: boolean) => {
      abortRef.current?.abort();
      const ac = new AbortController();
      abortRef.current = ac;
      const seq = ++seqRef.current;
      if (showSkeleton) set({ state: 'loading' });
      void settle(key, ac.signal).then((next) => {
        if (ac.signal.aborted) return;
        cache.set(key, next);
        if (mountedRef.current && seqRef.current === seq) set(next);
      });
    },
    [key],
  );

  const reload = useCallback(() => {
    runFetch(true);
  }, [runFetch]);

  useEffect(() => {
    runFetch(!cache.has(key));
  }, [key, rev, runFetch]);

  return { ...s, reload };
}

function SkeletonRows() {
  return (
    <div className="skel-table" aria-busy="true" aria-label="Loading rows">
      {[0, 1, 2, 3, 4, 5].map((i) => (
        <div key={i} className="skel-row">
          <div className="skel-bar" style={{ width: '22%' }} />
          <div className="skel-bar" style={{ width: '34%' }} />
          <div className="skel-bar" style={{ width: '16%' }} />
          <div className="skel-bar" style={{ width: '14%' }} />
        </div>
      ))}
    </div>
  );
}

function ViewHeader(props: {
  purpose: string;
  count?: number;
  filteredCount?: number;
  isRefreshing?: boolean;
  query?: string;
  onQueryChange?: (q: string) => void;
  placeholder?: string;
  right?: ReactNode;
}) {
  const countLabel =
    props.count !== undefined
      ? props.filteredCount !== undefined && props.filteredCount !== props.count
        ? `${props.filteredCount} of ${props.count}`
        : String(props.count)
      : null;
  return (
    <div className="view-header" aria-busy={props.isRefreshing ? 'true' : undefined}>
      <div className="view-header-l">
        <p className="view-purpose">{props.purpose}</p>
        {countLabel !== null ? <span className="count-pill mono">{countLabel}</span> : null}
      </div>
      <div className="view-header-r">
        {props.onQueryChange ? (
          <input
            type="search"
            className="filter-input"
            value={props.query ?? ''}
            onChange={(e) => props.onQueryChange!(e.target.value)}
            placeholder={props.placeholder ?? 'Filter rows'}
            aria-label={props.placeholder ?? 'Filter rows'}
          />
        ) : null}
        {props.right}
      </div>
      {props.isRefreshing ? <div className="view-refresh-bar" role="progressbar" aria-label="Updating results" /> : null}
    </div>
  );
}

function EmptyFilter(props: { resourceLabel: string; query: string; onClear: () => void }) {
  return (
    <div className="empty">
      <strong>No {props.resourceLabel} match</strong>
      {props.query.trim() ? (
        <span>
          No rows matched <span className="mono">{props.query.trim()}</span>.
        </span>
      ) : null}
      <button type="button" className="btn mt-2" onClick={props.onClear}>
        Clear filter
      </button>
    </div>
  );
}

function isInteractiveTarget(target: EventTarget | null): boolean {
  return target instanceof Element && Boolean(target.closest('button, a, label, input, select, textarea'));
}

function Table<T>(props: {
  rows: T[];
  cols: Column<T>[];
  rowKey: (r: T) => string;
  label: string;
  className?: string;
  selectedKey?: string | null;
  onSelect?: (r: T, key: string) => void;
  checkedKeys?: Set<string>;
  onToggleCheck?: (key: string) => void;
  onToggleAll?: () => void;
}) {
  const btnRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const primaryColIdx = useMemo(() => {
    const explicit = props.cols.findIndex((c) => c.primary);
    return explicit >= 0 ? explicit : 0;
  }, [props.cols]);
  const hasMultiSelect = Boolean(props.checkedKeys && props.onToggleCheck);
  const allChecked = hasMultiSelect && props.rows.length > 0 && props.rows.every((r) => props.checkedKeys!.has(props.rowKey(r)));

  const onPrimaryKeyDown = (e: KeyboardEvent<HTMLButtonElement>, idx: number) => {
    if (e.key === 'ArrowDown' || e.key === 'j') {
      const next = btnRefs.current[Math.min(idx + 1, props.rows.length - 1)];
      if (next && idx + 1 < props.rows.length) {
        e.preventDefault();
        next.focus();
      }
    } else if (e.key === 'ArrowUp' || e.key === 'k') {
      const prev = btnRefs.current[Math.max(idx - 1, 0)];
      if (prev && idx > 0) {
        e.preventDefault();
        prev.focus();
      }
    }
  };

  const onRowClick = (e: MouseEvent<HTMLTableRowElement>, r: T, key: string) => {
    if (!props.onSelect || isInteractiveTarget(e.target)) return;
    props.onSelect(r, key);
  };

  return (
    <div className="table-wrap">
      <table className={`tbl${props.onSelect ? ' rows' : ''}${props.className ? ` ${props.className}` : ''}`} aria-label={props.label}>
        <thead>
          <tr>
            {hasMultiSelect ? (
              <th scope="col" className="col-check">
                <label>
                  <input
                    type="checkbox"
                    checked={allChecked}
                    onChange={() => props.onToggleAll?.()}
                    aria-label={`Select all ${props.label.toLowerCase()}`}
                  />
                </label>
              </th>
            ) : null}
            {props.cols.map((c) => (
              <th
                key={c.head}
                className={`${c.num ? 'num ' : ''}${c.priority ? '' : 'col-sec '}${c.hideWhenInspector ? 'col-opt' : ''}`.trim() || undefined}
                scope="col"
              >
                {c.head}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {props.rows.map((r, rowIdx) => {
            const key = props.rowKey(r);
            const selected = props.selectedKey === key;
            return (
              <tr
                key={key}
                data-selected={props.onSelect && selected ? 'true' : undefined}
                onClick={props.onSelect ? (e) => onRowClick(e, r, key) : undefined}
              >
                {hasMultiSelect ? (
                  <td className="col-check">
                    <label>
                      <input
                        type="checkbox"
                        checked={props.checkedKeys!.has(key)}
                        onChange={() => props.onToggleCheck?.(key)}
                        aria-label={`Select row ${key}`}
                      />
                    </label>
                  </td>
                ) : null}
                {props.cols.map((c, colIdx) => {
                  const content = c.cell(r);
                  const cls = `${c.num ? 'num ' : ''}${c.priority ? '' : 'col-sec '}${c.hideWhenInspector ? 'col-opt' : ''}`.trim() || undefined;
                  return (
                    <td key={c.head} className={cls}>
                      {props.onSelect && colIdx === primaryColIdx ? (
                        <button
                          ref={(el) => {
                            btnRefs.current[rowIdx] = el;
                          }}
                          type="button"
                          className="row-select-btn"
                          aria-pressed={selected}
                          onClick={() => props.onSelect?.(r, key)}
                          onKeyDown={(e) => onPrimaryKeyDown(e, rowIdx)}
                        >
                          {content}
                        </button>
                      ) : (
                        content
                      )}
                    </td>
                  );
                })}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

function Body<T>(props: {
  load: Load<T[]> & { reload: () => void };
  empty: ReactNode;
  children: (rows: T[]) => ReactNode;
}) {
  if (props.load.state === 'loading') return <SkeletonRows />;
  if (props.load.state === 'error') return <ErrorState message={props.load.error} onRetry={props.load.reload} />;
  if (props.load.data.length === 0) return <div className="empty">{props.empty}</div>;
  return <>{props.children(props.load.data)}</>;
}

const nsName = (r: { namespace: string; name: string }) => `${r.namespace}/${r.name}`;

export interface ResourceViewProps {
  route: RouteState;
  onUpdateRoute: (patch: Partial<RouteState>, mode?: 'push' | 'replace') => void;
  onNavigateView?: (view: ViewKey, patch?: Partial<RouteState>) => void;
  selectedRowKey: string | null;
  onSelectRow: (key: string, resource: SelectedResource) => void;
  onSyncSelected: (resource: SelectedResource | null) => void;
  onOpenRun: (runId: string) => void;
  onBulkDeleteMemory?: (ids: string[]) => Promise<void>;
  readOnly?: boolean;
  now: number;
  rev?: number;
}

function useSyncSelectedRow<T>(
  rows: T[] | null,
  selectedKey: string | null,
  rowKey: (r: T) => string,
  build: (r: T) => SelectedResource,
  onSync: (res: SelectedResource | null) => void,
) {
  useEffect(() => {
    if (!selectedKey || !rows) {
      onSync(null);
      return;
    }
    const found = rows.find((r) => rowKey(r) === selectedKey);
    onSync(found ? build(found) : null);
  }, [rows, selectedKey]);
}

export function AutomationsView(p: ResourceViewProps) {
  const load = useLoad('automations', p.rev);
  const q = p.route.q;
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, nsName, (item) => ({ kind: 'automations', item }), p.onSyncSelected);

  return (
    <>
      <ViewHeader
        purpose="Event-driven Playbooks bound to repositories and trust ceilings."
        count={data?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter automations"
      />
      <Body
        load={load}
        empty={
          <GuidedEmpty
            title="No Automations yet"
            description="Automations bind a Playbook to a Repository and TrustPolicy so Faber can validate changes and open pull requests."
            primaryAction={
              p.onNavigateView
                ? {
                    label: 'Browse Catalog playbooks',
                    onClick: () => p.onNavigateView?.('catalog', { cat: 'playbooks' }),
                  }
                : undefined
            }
            docsHref="https://faberops.dev/docs/getting-started/"
            docsLabel="Getting started"
            command="faberctl catalog install playbooks/oomkill-rightsizer -n faber"
            commandLabel="catalog install command"
          />
        }
      >
        {(rows) => {
          const needle = q.trim().toLowerCase();
          const filtered = needle
            ? rows.filter((r) => `${r.name} ${r.namespace} ${r.spec.playbookRef?.name ?? ''} ${r.effectiveModel ?? ''}`.toLowerCase().includes(needle))
            : rows;
          if (filtered.length === 0) {
            return (
              <div className="empty">
                <strong>No automations match</strong>
                <button type="button" className="btn mt-2" onClick={() => setQ('')}>Clear filter</button>
              </div>
            );
          }
          return (
            <Table
              label="Automations"
              rows={filtered}
              rowKey={nsName}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'automations', item })}
              cols={[
                { head: 'Automation', priority: true, cell: (r) => <span className="mono">{r.name}</span> },
                { head: 'Namespace', cell: (r) => <span className="ink2">{r.namespace}</span> },
                { head: 'Playbook', cell: (r) => <span className="ink2">{r.spec.playbookRef?.name ?? 'inline'}</span> },
                {
                  head: 'Trust',
                  cell: (r) => <TrustLabel level={r.status.trustDecision ?? r.spec.trust ?? 'Observe'} />,
                },
                { head: 'Model', cell: (r) => <span className="ink2">{r.effectiveModel ?? 'Default'}</span> },
                {
                  head: 'State',
                  priority: true,
                  cell: (r) => (r.spec.suspended ? <Badge tone="dim">Suspended</Badge> : <Ready ready={r.status.ready} />),
                },
                {
                  head: 'Last run',
                  cell: (r) =>
                    r.status.lastRunName ? (
                      <button
                        type="button"
                        className="link mono"
                        onClick={(e) => {
                          e.stopPropagation();
                          p.onOpenRun(r.status.lastRunName!);
                        }}
                      >
                        {r.status.lastRunName}
                      </button>
                    ) : (
                      <span className="muted">None</span>
                    ),
                },
              ]}
            />
          );
        }}
      </Body>
    </>
  );
}

function downloadBlob(filename: string, content: string, mime: string) {
  const blob = new Blob([content], { type: mime });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

function safePercent(ratio?: number): string {
  if (ratio === undefined || ratio === null || !Number.isFinite(ratio)) return 'No data';
  return `${(ratio * 100).toFixed(1)}%`;
}

function safeSeconds(sec?: number): string {
  if (sec === undefined || sec === null || !Number.isFinite(sec) || sec <= 0) return 'No data';
  return `${sec.toFixed(1)}s`;
}

function safeInt(v?: number): number {
  return v !== undefined && v !== null && Number.isFinite(v) ? v : 0;
}

export function ScorecardView(p: {
  route: RouteState;
  onUpdateRoute: (patch: Partial<RouteState>, mode?: 'push' | 'replace') => void;
}) {
  const initial = useLoad('scorecard');
  const days = p.route.days;
  const [customLoad, setCustomLoad] = useState<Load<Scorecard> | null>(null);
  const [exportErr, setExportErr] = useState<string | null>(null);
  const [exportBusy, setExportBusy] = useState(false);
  const reqAbortRef = useRef<AbortController | null>(null);
  const reqSeqRef = useRef(0);

  useEffect(() => () => reqAbortRef.current?.abort(), []);

  const fetchCustomWindow = useCallback((nextDays: number) => {
    reqAbortRef.current?.abort();
    reqAbortRef.current = null;
    const seq = ++reqSeqRef.current;
    setExportErr(null);
    const ac = new AbortController();
    reqAbortRef.current = ac;
    setCustomLoad({ state: 'loading' });
    void api.scorecard(nextDays, ac.signal).then(
      (data) => {
        if (ac.signal.aborted || reqSeqRef.current !== seq) return;
        setCustomLoad({ state: 'ok', data });
      },
      (e: unknown) => {
        if (ac.signal.aborted || reqSeqRef.current !== seq) return;
        setCustomLoad({ state: 'error', error: describeAPIError(e).message });
      },
    );
  }, []);

  useEffect(() => {
    if (days === 7) {
      reqAbortRef.current?.abort();
      setCustomLoad(null);
      return;
    }
    fetchCustomWindow(days);
  }, [days, fetchCustomWindow]);

  const s = days === 7 ? initial : (customLoad ?? initial);

  function selectWindow(nextDays: 7 | 30, forceReload = false) {
    setExportErr(null);
    if (nextDays !== days) {
      p.onUpdateRoute({ days: nextDays }, 'replace');
      return;
    }
    if (nextDays === 7) {
      if (forceReload || initial.state === 'error') initial.reload();
    } else {
      fetchCustomWindow(nextDays);
    }
  }

  async function handleExportMarkdown() {
    if (exportBusy) return;
    setExportBusy(true);
    setExportErr(null);
    try {
      const md = await api.scorecardMarkdown(days);
      downloadBlob(`faber-scorecard-${days}d.md`, md, 'text/markdown;charset=utf-8');
    } catch (e: unknown) {
      setExportErr(describeAPIError(e).message);
    } finally {
      setExportBusy(false);
    }
  }

  function handleExportJSON(card: Scorecard) {
    setExportErr(null);
    downloadBlob(`faber-scorecard-${days}d.json`, JSON.stringify(card, null, 2) + '\n', 'application/json;charset=utf-8');
  }

  if (s.state === 'loading') return <SkeletonRows />;
  if (s.state === 'error') return <ErrorState message={s.error} onRetry={() => selectWindow(days, true)} />;

  const card = s.data;
  const verifiedRuns = safeInt(card.verifiedRuns);
  const verifiedOutcomes = safeInt(card.verifiedOutcomes);
  const precisionVal = verifiedRuns > 0 ? safePercent(card.verifiedPrecision) : 'No data';
  const precisionSub = verifiedRuns > 0 ? `${verifiedOutcomes} of ${verifiedRuns} verified outcomes` : 'No verified runs yet';

  const hasBriefTiming = card.medianTimeToBriefSeconds > 0 || card.timeSavedVsHumanSeconds > 0;
  const ttbVal = hasBriefTiming ? safeSeconds(card.medianTimeToBriefSeconds) : 'No data';
  const humanBaseline = Number.isFinite(card.humanAckBaselineSeconds) && card.humanAckBaselineSeconds > 0 ? card.humanAckBaselineSeconds : 900;
  const ttbSub = hasBriefTiming
    ? `vs ${Math.round(humanBaseline / 60)}m reference human ack baseline`
    : 'No completed brief timing';

  const skipVal = safeInt(card.totalRuns) > 0 ? safePercent(card.preCheckSkipRate) : 'No data';
  const skipSub = `${safeInt(card.preCheckSkippedTriggers)} of ${safeInt(card.totalRuns)} skipped at $0`;

  const spend = Number.isFinite(card.modelSpendUsd) && card.modelSpendUsd > 0 ? card.modelSpendUsd : card.totalCostUsd;
  const saasRate = Number.isFinite(card.saasBenchmarkPerRunUsd) && card.saasBenchmarkPerRunUsd > 0 ? card.saasBenchmarkPerRunUsd : 4;
  const savingsVal = Number.isFinite(card.estimatedSavingsUsd) ? usd(card.estimatedSavingsUsd) : 'No data';
  const costPerRun =
    Number.isFinite(card.costPerRunUsd) && card.costPerRunUsd > 0
      ? usd(card.costPerRunUsd)
      : safeInt(card.totalRuns) > 0 && Number.isFinite(spend)
        ? usd(spend / safeInt(card.totalRuns))
        : 'No data';

  const byPolicy = card.byPolicy ?? [];
  const shadowN = safeInt(card.shadowRuns);
  const proposedN = safeInt(card.proposedActions);
  const headline = `${shadowN} shadow ${shadowN === 1 ? 'run' : 'runs'} proposed ${proposedN} ${proposedN === 1 ? 'action' : 'actions'} in ${days} days for ${usd(spend)}`;

  return (
    <>
      <div className="view-toolbar" aria-label="Scorecard controls">
        <div className="seg" role="group" aria-label="Scorecard window">
          {([7, 30] as const).map((w) => (
            <button key={w} type="button" aria-pressed={days === w} onClick={() => selectWindow(w)}>
              {w} days
            </button>
          ))}
        </div>
        <div className="view-toolbar-actions">
          {exportErr ? <span className="ink2" role="alert">{exportErr}</span> : null}
          <button type="button" className="btn" disabled={exportBusy} onClick={() => void handleExportMarkdown()}>
            {exportBusy ? 'Exporting' : 'Export Markdown'}
          </button>
          <button type="button" className="btn" onClick={() => handleExportJSON(card)}>
            Export JSON
          </button>
        </div>
      </div>

      <div className="scorecard-headline">
        <p>{headline}</p>
      </div>

      <div className="metrics" aria-label="Scorecard outcome metrics">
        <div className="metric">
          <div className="l">Verified precision</div>
          <div className="v mono">{precisionVal}</div>
          <div className="s">{precisionSub}</div>
        </div>
        <div className="metric">
          <div className="l">Median time to brief</div>
          <div className="v mono">{ttbVal}</div>
          <div className="s">{ttbSub}</div>
        </div>
        <div className="metric">
          <div className="l">Pre-check skip rate</div>
          <div className="v mono">{skipVal}</div>
          <div className="s">{skipSub}</div>
        </div>
        <div className="metric">
          <div className="l">Estimated savings vs SaaS</div>
          <div className="v mono">{savingsVal}</div>
          <div className="s">vs {usd(saasRate)} per completed brief</div>
        </div>
      </div>

      <div className="strip-label">Volume and spend</div>
      <div className="metrics metrics-compact" aria-label="Scorecard volume and spend">
        <div className="metric">
          <div className="l">Total runs</div>
          <div className="v mono">{safeInt(card.totalRuns)}</div>
          <div className="s">Last {days} days</div>
        </div>
        <div className="metric">
          <div className="l">Shadow runs</div>
          <div className="v mono">{safeInt(card.shadowRuns)}</div>
          <div className="s">{byPolicy.length} automations in shadow</div>
        </div>
        <div className="metric">
          <div className="l">Proposed actions</div>
          <div className="v mono">{safeInt(card.proposedActions)}</div>
          <div className="s">Observe trust, not executed</div>
        </div>
        <div className="metric">
          <div className="l">Model spend</div>
          <div className="v mono">{usd(spend)}</div>
          <div className="s">{costPerRun} per run</div>
        </div>
      </div>

      {byPolicy.length === 0 ? (
        <div className="empty">
          <strong>No shadow runs in this window</strong>
          Set an Automation to Observe trust to see what it would have done before raising its ceiling.
        </div>
      ) : (
        <Table
          label="Scorecard by Automation"
          rows={byPolicy}
          rowKey={(r) => `${r.namespace}/${r.policyName}`}
          cols={[
            {
              head: 'Automation',
              priority: true,
              cell: (r) => (
                <button
                  type="button"
                  className="link mono"
                  aria-label={`Open runs of ${r.policyName}`}
                  onClick={() =>
                    p.onUpdateRoute({
                      view: 'runs',
                      run: null,
                      policy: r.policyName,
                      phase: 'all',
                      q: '',
                      window: days === 30 ? '30d' : '7d',
                    })
                  }
                >
                  {r.policyName}
                </button>
              ),
            },
            { head: 'Namespace', cell: (r) => <span className="ink2">{r.namespace}</span> },
            { head: 'Shadow runs', num: true, priority: true, cell: (r) => <span className="mono">{r.runs}</span> },
            { head: 'Proposed actions', num: true, cell: (r) => <span className="mono">{r.proposedActions}</span> },
            { head: 'Cost', num: true, cell: (r) => <span className="mono">{usd(r.costUsd)}</span> },
          ]}
        />
      )}
    </>
  );
}

const KNOWN_CATEGORY_LABELS: Record<string, string> = {
  playbooks: 'Playbooks',
  connectors: 'Connectors',
  signatures: 'Signatures',
  validators: 'Validators',
};

function catalogDetailSummary(r: CatalogEntry): string {
  switch (r.category) {
    case 'playbooks': {
      const ceiling = r.safety?.ceiling ?? r.defaultTrustMode ?? 'Observe';
      const defTrust = r.safety?.defaultTrust ?? r.defaultTrustMode ?? 'Observe';
      return `${defTrust} default, ${ceiling} ceiling`;
    }
    case 'connectors':
      return r.connectorType
        ? `${r.connectorType}${r.priority ? ` (${r.priority})` : ''}`
        : (r.capabilities ?? []).join(', ') || 'connector';
    case 'signatures':
      return (r.signatureSources ?? []).join(', ') || 'signature';
    case 'validators':
      return r.validatorVariant ? `variant ${r.validatorVariant}` : 'validator';
    default:
      return r.defaultTrustMode ?? 'Observe';
  }
}

export function CatalogView(p: ResourceViewProps) {
  const load = useLoad('catalog', p.rev);
  const category = p.route.cat || 'all';
  const ecosystem = normalizeEcosystem(p.route.eco);
  const sort = normalizeCatalogSort(p.route.sort);
  const q = p.route.q;
  const setCategory = (cat: string) => p.onUpdateRoute({ cat }, 'replace');
  const setEcosystem = (eco: string) => p.onUpdateRoute({ eco }, 'replace');
  const setSort = (next: string) => p.onUpdateRoute({ sort: next }, 'replace');
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, (r) => r.id, (item) => ({ kind: 'catalog', item }), p.onSyncSelected);

  return (
    <>
      <ViewHeader
        purpose="Signed Playbooks, Connectors, Signatures and Validators ready to install."
        count={data?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Search packs (/)"
      />
      <Body load={load} empty={<strong>The catalog is empty</strong>}>
        {(rows) => {
          const counts = new Map<string, number>();
          for (const r of rows) {
            counts.set(r.category, (counts.get(r.category) ?? 0) + 1);
          }
          // Derive categories from rows so zero-count tabs stay hidden and unknown categories get a tab (P0-4).
          const presentOrder = [
            ...Object.keys(KNOWN_CATEGORY_LABELS).filter((k) => (counts.get(k) ?? 0) > 0),
            ...[...counts.keys()].filter((k) => !(k in KNOWN_CATEGORY_LABELS)),
          ];
          const tabs = [
            { id: 'all', label: 'All', count: rows.length },
            ...presentOrder.map((id) => ({
              id,
              label: KNOWN_CATEGORY_LABELS[id] ?? id.charAt(0).toUpperCase() + id.slice(1),
              count: counts.get(id) ?? 0,
            })),
          ];
          const ecoCounts = countCatalogEcosystems(rows, category, q);
          const visibleEcosystems = CATALOG_ECOSYSTEMS.filter(
            (e) => e.key === 'all' || e.key === ecosystem || ecoCounts[e.key] > 0,
          );
          const filtered = sortCatalogPacks(
            filterCatalogPacks(rows, { category, ecosystem, query: q }),
            sort,
          );
          const hasActiveFilter =
            category !== 'all' || ecosystem !== 'all' || sort !== 'recommended' || q.trim().length > 0;
          return (
            <>
              <div className="view-toolbar cat-toolbar" aria-label="Catalog filters">
                <div className="cat-toolbar-row">
                  <div className="scroll-x">
                    <div className="seg" role="group" aria-label="Catalog categories">
                      {tabs.map((c) => (
                        <button key={c.id} type="button" aria-pressed={category === c.id} onClick={() => setCategory(c.id)}>
                          <span>{c.label}</span>
                          <span className="seg-count mono">{c.count}</span>
                        </button>
                      ))}
                    </div>
                  </div>
                  <div className="cat-toolbar-meta">
                    <label className="sr-only" htmlFor="proba-catalog-sort">Sort catalog packs</label>
                    <select
                      id="proba-catalog-sort"
                      className="cat-sort-select"
                      aria-label="Sort catalog packs"
                      value={sort}
                      onChange={(e) => setSort(e.target.value)}
                    >
                      {CATALOG_SORTS.map((s) => (
                        <option key={s.key} value={s.key}>
                          Sort: {s.label}
                        </option>
                      ))}
                    </select>
                    <span className="muted mono nw" role="status">
                      {filtered.length} of {rows.length} {rows.length === 1 ? 'pack' : 'packs'}
                    </span>
                    {hasActiveFilter ? (
                      <button
                        type="button"
                        className="btn btn-xs"
                        onClick={() => p.onUpdateRoute({ cat: 'all', eco: 'all', sort: 'recommended', q: '' }, 'replace')}
                      >
                        Reset
                      </button>
                    ) : null}
                  </div>
                </div>
                {visibleEcosystems.length > 2 ? (
                  <div className="cat-eco-bar" role="group" aria-label="Filter catalog by cloud or ecosystem">
                    {visibleEcosystems.map((eco) => (
                      <button
                        key={eco.key}
                        type="button"
                        className="eco-chip"
                        aria-pressed={ecosystem === eco.key}
                        onClick={() => setEcosystem(eco.key)}
                      >
                        <span>{eco.label}</span>
                        <span className="eco-count mono">{ecoCounts[eco.key]}</span>
                      </button>
                    ))}
                  </div>
                ) : null}
              </div>
              {filtered.length === 0 ? (
                <div className="empty">
                  <strong>No packs match</strong>
                  <button
                    type="button"
                    className="btn mt-2"
                    onClick={() => p.onUpdateRoute({ cat: 'all', eco: 'all', q: '' }, 'replace')}
                  >
                    Clear filters
                  </button>
                </div>
              ) : (
                <Table
                  label="Catalog packs"
                  className="catalog-table"
                  rows={filtered}
                  rowKey={(r) => r.id}
                  selectedKey={p.selectedRowKey}
                  onSelect={(item, key) => p.onSelectRow(key, { kind: 'catalog', item })}
                  cols={[
                    {
                      head: 'Pack',
                      priority: true,
                      cell: (r) => (
                        <div className="cat-pack-cell">
                          <span className="cat-pack-head">
                            <span className="mono cat-pack-id" data-allow-clip title={r.id}>
                              {r.id}
                            </span>
                            <span className="cat-mobile-cat">
                              <Badge tone="dim">{categoryLabel(r.category)}</Badge>
                            </span>
                          </span>
                          <span className="cat-pack-sub ink2" data-allow-clip title={r.description || r.title}>
                            {r.description || r.title}
                          </span>
                        </div>
                      ),
                    },
                    { head: 'Category', cell: (r) => <Badge tone="dim">{categoryLabel(r.category)}</Badge> },
                    {
                      head: 'Ecosystem',
                      hideWhenInspector: true,
                      cell: (r) => <span className="ink2 nw">{primaryEcosystemLabel(r)}</span>,
                    },
                    {
                      head: 'Contract',
                      hideWhenInspector: true,
                      cell: (r) => (
                        <span className="ink2 cell-contract" data-allow-clip title={catalogDetailSummary(r)}>
                          {catalogDetailSummary(r)}
                        </span>
                      ),
                    },
                    { head: 'Tier', hideWhenInspector: true, cell: (r) => <span className="ink2">{r.tier}</span> },
                    { head: 'Version', num: true, cell: (r) => <span className="mono ink2 nw">{r.version}</span> },
                  ]}
                />
              )}
            </>
          );
        }}
      </Body>
    </>
  );
}

export function ConnectorsView(p: ResourceViewProps) {
  const load = useLoad('connectors', p.rev);
  const q = p.route.q;
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, nsName, (item) => ({ kind: 'connectors', item }), p.onSyncSelected);
  const needle = q.trim().toLowerCase();
  const filtered = useMemo(
    () =>
      data
        ? needle
          ? data.filter((r) => `${r.name} ${r.namespace} ${r.type} ${r.spec.url}`.toLowerCase().includes(needle))
          : data
        : null,
    [data, needle],
  );

  return (
    <>
      <ViewHeader
        purpose="External models, MCP servers, alert webhooks and notification sinks."
        count={data?.length}
        filteredCount={filtered?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter connectors"
      />
      <Body
        load={load}
        empty={
          <GuidedEmpty
            title="No Connectors configured"
            description="Connectors wire LLM providers, MCP servers, and alert webhooks so Playbooks can read signals and propose changes."
            primaryAction={
              p.onNavigateView
                ? {
                    label: 'Browse Catalog connectors',
                    onClick: () => p.onNavigateView?.('catalog', { cat: 'connectors' }),
                  }
                : undefined
            }
            docsHref="https://faberops.dev/docs/reference/connectors/"
            docsLabel="Connector docs"
            command="faberctl catalog install connectors/openai -n faber"
            commandLabel="connector install command"
          />
        }
      >
        {() => {
          const rows = filtered ?? [];
          if (rows.length === 0) {
            return <EmptyFilter resourceLabel="connectors" query={q} onClear={() => setQ('')} />;
          }
          return (
            <Table
              label="Connectors"
              rows={rows}
              rowKey={nsName}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'connectors', item })}
              cols={[
                { head: 'Connector', priority: true, cell: (r) => <span className="mono">{r.name}</span> },
                { head: 'Namespace', cell: (r) => <span className="ink2">{r.namespace}</span> },
                { head: 'Type', cell: (r) => <span className="ink2">{r.type}</span> },
                { head: 'Endpoint', cell: (r) => <span className="ink2">{host(r.spec.url)}</span> },
                { head: 'Default', cell: (r) => (r.default ? 'Yes' : <span className="muted">No</span>) },
                {
                  head: 'State',
                  priority: true,
                  cell: (r) => {
                    const failCond = !r.ready ? r.status.conditions?.find((c) => c.status === 'False') : null;
                    return (
                      <span title={failCond?.message}>
                        <Ready ready={r.ready} />
                        {failCond?.message ? (
                          <span className="cond-inline" data-allow-clip>
                            {failCond.message}
                          </span>
                        ) : null}
                      </span>
                    );
                  },
                },
                {
                  head: 'Checked',
                  cell: (r) => (
                    <span className="ink2" title={absTime(r.status.lastCheckedAt)}>
                      {ago(r.status.lastCheckedAt, p.now)}
                    </span>
                  ),
                },
              ]}
            />
          );
        }}
      </Body>
    </>
  );
}

export function RepositoriesView(p: ResourceViewProps) {
  const load = useLoad('repositories', p.rev);
  const q = p.route.q;
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, nsName, (item) => ({ kind: 'repositories', item }), p.onSyncSelected);
  const needle = q.trim().toLowerCase();
  const filtered = useMemo(
    () =>
      data
        ? needle
          ? data.filter((r) => `${r.name} ${r.forge.provider ?? ''} ${r.forge.webUrl ?? r.spec.url ?? ''}`.toLowerCase().includes(needle))
          : data
        : null,
    [data, needle],
  );

  return (
    <>
      <ViewHeader
        purpose="GitOps and IaC repositories where Automations validate patches and open pull requests."
        count={data?.length}
        filteredCount={filtered?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter repositories"
      />
      <Body
        load={load}
        empty={
          <GuidedEmpty
            title="No Repositories registered"
            description="Register a Git repository with a forge credential Secret so Automations can validate patches and open pull requests."
            primaryAction={
              p.onNavigateView
                ? {
                    label: 'Browse Catalog playbooks',
                    onClick: () => p.onNavigateView?.('catalog', { cat: 'playbooks' }),
                  }
                : undefined
            }
            docsHref="https://faberops.dev/docs/reference/repositories/"
            docsLabel="Repository docs"
            command="faberctl init --repo <org>/<repo> && kubectl apply -f faber-init/"
            commandLabel="repository init command"
          />
        }
      >
        {() => {
          const rows = filtered ?? [];
          if (rows.length === 0) {
            return <EmptyFilter resourceLabel="repositories" query={q} onClear={() => setQ('')} />;
          }
          return (
            <Table
              label="Repositories"
              rows={rows}
              rowKey={nsName}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'repositories', item })}
              cols={[
                { head: 'Repository', priority: true, cell: (r) => <span className="mono">{r.name}</span> },
                { head: 'Forge', cell: (r) => <span className="ink2">{r.forge.provider ?? 'Unknown'}</span> },
                {
                  head: 'URL',
                  cell: (r) => {
                    const webHref = safeHttpUrl(r.forge.webUrl);
                    if (webHref) {
                      return (
                        <a
                          className="link"
                          href={webHref}
                          target="_blank"
                          rel="noopener noreferrer"
                          onClick={(e) => e.stopPropagation()}
                        >
                          {host(r.forge.webUrl)}
                          {safeUrlPath(r.forge.webUrl)}
                        </a>
                      );
                    }
                    return <span className="ink2">{r.forge.webUrl || r.spec.url}</span>;
                  },
                },
                { head: 'Validator', cell: (r) => <span className="ink2">{r.spec.validator?.image ?? 'Default'}</span> },
                { head: 'Head', cell: (r) => <span className="mono ink2">{r.status.defaultBranchSha?.slice(0, 7) ?? 'None'}</span> },
                { head: 'State', priority: true, cell: (r) => <Ready ready={r.status.ready} /> },
                {
                  head: 'Synced',
                  cell: (r) => (
                    <span className="ink2" title={absTime(r.status.lastSyncedAt)}>
                      {ago(r.status.lastSyncedAt, p.now)}
                    </span>
                  ),
                },
              ]}
            />
          );
        }}
      </Body>
    </>
  );
}

export function TrustPoliciesView(p: ResourceViewProps) {
  const load = useLoad('trustpolicies', p.rev);
  const q = p.route.q;
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, nsName, (item) => ({ kind: 'trustpolicies', item }), p.onSyncSelected);
  const needle = q.trim().toLowerCase();
  const filtered = useMemo(
    () =>
      data
        ? needle
          ? data.filter((r) => `${r.name} ${r.namespace}`.toLowerCase().includes(needle))
          : data
        : null,
    [data, needle],
  );

  return (
    <>
      <ViewHeader
        purpose="Cluster-enforced ceilings, change freezes and protected workload rules."
        count={data?.length}
        filteredCount={filtered?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter trust policies"
      />
      <Body
        load={load}
        empty={
          <>
            <strong>No Trust policies</strong>
            Without one every Automation is capped at its own trust setting.
          </>
        }
      >
        {() => {
          const rows = filtered ?? [];
          if (rows.length === 0) {
            return <EmptyFilter resourceLabel="trust policies" query={q} onClear={() => setQ('')} />;
          }
          return (
            <Table
              label="Trust policies"
              rows={rows}
              rowKey={nsName}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'trustpolicies', item })}
              cols={[
                { head: 'Trust policy', priority: true, cell: (r) => <span className="mono">{`ftp/${r.name}`}</span> },
                { head: 'Namespace', hideWhenInspector: true, cell: (r) => <span className="ink2">{r.namespace}</span> },
                { head: 'Default ceiling', priority: true, cell: (r) => <TrustLabel level={r.spec.defaultCeiling ?? 'HITL'} /> },
                {
                  head: 'Action ceilings',
                  hideWhenInspector: true,
                  cell: (r) => (
                    <span className="ink2">
                      {(r.spec.actionCeilings ?? []).map((a) => `${a.actionKind} ${a.ceiling}`).join(', ') || 'None'}
                    </span>
                  ),
                },
                { head: 'Protected', num: true, cell: (r) => <span className="mono">{r.spec.protectedWorkloads?.length ?? 0}</span> },
                { head: 'Matched', num: true, cell: (r) => <span className="mono">{r.status.matchedAutomations ?? 0}</span> },
                { head: 'Freeze', cell: (r) => (r.status.freezeActive ? <Badge tone="warn">Active</Badge> : <span className="muted">Off</span>) },
              ]}
            />
          );
        }}
      </Body>
    </>
  );
}

export function TargetClustersView(p: ResourceViewProps) {
  const load = useLoad('targetclusters', p.rev);
  const q = p.route.q;
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, nsName, (item) => ({ kind: 'targetclusters', item }), p.onSyncSelected);
  const needle = q.trim().toLowerCase();
  const filtered = useMemo(
    () =>
      data
        ? needle
          ? data.filter((r) => `${r.name} ${r.mode} ${r.endpoint ?? ''}`.toLowerCase().includes(needle))
          : data
        : null,
    [data, needle],
  );

  return (
    <>
      <ViewHeader
        purpose="Kubernetes clusters reachable by Automations for read-only telemetry or scoped actions."
        count={data?.length}
        filteredCount={filtered?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter target clusters"
      />
      <Body
        load={load}
        empty={
          <>
            <strong>Only the local cluster</strong>
            Declare a TargetCluster to let Automations act on another cluster.
          </>
        }
      >
        {() => {
          const rows = filtered ?? [];
          if (rows.length === 0) {
            return <EmptyFilter resourceLabel="target clusters" query={q} onClear={() => setQ('')} />;
          }
          return (
            <Table
              label="Target clusters"
              rows={rows}
              rowKey={nsName}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'targetclusters', item })}
              cols={[
                { head: 'Target cluster', priority: true, cell: (r) => <span className="mono">{r.name}</span> },
                { head: 'Mode', cell: (r) => <span className="ink2">{r.mode}</span> },
                { head: 'Endpoint', cell: (r) => <span className="ink2">{host(r.endpoint) || 'in-cluster'}</span> },
                { head: 'Kubernetes', cell: (r) => <span className="mono ink2">{r.kubernetesVersion ?? 'Unknown'}</span> },
                { head: 'Access', cell: (r) => (r.readOnly ? 'Read only' : 'Read and write') },
                { head: 'State', priority: true, cell: (r) => <Ready ready={r.ready} /> },
                {
                  head: 'Checked',
                  cell: (r) => (
                    <span className="ink2" title={absTime(r.lastCheckedAt)}>
                      {ago(r.lastCheckedAt, p.now)}
                    </span>
                  ),
                },
              ]}
            />
          );
        }}
      </Body>
    </>
  );
}

export function FleetView(p: ResourceViewProps) {
  const load = useLoad('fleet', p.rev);
  const q = p.route.q;
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');
  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, (r) => r.clusterId, (item) => ({ kind: 'fleet', item }), p.onSyncSelected);
  const needle = q.trim().toLowerCase();
  const filtered = useMemo(
    () =>
      data
        ? needle
          ? data.filter((r) => `${r.clusterId} ${r.displayName ?? ''} ${r.region ?? ''}`.toLowerCase().includes(needle))
          : data
        : null,
    [data, needle],
  );

  return (
    <>
      <ViewHeader
        purpose="Spoke controllers reporting heartbeats and runs to this hub."
        count={data?.length}
        filteredCount={filtered?.length}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter fleet clusters"
      />
      <Body
        load={load}
        empty={
          <>
            <strong>No spoke clusters</strong>
            Fleet lists spokes when this controller runs with <span className="mono">fleet.role=hub</span>.
          </>
        }
      >
        {() => {
          const rows = filtered ?? [];
          if (rows.length === 0) {
            return <EmptyFilter resourceLabel="fleet clusters" query={q} onClear={() => setQ('')} />;
          }
          return (
            <Table
              label="Fleet clusters"
              rows={rows}
              rowKey={(r) => r.clusterId}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'fleet', item })}
              cols={[
                { head: 'Cluster', priority: true, cell: (r) => <span className="mono">{r.clusterId}</span> },
                { head: 'Name', cell: (r) => r.displayName ?? r.clusterId },
                { head: 'Region', cell: (r) => <span className="ink2">{r.region ?? 'None'}</span> },
                { head: 'Version', cell: (r) => <span className="mono ink2">{r.version ?? 'Unknown'}</span> },
                {
                  head: 'Status',
                  priority: true,
                  cell: (r) => {
                    const label = r.status ? r.status[0].toUpperCase() + r.status.slice(1) : 'Unknown';
                    return <Ready ready={r.status === 'online'} yes={label} no={label} />;
                  },
                },
                {
                  head: 'Heartbeat',
                  cell: (r) => (
                    <span className="ink2" title={absTime(r.lastHeartbeatAt)}>
                      {ago(r.lastHeartbeatAt, p.now)}
                    </span>
                  ),
                },
              ]}
            />
          );
        }}
      </Body>
    </>
  );
}

const MEMORY_TIERS = [
  { id: 'all', label: 'All' },
  { id: 'gold', label: 'Gold' },
  { id: 'silver', label: 'Silver' },
  { id: 'bronze', label: 'Bronze' },
] as const;

export function MemoryView(p: ResourceViewProps) {
  const q = p.route.q;
  const tier = p.route.tier || 'all';
  const automation = p.route.auto || '';
  const [draftQ, setDraftQ] = useState(q);
  const setQ = useCallback((next: string) => p.onUpdateRoute({ q: next }, 'replace'), [p.onUpdateRoute]);
  const setTier = (next: string) => p.onUpdateRoute({ tier: next }, 'replace');
  const setAutomation = (next: string) => p.onUpdateRoute({ auto: next }, 'replace');

  useEffect(() => {
    setDraftQ(q);
  }, [q]);

  useEffect(() => {
    if (draftQ === q) return;
    const id = window.setTimeout(() => setQ(draftQ), 250);
    return () => window.clearTimeout(id);
  }, [draftQ, q, setQ]);

  const [load, setLoad] = useState<Load<{ enabled: boolean; entries: MemoryEntry[] }>>(() => {
    const cached = cache.get('memory') as Load<{ enabled: boolean; entries: MemoryEntry[] }> | undefined;
    return cached ?? { state: 'loading' };
  });
  const [isFetching, setIsFetching] = useState(false);
  const [tierCounts, setTierCounts] = useState<Record<string, number>>(() => {
    const cached = cache.get('memory') as Load<{ enabled: boolean; entries: MemoryEntry[] }> | undefined;
    const c: Record<string, number> = { all: 0, gold: 0, silver: 0, bronze: 0 };
    if (cached?.state === 'ok') {
      c.all = cached.data.entries.length;
      for (const e of cached.data.entries) c[e.tier] = (c[e.tier] ?? 0) + 1;
    }
    return c;
  });
  const [knownAutomations, setKnownAutomations] = useState<string[]>(() => {
    const cached = cache.get('memory') as Load<{ enabled: boolean; entries: MemoryEntry[] }> | undefined;
    if (cached?.state !== 'ok') return [];
    const set = new Set<string>();
    for (const entry of cached.data.entries) {
      if (entry.automationName) set.add(entry.automationName);
    }
    return [...set].sort();
  });
  const abortRef = useRef<AbortController | null>(null);
  const seqRef = useRef(0);

  const fetchMemory = useCallback(
    (resetLoading = false) => {
      abortRef.current?.abort();
      const ac = new AbortController();
      abortRef.current = ac;
      const seq = ++seqRef.current;
      if (resetLoading) setLoad({ state: 'loading' });
      setIsFetching(true);

      const mainReq = api.memory(
        {
          q: q.trim() || undefined,
          tier: tier === 'all' ? undefined : tier,
          automation: automation || undefined,
        },
        ac.signal,
      );
      const countsReq =
        tier === 'all'
          ? null
          : api
              .memory(
                {
                  q: q.trim() || undefined,
                  automation: automation || undefined,
                },
                ac.signal,
              )
              .catch(() => null);

      void Promise.all([mainReq, countsReq ?? Promise.resolve(null)])
        .then(([data, allData]) => {
          if (ac.signal.aborted || seqRef.current !== seq) return;
          if (!q && tier === 'all' && !automation) {
            cache.set('memory', { state: 'ok', data });
          }
          const countSource = tier === 'all' ? data : allData;
          if (countSource) {
            const c: Record<string, number> = { all: countSource.entries.length, gold: 0, silver: 0, bronze: 0 };
            for (const e of countSource.entries) c[e.tier] = (c[e.tier] ?? 0) + 1;
            setTierCounts(c);
          }
          const autoSource = allData ? allData.entries : data.entries;
          setKnownAutomations((prev) => {
            const set = new Set(prev);
            let changed = false;
            for (const entry of autoSource) {
              if (entry.automationName && !set.has(entry.automationName)) {
                set.add(entry.automationName);
                changed = true;
              }
            }
            return changed ? [...set].sort() : prev;
          });
          setLoad({ state: 'ok', data });
        })
        .catch((e: unknown) => {
          if (ac.signal.aborted || seqRef.current !== seq) return;
          setLoad({ state: 'error', error: describeAPIError(e).message });
        })
        .finally(() => {
          if (!ac.signal.aborted && seqRef.current === seq) setIsFetching(false);
        });
      return () => ac.abort();
    },
    [q, tier, automation, p.rev],
  );

  useEffect(() => fetchMemory(false), [fetchMemory]);

  const entries = load.state === 'ok' ? load.data.entries : null;
  useSyncSelectedRow(entries, p.selectedRowKey, (r) => r.id, (item) => ({ kind: 'memory', item }), p.onSyncSelected);

  const automations = useMemo(() => {
    const set = new Set<string>(knownAutomations);
    for (const e of entries ?? []) {
      if (e.automationName) set.add(e.automationName);
    }
    if (automation) set.add(automation);
    return [...set].sort();
  }, [knownAutomations, entries, automation]);

  const memoryEnabled = load.state !== 'ok' || load.data.enabled;
  const [checkedIds, setCheckedIds] = useState<Set<string>>(() => new Set());
  const [confirmBulkDelete, setConfirmBulkDelete] = useState(false);
  const [bulkBusy, setBulkBusy] = useState(false);

  useEffect(() => {
    setCheckedIds(new Set());
    setConfirmBulkDelete(false);
  }, [q, tier, automation, p.rev]);

  const toggleMemoryCheck = (id: string) => {
    setConfirmBulkDelete(false);
    setCheckedIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const toggleAllMemory = () => {
    if (!entries || entries.length === 0) return;
    setConfirmBulkDelete(false);
    setCheckedIds((prev) => {
      if (entries.every((e) => prev.has(e.id))) return new Set();
      return new Set(entries.map((e) => e.id));
    });
  };

  const runBulkDelete = async () => {
    if (!p.onBulkDeleteMemory || checkedIds.size === 0 || p.readOnly || bulkBusy) return;
    setBulkBusy(true);
    try {
      await p.onBulkDeleteMemory([...checkedIds]);
      setCheckedIds(new Set());
      setConfirmBulkDelete(false);
    } finally {
      setBulkBusy(false);
    }
  };

  return (
    <>
      <ViewHeader
        purpose="Tenant-partitioned operational memory with gold, silver and quarantined bronze tiers."
        count={entries?.length}
        isRefreshing={isFetching && load.state === 'ok'}
        query={draftQ}
        onQueryChange={setDraftQ}
        placeholder="Search memory (/)"
      />
      <div className="view-toolbar" aria-label="Memory filters">
        <div className="seg" role="group" aria-label="Memory tier">
          {MEMORY_TIERS.map((t) => (
            <button key={t.id} type="button" aria-pressed={tier === t.id} onClick={() => setTier(t.id)}>
              <span>{t.label}</span>
              <span className="seg-count mono">{tierCounts[t.id] ?? 0}</span>
            </button>
          ))}
        </div>
        {memoryEnabled ? (
          <select
            className="select-input"
            aria-label="Filter memory by automation"
            value={automation}
            onChange={(e) => setAutomation(e.target.value)}
          >
            <option value="">All automations</option>
            {automations.map((a) => (
              <option key={a} value={a}>
                {a}
              </option>
            ))}
          </select>
        ) : null}
      </div>

      {load.state === 'loading' ? (
        <SkeletonRows />
      ) : load.state === 'error' ? (
        <ErrorState message={load.error} onRetry={() => fetchMemory(true)} />
      ) : !load.data.enabled ? (
        <div className="empty">
          <strong>Memory is disabled on this controller</strong>
          Enable operational memory in the controller flags to store verified facts and rejections.
        </div>
      ) : load.data.entries.length === 0 ? (
        <div className="empty">
          <strong>No memory entries</strong>
          {q || tier !== 'all' || automation ? (
            <button
              type="button"
              className="btn mt-2"
              onClick={() => p.onUpdateRoute({ q: '', tier: 'all', auto: '' }, 'replace')}
            >
              Clear filters
            </button>
          ) : (
            'Verified runs and HITL rejections populate operational memory.'
          )}
        </div>
      ) : (
        <>
          {checkedIds.size > 0 ? (
            <div className="bulk-bar" role="region" aria-label="Selected memory actions">
              <span className="bulk-count mono">
                {checkedIds.size} selected
              </span>
              <div className="bulk-actions">
                {p.readOnly ? (
                  <button
                    type="button"
                    className="btn-danger btn-sm"
                    disabled
                    title="Read-only mode blocks deleting memory entries"
                  >
                    Delete selected ({checkedIds.size})
                  </button>
                ) : confirmBulkDelete ? (
                  <>
                    <span className="ink2 caption">Delete {checkedIds.size} memory {checkedIds.size === 1 ? 'entry' : 'entries'}?</span>
                    <button type="button" className="btn btn-sm" disabled={bulkBusy} onClick={() => setConfirmBulkDelete(false)}>
                      Cancel
                    </button>
                    <button type="button" className="btn-danger-solid btn-sm" disabled={bulkBusy} onClick={() => void runBulkDelete()}>
                      {bulkBusy ? 'Deleting' : 'Confirm delete'}
                    </button>
                  </>
                ) : (
                  <button type="button" className="btn-danger btn-sm" disabled={bulkBusy} onClick={() => setConfirmBulkDelete(true)}>
                    Delete selected ({checkedIds.size})
                  </button>
                )}
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={bulkBusy}
                  onClick={() => {
                    setCheckedIds(new Set());
                    setConfirmBulkDelete(false);
                  }}
                >
                  Clear
                </button>
              </div>
            </div>
          ) : null}
          <Table
            label="Operational memory"
            rows={load.data.entries}
            rowKey={(r) => r.id}
            selectedKey={p.selectedRowKey}
            onSelect={(item, key) => p.onSelectRow(key, { kind: 'memory', item })}
            checkedKeys={checkedIds}
            onToggleCheck={toggleMemoryCheck}
            onToggleAll={toggleAllMemory}
            cols={[
            {
              head: 'Tier',
              priority: true,
              cell: (r) => (
                <span className="tier">
                  {r.tier.charAt(0).toUpperCase() + r.tier.slice(1)}
                </span>
              ),
            },
            {
              head: 'Summary',
              priority: true,
              primary: true,
              cell: (r) => (
                <span className="cell-wrap" title={r.summary}>
                  {r.summary}
                </span>
              ),
            },
            { head: 'Automation', hideWhenInspector: true, cell: (r) => <span className="ink2">{r.automationName || 'Global'}</span> },
            { head: 'Reinforcements', num: true, hideWhenInspector: true, cell: (r) => <span className="mono">{r.reinforcementCount}</span> },
            {
              head: 'Verified run',
              hideWhenInspector: true,
              cell: (r) =>
                r.verifiedRunId ? (
                  <button
                    type="button"
                    className="link mono"
                    onClick={(e) => {
                      e.stopPropagation();
                      p.onOpenRun(r.verifiedRunId!);
                    }}
                  >
                    {r.verifiedRunId}
                  </button>
                ) : (
                  <span className="muted">None</span>
                ),
            },
            {
              head: 'Updated',
              cell: (r) => (
                <span className="ink2 nw" title={absTime(r.updatedAt)}>
                  {ago(r.updatedAt, p.now)}
                </span>
              ),
            },
          ]}
        />
        </>
      )}
    </>
  );
}

const AUDIT_WINDOWS = [
  { id: '24h', label: '24 hours' },
  { id: '7d', label: '7 days' },
  { id: '30d', label: '30 days' },
  { id: 'all', label: 'All' },
] as const;

const KNOWN_AUDIT_EVENT_TYPES = [
  'aitl.gatekeeper',
  'approval.decided',
  'approval.requested',
  'authz.denied',
  'circuit_breaker.tripped',
  'diff_gate.evaluated',
  'fleet.command.executed',
  'fleet.command.queued',
  'k8s_action.executed',
  'learning.proposed',
  'memory.deleted',
  'memory.promoted',
  'pr.closed',
  'pr.synced',
  'system.paused',
  'system.resumed',
  'trigger.accepted',
  'trigger.dropped',
  'upgrade.auto_reverted',
  'upgrade.quarantined',
  'upgrade.triggered',
  'upgrade.unquarantined',
  'verification.completed',
  'verifier.completed',
] as const;

const auditKey = (r: AuditEvent) => `${r.timestamp}-${r.eventType}-${r.runId ?? ''}`;

export function AuditView(p: ResourceViewProps) {
  const since = p.route.since || '7d';
  const eventType = p.route.event || '';
  const q = p.route.q;
  const setSince = (next: RouteState['since']) => p.onUpdateRoute({ since: next }, 'replace');
  const setEventType = (next: string) => p.onUpdateRoute({ event: next }, 'replace');
  const setQ = (next: string) => p.onUpdateRoute({ q: next }, 'replace');

  const [dlErr, setDlErr] = useState('');
  const [dlBusy, setDlBusy] = useState(false);
  const [load, setLoad] = useState<Load<AuditEvent[]>>(() => {
    const cached = cache.get('audit') as Load<AuditEvent[]> | undefined;
    return cached ?? { state: 'loading' };
  });
  const [observedEventTypes, setObservedEventTypes] = useState<string[]>(() => {
    const cached = cache.get('audit') as Load<AuditEvent[]> | undefined;
    if (cached?.state !== 'ok') return [];
    return [...new Set(cached.data.map((e) => e.eventType))];
  });
  const [isFetching, setIsFetching] = useState(false);
  const abortRef = useRef<AbortController | null>(null);
  const seqRef = useRef(0);

  const fetchAudit = useCallback(
    (resetLoading = false) => {
      abortRef.current?.abort();
      const ac = new AbortController();
      abortRef.current = ac;
      const seq = ++seqRef.current;
      if (resetLoading) setLoad({ state: 'loading' });
      setIsFetching(true);
      void api
        .audit(
          {
            since: since === 'all' ? undefined : since,
            eventType: eventType || undefined,
            limit: 200,
          },
          ac.signal,
        )
        .then((res) => {
          if (ac.signal.aborted || seqRef.current !== seq) return;
          const list = res.items ?? [];
          if (since === '7d' && !eventType) cache.set('audit', { state: 'ok', data: list });
          setObservedEventTypes((prev) => {
            const set = new Set(prev);
            let changed = false;
            for (const e of list) {
              if (e.eventType && !set.has(e.eventType)) {
                set.add(e.eventType);
                changed = true;
              }
            }
            return changed ? [...set] : prev;
          });
          setLoad({ state: 'ok', data: list });
        })
        .catch((e: unknown) => {
          if (ac.signal.aborted || seqRef.current !== seq) return;
          setLoad({ state: 'error', error: describeAPIError(e).message });
        })
        .finally(() => {
          if (!ac.signal.aborted && seqRef.current === seq) setIsFetching(false);
        });
      return () => ac.abort();
    },
    [since, eventType, p.rev],
  );

  useEffect(() => fetchAudit(false), [fetchAudit]);

  const data = load.state === 'ok' ? load.data : null;
  useSyncSelectedRow(data, p.selectedRowKey, auditKey, (item) => ({ kind: 'audit', item }), p.onSyncSelected);

  const auditFiltered = useMemo(() => {
    if (!data) return null;
    const needle = q.trim().toLowerCase();
    return needle
      ? data.filter((e) =>
          `${e.eventType} ${e.actor ?? ''} ${e.outcome ?? ''} ${e.runId ?? ''} ${e.reason ?? ''}`
            .toLowerCase()
            .includes(needle),
        )
      : data;
  }, [data, q]);

  const eventTypes = useMemo(() => {
    const set = new Set<string>(KNOWN_AUDIT_EVENT_TYPES);
    for (const et of observedEventTypes) set.add(et);
    for (const e of data ?? []) {
      if (e.eventType) set.add(e.eventType);
    }
    if (eventType) set.add(eventType);
    return [...set].sort();
  }, [observedEventTypes, data, eventType]);

  async function handleDownloadJSONL() {
    if (dlBusy) return;
    setDlBusy(true);
    setDlErr('');
    try {
      const txt = await api.auditJSONL({
        since: since === 'all' ? undefined : since,
        eventType: eventType || undefined,
        limit: 1000,
      });
      downloadBlob(`faber-audit-${since}.jsonl`, txt, 'application/x-ndjson;charset=utf-8');
    } catch (e: unknown) {
      setDlErr(describeAPIError(e).message);
    } finally {
      setDlBusy(false);
    }
  }

  return (
    <>
      <ViewHeader
        purpose="Immutable governance log of triggers, diff gates, approvals, verification and pause actions."
        count={data?.length}
        filteredCount={auditFiltered?.length}
        isRefreshing={isFetching && load.state === 'ok'}
        query={q}
        onQueryChange={setQ}
        placeholder="Filter audit log (/)"
        right={
          <button type="button" className="btn" disabled={dlBusy} onClick={() => void handleDownloadJSONL()}>
            {dlBusy ? 'Downloading' : 'Download JSONL'}
          </button>
        }
      />
      <div className="view-toolbar" aria-label="Audit controls">
        <div className="seg" role="group" aria-label="Audit time window">
          {AUDIT_WINDOWS.map((w) => (
            <button key={w.id} type="button" aria-pressed={since === w.id} onClick={() => setSince(w.id)}>
              {w.label}
            </button>
          ))}
        </div>
        <div className="view-toolbar-actions">
          {dlErr ? <span className="ink2" role="alert">{dlErr}</span> : null}
          <select
            className="select-input"
            aria-label="Filter by event type"
            value={eventType}
            onChange={(e) => setEventType(e.target.value)}
          >
            <option value="">All events</option>
            {eventTypes.map((et) => (
              <option key={et} value={et}>
                {et}
              </option>
            ))}
          </select>
        </div>
      </div>

      {load.state === 'loading' ? (
        <SkeletonRows />
      ) : load.state === 'error' ? (
        <ErrorState message={load.error} onRetry={() => fetchAudit(true)} />
      ) : (
        (() => {
          const filtered = auditFiltered ?? [];
          if (filtered.length === 0) {
            const hasFilter = since !== 'all' || Boolean(eventType) || q.trim().length > 0;
            return (
              <div className="empty">
                {hasFilter ? (
                  <>
                    <strong>No audit events match</strong>
                    <button
                      type="button"
                      className="btn mt-2"
                      onClick={() => p.onUpdateRoute({ since: 'all', event: '', q: '' }, 'replace')}
                    >
                      Clear filters
                    </button>
                  </>
                ) : (
                  <>
                    <strong>No audit events recorded yet</strong>
                    Governance events appear as Automations trigger, validate diffs, and record decisions.
                  </>
                )}
              </div>
            );
          }
          return (
            <Table
              label="Audit log"
              rows={filtered}
              rowKey={auditKey}
              selectedKey={p.selectedRowKey}
              onSelect={(item, key) => p.onSelectRow(key, { kind: 'audit', item })}
              cols={[
                {
                  head: 'Time',
                  cell: (r) => (
                    <span className="ink2 nw" title={absTime(r.timestamp)}>
                      {ago(r.timestamp, p.now)}
                    </span>
                  ),
                },
                { head: 'Event', priority: true, primary: true, cell: (r) => <span className="mono">{r.eventType}</span> },
                { head: 'Actor', hideWhenInspector: true, cell: (r) => <span className="ink2">{r.actor || 'System'}</span> },
                {
                  head: 'Outcome',
                  priority: true,
                  cell: (r) =>
                    r.outcome ? (
                      <Badge
                        tone={
                          ['passed', 'verified', 'merged', 'approved', 'gold', 'resumed', 'started'].includes(r.outcome)
                            ? 'ok'
                            : ['failed', 'denied'].includes(r.outcome)
                              ? 'fail'
                              : ['pending', 'paused'].includes(r.outcome)
                                ? 'warn'
                                : 'dim'
                        }
                      >
                        {r.outcome}
                      </Badge>
                    ) : (
                      <span className="muted">None</span>
                    ),
                },
                {
                  head: 'Run',
                  hideWhenInspector: true,
                  cell: (r) =>
                    r.runId ? (
                      <button
                        type="button"
                        className="link mono"
                        onClick={(e) => {
                          e.stopPropagation();
                          p.onOpenRun(r.runId!);
                        }}
                      >
                        {r.runId}
                      </button>
                    ) : (
                      <span className="muted">None</span>
                    ),
                },
                {
                  head: 'Reason',
                  hideWhenInspector: true,
                  cell: (r) => (
                    <span className="cell-trunc" data-allow-clip title={r.reason || ''}>
                      {r.reason || <span className="muted">None</span>}
                    </span>
                  ),
                },
              ]}
            />
          );
        })()
      )}
    </>
  );
}
