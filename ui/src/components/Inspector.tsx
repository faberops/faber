import { useEffect, useMemo, useRef, useState } from 'react';
import { latestDiffArtifact } from '../api';
import {
  absTime,
  ago,
  changeDetail,
  elapsed,
  isRunning,
  isWaiting,
  ms,
  parseUnifiedDiff,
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
import { Badge, Copy, Pass, PhaseBadge, TrustLabel } from './Badge';
import { BackIcon, ExpandIcon } from './Icons';
import { Tabs } from './Tabs';

export interface DetailError {
  status: number;
  message: string;
  runId: string;
  retryable: boolean;
}

export interface InspectorProps {
  selectedRunId?: string | null;
  selectedRun: Run | null;
  detail: RunDetail | null;
  detailError?: DetailError | null;
  diff: string | null;
  loading: boolean;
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
  onExpandDiff: () => void;
  onRetryDetail?: () => void;
  onClearSelection?: () => void;
  clearSelectionLabel?: string;
  onCloseSheet?: () => void;
  now: number;
}

const stepLabels: Record<string, string> = {
  pre_check: 'Pre-check',
  llm_turn: 'Model turn',
  tool_call: 'Tool call',
  tool_result: 'Tool result',
  sandbox_exec: 'Sandbox run',
  extract_diff: 'Extract diff',
  diff_gate: 'Diff gate',
  pr_sync: 'Pull request',
  verifier: 'Verifier',
  approval: 'Approval',
  pr_feedback: 'Review feedback',
  action: 'Action',
};

function parseStepPayload(s: RunStep): { label: string; value: string }[] {
  const rows: { label: string; value: string }[] = [];
  if (s.model) rows.push({ label: 'Model', value: s.model });
  if (s.costUsd !== undefined && s.costUsd > 0) rows.push({ label: 'Cost', value: usd(s.costUsd) });
  if (s.payloadJson) {
    try {
      const parsed = JSON.parse(s.payloadJson) as Record<string, unknown>;
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        for (const [k, v] of Object.entries(parsed)) {
          if (v === undefined || v === null || v === '') continue;
          const prettyKey = k.replace(/([A-Z])/g, ' $1').replace(/_/g, ' ');
          const capKey = prettyKey.charAt(0).toUpperCase() + prettyKey.slice(1);
          const val = typeof v === 'string' ? v : typeof v === 'number' || typeof v === 'boolean' ? String(v) : JSON.stringify(v);
          rows.push({ label: capKey, value: val });
        }
        return rows;
      }
    } catch {
      rows.push({ label: 'Output', value: s.payloadJson });
    }
  }
  return rows;
}

