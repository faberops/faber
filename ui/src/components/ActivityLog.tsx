import { useId, useMemo, useState, type CSSProperties } from 'react';
import {
  buildActivityStory,
  formatStepTime,
  type ActorKind,
  type StoryCard,
  type TurnAction,
  type WaterfallCategory,
} from '../activityModel';
import { ms } from '../format';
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

const ACTOR_PIXELS: Record<ActorKind, [number, number, number][]> = {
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

function ActorIcon({ actor, size = 14 }: { actor: ActorKind; size?: number }) {
  const cells = ACTOR_PIXELS[actor];
  return (
    <svg
      className={`act-actor-ico act-actor-${actor}`}
      viewBox="0 0 16 16"
      width={size}
      height={size}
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

function ActionEvidenceDrawer({ action }: { action: TurnAction }) {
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

  return (
    <div className="story-drawer">
      <div className="story-drawer-head">
        <div className="story-drawer-title">
          <ActorIcon actor={action.actor} size={13} />
          <span className="story-drawer-label">{action.label}</span>
          {action.target ? <span className="story-drawer-target mono">{action.target}</span> : null}
          {action.durationMs > 0 ? <span className="story-drawer-dur mono">{ms(action.durationMs)}</span> : null}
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
            <span className="muted mono">Raw step payload</span>
            <Copy text={rawJson} label="Copy JSON" />
          </div>
          <pre className="story-pre mono">{rawJson}</pre>
        </div>
      ) : (
        <div className="story-drawer-body">
          {action.command ? (
            <div className="story-code-block">
              <div className="story-code-bar">
                <span className="muted mono">{action.codeMode ? 'Starlark script' : 'Command'}</span>
                <Copy text={action.command} label="Copy" />
              </div>
              <pre className="story-pre mono">{action.command}</pre>
            </div>
          ) : null}

          {action.codeMode && action.codeMode.logs.length > 0 ? (
            <div className="story-code-block">
              <div className="story-code-bar">
                <span className="muted mono">Script logs</span>
              </div>
              <pre className="story-pre mono">{action.codeMode.logs.join('\n')}</pre>
            </div>
          ) : null}

          {formattedOutput ? (
            <div className="story-code-block">
              <div className="story-code-bar">
                <span className="muted mono">Output</span>
                <Copy text={formattedOutput} label="Copy" />
              </div>
              <pre className="story-pre mono">{formattedOutput}</pre>
            </div>
          ) : null}

          {!action.command && !action.outputPreview && action.fields.length > 0 ? (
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

function CodeModeSpotlight({
  action,
  onInspect,
  active,
  drawerId,
}: {
  action: TurnAction;
  onInspect: () => void;
  active: boolean;
  drawerId: string;
}) {
  const cm = action.codeMode;
  if (!cm) return null;
  const nestedCount = cm.nestedToolCalls || cm.toolsInvoked.length;
  return (
    <div className={`story-cm-box${active ? ' is-selected' : ''}`}>
      <div className="story-cm-head">
        <div className="story-cm-title-wrap">
          <ActorIcon actor="codemode" size={14} />
          <span className="story-cm-title">Starlark Code Mode</span>
          {nestedCount > 0 ? (
            <span className="story-cm-badge mono">
              {nestedCount} {nestedCount === 1 ? 'call' : 'calls'} batched in 1 turn
            </span>
          ) : null}
        </div>
        <div className="story-cm-meta">
          {cm.executionSteps ? <span className="mono muted">{cm.executionSteps.toLocaleString()} steps</span> : null}
          {action.durationMs > 0 ? <span className="mono muted">{ms(action.durationMs)}</span> : null}
          <button
            type="button"
            className="btn btn-xs"
            aria-expanded={active}
            aria-controls={drawerId}
            onClick={onInspect}
          >
            {active ? 'Hide script' : 'View script'}
          </button>
        </div>
      </div>
      {cm.toolsInvoked.length > 0 ? (
        <div className="story-cm-fanout">
          {cm.toolsInvoked.map((tool, idx) => (
            <span key={`${tool}-${idx}`} className="story-cm-node mono">
              {tool}
            </span>
          ))}
        </div>
      ) : null}
    </div>
  );
}

function OpenShellSpotlight({ action }: { action: TurnAction }) {
  const os = action.openShell;
  if (!os) return null;
  return (
    <div className="story-os-strip">
      <span className="story-os-badge">
        <ActorIcon actor="openshell" size={12} />
        <span>OpenShell{os.landlock ? ' Landlock' : ''}</span>
      </span>
      {os.egressAllowlist.length > 0 ? (
        <span className="story-os-pill mono">Allowlist: {os.egressAllowlist.join(', ')}</span>
      ) : null}
      {os.providers.length > 0 ? (
        <span className="story-os-pill mono">
          Brokered: {os.providers.join(', ')}
        </span>
      ) : null}
      {os.blockedEgress.length > 0 ? (
        <span className="story-os-pill is-blocked mono">
          Blocked: {os.blockedEgress.join(', ')} (EACCES)
        </span>
      ) : null}
    </div>
  );
}

function TurnCardView({
  card,
  index,
  isLast,
  isLiveActive,
  forceExpand,
}: {
  card: StoryCard;
  index: number;
  isLast: boolean;
  isLiveActive: boolean;
  forceExpand: boolean | null;
}) {
  const [selectedActionId, setSelectedActionId] = useState<string | null>(null);
  const [showFullThought, setShowFullThought] = useState(false);
  const drawerId = useId();

  const selectedAction = useMemo(() => {
    if (selectedActionId) {
      return card.actions.find((a) => a.id === selectedActionId) || null;
    }
    if (forceExpand === true && card.actions.length > 0) {
      return card.actions[0];
    }
    return null;
  }, [selectedActionId, forceExpand, card.actions]);

  const thoughtExpanded = forceExpand === true || showFullThought;
  const timeText = formatStepTime(card.createdAt);

  if (card.kind === 'milestone') {
    return (
      <div className={`story-row story-row-milestone story-cat-${card.category}`}>
        <div className="story-spine" aria-hidden="true">
          <span className={`story-node-milestone tone-${card.status}`}>
            <ActorIcon actor={card.actor} size={11} />
          </span>
          {!isLast ? <span className="story-rail-line" /> : null}
        </div>
        <div className="story-milestone-card">
          <div className="story-milestone-head">
            <span className="story-milestone-tag">{card.milestoneKind === 'setup' ? 'Gather' : 'Gate & Verify'}</span>
            <div className="story-action-pills">
              {card.actions.map((a) => {
                const isSel = selectedAction?.id === a.id;
                return (
                  <button
                    key={a.id}
                    type="button"
                    className={`story-pill tone-${a.status}${isSel ? ' is-selected' : ''}`}
                    aria-expanded={isSel}
                    aria-controls={drawerId}
                    onClick={() => setSelectedActionId(isSel ? null : a.id)}
                  >
                    <span className="story-pill-label">{a.label}</span>
                    {a.target ? <span className="story-pill-target mono">{a.target}</span> : null}
                    {a.outcomeHint ? <span className="story-pill-hint mono">{a.outcomeHint}</span> : null}
                  </button>
                );
              })}
            </div>
            <span className="story-dur mono">{card.durationMs > 0 ? ms(card.durationMs) : ''}</span>
          </div>
          <div id={drawerId} className={`story-drawer-collapse${selectedAction ? ' is-open' : ''}`}>
            <div className="story-drawer-inner">
              {selectedAction ? <ActionEvidenceDrawer action={selectedAction} /> : null}
            </div>
          </div>
        </div>
      </div>
    );
  }

  const numText = String(card.turnNumber ?? 0).padStart(2, '0');
  const codeModeActions = card.actions.filter((a) => a.codeMode);
  const openShellActions = card.actions.filter((a) => a.openShell);
  const regularActions = card.actions.filter((a) => !a.codeMode);

  const staggerMs = Math.min(index, 10) * 26;
  return (
    <div
      className={`story-row story-row-turn story-cat-${card.category} tone-${card.status}${isLiveActive ? ' is-live' : ''}`}
      style={{ '--stagger': `${staggerMs}ms` } as CSSProperties}
    >
      <div className="story-spine" aria-hidden="true">
        <span className={`story-turn-badge cat-${card.category} tone-${card.status}${isLiveActive ? ' is-live' : ''} mono`}>{numText}</span>
        {!isLast ? <span className={`story-rail-line${isLiveActive ? ' is-live' : ''}`} /> : null}
      </div>

      <article className={`story-card cat-${card.category} tone-${card.status}${isLiveActive ? ' is-live' : ''}`}>
        <header className="story-card-head">
          <div className="story-card-title-group">
            <h3 className="story-card-title">{card.headline}</h3>
          </div>
          <div className="story-card-meta mono">
            {card.durationMs > 0 ? <span className="story-dur-chip">{ms(card.durationMs)}</span> : null}
            {timeText ? <span className="story-time">{timeText}</span> : null}
          </div>
        </header>

        {card.reasoning ? (
          <div className="story-thought">
            <p className="story-thought-text">
              {thoughtExpanded && card.fullReasoning ? card.fullReasoning : card.reasoning}
            </p>
            {card.fullReasoning && card.fullReasoning.length > (card.reasoning?.length || 0) + 10 ? (
              <button
                type="button"
                className="story-thought-more"
                aria-expanded={thoughtExpanded}
                onClick={() => setShowFullThought((v) => !v)}
              >
                {thoughtExpanded ? 'Less' : 'Full reasoning'}
              </button>
            ) : null}
          </div>
        ) : null}

        {codeModeActions.map((a) => (
          <CodeModeSpotlight
            key={a.id}
            action={a}
            active={selectedAction?.id === a.id}
            drawerId={drawerId}
            onInspect={() => setSelectedActionId(selectedAction?.id === a.id ? null : a.id)}
          />
        ))}

        {openShellActions.map((a) => (
          <OpenShellSpotlight key={`os-${a.id}`} action={a} />
        ))}

        {regularActions.length > 0 ? (
          <div className="story-action-pills">
            {regularActions.map((a) => {
              const isSel = selectedAction?.id === a.id;
              return (
                <button
                  key={a.id}
                  type="button"
                  className={`story-pill tone-${a.status}${isSel ? ' is-selected' : ''}`}
                  aria-expanded={isSel}
                  aria-controls={drawerId}
                  onClick={() => setSelectedActionId(isSel ? null : a.id)}
                  title="Inspect command and output"
                >
                  <ActorIcon actor={a.actor} size={12} />
                  <span className="story-pill-label">
                    {regularActions.length === 1 && a.label.toLowerCase() === card.headline.toLowerCase().replace(/ \(.*\)$/, '')
                      ? (a.toolName || 'Inspect step')
                      : a.label}
                  </span>
                  {a.target && !card.headline.includes(a.target) ? <span className="story-pill-target mono">{a.target}</span> : null}
                  {a.outcomeHint ? <span className="story-pill-hint mono">{a.outcomeHint}</span> : null}
                </button>
              );
            })}
          </div>
        ) : null}

        <div id={drawerId} className={`story-drawer-collapse${selectedAction ? ' is-open' : ''}`}>
          <div className="story-drawer-inner">
            {selectedAction ? <ActionEvidenceDrawer action={selectedAction} /> : null}
          </div>
        </div>
      </article>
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
  const [mode, setMode] = useState<LogViewMode>('story');
  const [activeFilter, setActiveFilter] = useState<WaterfallCategory | 'all'>('all');
  const [forceExpand, setForceExpand] = useState<boolean | null>(null);
  const [verdictOpen, setVerdictOpen] = useState(false);
  const baseId = useId();
  const tabIdPrefix = `${baseId}-tab`;
  const panelId = `${baseId}-panel`;

  const story = useMemo(
    () => buildActivityStory(run, steps, evidence, running),
    [run, steps, evidence, running],
  );

  const visibleCards = useMemo(() => {
    if (activeFilter === 'all') return story.cards;
    return story.cards.filter(
      (c) => c.category === activeFilter || c.actions.some((a) => a.category === activeFilter),
    );
  }, [story.cards, activeFilter]);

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

  const handleToggleAll = () => {
    setForceExpand((prev) => (prev === true ? false : true));
  };

  const waterfallLabel = useMemo(() => {
    if (story.waterfall.length === 0) return 'Execution time breakdown';
    return `Execution time breakdown: ${story.waterfall.map((s) => `${s.label} ${ms(s.durationMs)}`).join(', ')}`;
  }, [story.waterfall]);

  return (
    <div className={`story-shell${compact ? ' is-compact' : ''}`}>
      <div className="story-toolbar">
        <Tabs<LogViewMode>
          className="story-seg"
          label="Execution view"
          idPrefix={tabIdPrefix}
          panelId={panelId}
          value={mode}
          onChange={setMode}
          items={[
            { key: 'story', label: 'Execution story' },
            { key: 'json', label: 'Raw JSON' },
          ]}
        />
        <div className="story-toolbar-right">
          {mode === 'story' && story.cards.length > 0 ? (
            <button
              type="button"
              className="btn btn-xs"
              aria-expanded={forceExpand === true}
              onClick={handleToggleAll}
            >
              {forceExpand === true ? 'Collapse details' : 'Expand details'}
            </button>
          ) : null}
          {mode === 'json' ? <Copy text={fullRawJson} label="Copy JSON" /> : null}
        </div>
      </div>

      <div id={panelId} role="tabpanel" aria-labelledby={`${tabIdPrefix}-${mode}`}>
        {mode === 'story' && story.verdict ? (
          <div className={`story-verdict tone-${story.verdict.tone}`}>
            <span className={`story-verdict-badge tone-${story.verdict.tone} mono`}>
              {story.verdict.action}
            </span>
            <div className="story-verdict-body">
              <p className={`story-verdict-text${!verdictOpen ? ' is-clamped' : ''}`}>{story.verdict.summary}</p>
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

        {mode === 'story' && (story.waterfall.length > 0 || story.primaryModel || story.sandboxLabel) ? (
          <div className="story-overview">
            {story.waterfall.length > 0 ? (
              <div className="story-waterfall-bar" role="img" aria-label={waterfallLabel}>
                {story.waterfall.map((seg) => (
                  <span
                    key={seg.category}
                    className={`story-wf-seg cat-${seg.category}${activeFilter === seg.category ? ' is-active' : ''}`}
                    style={{ flexGrow: Math.max(seg.pct, 3) }}
                    title={`${seg.label}: ${ms(seg.durationMs)} (${seg.count})`}
                    aria-hidden="true"
                  />
                ))}
              </div>
            ) : null}
            <div className="story-filter-row">
              <div className="story-filters">
                <button
                  type="button"
                  className={`story-filter-chip${activeFilter === 'all' ? ' is-active' : ''}`}
                  aria-pressed={activeFilter === 'all'}
                  onClick={() => setActiveFilter('all')}
                >
                  All ({story.cards.length})
                </button>
                {story.waterfall.map((seg) => (
                  <button
                    key={seg.category}
                    type="button"
                    className={`story-filter-chip${activeFilter === seg.category ? ' is-active' : ''}`}
                    aria-pressed={activeFilter === seg.category}
                    onClick={() => setActiveFilter((cur) => (cur === seg.category ? 'all' : seg.category))}
                  >
                    <span className={`story-swatch cat-${seg.category}`} aria-hidden="true" />
                    <span>{seg.label}</span>
                    <span className="mono muted">{ms(seg.durationMs)}</span>
                  </button>
                ))}
              </div>
              <div className="story-env-tags mono">
                <span>{story.turnCount} {story.turnCount === 1 ? 'turn' : 'turns'}</span>
                <span>{story.actionCount} {story.actionCount === 1 ? 'action' : 'actions'}</span>
                {story.codeModeBatches > 0 ? (
                  <span className="story-kpi-cm">
                    Code Mode {story.codeModeNestedCalls} calls
                  </span>
                ) : null}
                {story.totalDurationMs > 0 ? <span>{ms(story.totalDurationMs)}</span> : null}
                {elapsedLabel && running ? <span>{elapsedLabel}</span> : null}
                {story.primaryModel ? <span>{story.primaryModel}</span> : null}
                {story.sandboxLabel ? <span>{story.sandboxLabel}</span> : null}
              </div>
            </div>
          </div>
        ) : null}

        {mode === 'json' ? (
          <div className="act-raw-panel">
            <pre className="act-raw-pre act-raw-full mono">{fullRawJson}</pre>
          </div>
        ) : visibleCards.length === 0 ? (
          <p className="muted act-empty">
            {running ? 'Waiting for the first step from the operator.' : 'No steps match the selected filter.'}
          </p>
        ) : (
          <div className="story-timeline">
            {visibleCards.map((card, idx) => (
              <TurnCardView
                key={card.id}
                card={card}
                index={idx}
                isLast={idx === visibleCards.length - 1}
                isLiveActive={running && idx === visibleCards.length - 1}
                forceExpand={forceExpand}
              />
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
