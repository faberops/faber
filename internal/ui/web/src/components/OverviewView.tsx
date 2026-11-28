import {
  formatInt,
  formatPct,
  formatRelativeTime,
  formatUSD,
} from '../api';
import type { OverviewStats, Run } from '../types';
import { PhaseStatus, PRMeta, phaseTone, StatusDot } from './Badges';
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
  onNavigatePolicies,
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
  onNavigatePolicies: () => void;
}) {
  if (loading && !overview) {
    return <OverviewSkeleton />;
  }

  if (error && !overview) {
    return (
      <div className="page-stack">
        <div className="callout callout-error">
          <strong>Overview unavailable</strong>
          <p className="body-sm">{error}</p>
        </div>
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
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Overview</h1>
            {refreshing && <span className="meta">Syncing</span>}
          </div>
          <p className="page-sub">Fleet activity, policy health, and 30-day spend.</p>
        </div>
      </header>

      {error && (
        <div className="callout callout-error">
          <span className="body-sm">Refresh warning: {error}</span>
        </div>
      )}

      <section className="metric-strip" aria-label="Fleet summary">
        <div className="metric-cell">
          <span className="metric-label">Active runs</span>
          <span className="metric-value mono">{formatInt(stats?.activeRuns ?? 0)}</span>
          <span className="metric-sub mono">
            T0 {activeT0} · T1 {activeT1}
          </span>
        </div>

        <div className="metric-cell">
          <span className="metric-label">30d runs</span>
          <span className="metric-value mono">{formatInt(total30d)}</span>
          <span className="metric-sub">
            <span className="mono">{formatPct(successRate30d)}</span> pass ·{' '}
            <span className="mono">{formatInt(stats?.runs7d.total ?? 0)}</span> in 7d
          </span>
        </div>

        <div className="metric-cell">
          <span className="metric-label">Pull requests</span>
          <span className="metric-value mono">{formatInt(stats?.prs.opened ?? 0)}</span>
          <span className="metric-sub mono">
            {stats?.prs.merged ?? 0} merged · {stats?.prs.open ?? 0} open ·{' '}
            {stats?.prs.verified ?? 0} verified
          </span>
        </div>

        <div className="metric-cell">
          <span className="metric-label">30d spend</span>
          <span className="metric-value mono">{formatUSD(stats?.runs30d.costUsd ?? stats?.totalCostUsd ?? 0)}</span>
          <span className="metric-sub">
            Cache hit <span className="mono">{formatPct(stats?.cacheHitRatio ?? 0)}</span>
          </span>
        </div>
      </section>

      {(stats?.policyDenialsTotal ?? 0) > 0 && (
        <div className="callout callout-error" role="status">
          <div className="spread">
            <span className="label-strong">
              {formatInt(stats?.policyDenialsTotal ?? 0)} diff gate{' '}
              {(stats?.policyDenialsTotal ?? 0) === 1 ? 'denial' : 'denials'}
            </span>
            <span className="meta mono">
              {denialEntries.map(([reason, count]) => `${reason} ${count}`).join(' · ')}
            </span>
          </div>
        </div>
      )}

      <section className="surface-panel">
        <div className="panel-head">
          <h2>Recent activity</h2>
          <button type="button" className="btn quiet sm" onClick={onNavigateRuns}>
            All runs
          </button>
        </div>

        {recentRuns.length === 0 ? (
          <p className="empty-copy">No remediation runs recorded yet.</p>
        ) : (
          <ul className="ruled-list">
            {recentRuns.map((run) => (
              <li key={run.id} className="ruled-row-wrap">
                <button
                  type="button"
                  className="ruled-row-btn activity-row"
                  onClick={() => onSelectRun(run.id)}
                >
                  <span className="activity-time mono meta">
                    {formatRelativeTime(run.startedAt)}
                  </span>
                  <span className="activity-main">
                    <span className="activity-title">
                      <span className="mono">{run.name}</span>
                      {run.dryRun && <span className="subtle-tag">Dry run</span>}
                    </span>
                    <span className="activity-meta meta meta-pairs">
                      <span>{run.policyName}</span>
                      <span className="mono">T{run.tier}</span>
                      {run.prNumber ? (
                        <span className="mono">
                          PR #{run.prNumber}
                          {run.prState ? ` ${run.prState}` : ''}
                        </span>
                      ) : null}
                      {run.dedupeKey ? <span className="mono">{run.dedupeKey}</span> : null}
                    </span>
                  </span>
                  <span className="activity-end">
                    <PhaseStatus phase={run.phase} />
                  </span>
                </button>
              </li>
            ))}
          </ul>
        )}
      </section>

      <section className="surface-panel">
        <div className="panel-head">
          <div className="row">
            <h2>Policies</h2>
            <span className="meta mono">{stats?.policies.length ?? 0}</span>
          </div>
          <button type="button" className="btn quiet sm" onClick={onNavigatePolicies}>
            Configure
          </button>
        </div>

        {!stats || stats.policies.length === 0 ? (
          <p className="empty-copy">
            No policies recorded yet. Create a MaintenancePolicy CR or trigger a run.
          </p>
        ) : (
          <ul className="ruled-list">
            {stats.policies.map((p) => {
              const rate = p.runs30d > 0 ? p.succeeded30d / p.runs30d : 0;
              return (
                <li key={p.policyName} className="ruled-row policy-summary-row">
                  <button
                    type="button"
                    className="policy-summary-link"
                    onClick={() => onFilterPolicy(p.policyName)}
                  >
                    <StatusDot tone={phaseTone(p.lastPhase)} title={p.lastPhase || 'Idle'} />
                    <span className="policy-summary-name">
                      <span className="label-strong">{p.policyName}</span>
                      <span className="meta">{p.repoName || 'Unassigned repository'}</span>
                    </span>
                  </button>

                  <div className="policy-summary-metrics meta mono">
                    <span>{p.runs30d} runs</span>
                    <span>{formatPct(rate)} pass</span>
                    <span>{formatUSD(p.costUsd30d)}</span>
                    {p.prsOpened > 0 && (
                      <span>
                        <PRMeta
                          prNumber={undefined}
                          prState={`${p.prsMerged}/${p.prsOpened} PRs`}
                        />
                      </span>
                    )}
                    {p.policyDenials > 0 && (
                      <span className="text-blocked">{p.policyDenials} denied</span>
                    )}
                  </div>

                  <div className="policy-summary-action">
                    <button
                      type="button"
                      className="btn sm"
                      onClick={() => onTriggerPolicy(p.policyName)}
                    >
                      Run
                    </button>
                  </div>
                </li>
              );
            })}
          </ul>
        )}
      </section>
    </div>
  );
}
