import {
  computeCachePct,
  formatDuration,
  formatInt,
  formatPct,
  formatRelativeTime,
  formatUSD,
} from '../api';
import type { OverviewStats, Run } from '../types';
import { PhasePill, PRBadge, TierBadge } from './Badges';
import { OverviewSkeleton } from './Skeletons';

export function OverviewView({
  overview,
  recentRuns,
  loading,
  refreshing,
  error,
  onSelectRun,
  onFilterPolicy,
  onTriggerPolicy,
  onNavigateRuns,
}: {
  overview: OverviewStats | null;
  recentRuns: Run[];
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  onSelectRun: (runId: string) => void;
  onFilterPolicy: (policyName: string) => void;
  onTriggerPolicy: (policyName: string) => void;
  onNavigateRuns: () => void;
}) {
  if (loading && !overview) {
    return <OverviewSkeleton />;
  }

  if (error && !overview) {
    return (
      <div className="panel error-banner">
        <strong>Overview unavailable</strong>
        <p>{error}</p>
      </div>
    );
  }

  const stats = overview;
  const activeT0 = stats?.activeByTier?.['0'] ?? 0;
  const activeT1 = stats?.activeByTier?.['1'] ?? 0;
  const denialEntries = Object.entries(stats?.policyDenials ?? {}).sort((a, b) => b[1] - a[1]);

  const success30d = stats?.runs30d.byPhase?.Succeeded ?? 0;
  const total30d = stats?.runs30d.total ?? 0;
  const successRate30d = total30d > 0 ? success30d / total30d : 0;

  return (
    <div className="stack-lg">
      {error && (
        <div className="error-banner compact">
          <span>Refresh warning: {error}</span>
        </div>
      )}

      <section className="kpi-grid">
        <div className="kpi-card">
          <div className="kpi-label">Active runs</div>
          <div className="kpi-value mono">{formatInt(stats?.activeRuns ?? 0)}</div>
          <div className="kpi-sub mono">
            T0 {activeT0} / T1 {activeT1}
          </div>
        </div>

        <div className="kpi-card">
          <div className="kpi-label">Runs (7d / 30d)</div>
          <div className="kpi-value mono">
            {formatInt(stats?.runs7d.total ?? 0)}{' '}
            <span className="kpi-dim">/ {formatInt(total30d)}</span>
          </div>
          <div className="kpi-sub">30d success {formatPct(successRate30d)}</div>
        </div>

        <div className="kpi-card">
          <div className="kpi-label">Pull requests</div>
          <div className="kpi-value mono">
            {formatInt(stats?.prs.opened ?? 0)}
            <span className="kpi-dim"> opened</span>
          </div>
          <div className="kpi-sub mono">
            {stats?.prs.merged ?? 0} merged, {stats?.prs.closed ?? 0} closed,{' '}
            {stats?.prs.verified ?? 0} verified
          </div>
        </div>

        <div className="kpi-card">
          <div className="kpi-label">USD spend</div>
          <div className="kpi-value mono">{formatUSD(stats?.totalCostUsd ?? 0)}</div>
          <div className="kpi-sub mono">
            7d {formatUSD(stats?.runs7d.costUsd ?? 0)} / 30d{' '}
            {formatUSD(stats?.runs30d.costUsd ?? 0)}
          </div>
        </div>

        <div className="kpi-card">
          <div className="kpi-label">Prompt cache hit</div>
          <div className="kpi-value mono">{formatPct(stats?.cacheHitRatio ?? 0)}</div>
          <div className="kpi-sub mono">
            {formatInt(stats?.totalCachedTokens ?? 0)} / {formatInt(stats?.totalInputTokens ?? 0)}{' '}
            tok
          </div>
        </div>

        <div className="kpi-card">
          <div className="kpi-label">Policy denials</div>
          <div
            className={`kpi-value mono ${(stats?.policyDenialsTotal ?? 0) > 0 ? 'text-rose' : ''}`}
          >
            {formatInt(stats?.policyDenialsTotal ?? 0)}
          </div>
          <div className="kpi-sub">
            {denialEntries.length > 0
              ? denialEntries
                  .slice(0, 2)
                  .map(([k, v]) => `${k}: ${v}`)
                  .join(', ')
              : 'All diff gates clear'}
          </div>
        </div>
      </section>

      {denialEntries.length > 0 && (
        <section className="panel">
          <div className="panel-head">
            <h2>Diff gate denials by reason</h2>
            <span className="muted mono">{stats?.policyDenialsTotal ?? 0} total</span>
          </div>
          <div className="chip-row">
            {denialEntries.map(([reason, count]) => (
              <span key={reason} className="pill pill-rose mono">
                {reason}: {count}
              </span>
            ))}
          </div>
        </section>
      )}

      <section className="stack-sm">
        <div className="section-head">
          <div className="row-actions">
            <h2>Policy health</h2>
            {refreshing && <span className="sync-pill mono xs">Syncing</span>}
          </div>
          <span className="muted">{stats?.policies.length ?? 0} policies</span>
        </div>

        {!stats || stats.policies.length === 0 ? (
          <div className="panel empty-state">
            No policies recorded yet. Create a MaintenancePolicy CR or run a trigger to populate
            metrics.
          </div>
        ) : (
          <div className="policy-health-grid">
            {stats.policies.map((p) => {
              const rate = p.runs30d > 0 ? p.succeeded30d / p.runs30d : 0;
              return (
                <article
                  key={p.policyName}
                  className="policy-card"
                  role="button"
                  tabIndex={0}
                  onClick={() => onFilterPolicy(p.policyName)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' || e.key === ' ') {
                      e.preventDefault();
                      onFilterPolicy(p.policyName);
                    }
                  }}
                >
                  <div className="policy-card-head">
                    <div className="min-w-0">
                      <div className="policy-title mono">{p.policyName}</div>
                      <div className="muted small">{p.repoName || 'unassigned repository'}</div>
                    </div>
                    <div className="row-actions">
                      {p.lastPhase ? (
                        <PhasePill phase={p.lastPhase} />
                      ) : (
                        <span className="pill pill-slate">Idle</span>
                      )}
                      <button
                        type="button"
                        className="btn btn-primary btn-xs"
                        onClick={(e) => {
                          e.stopPropagation();
                          onTriggerPolicy(p.policyName);
                        }}
                      >
                        Run
                      </button>
                    </div>
                  </div>

                  <div className="policy-metrics-grid">
                    <div>
                      <span className="metric-key">7d / 30d</span>
                      <span className="metric-val mono">
                        {p.runs7d} / {p.runs30d}
                      </span>
                    </div>
                    <div>
                      <span className="metric-key">30d pass</span>
                      <span className="metric-val mono">{formatPct(rate)}</span>
                    </div>
                    <div>
                      <span className="metric-key">30d spend</span>
                      <span className="metric-val mono">{formatUSD(p.costUsd30d)}</span>
                    </div>
                    <div>
                      <span className="metric-key">Cache hit</span>
                      <span className="metric-val mono">{formatPct(p.cacheHitRatio)}</span>
                    </div>
                  </div>

                  <div className="policy-card-foot">
                    <span className="mono small">
                      PRs: {p.prsOpened} opened, {p.prsMerged} merged, {p.prsVerified} verified
                    </span>
                    <span className="muted small">
                      {p.policyDenials > 0 && (
                        <span className="text-rose mono">{p.policyDenials} denied </span>
                      )}
                      {formatRelativeTime(p.lastRunAt)}
                    </span>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </section>

      <section className="panel">
        <div className="panel-head">
          <h2>Recent runs</h2>
          <button type="button" className="btn btn-ghost btn-xs" onClick={onNavigateRuns}>
            Explore all runs
          </button>
        </div>

        {recentRuns.length === 0 ? (
          <div className="empty-state">No remediation runs recorded yet.</div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Run</th>
                  <th>Policy</th>
                  <th>Phase</th>
                  <th>Tier</th>
                  <th>Steps</th>
                  <th>Cache</th>
                  <th>Cost</th>
                  <th>PR</th>
                  <th>Duration</th>
                  <th>Started</th>
                </tr>
              </thead>
              <tbody>
                {recentRuns.map((run) => (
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
                      {run.dedupeKey && <div className="muted xs">{run.dedupeKey}</div>}
                    </td>
                    <td className="mono">{run.policyName}</td>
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
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}
