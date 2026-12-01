import { useState } from 'react';
import type { Evidence, RunDetail, RunStep, TrustDecision } from '../types';
import { ago, isWaiting, ms, shortDigest, until, usd } from '../format';
import { Badge, Copy, Pass, PhaseBadge } from './Badge';

export interface InspectorProps {
  detail: RunDetail | null;
  diff: string | null;
  loading: boolean;
  readOnly: boolean;
  busy: boolean;
  status: string;
  onApprove: () => void;
  onReject: () => void;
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

function stepSummary(s: RunStep): string {
  if (s.payloadJson) {
    try {
      const p = JSON.parse(s.payloadJson) as Record<string, unknown>;
      for (const k of ['summary', 'command', 'tool', 'result', 'reason', 'message']) {
        const v = p[k];
        if (typeof v === 'string' && v.trim()) return v.trim().slice(0, 140);
      }
    } catch {
      // Payload is free text.
      return s.payloadJson.slice(0, 140);
    }
  }
  return s.model ?? '';
}

function stepTone(s: RunStep): string {
  if (s.kind === 'approval') return 'step wait';
  if (s.payloadJson && /"(error|failed)"\s*:\s*(true|")/.test(s.payloadJson)) return 'step bad';
  return 'step';
}

function TraceStep({ step }: { step: RunStep }) {
  const [open, setOpen] = useState(false);
  const label = step.kind === 'tool_call' || step.kind === 'action' ? 'Tool call' : (stepLabels[step.kind] ?? step.kind);
  const tool = step.kind === 'tool_call' || step.kind === 'action' ? step.name : step.model;
  const summary = stepSummary(step);
  return (
    <div className={stepTone(step)}>
      <button type="button" aria-expanded={summary ? open : undefined} disabled={!summary} onClick={() => setOpen((o) => !o)} title={summary || undefined}>
        <span className="t1">
          <span>
            {label}
            {tool ? <span className="tool mono">{tool}</span> : null}
          </span>
          <span className="mono muted">{ms(step.durationMs)}</span>
        </span>
        {open && summary ? <span className="t2 block">{summary}</span> : null}
      </button>
    </div>
  );
}

function evidenceVerdict(ev?: Evidence): [string, 'ok' | 'warn' | 'fail' | 'dim'] {
  if (!ev || !ev.verdictDigest) return ['No sandbox verdict', 'dim'];
  if (ev.dryRunPassed === false || ev.secretScanPassed === false || (ev.validatorExitCode ?? 0) !== 0) return ['Fail', 'fail'];
  if (ev.dryRunPassed === undefined) return ['Partial', 'warn'];
  return ['Pass', 'ok'];
}

function TrustRow({ td }: { td?: TrustDecision }) {
  if (!td) return <span className="muted">Not recorded</span>;
  return (
    <span className="parts" style={{ marginTop: 0, fontSize: 12 }}>
      <span className="mono">{td.effective}</span>
      {td.requested && td.requested !== td.effective ? <span className="muted">requested {td.requested}</span> : null}
    </span>
  );
}

function DiffBox({ text, files }: { text: string | null; files?: number }) {
  if (text === null) {
    return <p className="muted text-[12px]">This run produced no diff. Observe runs report findings only.</p>;
  }
  const all = text.replace(/\n$/, '').split('\n').slice(0, 600);
  const multi = all.filter((l) => l.startsWith('diff --git')).length > 1;
  // The header names the file, so git preamble lines only add noise for a single-file patch.
  const rows = all.filter((l) => !(l.startsWith('index ') || l.startsWith('--- ') || l.startsWith('+++ ') || (!multi && l.startsWith('diff --git'))));
  let adds = 0;
  let dels = 0;
  for (const l of rows) {
    if (l.startsWith('+') && !l.startsWith('+++')) adds++;
    else if (l.startsWith('-') && !l.startsWith('---')) dels++;
  }
  const fileCount = files ?? Math.max(1, all.filter((l) => l.startsWith('diff --git')).length);
  const firstFile = all.find((l) => l.startsWith('+++ '))?.replace(/^\+\+\+ (b\/)?/, '') ?? 'patch';
  return (
    <div className="diff mono">
      <div className="diff-top">
        <span className="file">{firstFile}</span>
        <span className="nw">
          {fileCount === 1 ? `+${adds} -${dels}` : `${fileCount} files, +${adds} -${dels}`}
        </span>
      </div>
      <div className="diff-body" tabIndex={0} aria-label="Proposed diff">
        {rows.map((l, i) => {
          let cls = 'dl';
          let sign = ' ';
          let body = l;
          if (l.startsWith('@@')) cls += ' hunk';
          else if (l.startsWith('diff --git')) cls += ' meta';
          else if (l.startsWith('+')) {
            cls += ' add';
            sign = '+';
            body = l.slice(1);
          } else if (l.startsWith('-')) {
            cls += ' del';
            sign = '-';
            body = l.slice(1);
          } else if (l.startsWith(' ')) body = l.slice(1);
          return (
            <div key={i} className={cls}>
              <span aria-hidden="true">{sign === ' ' ? '' : sign}</span>
              <span>{body || ' '}</span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

export function Inspector(p: InspectorProps) {
  const d = p.detail;
  const run = d?.run;
  const ev = d?.evidence ?? run?.evidence;
  const td = d?.trustDecision ?? run?.trustDecision;
  const [verdictLabel, verdictTone] = evidenceVerdict(ev);
  const waiting = isWaiting(run);
  const canDecide = waiting && !p.readOnly && !p.busy;
  const egress = ev?.egressHosts && ev.egressHosts.length > 0 ? ev.egressHosts.join(', ') : ev?.verdictDigest ? 'none' : '';
  const totalMs = (d?.steps ?? []).reduce((a, s) => a + (s.durationMs ?? 0), 0);

  return (
    <section className="inspector" aria-label="Run inspector" data-craft-lock>
      <header className="insp-head">
        <div className="insp-r1">
          <h2 className="insp-id mono">{run ? run.name : 'No run selected'}</h2>
          {run ? <PhaseBadge phase={run.phase} /> : null}
        </div>
        <div className="parts">
          {run ? (
            <>
              <span>{run.policyName}</span>
              <span className="mono">{run.namespace}</span>
              <span>{ago(run.startedAt)}</span>
              <span className="mono">{usd(run.costUsd)}</span>
            </>
          ) : (
            <span className="muted">Select a run with j and k or a click</span>
          )}
        </div>
      </header>

      <div className="insp-body" aria-busy={p.loading}>
        {run ? (
          <>
            <div className="insp-sec">
              <h2>
                <span>Evidence contract</span>
                <Badge tone={verdictTone}>{verdictLabel}</Badge>
              </h2>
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
                <span className="k">Dry run</span>
                <span className="v">
                  <Pass value={ev?.dryRunPassed} />
                </span>
                <span className="k">Sandbox egress</span>
                <span className="v mono">{egress || <span className="muted">Not recorded</span>}</span>
                <span className="k">Sandbox</span>
                <span className="v mono">
                  {ev?.sandboxClass ? `${ev.sandboxClass}${ev.sandboxClaimName ? ` ${ev.sandboxClaimName}` : ''}` : <span className="muted">None</span>}
                </span>
                {ev?.validatorCommand ? (
                  <>
                    <span className="k">Validator</span>
                    <span className="v mono">
                      {ev.validatorCommand} <span className="muted">exit {ev.validatorExitCode ?? 0}</span>
                    </span>
                  </>
                ) : null}
                <span className="k">Secret scan</span>
                <span className="v">
                  <Pass value={ev?.secretScanPassed} />
                </span>
                <span className="k">Trust</span>
                <span className="v">
                  <TrustRow td={td} />
                </span>
              </div>
            </div>

            <div className="insp-sec">
              <h2>
                <span>Execution trace</span>
                <span className="aside mono">
                  {d?.steps.length ?? run.steps} steps, {ms(totalMs)}
                </span>
              </h2>
              {d && d.steps.length > 0 ? (
                <div className="trace">
                  {d.steps.slice(0, 60).map((st) => (
                    <TraceStep key={st.id} step={st} />
                  ))}
                </div>
              ) : (
                <p className="muted text-[12px]">No steps recorded yet.</p>
              )}
            </div>

            <div className="insp-sec">
              <h2>
                <span>Proposed diff</span>
                {run.prUrl ? (
                  <a className="link aside" href={run.prUrl} target="_blank" rel="noreferrer">
                    Pull request #{run.prNumber}
                  </a>
                ) : null}
              </h2>
              <DiffBox text={p.diff} files={ev?.diffFiles} />
            </div>
          </>
        ) : (
          <div className="empty" style={{ padding: 0 }}>
            <strong>Nothing to inspect</strong>
            Runs appear here as soon as an Automation fires. Check <span className="mono">kubectl get frun -A</span> if you expected one.
          </div>
        )}
      </div>

      <footer className="insp-foot">
        <div className="trust-note">
          <span>
            {waiting ? `Trust ${td?.effective ?? 'HITL'}${td?.reason ? `, ${td.reason}` : ''}` : run ? 'No decision needed' : ''}
          </span>
          <span className="muted">{waiting ? until(d?.approval?.expiresAt) : ''}</span>
        </div>
        <div className="actions">
          <button type="button" className="btn-primary" disabled={!canDecide} onClick={p.onApprove}>
            Approve <span className="kbd">A</span>
          </button>
          <button type="button" className="btn-secondary" disabled={!canDecide} onClick={p.onReject}>
            Reject <span className="kbd">R</span>
          </button>
        </div>
        <div className="status-line" role="status" aria-live="polite">
          {p.status || (p.readOnly ? 'Read-only console, approve with faberctl runs approve' : '')}
        </div>
      </footer>
    </section>
  );
}
