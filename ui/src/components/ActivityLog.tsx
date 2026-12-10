import { useMemo, useState } from 'react';
import {
  buildActivityStages,
  formatStepTime,
  shortModelName,
  type ActivityItem,
  type ActorKind,
  type ChipKind,
  type EntityChip,
} from '../activityModel';
import { ms, usd } from '../format';
import type { Evidence, Run, RunDetail, RunStep } from '../types';
import { Copy } from './Badge';

export interface ActivityLogProps {
  run: Run;
  detail: RunDetail | null;
  steps: RunStep[];
  evidence?: Evidence;
  running: boolean;
  compact?: boolean;
  elapsedLabel?: string;
}

type LogViewMode = 'activity' | 'json';

// Distinct 3x3 pixel-grid actor icons (16x16 viewBox, Design Standard v3 tones, zero emoji).
const ACTOR_PIXELS: Record<ActorKind, [number, number, number][]> = {
  // [col, row, opacity] on a 3x3 grid
  triage: [
    [0, 0, 1], [1, 0, 1], [2, 0, 1],
    [0, 1, 0.35], [1, 1, 1], [2, 1, 0.35],
    [1, 2, 1],
  ],
  planner: [
    [1, 0, 1],
    [0, 1, 1], [1, 1, 0.45], [2, 1, 1],
    [1, 2, 1],
  ],
  codemode: [
    [0, 0, 1], [2, 0, 1],
    [0, 1, 0.55], [1, 1, 1], [2, 1, 0.55],
    [0, 2, 1], [2, 2, 1],
  ],
  openshell: [
    [0, 0, 1], [1, 0, 1], [2, 0, 1],
    [0, 1, 1], [1, 1, 0.3], [2, 1, 1],
    [0, 2, 0.5], [1, 2, 1], [2, 2, 0.5],
  ],
  gvisor: [
    [0, 0, 0.5], [1, 0, 1], [2, 0, 0.5],
    [0, 1, 1], [1, 1, 1], [2, 1, 1],
    [0, 2, 1], [1, 2, 0.4], [2, 2, 1],
  ],
  verifier: [
    [2, 0, 1],
    [0, 1, 0.7], [1, 1, 1], [2, 1, 0.4],
    [1, 2, 1],
  ],
  approval: [
    [0, 0, 1], [2, 0, 1],
    [0, 1, 1], [1, 1, 0.5], [2, 1, 1],
    [0, 2, 1], [2, 2, 1],
  ],
  forge: [
    [0, 0, 1], [2, 0, 0.45],
    [0, 1, 1], [1, 1, 1], [2, 1, 1],
    [0, 2, 0.45], [2, 2, 1],
  ],
  tool: [
    [0, 0, 1], [1, 0, 0.4],
    [1, 1, 1], [2, 1, 0.5],
    [0, 2, 1], [2, 2, 0.4],
  ],
};

function ActorIcon({ actor }: { actor: ActorKind }) {
  const cells = ACTOR_PIXELS[actor];
  return (
    <svg
      className={`act-actor-ico act-actor-${actor}`}
      viewBox="0 0 16 16"
      width="16"
      height="16"
      aria-hidden="true"
    >
      {cells.map(([col, row, op], idx) => (
        <rect
          key={idx}
          x={1.5 + col * 4.5}
          y={1.5 + row * 4.5}
          width="3.6"
          height="3.6"
          rx="0.9"
          fill="currentColor"
          opacity={op}
        />
      ))}
    </svg>
  );
}

