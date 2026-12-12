import { useCallback, useEffect, useMemo, useRef, useState, type MouseEvent } from 'react';
import { api, describeAPIError } from '../api';
import { Badge, Copy, PhaseBadge } from '../components/Badge';
import type { SelectedResource } from '../components/DetailSheet';
import { ErrorState } from '../components/ErrorState';
import { GuidedEmpty } from '../components/GuidedEmpty';
import type { QuarantineDialogTarget } from '../components/Dialogs';
import { Tabs } from '../components/Tabs';
import { absTime, ago, safeHttpUrl, shortDigest } from '../format';
import type { UpgradeObservation, UpgradesListResponse, VersionQuarantine } from '../types';
import type { RouteState, UpgradesTabKey, ViewKey } from '../urlState';
import {
  clusterHealthMeta,
  filterActiveRuns,
  filterObservations,
  filterQuarantines,
  formatQuarantineExpiry,
  formatSoakRemaining,
  formatUpgradeConcurrencyHold,
  isObservationQuarantined,
  observationKey,
  soakStatusMeta,
  splitPackageName,
  updateTypeTone,
  type UpgradeQueueFilter,
} from '../upgradesModel';

type Load<T> = { state: 'loading' } | { state: 'error'; error: string } | { state: 'ok'; data: T };
export type UpgradesTab = UpgradesTabKey;

let cachedUpgrades: Load<UpgradesListResponse> | undefined;

function settleUpgrades(signal?: AbortSignal): Promise<Load<UpgradesListResponse>> {
  return api.upgrades({}, signal).then(
    (data) => ({ state: 'ok', data }) as const,
    (e: unknown) => ({ state: 'error', error: describeAPIError(e).message }) as const,
  );
}

/** Preloads upgrades data before first render for zero load shift. */
export async function preloadUpgrades(): Promise<void> {
  cachedUpgrades = await settleUpgrades();
}

export function invalidateUpgradesCache(): void {
  cachedUpgrades = undefined;
}

function isInteractiveTarget(target: EventTarget | null): boolean {
  return target instanceof HTMLElement && Boolean(target.closest('button, a, input, select, textarea'));
}

const QUEUE_FILTERS: { key: UpgradeQueueFilter; label: string }[] = [
  { key: 'all', label: 'All' },
  { key: 'soaking', label: 'Soaking' },
  { key: 'ready', label: 'Ready' },
  { key: 'bypassed', label: 'Bypassed' },
  { key: 'deferred', label: 'Deferred' },
];

export interface UpgradesViewProps {
  route: RouteState;
  onUpdateRoute: (patch: Partial<RouteState>, mode?: 'push' | 'replace') => void;
  selectedRowKey: string | null;
  onSelectRow: (key: string, resource: SelectedResource) => void;
  onSyncSelected: (resource: SelectedResource | null) => void;
  onOpenRun: (runId: string) => void;
  onNavigateView?: (view: ViewKey, patch?: Partial<RouteState>) => void;
  onTriggerUpgrade: (obs: UpgradeObservation) => Promise<void> | void;
  onOpenQuarantineDialog: (target: QuarantineDialogTarget) => void;
  onUnquarantineUpgrade: (q: VersionQuarantine) => Promise<void> | void;
  onBulkQuarantineUpgrades?: (observations: UpgradeObservation[], reason: string) => Promise<void>;
  readOnly: boolean;
  now: number;
  rev: number;
}

