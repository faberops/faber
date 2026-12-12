import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import {
  buildActivityStory,
  formatStepTime,
  type ActivityBranchItem,
  type ActivityStory,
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

export interface ActivityLogProps {
  run: Run;
  detail: RunDetail | null;
  steps: RunStep[];
  evidence?: Evidence;
  running: boolean;
  compact?: boolean;
  elapsedLabel?: string;
}

const TRUNK_X = 16;
const BRANCH_X = 32;
const SPUR_X = 28;
const RAIL_W = 44;

interface RowGeom {
  y: number;
  branchYs: number[];
}

function TrailSourceIcon({ kind }: { kind: TrailIconKind }) {
  switch (kind) {
    case 'k8s':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M8 1.6 13.5 4.8v6.4L8 14.4 2.5 11.2V4.8L8 1.6Z" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <circle cx="8" cy="8" r="2" stroke="currentColor" strokeWidth="1.35" />
        </svg>
      );
    case 'codemode':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M5.5 4.5 2 8l3.5 3.5M10.5 4.5 14 8l-3.5 3.5M9 3.2 7 12.8" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case 'github':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <circle cx="4.5" cy="3.8" r="1.6" stroke="currentColor" strokeWidth="1.35" />
          <circle cx="4.5" cy="12.2" r="1.6" stroke="currentColor" strokeWidth="1.35" />
          <circle cx="11.8" cy="5.4" r="1.6" stroke="currentColor" strokeWidth="1.35" />
          <path d="M4.5 5.4v5.2M11.8 7v1.3a2.4 2.4 0 0 1-2.4 2.4H6.1" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" />
        </svg>
      );
    case 'upstream':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <rect x="2.2" y="2.4" width="11.6" height="11.2" rx="2.2" stroke="currentColor" strokeWidth="1.35" />
          <path d="M5 6h6M5 8.5h4.5M5 11h3" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" />
        </svg>
      );
    case 'validator':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M8 1.8 13.2 4v3.8c0 3.2-2.2 5.4-5.2 6.4-3-1-5.2-3.2-5.2-6.4V4L8 1.8Z" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <path d="m5.6 8 1.6 1.6 3.2-3.3" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case 'openshell':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <rect x="3" y="7" width="10" height="6.8" rx="1.8" stroke="currentColor" strokeWidth="1.35" />
          <path d="M5.5 7V5.2a2.5 2.5 0 0 1 5 0V7" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" />
          <circle cx="8" cy="10.4" r="1" fill="currentColor" />
        </svg>
      );
    case 'verifier':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M8 1.8 9.8 6.2 14.2 8 9.8 9.8 8 14.2 6.2 9.8 1.8 8l4.4-1.8L8 1.8Z" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
        </svg>
      );
    case 'approval':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <circle cx="8" cy="5.2" r="2.3" stroke="currentColor" strokeWidth="1.35" />
          <path d="M3.4 13.4c.5-2.3 2.3-3.6 4.6-3.6s4.1 1.3 4.6 3.6" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" />
        </svg>
      );
    case 'model':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <circle cx="8" cy="8" r="5.5" stroke="currentColor" strokeWidth="1.35" />
          <circle cx="8" cy="8" r="1.8" fill="currentColor" />
        </svg>
      );
    case 'terminal':
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <rect x="2" y="2.8" width="12" height="10.4" rx="2" stroke="currentColor" strokeWidth="1.35" />
          <path d="m4.8 6.4 2 1.8-2 1.8M8.2 10h2.8" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    default:
      return (
        <svg className="trail-src-ico" viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path d="M4 2.2h5.2L12.5 5.5v8.3H4V2.2Z" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <path d="M9 2.2v3.5h3.5M6 8.4h4M6 10.8h2.8" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" />
        </svg>
      );
  }
}