function ChipIcon({ kind }: { kind: ChipKind }) {
  switch (kind) {
    case 'egress':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <circle cx="6" cy="6" r="4.5" fill="none" stroke="currentColor" strokeWidth="1.2" />
          <path d="M1.8 6h8.4M6 1.5c1.4 1.3 1.4 7.7 0 9M6 1.5c-1.4 1.3-1.4 7.7 0 9" fill="none" stroke="currentColor" strokeWidth="1" />
        </svg>
      );
    case 'broker':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <circle cx="4.2" cy="5.2" r="2.2" fill="none" stroke="currentColor" strokeWidth="1.2" />
          <path d="M6 6.8L10.2 10.5M8.2 8.8l1.2-1.2" fill="none" stroke="currentColor" strokeWidth="1.2" strokeLinecap="round" />
        </svg>
      );
    case 'blocked':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <circle cx="6" cy="6" r="4.5" fill="none" stroke="currentColor" strokeWidth="1.2" />
          <path d="M3 3l6 6" fill="none" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" />
        </svg>
      );
    case 'zero-egress':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <rect x="2.5" y="5.5" width="7" height="5" rx="1.2" fill="none" stroke="currentColor" strokeWidth="1.2" />
          <path d="M4 5.5V4a2 2 0 1 1 4 0v1.5" fill="none" stroke="currentColor" strokeWidth="1.2" />
        </svg>
      );
    case 'script':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <path d="M4.2 3L1.8 6l2.4 3M7.8 3l2.4 3-2.4 3" fill="none" stroke="currentColor" strokeWidth="1.2" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case 'k8s':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <polygon points="6,1.3 10.2,3.6 10.2,8.4 6,10.7 1.8,8.4 1.8,3.6" fill="none" stroke="currentColor" strokeWidth="1.15" strokeLinejoin="round" />
        </svg>
      );
    case 'repo':
    case 'pr':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <circle cx="3.2" cy="3" r="1.4" fill="none" stroke="currentColor" strokeWidth="1.15" />
          <circle cx="3.2" cy="9" r="1.4" fill="none" stroke="currentColor" strokeWidth="1.15" />
          <circle cx="8.8" cy="4.2" r="1.4" fill="none" stroke="currentColor" strokeWidth="1.15" />
          <path d="M3.2 4.4v3.2M8.8 5.6V7c0 1.1-.9 2-2 2H4.6" fill="none" stroke="currentColor" strokeWidth="1.15" />
        </svg>
      );
    case 'policy':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <path d="M6 1.4L10 3v3.2c0 2.3-1.6 3.9-4 4.5-2.4-.6-4-2.2-4-4.5V3L6 1.4z" fill="none" stroke="currentColor" strokeWidth="1.15" strokeLinejoin="round" />
        </svg>
      );
    case 'file':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <path d="M3 1.5h4l2 2v7H3v-9z" fill="none" stroke="currentColor" strokeWidth="1.15" strokeLinejoin="round" />
        </svg>
      );
    case 'model':
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <rect x="3" y="3" width="6" height="6" rx="1.2" fill="none" stroke="currentColor" strokeWidth="1.15" />
          <path d="M6 1v2M6 9v2M1 6h2M9 6h2" stroke="currentColor" strokeWidth="1.1" strokeLinecap="round" />
        </svg>
      );
    default:
      return (
        <svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true">
          <path d="M2.2 3.4L5 6 2.2 8.6M5.8 8.6h4" fill="none" stroke="currentColor" strokeWidth="1.2" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
  }
}

function EntityPill({ chip }: { chip: EntityChip }) {
  return (
    <span className={`act-chip act-chip-${chip.kind}`}>
      <ChipIcon kind={chip.kind} />
      <span className="mono">{chip.label}</span>
    </span>
  );
}

