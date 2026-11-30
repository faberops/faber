import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react';
import {
  classifyApprovalError,
  computeCachePct,
  extractRunCorrelation,
  extractRunV140Meta,
  fetchArtifactText,
  formatBytes,
  formatDuration,
  formatDurationMs,
  formatInt,
  formatRelativeTime,
  formatTierLabel,
  formatTimestamp,
  formatTriggerSource,
  formatUSD,
  isAbortError,
  isPlainLeftClick,
  parseRunOutputSummary,
  prettyJSON,
  type ClassifiedApprovalError,
} from '../api';
import type {
  ApprovalDecisionResponse,
  ArtifactMeta,
  RunDetailResponse,
  RunStep,
  WhoAmIResponse,
} from '../types';
import {
  actionStatusTone,
  ApprovalProgressBadge,
  approvalTone,
  CopyButton,
  CorrelationBadge,
  formatActionStatus,
  OriginBadge,
  PhaseStatus,
  PRMeta,
  stepKindLabel,
  TrustModeBadge,
} from './Badges';
import { CancelRunControl } from './CancelRunControl';
import { DiffViewer } from './DiffViewer';
import {
  IconAction,
  IconChevronDown,
  IconChevronLeft,
  IconDownload,
  IconPreCheck,
  IconRefresh,
} from './Icons';
import { RunDetailSkeleton } from './Skeletons';

type InspectorTab = 'diff' | 'validation' | 'io';
type MobileTab = 'timeline' | InspectorTab;

interface LoadedArtifact {
  loading: boolean;
  text?: string;
  contentType?: string;
  error?: string;
}

interface ParsedVerifierPayload {
  approved: boolean;
  verdict: 'approved' | 'rejected' | 'error';
  summary: string;
  issues: string[];
}

function parseVerifierPayload(raw?: string): ParsedVerifierPayload | null {
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as {
      approved?: unknown;
      verdict?: unknown;
      summary?: unknown;
      reason?: unknown;
      issues?: unknown;
    };
    const rawVerdict = typeof parsed.verdict === 'string' ? parsed.verdict.toLowerCase() : '';
    let verdict: 'approved' | 'rejected' | 'error';
    if (rawVerdict === 'approved' || rawVerdict === 'rejected' || rawVerdict === 'error') {
      verdict = rawVerdict;
    } else if (typeof parsed.approved === 'boolean') {
      verdict = parsed.approved ? 'approved' : 'rejected';
    } else {
      return null;
    }
    const approved = verdict === 'approved';
    const issues = Array.isArray(parsed.issues)
      ? parsed.issues.filter((i): i is string => typeof i === 'string' && i.trim().length > 0)
      : [];
    const summary =
      typeof parsed.summary === 'string' && parsed.summary.trim().length > 0
        ? parsed.summary
        : typeof parsed.reason === 'string'
          ? parsed.reason
          : '';
    return {
      approved,
      verdict,
      summary,
      issues,
    };
  } catch {
    return null;
  }
}

interface ParsedPreCheckStep {
  passed: boolean;
  checkName?: string;
  summary?: string;
  error?: string;
  checks: Array<{ name: string; passed: boolean; message?: string }>;
}

function parsePreCheckStepPayload(raw?: string): ParsedPreCheckStep | null {
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as Record<string, unknown>;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    if (typeof parsed.passed !== 'boolean') return null;
    const checks: Array<{ name: string; passed: boolean; message?: string }> = [];
    if (Array.isArray(parsed.checks)) {
      for (const item of parsed.checks) {
        if (!item || typeof item !== 'object' || Array.isArray(item)) continue;
        const rec = item as Record<string, unknown>;
        checks.push({
          name: typeof rec.name === 'string' && rec.name ? rec.name : 'check',
          passed: Boolean(rec.passed),
          message:
            typeof rec.message === 'string' && rec.message.trim()
              ? rec.message.trim()
              : typeof rec.summary === 'string' && rec.summary.trim()
                ? rec.summary.trim()
                : undefined,
        });
      }
    }
    return {
      passed: parsed.passed,
      checkName:
        typeof parsed.checkName === 'string' && parsed.checkName.trim()
          ? parsed.checkName.trim()
          : undefined,
      summary:
        typeof parsed.summary === 'string' && parsed.summary.trim()
          ? parsed.summary.trim()
          : undefined,
      error:
        typeof parsed.error === 'string' && parsed.error.trim() ? parsed.error.trim() : undefined,
      checks,
    };
  } catch {
    return null;
  }
}

interface ParsedActionStep {
  routeName?: string;
  action?: string;
  status: string;
  shadow: boolean;
  target?: string;
  message?: string;
  effectiveMode?: string;
}

function parseActionStepPayload(raw?: string): ParsedActionStep | null {
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as Record<string, unknown>;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    const status =
      typeof parsed.status === 'string' && parsed.status.trim()
        ? parsed.status.trim()
        : parsed.shadow
          ? 'shadow'
          : '';
    if (!status && typeof parsed.action !== 'string') return null;
    return {
      routeName:
        typeof parsed.routeName === 'string' && parsed.routeName.trim()
          ? parsed.routeName.trim()
          : undefined,
      action:
        typeof parsed.action === 'string' && parsed.action.trim()
          ? parsed.action.trim()
          : undefined,
      status: status || 'succeeded',
      shadow: Boolean(parsed.shadow) || status.toLowerCase() === 'shadow',
      target:
        typeof parsed.target === 'string' && parsed.target.trim()
          ? parsed.target.trim()
          : undefined,
      message:
        typeof parsed.message === 'string' && parsed.message.trim()
          ? parsed.message.trim()
          : undefined,
      effectiveMode:
        typeof parsed.effectiveMode === 'string' && parsed.effectiveMode.trim()
          ? parsed.effectiveMode.trim()
          : undefined,
    };
  } catch {
    return null;
  }
}

