import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react';
import {
  buildActivityStory,
  formatStepTime,
  type TurnAction,
} from '../activityModel';
import { ms } from '../format';
import {
  buildRunTrail,
  type RunTrailStep,
  type TrailFilterKey,
  type TrailIconKind,
  type TrailTone,
} from '../runTrailModel';
import type { Evidence, Run, RunDetail, RunStep } from '../types';
import { Copy } from './Badge';
import { Tabs } from './Tabs';

export interface ActivityLogProps {
  run: Run;
  detail: RunDetail | null;
  steps: RunStep[];
  evidence?: Evidence;
  running: boolean;
  compact?: boolean;
  elapsedLabel?: string;
}

type LogViewMode = 'story' | 'json';

const RAIL_W = 68;
const RAIL_CENTER = RAIL_W / 2;
const RAIL_AMP = 26;

function scoreToX(score: number): number {
  const clamped = Math.max(-65, Math.min(65, score));
  return RAIL_CENTER + (clamped / 65) * RAIL_AMP;
}

function PixelGridIcon({ tone, active }: { tone: TrailTone; active: boolean }) {
  return (
    <svg
      className={`trail-grid tone-${tone}${active ? ' is-active' : ''}`}
      width="12"
      height="12"
      viewBox="0 0 12 12"
      aria-hidden="true"
    >
      {[0, 1, 2].map((row) =>
        [0, 1, 2].map((col) => (
          <rect
            key={`${row}-${col}`}
            className="trail-grid-dot"
            style={{ animationDelay: `${(row + col) * 90}ms` }}
            x={col * 4.2 + 0.5}
            y={row * 4.2 + 0.5}
            width="2.6"
            height="2.6"
            rx="0.6"
          />
        )),
      )}
    </svg>
  );
}

function ProgressPie({ ratio, tone }: { ratio: number; tone: TrailTone }) {
  const r = 5.5;
  const circ = 2 * Math.PI * r;
  const clamped = Math.max(0.06, Math.min(1, ratio));
  const dash = clamped * circ;
  return (
    <svg className={`trail-pie tone-${tone}`} width="15" height="15" viewBox="0 0 16 16" aria-hidden="true">
      <circle cx="8" cy="8" r="6.5" fill="none" stroke="currentColor" strokeOpacity="0.28" strokeWidth="1.4" />
      <circle
        cx="8"
        cy="8"
        r={r}
        fill="none"
        stroke="currentColor"
        strokeWidth="2.8"
        strokeDasharray={`${dash} ${circ}`}
        transform="rotate(-90 8 8)"
      />
    </svg>
  );
}