function ActivityRow({
  item,
  isFirstInStage,
  isLastInStage,
  forceOpen,
}: {
  item: ActivityItem;
  isFirstInStage: boolean;
  isLastInStage: boolean;
  forceOpen: boolean | null;
}) {
  const [localOpen, setLocalOpen] = useState(false);
  const [showStepJson, setShowStepJson] = useState(false);
  const open = forceOpen !== null ? forceOpen : localOpen;
  const hasDetail = Boolean(item.codeMode || item.openShell || item.fields.length > 0 || item.rawSteps.length > 0);
  const durText = item.durationMs > 0 ? ms(item.durationMs) : '';
  const timeText = formatStepTime(item.createdAt);
  const stepJsonText = useMemo(() => {
    if (!showStepJson) return '';
    return JSON.stringify(item.rawSteps.length === 1 ? item.rawSteps[0] : item.rawSteps, null, 2);
  }, [showStepJson, item.rawSteps]);

  const hasBranches = item.branches.length > 0;
  const dotTone = item.status;

  return (
    <div className={`act-entry act-tone-${dotTone}${open ? ' is-open' : ''}${hasBranches ? ' has-branches' : ''}`}>
      <div className="act-row-wrap">
        {/* Left crisp rail column: fixed 7px dot aligned to actor icon, non-stretching trunk */}
        <div className="act-rail" aria-hidden="true">
          {!isFirstInStage ? <span className="act-trunk-top" /> : null}
          {!isLastInStage || hasBranches ? <span className="act-trunk-bot" /> : null}
          {item.status === 'active' ? <span className="act-trunk-live" /> : null}
          <span className={`act-node dot-${dotTone}`} />
        </div>

        {/* Main clickable activity line */}
        <div className="act-main">
          <button
            type="button"
            className="act-row-btn"
            aria-expanded={hasDetail ? open : undefined}
            disabled={!hasDetail}
            onClick={() => setLocalOpen((o) => !o)}
          >
            <span className="act-line-left">
              <ActorIcon actor={item.actor} />
              <span className="act-sentence">
                <strong className="act-actor-name">{item.actorLabel}</strong>{' '}
                <span className="act-verb">{item.verb}</span>
                {item.chips.length > 0 ? (
                  <span className="act-chips">
                    {item.chips.map((c, idx) => (
                      <EntityPill key={`${c.kind}-${c.label}-${idx}`} chip={c} />
                    ))}
                  </span>
                ) : null}
              </span>
            </span>
            <span className="act-line-right mono" title={timeText ? `Recorded at ${timeText}` : undefined}>
              {item.costUsd > 0 ? <span className="act-cost">{usd(item.costUsd)}</span> : null}
              {durText ? <span className="act-dur">{durText}</span> : timeText ? <span className="act-time">{timeText}</span> : null}
            </span>
          </button>

          {/* Branched child items (Codemode nested tool calls or OpenShell policy/egress sub-checks) */}
          {hasBranches ? (
            <div className="act-branches">
              {item.branches.map((br, bIdx) => {
                const isFirstB = bIdx === 0;
                const isLastB = bIdx === item.branches.length - 1;
                return (
                  <div key={br.id} className={`act-branch-row act-branch-${br.status}`}>
                    <div className="act-branch-rail" aria-hidden="true">
                      {!isLastInStage ? <span className="act-branch-trunk" /> : null}
                      <svg className="act-branch-svg" viewBox="0 0 28 24" width="28" height="24">
                        {isFirstB ? (
                          <path d="M 7.5 0 C 7.5 7, 19.5 5, 19.5 12" fill="none" className="act-rail-branch" />
                        ) : (
                          <line x1="19.5" y1="0" x2="19.5" y2="12" className="act-rail-branch" />
                        )}
                        {!isLastB ? (
                          <line x1="19.5" y1="12" x2="19.5" y2="24" className="act-rail-branch" />
                        ) : null}
                        <circle cx="19.5" cy="12" r="2.5" className={`act-rail-dot dot-${br.status}`} />
                      </svg>
                    </div>
                    <div className="act-branch-content">
                      <ActorIcon actor={br.actor} />
                      <span className="act-branch-label mono">{br.label}</span>
                      {br.target ? <span className="act-branch-target">{br.target}</span> : null}
                      <span className="act-branch-meta mono">
                        {br.durationMs !== undefined && br.durationMs > 0 ? ms(br.durationMs) : ''}
                      </span>
                    </div>
                  </div>
                );
              })}
            </div>
          ) : null}

          {/* Expandable step detail drawer */}
          {open && hasDetail ? (
            <div className="act-drawer">
              <div className="act-drawer-bar">
                <span className="act-drawer-meta mono">
                  Step #{item.seq} {item.rawSteps.map((s) => s.kind).join(' + ')}
                </span>
                <button
                  type="button"
                  className={`btn btn-xs act-json-pill${showStepJson ? ' is-on' : ''}`}
                  aria-pressed={showStepJson}
                  onClick={() => setShowStepJson((v) => !v)}
                >
                  {showStepJson ? 'Formatted' : 'Raw JSON'}
                </button>
              </div>

              {showStepJson ? (
                <div className="act-raw-wrap">
                  <div className="act-raw-head">
                    <span className="mono muted">Step payload JSON</span>
                    <Copy text={stepJsonText} label="step JSON" />
                  </div>
                  <pre className="act-raw-pre mono">{stepJsonText}</pre>
                </div>
              ) : (
                <div className="act-drawer-body">
                  {/* OpenShell structured summary */}
                  {item.openShell ? (
                    <div className="act-subcard">
                      <div className="act-subcard-title">OpenShell boundary</div>
                      <dl className="act-kv">
                        <div>
                          <dt>Runtime</dt>
                          <dd className="mono">
                            {item.openShell.runtime}
                            {item.openShell.landlock ? ' (Landlock)' : ''}
                            {item.openShell.sandboxName ? ` ${item.openShell.sandboxName}` : ''}
                          </dd>
                        </div>
                        <div>
                          <dt>Egress policy</dt>
                          <dd className="mono">
                            {item.openShell.egressAllowlist.length > 0
                              ? item.openShell.egressAllowlist.join(', ')
                              : 'Default deny (zero egress)'}
                          </dd>
                        </div>
                        {item.openShell.providers.length > 0 ? (
                          <div>
                            <dt>Credential broker</dt>
                            <dd className="mono">
                              {item.openShell.providers.join(', ')}
                              {item.openShell.credentialHandle ? ` -> ${item.openShell.credentialHandle}` : ' (handle only)'}
                            </dd>
                          </div>
                        ) : null}
                        {item.openShell.blockedEgress.length > 0 ? (
                          <div>
                            <dt>Blocked egress</dt>
                            <dd className="mono act-text-fail">{item.openShell.blockedEgress.join(', ')} (EACCES)</dd>
                          </div>
                        ) : null}
                        {item.openShell.command ? (
                          <div>
                            <dt>Command</dt>
                            <dd className="mono">
                              {item.openShell.command}
                              {item.openShell.exitCode !== undefined ? ` (exit ${item.openShell.exitCode})` : ''}
                            </dd>
                          </div>
                        ) : null}
                      </dl>
                    </div>
                  ) : null}

                  {/* Codemode structured summary + Starlark script */}
                  {item.codeMode ? (
                    <div className="act-subcard">
                      <div className="act-subcard-head">
                        <span className="act-subcard-title">Starlark codemode script</span>
                        <span className="mono muted">
                          {item.codeMode.nestedToolCalls} calls
                          {item.codeMode.executionSteps ? `, ${item.codeMode.executionSteps} steps` : ''}
                          {item.codeMode.resultBytes ? `, ${item.codeMode.resultBytes} B` : ''}
                        </span>
                      </div>
                      {item.codeMode.script ? (
                        <div className="act-script-box">
                          <div className="act-raw-head">
                            <span className="mono muted">script.star</span>
                            <Copy text={item.codeMode.script} label="Starlark script" />
                          </div>
                          <pre className="act-raw-pre mono">{item.codeMode.script}</pre>
                        </div>
                      ) : null}
                      {item.codeMode.logs.length > 0 ? (
                        <div className="act-logs">
                          <span className="act-subcard-title">Logs</span>
                          <pre className="act-raw-pre mono">{item.codeMode.logs.join('\n')}</pre>
                        </div>
                      ) : null}
                    </div>
                  ) : null}

                  {/* Standard structured fields */}
                  {item.fields.length > 0 ? (
                    <dl className="act-kv">
                      {item.fields.map((f, idx) => (
                        <div key={`${f.label}-${idx}`}>
                          <dt>{f.label}</dt>
                          <dd>{f.value}</dd>
                        </div>
                      ))}
                    </dl>
                  ) : null}
                </div>
              )}
            </div>
          ) : null}
        </div>
      </div>
    </div>
  );
}

