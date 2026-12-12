import { useEffect, useLayoutEffect, useRef, useState, type PointerEvent as ReactPointerEvent } from 'react';
import { latestDiffArtifact } from '../api';
import {
  absTime,
  ago,
  elapsed,
  isRunning,
  isWaiting,
  MAX_DIFF_LINES,
  parseUnifiedDiff,
  phase,
  runHeadline,
  runProposal,
  safeHttpUrl,
  shortDigest,
  target,
  until,
  untilMinutes,
  usd,
} from '../format';
import type { Evidence, Run, RunDetail, RunStep, TrustDecision } from '../types';
import type { InspectorTab } from '../urlState';
import { ActivityLog } from './ActivityLog';
import { Badge, Copy, Pass, PhaseBadge, TrustLabel } from './Badge';
import { useMobileSheetFocus } from './Dialogs';
import { BackIcon, ExpandIcon } from './Icons';
import { Tabs } from './Tabs';

export interface DetailError {
  status: number;
  message: string;
  runId: string;
  retryable: boolean;
}

export type InspectorMode = 'focus' | 'float' | 'mini';

export interface InspectorProps {
  selectedRunId?: string | null;
  selectedRun: Run | null;
  detail: RunDetail | null;
  detailError?: DetailError | null;
  diff: string | null;
  diffError?: string | null;
  loading: boolean;
  loadingDiff?: boolean;
  readOnly: boolean;
  busy: boolean;
  canDecide: boolean;
  armedApprove: boolean;
  rejectOpen: boolean;
  tab: InspectorTab;
  onTabChange: (tab: InspectorTab) => void;
  onApproveClick: () => void;
  onCancelApproveArm: () => void;
  onRejectOpenChange: (open: boolean) => void;
  onRejectSubmit: (comment: string) => void;
  onCancelRun: (runId: string) => void;
  onRetryRun: (runId: string) => void;
  onExpandDiff: () => void;
  onRetryDiff?: () => void;
  onRetryDetail?: () => void;
  onClearSelection?: () => void;
  clearSelectionLabel?: string;
  onCloseSheet?: () => void;
  isMobileSheet?: boolean;
  mode?: InspectorMode;
  onModeChange?: (mode: InspectorMode) => void;
  onPrevRun?: () => void;
  onNextRun?: () => void;
  hasPrevRun?: boolean;
  hasNextRun?: boolean;
  now: number;
}



function evidenceVerdict(ev?: Evidence): [string, 'ok' | 'warn' | 'fail' | 'dim'] {
  if (!ev || !ev.verdictDigest) return ['No sandbox verdict', 'dim'];
  if (
    ev.dryRunPassed === false ||
    ev.secretScanPassed === false ||
    (ev.validatorExitCode !== undefined && ev.validatorExitCode !== 0)
  ) {
    return ['Fail', 'fail'];
  }
  if (ev.validatorCommand && ev.validatorExitCode === undefined) return ['Partial', 'warn'];
  const hasPassingCheck =
    ev.dryRunPassed === true || ev.secretScanPassed === true || ev.validatorExitCode === 0;
  if (!hasPassingCheck) return ['Partial', 'warn'];
  return ['Verified', 'ok'];
}

function skippedFooterLabel(run: Run, steps: RunStep[]): string {
  const fromError = run.error?.trim();
  if (fromError) return `Skipped: ${fromError}`;
  if (run.outputJson) {
    try {
      const out = JSON.parse(run.outputJson) as Record<string, unknown>;
      const reason =
        (typeof out.reason === 'string' && out.reason.trim()) ||
        (typeof out.summary === 'string' && out.summary.trim()) ||
        '';
      if (reason) return `Skipped: ${reason}`;
    } catch {
      // Ignore malformed JSON.
    }
  }
  const preCheckStep = steps.find((s) => s.kind === 'pre_check');
  if (preCheckStep?.payloadJson) {
    try {
      const payload = JSON.parse(preCheckStep.payloadJson) as Record<string, unknown>;
      const reason =
        (typeof payload.reason === 'string' && payload.reason.trim()) ||
        (typeof payload.summary === 'string' && payload.summary.trim()) ||
        '';
      if (reason) return `Skipped: ${reason}`;
    } catch {
      // Ignore malformed JSON.
    }
  }
  const fromRootCause = run.rootCause?.trim();
  if (fromRootCause) return `Skipped: ${fromRootCause}`;
  return 'Skipped';
}

function TrustSummary({ td }: { td?: TrustDecision }) {
  if (!td) return <span className="muted">Not recorded</span>;
  return (
    <span className="trust-inline">
      <TrustLabel level={td.effective} />
      {td.requested && td.requested !== td.effective ? (
        <span className="muted">requested {td.requested}</span>
      ) : null}
    </span>
  );
}

function EvidenceChecks({ ev, egress }: { ev?: Evidence; egress: string }) {
  const exit = ev?.validatorExitCode;
  return (
    <dl className="ev-checks">
      <div><dt>Dry run</dt><dd><Pass value={ev?.dryRunPassed} none="Unknown" /></dd></div>
      <div><dt>Secret scan</dt><dd><Pass value={ev?.secretScanPassed} none="Unknown" /></dd></div>
      <div><dt>Egress</dt><dd>{egress || 'Unknown'}</dd></div>
      <div>
        <dt>Validator</dt>
        <dd className={exit === undefined ? 'muted' : exit === 0 ? 'b-ok' : 'b-fail'}>
          {exit !== undefined ? `Exit ${exit}` : ev?.validatorCommand || !ev ? 'Unknown' : 'Not run'}
        </dd>
      </div>
    </dl>
  );
}

