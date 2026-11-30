import { useMemo, useState } from 'react';
import {
  classifyApprovalError,
  formatExpiryTime,
  formatRelativeTime,
  formatTierLabel,
  formatTimestamp,
  formatUSD,
  isSafeExternalURL,
  parseFleetClusterSummary,
  parseFleetRunMeta,
  type ClassifiedApprovalError,
  type FleetRunsQuery,
} from '../api';
import type { FleetCluster, FleetCommand, FleetRunSummary } from '../types';
import {
  ApprovalProgressBadge,
  approvalTone,
  CopyButton,
  fleetClusterStatusLabel,
  fleetClusterStatusTone,
  PhaseStatus,
} from './Badges';
import { IconExternal, IconLock, IconRefresh } from './Icons';
import { PoliciesSkeleton, RunsTableSkeleton } from './Skeletons';

const FLEET_PHASES = [
  '',
  'WaitingApproval',
  'Running',
  'Pending',
  'Verifying',
  'Succeeded',
  'Failed',
  'Skipped',
  'Cancelled',
];

const APPROVAL_STATES = [
  { value: '', label: 'All approval states' },
  { value: 'pending', label: 'Pending approval' },
  { value: 'approved', label: 'Approved' },
  { value: 'rejected', label: 'Rejected' },
  { value: 'expired', label: 'Expired' },
];

function fleetRunKey(clusterId: string, runId: string): string {
  return `${clusterId}::${runId}`;
}

function isRunWaitingApproval(run: FleetRunSummary): boolean {
  return (
    run.phase === 'WaitingApproval' ||
    (run.approvalState ?? '').trim().toLowerCase() === 'pending'
  );
}