export function RunDetailView({
  detail,
  whoami,
  loading,
  refreshing,
  error,
  uiReadOnly = false,
  backHref = '/runs',
  onBack,
  onRefresh,
  onCancelRun,
  onApproveRun,
  onRejectRun,
  onCopied,
}: {
  detail: RunDetailResponse | null;
  whoami?: WhoAmIResponse | null;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  uiReadOnly?: boolean;
  backHref?: string;
  onBack: () => void;
  onRefresh: () => void;
  onCancelRun: (runId: string) => Promise<void>;
  onApproveRun: (runId: string, comment: string) => Promise<ApprovalDecisionResponse>;
  onRejectRun: (runId: string, comment: string) => Promise<ApprovalDecisionResponse>;
  onCopied: (label: string) => void;
}) {
  const [inspectorTab, setInspectorTab] = useState<InspectorTab>('diff');
  const [mobileTab, setMobileTab] = useState<MobileTab>('timeline');
  const [artifactsCache, setArtifactsCache] = useState<Record<string, LoadedArtifact>>({});
  const [activeDiffId, setActiveDiffId] = useState<string>('');
  const [activeValidationId, setActiveValidationId] = useState<string>('');
  const [inspectedArtifactId, setInspectedArtifactId] = useState<string>('');
  const [approvalComment, setApprovalComment] = useState<string>('');
  const [approvalSubmitting, setApprovalSubmitting] = useState<'approve' | 'reject' | null>(null);
  const [approvalError, setApprovalError] = useState<ClassifiedApprovalError | null>(null);
  const [approvalNotice, setApprovalNotice] = useState<string | null>(null);
  const initializedRunRef = useRef<string>('');
  const fetchedArtifactsRef = useRef<Set<string>>(new Set());
  const artifactControllersRef = useRef<Map<string, AbortController>>(new Map());
  const mobileTabRefs = useRef<Record<MobileTab, HTMLButtonElement | null>>({
    timeline: null,
    diff: null,
    validation: null,
    io: null,
  });
  const inspectorTabRefs = useRef<Record<InspectorTab, HTMLButtonElement | null>>({
    diff: null,
    validation: null,
    io: null,
  });

  const abortAllArtifacts = useCallback(() => {
    for (const ctrl of artifactControllersRef.current.values()) {
      ctrl.abort();
    }
    artifactControllersRef.current.clear();
  }, []);

  useEffect(() => {
    return () => abortAllArtifacts();
  }, [abortAllArtifacts]);

  const diffArtifacts = useMemo(
    () => (detail?.artifacts ?? []).filter((a) => a.kind === 'git_diff'),
    [detail?.artifacts],
  );
  const validationArtifacts = useMemo(
    () => (detail?.artifacts ?? []).filter((a) => a.kind === 'validation_log'),
    [detail?.artifacts],
  );

  const loadArtifact = useCallback(async (artifactId: string, force = false) => {
    if (!artifactId) return;
    if (!force && fetchedArtifactsRef.current.has(artifactId)) return;
    artifactControllersRef.current.get(artifactId)?.abort();
    const controller = new AbortController();
    artifactControllersRef.current.set(artifactId, controller);
    fetchedArtifactsRef.current.add(artifactId);
    setArtifactsCache((prev) => ({
      ...prev,
      [artifactId]: { loading: true },
    }));
    try {
      const res = await fetchArtifactText(artifactId, controller.signal);
      if (controller.signal.aborted) return;
      setArtifactsCache((prev) => ({
        ...prev,
        [artifactId]: { loading: false, text: res.text, contentType: res.contentType },
      }));
    } catch (err) {
      if (controller.signal.aborted || isAbortError(err)) return;
      fetchedArtifactsRef.current.delete(artifactId);
      const msg = err instanceof Error ? err.message : 'Failed to fetch artifact';
      setArtifactsCache((prev) => ({
        ...prev,
        [artifactId]: { loading: false, error: msg },
      }));
    } finally {
      if (artifactControllersRef.current.get(artifactId) === controller) {
        artifactControllersRef.current.delete(artifactId);
      }
    }
  }, []);

  // Reset inspector selection when navigating to a new run.
  useEffect(() => {
    const runId = detail?.run.id ?? '';
    if (!runId || initializedRunRef.current === runId) return;
    initializedRunRef.current = runId;
    abortAllArtifacts();
    fetchedArtifactsRef.current.clear();
    setArtifactsCache({});
    setInspectedArtifactId('');
    setApprovalComment('');
    setApprovalSubmitting(null);
    setApprovalError(null);
    setApprovalNotice(null);
    const firstDiff = diffArtifacts[0]?.id ?? '';
    const firstVal = validationArtifacts[0]?.id ?? '';
    setActiveDiffId(firstDiff);
    setActiveValidationId(firstVal);
    if (firstDiff) {
      setInspectorTab('diff');
    } else if (firstVal) {
      setInspectorTab('validation');
    } else {
      setInspectorTab('io');
    }
    setMobileTab('timeline');
  }, [detail?.run.id, diffArtifacts, validationArtifacts, abortAllArtifacts]);

  useEffect(() => {
    if (diffArtifacts.length > 0 && !activeDiffId) {
      setActiveDiffId(diffArtifacts[0].id);
    }
  }, [diffArtifacts, activeDiffId]);

  useEffect(() => {
    if (validationArtifacts.length > 0 && !activeValidationId) {
      setActiveValidationId(validationArtifacts[0].id);
    }
  }, [validationArtifacts, activeValidationId]);

  // Eagerly fetch active diff or validation artifact for the desktop split pane.
  useEffect(() => {
    if (inspectorTab === 'diff' && activeDiffId) {
      void loadArtifact(activeDiffId);
    }
  }, [inspectorTab, activeDiffId, loadArtifact]);

  useEffect(() => {
    if (inspectorTab === 'validation' && activeValidationId) {
      void loadArtifact(activeValidationId);
    }
  }, [inspectorTab, activeValidationId, loadArtifact]);

  const selectInspectorTab = (next: InspectorTab) => {
    setInspectorTab(next);
    setMobileTab(next);
  };

  const selectMobileTab = (next: MobileTab) => {
    setMobileTab(next);
    if (next !== 'timeline') {
      setInspectorTab(next);
    }
  };

  const handleMobileTabKeyDown = (e: KeyboardEvent<HTMLButtonElement>, current: MobileTab) => {
    const order: MobileTab[] = ['timeline', 'diff', 'validation', 'io'];
    const idx = order.indexOf(current);
    let nextIdx = -1;
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % order.length;
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + order.length) % order.length;
    else if (e.key === 'Home') nextIdx = 0;
    else if (e.key === 'End') nextIdx = order.length - 1;
    if (nextIdx >= 0) {
      e.preventDefault();
      const next = order[nextIdx];
      selectMobileTab(next);
      mobileTabRefs.current[next]?.focus();
    }
  };

  const handleInspectorTabKeyDown = (e: KeyboardEvent<HTMLButtonElement>, current: InspectorTab) => {
    const order: InspectorTab[] = ['diff', 'validation', 'io'];
    const idx = order.indexOf(current);
    let nextIdx = -1;
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % order.length;
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + order.length) % order.length;
    else if (e.key === 'Home') nextIdx = 0;
    else if (e.key === 'End') nextIdx = order.length - 1;
    if (nextIdx >= 0) {
      e.preventDefault();
      const next = order[nextIdx];
      selectInspectorTab(next);
      inspectorTabRefs.current[next]?.focus();
    }
  };

  if (loading && !detail) {
    return <RunDetailSkeleton />;
  }

  if (error && !detail) {
    return (
      <div className="page-stack">
        <div>
          <a
            href={backHref}
            className="btn quiet sm"
            onClick={(e) => {
              if (isPlainLeftClick(e)) {
                e.preventDefault();
                onBack();
              }
            }}
          >
            <IconChevronLeft size={14} className="icon-sm" />
            <span>Back to runs</span>
          </a>
        </div>
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <div className="stack-xs">
              <strong>Failed to load run</strong>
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

  if (!detail) {
    return null;
  }

  const { run, steps, artifacts, approval } = detail;
  const v140 = extractRunV140Meta(run, steps);
  const correlation = extractRunCorrelation(run);
  const activeDiff = activeDiffId ? artifactsCache[activeDiffId] : undefined;
  const activeValidation = activeValidationId ? artifactsCache[activeValidationId] : undefined;
  const isPendingApproval = run.phase === 'WaitingApproval' || approval?.state === 'Pending';
  const hasApprovalReceipt = Boolean(approval && approval.state !== 'Pending');
  const requiredApprovals = Math.max(1, approval?.requiredApprovals ?? 1);
  const approvalVotes = approval?.approvals ?? [];
  const voteCount = approvalVotes.length;
  const isMultiApproval = requiredApprovals > 1;
  const remainingVotes = Math.max(0, requiredApprovals - voteCount);
  const progressPct = Math.min(100, Math.round((voteCount / requiredApprovals) * 100));
  const currentSubject = whoami?.authenticated ? (whoami.subject ?? '').trim().toLowerCase() : '';
  const hasCurrentUserVoted = Boolean(
    currentSubject &&
      approvalVotes.some((v) => v.actor.trim().toLowerCase() === currentSubject),
  );

  const handleApprovalAction = async (kind: 'approve' | 'reject') => {
    if (approvalSubmitting) return;
    setApprovalSubmitting(kind);
    setApprovalError(null);
    setApprovalNotice(null);
    try {
      const trimmed = approvalComment.trim();
      const res =
        kind === 'approve'
          ? await onApproveRun(run.id, trimmed)
          : await onRejectRun(run.id, trimmed);
      setApprovalComment('');
      if (kind === 'approve' && res.pendingQuorum) {
        const nextVotes = res.approvals?.length ?? voteCount + 1;
        const nextReq = Math.max(1, res.requiredApprovals ?? requiredApprovals);
        const left = Math.max(0, nextReq - nextVotes);
        setApprovalNotice(
          `Approval vote recorded (${nextVotes}/${nextReq}). Waiting for ${left} more distinct ${left === 1 ? 'approval' : 'approvals'} to reach quorum.`,
        );
      }
    } catch (err) {
      const classified = classifyApprovalError(err);
      setApprovalError(classified);
    } finally {
      setApprovalSubmitting(null);
    }
  };

  return (
    <div className="page-stack detail-page">
      <div className="spread">
        <a
          href={backHref}
          className="btn quiet sm bleed-l"
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              onBack();
            }
          }}
        >
          <IconChevronLeft size={14} className="icon-sm" />
          <span>Back to runs</span>
        </a>
        <div className="row">
          {refreshing && (
            <span className="meta" role="status" aria-live="polite">
              Syncing
            </span>
          )}
          {!uiReadOnly && (
            <CancelRunControl runId={run.id} phase={run.phase} onCancel={onCancelRun} />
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
      </div>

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

      <section className="surface-panel stack-md">
        <div className="detail-header-grid">
          <div className="stack-xs min-w-0">
            <div className="row">
              <h1 className="detail-title mono">{run.name}</h1>
              <PhaseStatus phase={run.phase} />
              {(() => {
                const tierInfo = formatTierLabel(run.tier, run.phase, run.steps);
                return (
                  <span className="meta mono" title={tierInfo.title}>
                    {tierInfo.longLabel}
                  </span>
                );
              })()}
              {run.dryRun && <span className="subtle-tag">Dry run</span>}
              {correlation && <CorrelationBadge correlation={correlation} />}
              {v140.preCheckResult && (
                <span
                  className={`status ${
                    v140.preCheckResult.passed || v140.preCheckResult.shortCircuited
                      ? 'status-pass'
                      : 'status-wait'
                  }`}
                  title={v140.preCheckResult.summary || v140.preCheckResult.checkName}
                >
                  {v140.preCheckResult.passed || v140.preCheckResult.shortCircuited
                    ? '$0 Healthy Short-Circuit'
                    : 'Anomaly Detected'}
                </span>
              )}
              {v140.trustVerdict && (
                <TrustModeBadge
                  mode={v140.trustVerdict.effectiveMode ?? v140.trustVerdict.requestedMode}
                  requestedMode={v140.trustVerdict.requestedMode}
                />
              )}
              {v140.postCheckResult && (
                <>
                  <span
                    className={`status ${v140.postCheckResult.passed ? 'status-pass' : 'status-block'}`}
                    title={v140.postCheckResult.summary}
                  >
                    {v140.postCheckResult.passed
                      ? 'Post-check: Passed'
                      : v140.postCheckResult.rolledBack
                        ? 'Post-check: Rolled Back'
                        : 'Post-check: Failed'}
                  </span>
                  {v140.postCheckResult.demoted && (
                    <span className="status status-block">Demoted to HITL</span>
                  )}
                </>
              )}
            </div>
            <div className="meta meta-pairs">
              <span>{run.policyName}</span>
              <span>{run.repoName}</span>
              {run.triggerSource && (
                <span title={`Trigger source: ${run.triggerSource}`}>
                  {formatTriggerSource(run.triggerSource)}
                </span>
              )}
              <OriginBadge origin={v140.triggerOrigin} actor={v140.actor} />
              {run.dedupeKey && <span className="mono wrap-anywhere">key {run.dedupeKey}</span>}
              <span className="inline-copy-pair mono">
                <span className="wrap-anywhere">{run.id}</span>
                <CopyButton text={run.id} label="Copy run ID" iconOnly onCopied={onCopied} />
              </span>
            </div>
          </div>

          {(run.prNumber || run.prUrl || run.prBranch || run.prCommitSha) && (
            <div className="detail-pr-meta">
              {(run.prNumber || run.prUrl || run.prState) && (
                <div className="row row-snug">
                  <PRMeta
                    prNumber={run.prNumber}
                    prUrl={run.prUrl}
                    prState={run.prState}
                    prVerified={run.prVerified}
                  />
                  {run.prUrl && (
                    <CopyButton text={run.prUrl} label="Copy PR URL" iconOnly onCopied={onCopied} />
                  )}
                </div>
              )}
              <div className="meta meta-pairs mono">
                {run.prBranch && (
                  <span className="inline-copy-pair">
                    <span className="truncate">{run.prBranch}</span>
                    <CopyButton
                      text={run.prBranch}
                      label="Copy branch"
                      iconOnly
                      onCopied={onCopied}
                    />
                  </span>
                )}
                {run.prCommitSha && (
                  <span className="inline-copy-pair">
                    <span>{run.prCommitSha.slice(0, 8)}</span>
                    <CopyButton
                      text={run.prCommitSha}
                      label="Copy commit SHA"
                      iconOnly
                      onCopied={onCopied}
                    />
                  </span>
                )}
              </div>
            </div>
          )}
        </div>

        <section className="summary-strip" aria-label="Run metrics">
          <div className="summary-cell">
            <span className="summary-label">Model</span>
            <span className="summary-val mono truncate" title={run.modelPrimary || 'n/a'}>
              {run.modelPrimary || 'n/a'}
            </span>
            {run.modelVerifier && (
              <span className="meta mono truncate" title={`Verifier: ${run.modelVerifier}`}>
                verifier {run.modelVerifier}
              </span>
            )}
          </div>
          <div className="summary-cell">
            <span className="summary-label">Steps</span>
            <span className="summary-val mono">{run.steps}</span>
          </div>
          <div className="summary-cell">
            <span className="summary-label">Tokens &amp; cache</span>
            <span className="summary-val mono">
              {computeCachePct(run.inputTokens, run.cachedTokens)} cached
            </span>
            <span className="meta mono">
              {formatInt(run.inputTokens)} in · {formatInt(run.outputTokens)} out
            </span>
          </div>
          <div className="summary-cell">
            <span className="summary-label">Cost</span>
            <span className="summary-val mono">{formatUSD(run.costUsd)}</span>
          </div>
          <div className="summary-cell">
            <span className="summary-label">Duration</span>
            <span className="summary-val mono">{formatDuration(run.startedAt, run.finishedAt)}</span>
            <time dateTime={run.startedAt} className="meta">
              {formatTimestamp(run.startedAt)}
            </time>
          </div>
        </section>

        {isPendingApproval && (
          <div className="decision" role="region" aria-label="Approval required">
            <div className="spread">
              <div className="stack-xs">
                <div className="row row-snug">
                  <span className="status status-wait">Approval required</span>
                  {(isMultiApproval || voteCount > 0) && (
                    <ApprovalProgressBadge votes={voteCount} required={requiredApprovals} />
                  )}
                </div>
                <p className="meta">
                  {isMultiApproval
                    ? `${voteCount} of ${requiredApprovals} approvals recorded. ${remainingVotes} more distinct ${remainingVotes === 1 ? 'approval' : 'approvals'} needed before resuming from checkpoint.`
                    : 'Sandbox torn down. Review the diff and validation output before opening a PR.'}
                </p>
              </div>
              {approval?.expiresAt && (
                <span className="meta mono">
                  Expires <time dateTime={approval.expiresAt}>{formatTimestamp(approval.expiresAt)}</time>
                </span>
              )}
            </div>

            {isMultiApproval && (
              <div className="approval-progress-row">
                <div
                  className="approval-progress-track"
                  role="progressbar"
                  aria-label="Approval quorum progress"
                  aria-valuenow={voteCount}
                  aria-valuemin={0}
                  aria-valuemax={requiredApprovals}
                >
                  <div
                    className="approval-progress-fill"
                    style={{ width: `${progressPct}%` }}
                  />
                </div>
                <span className="meta mono">
                  {voteCount}/{requiredApprovals} quorum
                </span>
              </div>
            )}

            {approvalVotes.length > 0 && (
              <div className="stack-xs">
                <span className="eyebrow">Recorded approvals ({approvalVotes.length})</span>
                <ul className="ruled-list approval-votes-list">
                  {approvalVotes.map((vote, idx) => {
                    const isSelf =
                      Boolean(currentSubject) &&
                      vote.actor.trim().toLowerCase() === currentSubject;
                    return (
                      <li key={`${vote.actor}-${vote.decidedAt}-${idx}`} className="ruled-row approval-vote-row">
                        <div className="stack-xs min-w-0">
                          <div className="row row-snug">
                            <span className="label-xs-strong mono wrap-anywhere">{vote.actor}</span>
                            {isSelf && <span className="subtle-tag">You</span>}
                          </div>
                          {vote.comment && (
                            <p className="body-sm">&quot;{vote.comment}&quot;</p>
                          )}
                        </div>
                        {vote.decidedAt && (
                          <time
                            dateTime={vote.decidedAt}
                            title={formatTimestamp(vote.decidedAt)}
                            className="meta mono"
                          >
                            {formatRelativeTime(vote.decidedAt)}
                          </time>
                        )}
                      </li>
                    );
                  })}
                </ul>
              </div>
            )}

            {approvalNotice && (
              <div className="callout callout-pass" role="status" aria-live="polite">
                <div className="spread">
                  <span className="body-sm">{approvalNotice}</span>
                  <button
                    type="button"
                    className="btn quiet sm"
                    onClick={() => setApprovalNotice(null)}
                  >
                    Dismiss
                  </button>
                </div>
              </div>
            )}

            {approvalError && (
              <div
                className={`callout ${
                  approvalError.tone === 'warn' ? 'callout-warn' : 'callout-error'
                }`}
                role="alert"
              >
                <div className="spread">
                  <div className="stack-xs min-w-0">
                    <strong className="label-xs-strong">{approvalError.title}</strong>
                    <p className="body-sm">{approvalError.message}</p>
                    {approvalError.guidance && (
                      <p className="meta">{approvalError.guidance}</p>
                    )}
                  </div>
                  <button
                    type="button"
                    className="btn quiet sm"
                    onClick={() => setApprovalError(null)}
                  >
                    Dismiss
                  </button>
                </div>
              </div>
            )}

            {hasCurrentUserVoted && !approvalError && (
              <p className="meta">
                Your vote is already recorded on this run. Another authorized approver is needed to
                complete quorum.
              </p>
            )}

            {uiReadOnly ? (
              <p className="meta">
                Read-only mode is active. Approve or reject this run using faberctl or the API.
              </p>
            ) : (
              <>
                <label className="form-field">
                  <span className="filter-label">Review comment (optional)</span>
                  <input
                    type="text"
                    placeholder="Optional approval note or rejection reason"
                    value={approvalComment}
                    disabled={approvalSubmitting !== null}
                    onChange={(e) => setApprovalComment(e.target.value)}
                  />
                </label>
                <div className="row">
                  <button
                    type="button"
                    className="btn primary sm"
                    disabled={approvalSubmitting !== null}
                    onClick={() => void handleApprovalAction('approve')}
                  >
                    {approvalSubmitting === 'approve'
                      ? 'Approving'
                      : isMultiApproval && remainingVotes > 1
                        ? 'Record approval vote'
                        : 'Approve & open PR'}
                  </button>
                  <button
                    type="button"
                    className="btn sm"
                    disabled={approvalSubmitting !== null}
                    onClick={() => void handleApprovalAction('reject')}
                  >
                    {approvalSubmitting === 'reject' ? 'Rejecting' : 'Reject'}
                  </button>
                </div>
              </>
            )}
          </div>
        )}

        {hasApprovalReceipt && approval && (
          <div className="outcome-box">
            <div className="meta meta-pairs">
              <span className={`status status-${approvalTone(approval.state)}`}>
                Approval {approval.state.toLowerCase()}
              </span>
              {(isMultiApproval || approvalVotes.length > 0) && (
                <ApprovalProgressBadge votes={voteCount} required={requiredApprovals} />
              )}
              {approval.decidedBy && <span>by {approval.decidedBy}</span>}
              {approval.decidedAt && (
                <span className="mono">{formatTimestamp(approval.decidedAt)}</span>
              )}
              {approval.comment && <span>&quot;{approval.comment}&quot;</span>}
            </div>
            {approvalVotes.length > 0 && (
              <ul className="ruled-list approval-votes-list">
                {approvalVotes.map((vote, idx) => (
                  <li key={`${vote.actor}-${vote.decidedAt}-${idx}`} className="ruled-row approval-vote-row">
                    <div className="stack-xs min-w-0">
                      <span className="label-xs-strong mono wrap-anywhere">{vote.actor}</span>
                      {vote.comment && <p className="body-sm">&quot;{vote.comment}&quot;</p>}
                    </div>
                    {vote.decidedAt && (
                      <time
                        dateTime={vote.decidedAt}
                        title={formatTimestamp(vote.decidedAt)}
                        className="meta mono"
                      >
                        {formatRelativeTime(vote.decidedAt)}
                      </time>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}

        {correlation && (
          <section className="outcome-box correlation-card" aria-label="Cross-service correlation">
            <div className="spread">
              <div className="row row-snug">
                <span className="eyebrow">Cross-service correlation</span>
                <CorrelationBadge correlation={correlation} />
              </div>
              {correlation.windowStartedAt && correlation.windowClosedAt && (
                <span className="meta mono">
                  <time
                    dateTime={correlation.windowStartedAt}
                    title={formatTimestamp(correlation.windowStartedAt)}
                  >
                    {formatTimestamp(correlation.windowStartedAt)}
                  </time>
                  {' to '}
                  <time
                    dateTime={correlation.windowClosedAt}
                    title={formatTimestamp(correlation.windowClosedAt)}
                  >
                    {formatTimestamp(correlation.windowClosedAt)}
                  </time>
                </span>
              )}
            </div>
            {correlation.summary && <p className="body-sm">{correlation.summary}</p>}
            <dl className="meta-rows correlation-meta-rows">
              {correlation.groupBy && (
                <div className="meta-row">
                  <dt>Group by</dt>
                  <dd className="mono">{correlation.groupBy}</dd>
                </div>
              )}
              {correlation.groupId && (
                <div className="meta-row">
                  <dt>Group ID</dt>
                  <dd className="inline-copy-pair mono">
                    <span className="wrap-anywhere">{correlation.groupId}</span>
                    <CopyButton
                      text={correlation.groupId}
                      label="Copy correlation group ID"
                      iconOnly
                      onCopied={onCopied}
                    />
                  </dd>
                </div>
              )}
              <div className="meta-row">
                <dt>Absorbed events</dt>
                <dd className="mono">{correlation.absorbedCount ?? 0}</dd>
              </div>
              {correlation.affectedWorkloads && correlation.affectedWorkloads.length > 0 && (
                <div className="meta-row">
                  <dt>Affected workloads</dt>
                  <dd>
                    <ul className="correlation-workloads">
                      {correlation.affectedWorkloads.map((wl) => (
                        <li key={wl}>
                          <span className="subtle-tag mono wrap-anywhere">{wl}</span>
                        </li>
                      ))}
                    </ul>
                  </dd>
                </div>
              )}
            </dl>
          </section>
        )}

        {(() => {
          const out = parseRunOutputSummary(run.outputJson);
          if (!out) return null;
          return (
            <div className="outcome-box">
              <div className="spread">
                <div className="row row-snug">
                  <span className="eyebrow">Outcome</span>
                  {out.action && <span className="subtle-tag mono">{out.action}</span>}
                </div>
              </div>
              {out.summary && <p className="body-sm">{out.summary}</p>}
              {out.recommendedAction && (
                <p className="meta">Next: {out.recommendedAction}</p>
              )}
            </div>
          );
        })()}

        {v140.preCheckResult && (v140.preCheckResult.summary || v140.preCheckResult.checkName) && (
          <div className="outcome-box">
            <div className="spread">
              <div className="row row-snug">
                <span className="eyebrow">Pre-check</span>
                <span
                  className={`status ${
                    v140.preCheckResult.passed || v140.preCheckResult.shortCircuited
                      ? 'status-pass'
                      : 'status-wait'
                  }`}
                >
                  {v140.preCheckResult.passed || v140.preCheckResult.shortCircuited
                    ? '$0 Healthy Short-Circuit'
                    : 'Anomaly Detected'}
                </span>
                {v140.preCheckResult.checkName && (
                  <span className="subtle-tag mono">{v140.preCheckResult.checkName}</span>
                )}
              </div>
              {v140.preCheckResult.evaluatedAt && (
                <time
                  dateTime={v140.preCheckResult.evaluatedAt}
                  className="meta mono"
                >
                  {formatTimestamp(v140.preCheckResult.evaluatedAt)}
                </time>
              )}
            </div>
            {v140.preCheckResult.summary && (
              <p className="body-sm">{v140.preCheckResult.summary}</p>
            )}
          </div>
        )}

        {v140.trustVerdict && (
          <div className="outcome-box">
            <div className="spread">
              <div className="row row-snug">
                <span className="eyebrow">Trust verdict</span>
                <TrustModeBadge
                  mode={v140.trustVerdict.effectiveMode ?? v140.trustVerdict.requestedMode}
                  requestedMode={v140.trustVerdict.requestedMode}
                />
                <span
                  className={`status ${v140.trustVerdict.allowed ? 'status-pass' : 'status-block'}`}
                >
                  {v140.trustVerdict.allowed ? 'Allowed' : 'Blocked'}
                </span>
                {v140.trustVerdict.freezeWindow && (
                  <span className="subtle-tag mono">
                    freeze {v140.trustVerdict.freezeWindow}
                  </span>
                )}
              </div>
              {v140.trustVerdict.decidedAt && (
                <time dateTime={v140.trustVerdict.decidedAt} className="meta mono">
                  {formatTimestamp(v140.trustVerdict.decidedAt)}
                </time>
              )}
            </div>
            {v140.trustVerdict.reason && <p className="body-sm">{v140.trustVerdict.reason}</p>}
          </div>
        )}

        {v140.shadowPlan && (
          <div className="outcome-box">
            <div className="spread">
              <div className="row row-snug">
                <span className="eyebrow">Shadow plan</span>
                <span className="subtle-tag subtle-tag-accent">Observe mode</span>
              </div>
            </div>
            {v140.shadowPlan.summary && <p className="body-sm">{v140.shadowPlan.summary}</p>}
            {v140.shadowPlan.wouldExecute && v140.shadowPlan.wouldExecute.length > 0 && (
              <div className="row row-snug">
                <span className="meta">Would execute:</span>
                {v140.shadowPlan.wouldExecute.map((act, idx) => (
                  <span key={`${act}-${idx}`} className="subtle-tag mono">
                    {act}
                  </span>
                ))}
              </div>
            )}
            {v140.shadowPlan.targets && v140.shadowPlan.targets.length > 0 && (
              <div className="row row-snug">
                <span className="meta">Targets:</span>
                {v140.shadowPlan.targets.map((target, idx) => (
                  <span key={`${target}-${idx}`} className="subtle-tag mono wrap-anywhere">
                    {target}
                  </span>
                ))}
              </div>
            )}
          </div>
        )}

        {v140.actionResults.length > 0 && (
          <div className="outcome-box">
            <div className="spread">
              <span className="eyebrow">Action results</span>
              <span className="meta mono">{v140.actionResults.length}</span>
            </div>
            <ul className="ruled-list">
              {v140.actionResults.map((ar, idx) => (
                <li key={`${ar.routeName}-${ar.action}-${idx}`} className="ruled-row action-result-row">
                  <div className="stack-xs min-w-0">
                    <div className="row row-snug">
                      <span className="label-xs-strong mono">{ar.routeName}</span>
                      <span className="subtle-tag mono">{ar.action}</span>
                      <span className={`status status-${actionStatusTone(ar.status)}`}>
                        {formatActionStatus(ar.status)}
                      </span>
                    </div>
                    {ar.target && (
                      <div className="meta mono wrap-anywhere">target {ar.target}</div>
                    )}
                    {ar.message && <p className="body-sm">{ar.message}</p>}
                  </div>
                  {ar.executedAt && (
                    <time dateTime={ar.executedAt} className="meta mono">
                      {formatTimestamp(ar.executedAt)}
                    </time>
                  )}
                </li>
              ))}
            </ul>
          </div>
        )}

        {v140.postCheckResult && (
          <div className="outcome-box">
            <div className="spread">
              <div className="row row-snug">
                <span className="eyebrow">Post-check verification</span>
                <span
                  className={`status ${
                    v140.postCheckResult.passed ? 'status-pass' : 'status-block'
                  }`}
                >
                  {v140.postCheckResult.passed
                    ? 'Passed'
                    : v140.postCheckResult.rolledBack
                      ? 'Rolled Back'
                      : 'Failed'}
                </span>
                {v140.postCheckResult.demoted && (
                  <span className="status status-block">Demoted to HITL</span>
                )}
              </div>
              {v140.postCheckResult.evaluatedAt && (
                <time dateTime={v140.postCheckResult.evaluatedAt} className="meta mono">
                  {formatTimestamp(v140.postCheckResult.evaluatedAt)}
                </time>
              )}
            </div>
            {v140.postCheckResult.summary && (
              <p className="body-sm">{v140.postCheckResult.summary}</p>
            )}
          </div>
        )}

        {run.error && (
          <div
            className={
              run.phase === 'Skipped'
                ? 'callout'
                : run.phase === 'Cancelled'
                  ? 'callout callout-warn'
                  : 'callout callout-error'
            }
          >
            <div className="spread">
              <strong className="label-strong">
                {run.phase === 'Skipped'
                  ? 'Skip reason'
                  : run.phase === 'Cancelled'
                    ? 'Cancellation note'
                    : 'Run error'}
              </strong>
              <CopyButton
                text={run.error}
                label={run.phase === 'Skipped' ? 'Copy reason' : 'Copy error'}
                onCopied={onCopied}
              />
            </div>
            <pre className="code-block">{run.error}</pre>
          </div>
        )}

        {(run.suggestedRule || run.lesson) && (
          <div className="decision">
            <div className="spread">
              <div className="stack-xs">
                <span className="status status-wait">Suggested repository rule</span>
                <p className="meta">
                  Human review required. Add approved rules to GitOpsRepository spec.context.
                </p>
              </div>
              {run.suggestedRule && (
                <CopyButton text={run.suggestedRule} label="Copy rule" onCopied={onCopied} />
              )}
            </div>
            {run.suggestedRule && <p className="rule-quote mono">{run.suggestedRule}</p>}
            {run.lesson && (
              <div className="stack-xs">
                <span className="eyebrow">Recorded lesson</span>
                <p className="body-sm">{run.lesson}</p>
              </div>
            )}
          </div>
        )}
      </section>

      {/* Mobile / narrow viewport 4-way switcher */}
      <div className="mobile-detail-tabs">
        <div className="segmented full-w" role="tablist" aria-label="Run inspection views">
          <button
            ref={(el) => {
              mobileTabRefs.current.timeline = el;
            }}
            id="mobile-tab-timeline"
            type="button"
            role="tab"
            aria-selected={mobileTab === 'timeline'}
            aria-controls="detail-timeline-pane"
            tabIndex={mobileTab === 'timeline' ? 0 : -1}
            className="seg-btn"
            onClick={() => selectMobileTab('timeline')}
            onKeyDown={(e) => handleMobileTabKeyDown(e, 'timeline')}
          >
            Timeline ({steps.length})
          </button>
          <button
            ref={(el) => {
              mobileTabRefs.current.diff = el;
            }}
            id="mobile-tab-diff"
            type="button"
            role="tab"
            aria-selected={mobileTab === 'diff'}
            aria-controls="inspector-panel-diff"
            tabIndex={mobileTab === 'diff' ? 0 : -1}
            className="seg-btn"
            onClick={() => selectMobileTab('diff')}
            onKeyDown={(e) => handleMobileTabKeyDown(e, 'diff')}
          >
            Diff ({diffArtifacts.length})
          </button>
          <button
            ref={(el) => {
              mobileTabRefs.current.validation = el;
            }}
            id="mobile-tab-validation"
            type="button"
            role="tab"
            aria-selected={mobileTab === 'validation'}
            aria-controls="inspector-panel-validation"
            tabIndex={mobileTab === 'validation' ? 0 : -1}
            className="seg-btn"
            onClick={() => selectMobileTab('validation')}
            onKeyDown={(e) => handleMobileTabKeyDown(e, 'validation')}
          >
            Validation ({validationArtifacts.length})
          </button>
          <button
            ref={(el) => {
              mobileTabRefs.current.io = el;
            }}
            id="mobile-tab-io"
            type="button"
            role="tab"
            aria-selected={mobileTab === 'io'}
            aria-controls="inspector-panel-io"
            tabIndex={mobileTab === 'io' ? 0 : -1}
            className="seg-btn"
            onClick={() => selectMobileTab('io')}
            onKeyDown={(e) => handleMobileTabKeyDown(e, 'io')}
          >
            I/O ({artifacts.length})
          </button>
        </div>
      </div>

      {/* Desktop 2-column split (Timeline left, Inspector right) */}
      <div className="detail-split" data-mobile-tab={mobileTab}>
        <section id="detail-timeline-pane" className="surface-panel detail-pane detail-timeline-pane">
          <div className="panel-head">
            <h2>Execution timeline</h2>
            <span className="meta mono">{steps.length} steps</span>
          </div>

          {steps.length === 0 ? (
            <p className="empty-copy">No execution steps recorded for this run yet.</p>
          ) : (
            <div className="stack-sm">
              {steps.map((step) => (
                <StepDisclosure
                  key={step.id}
                  step={step}
                  modelVerifier={run.modelVerifier}
                  blobState={step.rawBlobId ? artifactsCache[step.rawBlobId] : undefined}
                  onLoadArtifact={loadArtifact}
                  onCopied={onCopied}
                />
              ))}
            </div>
          )}
        </section>

        <section className="surface-panel detail-pane detail-inspector-pane">
          <h2 className="sr-only">Run inspector</h2>
          <div className="panel-head inspector-head">
            <div className="segmented inspector-tabs" role="tablist" aria-label="Inspector pane">
              <button
                ref={(el) => {
                  inspectorTabRefs.current.diff = el;
                }}
                id="inspector-tab-diff"
                type="button"
                role="tab"
                aria-selected={inspectorTab === 'diff'}
                aria-controls="inspector-panel-diff"
                tabIndex={inspectorTab === 'diff' ? 0 : -1}
                className="seg-btn"
                onClick={() => selectInspectorTab('diff')}
                onKeyDown={(e) => handleInspectorTabKeyDown(e, 'diff')}
              >
                Diff ({diffArtifacts.length})
              </button>
              <button
                ref={(el) => {
                  inspectorTabRefs.current.validation = el;
                }}
                id="inspector-tab-validation"
                type="button"
                role="tab"
                aria-selected={inspectorTab === 'validation'}
                aria-controls="inspector-panel-validation"
                tabIndex={inspectorTab === 'validation' ? 0 : -1}
                className="seg-btn"
                onClick={() => selectInspectorTab('validation')}
                onKeyDown={(e) => handleInspectorTabKeyDown(e, 'validation')}
              >
                Validation ({validationArtifacts.length})
              </button>
              <button
                ref={(el) => {
                  inspectorTabRefs.current.io = el;
                }}
                id="inspector-tab-io"
                type="button"
                role="tab"
                aria-selected={inspectorTab === 'io'}
                aria-controls="inspector-panel-io"
                tabIndex={inspectorTab === 'io' ? 0 : -1}
                className="seg-btn"
                onClick={() => selectInspectorTab('io')}
                onKeyDown={(e) => handleInspectorTabKeyDown(e, 'io')}
              >
                I/O ({artifacts.length})
              </button>
            </div>
          </div>

          {inspectorTab === 'diff' && (
            <div
              id="inspector-panel-diff"
              role="tabpanel"
              aria-labelledby="inspector-tab-diff"
              className="stack-sm"
            >
              {diffArtifacts.length === 0 ? (
                <p className="empty-copy">No git diff artifact was recorded for this run.</p>
              ) : (
                <>
                  {diffArtifacts.length > 1 && (
                    <div className="row">
                      {diffArtifacts.map((art, i) => (
                        <button
                          type="button"
                          key={art.id}
                          className="btn sm"
                          aria-pressed={activeDiffId === art.id}
                          onClick={() => setActiveDiffId(art.id)}
                        >
                          Diff #{i + 1} ({formatBytes(art.sizeBytes)})
                        </button>
                      ))}
                    </div>
                  )}
                  {activeDiff?.loading && <p className="empty-copy" role="status">Loading unified diff.</p>}
                  {activeDiff?.error && (
                    <div className="callout callout-error" role="alert">
                      <div className="spread">
                        <span className="body-sm">{activeDiff.error}</span>
                        <button
                          type="button"
                          className="btn sm"
                          onClick={() => void loadArtifact(activeDiffId, true)}
                        >
                          Retry
                        </button>
                      </div>
                    </div>
                  )}
                  {activeDiff?.text !== undefined && (
                    <DiffViewer
                      diffText={activeDiff.text}
                      artifactId={activeDiffId}
                      onCopied={onCopied}
                    />
                  )}
                </>
              )}
            </div>
          )}

          {inspectorTab === 'validation' && (
            <div
              id="inspector-panel-validation"
              role="tabpanel"
              aria-labelledby="inspector-tab-validation"
              className="stack-sm"
            >
              {validationArtifacts.length === 0 ? (
                <p className="empty-copy">No validation log artifact was recorded for this run.</p>
              ) : (
                <>
                  <div className="spread">
                    <div className="row">
                      {validationArtifacts.length > 1 ? (
                        validationArtifacts.map((art, i) => (
                          <button
                            type="button"
                            key={art.id}
                            className="btn sm"
                            aria-pressed={activeValidationId === art.id}
                            onClick={() => setActiveValidationId(art.id)}
                          >
                            Log #{i + 1} ({formatBytes(art.sizeBytes)})
                          </button>
                        ))
                      ) : (
                        <span className="meta mono">
                          {formatBytes(validationArtifacts[0].sizeBytes)}
                        </span>
                      )}
                    </div>
                    <div className="row row-tight">
                      {activeValidation?.text && (
                        <CopyButton
                          text={activeValidation.text}
                          label="Copy log"
                          onCopied={onCopied}
                        />
                      )}
                      {activeValidationId && (
                        <a
                          className="btn quiet sm"
                          href={`/api/v1/artifacts/${encodeURIComponent(activeValidationId)}?download=1`}
                        >
                          <IconDownload size={13} className="icon-sm" />
                          <span>Download</span>
                        </a>
                      )}
                    </div>
                  </div>
                  {activeValidation?.loading && (
                    <p className="empty-copy" role="status">Loading validation log.</p>
                  )}
                  {activeValidation?.error && (
                    <div className="callout callout-error" role="alert">
                      <div className="spread">
                        <span className="body-sm">{activeValidation.error}</span>
                        <button
                          type="button"
                          className="btn sm"
                          onClick={() => void loadArtifact(activeValidationId, true)}
                        >
                          Retry
                        </button>
                      </div>
                    </div>
                  )}
                  {activeValidation?.text !== undefined && (
                    <ValidationLogViewer logText={activeValidation.text} />
                  )}
                </>
              )}
            </div>
          )}

          {inspectorTab === 'io' && (
            <div
              id="inspector-panel-io"
              role="tabpanel"
              aria-labelledby="inspector-tab-io"
              className="stack-md"
            >
              <div className="stack-xs">
                <div className="spread">
                  <h3>Trigger input</h3>
                  {run.inputJson && (
                    <CopyButton
                      text={prettyJSON(run.inputJson)}
                      label="Copy input"
                      onCopied={onCopied}
                    />
                  )}
                </div>
                {run.inputJson ? (
                  <pre className="code-block">{prettyJSON(run.inputJson)}</pre>
                ) : (
                  <p className="meta">No structured input JSON recorded.</p>
                )}
              </div>

              <div className="stack-xs rule">
                <div className="spread">
                  <h3>Agent output</h3>
                  {run.outputJson && (
                    <CopyButton
                      text={prettyJSON(run.outputJson)}
                      label="Copy output"
                      onCopied={onCopied}
                    />
                  )}
                </div>
                {run.outputJson ? (
                  <pre className="code-block">{prettyJSON(run.outputJson)}</pre>
                ) : (
                  <p className="meta">No structured output JSON recorded yet.</p>
                )}
              </div>

              <div className="stack-xs rule">
                <div className="spread">
                  <h3>Artifacts</h3>
                  <span className="meta mono">{artifacts.length} stored</span>
                </div>
                {artifacts.length === 0 ? (
                  <p className="meta">No artifacts attached to this run.</p>
                ) : (
                  <ul className="ruled-list">
                    {artifacts.map((art: ArtifactMeta) => (
                      <li key={art.id} className="ruled-row artifact-row">
                        <div className="min-w-0">
                          <div className="mono label-xs-strong truncate">{art.kind}</div>
                          <div className="meta mono truncate">
                            {art.id} · {art.contentType} · {formatBytes(art.sizeBytes)}
                          </div>
                        </div>
                        <div className="row row-tight">
                          <button
                            type="button"
                            className="btn quiet sm"
                            onClick={() => {
                              setInspectedArtifactId(art.id);
                              void loadArtifact(art.id);
                            }}
                          >
                            Preview
                          </button>
                          <a
                            className="btn quiet sm"
                            href={`/api/v1/artifacts/${encodeURIComponent(art.id)}?download=1`}
                          >
                            Download
                          </a>
                        </div>
                      </li>
                    ))}
                  </ul>
                )}

                {inspectedArtifactId && artifactsCache[inspectedArtifactId] && (
                  <div className="stack-xs mt-2">
                    <div className="spread">
                      <span className="meta mono">Preview: {inspectedArtifactId}</span>
                      {artifactsCache[inspectedArtifactId].text && (
                        <CopyButton
                          text={artifactsCache[inspectedArtifactId].text!}
                          label="Copy"
                          onCopied={onCopied}
                        />
                      )}
                    </div>
                    {artifactsCache[inspectedArtifactId].loading && (
                      <p className="meta" role="status">Loading artifact.</p>
                    )}
                    {artifactsCache[inspectedArtifactId].error && (
                      <div className="callout callout-error" role="alert">
                        <div className="spread">
                          <span className="body-sm">
                            {artifactsCache[inspectedArtifactId].error}
                          </span>
                          <button
                            type="button"
                            className="btn sm"
                            onClick={() => void loadArtifact(inspectedArtifactId, true)}
                          >
                            Retry
                          </button>
                        </div>
                      </div>
                    )}
                    {artifactsCache[inspectedArtifactId].text !== undefined && (
                      <pre className="code-block log-scroll">
                        {artifactsCache[inspectedArtifactId].text}
                      </pre>
                    )}
                  </div>
                )}
              </div>
            </div>
          )}
        </section>
      </div>
    </div>
  );
}

function StepDisclosure({
  step,
  modelVerifier,
  blobState,
  onLoadArtifact,
  onCopied,
}: {
  step: RunStep;
  modelVerifier?: string;
  blobState?: LoadedArtifact;
  onLoadArtifact: (id: string, force?: boolean) => Promise<void>;
  onCopied: (label: string) => void;
}) {
  const isPreCheck = step.kind === 'pre_check' || step.kind === 'precheck';
  const isAction = step.kind === 'action';
  const verifier = step.kind === 'verifier' ? parseVerifierPayload(step.payloadJson) : null;
  const preCheck = isPreCheck ? parsePreCheckStepPayload(step.payloadJson) : null;
  const actionStep = isAction ? parseActionStepPayload(step.payloadJson) : null;
  const metaParts: string[] = [];
  if (step.durationMs) metaParts.push(formatDurationMs(step.durationMs));
  if (step.costUsd) metaParts.push(formatUSD(step.costUsd));

  const detailMetaParts: string[] = [formatTimestamp(step.createdAt)];
  if (step.model) detailMetaParts.push(step.model);
  if (step.inputTokens) detailMetaParts.push(`${formatInt(step.inputTokens)} in`);
  if (step.outputTokens) detailMetaParts.push(`${formatInt(step.outputTokens)} out`);
  if (step.truncated) detailMetaParts.push('truncated');

  const cardClass = isPreCheck
    ? 'tool-card tool-card-precheck'
    : isAction
      ? 'tool-card tool-card-action'
      : 'tool-card';

  return (
    <details className={cardClass} open={step.kind === 'verifier' || isPreCheck || isAction}>
      <summary>
        <span className="meta mono step-seq">#{step.seq}</span>
        {isPreCheck && (
          <IconPreCheck size={14} className="icon-sm step-kind-icon step-kind-icon-precheck" />
        )}
        {isAction && (
          <IconAction size={14} className="icon-sm step-kind-icon step-kind-icon-action" />
        )}
        <span className="tool-title">{stepKindLabel(step.kind)}</span>
        <span className="tool-summary truncate">{step.name || step.model || ''}</span>
        {verifier && (
          <span className={`status ${verifier.verdict === 'approved' ? 'status-pass' : 'status-block'}`}>
            {verifier.verdict === 'approved'
              ? 'Approved'
              : verifier.verdict === 'error'
                ? 'Error'
                : 'Rejected'}
          </span>
        )}
        {preCheck && (
          <span className={`status ${preCheck.passed ? 'status-pass' : 'status-wait'}`}>
            {preCheck.passed ? '$0 Healthy' : 'Anomaly'}
          </span>
        )}
        {actionStep && (
          <span className={`status status-${actionStatusTone(actionStep.status)}`}>
            {formatActionStatus(actionStep.status)}
          </span>
        )}
        <span className="tool-end">
          {metaParts.length > 0 && <span className="meta mono step-meta-inline">{metaParts.join(' · ')}</span>}
          <span className="tool-chevron">
            <IconChevronDown size={14} className="icon-sm" />
          </span>
        </span>
      </summary>

      <div className="tool-body">
        <div className="spread">
          <span className="meta mono meta-pairs">
            {detailMetaParts.map((part, idx) => (
              <span key={idx}>{part}</span>
            ))}
          </span>
          {step.payloadJson && (
            <CopyButton text={prettyJSON(step.payloadJson)} label="Copy JSON" onCopied={onCopied} />
          )}
        </div>

        {verifier ? (
          <div className="verifier-block stack-xs">
            <div className="spread">
              <span className={`status ${verifier.verdict === 'approved' ? 'status-pass' : 'status-block'}`}>
                {verifier.verdict === 'approved'
                  ? 'Verifier approved'
                  : verifier.verdict === 'error'
                    ? 'Verifier error'
                    : 'Verifier rejected'}
              </span>
              {(step.model || modelVerifier) && (
                <span className="meta mono">{step.model || modelVerifier}</span>
              )}
            </div>
            {verifier.summary && <p className="body-sm">{verifier.summary}</p>}
            {verifier.issues.length > 0 && (
              <ul className="verifier-issues">
                {verifier.issues.map((issue, idx) => (
                  <li key={idx} className="body-sm">
                    {issue}
                  </li>
                ))}
              </ul>
            )}
            {step.payloadJson && (
              <details className="quiet-disclosure">
                <summary>Raw verifier JSON</summary>
                <pre className="code-block mt-1">{prettyJSON(step.payloadJson)}</pre>
              </details>
            )}
          </div>
        ) : preCheck ? (
          <div className="verifier-block stack-xs">
            <div className="spread">
              <span className={`status ${preCheck.passed ? 'status-pass' : 'status-wait'}`}>
                {preCheck.passed ? '$0 Healthy Short-Circuit' : 'Anomaly Detected'}
              </span>
              {preCheck.checkName && <span className="meta mono">{preCheck.checkName}</span>}
            </div>
            {preCheck.summary && <p className="body-sm">{preCheck.summary}</p>}
            {preCheck.error && <p className="body-sm text-blocked">{preCheck.error}</p>}
            {preCheck.checks.length > 0 && (
              <ul className="ruled-list">
                {preCheck.checks.map((chk, idx) => (
                  <li key={`${chk.name}-${idx}`} className="ruled-row spread">
                    <span className="mono body-xs">{chk.name}</span>
                    <span className={`status ${chk.passed ? 'status-pass' : 'status-wait'}`}>
                      {chk.passed ? 'Passed' : 'Anomaly'}
                    </span>
                  </li>
                ))}
              </ul>
            )}
            {step.payloadJson && (
              <details className="quiet-disclosure">
                <summary>Raw pre-check JSON</summary>
                <pre className="code-block mt-1">{prettyJSON(step.payloadJson)}</pre>
              </details>
            )}
          </div>
        ) : actionStep ? (
          <div className="verifier-block stack-xs">
            <div className="spread">
              <div className="row row-snug">
                {actionStep.action && <span className="subtle-tag mono">{actionStep.action}</span>}
                <span className={`status status-${actionStatusTone(actionStep.status)}`}>
                  {formatActionStatus(actionStep.status)}
                </span>
              </div>
              {actionStep.effectiveMode && <TrustModeBadge mode={actionStep.effectiveMode} />}
            </div>
            {actionStep.target && (
              <div className="meta mono wrap-anywhere">target {actionStep.target}</div>
            )}
            {actionStep.message && <p className="body-sm">{actionStep.message}</p>}
            {step.payloadJson && (
              <details className="quiet-disclosure">
                <summary>Raw action JSON</summary>
                <pre className="code-block mt-1">{prettyJSON(step.payloadJson)}</pre>
              </details>
            )}
          </div>
        ) : (
          step.payloadJson && <pre className="code-block">{prettyJSON(step.payloadJson)}</pre>
        )}

        {step.rawBlobId && (
          <div className="stack-xs">
            <div className="row">
              <button
                type="button"
                className="btn sm"
                onClick={() => void onLoadArtifact(step.rawBlobId!)}
                disabled={blobState?.loading}
              >
                {blobState?.loading
                  ? 'Loading raw artifact'
                  : blobState?.text !== undefined
                    ? 'Raw artifact loaded'
                    : 'Load full raw artifact'}
              </button>
              <a
                className="btn quiet sm"
                href={`/api/v1/artifacts/${encodeURIComponent(step.rawBlobId)}?download=1`}
              >
                Download raw
              </a>
            </div>
            {blobState?.error && (
              <div className="callout callout-error" role="alert">
                <div className="spread">
                  <span className="body-sm">{blobState.error}</span>
                  <button
                    type="button"
                    className="btn sm"
                    onClick={() => void onLoadArtifact(step.rawBlobId!, true)}
                  >
                    Retry
                  </button>
                </div>
              </div>
            )}
            {blobState?.text !== undefined && (
              <pre className="code-block log-scroll">{blobState.text}</pre>
            )}
          </div>
        )}
      </div>
    </details>
  );
}

function ValidationLogViewer({ logText }: { logText: string }) {
  const lines = logText.replace(/\r\n/g, '\n').split('\n');
  return (
    <div className="term-window">
      <div className="term-bar">
        <span className="term-dots" aria-hidden="true">
          <span />
          <span />
          <span />
        </span>
        <span>sandbox validation</span>
        <span>{lines.length} lines</span>
      </div>
      <pre className="term-body" role="region" tabIndex={0} aria-label="Validation output">{lines.map((line, idx) => {
        const lower = line.toLowerCase();
        const hasZeroErrors = /errors:\s*0\b/.test(lower) && /invalid:\s*0\b/.test(lower);
        const isErr =
          !hasZeroErrors &&
          (/\b(error|errors|failed|fatal)\b/.test(lower) || /exit code\s+[1-9]/.test(lower));
        let cls = 'term-line';
        if (isErr) {
          cls += ' term-err';
        } else if (lower.startsWith('$ ')) {
          cls += ' term-prompt';
        } else if (hasZeroErrors || lower.includes('passed') || lower.includes('valid')) {
          cls += ' term-ok';
        }
        return (
          <span key={idx} className={cls}><span className="term-ln" aria-hidden="true" data-gutter={String(idx + 1)} /><span>{line || ' '}</span></span>
        );
      })}</pre>
    </div>
  );
}