export function UpgradesView(p: UpgradesViewProps) {
  const [load, setLoad] = useState<Load<UpgradesListResponse>>(() => cachedUpgrades ?? { state: 'loading' });
  const tab: UpgradesTab = p.route.utab || 'queue';
  const query = p.route.q;
  const queueFilter = (p.route.soak || 'all') as UpgradeQueueFilter;
  const setTab = (utab: UpgradesTab) => p.onUpdateRoute({ utab }, 'replace');
  const setQuery = (q: string) => p.onUpdateRoute({ q }, 'replace');
  const setQueueFilter = (soak: UpgradeQueueFilter) => p.onUpdateRoute({ soak }, 'replace');
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [checkedKeys, setCheckedKeys] = useState<Set<string>>(() => new Set());
  const [bulkQuarantineOpen, setBulkQuarantineOpen] = useState(false);
  const [bulkReason, setBulkReason] = useState('');
  const [bulkBusy, setBulkBusy] = useState(false);
  const abortRef = useRef<AbortController | null>(null);
  const seqRef = useRef(0);

  useEffect(() => {
    setCheckedKeys(new Set());
    setBulkQuarantineOpen(false);
    setBulkReason('');
  }, [tab, query, queueFilter, p.rev]);

  const runFetch = useCallback((showSkeleton: boolean) => {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    const seq = ++seqRef.current;
    if (showSkeleton) setLoad({ state: 'loading' });
    void settleUpgrades(ac.signal).then((next) => {
      if (ac.signal.aborted || seqRef.current !== seq) return;
      cachedUpgrades = next;
      setLoad(next);
    });
  }, []);

  const reload = useCallback(() => {
    runFetch(true);
  }, [runFetch]);

  useEffect(() => {
    runFetch(!cachedUpgrades);
    return () => {
      abortRef.current?.abort();
    };
  }, [p.rev, runFetch]);

  const data = load.state === 'ok' ? load.data : null;

  // Sync selected row in DetailSheet when deep-linked or refreshed.
  useEffect(() => {
    if (!data || !p.selectedRowKey) {
      p.onSyncSelected(null);
      return;
    }
    const matchedObs = data.observations.find((o) => observationKey(o) === p.selectedRowKey);
    if (matchedObs) {
      p.onSyncSelected({
        kind: 'upgrade-observation',
        item: matchedObs,
        quarantined: isObservationQuarantined(matchedObs, data.quarantines),
      });
      return;
    }
    const matchedQ = data.quarantines.find((q) => q.id === p.selectedRowKey);
    if (matchedQ) {
      p.onSyncSelected({ kind: 'upgrade-quarantine', item: matchedQ });
      return;
    }
    p.onSyncSelected(null);
  }, [data, p.selectedRowKey, p.onSyncSelected]);

  const observations = data?.observations ?? [];
  const activeRuns = data?.activeRuns ?? [];
  const quarantines = data?.quarantines ?? [];
  const summary = data?.summary ?? {
    observations: 0,
    soaking: 0,
    ready: 0,
    deferred: 0,
    activeRuns: 0,
    openPrs: 0,
    quarantines: 0,
  };

  const filteredObservations = useMemo(
    () => filterObservations(observations, query, queueFilter),
    [observations, query, queueFilter],
  );
  const filteredRuns = useMemo(() => filterActiveRuns(activeRuns, query), [activeRuns, query]);
  const filteredQuarantines = useMemo(() => filterQuarantines(quarantines, query), [quarantines, query]);

  const handleTrigger = async (obs: UpgradeObservation) => {
    if (p.readOnly) return;
    const key = `trigger:${observationKey(obs)}`;
    setBusyKey(key);
    try {
      await p.onTriggerUpgrade(obs);
    } finally {
      setBusyKey((cur) => (cur === key ? null : cur));
    }
  };

  const handleUnquarantine = async (q: VersionQuarantine) => {
    if (p.readOnly) return;
    const key = `unq:${q.id}`;
    setBusyKey(key);
    try {
      await p.onUnquarantineUpgrade(q);
    } finally {
      setBusyKey((cur) => (cur === key ? null : cur));
    }
  };

  const onRowPointerClick = (e: MouseEvent<HTMLTableRowElement>, fn: () => void) => {
    if (isInteractiveTarget(e.target)) return;
    fn();
  };

  if (load.state === 'loading') {
    return (
      <div className="skel-table" aria-busy="true" aria-label="Loading upgrades">
        {[0, 1, 2, 3, 4, 5].map((i) => (
          <div key={i} className="skel-row">
            <div className="skel-bar" style={{ width: '24%' }} />
            <div className="skel-bar" style={{ width: '20%' }} />
            <div className="skel-bar" style={{ width: '18%' }} />
            <div className="skel-bar" style={{ width: '22%' }} />
          </div>
        ))}
      </div>
    );
  }

  if (load.state === 'error') {
    return <ErrorState message={load.error} onRetry={reload} />;
  }

  const { concurrencyHolds = [] } = load.data;

  return (
    <>
      <div className="view-header">
        <div className="view-header-l">
          <p className="view-purpose">
            Dependency observations, soak gates, active upgrade pull requests and version quarantines.
          </p>
          <span className="count-pill mono">{String(summary.observations)}</span>
        </div>
        <div className="view-header-r">
          {p.readOnly ? <Badge tone="dim">Read-only mode</Badge> : null}
        </div>
      </div>

      {p.readOnly ? (
        <div className="upg-ro-bar" role="status">
          <span>
            Read-only mode active. Trigger, quarantine and unquarantine actions are disabled in Proba. Use{' '}
            <code className="mono">faberctl upgrades</code> from the CLI.
          </span>
        </div>
      ) : null}

      {concurrencyHolds.length > 0 ? (
        <div className="upg-cap-notice" role="status">
          {concurrencyHolds.map((hold) => (
            <div key={`${hold.tenantNamespace}/${hold.automationName}/${hold.triggerName}`}>
              {concurrencyHolds.length > 1 ? `${hold.tenantNamespace}/${hold.automationName}/${hold.triggerName}: ` : ''}
              {formatUpgradeConcurrencyHold(hold)}
            </div>
          ))}
        </div>
      ) : null}

      <div className="metrics metrics-upgrades" aria-label="Upgrades summary">
        <div className="metric">
          <div className="l">Observations</div>
          <div className="v mono upg-num">{String(summary.observations)}</div>
          <div className="s">Tracked updates</div>
        </div>
        <div className="metric">
          <div className="l">Soaking</div>
          <div className="v mono upg-num">{String(summary.soaking)}</div>
          <div className="s">Cooling down</div>
        </div>
        <div className="metric">
          <div className="l">Ready</div>
          <div className="v mono upg-num">{String(summary.ready)}</div>
          <div className="s">Eligible to run</div>
        </div>
        <div className="metric">
          <div className="l">Active PRs</div>
          <div className="v mono upg-num">{String(summary.openPrs)}</div>
          <div className="s">{`${summary.activeRuns} active ${summary.activeRuns === 1 ? 'run' : 'runs'}`}</div>
        </div>
        <div className="metric">
          <div className="l">Quarantined</div>
          <div className="v mono upg-num">{String(summary.quarantines)}</div>
          <div className="s">Blocked versions</div>
        </div>
        <div className="metric">
          <div className="l">Deferred</div>
          <div className="v mono upg-num">{String(summary.deferred)}</div>
          <div className="s">Pre-flight hold</div>
        </div>
      </div>

      <div className="view-toolbar" aria-label="Upgrades sections and search">
        <Tabs<UpgradesTab>
          label="Upgrade sections"
          idPrefix="upg"
          panelId="upgrades-panel"
          value={tab}
          onChange={setTab}
          items={[
            { key: 'queue', label: 'Queue' },
            { key: 'prs', label: 'Active PRs' },
            { key: 'quarantines', label: 'Quarantined' },
          ]}
        />
        <div className="view-toolbar-actions">
          <input
            type="search"
            className="filter-input upg-search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Filter packages or repos"
            aria-label="Filter upgrades"
          />
        </div>
      </div>

      <div className="upg-panel" id="upgrades-panel" role="tabpanel" aria-labelledby={`upg-${tab}`}>
        {tab === 'queue' ? (
          <>
            <div className="upg-subbar">
              <div className="scroll-x">
                <div className="seg" role="group" aria-label="Filter queue by soak status">
                  {QUEUE_FILTERS.map((f) => (
                    <button
                      key={f.key}
                      type="button"
                      aria-pressed={queueFilter === f.key}
                      onClick={() => setQueueFilter(f.key)}
                    >
                      {f.label}
                    </button>
                  ))}
                </div>
              </div>
              <span className="muted mono upg-count">{`${filteredObservations.length} of ${observations.length}`}</span>
            </div>

            {filteredObservations.length === 0 ? (
              <div className="empty">
                {observations.length === 0 ? (
                  <GuidedEmpty
                    title="No upgrade observations yet"
                    description="Dependency scan Automations populate this queue when upstream releases appear for your tracked repositories."
                    primaryAction={
                      p.onNavigateView
                        ? {
                            label: 'Browse Catalog playbooks',
                            onClick: () => p.onNavigateView?.('catalog', { cat: 'playbooks' }),
                          }
                        : undefined
                    }
                    docsHref="https://faberops.dev/docs/guides/upgrades/"
                    docsLabel="Upgrades guide"
                    command="faberctl catalog install playbooks/dependency-upgrades -n faber"
                    commandLabel="upgrades playbook install command"
                  />
                ) : (
                  <>
                    <strong>No observations match these filters</strong>
                    <button
                      type="button"
                      className="btn mt-2"
                      onClick={() => {
                        setQuery('');
                        setQueueFilter('all');
                      }}
                    >
                      Clear filters
                    </button>
                  </>
                )}
              </div>
            ) : (
              <div className="table-wrap">
                {checkedKeys.size > 0 ? (
                  <div className="bulk-bar" role="region" aria-label="Selected upgrade actions">
                    <span className="bulk-count mono">{checkedKeys.size} selected</span>
                    <div className="bulk-actions">
                      {p.readOnly ? (
                        <button
                          type="button"
                          className="btn-danger btn-sm"
                          disabled
                          title="Read-only mode blocks quarantining upgrades"
                        >
                          Quarantine selected ({checkedKeys.size})
                        </button>
                      ) : bulkQuarantineOpen ? (
                        <>
                          <input
                            type="text"
                            className="text-input bulk-reason-input"
                            value={bulkReason}
                            onChange={(e) => setBulkReason(e.target.value)}
                            placeholder="Quarantine reason (optional)"
                            aria-label="Quarantine reason"
                          />
                          <button
                            type="button"
                            className="btn btn-sm"
                            disabled={bulkBusy}
                            onClick={() => setBulkQuarantineOpen(false)}
                          >
                            Cancel
                          </button>
                          <button
                            type="button"
                            className="btn-danger-solid btn-sm"
                            disabled={bulkBusy}
                            onClick={async () => {
                              if (!p.onBulkQuarantineUpgrades) return;
                              const selectedObs = filteredObservations.filter(
                                (o) => checkedKeys.has(observationKey(o)) && !isObservationQuarantined(o, quarantines),
                              );
                              if (selectedObs.length === 0) return;
                              setBulkBusy(true);
                              try {
                                await p.onBulkQuarantineUpgrades(selectedObs, bulkReason.trim());
                                setCheckedKeys(new Set());
                                setBulkQuarantineOpen(false);
                                setBulkReason('');
                              } finally {
                                setBulkBusy(false);
                              }
                            }}
                          >
                            {bulkBusy ? 'Quarantining' : `Confirm quarantine (${checkedKeys.size})`}
                          </button>
                        </>
                      ) : (
                        <button
                          type="button"
                          className="btn-danger btn-sm"
                          disabled={bulkBusy}
                          onClick={() => setBulkQuarantineOpen(true)}
                        >
                          Quarantine selected ({checkedKeys.size})
                        </button>
                      )}
                      <button
                        type="button"
                        className="btn btn-sm"
                        disabled={bulkBusy}
                        onClick={() => {
                          setCheckedKeys(new Set());
                          setBulkQuarantineOpen(false);
                          setBulkReason('');
                        }}
                      >
                        Clear
                      </button>
                    </div>
                  </div>
                ) : null}
                <table className="tbl rows upg-table" aria-label="Upgrade queue">
                  <thead>
                    <tr>
                      <th scope="col" className="col-check">
                        {(() => {
                          const selectable = filteredObservations.filter((o) => !isObservationQuarantined(o, quarantines));
                          const allSelected = selectable.length > 0 && selectable.every((o) => checkedKeys.has(observationKey(o)));
                          return (
                            <input
                              type="checkbox"
                              checked={allSelected}
                              disabled={selectable.length === 0}
                              aria-label="Select all eligible upgrades"
                              onChange={() => {
                                setBulkQuarantineOpen(false);
                                setCheckedKeys(() => {
                                  if (allSelected) return new Set();
                                  return new Set(selectable.map((o) => observationKey(o)));
                                });
                              }}
                            />
                          );
                        })()}
                      </th>
                      <th scope="col">Package</th>
                      <th scope="col">Version</th>
                      <th scope="col">Soak</th>
                      <th scope="col">Health and signals</th>
                      <th scope="col" className="num upg-col-actions">
                        Actions
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {filteredObservations.map((obs) => {
                      const rowKey = observationKey(obs);
                      const quarantined = isObservationQuarantined(obs, quarantines);
                      const [soakLabel, soakTone] = soakStatusMeta(obs.soakStatus);
                      const [healthLabel, healthTone] = clusterHealthMeta(obs.clusterHealth);
                      const triggerBusy = busyKey === `trigger:${rowKey}`;
                      const cves = obs.activeCves ?? [];
                      return (
                        <tr
                          key={rowKey}
                          data-selected={p.selectedRowKey === rowKey ? 'true' : undefined}
                          onClick={(e) =>
                            onRowPointerClick(e, () =>
                              p.onSelectRow(rowKey, { kind: 'upgrade-observation', item: obs, quarantined }),
                            )
                          }
                        >
                          <td className="col-check">
                            <input
                              type="checkbox"
                              checked={checkedKeys.has(rowKey)}
                              disabled={quarantined}
                              aria-label={quarantined ? `${obs.packageName} already quarantined` : `Select ${obs.packageName} ${obs.version}`}
                              onChange={() => {
                                setBulkQuarantineOpen(false);
                                setCheckedKeys((prev) => {
                                  const next = new Set(prev);
                                  if (next.has(rowKey)) next.delete(rowKey);
                                  else next.add(rowKey);
                                  return next;
                                });
                              }}
                            />
                          </td>
                          <td>
                            <button
                              type="button"
                              className="row-select-btn"
                              aria-pressed={p.selectedRowKey === rowKey}
                              onClick={() =>
                                p.onSelectRow(rowKey, { kind: 'upgrade-observation', item: obs, quarantined })
                              }
                            >
                              <div className="upg-cell-stack">
                                {(() => {
                                  const parts = splitPackageName(obs.packageName);
                                  const subParts = [parts.registry, obs.repo, obs.manager].filter(Boolean).join(' / ');
                                  return (
                                    <>
                                      <span className="mono upg-pkg" data-allow-clip title={obs.packageName}>
                                        {parts.display}
                                      </span>
                                      <span className="upg-sub-line ink2" data-allow-clip title={subParts}>
                                        {subParts}
                                      </span>
                                    </>
                                  );
                                })()}
                              </div>
                            </button>
                          </td>
                          <td>
                            <div className="upg-cell-stack">
                              <span className="mono nw">
                                {obs.currentVersion ? `${obs.currentVersion} -> ${obs.version}` : obs.version}
                              </span>
                              <span className="upg-sub-badges">
                                {obs.updateType ? (
                                  <Badge tone={updateTypeTone(obs.updateType)}>{obs.updateType}</Badge>
                                ) : null}
                                {quarantined ? <Badge tone="dim">Quarantined</Badge> : null}
                              </span>
                            </div>
                          </td>
                          <td>
                            <div className="upg-cell-stack">
                              <span className="upg-inline-meta">
                                <Badge tone={soakTone}>{soakLabel}</Badge>
                                {obs.soakStatus === 'soaking' ? (
                                  <span className="mono ink2 nw">
                                    {formatSoakRemaining(obs.soakRemainingSeconds, obs.soakReadyAt, p.now)}
                                  </span>
                                ) : null}
                              </span>
                              {obs.bypassSoak && obs.bypassSoakReason ? (
                                <span className="upg-sub-line ink2" data-allow-clip title={obs.bypassSoakReason}>
                                  {obs.bypassSoakReason}
                                </span>
                              ) : null}
                            </div>
                          </td>
                          <td>
                            <div className="upg-cell-stack">
                              <span className="upg-signals">
                                <Badge tone={healthTone}>{healthLabel}</Badge>
                                {cves.length > 0 ? (
                                  <Badge tone="fail">
                                    <span title={cves.join(', ')}>
                                      {cves.length === 1 ? cves[0] : `${cves.length} CVEs`}
                                    </span>
                                  </Badge>
                                ) : null}
                                {obs.externallyExposed ? <Badge tone="warn">Exposed</Badge> : null}
                              </span>
                              {obs.preflightReason ? (
                                <span className="upg-sub-line upg-reason-fail" data-allow-clip title={obs.preflightReason}>
                                  {obs.preflightReason}
                                </span>
                              ) : null}
                            </div>
                          </td>
                          <td className="num upg-col-actions">
                            <div className="upg-actions" onClick={(e) => e.stopPropagation()}>
                              <button
                                type="button"
                                className="btn btn-xs"
                                disabled={p.readOnly || triggerBusy}
                                title={
                                  p.readOnly
                                    ? 'Disabled in read-only mode'
                                    : `Trigger immediate upgrade for ${obs.packageName} ${obs.version}`
                                }
                                aria-label={
                                  p.readOnly
                                    ? `Trigger now for ${obs.packageName} disabled in read-only mode`
                                    : `Trigger now for ${obs.packageName}`
                                }
                                onClick={() => void handleTrigger(obs)}
                              >
                                {triggerBusy ? 'Triggering' : 'Trigger now'}
                              </button>
                              <button
                                type="button"
                                className="btn btn-xs"
                                disabled={p.readOnly || quarantined}
                                title={
                                  p.readOnly
                                    ? 'Disabled in read-only mode'
                                    : quarantined
                                      ? 'Version is already quarantined'
                                      : `Quarantine ${obs.packageName} ${obs.version}`
                                }
                                aria-label={
                                  p.readOnly
                                    ? `Quarantine ${obs.packageName} disabled in read-only mode`
                                    : `Quarantine ${obs.packageName} ${obs.version}`
                                }
                                onClick={() =>
                                  p.onOpenQuarantineDialog({
                                    namespace: obs.tenantNamespace,
                                    repo: obs.repo,
                                    packageName: obs.packageName,
                                    version: obs.version,
                                    locked: true,
                                  })
                                }
                              >
                                {quarantined ? 'Quarantined' : 'Quarantine'}
                              </button>
                            </div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>

                <ul className="upg-mobile-list" aria-label="Upgrade queue">
                  {filteredObservations.map((obs) => {
                    const rowKey = observationKey(obs);
                    const quarantined = isObservationQuarantined(obs, quarantines);
                    const [soakLabel, soakTone] = soakStatusMeta(obs.soakStatus);
                    const [healthLabel, healthTone] = clusterHealthMeta(obs.clusterHealth);
                    const triggerBusy = busyKey === `trigger:${rowKey}`;
                    const cves = obs.activeCves ?? [];
                    return (
                      <li
                        key={rowKey}
                        className={`upg-mobile-card${p.selectedRowKey === rowKey ? ' is-selected' : ''}`}
                      >
                        <button
                          type="button"
                          className="upg-mc-select"
                          aria-pressed={p.selectedRowKey === rowKey}
                          onClick={() =>
                            p.onSelectRow(rowKey, { kind: 'upgrade-observation', item: obs, quarantined })
                          }
                        >
                          <div className="upg-mc-head">
                            <span className="mono upg-mc-title" data-allow-clip title={obs.packageName}>
                              {splitPackageName(obs.packageName).display}
                            </span>
                            <Badge tone={soakTone}>{soakLabel}</Badge>
                          </div>
                          <div className="upg-mc-sub ink2">
                            <span className="mono">
                              {obs.currentVersion ? `${obs.currentVersion} -> ${obs.version}` : obs.version}
                            </span>
                            {splitPackageName(obs.packageName).registry ? (
                              <>
                                <span className="sep" aria-hidden="true">/</span>
                                <span>{splitPackageName(obs.packageName).registry}</span>
                              </>
                            ) : null}
                            <span className="sep" aria-hidden="true">/</span>
                            <span>{obs.repo}</span>
                          </div>
                          <div className="upg-mc-badges">
                            {obs.updateType ? <Badge tone={updateTypeTone(obs.updateType)}>{obs.updateType}</Badge> : null}
                            <Badge tone={healthTone}>{healthLabel}</Badge>
                            {obs.soakStatus === 'soaking' ? (
                              <span className="mono ink2 text-[11.5px]">
                                {formatSoakRemaining(obs.soakRemainingSeconds, obs.soakReadyAt, p.now)}
                              </span>
                            ) : null}
                            {cves.length > 0 ? (
                              <Badge tone="fail">{cves.length === 1 ? cves[0] : `${cves.length} CVEs`}</Badge>
                            ) : null}
                            {obs.externallyExposed ? <Badge tone="warn">Exposed</Badge> : null}
                            {quarantined ? <Badge tone="dim">Quarantined</Badge> : null}
                          </div>
                          {obs.preflightReason ? <p className="upg-mc-note upg-reason-fail">{obs.preflightReason}</p> : null}
                          {obs.bypassSoak && obs.bypassSoakReason ? (
                            <p className="upg-mc-note ink2">{obs.bypassSoakReason}</p>
                          ) : null}
                        </button>
                        <div className="upg-mobile-actions">
                          <button
                            type="button"
                            className="btn btn-xs"
                            disabled={p.readOnly || triggerBusy}
                            title={p.readOnly ? 'Disabled in read-only mode' : undefined}
                            aria-label={
                              p.readOnly
                                ? `Trigger now for ${obs.packageName} disabled in read-only mode`
                                : `Trigger now for ${obs.packageName}`
                            }
                            onClick={() => void handleTrigger(obs)}
                          >
                            {triggerBusy ? 'Triggering' : 'Trigger now'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-xs"
                            disabled={p.readOnly || quarantined}
                            title={p.readOnly ? 'Disabled in read-only mode' : undefined}
                            aria-label={
                              p.readOnly
                                ? `Quarantine ${obs.packageName} disabled in read-only mode`
                                : `Quarantine ${obs.packageName} ${obs.version}`
                            }
                            onClick={() =>
                              p.onOpenQuarantineDialog({
                                namespace: obs.tenantNamespace,
                                repo: obs.repo,
                                packageName: obs.packageName,
                                version: obs.version,
                                locked: true,
                              })
                            }
                          >
                            {quarantined ? 'Quarantined' : 'Quarantine'}
                          </button>
                        </div>
                      </li>
                    );
                  })}
                </ul>
              </div>
            )}
          </>
        ) : null}

        {tab === 'prs' ? (
          <>
            <div className="upg-subbar">
              <span className="ink2">Active upgrade runs and open pull requests with SHA-256 verdict digests.</span>
              <span className="muted mono upg-count">{`${filteredRuns.length} of ${activeRuns.length}`}</span>
            </div>

            {filteredRuns.length === 0 ? (
              <div className="empty">
                {activeRuns.length === 0 ? (
                  <>
                    <strong>No active upgrade pull requests</strong>
                    Triggered dependency runs and open upgrade pull requests appear here.
                  </>
                ) : (
                  <>
                    <strong>No active pull requests match</strong>
                    <button type="button" className="btn mt-2" onClick={() => setQuery('')}>
                      Clear filter
                    </button>
                  </>
                )}
              </div>
            ) : (
              <div className="table-wrap">
                <table className="tbl rows upg-table" aria-label="Active upgrade pull requests">
                  <thead>
                    <tr>
                      <th scope="col">Package</th>
                      <th scope="col">Run</th>
                      <th scope="col">Phase</th>
                      <th scope="col">Pull request</th>
                      <th scope="col">Verdict digest</th>
                      <th scope="col" className="num">
                        Started
                      </th>
                      <th scope="col" className="num">
                        Inspect
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {filteredRuns.map((run) => (
                      <tr
                        key={run.runId}
                        onClick={(e) => onRowPointerClick(e, () => p.onOpenRun(run.runId))}
                      >
                        <td>
                          <div className="upg-cell-stack">
                            <span className="mono upg-pkg" data-allow-clip title={run.packageName || run.name}>
                              {run.packageName || run.name}
                            </span>
                            <span className="upg-sub-line ink2" data-allow-clip title={run.repo || run.automation}>
                              {run.repo || run.automation}
                              {run.updateType ? ` / ${run.updateType}` : ''}
                            </span>
                          </div>
                        </td>
                        <td>
                          <button
                            type="button"
                            className="link mono"
                            onClick={() => p.onOpenRun(run.runId)}
                          >
                            {run.name}
                          </button>
                        </td>
                        <td>
                          <PhaseBadge phase={run.phase} />
                        </td>
                        <td>
                          {run.prUrl ? (() => {
                            const prHref = safeHttpUrl(run.prUrl);
                            return (
                              <span className="upg-inline-meta">
                                {prHref ? (
                                  <a
                                    className="link mono"
                                    href={prHref}
                                    target="_blank"
                                    rel="noopener noreferrer"
                                    title={run.prBranch ? `Branch ${run.prBranch}` : run.prUrl}
                                  >
                                    {run.prNumber ? `#${run.prNumber}` : 'Pull request'}
                                  </a>
                                ) : (
                                  <span className="mono ink2" title={run.prBranch ? `Branch ${run.prBranch}` : run.prUrl}>
                                    {run.prNumber ? `#${run.prNumber}` : 'Pull request'}
                                  </span>
                                )}
                                {run.prState ? (
                                  <Badge
                                    tone={
                                      run.prState.toLowerCase() === 'open'
                                        ? 'blue'
                                        : run.prState.toLowerCase() === 'merged'
                                          ? 'ok'
                                          : 'dim'
                                    }
                                  >
                                    {run.prState}
                                  </Badge>
                                ) : null}
                              </span>
                            );
                          })() : (
                            <span className="muted">Pending PR</span>
                          )}
                        </td>
                        <td>
                          {run.verdictDigest ? (
                            <span className="upg-inline-meta">
                              <span className="mono ink2" title={run.verdictDigest}>
                                {shortDigest(run.verdictDigest)}
                              </span>
                              <Copy text={run.verdictDigest} label={`verdict digest for ${run.name}`} />
                            </span>
                          ) : (
                            <span className="muted">Pending</span>
                          )}
                        </td>
                        <td className="num ink2 nw" title={absTime(run.startedAt)}>
                          {ago(run.startedAt, p.now)}
                        </td>
                        <td className="num">
                          <button
                            type="button"
                            className="btn btn-xs"
                            onClick={() => p.onOpenRun(run.runId)}
                          >
                            Inspect
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>

                <ul className="upg-mobile-list" aria-label="Active upgrade pull requests">
                  {filteredRuns.map((run) => (
                    <li key={run.runId} className="upg-mobile-card">
                      <button
                        type="button"
                        className="upg-mc-select"
                        onClick={() => p.onOpenRun(run.runId)}
                      >
                        <div className="upg-mc-head">
                          <span className="mono upg-mc-title" data-allow-clip title={run.packageName || run.name}>
                            {run.packageName || run.name}
                          </span>
                          <PhaseBadge phase={run.phase} />
                        </div>
                        <div className="upg-mc-sub ink2">
                          <span className="mono">{run.name}</span>
                          <span className="sep" aria-hidden="true">/</span>
                          <span>{run.repo || run.automation}</span>
                          <span className="rm-age" title={absTime(run.startedAt)}>{ago(run.startedAt, p.now)}</span>
                        </div>
                      </button>
                      <div className="upg-mc-badges">
                        {run.prUrl ? (() => {
                          const prHref = safeHttpUrl(run.prUrl);
                          return prHref ? (
                            <a className="link mono" href={prHref} target="_blank" rel="noopener noreferrer">
                              {run.prNumber ? `PR #${run.prNumber}` : 'Open PR'}
                            </a>
                          ) : (
                            <span className="mono ink2">{run.prNumber ? `PR #${run.prNumber}` : 'Open PR'}</span>
                          );
                        })() : (
                          <span className="muted">Pending PR</span>
                        )}
                        {run.verdictDigest ? (
                          <span className="upg-inline-meta">
                            <span className="mono ink2">{shortDigest(run.verdictDigest)}</span>
                            <Copy text={run.verdictDigest} label={`verdict digest for ${run.name}`} />
                          </span>
                        ) : null}
                      </div>
                      <div className="upg-mobile-actions">
                        <button type="button" className="btn btn-xs" onClick={() => p.onOpenRun(run.runId)}>
                          Open Run Inspector
                        </button>
                      </div>
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </>
        ) : null}

        {tab === 'quarantines' ? (
          <>
            <div className="upg-subbar">
              <span className="muted mono upg-count">{`${filteredQuarantines.length} of ${quarantines.length}`}</span>
              <button
                type="button"
                className="btn btn-xs"
                disabled={p.readOnly}
                title={p.readOnly ? 'Disabled in read-only mode' : 'Add a manual version quarantine'}
                aria-label={p.readOnly ? 'Quarantine version disabled in read-only mode' : 'Quarantine version'}
                onClick={() =>
                  p.onOpenQuarantineDialog({
                    repo: '',
                    packageName: '',
                    version: '',
                    locked: false,
                  })
                }
              >
                Quarantine version
              </button>
            </div>

            {filteredQuarantines.length === 0 ? (
              <div className="empty">
                {quarantines.length === 0 ? (
                  <>
                    <strong>No quarantined versions</strong>
                    Failed post-merge verifications or manual holds block broken package versions here.
                  </>
                ) : (
                  <>
                    <strong>No quarantined versions match</strong>
                    <button type="button" className="btn mt-2" onClick={() => setQuery('')}>
                      Clear filter
                    </button>
                  </>
                )}
              </div>
            ) : (
              <div className="table-wrap">
                <table className="tbl rows upg-table" aria-label="Quarantined versions">
                  <thead>
                    <tr>
                      <th scope="col">Package</th>
                      <th scope="col">Version</th>
                      <th scope="col">Reason</th>
                      <th scope="col">Expires</th>
                      <th scope="col" className="num">
                        Created
                      </th>
                      <th scope="col" className="num">
                        Action
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {filteredQuarantines.map((q) => {
                      const unqBusy = busyKey === `unq:${q.id}`;
                      return (
                        <tr
                          key={q.id}
                          data-selected={p.selectedRowKey === q.id ? 'true' : undefined}
                          onClick={(e) =>
                            onRowPointerClick(e, () =>
                              p.onSelectRow(q.id, { kind: 'upgrade-quarantine', item: q }),
                            )
                          }
                        >
                          <td>
                            <button
                              type="button"
                              className="row-select-btn"
                              aria-pressed={p.selectedRowKey === q.id}
                              onClick={() => p.onSelectRow(q.id, { kind: 'upgrade-quarantine', item: q })}
                            >
                              <div className="upg-cell-stack">
                                <span className="mono upg-pkg" data-allow-clip title={q.packageName}>
                                  {q.packageName}
                                </span>
                                <span className="upg-sub-line ink2" data-allow-clip title={q.repo}>
                                  {q.repo}
                                </span>
                              </div>
                            </button>
                          </td>
                          <td className="mono">{q.version}</td>
                          <td>
                            <div className="upg-cell-stack">
                              <span className="cell-trunc" data-allow-clip title={q.reason || ''}>
                                {q.reason || <span className="muted">No reason recorded</span>}
                              </span>
                              {q.runId ? (
                                <button
                                  type="button"
                                  className="link mono upg-sub-link"
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    p.onOpenRun(q.runId!);
                                  }}
                                >
                                  {q.runId}
                                </button>
                              ) : null}
                            </div>
                          </td>
                          <td>
                            <span className="ink2 nw" title={q.expiresAt ? absTime(q.expiresAt) : 'Manual hold'}>
                              {formatQuarantineExpiry(q.expiresAt, p.now)}
                            </span>
                          </td>
                          <td className="num ink2 nw" title={absTime(q.createdAt)}>
                            {ago(q.createdAt, p.now)}
                          </td>
                          <td className="num">
                            <button
                              type="button"
                              className="btn btn-xs"
                              disabled={p.readOnly || unqBusy}
                              title={
                                p.readOnly
                                  ? 'Disabled in read-only mode'
                                  : `Unquarantine ${q.packageName} ${q.version}`
                              }
                              aria-label={
                                p.readOnly
                                  ? `Unquarantine ${q.packageName} ${q.version} disabled in read-only mode`
                                  : `Unquarantine ${q.packageName} ${q.version}`
                              }
                              onClick={(e) => {
                                e.stopPropagation();
                                void handleUnquarantine(q);
                              }}
                            >
                              {unqBusy ? 'Removing' : 'Unquarantine'}
                            </button>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>

                <ul className="upg-mobile-list" aria-label="Quarantined versions">
                  {filteredQuarantines.map((q) => {
                    const unqBusy = busyKey === `unq:${q.id}`;
                    return (
                      <li
                        key={q.id}
                        className={`upg-mobile-card${p.selectedRowKey === q.id ? ' is-selected' : ''}`}
                      >
                        <button
                          type="button"
                          className="upg-mc-select"
                          aria-pressed={p.selectedRowKey === q.id}
                          onClick={() => p.onSelectRow(q.id, { kind: 'upgrade-quarantine', item: q })}
                        >
                          <div className="upg-mc-head">
                            <span className="mono upg-mc-title" data-allow-clip title={q.packageName}>
                              {q.packageName}
                            </span>
                            <Badge tone="warn">{q.version}</Badge>
                          </div>
                          <div className="upg-mc-sub ink2">
                            <span>{q.repo}</span>
                            <span className="sep" aria-hidden="true">/</span>
                            <span>{formatQuarantineExpiry(q.expiresAt, p.now)}</span>
                          </div>
                          <p className="upg-mc-note ink2">{q.reason || 'No reason recorded.'}</p>
                        </button>
                        <div className="upg-mobile-actions">
                          <button
                            type="button"
                            className="btn btn-xs"
                            disabled={p.readOnly || unqBusy}
                            title={p.readOnly ? 'Disabled in read-only mode' : undefined}
                            aria-label={
                              p.readOnly
                                ? `Unquarantine ${q.packageName} ${q.version} disabled in read-only mode`
                                : `Unquarantine ${q.packageName} ${q.version}`
                            }
                            onClick={() => void handleUnquarantine(q)}
                          >
                            {unqBusy ? 'Removing' : 'Unquarantine'}
                          </button>
                          {q.runId ? (
                            <button type="button" className="btn btn-xs" onClick={() => p.onOpenRun(q.runId!)}>
                              Inspect {q.runId}
                            </button>
                          ) : null}
                        </div>
                      </li>
                    );
                  })}
                </ul>
              </div>
            )}
          </>
        ) : null}
      </div>
    </>
  );
}
