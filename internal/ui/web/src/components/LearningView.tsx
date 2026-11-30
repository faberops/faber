import { useMemo, useState } from 'react';
import {
  formatRelativeTime,
  formatTimestamp,
  isPlainLeftClick,
  isSafeExternalURL,
  type LearningQuery,
} from '../api';
import type {
  LearningProposal,
  LearningProposeResult,
  LearningResponse,
  RepositoryView,
} from '../types';
import {
  CopyButton,
  learningProposalStatusLabel,
  learningProposalStatusTone,
  learningSourceLabel,
  learningSourceTone,
} from './Badges';
import { IconExternal, IconLock, IconRefresh } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

export interface ProposeFeedback {
  repoKey: string;
  repoName: string;
  tone: 'pass' | 'neutral' | 'error';
  message: string;
  prNumber?: number;
  prUrl?: string;
}

interface RepoLearningSummary {
  key: string;
  namespace: string;
  name: string;
  pendingSignals: number;
  totalSignals: number;
  proposalsCount: number;
}

export function LearningView({
  data,
  whoamiLearningEnabled,
  repositories,
  filter,
  loading,
  refreshing,
  error,
  uiReadOnly = false,
  onChangeFilter,
  onRefresh,
  onSelectRun,
  onProposeRules,
  onCopied,
}: {
  data: LearningResponse | null;
  whoamiLearningEnabled?: boolean;
  repositories: RepositoryView[];
  filter: LearningQuery;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  uiReadOnly?: boolean;
  onChangeFilter: (next: LearningQuery) => void;
  onRefresh: () => void;
  onSelectRun: (runId: string) => void;
  onProposeRules: (namespace: string, repo: string) => Promise<LearningProposeResult>;
  onCopied: (label: string) => void;
}) {
  const [submittingRepoKey, setSubmittingRepoKey] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<ProposeFeedback | null>(null);

  const learningEnabled = data ? data.enabled : Boolean(whoamiLearningEnabled);
  const signals = useMemo(() => data?.signals ?? [], [data?.signals]);
  const proposals = useMemo(() => data?.proposals ?? [], [data?.proposals]);

  const repoSummaries = useMemo<RepoLearningSummary[]>(() => {
    const map = new Map<string, RepoLearningSummary>();
    const ensure = (namespace: string, name: string) => {
      const ns = namespace.trim();
      const repo = name.trim();
      if (!repo) return null;
      const key = `${ns}/${repo}`;
      let entry = map.get(key);
      if (!entry) {
        entry = {
          key,
          namespace: ns,
          name: repo,
          pendingSignals: 0,
          totalSignals: 0,
          proposalsCount: 0,
        };
        map.set(key, entry);
      }
      return entry;
    };

    for (const r of repositories) {
      ensure(r.namespace, r.name);
    }
    for (const s of signals) {
      const entry = ensure(s.repoNamespace, s.repoName);
      if (!entry) continue;
      entry.totalSignals += 1;
      if (!s.consumedByProposalId) {
        entry.pendingSignals += 1;
      }
    }
    for (const p of proposals) {
      const entry = ensure(p.repoNamespace, p.repoName);
      if (!entry) continue;
      entry.proposalsCount += 1;
    }

    return Array.from(map.values()).sort((a, b) => {
      if (a.name !== b.name) return a.name.localeCompare(b.name);
      return a.namespace.localeCompare(b.namespace);
    });
  }, [repositories, signals, proposals]);

  const knownRepoNames = useMemo(() => {
    const names = new Set<string>();
    for (const r of repoSummaries) {
      names.add(r.name);
    }
    return Array.from(names).sort();
  }, [repoSummaries]);

  const visibleRepoSummaries = useMemo(() => {
    if (!filter.repo) return repoSummaries;
    return repoSummaries.filter((r) => r.name === filter.repo);
  }, [repoSummaries, filter.repo]);

  const pendingTotal = useMemo(
    () => signals.filter((s) => !s.consumedByProposalId).length,
    [signals],
  );

  const hasFilter = Boolean(filter.repo || filter.unconsumed);

  const handlePropose = async (summary: RepoLearningSummary) => {
    if (uiReadOnly || !learningEnabled || submittingRepoKey !== null) return;
    setSubmittingRepoKey(summary.key);
    setFeedback(null);
    try {
      const result = await onProposeRules(summary.namespace, summary.name);
      if (result.outcome === 'created') {
        const prop: LearningProposal = result.proposal;
        const count = prop.signalIds?.length ?? 0;
        const prLabel = prop.prNumber ? `PR #${prop.prNumber}` : 'rules PR';
        setFeedback({
          repoKey: summary.key,
          repoName: summary.name,
          tone: 'pass',
          message: `Opened ${prLabel} for ${summary.name} from ${count} ${count === 1 ? 'signal' : 'signals'}.`,
          prNumber: prop.prNumber,
          prUrl: prop.prUrl,
        });
      } else {
        setFeedback({
          repoKey: summary.key,
          repoName: summary.name,
          tone: 'neutral',
          message: `No rules PR opened for ${summary.name}: ${result.reason}.`,
        });
      }
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to propose rules PR';
      setFeedback({
        repoKey: summary.key,
        repoName: summary.name,
        tone: 'error',
        message: `Failed to propose rules PR for ${summary.name}: ${msg}`,
      });
    } finally {
      setSubmittingRepoKey(null);
    }
  };

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Active Learning</h1>
            <span
              className={`status ${learningEnabled ? 'status-pass' : 'status-neutral'}`}
              title={
                learningEnabled
                  ? 'Active learning is enabled on this controller'
                  : 'Active learning is disabled on this controller'
              }
            >
              {learningEnabled ? 'Active' : 'Disabled'}
            </span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">
            Feedback signals from reviews, rejections, and runs distilled into .faber/rules.md pull
            requests.
          </p>
        </div>
        <div className="row">
          {knownRepoNames.length > 1 && (
            <select
              className="compact-select"
              aria-label="Filter by repository"
              value={filter.repo ?? ''}
              onChange={(e) =>
                onChangeFilter({ ...filter, repo: e.target.value || undefined })
              }
            >
              <option value="">All repositories</option>
              {knownRepoNames.map((name) => (
                <option key={name} value={name}>
                  {name}
                </option>
              ))}
            </select>
          )}
          <button
            type="button"
            className="btn sm"
            aria-pressed={Boolean(filter.unconsumed)}
            onClick={() =>
              onChangeFilter({ ...filter, unconsumed: !filter.unconsumed || undefined })
            }
          >
            <span
              className={`dot ${filter.unconsumed ? 'dot-wait' : 'dot-neutral'}`}
              aria-hidden="true"
            />
            <span>Pending only</span>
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

      {error && (
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <span className="body-sm">Failed to load active learning data: {error}</span>
            <button type="button" className="btn sm" onClick={onRefresh}>
              Retry
            </button>
          </div>
        </div>
      )}

      {feedback && (
        <div
          className={`callout ${
            feedback.tone === 'error'
              ? 'callout-error'
              : feedback.tone === 'pass'
                ? 'callout-pass'
                : ''
          }`}
          role={feedback.tone === 'error' ? 'alert' : 'status'}
          aria-live="polite"
        >
          <div className="spread">
            <span className="body-sm">{feedback.message}</span>
            <div className="row row-snug">
              {feedback.prUrl && isSafeExternalURL(feedback.prUrl) && (
                <a
                  href={feedback.prUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="btn quiet sm"
                >
                  <span>Open PR {feedback.prNumber ? `#${feedback.prNumber}` : ''}</span>
                  <IconExternal size={12} className="icon-xs" />
                </a>
              )}
              <button
                type="button"
                className="btn quiet sm"
                onClick={() => setFeedback(null)}
              >
                Dismiss
              </button>
            </div>
          </div>
        </div>
      )}

      {loading && !data ? (
        <PoliciesSkeleton />
      ) : !learningEnabled && signals.length === 0 && proposals.length === 0 ? (
        <section className="surface-panel stack-sm">
          <div className="row">
            <h2>Active learning is disabled</h2>
            <span className="status status-neutral">Disabled</span>
          </div>
          <p className="body-sm">
            Enable active learning in the Faber controller and GitOpsRepository configuration to
            capture PR review feedback, HITL rejections, human edits, and agent-suggested rules
            into reviewable .faber/rules.md pull requests.
          </p>
        </section>
      ) : (
        <>
          <section className="surface-panel stack-md" aria-label="Repository rule synthesis">
            <div className="panel-head" style={{ marginBottom: 0 }}>
              <div className="row">
                <h2>Repositories</h2>
                <span className="meta mono">{visibleRepoSummaries.length}</span>
              </div>
              {uiReadOnly && (
                <span className="meta inline-icon-meta">
                  <IconLock size={12} className="icon-xs" />
                  <span>Read-only mode hides proposal actions</span>
                </span>
              )}
            </div>

            {visibleRepoSummaries.length === 0 ? (
              <p className="empty-copy">
                No repositories with learning activity or GitOpsRepository resources found.
              </p>
            ) : (
              <ul className="ruled-list">
                {visibleRepoSummaries.map((summary) => {
                  const isSubmitting = submittingRepoKey === summary.key;
                  const disabled = !learningEnabled || submittingRepoKey !== null;
                  return (
                    <li key={summary.key} className="ruled-row learning-repo-row">
                      <div className="stack-xs min-w-0">
                        <div className="row row-snug">
                          <span className="label-strong mono wrap-anywhere">{summary.name}</span>
                          {summary.namespace && (
                            <span className="meta mono">{summary.namespace}</span>
                          )}
                        </div>
                        <div className="meta mono meta-pairs">
                          <span>
                            {summary.pendingSignals} pending{' '}
                            {summary.pendingSignals === 1 ? 'signal' : 'signals'}
                          </span>
                          <span>{summary.totalSignals} total signals</span>
                          <span>
                            {summary.proposalsCount}{' '}
                            {summary.proposalsCount === 1 ? 'proposal' : 'proposals'}
                          </span>
                        </div>
                      </div>
                      {!uiReadOnly && (
                        <div className="learning-repo-action">
                          <button
                            type="button"
                            className="btn primary sm"
                            disabled={disabled}
                            onClick={() => void handlePropose(summary)}
                            title={
                              !learningEnabled
                                ? 'Enable active learning on the controller to propose rules PRs'
                                : `Distill pending signals into a .faber/rules.md PR for ${summary.name}`
                            }
                          >
                            {isSubmitting ? 'Proposing' : 'Propose rules PR'}
                          </button>
                        </div>
                      )}
                    </li>
                  );
                })}
              </ul>
            )}
          </section>

          <section
            className="surface-panel surface-panel-flush"
            aria-label="Captured learning signals"
          >
            <div className="learning-section-head">
              <div className="row">
                <h2>Captured signals</h2>
                <span className="meta mono">{signals.length}</span>
                {pendingTotal > 0 && (
                  <span className="status status-wait">{pendingTotal} pending</span>
                )}
              </div>
              {hasFilter && (
                <button
                  type="button"
                  className="btn quiet sm"
                  onClick={() => onChangeFilter({})}
                >
                  Reset filters
                </button>
              )}
            </div>

            {signals.length === 0 ? (
              <div className="empty-state-row">
                <p className="empty-copy">
                  {hasFilter
                    ? 'No learning signals match the active filters.'
                    : 'No learning signals captured yet.'}
                </p>
              </div>
            ) : (
              <>
                <div className="runs-table-wrap">
                  <table className="data-table">
                    <thead>
                      <tr>
                        <th>Source</th>
                        <th>Repository &amp; policy</th>
                        <th>Feedback &amp; rule candidate</th>
                        <th>Actor</th>
                        <th>State</th>
                        <th className="num">Captured</th>
                      </tr>
                    </thead>
                    <tbody>
                      {signals.map((sig) => {
                        const consumed = Boolean(sig.consumedByProposalId);
                        return (
                          <tr key={sig.id}>
                            <td>
                              <span className={`status status-${learningSourceTone(sig.source)}`}>
                                {learningSourceLabel(sig.source)}
                              </span>
                            </td>
                            <td>
                              <div className="label-strong mono">{sig.repoName}</div>
                              <div className="meta meta-pairs mono">
                                {sig.repoNamespace && <span>{sig.repoNamespace}</span>}
                                {sig.policyName && <span>{sig.policyName}</span>}
                                {sig.prNumber ? <span>PR #{sig.prNumber}</span> : null}
                                {sig.runId && (
                                  <a
                                    href={`/runs/${encodeURIComponent(sig.runId)}`}
                                    className="pr-link"
                                    onClick={(e) => {
                                      if (isPlainLeftClick(e)) {
                                        e.preventDefault();
                                        onSelectRun(sig.runId!);
                                      }
                                    }}
                                  >
                                    Run
                                  </a>
                                )}
                              </div>
                            </td>
                            <td className="learning-signal-cell">
                              {sig.ruleCandidate && (
                                <div className="label-strong learning-rule-text">
                                  {sig.ruleCandidate}
                                </div>
                              )}
                              {sig.summary && (
                                <div className="meta learning-summary-text">{sig.summary}</div>
                              )}
                            </td>
                            <td className="mono meta">{sig.actor || 'system'}</td>
                            <td>
                              <span
                                className={`status ${consumed ? 'status-pass' : 'status-wait'}`}
                                title={
                                  consumed
                                    ? `Consumed by proposal ${sig.consumedByProposalId}`
                                    : 'Pending synthesis into a rules PR'
                                }
                              >
                                {consumed ? 'Consumed' : 'Pending'}
                              </span>
                            </td>
                            <td className="meta mono num">
                              <time
                                dateTime={sig.createdAt}
                                title={formatTimestamp(sig.createdAt)}
                              >
                                {formatRelativeTime(sig.createdAt)}
                              </time>
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>

                <ul className="runs-mobile-list">
                  {signals.map((sig) => {
                    const consumed = Boolean(sig.consumedByProposalId);
                    return (
                      <li key={sig.id} className="run-mobile-item">
                        <div className="spread">
                          <span className={`status status-${learningSourceTone(sig.source)}`}>
                            {learningSourceLabel(sig.source)}
                          </span>
                          <span
                            className={`status ${consumed ? 'status-pass' : 'status-wait'}`}
                            title={
                              consumed
                                ? `Consumed by proposal ${sig.consumedByProposalId}`
                                : 'Pending synthesis into a rules PR'
                            }
                          >
                            {consumed ? 'Consumed' : 'Pending'}
                          </span>
                        </div>
                        {sig.ruleCandidate && (
                          <div className="label-strong wrap-anywhere">{sig.ruleCandidate}</div>
                        )}
                        {sig.summary && (
                          <p className="body-sm wrap-anywhere">{sig.summary}</p>
                        )}
                        <div className="meta mono meta-pairs">
                          <span>{sig.repoName}</span>
                          {sig.policyName && <span>{sig.policyName}</span>}
                          {sig.actor && <span>by {sig.actor}</span>}
                          {sig.prNumber ? <span>PR #{sig.prNumber}</span> : null}
                          {sig.runId && (
                            <a
                              href={`/runs/${encodeURIComponent(sig.runId)}`}
                              className="pr-link"
                              onClick={(e) => {
                                if (isPlainLeftClick(e)) {
                                  e.preventDefault();
                                  onSelectRun(sig.runId!);
                                }
                              }}
                            >
                              View run
                            </a>
                          )}
                          <time dateTime={sig.createdAt} title={formatTimestamp(sig.createdAt)}>
                            {formatRelativeTime(sig.createdAt)}
                          </time>
                        </div>
                      </li>
                    );
                  })}
                </ul>
              </>
            )}
          </section>

          <section className="surface-panel stack-md" aria-label="Rule proposals">
            <div className="panel-head" style={{ marginBottom: 0 }}>
              <div className="row">
                <h2>Rule proposals</h2>
                <span className="meta mono">{proposals.length}</span>
              </div>
              <span className="meta mono">.faber/rules.md</span>
            </div>

            {proposals.length === 0 ? (
              <p className="empty-copy">
                {filter.repo
                  ? `No rule proposals recorded for ${filter.repo}.`
                  : 'No .faber/rules.md rule proposals opened yet.'}
              </p>
            ) : (
              <div className="stack-sm">
                {proposals.map((prop) => {
                  const signalCount = prop.signalIds?.length ?? 0;
                  const safePrUrl = isSafeExternalURL(prop.prUrl) ? prop.prUrl : undefined;
                  return (
                    <article key={prop.id} className="outcome-box learning-proposal-card">
                      <div className="spread">
                        <div className="row row-snug min-w-0">
                          <span className="label-strong mono wrap-anywhere">
                            {prop.repoName}
                          </span>
                          <span className="subtle-tag mono">
                            {prop.rulesFile || '.faber/rules.md'}
                          </span>
                          <span
                            className={`status status-${learningProposalStatusTone(prop.status)}`}
                          >
                            {learningProposalStatusLabel(prop.status)}
                          </span>
                        </div>
                        <div className="row row-snug">
                          {safePrUrl ? (
                            <a
                              href={safePrUrl}
                              target="_blank"
                              rel="noopener noreferrer"
                              className="pr-link mono"
                            >
                              <span>{prop.prNumber ? `PR #${prop.prNumber}` : 'View PR'}</span>
                              <IconExternal size={12} className="icon-xs" />
                            </a>
                          ) : prop.prNumber ? (
                            <span className="mono meta">PR #{prop.prNumber}</span>
                          ) : null}
                        </div>
                      </div>

                      <div className="meta mono meta-pairs">
                        {prop.repoNamespace && <span>{prop.repoNamespace}</span>}
                        <span>
                          {signalCount} {signalCount === 1 ? 'signal' : 'signals'}
                        </span>
                        <span title={`Proposal ID ${prop.id}`}>{prop.id}</span>
                        <span>
                          Created{' '}
                          <time
                            dateTime={prop.createdAt}
                            title={formatTimestamp(prop.createdAt)}
                          >
                            {formatRelativeTime(prop.createdAt)}
                          </time>
                        </span>
                        {prop.updatedAt && prop.updatedAt !== prop.createdAt && (
                          <span>
                            Updated{' '}
                            <time
                              dateTime={prop.updatedAt}
                              title={formatTimestamp(prop.updatedAt)}
                            >
                              {formatRelativeTime(prop.updatedAt)}
                            </time>
                          </span>
                        )}
                      </div>

                      {prop.rulesMarkdown && (
                        <details className="quiet-disclosure">
                          <summary>Preview proposed rules</summary>
                          <div className="disclosure-body stack-xs">
                            <div className="spread">
                              <span className="eyebrow mono">
                                {prop.rulesFile || '.faber/rules.md'}
                              </span>
                              <CopyButton
                                text={prop.rulesMarkdown}
                                label="Copy rules"
                                onCopied={onCopied}
                              />
                            </div>
                            <pre className="code-block">{prop.rulesMarkdown}</pre>
                          </div>
                        </details>
                      )}
                    </article>
                  );
                })}
              </div>
            )}
          </section>
        </>
      )}
    </div>
  );
}