function stepTone(s: RunStep, active: boolean): string {
  if (active) return 'step active';
  if (s.kind === 'approval') return 'step wait';
  if (s.payloadJson && /"(error|failed)"\s*:\s*(true|")/.test(s.payloadJson)) return 'step bad';
  return 'step';
}

function TraceStep({
  step,
  totalMs,
  active,
  forceOpen,
}: {
  step: RunStep;
  totalMs: number;
  active: boolean;
  forceOpen: boolean | null;
}) {
  const [localOpen, setLocalOpen] = useState(false);
  const open = forceOpen !== null ? forceOpen : localOpen;
  const label = step.kind === 'tool_call' || step.kind === 'action' ? 'Tool call' : (stepLabels[step.kind] ?? step.kind);
  const tool = step.kind === 'tool_call' || step.kind === 'action' ? step.name : step.model;
  const fields = useMemo(() => parseStepPayload(step), [step]);
  const dur = step.durationMs && step.durationMs > 0 ? ms(step.durationMs) : '';
  const pct = totalMs > 0 && step.durationMs && step.durationMs > 0 ? Math.max(3, Math.min(100, Math.round((step.durationMs / totalMs) * 100))) : 0;

  return (
    <div className={stepTone(step, active)}>
      <button
        type="button"
        aria-expanded={fields.length > 0 ? open : undefined}
        disabled={fields.length === 0}
        onClick={() => setLocalOpen((o) => !o)}
      >
        <span className="t1">
          <span className="t1-l" data-allow-clip>
            {label}
            {tool ? <span className="tool mono">{tool}</span> : null}
          </span>
          <span className="t1-r mono muted">
            {step.costUsd && step.costUsd > 0 ? <span>{usd(step.costUsd)}</span> : null}
            {dur ? <span>{dur}</span> : null}
          </span>
        </span>
        {pct > 0 ? (
          <span className="step-bar-track" aria-hidden="true">
            <span className="step-bar-fill" style={{ width: `${pct}%` }} />
          </span>
        ) : null}
      </button>
      {open && fields.length > 0 ? (
        <dl className="step-fields">
          {fields.map((f, i) => (
            <div key={`${f.label}-${i}`} className="step-field">
              <dt>{f.label}</dt>
              <dd>{f.value}</dd>
            </div>
          ))}
        </dl>
      ) : null}
    </div>
  );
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

function trustSentence(td?: TrustDecision): string {
  const eff = td?.effective ?? 'HITL';
  if (td?.requested && td.requested !== eff) {
    const capper = td.blockedBy || 'a TrustPolicy';
    return `Approval required. Automation requested ${td.requested}, capped at ${eff} by ${capper}.`;
  }
  return `Approval required under ${eff} trust.`;
}

function DiffPanel({
  run,
  text,
  loading,
  artifactId,
  onExpand,
}: {
  run: Run;
  text: string | null;
  loading: boolean;
  artifactId: string | null;
  onExpand: () => void;
}) {
  if (text === null) {
    if (loading) {
      return <p className="empty-inline">Loading diff.</p>;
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
      <div className="diff-top">
        <span className="nw">
          {parsed.files.length} {parsed.files.length === 1 ? 'file' : 'files'}, +{parsed.totalAdds} -{parsed.totalDels}
        </span>
        <button type="button" className="diff-expand-btn" onClick={onExpand} title="Expand diff (x)">
          <ExpandIcon />
          <span>Expand</span>
          <span className="kbd">x</span>
        </button>
      </div>
      <div className="diff-body d-body" tabIndex={0} aria-label="Proposed diff">
        {parsed.files.map((f) => (
          <div key={f.path} className="diff-file">
            <div className="diff-file-head">
              <span className="file">{f.path}</span>
              <span className="nw">
                +{f.adds} -{f.dels}
              </span>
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
            Showing 600 of {parsed.totalLines} lines.{' '}
            {artifactId ? (
              <a
                className="link"
                href={`/api/v1/artifacts/${encodeURIComponent(artifactId)}`}
                target="_blank"
                rel="noopener noreferrer"
              >
                Open full artifact
              </a>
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
  const totalMs = steps.reduce((acc, s) => acc + (s.durationMs ?? 0), 0);
  const [verdictLabel, verdictTone] = evidenceVerdict(ev);
  const waiting = isWaiting(run ?? undefined);
  const running = isRunning(run ?? undefined);
  const matchedDiff = matchedDetail ? p.diff : null;
  const parsedDiff = useMemo(() => (matchedDiff ? parseUnifiedDiff(matchedDiff) : null), [matchedDiff]);
  const diffArt = matchedDetail ? latestDiffArtifact(matchedDetail) : null;
  const prHref = safeHttpUrl(run?.prUrl);
  const validatorTone: 'ok' | 'fail' | 'dim' = ev?.validatorCommand
    ? ev.validatorExitCode === 0
      ? 'ok'
      : ev.validatorExitCode !== undefined
        ? 'fail'
        : 'dim'
    : 'dim';
  const validatorLabel = ev?.validatorCommand
    ? ev.validatorExitCode !== undefined
      ? `Validator exit ${ev.validatorExitCode}`
      : 'Validator recorded'
    : 'Validator not run';

  const [rejectReason, setRejectReason] = useState('');
  const [cancelArmed, setCancelArmed] = useState(false);
  const [expandAllTrace, setExpandAllTrace] = useState<boolean | null>(null);
  const [showAllSteps, setShowAllSteps] = useState(false);
  const rejectInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    setRejectReason('');
    setCancelArmed(false);
    setExpandAllTrace(null);
    setShowAllSteps(false);
  }, [run?.id]);

  useEffect(() => {
    if (p.rejectOpen) {
      window.requestAnimationFrame(() => rejectInputRef.current?.focus());
    }
  }, [p.rejectOpen]);

  const egressLabel = ev?.egressHosts
    ? ev.egressHosts.length === 0
      ? 'Zero egress'
      : ev.egressHosts.join(', ')
    : '';
  const expiryMins = untilMinutes(matchedDetail?.approval?.expiresAt, p.now);
  const expirySoon = expiryMins !== null && expiryMins < 10;

  const visibleSteps = showAllSteps ? steps : steps.slice(0, 60);

  return (
    <section className="inspector" aria-label="Run inspector">
      <header className="insp-head">
        <div className="insp-r1">
          <div className="insp-r1-l">
            {p.onCloseSheet ? (
              <button
                type="button"
                className="sheet-back"
                onClick={p.onCloseSheet}
                aria-label="Back to runs"
              >
                <BackIcon />
                <span>Runs</span>
              </button>
            ) : null}
            <h2 className="insp-id mono">
              {run ? run.name : p.detailError ? p.detailError.runId : 'No run selected'}
            </h2>
          </div>
          {run ? <PhaseBadge phase={run.phase} /> : p.detailError ? <Badge tone="fail">{p.detailError.status === 404 ? 'Not found' : 'Error'}</Badge> : null}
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
            <span className="muted">Select a run with j and k or a click</span>
          )}
        </div>
      </header>

      {run ? (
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
              { key: 'trace', label: `Trace (${steps.length || run.steps})` },
            ]}
          />
          {p.loading ? <div className="insp-progress" aria-hidden="true" /> : null}
        </div>
      ) : null}

      <div
        id="insp-panel"
        role="tabpanel"
        aria-labelledby={`insp-tab-${p.tab}`}
        className={`insp-body${p.loading ? ' is-loading' : ''}`}
        aria-busy={p.loading}
      >
        {run ? (
          <div key={`${run.id}-${p.tab}`} className="insp-fade">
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
            {p.tab === 'change' ? (
              <div className="insp-change">
                {/* P0-3 Lead block */}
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
                      <dt>Change</dt>
                      <dd className="mono" data-allow-clip title={changeDetail(ev, parsedDiff)}>{changeDetail(ev, parsedDiff)}</dd>
                    </div>
                    <div>
                      <dt>Model</dt>
                      <dd data-allow-clip title={run.modelPrimary || 'Default'}>{run.modelPrimary || 'Default'}</dd>
                    </div>
                  </dl>
                </div>

                {/* P0-3 / P1-4 Failure or cancellation reason block */}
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

                {/* P0-3 / P1-4 Verification and PR outcome */}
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

                {/* P0-7 Compact evidence strip (hidden unknown rows on Running runs per P1-4) */}
                {!running || ev?.verdictDigest ? (
                  <div className="ev-strip">
                    <div className="ev-strip-head">
                      <h3>Evidence contract</h3>
                      <Badge tone={verdictTone}>{verdictLabel}</Badge>
                    </div>
                    {ev?.verdictDigest ? (
                      <div className="ev-digest-row">
                        <span className="mono nw">{shortDigest(ev.verdictDigest)}</span>
                        <Copy text={ev.verdictDigest} label="verdict digest" />
                      </div>
                    ) : null}
                    <div className="ev-checks">
                      <span className={`ev-check ${ev?.dryRunPassed === true ? 'ok' : ev?.dryRunPassed === false ? 'fail' : 'dim'}`}>
                        <span className={`dot ${ev?.dryRunPassed === true ? 'ok' : ev?.dryRunPassed === false ? 'fail' : 'dim'}`} aria-hidden="true" />
                        Dry run {ev?.dryRunPassed === true ? 'pass' : ev?.dryRunPassed === false ? 'fail' : 'not run'}
                      </span>
                      <span className={`ev-check ${ev?.secretScanPassed === true ? 'ok' : ev?.secretScanPassed === false ? 'fail' : 'dim'}`}>
                        <span className={`dot ${ev?.secretScanPassed === true ? 'ok' : ev?.secretScanPassed === false ? 'fail' : 'dim'}`} aria-hidden="true" />
                        Secret scan {ev?.secretScanPassed === true ? 'pass' : ev?.secretScanPassed === false ? 'fail' : 'not run'}
                      </span>
                      <span className={`ev-check ${ev?.egressHosts && ev.egressHosts.length === 0 ? 'ok' : 'dim'}`}>
                        <span className={`dot ${ev?.egressHosts && ev.egressHosts.length === 0 ? 'ok' : 'dim'}`} aria-hidden="true" />
                        {egressLabel || 'Egress not recorded'}
                      </span>
                      <span className={`ev-check ${validatorTone}`}>
                        <span className={`dot ${validatorTone}`} aria-hidden="true" />
                        {validatorLabel}
                      </span>
                    </div>
                  </div>
                ) : null}

                {/* P1-4 Running live trace vs P0-6 Diff */}
                {running ? (
                  <div className="insp-sec">
                    <h3>
                      <span>Live trace</span>
                      <span className="aside mono">Elapsed {elapsed(run.startedAt, p.now)}</span>
                    </h3>
                    {steps.length > 0 ? (
                      <div className="trace">
                        {steps.map((st, idx) => (
                          <TraceStep
                            key={st.id}
                            step={st}
                            totalMs={totalMs}
                            active={idx === steps.length - 1}
                            forceOpen={null}
                          />
                        ))}
                      </div>
                    ) : (
                      <p className="empty-inline">Waiting for the first execution step.</p>
                    )}
                  </div>
                ) : (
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
                      loading={p.loading && !matchedDetail}
                      artifactId={diffArt?.id ?? null}
                      onExpand={p.onExpandDiff}
                    />
                  </div>
                )}
              </div>
            ) : null}

            {p.tab === 'evidence' ? (
              <div className="insp-sec">
                <h3>
                  <span>Full evidence contract</span>
                  <Badge tone={verdictTone}>{verdictLabel}</Badge>
                </h3>
                <div className="kv">
                  <span className="k">Verdict digest</span>
                  <span className="v digest">
                    {ev?.verdictDigest ? (
                      <>
                        <span className="mono nw">{shortDigest(ev.verdictDigest)}</span>
                        <Copy text={ev.verdictDigest} label="verdict digest" />
                      </>
                    ) : (
                      <span className="muted">Not recorded</span>
                    )}
                  </span>
                  <span className="k">Inputs digest</span>
                  <span className="v digest">
                    {ev?.inputsDigest ? (
                      <>
                        <span className="mono nw">{shortDigest(ev.inputsDigest)}</span>
                        <Copy text={ev.inputsDigest} label="inputs digest" />
                      </>
                    ) : (
                      <span className="muted">Not recorded</span>
                    )}
                  </span>
                  <span className="k">Model digest</span>
                  <span className="v digest">
                    {ev?.modelDigest ? (
                      <>
                        <span className="mono nw">{shortDigest(ev.modelDigest)}</span>
                        <Copy text={ev.modelDigest} label="model digest" />
                      </>
                    ) : (
                      <span className="muted">Not recorded</span>
                    )}
                  </span>
                  <span className="k">Bundle digest</span>
                  <span className="v digest">
                    {ev?.bundleDigest ? (
                      <>
                        <span className="mono nw">{shortDigest(ev.bundleDigest)}</span>
                        <Copy text={ev.bundleDigest} label="bundle digest" />
                      </>
                    ) : (
                      <span className="muted">Not recorded</span>
                    )}
                  </span>
                  <span className="k">Dry run</span>
                  <span className="v">
                    <Pass value={ev?.dryRunPassed} />
                  </span>
                  <span className="k">Secret scan</span>
                  <span className="v">
                    <Pass value={ev?.secretScanPassed} />
                  </span>
                  <span className="k">Sandbox</span>
                  <span className="v mono">
                    {ev?.sandboxClass ? `${ev.sandboxClass}${ev.sandboxClaimName ? ` (${ev.sandboxClaimName})` : ''}` : <span className="muted">None</span>}
                  </span>
                  <span className="k">Sandbox egress</span>
                  <span className="v">{egressLabel || <span className="muted">Not recorded</span>}</span>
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
              </div>
            ) : null}

            {p.tab === 'trace' ? (
              <div className="insp-sec">
                <h3>
                  <span>
                    Execution trace{' '}
                    <span className="aside mono">
                      {steps.length} steps{totalMs > 0 ? `, ${ms(totalMs)}` : ''}
                    </span>
                  </span>
                  {steps.length > 0 ? (
                    <button
                      type="button"
                      className="btn btn-xs"
                      onClick={() => setExpandAllTrace((prev) => !(prev === true))}
                    >
                      {expandAllTrace ? 'Collapse all' : 'Expand all'}
                    </button>
                  ) : null}
                </h3>
                {visibleSteps.length > 0 ? (
                  <>
                    <div className="trace">
                      {visibleSteps.map((st, idx) => (
                        <TraceStep
                          key={st.id}
                          step={st}
                          totalMs={totalMs}
                          active={running && idx === visibleSteps.length - 1}
                          forceOpen={expandAllTrace}
                        />
                      ))}
                    </div>
                    {!showAllSteps && steps.length > 60 ? (
                      <div className="trace-more">
                        <span>Showing 60 of {steps.length} steps</span>
                        <button type="button" className="btn btn-xs" onClick={() => setShowAllSteps(true)}>
                          Show all
                        </button>
                      </div>
                    ) : null}
                  </>
                ) : (
                  <p className="empty-inline">No steps recorded yet.</p>
                )}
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
          <div className="empty" style={{ padding: 0 }}>
            <strong>Nothing to inspect</strong>
            Runs appear here as soon as an Automation fires. Check <span className="mono">kubectl get frun -A</span> if you expected one.
          </div>
        )}
      </div>

      {/* P1-3 State-specific footer: no disabled Approve or Reject buttons */}
      {run ? (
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
              <div className="trust-note-sentence">
                <span>{trustSentence(td)}</span>
                {matchedDetail?.approval?.expiresAt ? (
                  <span className={`nw ${expirySoon ? 'expiry-warn' : 'muted'}`}>
                    {until(matchedDetail.approval.expiresAt, p.now)}
                  </span>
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
                    placeholder="Reason for rejecting (recorded in audit and memory)"
                    aria-label="Rejection reason"
                    onKeyDown={(e) => {
                      if (e.key === 'Escape') {
                        e.stopPropagation();
                        p.onRejectOpenChange(false);
                      }
                    }}
                  />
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
                    style={{ height: 36 }}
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
          )}
        </footer>
      ) : null}
    </section>
  );
}
