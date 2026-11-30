import {
  computePRRunRoles,
  extractRunCorrelation,
  formatInt,
  formatPassRate,
  formatPct,
  formatRelativeTime,
  formatTierLabel,
  formatTimestamp,
  formatTriggerSource,
  formatUSD,
  isPlainLeftClick,
  summarizeRunOutcome,
} from '../api';
import type { OverviewStats, PolicySummary, Run, ShadowScorecard } from '../types';
import { CorrelationBadge, PhaseStatus, phaseTone, StatusDot } from './Badges';
import { OverviewSkeleton } from './Skeletons';

export function OverviewView({
  overview,
  scorecard,
  recentRuns,
  loading,
  refreshing,
  error,
  uiReadOnly = false,
  onRefresh,
  onSelectRun,
  onFilterPolicy,
  onTriggerPolicy,
  onNavigateRuns,
  onNavigatePolicies,
  onNavigateActionProfiles,
}: {
  overview: OverviewStats | null;
  scorecard: ShadowScorecard | null;
  recentRuns: Run[];
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  uiReadOnly?: boolean;
  onRefresh: () => void;
  onSelectRun: (runId: string) => void;
  onFilterPolicy: (policyName: string) => void;
  onTriggerPolicy: (policyName: string) => void;
  onNavigateRuns: () => void;
  onNavigatePolicies: () => void;
  onNavigateActionProfiles: () => void;
}) {
  if (loading && !overview) {
    return <OverviewSkeleton />;
  }

  if (error && !overview) {
    return (
      <div className="page-stack">
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <div className="stack-xs">
              <strong>Overview unavailable</strong>
              <p className="body-sm">{error}</p>
            </div>
            <button type="button" className="btn sm" onClick={onRefresh}>
              Retry
            </button>
          </div>
        </div>
      </div>
    );
  }

  const stats = overview;
  const activeT0 = stats?.activeByTier?.['0'] ?? 0;
  const activeT1 = stats?.activeByTier?.['1'] ?? 0;
  const denialEntries = Object.entries(stats?.policyDenials ?? {}).sort((a, b) => b[1] - a[1]);

  const success30d = stats?.runs30d.byPhase?.Succeeded ?? 0;
  const failed30d = stats?.runs30d.byPhase?.Failed ?? 0;
  const skipped30d = stats?.runs30d.byPhase?.Skipped ?? 0;
  const total30d = stats?.runs30d.total ?? 0;
  const passRateLabel = formatPassRate(success30d, failed30d);

  const prRoles = computePRRunRoles(recentRuns);
  const activePolicies = (stats?.policies ?? []).filter((p) => p.configured !== false);
  const retiredPolicies = (stats?.policies ?? []).filter((p) => p.configured === false);

  const renderPolicyRow = (p: PolicySummary, retired: boolean) => {
    const rateLabel = formatPassRate(p.succeeded30d, p.failed30d);
    const rateTitle = `Succeeded (${p.succeeded30d}) vs Failed (${p.failed30d}) in 30d, excluding ${p.skipped30d} skipped`;
    const dotTone = p.suspended || retired ? 'neutral' : phaseTone(p.lastPhase);
    const dotTitle = retired
      ? 'Policy removed from cluster (historical runs retained)'
      : p.suspended
        ? 'Suspended'
        : p.lastPhase || 'Idle';
    const policyRunsHref = `/runs?policy=${encodeURIComponent(p.policyName)}`;
    return (
      <li key={p.policyName} className="ruled-row policy-summary-row">
        <a
          href={policyRunsHref}
          className="policy-summary-link"
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              onFilterPolicy(p.policyName);
            }
          }}
        >
          <StatusDot tone={dotTone} title={dotTitle} />
          <span className="policy-summary-name">
            <span className="row row-snug">
              <span className="label-strong wrap-anywhere">{p.policyName}</span>
              {p.suspended && !retired && <span className="subtle-tag">Suspended</span>}
              {retired && <span className="subtle-tag">Retired</span>}
            </span>
            <span className="meta truncate">{p.repoName || 'Unassigned repository'}</span>
          </span>
          <span className="sr-only"> ({dotTitle})</span>
        </a>

        <div className="policy-summary-metrics meta mono">
          <span>{p.runs30d} runs</span>
          <span title={rateTitle}>
            {rateLabel === 'n/a' ? 'no executed runs' : `${rateLabel} pass`}
          </span>
          {p.skipped30d > 0 && (
            <span title="Skipped before LLM or sandbox execution">{p.skipped30d} skip</span>
          )}
          <span>{formatUSD(p.costUsd30d)}</span>
          {p.prsOpened > 0 && (
            <span title="Distinct pull requests merged out of distinct pull requests opened">
              {p.prsMerged}/{p.prsOpened} PRs
            </span>
          )}
          {p.policyDenials > 0 && (
            <span className="text-blocked" title="Diff policy gate rejections">
              {p.policyDenials} denied
            </span>
          )}
        </div>

        <div className="policy-summary-action">
          {retired || uiReadOnly ? (
            <a
              href={policyRunsHref}
              className="btn quiet sm"
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  onFilterPolicy(p.policyName);
                }
              }}
            >
              History
            </a>
          ) : (
            <button
              type="button"
              className="btn sm"
              onClick={() => onTriggerPolicy(p.policyName)}
            >
              Run
            </button>
          )}
        </div>
      </li>
    );
  };

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Overview</h1>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">Fleet activity, policy health, and 30-day spend.</p>
        </div>
      </header>

      {error && (
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <span className="body-sm">Refresh warning: {error}</span>
            <button type="button" className="btn sm" onClick={onRefresh}>
              Retry
            </button>
          </div>
        </div>
      )}

      <section className="metric-strip" aria-label="Fleet summary">
        <div className="metric-cell">
          <span className="metric-label">Active runs</span>
          <span className="metric-value mono">{formatInt(stats?.activeRuns ?? 0)}</span>
          <span className="metric-sub mono">
            <span title="Tier 0: read-only inspection without sandbox">T0 {activeT0}</span> ·{' '}
            <span title="Tier 1: isolated gVisor sandbox with repository access">T1 {activeT1}</span>
          </span>
        </div>

        <div className="metric-cell">
          <span className="metric-label">30d runs</span>
          <span className="metric-value mono">{formatInt(total30d)}</span>
          <span
            className="metric-sub"
            title={`Pass rate compares Succeeded (${success30d}) vs Failed (${failed30d}) and excludes Skipped (${skipped30d}) and Cancelled runs`}
          >
            <span className="mono">{passRateLabel}</span> pass
            {skipped30d > 0 && (
              <>
                {' '}
                · <span className="mono">{formatInt(skipped30d)}</span> skip
              </>
            )}{' '}
            · <span className="mono">{formatInt(stats?.runs7d.total ?? 0)}</span> in 7d
          </span>
        </div>

        <div className="metric-cell">
          <span
            className="metric-label"
            title="Distinct pull requests opened across runs (multiple commits to one PR count once)"
          >
            Pull requests
          </span>
          <span className="metric-value mono">{formatInt(stats?.prs.opened ?? 0)}</span>
          <span className="metric-sub mono">
            {stats?.prs.merged ?? 0} merged · {stats?.prs.open ?? 0} open ·{' '}
            {stats?.prs.verified ?? 0} verified
          </span>
        </div>

        <div className="metric-cell">
          <span className="metric-label">30d spend</span>
          <span className="metric-value mono">
            {formatUSD(stats?.runs30d.costUsd ?? stats?.totalCostUsd ?? 0)}
          </span>
          <span
            className="metric-sub"
            title="Share of input tokens served from prompt cache across stored runs"
          >
            Cache hit <span className="mono">{formatPct(stats?.cacheHitRatio ?? 0)}</span>
          </span>
        </div>
      </section>

      {(stats?.policyDenialsTotal ?? 0) > 0 && (
        <div
          className="callout callout-error"
          role="status"
          title="Runs blocked by hard diff guardrails or sandbox validation before opening a PR"
        >
          <div className="spread">
            <span className="label-strong">
              {formatInt(stats?.policyDenialsTotal ?? 0)} diff gate{' '}
              {(stats?.policyDenialsTotal ?? 0) === 1 ? 'denial' : 'denials'}
            </span>
            <span className="meta mono">
              {denialEntries
                .map(([reason, count]) => `${reason.replace(/_/g, ' ')} ${count}`)
                .join(' · ')}
            </span>
          </div>
        </div>
      )}

      {scorecard && scorecard.shadowRuns > 0 && (
        <section className="surface-panel stack-md" aria-label="Shadow mode scorecard">
          <div className="panel-head" style={{ marginBottom: 0 }}>
            <div className="row">
              <h2>Shadow mode scorecard</h2>
              <span className="subtle-tag mono">{scorecard.windowDays}d</span>
            </div>
            <a
              href="/policies?tab=actionprofiles"
              className="btn quiet sm"
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  onNavigateActionProfiles();
                }
              }}
            >
              ActionProfiles
            </a>
          </div>

          <div className="scorecard-strip">
            <div className="scorecard-stat">
              <span className="metric-label">Shadow runs</span>
              <span className="scorecard-value mono">{formatInt(scorecard.shadowRuns)}</span>
              <span className="meta mono">of {formatInt(scorecard.totalRuns)} total</span>
            </div>
            <div className="scorecard-stat">
              <span className="metric-label">Proposed actions</span>
              <span className="scorecard-value mono">{formatInt(scorecard.proposedActions)}</span>
              <span className="meta">Previewed without mutations</span>
            </div>
            <div className="scorecard-stat">
              <span className="metric-label">Shadow spend</span>
              <span className="scorecard-value mono">{formatUSD(scorecard.totalCostUsd)}</span>
              <span className="meta mono">
                {scorecard.byPolicy.length}{' '}
                {scorecard.byPolicy.length === 1 ? 'policy' : 'policies'}
              </span>
            </div>
          </div>

          {scorecard.byPolicy.length > 0 && (
            <ul className="ruled-list">
              {scorecard.byPolicy.map((ps) => {
                const policyHref = `/runs?policy=${encodeURIComponent(ps.policyName)}`;
                const readyForPromotion = ps.runs >= 3;
                return (
                  <li
                    key={`${ps.namespace}/${ps.policyName}`}
                    className="ruled-row scorecard-policy-row"
                  >
                    <a
                      href={policyHref}
                      className="policy-summary-link"
                      onClick={(e) => {
                        if (isPlainLeftClick(e)) {
                          e.preventDefault();
                          onFilterPolicy(ps.policyName);
                        }
                      }}
                    >
                      <span className="policy-summary-name">
                        <span className="label-strong wrap-anywhere">{ps.policyName}</span>
                        <span className="meta mono">{ps.namespace}</span>
                      </span>
                    </a>
                    <div className="policy-summary-metrics meta mono">
                      <span>
                        {ps.runs} shadow {ps.runs === 1 ? 'run' : 'runs'}
                      </span>
                      <span>
                        {ps.proposedActions} proposed{' '}
                        {ps.proposedActions === 1 ? 'action' : 'actions'}
                      </span>
                      <span>{formatUSD(ps.costUsd)}</span>
                    </div>
                    <div className="scorecard-readiness">
                      <span
                        className={`status ${readyForPromotion ? 'status-pass' : 'status-accent'}`}
                        title={
                          readyForPromotion
                            ? 'Enough shadow runs recorded to review promotion to HITL'
                            : 'Collecting baseline shadow runs before promotion'
                        }
                      >
                        {readyForPromotion ? 'Ready for HITL' : 'Observing'}
                      </span>
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </section>
      )}

      <section className="surface-panel">
        <div className="panel-head">
          <h2>Recent activity</h2>
          <a
            href="/runs"
            className="btn quiet sm"
            onClick={(e) => {
              if (isPlainLeftClick(e)) {
                e.preventDefault();
                onNavigateRuns();
              }
            }}
          >
            All runs
          </a>
        </div>

        {recentRuns.length === 0 ? (
          <p className="empty-copy">No remediation runs recorded yet.</p>
        ) : (
          <ul className="ruled-list">
            {recentRuns.map((run) => {
              const tierInfo = formatTierLabel(run.tier, run.phase, run.steps);
              const triggerLabel = formatTriggerSource(run.triggerSource);
              const outcome = summarizeRunOutcome(run);
              const correlation = extractRunCorrelation(run);
              const prRole = prRoles.get(run.id);
              const shortSha = run.prCommitSha ? run.prCommitSha.slice(0, 7) : '';
              const runHref = `/runs/${encodeURIComponent(run.id)}`;
              return (
                <li key={run.id} className="ruled-row-wrap">
                  <a
                    href={runHref}
                    className="ruled-row-btn activity-row"
                    onClick={(e) => {
                      if (isPlainLeftClick(e)) {
                        e.preventDefault();
                        onSelectRun(run.id);
                      }
                    }}
                  >
                    <time
                      dateTime={run.startedAt}
                      title={formatTimestamp(run.startedAt)}
                      className="activity-time mono meta"
                    >
                      {formatRelativeTime(run.startedAt)}
                    </time>
                    <span className="activity-main">
                      <span className="activity-title">
                        <span className="mono wrap-anywhere">{run.name}</span>
                        {run.dryRun && <span className="subtle-tag">Dry run</span>}
                        {correlation && <CorrelationBadge correlation={correlation} />}
                        {prRole && (
                          <span
                            className="subtle-tag"
                            title={
                              prRole === 'updated'
                                ? `Pushed a follow-up commit${shortSha ? ` (${shortSha})` : ''} to existing PR #${run.prNumber}`
                                : `Initial run that opened PR #${run.prNumber}`
                            }
                          >
                            {prRole === 'updated' ? 'Updated PR' : 'Opened PR'}
                          </span>
                        )}
                      </span>
                      <span className="activity-meta meta meta-pairs">
                        <span>{run.policyName}</span>
                        {triggerLabel && <span>{triggerLabel}</span>}
                        <span className="mono" title={tierInfo.title}>
                          {tierInfo.label}
                        </span>
                        {run.prNumber ? (
                          <span className="mono">
                            PR #{run.prNumber}
                            {run.prState ? ` ${run.prState}` : ''}
                            {prRole && shortSha ? ` (${shortSha})` : ''}
                          </span>
                        ) : null}
                        {run.dedupeKey ? (
                          <span className="mono truncate">{run.dedupeKey}</span>
                        ) : null}
                      </span>
                      {outcome && (
                        <span
                          className={`run-outcome-hint run-outcome-${outcome.tone} truncate`}
                          title={outcome.title}
                        >
                          {outcome.text}
                        </span>
                      )}
                    </span>
                    <span className="activity-end">
                      <PhaseStatus phase={run.phase} />
                    </span>
                  </a>
                </li>
              );
            })}
          </ul>
        )}
      </section>

      <section className="surface-panel">
        <div className="panel-head">
          <div className="row">
            <h2>Policies</h2>
            <span className="meta mono">{activePolicies.length}</span>
          </div>
          <a
            href="/policies"
            className="btn quiet sm"
            onClick={(e) => {
              if (isPlainLeftClick(e)) {
                e.preventDefault();
                onNavigatePolicies();
              }
            }}
          >
            Configure
          </a>
        </div>

        {!stats || (activePolicies.length === 0 && retiredPolicies.length === 0) ? (
          <p className="empty-copy">
            No policies recorded yet. Create a MaintenancePolicy CR or trigger a run.
          </p>
        ) : (
          <div className="stack-sm">
            {activePolicies.length === 0 ? (
              <p className="empty-copy">No active MaintenancePolicy CRs configured in the cluster.</p>
            ) : (
              <ul className="ruled-list">
                {activePolicies.map((p) => renderPolicyRow(p, false))}
              </ul>
            )}

            {retiredPolicies.length > 0 && (
              <details className="quiet-disclosure retired-policies">
                <summary>
                  {retiredPolicies.length} retired{' '}
                  {retiredPolicies.length === 1 ? 'policy' : 'policies'} with historical runs
                </summary>
                <ul className="ruled-list mt-1">
                  {retiredPolicies.map((p) => renderPolicyRow(p, true))}
                </ul>
              </details>
            )}
          </div>
        )}
      </section>

      {scorecard && scorecard.shadowRuns === 0 && (
        <section className="surface-panel scorecard-quiet" aria-label="Shadow mode scorecard">
          <div className="spread">
            <div className="stack-xs min-w-0">
              <div className="row">
                <h2>Shadow mode scorecard</h2>
                <span className="subtle-tag mono">{scorecard.windowDays}d</span>
              </div>
              <p className="meta">
                No shadow runs in the last {scorecard.windowDays} days. Set an ActionProfile trust
                mode to Observe to preview actions before mutating the cluster.
              </p>
            </div>
            <a
              href="/policies?tab=actionprofiles"
              className="btn quiet sm"
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  onNavigateActionProfiles();
                }
              }}
            >
              ActionProfiles
            </a>
          </div>
        </section>
      )}
    </div>
  );
}
