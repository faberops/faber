import { useId, useMemo, useState } from 'react';
import {
  buildActivityStory,
  formatStepTime,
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
          <span className="mono">{action.toolName}</span>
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
          {action.summary && action.category !== 'reasoning' ? <p>{action.summary}</p> : null}
          {action.codeMode?.executionSteps ? <p>{action.codeMode.executionSteps} Starlark steps</p> : null}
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

const EVENT_LABELS: Record<string, string> = {
  pre_check: 'Trigger check',
  extract_diff: 'Extract diff',
  diff_gate: 'Diff gate',
  verifier: 'Verifier',
  approval: 'Approval',
  pr_sync: 'Pull request sync',
  pr_feedback: 'Pull request feedback',
};

function EventRow({ action, longest, open, onToggle }: {
  action: TurnAction;
  longest: number;
  open: boolean;
  onToggle: () => void;
}) {
  const panel = useId();
  const cm = action.codeMode;
  const os = action.openShell;
  const step = action.rawSteps[0];
  const label = cm ? 'Code Mode' : os ? 'OpenShell' : EVENT_LABELS[step.kind] || action.label;
  const timed = action.rawSteps.some((s) => s.durationMs !== undefined);
  const duration = timed ? ms(action.durationMs) || '0 ms' : 'Unknown';
  return (
    <li className={`story-event tone-${action.status}`}>
      <button type="button" className="story-event-toggle" aria-expanded={open} aria-controls={panel} onClick={onToggle}>
        <span className="story-event-name">
          <svg width="12" height="12" viewBox="0 0 12 12" aria-hidden="true">
            <path d={open ? 'M1 4l5 5 5-5' : 'M4 1l5 5-5 5'} fill="none" stroke="currentColor" strokeWidth="1.5" />
          </svg>
          <span>
            {label}
            {action.status === 'bad' ? ' (failed)' : null}
            {cm && cm.nestedToolCalls > 0 ? ` · ${cm.nestedToolCalls} ${cm.nestedToolCalls === 1 ? 'call' : 'calls'}` : null}
          </span>
        </span>
        <span className="event-track" aria-hidden="true">
          <span style={{ width: `${longest ? action.durationMs * 100 / longest : 0}%` }} />
        </span>
        <span className="event-duration mono">{duration}</span>
        {action.category === 'reasoning' && action.summary ? <small>{action.summary}</small> : null}
      </button>
      {cm && action.branches.length > 0 ? (
        <ul className="story-branches" aria-label="Batched calls">
          {action.branches.map((call) => (
            <li key={call.id}>
              <span className="mono">{call.label}{call.status === 'bad' ? ' (failed)' : ''}</span>
              <span className="mono muted">{ms(call.durationMs)}</span>
              {open && call.target ? <span className="muted">{call.target}</span> : null}
            </li>
          ))}
        </ul>
      ) : null}
      {os ? (
        <div className="story-boundary">
          <strong>Egress boundary</strong>
          <dl>
            <dt>Allowed hosts</dt><dd className="mono">{os.egressAllowlist.join(', ') || 'Not recorded'}</dd>
            <dt>Brokered by</dt><dd className="mono">{os.providers.join(', ') || 'Not recorded'}</dd>
            {os.egressBlocked ? <><dt>Blocked</dt><dd className="mono b-fail">{os.blockedEgress.join(', ') || 'Connection denied'}</dd></> : null}
          </dl>
        </div>
      ) : null}
      <div id={panel} hidden={!open}>{open ? <ActionEvidenceDrawer action={action} /> : null}</div>
    </li>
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
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [verdictOpen, setVerdictOpen] = useState(false);
  const baseId = useId();
  const tabIdPrefix = `${baseId}-tab`;
  const panelId = `${baseId}-panel`;

  const story = useMemo(
    () => buildActivityStory(run, steps, evidence, running),
    [run, steps, evidence, running],
  );

  const visible = story.events.filter((event) => activeFilter === 'all' || event.category === activeFilter);
  const allExpanded = visible.length > 0 && visible.every((event) => expanded.has(event.id));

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

  const toggleEvents = (events: TurnAction[], open: boolean) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      for (const event of events) {
        if (open) next.add(event.id);
        else next.delete(event.id);
      }
      return next;
    });
  };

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
          {mode === 'story' && visible.length > 0 ? (
            <button
              type="button"
              className="btn btn-xs"
              aria-expanded={allExpanded}
              onClick={() => toggleEvents(visible, !allExpanded)}
            >
              {allExpanded ? 'Collapse details' : 'Expand details'}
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
              <p className={`story-verdict-text${!verdictOpen && story.verdict.summary.length > 150 ? ' is-clamped' : ''}`}>{story.verdict.summary}</p>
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
            <div className="story-filter-row">
              <div className="story-filters" role="group" aria-label="Filter events by category">
                <button
                  type="button"
                  className={`story-filter-chip${activeFilter === 'all' ? ' is-active' : ''}`}
                  aria-pressed={activeFilter === 'all'}
                  onClick={() => setActiveFilter('all')}
                >
                  All events
                </button>
                {story.waterfall.map((seg) => (
                  <button
                    key={seg.category}
                    type="button"
                    className={`story-filter-chip${activeFilter === seg.category ? ' is-active' : ''}`}
                    aria-pressed={activeFilter === seg.category}
                    onClick={() => setActiveFilter((cur) => (cur === seg.category ? 'all' : seg.category))}
                  >
                    <span>{seg.label}</span>
                    <span className="mono muted">{ms(seg.durationMs)}</span>
                  </button>
                ))}
              </div>
              <div className="story-env-tags">
                <span>{activeFilter === 'all' ? '' : `${visible.length} of `}{story.events.length} {story.events.length === 1 ? 'event' : 'events'}</span>
                {story.totalDurationMs > 0 ? <span>{ms(story.totalDurationMs)} total</span> : null}
                {elapsedLabel && running ? <span>{elapsedLabel}</span> : null}
                {story.primaryModel ? <span className="mono">{story.primaryModel}</span> : null}
                {story.sandboxLabel ? <span>{story.sandboxLabel}</span> : null}
              </div>
            </div>
          </div>
        ) : null}

        {mode === 'json' ? (
          <div className="act-raw-panel">
            <pre className="act-raw-pre mono" tabIndex={0} aria-label="Raw activity JSON">{fullRawJson}</pre>
          </div>
        ) : visible.length === 0 ? (
          <p className="muted act-empty">
            {running ? 'Waiting for the first step from the operator.' : story.events.length ? 'No steps match the selected filter.' : 'No steps recorded.'}
          </p>
        ) : (
          <>
            <div className="story-scale">
              <span>Event</span>
              <span>Duration{story.longestEventMs > 0 ? ` (max ${ms(story.longestEventMs)})` : ''}</span>
            </div>
            <ol className="story-timeline">
              {visible.map((action) => (
                <EventRow
                  key={action.id}
                  action={action}
                  longest={story.longestEventMs}
                  open={expanded.has(action.id)}
                  onToggle={() => toggleEvents([action], !expanded.has(action.id))}
                />
              ))}
            </ol>
          </>
        )}
      </div>
    </div>
  );
}