export function ActivityLog({
  run,
  detail,
  steps,
  evidence,
  running,
  compact = false,
  elapsedLabel,
}: ActivityLogProps) {
  const [mode, setMode] = useState<LogViewMode>('activity');
  const [expandAll, setExpandAll] = useState<boolean | null>(null);
  const [showAll, setShowAll] = useState(false);

  const visibleSteps = showAll ? steps : steps.slice(0, 80);
  const stages = useMemo(
    () => buildActivityStages(run, visibleSteps, evidence, running),
    [run, visibleSteps, evidence, running],
  );
  const totalMs = useMemo(() => {
    let sum = 0;
    for (const st of stages) for (const it of st.items) sum += it.durationMs;
    return sum;
  }, [stages]);
  const eventCount = useMemo(() => stages.reduce((acc, st) => acc + st.items.length, 0), [stages]);
  const primaryModel = shortModelName(run.modelPrimary);
  const sandboxLabel = evidence?.sandboxClass
    ? evidence.sandboxClass.toLowerCase() === 'openshell'
      ? 'OpenShell'
      : `${evidence.sandboxClass}, zero egress`
    : '';
  const fullJsonText = useMemo(() => {
    if (mode !== 'json') return '';
    return JSON.stringify(detail ?? { run, steps }, null, 2);
  }, [mode, detail, run, steps]);

  const statusText = running
    ? elapsedLabel || 'Working'
    : run.phase === 'WaitingApproval'
      ? 'Awaiting approval'
      : run.phase;

  return (
    <section className={`act-card${compact ? ' is-compact' : ''}`} aria-label="Run activity log">
      <header className="act-head">
        <div className="act-head-l">
          <strong className="act-title">{running ? 'Live activity' : 'Activity'}</strong>
          <span className="act-summary mono muted">
            {eventCount} {eventCount === 1 ? 'action' : 'actions'}
            {totalMs > 0 ? `, ${ms(totalMs)}` : ''}
          </span>
          {running ? <span className="act-status is-live">{statusText}</span> : null}
        </div>
        <div className="act-head-r">
          <div
            className="act-seg"
            role="tablist"
            aria-label="Activity display format"
            onKeyDown={(e) => {
              if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
                e.preventDefault();
                setMode((m) => (m === 'activity' ? 'json' : 'activity'));
              }
            }}
          >
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'activity'}
              tabIndex={mode === 'activity' ? 0 : -1}
              className={mode === 'activity' ? 'is-active' : ''}
              onClick={() => setMode('activity')}
            >
              Activity
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'json'}
              tabIndex={mode === 'json' ? 0 : -1}
              className={mode === 'json' ? 'is-active' : ''}
              onClick={() => setMode('json')}
            >
              Raw JSON
            </button>
          </div>
          {mode === 'activity' && steps.length > 0 && !compact ? (
            <button
              type="button"
              className="btn btn-xs act-expand-btn"
              onClick={() => setExpandAll((prev) => !(prev === true))}
            >
              {expandAll ? 'Collapse' : 'Expand'}
            </button>
          ) : null}
        </div>
      </header>

      {mode === 'activity' && (primaryModel || sandboxLabel) ? (
        <div className="act-context-bar mono">
          {primaryModel ? <span className="act-ctx-item">Model {primaryModel}</span> : null}
          {sandboxLabel ? <span className="act-ctx-item">Sandbox {sandboxLabel}</span> : null}
        </div>
      ) : null}

      {mode === 'json' ? (
        <div className="act-raw-panel">
          <div className="act-raw-head">
            <span className="mono muted">
              {run.name} ({steps.length} steps)
            </span>
            <Copy text={fullJsonText} label="run JSON" />
          </div>
          <pre className="act-raw-pre act-raw-full mono" tabIndex={0}>
            {fullJsonText}
          </pre>
        </div>
      ) : stages.length > 0 ? (
        <div className="act-body">
          {stages.map((st, sIdx) => (
            <div key={`${st.key}-${sIdx}`} className="act-stage">
              <div className="act-stage-head">{st.label}</div>
              <div className="act-stage-items">
                {st.items.map((item, iIdx) => (
                  <ActivityRow
                    key={item.id}
                    item={item}
                    isFirstInStage={iIdx === 0}
                    isLastInStage={iIdx === st.items.length - 1}
                    forceOpen={expandAll}
                  />
                ))}
              </div>
            </div>
          ))}
          {!showAll && steps.length > 80 ? (
            <div className="trace-more">
              <span>Showing 80 of {steps.length} steps</span>
              <button type="button" className="btn btn-xs" onClick={() => setShowAll(true)}>
                Show all
              </button>
            </div>
          ) : null}
        </div>
      ) : (
        <p className="empty-inline act-empty">Waiting for the first execution step.</p>
      )}
    </section>
  );
}