function ProgressPie({ ratio, tone, spinning }: { ratio: number; tone: TrailTone; spinning: boolean }) {
  const r = 6;
  const c = 2 * Math.PI * r;
  const clamped = Math.max(0.08, Math.min(1, ratio));
  return (
    <svg
      className={`trail-pie tone-${tone}${spinning ? ' is-spinning' : ''}`}
      width="16"
      height="16"
      viewBox="0 0 16 16"
      aria-hidden="true"
    >
      <circle cx="8" cy="8" r={r} className="trail-pie-track" strokeWidth="2" fill="none" />
      <circle
        cx="8"
        cy="8"
        r={r}
        className="trail-pie-fill"
        strokeWidth="2"
        fill="none"
        strokeDasharray={`${c * clamped} ${c}`}
        strokeLinecap="round"
        transform="rotate(-90 8 8)"
      />
    </svg>
  );
}

function toneStroke(tone: TrailTone): string {
  switch (tone) {
    case 'fail':
      return 'var(--trail-risk)';
    case 'warn':
      return 'var(--trail-warn)';
    case 'active':
      return 'var(--trail-safe)';
    default:
      return 'var(--trail-safe)';
  }
}

function branchStroke(status: ActivityBranchItem['status']): string {
  if (status === 'bad' || status === 'blocked') return 'var(--trail-risk)';
  return 'var(--trail-safe)';
}

function prettyJson(raw: string): string {
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

function PayloadFieldList({ raw }: { raw: string }) {
  let parsed: unknown = null;
  try {
    parsed = JSON.parse(raw);
  } catch {
    parsed = null;
  }
  if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
    const entries = Object.entries(parsed as Record<string, unknown>).filter(([, v]) => v !== null && v !== undefined && v !== '');
    if (entries.length > 0 && entries.length <= 8 && entries.every(([, v]) => typeof v !== 'object')) {
      return (
        <dl className="trail-kv">
          {entries.map(([k, v]) => (
            <div key={k} className="trail-kv-row">
              <dt>{k.replace(/([a-z])([A-Z])/g, '$1 $2').replace(/_/g, ' ')}</dt>
              <dd className="mono">{String(v)}</dd>
            </div>
          ))}
        </dl>
      );
    }
  }
  return <pre className="trail-pre">{prettyJson(raw)}</pre>;
}

function StepEvidenceDrawer({ step, compact }: { step: RunTrailStep; compact?: boolean }) {
  const [showRaw, setShowRaw] = useState(false);
  const { action } = step;
  const firstStep = action.rawSteps[0];
  const lastStep = action.rawSteps[action.rawSteps.length - 1];
  const rawPayload = lastStep?.payloadJson || firstStep?.payloadJson || '';
  const hasPayload = Boolean(rawPayload);
  const stepTime = formatStepTime(firstStep?.createdAt);

  return (
    <div className="trail-drawer" role="region" aria-label={`Details for ${step.pillLabel}`}>
      <div className="trail-drawer-head">
        <div className="trail-drawer-title">
          <span className="mono">{action.toolName || firstStep?.kind || step.pillLabel}</span>
          {step.durationMs !== undefined && step.durationMs > 0 ? (
            <span className="mono muted">{ms(step.durationMs)}</span>
          ) : null}
          {stepTime ? (
            <span className="mono muted">{stepTime}</span>
          ) : null}
        </div>
        <div className="trail-drawer-actions">
          {action.command ? <Copy text={action.command} label="command" /> : null}
          {hasPayload ? (
            <button
              type="button"
              className="trail-mini-btn"
              onClick={(e) => {
                e.stopPropagation();
                setShowRaw((v) => !v);
              }}
            >
              {showRaw ? 'Formatted' : 'JSON'}
            </button>
          ) : null}
        </div>
      </div>

      {step.reasoningNote ? (
        <div className="trail-reasoning-note">
          <span className="trail-reasoning-label">Reasoning</span>
          <span>{step.reasoningNote}</span>
        </div>
      ) : null}

      {action.summary && !action.command ? (
        <p className="trail-drawer-summary">{action.summary}</p>
      ) : null}

      {action.openShell ? (
        <div className="trail-os-box">
          <div className="trail-os-row">
            <span className="trail-os-k">Sandbox</span>
            <span className="mono">{action.openShell.runtime || action.openShell.sandboxName || 'OpenShell'}</span>
          </div>
          {action.openShell.egressAllowlist.length > 0 ? (
            <div className="trail-os-row">
              <span className="trail-os-k">Allowed egress</span>
              <span className="mono">{action.openShell.egressAllowlist.join(', ')}</span>
            </div>
          ) : null}
          {action.openShell.providers.length > 0 ? (
            <div className="trail-os-row">
              <span className="trail-os-k">Credential broker</span>
              <span className="mono">{action.openShell.providers.join(', ')}</span>
            </div>
          ) : null}
          {action.openShell.blockedEgress.length > 0 ? (
            <div className="trail-os-row is-blocked">
              <span className="trail-os-k">Blocked egress</span>
              <span className="mono">{action.openShell.blockedEgress.join(', ')}</span>
            </div>
          ) : null}
        </div>
      ) : null}

      {action.command ? (
        <div className="trail-cmd-box">
          <pre className="trail-pre trail-cmd-pre">{action.command}</pre>
          {action.outputPreview ? (
            <pre className={`trail-pre${action.status === 'bad' ? ' is-bad' : ''}`}>
              {compact && action.outputPreview.length > 1400 ? `${action.outputPreview.slice(0, 1400)}\n...` : action.outputPreview}
            </pre>
          ) : null}
        </div>
      ) : null}

      {!action.command && hasPayload ? (
        showRaw ? (
          <pre className="trail-pre">{prettyJson(rawPayload)}</pre>
        ) : (
          <PayloadFieldList raw={rawPayload} />
        )
      ) : null}

      {action.command && showRaw && hasPayload ? (
        <pre className="trail-pre">{prettyJson(rawPayload)}</pre>
      ) : null}
    </div>
  );
}

