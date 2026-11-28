import {
  computeCachePct,
  formatDuration,
  formatRelativeTime,
  formatUSD,
  isActivePhase,
  type RunQuery,
} from '../api';
import type { Run } from '../types';
import { PhasePill, PRBadge, TierBadge } from './Badges';
import { CancelRunControl } from './CancelRunControl';
import { RunsTableSkeleton } from './Skeletons';

const PHASES = [
  '',
  'Pending',
  'Settling',
  'Running',
  'Verifying',
  'WaitingApproval',
  'Succeeded',
  'Failed',
  'Skipped',
  'Cancelled',
];

const PR_STATES = ['', 'open', 'merged', 'closed', 'skipped', 'failed'];
const SINCE_WINDOWS = [
  { label: 'All time', value: '' },
  { label: 'Last 24h', value: '24h' },
  { label: 'Last 7d', value: '7d' },
  { label: 'Last 30d', value: '30d' },
];

export function RunsExplorerView({
  runs,
  knownPolicies,
  filter,
  loading,
  refreshing,
  error,
  autoRefresh,
  onToggleAutoRefresh,
  onChangeFilter,
  onResetFilter,
  onRefresh,
  onSelectRun,
  onCancelRun,
}: {
  runs: Run[];
  knownPolicies: string[];
  filter: RunQuery;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  autoRefresh: boolean;
  onToggleAutoRefresh: () => void;
  onChangeFilter: (next: RunQuery) => void;
  onResetFilter: () => void;
  onRefresh: () => void;
  onSelectRun: (runId: string) => void;
  onCancelRun: (runId: string) => Promise<void>;
}) {
  const hasActiveRun = runs.some((r) => isActivePhase(r.phase));

  return (
    <div className="stack-md">
      <section className="panel">
        <div className="panel-head">
          <div>
            <div className="row-actions">
              <h2>Runs explorer</h2>
              {refreshing && <span className="sync-pill mono xs">Syncing</span>}
            </div>
            <p className="muted small">Filter stored RemediationRun executions with live SSE refresh.</p>
          </div>
          <div className="row-actions">
            <label className="toggle-label">
              <input
                type="checkbox"
                checked={autoRefresh}
                onChange={onToggleAutoRefresh}
              />
              <span>Live SSE auto-refresh</span>
            </label>
            <button type="button" className="btn btn-ghost btn-xs" onClick={onRefresh}>
              Refresh
            </button>
          </div>
        </div>

        <div className="filter-grid">
          <label className="field">
            <span>Policy</span>
            <input
              list="known-policies"
              type="text"
              placeholder="All policies"
              value={filter.policy ?? ''}
              onChange={(e) => onChangeFilter({ ...filter, policy: e.target.value })}
            />
            <datalist id="known-policies">
              {knownPolicies.map((p) => (
                <option key={p} value={p} />
              ))}
            </datalist>
          </label>

          <label className="field">
            <span>Phase</span>
            <select
              value={filter.phase ?? ''}
              onChange={(e) => onChangeFilter({ ...filter, phase: e.target.value })}
            >
              {PHASES.map((ph) => (
                <option key={ph || 'all'} value={ph}>
                  {ph || 'All phases'}
                </option>
              ))}
            </select>
          </label>

          <label className="field">
            <span>Tier</span>
            <select
              value={filter.tier ?? ''}
              onChange={(e) => onChangeFilter({ ...filter, tier: e.target.value })}
            >
              <option value="">All tiers</option>
              <option value="0">Tier 0 (read-only)</option>
              <option value="1">Tier 1 (sandbox)</option>
            </select>
          </label>

          <label className="field">
            <span>PR state</span>
            <select
              value={filter.prState ?? ''}
              onChange={(e) => onChangeFilter({ ...filter, prState: e.target.value })}
            >
              {PR_STATES.map((st) => (
                <option key={st || 'all'} value={st}>
                  {st || 'All PR states'}
                </option>
              ))}
            </select>
          </label>

          <label className="field">
            <span>Dedupe key</span>
            <input
              type="text"
              placeholder="Exact dedupeKey"
              value={filter.dedupeKey ?? ''}
              onChange={(e) => onChangeFilter({ ...filter, dedupeKey: e.target.value })}
            />
          </label>

          <label className="field">
            <span>Window</span>
            <select
              value={filter.since ?? ''}
              onChange={(e) => onChangeFilter({ ...filter, since: e.target.value })}
            >
              {SINCE_WINDOWS.map((w) => (
                <option key={w.value || 'all'} value={w.value}>
                  {w.label}
                </option>
              ))}
            </select>
          </label>
        </div>

        <div className="filter-footer">
          <span className="muted small mono">
            {loading && runs.length === 0 ? 'Loading runs' : `${runs.length} run(s) matched`}
          </span>
          <button type="button" className="btn btn-ghost btn-xs" onClick={onResetFilter}>
            Reset filters
          </button>
        </div>
      </section>

      {error && (
        <div className="error-banner compact">
          <strong>Failed to load runs:</strong> {error}
        </div>
      )}

      {loading && runs.length === 0 ? (
        <RunsTableSkeleton />
      ) : (
        <section className="panel">
          {runs.length === 0 ? (
            <div className="empty-state">No runs match the active filters.</div>
          ) : (
            <div className="table-wrap">
              <table className="data-table">
                <thead>
                  <tr>
                    <th>Run</th>
                    <th>Policy / Repo</th>
                    <th>Phase</th>
                    <th>Tier</th>
                    <th>Steps</th>
                    <th>Cache</th>
                    <th>Cost</th>
                    <th>PR</th>
                    <th>Duration</th>
                    <th>Started</th>
                    {hasActiveRun && <th>Actions</th>}
                  </tr>
                </thead>
                <tbody>
                  {runs.map((run) => (
                    <tr
                      key={run.id}
                      className="clickable-row"
                      onClick={() => onSelectRun(run.id)}
                    >
                      <td className="mono strong-cell">
                        <div>
                          {run.name}
                          {run.dryRun && <span className="badge badge-amber ml-xs">dryRun</span>}
                        </div>
                        <div className="muted xs">{run.dedupeKey || run.id}</div>
                      </td>
                      <td className="mono">
                        <div>{run.policyName}</div>
                        <div className="muted xs">{run.repoName}</div>
                      </td>
                      <td>
                        <PhasePill phase={run.phase} />
                      </td>
                      <td>
                        <TierBadge tier={run.tier} />
                      </td>
                      <td className="mono">{run.steps}</td>
                      <td className="mono">{computeCachePct(run.inputTokens, run.cachedTokens)}</td>
                      <td className="mono">{formatUSD(run.costUsd)}</td>
                      <td>
                        <PRBadge
                          prNumber={run.prNumber}
                          prUrl={run.prUrl}
                          prState={run.prState}
                          prVerified={run.prVerified}
                        />
                      </td>
                      <td className="mono">{formatDuration(run.startedAt, run.finishedAt)}</td>
                      <td className="muted">{formatRelativeTime(run.startedAt)}</td>
                      {hasActiveRun && (
                        <td>
                          <CancelRunControl
                            runId={run.id}
                            phase={run.phase}
                            compact
                            onCancel={onCancelRun}
                          />
                        </td>
                      )}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      )}
    </div>
  );
}