function DiffPanel({
  run,
  text,
  error,
  loading,
  artifactId,
  onExpand,
  onRetry,
}: {
  run: Run;
  text: string | null;
  error?: string | null;
  loading: boolean;
  artifactId: string | null;
  onExpand: () => void;
  onRetry?: () => void;
}) {
  const viewport = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const body = viewport.current;
    const change = body?.querySelector<HTMLElement>('.add, .del');
    if (!body || !change) return;
    const header = change.parentElement?.querySelector<HTMLElement>('.diff-file-head');
    const headerHeight = header?.offsetHeight ?? 0;
    const contextLines = Math.floor((body.clientHeight - headerHeight) / change.offsetHeight / 2) - 1;
    // Scroll only the local excerpt. Never move the inspector or the page.
    body.scrollTop = change.offsetTop - headerHeight - Math.max(0, contextLines) * change.offsetHeight;
  }, [text, artifactId]);

  if (error) {
    return (
      <div className="failure-block" role="alert">
        <h3>Could not load diff</h3>
        <p>{error}</p>
        {onRetry ? (
          <button type="button" className="btn btn-sm mt-2" onClick={onRetry}>
            Retry
          </button>
        ) : null}
      </div>
    );
  }
  if (text === null) {
    if (loading) {
      return <p className="empty-inline diff-loading">Loading diff.</p>;
    }
    if (run.trustDecision?.effective === 'Observe') {
      return <p className="empty-inline">Observe run, findings only.</p>;
    }
    if (run.phase === 'Failed') {
      return <p className="empty-inline">Failed before a diff was produced.</p>;
    }
    if (run.prUrl) {
      const prHref = safeHttpUrl(run.prUrl);
      return (
        <p className="empty-inline">
          Diff not stored, open the{' '}
          {prHref ? (
            <a className="link" href={prHref} target="_blank" rel="noopener noreferrer">
              pull request #{run.prNumber}
            </a>
          ) : (
            <span>pull request #{run.prNumber}</span>
          )}
          .
        </p>
      );
    }
    return <p className="empty-inline">No diff recorded for this run.</p>;
  }

  const parsed = parseUnifiedDiff(text);
  return (
    <div className="diff mono">
      <div ref={viewport} className="diff-body" role="region" tabIndex={0} aria-label="Proposed diff">
        {parsed.files.map((f) => (
          <div key={f.path} className="diff-file">
            <div className="diff-file-head">
              <span className="file">{f.path.split('/').map((part, index) => (
                <span key={index}>{index > 0 ? <>/<wbr /></> : null}{part}</span>
              ))}</span>
              <span className="nw">+{f.adds} -{f.dels}</span>
              <button type="button" className="diff-expand-btn" onClick={onExpand} title="Expand diff (x)">
                <ExpandIcon />
                Expand
                <span className="kbd">x</span>
              </button>
            </div>
            {f.lines.map((l, idx) => (
              <div key={idx} className={`dl dl-num ${l.kind !== 'ctx' ? l.kind : ''}`}>
                <span className="ln">{l.oldNum ?? ''}</span>
                <span className="ln">{l.newNum ?? ''}</span>
                <span className="sg">{l.sign}</span>
                <span className="tx">{l.body}</span>
              </div>
            ))}
          </div>
        ))}
        {parsed.truncated ? (
          <div className="diff-trunc">
            <span>
              Showing {MAX_DIFF_LINES} of {parsed.totalLines} lines.{' '}
            </span>
            <button type="button" className="link" onClick={onExpand}>
              View full diff
            </button>
            {artifactId ? (
              <>
                {' · '}
                <a
                  className="link"
                  href={`/api/v1/artifacts/${encodeURIComponent(artifactId)}`}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  Open raw artifact
                </a>
              </>
            ) : null}
          </div>
        ) : null}
      </div>
    </div>
  );
}