function RawActivityJson({ steps }: { steps: RunStep[] }) {
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const toggle = (key: string) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });

  return (
    <div className="trail-raw-list">
      {steps.map((s) => {
        const key = `${s.seq}-${s.kind}`;
        const open = expanded.has(key);
        const dur = s.durationMs ? ms(s.durationMs) : '';
        return (
          <div key={key} className="trail-raw-item">
            <button
              type="button"
              className="trail-raw-btn"
              aria-expanded={open}
              onClick={() => toggle(key)}
            >
              <span className="mono muted">#{s.seq}</span>
              <span className="mono">{s.kind}</span>
              <span className="trail-raw-name" title={s.name}>{s.name}</span>
              <span className="mono muted">{dur || ''}</span>
            </button>
            {open ? (
              <div className="trail-raw-body">
                {s.payloadJson ? (
                  <pre className="trail-pre">{prettyJson(s.payloadJson)}</pre>
                ) : (
                  <span className="muted">No payload recorded.</span>
                )}
              </div>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}

export function ActivityLog({
  run,
  steps,
  evidence,
  running,
  compact,
  elapsedLabel,
}: ActivityLogProps) {
  const story: ActivityStory = useMemo(
    () => buildActivityStory(run, steps, evidence, running),
    [run, steps, evidence, running],
  );
  const trail = useMemo(
    () => buildRunTrail(run, story, evidence, running),
    [run, story, evidence, running],
  );

  const [viewMode, setViewMode] = useState<'trail' | 'raw'>('trail');
  const [filter, setFilter] = useState<TrailFilterKey>('all');
  const [showReasoning, setShowReasoning] = useState(false);
  const [expandedIds, setExpandedIds] = useState<Set<string>>(() => new Set());
  const [hoveredId, setHoveredId] = useState<string | null>(null);
  const [summaryOpen, setSummaryOpen] = useState(false);

  // Interactive step-by-step playback
  const [replayCount, setReplayCount] = useState<number | null>(null);

  const bodyRef = useRef<HTMLDivElement | null>(null);
  const rowRefs = useRef<Map<string, HTMLElement>>(new Map());
  const branchRefs = useRef<Map<string, HTMLElement>>(new Map());
  const [geoms, setGeoms] = useState<Map<string, RowGeom>>(() => new Map());
  const [bodyHeight, setBodyHeight] = useState<number>(200);

  // Reset transient state when switching runs.
  useEffect(() => {
    setFilter('all');
    setReplayCount(null);
    setExpandedIds(new Set());
    setHoveredId(null);
    setSummaryOpen(false);
  }, [run.id]);

  const baseSteps = showReasoning ? trail.allStepsWithReasoning : trail.steps;
  const filteredSteps = useMemo(() => {
    if (filter === 'all') return baseSteps;
    return baseSteps.filter((s) => s.filterGroup === filter);
  }, [baseSteps, filter]);

  const isReplaying = replayCount !== null;
  const visibleSteps = useMemo(() => {
    if (replayCount === null) return filteredSteps;
    return filteredSteps.slice(0, Math.max(1, replayCount));
  }, [filteredSteps, replayCount]);

  useEffect(() => {
    if (replayCount === null) return;
    if (replayCount >= filteredSteps.length) {
      const doneTimer = window.setTimeout(() => setReplayCount(null), 550);
      return () => window.clearTimeout(doneTimer);
    }
    const timer = window.setTimeout(() => {
      setReplayCount((c) => (c === null ? null : Math.min(filteredSteps.length, c + 1)));
    }, 340);
    return () => window.clearTimeout(timer);
  }, [replayCount, filteredSteps.length]);

  const measureLayout = useMemo(
    () => () => {
      const container = bodyRef.current;
      if (!container) return;
      const cRect = container.getBoundingClientRect();
      const relCenterY = (el: HTMLElement): number => {
        const r = el.getBoundingClientRect();
        return r.top - cRect.top + r.height / 2;
      };
      const next = new Map<string, RowGeom>();
      for (const s of visibleSteps) {
        const el = rowRefs.current.get(s.id);
        if (!el) continue;
        const y = relCenterY(el);
        const branchYs: number[] = [];
        for (const br of s.action.branches) {
          const bEl = branchRefs.current.get(`${s.id}:${br.id}`);
          if (bEl) branchYs.push(relCenterY(bEl));
        }
        next.set(s.id, { y, branchYs });
      }
      setGeoms(next);
      setBodyHeight(Math.max(container.scrollHeight, 120));
    },
    [visibleSteps],
  );

  useLayoutEffect(() => {
    measureLayout();
    const raf = window.requestAnimationFrame(() => measureLayout());
    const t = window.setTimeout(() => measureLayout(), 220);
    const container = bodyRef.current;
    if (!container || typeof ResizeObserver === 'undefined') {
      return () => {
        window.cancelAnimationFrame(raf);
        window.clearTimeout(t);
      };
    }
    const ro = new ResizeObserver(() => measureLayout());
    ro.observe(container);
    return () => {
      window.cancelAnimationFrame(raf);
      window.clearTimeout(t);
      ro.disconnect();
    };
  }, [measureLayout, expandedIds, viewMode, filter, showReasoning, visibleSteps.length]);

  const toggleStep = (id: string) => {
    setExpandedIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const allExpanded = visibleSteps.length > 0 && visibleSteps.every((s) => expandedIds.has(s.id));
  const toggleExpandAll = () => {
    if (allExpanded) setExpandedIds(new Set());
    else setExpandedIds(new Set(visibleSteps.map((s) => s.id)));
  };

  const startOrStopReplay = () => {
    if (isReplaying) {
      setReplayCount(null);
      return;
    }
    setViewMode('trail');
    setExpandedIds(new Set());
    setReplayCount(1);
  };

  // Compute real branching SVG topology from measured row & branch coordinates.
  const graph = useMemo(() => {
    const nodes: {
      id: string;
      x: number;
      y: number;
      tone: TrailTone;
      branchKind: RunTrailStep['branchKind'];
      isActive: boolean;
    }[] = [];
    const branchArcs: { d: string; color: string; key: string }[] = [];
    const branchNodes: { cx: number; cy: number; color: string; key: string }[] = [];
    const trunkSegments: { d: string; color: string; key: string }[] = [];

    for (let i = 0; i < visibleSteps.length; i++) {
      const s = visibleSteps[i];
      const g = geoms.get(s.id);
      if (!g) continue;
      const isSpur = s.branchKind === 'blocked' || s.branchKind === 'error';
      const x = isSpur ? SPUR_X : TRUNK_X;
      const liveNode = (isReplaying && i === visibleSteps.length - 1) || s.isActive;
      nodes.push({ id: s.id, x, y: g.y, tone: s.tone, branchKind: s.branchKind, isActive: liveNode });

      // Connect previous trunk point to this node.
      if (nodes.length >= 2) {
        const prev = nodes[nodes.length - 2];
        const curr = nodes[nodes.length - 1];
        if (prev.x === curr.x) {
          trunkSegments.push({
            key: `seg-${prev.id}-${curr.id}`,
            d: `M ${prev.x} ${prev.y} L ${curr.x} ${curr.y}`,
            color: curr.tone === 'fail' ? 'var(--trail-risk)' : 'var(--trail-spine)',
          });
        } else {
          const midY = (prev.y + curr.y) / 2;
          trunkSegments.push({
            key: `seg-${prev.id}-${curr.id}`,
            d: `M ${prev.x} ${prev.y} C ${prev.x} ${midY}, ${curr.x} ${midY}, ${curr.x} ${curr.y}`,
            color: curr.tone === 'fail' ? 'var(--trail-risk)' : prev.tone === 'fail' ? 'var(--trail-risk)' : 'var(--trail-spine)',
          });
        }
      }

      // Draw real parallel Code Mode fork/join curves for nested branch calls!
      if (g.branchYs.length > 0) {
        const firstBY = g.branchYs[0];
        const lastBY = g.branchYs[g.branchYs.length - 1];
        // Fork curve from trunk -> branch rail
        const forkMid = g.y + Math.min(14, (firstBY - g.y) * 0.55);
        branchArcs.push({
          key: `fork-${s.id}`,
          d: `M ${x} ${g.y} C ${x} ${forkMid}, ${BRANCH_X} ${forkMid}, ${BRANCH_X} ${firstBY}`,
          color: 'var(--trail-safe)',
        });
        // Branch rail spine connecting all parallel children
        if (g.branchYs.length > 1) {
          branchArcs.push({
            key: `bspine-${s.id}`,
            d: `M ${BRANCH_X} ${firstBY} L ${BRANCH_X} ${lastBY}`,
            color: 'var(--trail-safe)',
          });
        }
        // Individual branch child nodes
        for (let bIdx = 0; bIdx < g.branchYs.length; bIdx++) {
          const br = s.action.branches[bIdx];
          branchNodes.push({
            key: `bnode-${s.id}-${bIdx}`,
            cx: BRANCH_X,
            cy: g.branchYs[bIdx],
            color: br ? branchStroke(br.status) : 'var(--trail-safe)',
          });
        }
        // Merge curve back from branch rail -> trunk right below last branch child
        const nextStep = visibleSteps[i + 1];
        const nextG = nextStep ? geoms.get(nextStep.id) : undefined;
        const mergeTargetY = nextG ? Math.min(lastBY + 22, nextG.y) : lastBY + 16;
        const mergeMid = (lastBY + mergeTargetY) / 2;
        branchArcs.push({
          key: `merge-${s.id}`,
          d: `M ${BRANCH_X} ${lastBY} C ${BRANCH_X} ${mergeMid}, ${TRUNK_X} ${mergeMid}, ${TRUNK_X} ${mergeTargetY}`,
          color: 'var(--trail-safe)',
        });
      }
    }

    const lastNode = nodes[nodes.length - 1];
    return { nodes, trunkSegments, branchArcs, branchNodes, lastNode };
  }, [visibleSteps, geoms, isReplaying]);

  if (steps.length === 0 && !running) {
    return (
      <div className="empty-state">
        <strong>No activity recorded</strong>
        <span className="muted">Execution steps will appear here as soon as the controller starts the run.</span>
      </div>
    );
  }

  const showLiveTail = running || isReplaying;
  const activeRatio = isReplaying
    ? Math.max(0.12, visibleSteps.length / Math.max(1, filteredSteps.length))
    : trail.progressRatio;
  const activeStatusLabel = isReplaying
    ? `Replaying ${visibleSteps.length}/${filteredSteps.length}`
    : running && elapsedLabel
      ? `${trail.statusLabel} · ${elapsedLabel}`
      : trail.statusLabel;

  const verdictSummary = story.verdict?.summary?.trim();
  const verdictLong = Boolean(verdictSummary && verdictSummary.length > 150);

  return (
    <div className="trail-root">
      {/* Compact control bar */}
      <div className="trail-topbar">
        <div className="trail-mode-tabs" role="tablist" aria-label="Activity view">
          <button
            type="button"
            role="tab"
            aria-selected={viewMode === 'trail'}
            className={`trail-mode-tab${viewMode === 'trail' ? ' is-active' : ''}`}
            onClick={() => setViewMode('trail')}
          >
            Run trail
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={viewMode === 'raw'}
            className={`trail-mode-tab${viewMode === 'raw' ? ' is-active' : ''}`}
            onClick={() => setViewMode('raw')}
          >
            Raw JSON ({steps.length})
          </button>
        </div>

        <div className="trail-topbar-actions">
          {viewMode === 'trail' && filteredSteps.length > 1 ? (
            <button
              type="button"
              className={`trail-ctrl-btn${isReplaying ? ' is-active' : ''}`}
              onClick={startOrStopReplay}
              title={isReplaying ? 'Stop replay' : 'Replay execution flow step by step'}
            >
              {isReplaying ? 'Stop' : 'Replay'}
            </button>
          ) : null}
          {viewMode === 'trail' && visibleSteps.length > 0 ? (
            <button
              type="button"
              className="trail-ctrl-btn"
              onClick={toggleExpandAll}
            >
              {allExpanded ? 'Collapse' : 'Expand'}
            </button>
          ) : null}
        </div>
      </div>

      {/* Verdict banner when present (in single-pane/compact mode) */}
      {verdictSummary && compact ? (
        <div className="trail-verdict">
          <span className="trail-verdict-act mono">{story.verdict?.action || run.phase}</span>
          <div className="trail-verdict-body">
            <p className={summaryOpen ? '' : 'is-clamped'}>{verdictSummary}</p>
            {verdictLong ? (
              <button
                type="button"
                className="link trail-verdict-more"
                onClick={() => setSummaryOpen((v) => !v)}
              >
                {summaryOpen ? 'Hide summary' : 'Read full summary'}
              </button>
            ) : null}
          </div>
        </div>
      ) : null}

      {viewMode === 'raw' ? (
        <RawActivityJson steps={steps} />
      ) : (
        <div className="trail-card">
          {/* Card header */}
          <div className="trail-card-head">
            <div className="trail-card-title">
              <span className="trail-card-name">Execution flow</span>
              <span className="trail-card-goal mono" title={trail.goalLabel}>
                {trail.goalLabel}
                {run.prNumber ? ` · PR #${run.prNumber}` : ''}
              </span>
            </div>
            <div className="trail-card-status">
              <ProgressPie
                ratio={activeRatio}
                tone={isReplaying ? 'active' : trail.statusTone}
                spinning={showLiveTail}
              />
              <span className="trail-status-text mono">
                {activeStatusLabel}
                {!showLiveTail ? ` · ${filteredSteps.length} ${filteredSteps.length === 1 ? 'step' : 'steps'}` : ''}
              </span>
            </div>
          </div>

          {/* Filter pills & telemetry */}
          <div className="trail-filters">
            {(
              [
                ['all', 'All', trail.counts.all],
                ['evidence', 'Evidence', trail.counts.evidence],
                ['sandbox', 'Sandbox', trail.counts.sandbox],
                ['gates', 'Gates', trail.counts.gates],
              ] as const
            ).map(([key, label, count]) =>
              key === 'all' || count > 0 ? (
                <button
                  key={key}
                  type="button"
                  className={`trail-chip${filter === key ? ' is-active' : ''}`}
                  onClick={() => {
                    setFilter(key);
                    setReplayCount(null);
                  }}
                >
                  <span>{label}</span>
                  <span className="mono trail-chip-count">{count}</span>
                </button>
              ) : null,
            )}
            {trail.hiddenReasoningCount > 0 ? (
              <button
                type="button"
                className={`trail-chip trail-chip-muted${showReasoning ? ' is-active' : ''}`}
                onClick={() => setShowReasoning((v) => !v)}
                title="Include bare model reasoning turns"
              >
                Model turns ({trail.hiddenReasoningCount})
              </button>
            ) : null}
            <div className="trail-telemetry mono muted">
              {story.totalDurationMs > 0 ? <span>{ms(story.totalDurationMs)}</span> : null}
              {story.primaryModel ? <span>{story.primaryModel.split('/').pop()}</span> : null}
              {story.sandboxLabel ? <span>{story.sandboxLabel}</span> : null}
            </div>
          </div>

          {/* Column header (real data only — no synthetic Signal or Risk|Safe!) */}
          <div className="trail-cols">
            <span className="trail-col-graph">Flow</span>
            <span className="trail-col-proc">Step &amp; evidence</span>
            <span className="trail-col-dur">Time</span>
          </div>

          {/* Branching Flow Graph + Interactive Step Rows */}
          <div className="trail-body" ref={bodyRef}>
            <svg
              className="trail-svg"
              width={RAIL_W}
              height={bodyHeight}
              viewBox={`0 0 ${RAIL_W} ${bodyHeight}`}
              aria-hidden="true"
            >
              {/* Main trunk segments */}
              {graph.trunkSegments.map((seg) => (
                <path
                  key={seg.key}
                  d={seg.d}
                  fill="none"
                  stroke={seg.color}
                  strokeWidth="2"
                  strokeLinecap="round"
                />
              ))}

              {/* Real parallel Code Mode fork & join branch arcs */}
              {graph.branchArcs.map((arc) => (
                <path
                  key={arc.key}
                  d={arc.d}
                  fill="none"
                  stroke={arc.color}
                  strokeWidth="1.75"
                  strokeLinecap="round"
                  opacity="0.88"
                />
              ))}

              {/* Trailing dashed live line when running or replaying */}
              {showLiveTail && graph.lastNode ? (
                <line
                  x1={TRUNK_X}
                  y1={graph.lastNode.y + 6}
                  x2={TRUNK_X}
                  y2={Math.min(bodyHeight - 10, graph.lastNode.y + 52)}
                  stroke="var(--trail-safe)"
                  strokeWidth="1.75"
                  strokeDasharray="3 4"
                  className="trail-live-dash"
                />
              ) : null}

              {/* Parallel branch child nodes */}
              {graph.branchNodes.map((bn) => (
                <circle
                  key={bn.key}
                  cx={bn.cx}
                  cy={bn.cy}
                  r="3"
                  fill={bn.color}
                  stroke="var(--surface)"
                  strokeWidth="1.5"
                />
              ))}

              {/* Main step nodes */}
              {graph.nodes.map((node) => {
                const hovered = hoveredId === node.id || expandedIds.has(node.id);
                const col = toneStroke(node.tone);
                return (
                  <g key={node.id}>
                    {node.isActive ? (
                      <circle cx={node.x} cy={node.y} r="8" fill={col} className="trail-pulse-ring" />
                    ) : null}
                    {hovered && !node.isActive ? (
                      <circle cx={node.x} cy={node.y} r="7" fill={col} opacity="0.22" />
                    ) : null}
                    {node.branchKind === 'gate' ? (
                      <rect
                        x={node.x - 4}
                        y={node.y - 4}
                        width="8"
                        height="8"
                        rx="1.5"
                        transform={`rotate(45 ${node.x} ${node.y})`}
                        fill={col}
                        stroke="var(--surface)"
                        strokeWidth="1.5"
                      />
                    ) : (
                      <circle
                        cx={node.x}
                        cy={node.y}
                        r={node.isActive || hovered ? 4.8 : 4}
                        fill={col}
                        stroke="var(--surface)"
                        strokeWidth="1.6"
                      />
                    )}
                  </g>
                );
              })}
            </svg>

            {/* Step rows */}
            <div className="trail-rows">
              {visibleSteps.map((step, i) => {
                const isOpen = expandedIds.has(step.id);
                const isLiveStep = (isReplaying && i === visibleSteps.length - 1) || step.isActive;
                const verbText = isLiveStep ? step.activeVerb : step.verb;
                const isSpur = step.branchKind === 'blocked' || step.branchKind === 'error';

                return (
                  <div
                    key={step.id}
                    className={`trail-item${isOpen ? ' is-open' : ''}${isLiveStep ? ' is-live' : ''}${isSpur ? ' is-spur' : ''}`}
                    style={{ animationDelay: `${Math.min(i * 22, 200)}ms` }}
                  >
                    <button
                      type="button"
                      ref={(el) => {
                        if (el) rowRefs.current.set(step.id, el);
                        else rowRefs.current.delete(step.id);
                      }}
                      className={`trail-row tone-${step.tone}${hoveredId === step.id ? ' is-hovered' : ''}`}
                      aria-expanded={isOpen}
                      onMouseEnter={() => setHoveredId(step.id)}
                      onMouseLeave={() => setHoveredId((prev) => (prev === step.id ? null : prev))}
                      onClick={() => toggleStep(step.id)}
                    >
                      <span className={`trail-verb${isLiveStep ? ' is-live' : ''}`} title={verbText}>{verbText}</span>

                      <span className={`trail-pill tone-${step.tone}`} title={step.fullLabel}>
                        <span className={`trail-pill-icon icon-${step.icon}`}>
                          <TrailSourceIcon kind={step.icon} />
                        </span>
                        <span className="trail-pill-label" title={step.fullLabel}>
                          {step.pillLabel}
                        </span>
                        {step.pillSub ? (
                          <span className="trail-pill-sub mono muted" title={step.pillSub}>{step.pillSub}</span>
                        ) : null}
                      </span>

                      <span className="trail-right mono">
                        {step.outcomeBadge ? (
                          <span className={`trail-badge tone-${step.tone}`}>{step.outcomeBadge}</span>
                        ) : null}
                        {step.durationMs !== undefined && step.durationMs > 0 ? (
                          <span className="trail-dur muted">{ms(step.durationMs)}</span>
                        ) : null}
                      </span>
                    </button>

                    {/* Nested Code Mode parallel branches — aligned with the real SVG fork/join curves! */}
                    {step.action.branches.length > 0 ? (
                      <div className="trail-branches">
                        {step.action.branches.map((br) => (
                          <div
                            key={br.id}
                            ref={(el) => {
                              const bKey = `${step.id}:${br.id}`;
                              if (el) branchRefs.current.set(bKey, el);
                              else branchRefs.current.delete(bKey);
                            }}
                            className={`trail-branch-row status-${br.status}`}
                          >
                            <span className="trail-branch-tool mono" title={br.label}>{br.label}</span>
                            {br.target || br.detail ? (
                              <span className="trail-branch-summary muted" title={br.target || br.detail}>
                                {br.target || br.detail}
                              </span>
                            ) : null}
                            {br.durationMs !== undefined && br.durationMs > 0 ? (
                              <span className="trail-branch-dur mono muted">
                                {ms(br.durationMs)}
                              </span>
                            ) : null}
                          </div>
                        ))}
                      </div>
                    ) : null}

                    {isOpen ? <StepEvidenceDrawer step={step} compact={compact} /> : null}
                  </div>
                );
              })}

              {/* Shimmer skeleton rows while actively running or replaying */}
              {showLiveTail ? (
                <div className="trail-skeletons" aria-hidden="true">
                  <div className="trail-skel-bar" style={{ width: '58%' }} />
                  <div className="trail-skel-bar" style={{ width: '40%' }} />
                </div>
              ) : null}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