function TrailSourceIcon({ kind }: { kind: TrailIconKind }) {
  switch (kind) {
    case 'k8s':
      return (
        <svg className="trail-src-ico src-k8s" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <polygon points="8,1.5 13.8,4.8 13.8,11.2 8,14.5 2.2,11.2 2.2,4.8" fill="currentColor" fillOpacity="0.16" stroke="currentColor" strokeWidth="1.4" strokeLinejoin="round" />
          <circle cx="8" cy="8" r="2.1" fill="currentColor" />
        </svg>
      );
    case 'codemode':
      return (
        <svg className="trail-src-ico src-codemode" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <path d="M5.5 4.2L2 8l3.5 3.8M10.5 4.2L14 8l-3.5 3.8M9 3l-2 10" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case 'github':
      return (
        <svg className="trail-src-ico src-github" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <circle cx="4.5" cy="3.8" r="1.8" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <circle cx="4.5" cy="12.2" r="1.8" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <circle cx="11.8" cy="12.2" r="1.8" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path d="M4.5 5.6v4.8M11.8 10.4V7.2a2.5 2.5 0 0 0-2.5-2.5H7.2" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" />
        </svg>
      );
    case 'upstream':
      return (
        <svg className="trail-src-ico src-upstream" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <rect x="2.2" y="2.2" width="11.6" height="11.6" rx="2.4" fill="currentColor" fillOpacity="0.14" stroke="currentColor" strokeWidth="1.3" />
          <path d="M5 6h6M5 9.5h4M10.5 8.2v2.6M9.2 9.5h2.6" fill="none" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" />
        </svg>
      );
    case 'validator':
      return (
        <svg className="trail-src-ico src-validator" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <path d="M8 1.6L13.5 3.8v4c0 3.3-2.3 5.4-5.5 6.6C4.8 13.2 2.5 11.1 2.5 7.8v-4L8 1.6z" fill="currentColor" fillOpacity="0.15" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <path d="M5.6 8.1l1.7 1.7 3.3-3.5" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case 'openshell':
      return (
        <svg className="trail-src-ico src-openshell" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <rect x="3" y="7" width="10" height="7" rx="1.8" fill="currentColor" fillOpacity="0.16" stroke="currentColor" strokeWidth="1.4" />
          <path d="M5.3 7V5.1a2.7 2.7 0 0 1 5.4 0V7" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" />
        </svg>
      );
    case 'verifier':
      return (
        <svg className="trail-src-ico src-verifier" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <path d="M8 1.6l1.7 4.7L14.4 8l-4.7 1.7L8 14.4l-1.7-4.7L1.6 8l4.7-1.7L8 1.6z" fill="currentColor" fillOpacity="0.18" stroke="currentColor" strokeWidth="1.3" strokeLinejoin="round" />
        </svg>
      );
    case 'approval':
      return (
        <svg className="trail-src-ico src-approval" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <circle cx="8" cy="5.4" r="2.6" fill="currentColor" fillOpacity="0.16" stroke="currentColor" strokeWidth="1.35" />
          <path d="M3 13.5c.6-2.5 2.4-3.7 5-3.7s4.4 1.2 5 3.7" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" />
        </svg>
      );
    case 'model':
      return (
        <svg className="trail-src-ico src-model" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <circle cx="8" cy="8" r="5.5" fill="currentColor" fillOpacity="0.12" stroke="currentColor" strokeWidth="1.35" />
          <circle cx="8" cy="8" r="2" fill="currentColor" />
        </svg>
      );
    default:
      return (
        <svg className="trail-src-ico src-file" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true">
          <path d="M4 2h5.2L12.5 5.3V14H4V2z" fill="currentColor" fillOpacity="0.13" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <path d="M6 8h4.2M6 10.8h3" fill="none" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" />
        </svg>
      );
  }
}

function ActionEvidenceDrawer({ action, reasoningNote }: { action: TurnAction; reasoningNote?: string }) {
  const [showJson, setShowJson] = useState(false);
  const rawJson = useMemo(() => {
    if (!showJson) return '';
    return JSON.stringify(action.rawSteps.length === 1 ? action.rawSteps[0] : action.rawSteps, null, 2);
  }, [showJson, action.rawSteps]);

  const formattedOutput = useMemo(() => {
    if (!action.outputPreview) return '';
    const trimmed = action.outputPreview.trim();
    if (trimmed.startsWith('{') || trimmed.startsWith('[')) {
      try {
        return JSON.stringify(JSON.parse(trimmed), null, 2);
      } catch {
        // Output may be truncated JSON; fall back to raw preview.
      }
    }
    return action.outputPreview;
  }, [action.outputPreview]);

  const timed = action.rawSteps.some((s) => s.durationMs !== undefined);

  return (
    <div className="story-drawer trail-drawer">
      <div className="story-drawer-head">
        <div className="story-drawer-title">
          <span className="mono">{action.toolName}</span>
          {timed ? <span className="mono muted">{ms(action.durationMs) || '0 ms'}</span> : null}
          <span className="muted">{formatStepTime(action.rawSteps[0]?.createdAt)}</span>
        </div>
        <button
          type="button"
          className={`btn btn-xs${showJson ? ' is-on' : ''}`}
          aria-pressed={showJson}
          onClick={() => setShowJson((v) => !v)}
        >
          JSON
        </button>
      </div>

      {showJson ? (
        <div className="story-code-block">
          <div className="story-code-bar">
            <span className="muted">Raw step payload</span>
            <Copy text={rawJson} label="step JSON" />
          </div>
          <pre className="story-pre mono" tabIndex={0} aria-label="Step payload">{rawJson}</pre>
        </div>
      ) : (
        <div className="story-drawer-body">
          {reasoningNote ? <p className="trail-reasoning-note">{reasoningNote}</p> : null}
          {action.summary && action.category !== 'reasoning' ? <p>{action.summary}</p> : null}
          {action.codeMode && action.branches.length > 0 ? (
            <ul className="story-branches" aria-label="Batched calls">
              {action.branches.map((call) => (
                <li key={call.id}>
                  <span className="mono">{call.label}{call.status === 'bad' ? ' (failed)' : ''}</span>
                  <span className="mono muted">{ms(call.durationMs)}</span>
                  {call.target ? <span className="muted">{call.target}</span> : null}
                </li>
              ))}
            </ul>
          ) : null}
          {action.openShell ? (
            <div className="story-boundary">
              <strong>Egress boundary</strong>
              <dl>
                <dt>Allowed hosts</dt><dd className="mono">{action.openShell.egressAllowlist.join(', ') || 'Not recorded'}</dd>
                <dt>Brokered by</dt><dd className="mono">{action.openShell.providers.join(', ') || 'Not recorded'}</dd>
                {action.openShell.egressBlocked ? (
                  <>
                    <dt>Blocked</dt>
                    <dd className="mono b-fail">{action.openShell.blockedEgress.join(', ') || 'Connection denied'}</dd>
                  </>
                ) : null}
              </dl>
            </div>
          ) : null}
          {action.codeMode?.executionSteps ? <p className="muted">{action.codeMode.executionSteps} Starlark steps</p> : null}
          {action.command ? (
            <div className="story-code-block">
              <div className="story-code-bar">
                <span className="muted">{action.codeMode ? 'Starlark script' : 'Command'}</span>
                <Copy text={action.command} label={action.codeMode ? 'script' : 'command'} />
              </div>
              <pre className="story-pre mono" tabIndex={0} aria-label="Command">{action.command}</pre>
            </div>
          ) : null}

          {action.codeMode && action.codeMode.logs.length > 0 ? (
            <div className="story-code-block">
              <div className="story-code-bar">
                <span className="muted">Script logs</span>
              </div>
              <pre className="story-pre mono" tabIndex={0} aria-label="Script logs">{action.codeMode.logs.join('\n')}</pre>
            </div>
          ) : null}

          {formattedOutput ? (
            <div className="story-code-block">
              <div className="story-code-bar">
                <span className="muted">Output preview</span>
                <Copy text={formattedOutput} label="output" />
              </div>
              <pre className="story-pre mono" tabIndex={0} aria-label="Output">{formattedOutput}</pre>
            </div>
          ) : null}

          {action.fields.length > 0 ? (
            <dl className="story-kv">
              {action.fields.map((f) => (
                <div key={f.label}>
                  <dt>{f.label}</dt>
                  <dd className="mono">{f.value}</dd>
                </div>
              ))}
            </dl>
          ) : null}
        </div>
      )}
    </div>
  );
}

interface RailPoint {
  id: string;
  x: number;
  y: number;
  delta: number;
  tone: TrailTone;
  isActive: boolean;
}

function TrailCurveRail({
  points,
  height,
  hoveredId,
  expandedIds,
  showTrailing,
}: {
  points: RailPoint[];
  height: number;
  hoveredId: string | null;
  expandedIds: Set<string>;
  showTrailing: boolean;
}) {
  if (height <= 0) return null;
  const startY = points.length > 0 ? Math.max(4, points[0].y - 20) : 8;
  const spineBottom = Math.max(height - 4, (points[points.length - 1]?.y ?? 24) + (showTrailing ? 54 : 14));

  return (
    <svg
      className="trail-svg"
      width={RAIL_W}
      height={height}
      viewBox={`0 0 ${RAIL_W} ${height}`}
      aria-hidden="true"
    >
      <line
        className="trail-spine"
        x1={RAIL_CENTER}
        y1={2}
        x2={RAIL_CENTER}
        y2={spineBottom}
      />

      {points.map((pt) => (
        <line
          key={`guide-${pt.id}`}
          className={`trail-guide${hoveredId === pt.id || expandedIds.has(pt.id) ? ' is-hot' : ''}`}
          x1={4}
          y1={pt.y}
          x2={RAIL_W - 2}
          y2={pt.y}
        />
      ))}

      {points.map((pt, idx) => {
        const prevX = idx === 0 ? RAIL_CENTER : points[idx - 1].x;
        const prevY = idx === 0 ? startY : points[idx - 1].y;
        const midY = (prevY + pt.y) / 2;
        const d = `M ${prevX.toFixed(1)} ${prevY.toFixed(1)} C ${prevX.toFixed(1)} ${midY.toFixed(1)}, ${pt.x.toFixed(1)} ${midY.toFixed(1)}, ${pt.x.toFixed(1)} ${pt.y.toFixed(1)}`;
        const segTone: TrailTone = pt.delta < 0 ? 'risk' : pt.tone === 'warn' ? 'warn' : 'safe';
        const hot = hoveredId === pt.id || expandedIds.has(pt.id);
        return (
          <path
            key={`seg-${pt.id}`}
            className={`trail-seg tone-${segTone}${hot ? ' is-hot' : ''}`}
            d={d}
            fill="none"
          />
        );
      })}

      {showTrailing && points.length > 0 ? (
        <line
          className="trail-trailing"
          x1={points[points.length - 1].x}
          y1={points[points.length - 1].y + 5}
          x2={points[points.length - 1].x}
          y2={Math.min(height - 4, points[points.length - 1].y + 24)}
        />
      ) : null}

      {points.map((pt) => {
        const hot = hoveredId === pt.id || expandedIds.has(pt.id);
        const dotTone: TrailTone = pt.isActive ? 'active' : pt.delta < 0 ? 'risk' : pt.tone === 'warn' ? 'warn' : 'safe';
        return (
          <g key={`node-${pt.id}`} className={`trail-node tone-${dotTone}${hot ? ' is-hot' : ''}${pt.isActive ? ' is-active' : ''}`}>
            {hot || pt.isActive ? (
              <circle className="trail-node-halo" cx={pt.x} cy={pt.y} r={pt.isActive ? 7.5 : 6.5} />
            ) : null}
            <circle className="trail-node-dot" cx={pt.x} cy={pt.y} r={hot ? 4.2 : 3.4} />
          </g>
        );
      })}
    </svg>
  );
}

function TrailStepRow({
  step,
  open,
  hovered,
  animIndex,
  onToggle,
  onHover,
  headRef,
}: {
  step: RunTrailStep;
  open: boolean;
  hovered: boolean;
  animIndex: number;
  onToggle: () => void;
  onHover: (id: string | null) => void;
  headRef: (el: HTMLButtonElement | null) => void;
}) {
  const panel = useId();
  const cm = step.action.codeMode;
  const os = step.action.openShell;
  const timed = step.action.rawSteps.some((s) => s.durationMs !== undefined);
  const durText = timed ? ms(step.action.durationMs) : '';

  return (
    <li
      className={`trail-row tone-${step.tone}${open ? ' is-open' : ''}${hovered ? ' is-hovered' : ''}${step.isActive ? ' is-live' : ''}`}
      style={{ animationDelay: `${Math.min(animIndex, 10) * 40}ms` }}
      onMouseEnter={() => onHover(step.id)}
      onMouseLeave={() => onHover(null)}
    >
      <button
        ref={headRef}
        type="button"
        className="trail-row-btn"
        aria-expanded={open}
        aria-controls={panel}
        onClick={onToggle}
      >
        <span className="trail-row-left">
          <PixelGridIcon tone={step.tone} active={step.isActive} />
          <span className="trail-verb">{step.verb}</span>
          <span className="trail-pill">
            <TrailSourceIcon kind={step.icon} />
            <span className="trail-pill-label">{step.pillLabel}</span>
            {step.pillSub ? <span className="trail-pill-sub mono">{step.pillSub}</span> : null}
          </span>
        </span>
        <span className="trail-row-right">
          {step.metaLabel ? <span className="trail-meta mono">{step.metaLabel}</span> : null}
          {durText ? <span className="trail-dur mono">{durText}</span> : null}
          <span className={`trail-signal mono tone-${step.delta < 0 ? 'risk' : step.tone}`}>
            {step.signalLabel}
          </span>
        </span>
      </button>

      {!open && cm && step.action.branches.length > 0 ? (
        <ul className="trail-mini-branches" aria-label="Batched calls">
          {step.action.branches.map((call) => (
            <li key={call.id}>
              <span className="mono">{call.label}{call.status === 'bad' ? ' (failed)' : ''}</span>
              <span className="mono muted">{ms(call.durationMs)}</span>
            </li>
          ))}
        </ul>
      ) : null}

      {!open && os ? (
        <div className="trail-mini-boundary">
          <strong>Egress boundary</strong>
          <span className="mono muted">
            {os.egressBlocked
              ? `Blocked: ${os.blockedEgress.join(', ') || 'Connection denied'}`
              : `Allowed: ${os.egressAllowlist.join(', ') || 'zero-egress'}`}
          </span>
        </div>
      ) : null}

      <div id={panel} hidden={!open}>
        {open ? <ActionEvidenceDrawer action={step.action} reasoningNote={step.reasoningNote} /> : null}
      </div>
    </li>
  );
}

const FILTER_LABELS: { key: TrailFilterKey; label: string }[] = [
  { key: 'all', label: 'All steps' },
  { key: 'evidence', label: 'Evidence' },
  { key: 'sandbox', label: 'Sandbox' },
  { key: 'gates', label: 'Gates' },
];

export function ActivityLog({
  run,
  detail,
  steps,
  evidence,
  running,
  compact = false,
  elapsedLabel,
}: ActivityLogProps) {
  const [mode, setMode] = useState<LogViewMode>('story');
  const [filter, setFilter] = useState<TrailFilterKey>('all');
  const [showReasoning, setShowReasoning] = useState(false);
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [hoveredId, setHoveredId] = useState<string | null>(null);
  const [verdictOpen, setVerdictOpen] = useState(false);
  const [replayCount, setReplayCount] = useState<number | null>(null);
  const [railMetrics, setRailMetrics] = useState<{ height: number; ys: Record<string, number> }>({ height: 0, ys: {} });

  const bodyRef = useRef<HTMLDivElement | null>(null);
  const headRefs = useRef<Record<string, HTMLButtonElement | null>>({});

  const baseId = useId();
  const tabIdPrefix = `${baseId}-tab`;
  const panelId = `${baseId}-panel`;

  const story = useMemo(
    () => buildActivityStory(run, steps, evidence, running),
    [run, steps, evidence, running],
  );

  const trail = useMemo(
    () => buildRunTrail(run, story, evidence, running),
    [run, story, evidence, running],
  );

  // Reset replay when switching runs
  useEffect(() => {
    setReplayCount(null);
    setHoveredId(null);
  }, [run.id]);

  const sourceSteps = showReasoning ? trail.allStepsWithReasoning : trail.steps;
  const filteredSteps = useMemo(
    () => (filter === 'all' ? sourceSteps : sourceSteps.filter((s) => s.filterGroup === filter)),
    [sourceSteps, filter],
  );

  const replaying = replayCount !== null && replayCount < filteredSteps.length;
  const visible = useMemo(() => {
    if (replayCount === null) return filteredSteps;
    return filteredSteps.slice(0, replayCount).map((s, idx, arr) => ({
      ...s,
      isActive: replaying && idx === arr.length - 1,
      verb: replaying && idx === arr.length - 1 ? s.activeVerb : s.verb,
    }));
  }, [filteredSteps, replayCount, replaying]);

  // Step-by-step animated Replay timer
  useEffect(() => {
    if (replayCount === null) return;
    if (replayCount >= filteredSteps.length) {
      const done = window.setTimeout(() => setReplayCount(null), 450);
      return () => window.clearTimeout(done);
    }
    const timer = window.setTimeout(() => {
      setReplayCount((c) => (c === null ? null : c + 1));
    }, 420);
    return () => window.clearTimeout(timer);
  }, [replayCount, filteredSteps.length]);

  const startOrStopReplay = () => {
    if (replayCount !== null) {
      setReplayCount(null);
      return;
    }
    if (filteredSteps.length <= 1) return;
    setExpanded(new Set());
    setReplayCount(1);
  };

  // Measure row button Y centers so the SVG curve stays pixel-locked even when drawers expand.
  useLayoutEffect(() => {
    const container = bodyRef.current;
    if (!container || mode !== 'story') return;

    const measure = () => {
      const rect = container.getBoundingClientRect();
      const ys: Record<string, number> = {};
      for (const s of visible) {
        const btn = headRefs.current[s.id];
        if (!btn) continue;
        const bRect = btn.getBoundingClientRect();
        ys[s.id] = Math.round(bRect.top - rect.top + bRect.height / 2);
      }
      const nextHeight = Math.max(Math.round(rect.height), 44);
      setRailMetrics((prev) => {
        if (prev.height === nextHeight && Object.keys(ys).length === Object.keys(prev.ys).length) {
          let same = true;
          for (const k of Object.keys(ys)) {
            if (prev.ys[k] !== ys[k]) {
              same = false;
              break;
            }
          }
          if (same) return prev;
        }
        return { height: nextHeight, ys };
      });
    };

    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(measure);
    ro.observe(container);
    return () => ro.disconnect();
  }, [visible, expanded, mode]);

  const railPoints = useMemo<RailPoint[]>(() => {
    return visible.map((s, idx) => ({
      id: s.id,
      x: scoreToX(s.score),
      y: railMetrics.ys[s.id] ?? idx * 44 + 22,
      delta: s.delta,
      tone: s.tone,
      isActive: s.isActive,
    }));
  }, [visible, railMetrics.ys]);

  const allExpanded = visible.length > 0 && visible.every((s) => expanded.has(s.id));

  const fullRawJson = useMemo(() => {
    if (mode !== 'json') return '';
    return JSON.stringify(
      {
        run: detail?.run ?? run,
        evidence: evidence ?? null,
        steps,
      },
      null,
      2,
    );
  }, [mode, detail, run, evidence, steps]);

  const toggleSteps = (list: RunTrailStep[], open: boolean) => {
    setReplayCount(null);
    setExpanded((prev) => {
      const next = new Set(prev);
      for (const s of list) {
        if (open) next.add(s.id);
        else next.delete(s.id);
      }
      return next;
    });
  };

  const countFor = (k: TrailFilterKey) =>
    k === 'all' ? sourceSteps.length : sourceSteps.filter((s) => s.filterGroup === k).length;

  const progressRatio = replaying
    ? Math.max(0.08, (replayCount ?? 1) / Math.max(filteredSteps.length, 1))
    : trail.progressRatio;
  const headerStatus = replaying
    ? `Replaying ${replayCount}/${filteredSteps.length}`
    : elapsedLabel && running
      ? `${trail.statusLabel} · ${elapsedLabel}`
      : trail.statusLabel;

  const showSkeletons = running || replaying;

  return (
    <div className={`story-shell trail-shell${compact ? ' is-compact' : ''}`}>
      <div className="story-toolbar">
        <Tabs<LogViewMode>
          className="story-seg"
          label="Execution view"
          idPrefix={tabIdPrefix}
          panelId={panelId}
          value={mode}
          onChange={setMode}
          items={[
            { key: 'story', label: 'Run trail' },
            { key: 'json', label: 'Raw JSON' },
          ]}
        />
        <div className="story-toolbar-right">
          {mode === 'story' && filteredSteps.length > 1 ? (
            <button
              type="button"
              className={`btn btn-xs${replaying ? ' is-on' : ''}`}
              aria-pressed={replaying}
              onClick={startOrStopReplay}
            >
              {replaying ? 'Stop' : 'Replay'}
            </button>
          ) : null}
          {mode === 'story' && visible.length > 0 ? (
            <button
              type="button"
              className="btn btn-xs"
              aria-expanded={allExpanded}
              onClick={() => toggleSteps(visible, !allExpanded)}
            >
              {allExpanded ? 'Collapse' : 'Expand'}
            </button>
          ) : null}
          {mode === 'json' ? <Copy text={fullRawJson} label="JSON" /> : null}
        </div>
      </div>

      <div id={panelId} role="tabpanel" aria-labelledby={`${tabIdPrefix}-${mode}`}>
        {mode === 'story' && story.verdict ? (
          <div className={`story-verdict tone-${story.verdict.tone}`}>
            <span className={`story-verdict-badge tone-${story.verdict.tone} mono`}>
              {story.verdict.action}
            </span>
            <div className="story-verdict-body">
              <p className={`story-verdict-text${!verdictOpen && story.verdict.summary.length > 150 ? ' is-clamped' : ''}`}>
                {story.verdict.summary}
              </p>
              {story.verdict.summary.length > 150 ? (
                <button
                  type="button"
                  className="story-thought-more"
                  aria-expanded={verdictOpen}
                  onClick={() => setVerdictOpen((v) => !v)}
                >
                  {verdictOpen ? 'Show less' : 'Read full summary'}
                </button>
              ) : null}
            </div>
          </div>
        ) : null}

        {mode === 'json' ? (
          <div className="act-raw-panel">
            <pre className="act-raw-pre mono" tabIndex={0} aria-label="Raw activity JSON">{fullRawJson}</pre>
          </div>
        ) : (
          <div className="trail-card">
            <div className="trail-head">
              <div className="trail-head-title">
                <strong>Run trail</strong>
                <span className="trail-goal">{trail.goal}</span>
              </div>
              <div className="trail-head-status">
                <ProgressPie ratio={progressRatio} tone={replaying ? 'active' : trail.finalTone} />
                <span className="mono">{headerStatus}</span>
              </div>
            </div>

            <div className="trail-controls">
              <div className="trail-filter-bar" role="group" aria-label="Filter trail steps">
                {FILTER_LABELS.map((item) => {
                  const n = countFor(item.key);
                  if (item.key !== 'all' && n === 0) return null;
                  return (
                    <button
                      key={item.key}
                      type="button"
                      className={`trail-chip${filter === item.key ? ' is-active' : ''}`}
                      aria-pressed={filter === item.key}
                      onClick={() => {
                        setReplayCount(null);
                        setFilter(item.key);
                      }}
                    >
                      <span>{item.label}</span>
                      <span className="mono muted">{n}</span>
                    </button>
                  );
                })}
              </div>
              <div className="trail-meta-strip">
                {trail.allStepsWithReasoning.length > trail.steps.length ? (
                  <button
                    type="button"
                    className={`trail-chip${showReasoning ? ' is-active' : ''}`}
                    aria-pressed={showReasoning}
                    onClick={() => {
                      setReplayCount(null);
                      setShowReasoning((v) => !v);
                    }}
                  >
                    Model turns
                  </button>
                ) : null}
                {trail.totalDurationMs > 0 ? <span className="mono muted">{ms(trail.totalDurationMs)}</span> : null}
                {trail.primaryModel ? <span className="mono muted">{trail.primaryModel}</span> : null}
                {trail.sandboxLabel ? <span className="muted">{trail.sandboxLabel}</span> : null}
              </div>
            </div>

            {visible.length === 0 ? (
              <p className="muted act-empty">
                {running
                  ? 'Waiting for the first step from the operator.'
                  : sourceSteps.length
                    ? 'No steps match the selected filter.'
                    : 'No steps recorded.'}
              </p>
            ) : (
              <>
                <div className="trail-axis-row" aria-hidden="true">
                  <div className="trail-axis-labels">
                    <span>Risk</span>
                    <span>Safe</span>
                  </div>
                  <div className="trail-axis-col-labels">
                    <span>Procedure &amp; evidence</span>
                    <span>Signal</span>
                  </div>
                </div>

                <div className="trail-stage" ref={bodyRef}>
                  <TrailCurveRail
                    points={railPoints}
                    height={railMetrics.height || visible.length * 44 + (showSkeletons ? 72 : 16)}
                    hoveredId={hoveredId}
                    expandedIds={expanded}
                    showTrailing={showSkeletons}
                  />
                  <ol className="trail-list">
                    {visible.map((step, idx) => (
                      <TrailStepRow
                        key={step.id}
                        step={step}
                        open={expanded.has(step.id)}
                        hovered={hoveredId === step.id}
                        animIndex={idx}
                        onToggle={() => toggleSteps([step], !expanded.has(step.id))}
                        onHover={setHoveredId}
                        headRef={(el) => {
                          headRefs.current[step.id] = el;
                        }}
                      />
                    ))}
                    {showSkeletons ? (
                      <>
                        <li className="trail-skel-row" aria-hidden="true">
                          <span className="trail-skel-bar" style={{ width: '62%' }} />
                        </li>
                        <li className="trail-skel-row" aria-hidden="true">
                          <span className="trail-skel-bar" style={{ width: '44%' }} />
                        </li>
                      </>
                    ) : null}
                  </ol>
                </div>
              </>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