export function FleetView({
  fleetRole,
  clusters,
  runs,
  filter,
  loading,
  refreshing,
  error,
  uiReadOnly = false,
  onChangeFilter,
  onResetFilter,
  onRefresh,
  onApproveRun,
  onRejectRun,
  onCopied,
}: {
  fleetRole?: string;
  clusters: FleetCluster[];
  runs: FleetRunSummary[];
  filter: FleetRunsQuery;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  uiReadOnly?: boolean;
  onChangeFilter: (next: FleetRunsQuery) => void;
  onResetFilter: () => void;
  onRefresh: () => void;
  onApproveRun: (clusterId: string, runId: string, comment: string) => Promise<FleetCommand>;
  onRejectRun: (clusterId: string, runId: string, comment: string) => Promise<FleetCommand>;
  onCopied: (label: string) => void;
}) {
  const [commentsByKey, setCommentsByKey] = useState<Record<string, string>>({});
  const [submitting, setSubmitting] = useState<{ key: string; action: 'approve' | 'reject' } | null>(
    null,
  );
  const [queuedByKey, setQueuedByKey] = useState<Record<string, FleetCommand>>({});
  const [errorsByKey, setErrorsByKey] = useState<Record<string, ClassifiedApprovalError>>({});

  const clusterDisplayMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const c of clusters) {
      map.set(c.clusterId, c.displayName?.trim() || c.clusterId);
    }
    return map;
  }, [clusters]);

  const knownClusterIds = useMemo(() => {
    const ids = new Set<string>();
    for (const c of clusters) ids.add(c.clusterId);
    for (const r of runs) ids.add(r.clusterId);
    return Array.from(ids).sort();
  }, [clusters, runs]);

  const knownPolicies = useMemo(() => {
    const names = new Set<string>();
    for (const r of runs) {
      if (r.policyName) names.add(r.policyName);
    }
    return Array.from(names).sort();
  }, [runs]);

  const onlineCount = useMemo(
    () => clusters.filter((c) => c.status.toLowerCase() === 'online').length,
    [clusters],
  );
  const staleCount = useMemo(
    () => clusters.filter((c) => c.status.toLowerCase() === 'stale').length,
    [clusters],
  );

  const waitingRuns = useMemo(
    () => runs.filter((r) => isRunWaitingApproval(r)),
    [runs],
  );

  const hasFilter = Boolean(
    filter.cluster || filter.status || filter.approvalState || filter.policy || filter.namespace,
  );

  const handleDecision = async (
    clusterId: string,
    runId: string,
    action: 'approve' | 'reject',
  ) => {
    if (uiReadOnly || submitting !== null) return;
    const key = fleetRunKey(clusterId, runId);
    setSubmitting({ key, action });
    setErrorsByKey((prev) => {
      if (!(key in prev)) return prev;
      const next = { ...prev };
      delete next[key];
      return next;
    });
    try {
      const comment = (commentsByKey[key] ?? '').trim();
      const cmd =
        action === 'approve'
          ? await onApproveRun(clusterId, runId, comment)
          : await onRejectRun(clusterId, runId, comment);
      setQueuedByKey((prev) => ({ ...prev, [key]: cmd }));
      setCommentsByKey((prev) => ({ ...prev, [key]: '' }));
    } catch (err) {
      setErrorsByKey((prev) => ({ ...prev, [key]: classifyApprovalError(err) }));
    } finally {
      setSubmitting(null);
    }
  };

  if (fleetRole && fleetRole !== 'hub') {
    return (
      <div className="page-stack">
        <header className="page-head">
          <div className="stack-xs">
            <h1>Fleet Hub</h1>
            <p className="page-sub">
              Federated spoke cluster health, rolled-up runs, and remote approvals.
            </p>
          </div>
        </header>
        <section className="surface-panel stack-sm">
          <div className="row">
            <span className="status status-neutral">Fleet role: {fleetRole}</span>
          </div>
          <p className="body-sm">
            Fleet Hub endpoints are only active when this controller runs with fleet role set to
            hub.
          </p>
        </section>
      </div>
    );
  }

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Fleet Hub</h1>
            <span className="status status-pass" title="Federated Fleet Hub mode enabled">
              Hub
            </span>
            <span className="meta meta-pairs mono">
              <span>
                {clusters.length} {clusters.length === 1 ? 'cluster' : 'clusters'}
              </span>
              {clusters.length > 0 && (
                <span>
                  {onlineCount} online{staleCount > 0 ? `, ${staleCount} stale` : ''}
                </span>
              )}
            </span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">
            Federated spoke clusters, aggregated runs, and remote approval queue.
          </p>
        </div>
        <div className="row">
          {waitingRuns.length > 0 && (
            <button
              type="button"
              className="btn sm"
              aria-pressed={filter.status === 'WaitingApproval'}
              onClick={() =>
                onChangeFilter({
                  ...filter,
                  status: filter.status === 'WaitingApproval' ? undefined : 'WaitingApproval',
                })
              }
            >
              <span className="dot dot-wait" aria-hidden="true" />
              <span>Waiting approval ({waitingRuns.length})</span>
            </button>
          )}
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

      {error && (
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <span className="body-sm">Failed to load fleet data: {error}</span>
            <button type="button" className="btn sm" onClick={onRefresh}>
              Retry
            </button>
          </div>
        </div>
      )}

      {/* Spoke cluster health cards */}
      <section className="stack-sm" aria-label="Federated spoke clusters">
        <div className="spread">
          <h2 className="eyebrow">Spoke clusters</h2>
          {filter.cluster && (
            <button
              type="button"
              className="btn quiet sm"
              onClick={() => onChangeFilter({ ...filter, cluster: undefined })}
            >
              Clear cluster filter
            </button>
          )}
        </div>

        {loading && clusters.length === 0 ? (
          <PoliciesSkeleton />
        ) : clusters.length === 0 ? (
          <div className="surface-panel">
            <p className="empty-copy">
              No spoke clusters have checked in yet. Configure spokes with fleet role spoke and a
              hub bearer token.
            </p>
          </div>
        ) : (
          <div className="fleet-cluster-grid">
            {clusters.map((cluster) => {
              const summary = parseFleetClusterSummary(cluster.summaryJson);
              const title = cluster.displayName?.trim() || cluster.clusterId;
              const isSelected = filter.cluster === cluster.clusterId;
              const statusTone = fleetClusterStatusTone(cluster.status);
              const statusText = fleetClusterStatusLabel(cluster.status);
              return (
                <article
                  key={cluster.clusterId}
                  className={`surface-panel fleet-cluster-card stack-sm ${
                    isSelected ? 'fleet-cluster-card-selected' : ''
                  }`}
                >
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <div className="row row-snug">
                        <h3 className="fleet-cluster-title truncate" title={title}>
                          {title}
                        </h3>
                        <span
                          className={`status status-${statusTone}`}
                          title={`Spoke cluster status: ${statusText}`}
                        >
                          {statusText}
                        </span>
                        {summary?.paused && (
                          <span
                            className="status status-block"
                            title={summary.pauseReason || 'Spoke automation paused'}
                          >
                            Paused
                          </span>
                        )}
                      </div>
                      <div className="meta meta-pairs mono">
                        <span className="inline-copy-pair">
                          <span className="truncate">{cluster.clusterId}</span>
                          <CopyButton
                            text={cluster.clusterId}
                            label="Copy cluster ID"
                            iconOnly
                            onCopied={onCopied}
                          />
                        </span>
                        {cluster.region && <span>{cluster.region}</span>}
                        {cluster.version && <span>{cluster.version}</span>}
                      </div>
                    </div>
                  </div>

                  {summary && (
                    <div className="fleet-cluster-stats" aria-label={`${title} metrics`}>
                      <div className="fleet-stat">
                        <span className="summary-label">Active</span>
                        <span className="fleet-stat-val mono">{summary.activeRuns ?? 0}</span>
                      </div>
                      <div className="fleet-stat">
                        <span className="summary-label">Approvals</span>
                        <span className="fleet-stat-val mono">
                          {summary.pendingApprovals ?? 0}
                        </span>
                      </div>
                      <div className="fleet-stat">
                        <span className="summary-label">7d runs</span>
                        <span className="fleet-stat-val mono">{summary.runs7d ?? 0}</span>
                      </div>
                      <div className="fleet-stat">
                        <span className="summary-label">7d cost</span>
                        <span className="fleet-stat-val mono">
                          {formatUSD(summary.costUsd7d ?? 0)}
                        </span>
                      </div>
                    </div>
                  )}

                  <div className="spread fleet-cluster-foot">
                    <span className="meta mono">
                      Heartbeat{' '}
                      <time
                        dateTime={cluster.lastHeartbeatAt}
                        title={formatTimestamp(cluster.lastHeartbeatAt)}
                      >
                        {formatRelativeTime(cluster.lastHeartbeatAt)}
                      </time>
                    </span>
                    <button
                      type="button"
                      className={`btn sm ${isSelected ? 'primary' : 'quiet'}`}
                      aria-pressed={isSelected}
                      onClick={() =>
                        onChangeFilter({
                          ...filter,
                          cluster: isSelected ? undefined : cluster.clusterId,
                        })
                      }
                    >
                      {isSelected ? 'Showing runs' : 'Filter runs'}
                    </button>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </section>

      {/* Remote WaitingApproval queue */}
      {waitingRuns.length > 0 && (
        <section className="surface-panel stack-md" aria-label="Pending remote approvals">
          <div className="panel-head">
            <div className="row row-snug">
              <h2>Waiting approval queue</h2>
              <span className="status status-wait">{waitingRuns.length} pending</span>
            </div>
            {uiReadOnly && (
              <span className="meta row row-tight">
                <IconLock size={12} className="icon-xs" />
                <span>Read-only mode active</span>
              </span>
            )}
          </div>

          <div className="stack-sm">
            {waitingRuns.map((run) => {
              const key = fleetRunKey(run.clusterId, run.runId);
              const meta = parseFleetRunMeta(run.summaryJson);
              const tierInfo = formatTierLabel(run.tier, run.phase);
              const clusterName = clusterDisplayMap.get(run.clusterId) ?? run.clusterId;
              const isBusy = submitting?.key === key;
              const queued = queuedByKey[key];
              const rowErr = errorsByKey[key];
              const commentValue = commentsByKey[key] ?? '';
              const showQuorum =
                meta?.requiredApprovals !== undefined && meta.requiredApprovals > 1;
              return (
                <div key={key} className="decision fleet-approval-card">
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <div className="row row-snug">
                        <span className="subtle-tag subtle-tag-accent mono">{clusterName}</span>
                        <strong className="label-strong wrap-anywhere">
                          {meta?.name || run.policyName}
                        </strong>
                        <PhaseStatus phase={run.phase} />
                        {showQuorum && (
                          <ApprovalProgressBadge
                            votes={meta?.approvalsCount ?? 0}
                            required={meta?.requiredApprovals ?? 1}
                          />
                        )}
                      </div>
                      <div className="meta meta-pairs">
                        <span>{run.policyName}</span>
                        <span className="mono">{run.namespace}</span>
                        {meta?.repoName && <span>{meta.repoName}</span>}
                        <span className="mono" title={tierInfo.title}>
                          {tierInfo.label}
                        </span>
                        <span className="mono">{formatUSD(run.costUsd)}</span>
                        <span className="inline-copy-pair mono">
                          <span title={run.runId}>{run.runId.slice(0, 8)}</span>
                          <CopyButton
                            text={run.runId}
                            label="Copy run ID"
                            iconOnly
                            onCopied={onCopied}
                          />
                        </span>
                        {isSafeExternalURL(run.prUrl) && (
                          <a
                            href={run.prUrl}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="pr-link mono"
                          >
                            PR
                            <IconExternal size={12} className="icon-xs" />
                          </a>
                        )}
                      </div>
                    </div>
                    <div className="stack-xs fleet-approval-times">
                      <span className="meta mono">
                        Started{' '}
                        <time dateTime={run.startedAt} title={formatTimestamp(run.startedAt)}>
                          {formatRelativeTime(run.startedAt)}
                        </time>
                      </span>
                      {meta?.expiresAt && (
                        <span className="meta mono">
                          Expires{' '}
                          <time dateTime={meta.expiresAt} title={formatTimestamp(meta.expiresAt)}>
                            {formatExpiryTime(meta.expiresAt)}
                          </time>
                        </span>
                      )}
                    </div>
                  </div>

                  {rowErr && (
                    <div
                      className={`callout ${rowErr.tone === 'warn' ? 'callout-warn' : 'callout-error'}`}
                      role="alert"
                    >
                      <div className="stack-xs">
                        <strong className="label-xs-strong">{rowErr.title}</strong>
                        <p className="body-sm">{rowErr.message}</p>
                        {rowErr.guidance && <p className="meta">{rowErr.guidance}</p>}
                      </div>
                    </div>
                  )}

                  {queued ? (
                    <div className="callout callout-pass" role="status" aria-live="polite">
                      <div className="spread">
                        <span className="body-sm">
                          Remote <strong className="mono">{queued.action}</strong> command queued
                          for <span className="mono">{clusterName}</span>. Spoke will apply it on
                          its next heartbeat.
                        </span>
                        <span className="subtle-tag mono">cmd {queued.id.slice(0, 8)}</span>
                      </div>
                    </div>
                  ) : uiReadOnly ? (
                    <p className="meta">
                      Read-only mode is active. Approve or reject spoke runs from faberctl or the
                      API.
                    </p>
                  ) : (
                    <div className="fleet-approval-controls">
                      <label className="form-field fleet-comment-field">
                        <span className="sr-only">
                          Review comment for {run.policyName} on {clusterName}
                        </span>
                        <input
                          type="text"
                          placeholder="Optional review comment or rejection reason"
                          value={commentValue}
                          disabled={isBusy}
                          onChange={(e) =>
                            setCommentsByKey((prev) => ({ ...prev, [key]: e.target.value }))
                          }
                        />
                      </label>
                      <div className="row fleet-approval-actions">
                        <button
                          type="button"
                          className="btn primary sm"
                          disabled={submitting !== null}
                          onClick={() => void handleDecision(run.clusterId, run.runId, 'approve')}
                        >
                          {isBusy && submitting?.action === 'approve'
                            ? 'Queuing'
                            : 'Approve'}
                        </button>
                        <button
                          type="button"
                          className="btn sm"
                          disabled={submitting !== null}
                          onClick={() => void handleDecision(run.clusterId, run.runId, 'reject')}
                        >
                          {isBusy && submitting?.action === 'reject'
                            ? 'Queuing'
                            : 'Reject'}
                        </button>
                      </div>
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        </section>
      )}

      {/* Aggregated Fleet Runs */}
      <section className="stack-sm" aria-label="Aggregated fleet runs">
        <div className="spread">
          <div className="row row-snug">
            <h2 className="eyebrow">Aggregated runs</h2>
            <span className="meta mono">{runs.length}</span>
          </div>
        </div>

        <section className="filter-bar" aria-label="Filter fleet runs">
          <label className="filter-field">
            <span className="filter-label">Cluster</span>
            <select
              value={filter.cluster ?? ''}
              onChange={(e) =>
                onChangeFilter({ ...filter, cluster: e.target.value || undefined })
              }
            >
              <option value="">All clusters</option>
              {knownClusterIds.map((id) => (
                <option key={id} value={id}>
                  {clusterDisplayMap.get(id) ?? id}
                </option>
              ))}
            </select>
          </label>

          <label className="filter-field">
            <span className="filter-label">Status</span>
            <select
              value={filter.status ?? ''}
              onChange={(e) =>
                onChangeFilter({ ...filter, status: e.target.value || undefined })
              }
            >
              {FLEET_PHASES.map((ph) => (
                <option key={ph || 'all'} value={ph}>
                  {ph || 'All statuses'}
                </option>
              ))}
            </select>
          </label>

          <label className="filter-field">
            <span className="filter-label">Approval</span>
            <select
              value={filter.approvalState ?? ''}
              onChange={(e) =>
                onChangeFilter({ ...filter, approvalState: e.target.value || undefined })
              }
            >
              {APPROVAL_STATES.map((opt) => (
                <option key={opt.value || 'all'} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="filter-field filter-field-grow">
            <span className="filter-label">Policy</span>
            <input
              list="fleet-known-policies"
              type="text"
              placeholder="All policies"
              value={filter.policy ?? ''}
              onChange={(e) =>
                onChangeFilter({ ...filter, policy: e.target.value || undefined })
              }
            />
            <datalist id="fleet-known-policies">
              {knownPolicies.map((p) => (
                <option key={p} value={p} />
              ))}
            </datalist>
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

        {loading && runs.length === 0 ? (
          <RunsTableSkeleton />
        ) : (
          <section className="surface-panel surface-panel-flush">
            {runs.length === 0 ? (
              <div className="empty-state-row">
                <p className="empty-copy">
                  {hasFilter
                    ? 'No fleet runs match the active filters.'
                    : 'No runs reported by spoke clusters yet.'}
                </p>
                {hasFilter && (
                  <button type="button" className="btn quiet sm" onClick={onResetFilter}>
                    Reset filters
                  </button>
                )}
              </div>
            ) : (
              <>
                <div className="runs-table-wrap">
                  <table className="data-table">
                    <thead>
                      <tr>
                        <th>Cluster</th>
                        <th>Policy &amp; run</th>
                        <th>Phase</th>
                        <th>Approval</th>
                        <th>Tier</th>
                        <th className="num">Cost</th>
                        <th>PR</th>
                        <th className="num">Started</th>
                        {!uiReadOnly && waitingRuns.length > 0 && (
                          <th className="num">Action</th>
                        )}
                      </tr>
                    </thead>
                    <tbody>
                      {runs.map((run) => {
                        const key = fleetRunKey(run.clusterId, run.runId);
                        const meta = parseFleetRunMeta(run.summaryJson);
                        const tierInfo = formatTierLabel(run.tier, run.phase);
                        const clusterName = clusterDisplayMap.get(run.clusterId) ?? run.clusterId;
                        const awaiting = isRunWaitingApproval(run);
                        const queued = queuedByKey[key];
                        const isBusy = submitting?.key === key;
                        return (
                          <tr key={key}>
                            <td>
                              <span className="subtle-tag mono">{clusterName}</span>
                              {clusterName !== run.clusterId && (
                                <div className="meta mono">{run.clusterId}</div>
                              )}
                            </td>
                            <td>
                              <div className="label-strong">{run.policyName}</div>
                              <div className="meta meta-pairs mono">
                                <span>{run.namespace}</span>
                                <span className="inline-copy-pair">
                                  <span title={run.runId}>{meta?.name || run.runId.slice(0, 8)}</span>
                                  <CopyButton
                                    text={run.runId}
                                    label="Copy run ID"
                                    iconOnly
                                    onCopied={onCopied}
                                  />
                                </span>
                              </div>
                            </td>
                            <td>
                              <PhaseStatus phase={run.phase} />
                            </td>
                            <td>
                              <div className="phase-cell">
                                {run.approvalState ? (
                                  <span className={`status status-${approvalTone(run.approvalState)}`}>
                                    {run.approvalState}
                                  </span>
                                ) : (
                                  <span className="meta">None</span>
                                )}
                                {meta?.requiredApprovals !== undefined &&
                                  meta.requiredApprovals > 1 && (
                                    <ApprovalProgressBadge
                                      votes={meta.approvalsCount ?? 0}
                                      required={meta.requiredApprovals}
                                    />
                                  )}
                              </div>
                            </td>
                            <td className="mono meta" title={tierInfo.title}>
                              {tierInfo.label}
                            </td>
                            <td className="mono num">{formatUSD(run.costUsd)}</td>
                            <td>
                              {isSafeExternalURL(run.prUrl) ? (
                                <a
                                  href={run.prUrl}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  className="pr-link mono"
                                >
                                  Open PR
                                  <IconExternal size={12} className="icon-xs" />
                                </a>
                              ) : (
                                <span className="meta">None</span>
                              )}
                            </td>
                            <td className="meta mono num">
                              <time
                                dateTime={run.startedAt}
                                title={formatTimestamp(run.startedAt)}
                              >
                                {formatRelativeTime(run.startedAt)}
                              </time>
                            </td>
                            {!uiReadOnly && waitingRuns.length > 0 && (
                              <td className="num">
                                {queued ? (
                                  <span
                                    className="status status-pass"
                                    title={`Command ${queued.id} queued`}
                                  >
                                    Queued {queued.action}
                                  </span>
                                ) : awaiting ? (
                                  <div className="row row-tight fleet-table-actions">
                                    <button
                                      type="button"
                                      className="btn primary sm"
                                      disabled={submitting !== null}
                                      onClick={() =>
                                        void handleDecision(run.clusterId, run.runId, 'approve')
                                      }
                                    >
                                      {isBusy && submitting?.action === 'approve'
                                        ? 'Queuing'
                                        : 'Approve'}
                                    </button>
                                    <button
                                      type="button"
                                      className="btn sm"
                                      disabled={submitting !== null}
                                      onClick={() =>
                                        void handleDecision(run.clusterId, run.runId, 'reject')
                                      }
                                    >
                                      {isBusy && submitting?.action === 'reject'
                                        ? 'Queuing'
                                        : 'Reject'}
                                    </button>
                                  </div>
                                ) : (
                                  <span className="meta">n/a</span>
                                )}
                              </td>
                            )}
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>

                <ul className="runs-mobile-list">
                  {runs.map((run) => {
                    const key = fleetRunKey(run.clusterId, run.runId);
                    const meta = parseFleetRunMeta(run.summaryJson);
                    const tierInfo = formatTierLabel(run.tier, run.phase);
                    const clusterName = clusterDisplayMap.get(run.clusterId) ?? run.clusterId;
                    const awaiting = isRunWaitingApproval(run);
                    const queued = queuedByKey[key];
                    const isBusy = submitting?.key === key;
                    return (
                      <li key={key} className="run-mobile-item">
                        <div className="stack-xs">
                          <div className="spread">
                            <div className="row row-snug min-w-0">
                              <span className="subtle-tag mono">{clusterName}</span>
                              <span className="label-strong wrap-anywhere">{run.policyName}</span>
                            </div>
                            <PhaseStatus phase={run.phase} />
                          </div>
                          <div className="meta meta-pairs mono">
                            <span>{run.namespace}</span>
                            <span>{meta?.name || run.runId.slice(0, 8)}</span>
                            <span title={tierInfo.title}>{tierInfo.label}</span>
                            <span>{formatUSD(run.costUsd)}</span>
                            <time
                              dateTime={run.startedAt}
                              title={formatTimestamp(run.startedAt)}
                            >
                              {formatRelativeTime(run.startedAt)}
                            </time>
                          </div>
                          {(run.approvalState || isSafeExternalURL(run.prUrl)) && (
                            <div className="row row-snug">
                              {run.approvalState && (
                                <span
                                  className={`status status-${approvalTone(run.approvalState)}`}
                                >
                                  {run.approvalState}
                                </span>
                              )}
                              {meta?.requiredApprovals !== undefined &&
                                meta.requiredApprovals > 1 && (
                                  <ApprovalProgressBadge
                                    votes={meta.approvalsCount ?? 0}
                                    required={meta.requiredApprovals}
                                  />
                                )}
                              {isSafeExternalURL(run.prUrl) && (
                                <a
                                  href={run.prUrl}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  className="pr-link mono"
                                >
                                  Open PR
                                  <IconExternal size={12} className="icon-xs" />
                                </a>
                              )}
                            </div>
                          )}
                        </div>
                        {!uiReadOnly && awaiting && (
                          <div className="run-mobile-actions">
                            {queued ? (
                              <span className="status status-pass">
                                Queued {queued.action}
                              </span>
                            ) : (
                              <div className="row row-tight">
                                <button
                                  type="button"
                                  className="btn primary sm"
                                  disabled={submitting !== null}
                                  onClick={() =>
                                    void handleDecision(run.clusterId, run.runId, 'approve')
                                  }
                                >
                                  {isBusy && submitting?.action === 'approve'
                                    ? 'Queuing'
                                    : 'Approve'}
                                </button>
                                <button
                                  type="button"
                                  className="btn sm"
                                  disabled={submitting !== null}
                                  onClick={() =>
                                    void handleDecision(run.clusterId, run.runId, 'reject')
                                  }
                                >
                                  {isBusy && submitting?.action === 'reject'
                                    ? 'Queuing'
                                    : 'Reject'}
                                </button>
                              </div>
                            )}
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
      </section>
    </div>
  );
}
