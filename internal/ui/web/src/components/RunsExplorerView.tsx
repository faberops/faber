import type { MouseEvent } from 'react';
import {
  computeCachePct,
  computePRRunRoles,
  extractRunApprovalHint,
  extractRunCorrelation,
  formatDuration,
  formatRelativeTime,
  formatTierLabel,
  formatTimestamp,
  formatTriggerSource,
  formatUSD,
  isActivePhase,
  isPlainLeftClick,
  summarizeRunOutcome,
  type RunQuery,
} from '../api';
import type { Run } from '../types';
import { ApprovalProgressBadge, CorrelationBadge, PhaseStatus, PRMeta } from './Badges';
import { CancelRunControl } from './CancelRunControl';
import { IconRefresh } from './Icons';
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
  { label: '24h', value: '24h' },
  { label: '7d', value: '7d' },
  { label: '30d', value: '30d' },
];

export function RunsExplorerView({
  runs,
  knownPolicies,
  filter,
  loading,
  refreshing,
  error,
  autoRefresh,
  uiReadOnly = false,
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
  uiReadOnly?: boolean;
  onToggleAutoRefresh: () => void;
  onChangeFilter: (next: RunQuery) => void;
  onResetFilter: () => void;
  onRefresh: () => void;
  onSelectRun: (runId: string) => void;
  onCancelRun: (runId: string) => Promise<void>;
}) {
  const hasActiveRun = runs.some((r) => isActivePhase(r.phase));
  const waitingApprovalCount = runs.filter((r) => r.phase === 'WaitingApproval').length;
  const showCancelColumn = hasActiveRun && !uiReadOnly;
  const prRoles = computePRRunRoles(runs);
  const hasFilter = Boolean(
    filter.policy ||
      filter.phase ||
      filter.tier ||
      filter.prState ||
      filter.since ||
      filter.dedupeKey,
  );

  const handleRowPointerClick = (e: MouseEvent<HTMLElement>, runId: string) => {
    if (!isPlainLeftClick(e)) return;
    const target = e.target as HTMLElement | null;
    if (target?.closest('a, button, input, select, textarea, summary, [role="button"]')) {
      return;
    }
    const selection = window.getSelection?.()?.toString();
    if (selection && selection.length > 0) return;
    onSelectRun(runId);
  };

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Runs</h1>
            <span className="meta mono">
              {loading && runs.length === 0 ? 'Loading' : `${runs.length}`}
            </span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">Remediation executions with live SSE updates.</p>
        </div>
        <div className="row">
          {(waitingApprovalCount > 0 || filter.phase === 'WaitingApproval') && (
            <button
              type="button"
              className="btn sm"
              aria-pressed={filter.phase === 'WaitingApproval'}
              onClick={() =>
                onChangeFilter({
                  ...filter,
                  phase: filter.phase === 'WaitingApproval' ? '' : 'WaitingApproval',
                })
              }
            >
              <span className="dot dot-wait" aria-hidden="true" />
              <span>
                Waiting approval{waitingApprovalCount > 0 ? ` (${waitingApprovalCount})` : ''}
              </span>
            </button>
          )}
          <button
            type="button"
            className="btn sm"
            aria-pressed={autoRefresh}
            onClick={onToggleAutoRefresh}
          >
            <span className={`dot ${autoRefresh ? 'dot-pass' : 'dot-neutral'}`} aria-hidden="true" />
            <span>Auto-refresh</span>
          </button>
          <button
            type="button"
            className="btn quiet sm"
            onClick={onRefresh}
            disabled={refreshing}
          >
            <IconRefresh size={13} className="icon-sm" />
            <span>Refresh</span>
          </button>
        </div>
      </header>

      <section className="filter-bar" aria-label="Filter runs">
        <label className="filter-field">
          <span className="filter-label">Policy</span>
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

        <label className="filter-field">
          <span className="filter-label">Phase</span>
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

        <label className="filter-field">
          <span className="filter-label">Tier</span>
          <select
            value={filter.tier ?? ''}
            onChange={(e) => onChangeFilter({ ...filter, tier: e.target.value })}
          >
            <option value="">All tiers</option>
            <option value="0">Tier 0 (Read-only)</option>
            <option value="1">Tier 1 (Sandbox)</option>
          </select>
        </label>

        <label className="filter-field">
          <span className="filter-label">PR state</span>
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

        <label className="filter-field">
          <span className="filter-label">Window</span>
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

        <label className="filter-field filter-field-grow">
          <span className="filter-label">Dedupe key</span>
          <input
            type="text"
            placeholder="Exact dedupe key"
            value={filter.dedupeKey ?? ''}
            onChange={(e) => onChangeFilter({ ...filter, dedupeKey: e.target.value })}
          />
        </label>

        <div className="filter-actions">
          <button
            type="button"
            className="btn quiet sm"
            onClick={onResetFilter}
            disabled={!hasFilter}
          >
            Reset
          </button>
        </div>
      </section>

      {error && (
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <span className="body-sm">Failed to load runs: {error}</span>
            <button type="button" className="btn sm" onClick={onRefresh}>
              Retry
            </button>
          </div>
        </div>
      )}

      {loading && runs.length === 0 ? (
        <RunsTableSkeleton />
      ) : (
        <section className="surface-panel surface-panel-flush">
          {runs.length === 0 ? (
            <div className="empty-state-row">
              <p className="empty-copy">
                {hasFilter
                  ? 'No runs match the active filters.'
                  : 'No remediation runs recorded yet.'}
              </p>
              {hasFilter && (
                <button type="button" className="btn quiet sm" onClick={onResetFilter}>
                  Reset filters
                </button>
              )}
            </div>
          ) : (
            <>
              {/* Desktop ruled table */}
              <div className="runs-table-wrap">
                <table className="data-table">
                  <thead>
                    <tr>
                      <th>Run</th>
                      <th>Policy</th>
                      <th>Phase</th>
                      <th>Tier</th>
                      <th className="num">Steps</th>
                      <th className="num">Cache</th>
                      <th className="num">Cost</th>
                      <th>PR</th>
                      <th className="num">Duration</th>
                      <th className="num">Started</th>
                      {showCancelColumn && <th className="num">Action</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {runs.map((run) => {
                      const tierInfo = formatTierLabel(run.tier, run.phase, run.steps);
                      const triggerLabel = formatTriggerSource(run.triggerSource);
                      const outcome = summarizeRunOutcome(run);
                      const correlation = extractRunCorrelation(run);
                      const approvalHint = extractRunApprovalHint(run);
                      const prRole = prRoles.get(run.id);
                      const runHref = `/runs/${encodeURIComponent(run.id)}`;
                      return (
                        <tr
                          key={run.id}
                          className="clickable-row"
                          onClick={(e) => handleRowPointerClick(e, run.id)}
                        >
                          <td>
                            <div className="run-name-cell">
                              <a
                                href={runHref}
                                className="run-row-link run-table-link mono label-strong truncate"
                                title={run.name}
                                onClick={(e) => {
                                  if (isPlainLeftClick(e)) {
                                    e.preventDefault();
                                    onSelectRun(run.id);
                                  }
                                }}
                              >
                                {run.name}
                              </a>
                              {run.dryRun && <span className="subtle-tag">Dry run</span>}
                              {run.triggerOrigin && (
                                <span className="subtle-tag mono">{run.triggerOrigin}</span>
                              )}
                            </div>
                            <div className="meta meta-pairs run-subline">
                              <span className="mono truncate">{run.dedupeKey || run.id}</span>
                              {triggerLabel && <span>{triggerLabel}</span>}
                            </div>
                            {correlation && (
                              <div className="mt-1">
                                <CorrelationBadge correlation={correlation} />
                              </div>
                            )}
                            {outcome && (
                              <div
                                className={`run-outcome-hint run-outcome-${outcome.tone} truncate`}
                                title={outcome.title}
                              >
                                {outcome.text}
                              </div>
                            )}
                          </td>
                          <td>
                            <div className="label-strong">{run.policyName}</div>
                            <div className="meta">{run.repoName}</div>
                          </td>
                          <td>
                            <div className="phase-cell">
                              <PhaseStatus phase={run.phase} />
                              {approvalHint && (
                                <ApprovalProgressBadge
                                  votes={approvalHint.votes}
                                  required={approvalHint.required}
                                />
                              )}
                            </div>
                          </td>
                          <td className="mono meta" title={tierInfo.title}>
                            {tierInfo.label}
                          </td>
                          <td className="mono num">{run.steps}</td>
                          <td className="mono num">
                            {computeCachePct(run.inputTokens, run.cachedTokens)}
                          </td>
                          <td className="mono num">{formatUSD(run.costUsd)}</td>
                          <td>
                            <PRMeta
                              prNumber={run.prNumber}
                              prUrl={run.prUrl}
                              prState={run.prState}
                              prVerified={run.prVerified}
                              prCommitSha={run.prCommitSha}
                              prRole={prRole}
                              compact
                            />
                          </td>
                          <td className="mono num">
                            {formatDuration(run.startedAt, run.finishedAt)}
                          </td>
                          <td className="meta mono num">
                            <time
                              dateTime={run.startedAt}
                              title={formatTimestamp(run.startedAt)}
                            >
                              {formatRelativeTime(run.startedAt)}
                            </time>
                          </td>
                          {showCancelColumn && (
                            <td className="num">
                              <CancelRunControl
                                runId={run.id}
                                phase={run.phase}
                                onCancel={onCancelRun}
                              />
                            </td>
                          )}
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>

              {/* Phone stacked list */}
              <ul className="runs-mobile-list">
                {runs.map((run) => {
                  const tierInfo = formatTierLabel(run.tier, run.phase, run.steps);
                  const triggerLabel = formatTriggerSource(run.triggerSource);
                  const outcome = summarizeRunOutcome(run);
                  const correlation = extractRunCorrelation(run);
                  const approvalHint = extractRunApprovalHint(run);
                  const prRole = prRoles.get(run.id);
                  const runHref = `/runs/${encodeURIComponent(run.id)}`;
                  return (
                    <li key={run.id} className="run-mobile-item">
                      <div
                        className="run-mobile-body"
                        onClick={(e) => handleRowPointerClick(e, run.id)}
                      >
                        <div className="spread">
                          <span className="run-name-cell min-w-0">
                            <a
                              href={runHref}
                              className="run-row-link mono label-strong wrap-anywhere"
                              onClick={(e) => {
                                if (isPlainLeftClick(e)) {
                                  e.preventDefault();
                                  onSelectRun(run.id);
                                }
                              }}
                            >
                              {run.name}
                            </a>
                            {run.dryRun && <span className="subtle-tag">Dry run</span>}
                            {correlation && <CorrelationBadge correlation={correlation} />}
                            {run.triggerOrigin && (
                              <span className="subtle-tag mono">{run.triggerOrigin}</span>
                            )}
                          </span>
                          <div className="phase-cell">
                            <PhaseStatus phase={run.phase} />
                            {approvalHint && (
                              <ApprovalProgressBadge
                                votes={approvalHint.votes}
                                required={approvalHint.required}
                              />
                            )}
                          </div>
                        </div>
                        <div className="meta meta-pairs">
                          <span>{run.policyName}</span>
                          {triggerLabel && <span>{triggerLabel}</span>}
                          <span className="mono" title={tierInfo.title}>
                            {tierInfo.label}
                          </span>
                          <span>{run.repoName}</span>
                          {(run.prNumber || run.prState) && (
                            <PRMeta
                              prNumber={run.prNumber}
                              prUrl={run.prUrl}
                              prState={run.prState}
                              prVerified={run.prVerified}
                              prCommitSha={run.prCommitSha}
                              prRole={prRole}
                            />
                          )}
                        </div>
                        {outcome && (
                          <div
                            className={`run-outcome-hint run-outcome-${outcome.tone} truncate`}
                            title={outcome.title}
                          >
                            {outcome.text}
                          </div>
                        )}
                        <div className="meta mono meta-pairs">
                          <span>{run.steps} steps</span>
                          <span>{computeCachePct(run.inputTokens, run.cachedTokens)} cache</span>
                          <span>{formatUSD(run.costUsd)}</span>
                          <span>{formatDuration(run.startedAt, run.finishedAt)}</span>
                          <time dateTime={run.startedAt} title={formatTimestamp(run.startedAt)}>
                            {formatRelativeTime(run.startedAt)}
                          </time>
                        </div>
                      </div>
                      {!uiReadOnly && isActivePhase(run.phase) && (
                        <div className="run-mobile-actions">
                          <CancelRunControl
                            runId={run.id}
                            phase={run.phase}
                            onCancel={onCancelRun}
                          />
                        </div>
                      )}
                    </li>
                  );
                })}
              </ul>
            </>
          )}
        </section>
      )}
    </div>
  );
}