export function Inspector(p: InspectorProps) {
  const d = p.detail;
  // Swap header immediately to list run data so header and highlighted row never disagree (P1-6).
  const matchedDetail =
    d &&
    (p.selectedRun
      ? d.run.id === p.selectedRun.id
      : p.selectedRunId
        ? d.run.id === p.selectedRunId || d.run.name === p.selectedRunId
        : true)
      ? d
      : null;
  const run = p.selectedRun ?? matchedDetail?.run ?? null;
  const ev = matchedDetail?.evidence ?? run?.evidence;
  const td = matchedDetail?.trustDecision ?? run?.trustDecision;
  const ver = matchedDetail?.verification ?? run?.verification;
  const steps = matchedDetail?.steps ?? [];
  const [verdictLabel, verdictTone] = evidenceVerdict(ev);
  const waiting = isWaiting(run ?? undefined);
  const running = isRunning(run ?? undefined);
  const matchedDiff = matchedDetail ? p.diff : null;
  const diffArt = matchedDetail ? latestDiffArtifact(matchedDetail) : null;
  const prHref = safeHttpUrl(run?.prUrl);

  const [rejectReason, setRejectReason] = useState('');
  const [cancelArmed, setCancelArmed] = useState(false);
  const [retryArmed, setRetryArmed] = useState(false);
  const rejectInputRef = useRef<HTMLInputElement>(null);
  const backBtnRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    setRejectReason('');
    setCancelArmed(false);
    setRetryArmed(false);
  }, [run?.id]);

  useEffect(() => {
    if (p.rejectOpen) {
      window.requestAnimationFrame(() => rejectInputRef.current?.focus());
    }
  }, [p.rejectOpen]);

  const egressLabel = ev?.egressHosts?.join(', ') || (ev?.sandboxProviders?.length
    ? 'Brokered'
    : ev?.egressHosts ? 'None' : '');
  const required = matchedDetail?.approval?.requiredApprovals;
  const expiryMins = untilMinutes(matchedDetail?.approval?.expiresAt, p.now);
  const expirySoon = expiryMins !== null && expiryMins < 10;

  const mode: InspectorMode = p.isMobileSheet ? 'focus' : (p.mode ?? 'focus');
  const isFloat = !p.isMobileSheet && mode === 'float';
  const isMini = !p.isMobileSheet && mode === 'mini';
  const isFocusModal = !p.isMobileSheet && mode === 'focus';

  // Floating pop-out window geometry (persisted in localStorage)
  const [floatRect, setFloatRect] = useState<{ x: number; y: number; w: number; h: number }>(() => {
    const defW = 580;
    const defH = 660;
    if (typeof window === 'undefined') return { x: 820, y: 80, w: defW, h: defH };
    try {
      const saved = JSON.parse(localStorage.getItem('proba-float-rect') || 'null');
      if (saved && typeof saved.x === 'number' && typeof saved.w === 'number') {
        const w = Math.min(Math.max(440, saved.w), Math.max(440, window.innerWidth - 24));
        const h = Math.min(Math.max(380, saved.h), Math.max(380, window.innerHeight - 24));
        const x = Math.min(Math.max(12, saved.x), Math.max(12, window.innerWidth - w - 12));
        const y = Math.min(Math.max(12, saved.y), Math.max(12, window.innerHeight - h - 12));
        return { x, y, w, h };
      }
    } catch {
      // Ignore invalid localStorage payload.
    }
    return {
      x: Math.max(24, window.innerWidth - defW - 24),
      y: Math.max(24, window.innerHeight - defH - 24),
      w: Math.min(defW, window.innerWidth - 48),
      h: Math.min(defH, window.innerHeight - 48),
    };
  });

  const dragRef = useRef<{
    kind: 'drag' | 'resize';
    startX: number;
    startY: number;
    orig: { x: number; y: number; w: number; h: number };
  } | null>(null);
  const [dragging, setDragging] = useState(false);

  const persistFloatRect = (rect: { x: number; y: number; w: number; h: number }) => {
    try {
      localStorage.setItem('proba-float-rect', JSON.stringify(rect));
    } catch {
      // Ignore storage quota errors.
    }
  };

  const onDragStart = (e: ReactPointerEvent<HTMLElement>) => {
    if (!isFloat) return;
    if ((e.target as Element).closest('button, a, input, select')) return;
    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    dragRef.current = { kind: 'drag', startX: e.clientX, startY: e.clientY, orig: { ...floatRect } };
    setDragging(true);
  };

  const onResizeStart = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!isFloat) return;
    e.preventDefault();
    e.stopPropagation();
    e.currentTarget.setPointerCapture(e.pointerId);
    dragRef.current = { kind: 'resize', startX: e.clientX, startY: e.clientY, orig: { ...floatRect } };
    setDragging(true);
  };

  const onPointerMove = (e: ReactPointerEvent<HTMLElement>) => {
    const st = dragRef.current;
    if (!st) return;
    const dx = e.clientX - st.startX;
    const dy = e.clientY - st.startY;
    if (st.kind === 'drag') {
      const x = Math.min(Math.max(12, st.orig.x + dx), Math.max(12, window.innerWidth - 180));
      const y = Math.min(Math.max(12, st.orig.y + dy), Math.max(12, window.innerHeight - 72));
      setFloatRect((prev) => ({ ...prev, x, y }));
    } else {
      const maxW = Math.max(440, window.innerWidth - st.orig.x - 12);
      const maxH = Math.max(380, window.innerHeight - st.orig.y - 12);
      const w = Math.min(maxW, Math.max(440, st.orig.w + dx));
      const h = Math.min(maxH, Math.max(380, st.orig.h + dy));
      setFloatRect((prev) => ({ ...prev, w, h }));
    }
  };

  const onPointerEnd = (e: ReactPointerEvent<HTMLElement>) => {
    if (!dragRef.current) return;
    if (e.currentTarget.hasPointerCapture(e.pointerId)) {
      e.currentTarget.releasePointerCapture(e.pointerId);
    }
    dragRef.current = null;
    setDragging(false);
    persistFloatRect(floatRect);
  };

  const isSplitPane = !p.isMobileSheet && (isFocusModal || (isFloat && floatRect.w >= 860));
  const rightTab: 'change' | 'evidence' = p.tab === 'evidence' ? 'evidence' : 'change';

  useMobileSheetFocus(Boolean(p.isMobileSheet), run?.id ?? p.detailError?.runId ?? null, backBtnRef);

  // Floating Mini Live Pill HUD (persists while browsing other views!)
  if (isMini && run) {
    return (
      <aside className="insp-mini-hud" aria-label="Minimized run monitor">
        <button
          type="button"
          className="insp-mini-main"
          onClick={() => p.onModeChange?.('float')}
          title="Restore floating run window"
        >
          <span className={`insp-mini-dot${running ? ' is-live' : run.phase === 'Failed' || run.phase === 'Rejected' ? ' is-fail' : run.phase === 'WaitingApproval' ? ' is-warn' : ' is-ok'}`} aria-hidden="true" />
          <span className="insp-mini-copy">
            <span className="insp-mini-r1">
              <strong className="mono" title={run.name}>{run.name}</strong>
              <span className="muted mono">{running ? elapsed(run.startedAt, p.now) : phase(run.phase)[0]}</span>
            </span>
            <span className="insp-mini-r2" title={runProposal(run, steps)}>{runHeadline(run, steps)}</span>
          </span>
        </button>
        <div className="insp-mini-actions">
          <button
            type="button"
            className="insp-win-btn"
            onClick={() => p.onModeChange?.('float')}
            aria-label="Open floating window"
            title="Open floating window"
          >
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
              <rect x="2.2" y="3" width="11.6" height="10" rx="2" stroke="currentColor" strokeWidth="1.4" />
              <path d="M2.2 6.2h11.6" stroke="currentColor" strokeWidth="1.3" />
            </svg>
          </button>
          <button
            type="button"
            className="insp-win-btn"
            onClick={() => p.onModeChange?.('focus')}
            aria-label="Expand to focus view"
            title="Expand to focus view"
          >
            <ExpandIcon />
          </button>
          {p.onCloseSheet ? (
            <button
              type="button"
              className="insp-win-btn"
              onClick={p.onCloseSheet}
              aria-label="Close run inspector"
              title="Close"
            >
              ×
            </button>
          ) : null}
        </div>
      </aside>
    );
  }

  const changeSection = run ? (
    <div className="insp-change">
      <div className="lead-block">
        <p className="lead-title">{runProposal(run, steps)}</p>
        <dl className="lead-meta">
          <div>
            <dt>Trigger</dt>
            <dd data-allow-clip title={run.triggerSource || 'Manual'}>{run.triggerSource || 'Manual'}</dd>
          </div>
          <div>
            <dt>Target</dt>
            <dd className="mono" data-allow-clip title={target(run)}>{target(run)}</dd>
          </div>
          <div>
            <dt>Model</dt>
            <dd data-allow-clip title={run.modelPrimary || 'Default'}>{run.modelPrimary || 'Default'}</dd>
          </div>
        </dl>
      </div>

      {run.phase === 'Failed' && run.error ? (
        <div className="failure-block" role="alert">
          <h3>Failure</h3>
          <p>{run.error}</p>
        </div>
      ) : run.phase === 'Cancelled' && run.error ? (
        <div className="cancel-reason-block">
          <h3>Cancellation reason</h3>
          <p>{run.error}</p>
        </div>
      ) : null}

      {ver || run.prUrl ? (
        <div className="outcome-strip">
          {run.prUrl ? (
            <div className="outcome-row">
              <span className="k">Pull request</span>
              <span className="v">
                {prHref ? (
                  <a className="link" href={prHref} target="_blank" rel="noopener noreferrer">
                    #{run.prNumber}
                  </a>
                ) : (
                  <span>#{run.prNumber}</span>
                )}
                {run.prState ? <span className="ink2"> ({run.prState})</span> : null}
              </span>
            </div>
          ) : null}
          {ver ? (
            <div className="outcome-row">
              <span className="k">Verification</span>
              <span className="v">
                <Badge tone={ver.state === 'Verified' ? 'ok' : ver.state === 'Failed' || ver.state === 'Reverted' ? 'fail' : 'warn'}>
                  {ver.state}
                </Badge>
                {ver.message ? <span className="ink2"> {ver.message}</span> : null}
                {ver.commitSha ? <span className="mono muted"> {ver.commitSha.slice(0, 7)}</span> : null}
              </span>
            </div>
          ) : null}
        </div>
      ) : null}

      {running && !isSplitPane ? (
        <div className="insp-sec">
          <ActivityLog
            run={run}
            detail={matchedDetail}
            steps={steps}
            evidence={ev}
            running={true}
            compact={true}
            elapsedLabel={`Working ${elapsed(run.startedAt, p.now)}`}
          />
        </div>
      ) : !running ? (
        <div className="insp-sec insp-diff-sec">
          <h3>
            <span>Proposed diff</span>
            {prHref ? (
              <a className="link aside" href={prHref} target="_blank" rel="noopener noreferrer">
                Pull request #{run.prNumber}
              </a>
            ) : run.prUrl ? (
              <span className="aside ink2">Pull request #{run.prNumber}</span>
            ) : null}
          </h3>
          <DiffPanel
            run={run}
            text={matchedDiff}
            error={p.diffError}
            loading={Boolean(p.loadingDiff) || (!matchedDetail && !p.detailError && (p.loading || Boolean(ev?.diffFiles)))}
            artifactId={diffArt?.id ?? null}
            onExpand={p.onExpandDiff}
            onRetry={p.onRetryDiff}
          />
        </div>
      ) : (
        <div className="insp-sec">
          <div className="empty-state">
            <strong>Run in progress</strong>
            <span className="muted">Proposed diff and verification verdict will appear here once the sandbox finishes.</span>
          </div>
        </div>
      )}

      {!running || ev?.verdictDigest ? (
        <div className="ev-strip">
          <div className="ev-strip-head">
            <h3>Evidence contract</h3>
            <Badge tone={verdictTone}>{verdictLabel}</Badge>
          </div>
          <EvidenceChecks ev={ev} egress={egressLabel} />
          {ev?.verdictDigest ? (
            <div className="ev-digest-row">
              <span>Verdict <span className="mono">{shortDigest(ev.verdictDigest)}</span></span>
              <Copy text={ev.verdictDigest} label="verdict digest" />
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  ) : null;

  const evidenceSection = run ? (
    <div className="insp-sec">
      <h3>
        <span>Evidence contract</span>
        <Badge tone={verdictTone}>{verdictLabel}</Badge>
      </h3>
      <div className="kv">
        <span className="k">Dry run</span>
        <span className="v">
          <Pass value={ev?.dryRunPassed} none="Unknown" />
        </span>
        <span className="k">Secret scan</span>
        <span className="v">
          <Pass value={ev?.secretScanPassed} none="Unknown" />
        </span>
        <span className="k">Sandbox</span>
        <span className="v mono">
          {ev?.sandboxClass ? `${ev.sandboxClass}${ev.sandboxClaimName ? ` (${ev.sandboxClaimName})` : ''}` : <span className="muted">None</span>}
        </span>
        <span className="k">Sandbox egress</span>
        <span className="v">{egressLabel || <span className="muted">Not recorded</span>}</span>
        {ev?.sandboxProviders?.length ? (
          <>
            <span className="k">Brokered by</span>
            <span className="v mono">{ev.sandboxProviders.join(', ')}</span>
          </>
        ) : null}
        <span className="k">Validator</span>
        <span className="v mono">
          {ev?.validatorCommand
            ? ev.validatorExitCode !== undefined
              ? `${ev.validatorCommand} (exit ${ev.validatorExitCode})`
              : ev.validatorCommand
            : <span className="muted">Not run</span>}
        </span>
        <span className="k">Diff size</span>
        <span className="v mono">
          {ev?.diffFiles !== undefined
            ? `${ev.diffFiles} ${ev.diffFiles === 1 ? 'file' : 'files'}, ${ev.diffLines ?? 0} ${
                (ev.diffLines ?? 0) === 1 ? 'line' : 'lines'
              }`
            : <span className="muted">Not recorded</span>}
        </span>
        <span className="k">Recorded</span>
        <span className="v" title={absTime(ev?.recordedAt)}>
          {ev?.recordedAt ? `${ago(ev.recordedAt, p.now)} (${absTime(ev.recordedAt)})` : <span className="muted">Not recorded</span>}
        </span>
      </div>

      <h3 className="mt-5">
        <span>Trust decision</span>
      </h3>
      <div className="kv">
        <span className="k">Effective</span>
        <span className="v">
          <TrustSummary td={td} />
        </span>
        <span className="k">Reason</span>
        <span className="v">{td?.reason || <span className="muted">Not recorded</span>}</span>
        {td?.blockedBy ? (
          <>
            <span className="k">Blocked by</span>
            <span className="v mono">{td.blockedBy}</span>
          </>
        ) : null}
        {td?.freezeActive ? (
          <>
            <span className="k">Change freeze</span>
            <span className="v"><Badge tone="warn">Active</Badge></span>
          </>
        ) : null}
        {td?.killSwitchActive ? (
          <>
            <span className="k">Kill switch</span>
            <span className="v"><Badge tone="warn">Active</Badge></span>
          </>
        ) : null}
        {td?.budgetExceeded ? (
          <>
            <span className="k">Budget</span>
            <span className="v"><Badge tone="fail">Exceeded</Badge></span>
          </>
        ) : null}
      </div>

      <h3 className="mt-5">Digests</h3>
      <dl className="evidence-digests">
        {Object.entries({
          Verdict: ev?.verdictDigest,
          Inputs: ev?.inputsDigest,
          Model: ev?.modelDigest,
          Bundle: ev?.bundleDigest,
        }).map(([label, digest]) => (
          <div key={label}>
            <dt>{label}</dt>
            <dd>
              {digest ? (
                <>
                  <span className="mono">{digest}</span>
                  <Copy text={digest} label={`${label.toLowerCase()} digest`} />
                </>
              ) : <span className="muted">Not recorded</span>}
            </dd>
          </div>
        ))}
      </dl>
    </div>
  ) : null;

  const panelClass = `inspector${isFocusModal ? ' insp-focus' : ''}${isFloat ? ' insp-float' : ''}${isSplitPane ? ' is-split' : ''}${dragging ? ' is-dragging' : ''}`;
  const floatStyle = isFloat
    ? { left: `${floatRect.x}px`, top: `${floatRect.y}px`, width: `${floatRect.w}px`, height: `${floatRect.h}px` }
    : undefined;

  const panelNode = (
    <section
      className={panelClass}
      style={floatStyle}
      aria-label="Run inspector"
      role={p.isMobileSheet || isFocusModal ? 'dialog' : 'region'}
      aria-modal={p.isMobileSheet || isFocusModal ? true : undefined}
    >
      <header
        className={`insp-head${isFloat ? ' is-draggable' : ''}`}
        onPointerDown={onDragStart}
        onPointerMove={onPointerMove}
        onPointerUp={onPointerEnd}
        onPointerCancel={onPointerEnd}
      >
        <div className="insp-r1">
          <div className="insp-r1-l">
            {p.isMobileSheet && p.onCloseSheet ? (
              <button
                ref={backBtnRef}
                type="button"
                className="sheet-back"
                onClick={p.onCloseSheet}
                aria-label="Back to runs"
              >
                <BackIcon />
                <span>Runs</span>
              </button>
            ) : null}
            {isFloat ? (
              <span className="insp-grip" aria-hidden="true" title="Drag window">
                <svg width="10" height="14" viewBox="0 0 10 14" fill="currentColor">
                  <circle cx="2.5" cy="3" r="1.15" />
                  <circle cx="7.5" cy="3" r="1.15" />
                  <circle cx="2.5" cy="7" r="1.15" />
                  <circle cx="7.5" cy="7" r="1.15" />
                  <circle cx="2.5" cy="11" r="1.15" />
                  <circle cx="7.5" cy="11" r="1.15" />
                </svg>
              </span>
            ) : null}
            <h2 className="insp-id mono" title={run ? run.name : p.detailError?.runId}>
              {run ? run.name : p.detailError ? p.detailError.runId : 'No run selected'}
            </h2>
            {run ? <PhaseBadge phase={run.phase} /> : p.detailError ? <Badge tone="fail">{p.detailError.status === 404 ? 'Not found' : 'Error'}</Badge> : null}
          </div>

          {!p.isMobileSheet ? (
            <div className="insp-win-controls">
              {p.onPrevRun || p.onNextRun ? (
                <div className="insp-step-group" role="group" aria-label="Step between runs">
                  <button
                    type="button"
                    className="insp-win-btn"
                    disabled={!p.hasPrevRun}
                    onClick={p.onPrevRun}
                    aria-label="Previous run"
                    title="Previous run (k)"
                  >
                    ‹
                  </button>
                  <button
                    type="button"
                    className="insp-win-btn"
                    disabled={!p.hasNextRun}
                    onClick={p.onNextRun}
                    aria-label="Next run"
                    title="Next run (j)"
                  >
                    ›
                  </button>
                </div>
              ) : null}

              {p.onModeChange && run ? (
                isFloat ? (
                  <>
                    <button
                      type="button"
                      className="insp-win-btn insp-win-labeled"
                      onClick={() => p.onModeChange?.('mini')}
                      title="Minimize to live corner pill"
                    >
                      Minimize
                    </button>
                    <button
                      type="button"
                      className="insp-win-btn insp-win-labeled"
                      onClick={() => p.onModeChange?.('focus')}
                      title="Expand to 2-pane focus workspace"
                    >
                      Focus
                    </button>
                  </>
                ) : (
                  <button
                    type="button"
                    className="insp-win-btn insp-win-labeled"
                    onClick={() => p.onModeChange?.('float')}
                    title="Pop out into a draggable floating window"
                  >
                    Pop out
                  </button>
                )
              ) : null}

              {p.onCloseSheet ? (
                <button
                  type="button"
                  className="insp-win-btn insp-win-close"
                  onClick={p.onCloseSheet}
                  aria-label="Close inspector"
                  title="Close (Esc)"
                >
                  ×
                </button>
              ) : null}
            </div>
          ) : null}
        </div>
        <div className="parts">
          {run ? (
            <>
              <span title="Automation">{run.policyName}</span>
              <span className="sep" aria-hidden="true">/</span>
              <span className="ink2" title="Namespace">{run.namespace}</span>
              <span className="sep" aria-hidden="true">/</span>
              <span title={`Started ${absTime(run.startedAt)}`}>{ago(run.startedAt, p.now)}</span>
              <span className="sep" aria-hidden="true">/</span>
              <span className="mono" title="Model cost">{usd(run.costUsd)}</span>
            </>
          ) : p.detailError ? (
            <span className="muted">
              {p.detailError.status === 404 ? 'Run is unavailable' : 'Could not load run detail'}
            </span>
          ) : (
            <span className="muted">Select a run to inspect</span>
          )}
        </div>
      </header>

      {run && !isSplitPane ? (
        <div className="insp-tabs-bar">
          <Tabs<InspectorTab>
            label="Inspector views"
            idPrefix="insp-tab"
            panelId="insp-panel"
            value={p.tab}
            onChange={p.onTabChange}
            items={[
              { key: 'change', label: 'Change' },
              { key: 'evidence', label: 'Evidence' },
              { key: 'trace', label: `Activity (${steps.length || run.steps})` },
            ]}
          />
          {p.loading ? <div className="insp-progress" aria-hidden="true" /> : null}
        </div>
      ) : null}

      {isSplitPane && run ? (
        <div className={`insp-split-body${p.loading ? ' is-loading' : ''}`} aria-busy={p.loading}>
          <div className="insp-split-left">
            <ActivityLog
              run={run}
              detail={matchedDetail}
              steps={steps}
              evidence={ev}
              running={running}
              elapsedLabel={running ? `Working ${elapsed(run.startedAt, p.now)}` : undefined}
            />
          </div>
          <div className="insp-split-right">
            <div className="insp-split-right-tabs">
              <Tabs<'change' | 'evidence'>
                label="Run details"
                idPrefix="insp-split-tab"
                panelId="insp-split-panel"
                value={rightTab}
                onChange={(t) => p.onTabChange(t)}
                items={[
                  { key: 'change', label: 'Change & diff' },
                  { key: 'evidence', label: 'Evidence & trust' },
                ]}
              />
            </div>
            <div id="insp-split-panel" className="insp-split-right-body">
              {p.detailError ? (
                <div className="failure-block insp-inline-err" role="alert">
                  <h3>Could not load full run detail</h3>
                  <p>{p.detailError.message}</p>
                  {p.detailError.retryable && p.onRetryDetail ? (
                    <div className="insp-error-actions">
                      <button type="button" className="btn btn-sm" onClick={p.onRetryDetail}>
                        Retry
                      </button>
                    </div>
                  ) : null}
                </div>
              ) : null}
              {rightTab === 'change' ? changeSection : evidenceSection}
            </div>
          </div>
        </div>
      ) : (
        <div
          key={`${run?.id}-${p.tab}`}
          id="insp-panel"
          role="tabpanel"
          aria-labelledby={`insp-tab-${p.tab}`}
          className={`insp-body${p.loading ? ' is-loading' : ''}`}
          aria-busy={p.loading}
        >
          {run ? (
            <div>
              {p.detailError ? (
                <div className="failure-block insp-inline-err" role="alert">
                  <h3>Could not load full run detail</h3>
                  <p>{p.detailError.message}</p>
                  {p.detailError.retryable && p.onRetryDetail ? (
                    <div className="insp-error-actions">
                      <button type="button" className="btn btn-sm" onClick={p.onRetryDetail}>
                        Retry
                      </button>
                    </div>
                  ) : null}
                </div>
              ) : null}
              {p.tab === 'change' ? changeSection : null}
              {p.tab === 'evidence' ? evidenceSection : null}
              {p.tab === 'trace' ? (
                <div className="insp-sec">
                  <ActivityLog
                    run={run}
                    detail={matchedDetail}
                    steps={steps}
                    evidence={ev}
                    running={running}
                    elapsedLabel={running ? `Working ${elapsed(run.startedAt, p.now)}` : undefined}
                  />
                </div>
              ) : null}
            </div>
          ) : p.detailError ? (
          <div className="insp-error" role="alert">
            <h3>{p.detailError.status === 404 ? 'Run not found' : 'Could not load run detail'}</h3>
            <p>
              {p.detailError.status === 404
                ? `Run "${p.detailError.runId}" is no longer available or was pruned from history.`
                : p.detailError.message}
            </p>
            <div className="insp-error-actions">
              {p.detailError.retryable && p.onRetryDetail ? (
                <button type="button" className="btn-primary btn-sm-h" onClick={p.onRetryDetail}>
                  Retry
                </button>
              ) : null}
              {p.onClearSelection ? (
                <button type="button" className="btn btn-sm-h" onClick={p.onClearSelection}>
                  {p.clearSelectionLabel ?? 'Back to runs'}
                </button>
              ) : null}
            </div>
          </div>
        ) : (
          <div className="empty-inline">
            <strong>Nothing to inspect</strong>
            Runs appear here as soon as an Automation fires. Check <span className="mono">kubectl get frun -A</span> if you expected one.
          </div>
        )}
      </div>
      )}

      {/* P1-3 State-specific footer: no disabled Approve or Reject buttons */}
      {run && (!waiting || matchedDetail || p.detailError) ? (
        <footer className="insp-foot">
          {waiting && matchedDetail?.approval?.state && matchedDetail.approval.state !== 'Pending' ? (
            <div className="foot-outcome">
              <span>
                {matchedDetail.approval.state === 'Approved'
                  ? `Approved${matchedDetail.approval.decidedBy ? ` by ${matchedDetail.approval.decidedBy}` : ''}, resuming run`
                  : matchedDetail.approval.state === 'Rejected'
                    ? `Rejected${matchedDetail.approval.decidedBy ? ` by ${matchedDetail.approval.decidedBy}` : ''}, finalising`
                    : `Approval ${matchedDetail.approval.state.toLowerCase()}`}
              </span>
            </div>
          ) : waiting ? (
            <>
              <div className="trust-note">
                <div className="trust-note-sentence">
                  <strong>Approval required</strong>
                  {td ? <span>{td.requested && td.requested !== td.effective ? `${td.requested} → ` : ''}{td.effective}</span> : null}
                  {td?.blockedBy ? <span className="mono">{td.blockedBy}</span> : null}
                </div>
                <div className="trust-note-sentence">
                  {required ? <span>Quorum: {required} {required === 1 ? 'approval' : 'approvals'}</span> : null}
                  {matchedDetail?.approval?.expiresAt ? (
                    <span className={expirySoon ? 'expiry-warn' : 'muted'}>
                      {until(matchedDetail.approval.expiresAt, p.now)}
                    </span>
                  ) : null}
                </div>
                {matchedDetail?.approval?.state === 'Pending' && matchedDetail.approval.decision === 'approved' ? (
                  <div className="quorum-banner" role="status">
                    Approval recorded{matchedDetail.approval.decidedBy ? ` by ${matchedDetail.approval.decidedBy}` : ''}.
                    Waiting for remaining approvers before this run resumes.
                  </div>
                ) : null}
              </div>
              {p.readOnly ? (
                <div className="cmd-row">
                  <code className="mono">faberctl runs approve {run.name}</code>
                  <Copy text={`faberctl runs approve ${run.name}`} label="approve command" />
                </div>
              ) : p.rejectOpen ? (
                <form
                  className="reject-form"
                  onSubmit={(e) => {
                    e.preventDefault();
                    p.onRejectSubmit(rejectReason.trim());
                  }}
                >
                  <input
                    ref={rejectInputRef}
                    className="text-input"
                    value={rejectReason}
                    onChange={(e) => setRejectReason(e.target.value)}
                    placeholder="Reason for rejecting"
                    aria-describedby="reason-hint"
                    aria-label="Rejection reason"
                    onKeyDown={(e) => {
                      if (e.key === 'Escape') {
                        e.stopPropagation();
                        p.onRejectOpenChange(false);
                      }
                    }}
                  />
                  <span id="reason-hint" className="caption">Recorded in audit and memory</span>
                  <div className="reject-actions">
                    <button type="button" className="btn btn-sm-h" onClick={() => p.onRejectOpenChange(false)}>
                      Cancel
                    </button>
                    <button type="submit" className="btn-danger-solid btn-sm-h" disabled={p.busy}>
                      {p.busy ? 'Rejecting' : 'Confirm reject'}
                    </button>
                  </div>
                </form>
              ) : p.armedApprove ? (
                <div className="actions actions-confirm">
                  <button
                    type="button"
                    className="btn-primary is-armed"
                    disabled={!p.canDecide}
                    onClick={p.onApproveClick}
                  >
                    <span className="btn-label">{p.busy ? 'Approving' : 'Confirm approve'}</span>
                    <span className="kbd">Enter</span>
                  </button>
                  <button
                    type="button"
                    className="btn"
                    onClick={p.onCancelApproveArm}
                  >
                    Cancel <span className="kbd">Esc</span>
                  </button>
                </div>
              ) : (
                <div className="actions">
                  <button
                    type="button"
                    className="btn-primary"
                    disabled={!p.canDecide}
                    onClick={p.onApproveClick}
                  >
                    <span className="btn-label">{p.busy ? 'Approving' : 'Approve'}</span>
                    <span className="kbd">A</span>
                  </button>
                  <button
                    type="button"
                    className="btn-danger"
                    disabled={!p.canDecide}
                    onClick={() => p.onRejectOpenChange(true)}
                  >
                    <span className="btn-label">Reject</span>
                    <span className="kbd">R</span>
                  </button>
                </div>
              )}
            </>
          ) : running ? (
            p.readOnly ? (
              <div className="cmd-row">
                <code className="mono">faberctl runs cancel {run.name}</code>
                <Copy text={`faberctl runs cancel ${run.name}`} label="cancel command" />
              </div>
            ) : (
              <div className="foot-inline-row">
                <span className="ink2">Run in progress ({elapsed(run.startedAt, p.now)} elapsed)</span>
                {cancelArmed ? (
                  <div className="foot-confirm-pair">
                    <button type="button" className="btn btn-sm" disabled={p.busy} onClick={() => setCancelArmed(false)}>
                      Keep running
                    </button>
                    <button
                      type="button"
                      className="btn-danger-solid btn-sm"
                      disabled={p.busy}
                      onClick={() => {
                        setCancelArmed(false);
                        p.onCancelRun(run.id);
                      }}
                    >
                      {p.busy ? 'Cancelling' : 'Confirm cancel'}
                    </button>
                  </div>
                ) : (
                  <button type="button" className="btn-danger btn-sm" onClick={() => setCancelArmed(true)}>
                    Cancel run
                  </button>
                )}
              </div>
            )
          ) : (
            <div className="foot-terminal">
              <div className="foot-inline-row">
                <div className="foot-outcome">
                  <span>
                    {run.phase === 'Succeeded' || run.phase === 'Completed'
                      ? 'Completed'
                      : run.phase === 'Failed'
                        ? 'Run failed'
                        : run.phase === 'Rejected'
                          ? `Rejected${matchedDetail?.approval?.decidedBy ? ` by ${matchedDetail.approval.decidedBy}` : ''}`
                          : run.phase === 'Cancelled'
                            ? 'Cancelled'
                            : run.phase === 'Skipped'
                              ? skippedFooterLabel(run, steps)
                              : run.phase}
                  </span>
                  {prHref ? (
                    <a className="link" href={prHref} target="_blank" rel="noopener noreferrer">
                      PR #{run.prNumber} ({run.prState || 'open'})
                    </a>
                  ) : run.prUrl ? (
                    <span className="ink2">
                      PR #{run.prNumber} ({run.prState || 'open'})
                    </span>
                  ) : null}
                  {ver ? (
                    <Badge tone={ver.state === 'Verified' ? 'ok' : ver.state === 'Failed' || ver.state === 'Reverted' ? 'fail' : 'dim'}>
                      {ver.state}
                    </Badge>
                  ) : null}
                </div>
                {!p.readOnly ? (
                  retryArmed ? (
                    <div className="foot-confirm-pair">
                      <button type="button" className="btn btn-sm" disabled={p.busy} onClick={() => setRetryArmed(false)}>
                        Cancel
                      </button>
                      <button
                        type="button"
                        className="btn-primary btn-sm"
                        disabled={p.busy}
                        onClick={() => {
                          setRetryArmed(false);
                          p.onRetryRun(run.id);
                        }}
                      >
                        {p.busy ? 'Retrying' : 'Confirm retry'}
                      </button>
                    </div>
                  ) : (
                    <button type="button" className="btn btn-sm" disabled={p.busy} onClick={() => setRetryArmed(true)}>
                      Retry run
                    </button>
                  )
                ) : null}
              </div>
              {p.readOnly ? (
                <div className="cmd-row mt-2">
                  <code className="mono">faberctl runs retry {run.name || run.id}</code>
                  <Copy text={`faberctl runs retry ${run.name || run.id}`} label="retry command" />
                </div>
              ) : null}
            </div>
          )}
        </footer>
      ) : null}

      {isFloat ? (
        <div
          className="insp-resize-handle"
          onPointerDown={onResizeStart}
          onPointerMove={onPointerMove}
          onPointerUp={onPointerEnd}
          onPointerCancel={onPointerEnd}
          aria-hidden="true"
          title="Resize floating window"
        />
      ) : null}
    </section>
  );

  if (isFocusModal) {
    return (
      <div
        className="insp-backdrop"
        onMouseDown={(e) => {
          if (e.target === e.currentTarget) p.onCloseSheet?.();
        }}
      >
        {panelNode}
      </div>
    );
  }
  return panelNode;
}
