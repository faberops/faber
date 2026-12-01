import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api, APIError, loadDiff } from './api';
import { ago, isWaiting, phase, shortHex, target, usd } from './format';
import type { Health, Overview, Pause, Run, RunDetail, WhoAmI } from './types';
import { Inspector } from './components/Inspector';
import { Palette, type Command } from './components/Palette';
import { Tabs } from './components/Tabs';
import { PhaseBadge } from './components/Badge';
import {
  AutomationsView,
  CatalogView,
  ConnectorsView,
  FleetView,
  RepositoriesView,
  ScorecardView,
  TargetClustersView,
  TrustPoliciesView,
} from './views/Resources';

export interface Boot {
  health: Health | null;
  whoami: WhoAmI | null;
  overview: Overview | null;
  pause: Pause | null;
  runs: Run[];
  detail: RunDetail | null;
  diff: string | null;
  error: string;
}

type ViewKey = 'runs' | 'automations' | 'scorecard' | 'catalog' | 'connectors' | 'repositories' | 'trustpolicies' | 'targetclusters' | 'fleet';

const views: { key: ViewKey; label: string; title: string }[] = [
  { key: 'runs', label: 'AutomationRuns', title: 'AutomationRuns' },
  { key: 'automations', label: 'Automations', title: 'Automations' },
  { key: 'scorecard', label: 'Shadow scorecard', title: 'Shadow scorecard, last 30 days' },
  { key: 'catalog', label: 'Catalog', title: 'Catalog' },
  { key: 'connectors', label: 'Connectors', title: 'Connectors' },
  { key: 'repositories', label: 'Repositories', title: 'Repositories' },
  { key: 'trustpolicies', label: 'TrustPolicies', title: 'TrustPolicies' },
  { key: 'targetclusters', label: 'TargetClusters', title: 'TargetClusters' },
  { key: 'fleet', label: 'Fleet', title: 'Fleet' },
];

type Window = '7d' | '30d' | 'all';
type Filter = 'all' | 'waiting' | 'running' | 'failed' | 'done';

const filters: { key: Filter; label: string }[] = [
  { key: 'all', label: 'All' },
  { key: 'waiting', label: 'Awaiting approval' },
  { key: 'running', label: 'Running' },
  { key: 'failed', label: 'Failed' },
  { key: 'done', label: 'Succeeded' },
];

function matchFilter(r: Run, f: Filter): boolean {
  const tone = phase(r.phase)[1];
  switch (f) {
    case 'waiting':
      return r.phase === 'WaitingApproval';
    case 'running':
      return tone === 'blue' || r.phase === 'Pending';
    case 'failed':
      return tone === 'fail';
    case 'done':
      return tone === 'ok';
    default:
      return true;
  }
}

function viewFromHash(): ViewKey {
  const k = location.hash.replace(/^#\/?/, '').split(/[/?]/)[0];
  return (views.find((v) => v.key === k)?.key ?? 'runs') as ViewKey;
}

function setRunInURL(id: string | null) {
  const u = new URL(location.href);
  if (id) u.searchParams.set('run', id);
  else u.searchParams.delete('run');
  history.replaceState(null, '', u);
}

function isTyping(e: KeyboardEvent): boolean {
  const t = e.target as HTMLElement | null;
  if (!t) return false;
  return t.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(t.tagName);
}

function setTheme(mode: 'light' | 'dark') {
  document.documentElement.dataset.theme = mode;
  try {
    localStorage.setItem('proba-theme', mode);
  } catch {
    // Storage is optional.
  }
  const u = new URL(location.href);
  if (u.searchParams.has('mode')) {
    u.searchParams.set('mode', mode);
    history.replaceState(null, '', u);
  }
}

export function App({ boot }: { boot: Boot }) {
  const [view, setView] = useState<ViewKey>(viewFromHash);
  const [runs, setRuns] = useState<Run[]>(boot.runs);
  const [overview, setOverview] = useState<Overview | null>(boot.overview);
  const [pause, setPause] = useState<Pause | null>(boot.pause);
  const [selected, setSelected] = useState<string | null>(boot.detail?.run.id ?? null);
  const [detail, setDetail] = useState<RunDetail | null>(boot.detail);
  const [diff, setDiff] = useState<string | null>(boot.diff);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [win, setWin] = useState<Window>('7d');
  const [filter, setFilter] = useState<Filter>('all');
  const [live, setLive] = useState(false);
  const [palette, setPalette] = useState(false);
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState('');
  const [error, setError] = useState(boot.error);
  const rowRefs = useRef(new Map<string, HTMLTableRowElement>());
  const readOnly = boot.whoami?.uiReadOnly ?? false;

  const visible = useMemo(() => runs.filter((r) => matchFilter(r, filter)), [runs, filter]);
  const waitingCount = useMemo(() => runs.filter((r) => r.phase === 'WaitingApproval').length, [runs]);

  useEffect(() => {
    const onHash = () => setView(viewFromHash());
    addEventListener('hashchange', onHash);
    return () => removeEventListener('hashchange', onHash);
  }, []);

  const refreshRuns = useCallback(async () => {
    try {
      const [r, o, p] = await Promise.all([api.runs(), api.overview(), api.pause()]);
      setRuns(r.items ?? []);
      setOverview(o);
      setPause(p);
      setError('');
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  const loadDetail = useCallback(async (id: string) => {
    setLoadingDetail(true);
    try {
      const d = await api.run(id);
      const text = await loadDiff(d).catch(() => null);
      setDetail(d);
      setDiff(text);
    } catch (e) {
      setStatus(e instanceof APIError ? e.message : 'Could not load this run');
    } finally {
      setLoadingDetail(false);
    }
  }, []);

  const select = useCallback(
    (id: string) => {
      setSelected(id);
      setRunInURL(id);
      setStatus('');
      rowRefs.current.get(id)?.scrollIntoView({ block: 'nearest' });
      void loadDetail(id);
    },
    [loadDetail],
  );

  // Live updates from the controller SSE stream. Bursts are coalesced into one refresh.
  const selectedRef = useRef(selected);
  selectedRef.current = selected;
  useEffect(() => {
    if (typeof EventSource === 'undefined') return;
    let es: EventSource | null = null;
    let timer = 0;
    const start = () => {
      es = new EventSource('/api/v1/events');
      es.onopen = () => setLive(true);
      es.onerror = () => setLive(false);
      es.onmessage = (m) => {
        let runId = '';
        try {
          runId = (JSON.parse(m.data) as { runId?: string }).runId ?? '';
        } catch {
          return;
        }
        window.clearTimeout(timer);
        timer = window.setTimeout(() => {
          void refreshRuns();
          if (runId && runId === selectedRef.current) void loadDetail(runId);
        }, 400);
      };
    };
    // Open after load so the stream never holds the load event.
    if (document.readyState === 'complete') start();
    else addEventListener('load', start, { once: true });
    return () => {
      es?.close();
      window.clearTimeout(timer);
      removeEventListener('load', start);
    };
  }, [refreshRuns, loadDetail]);

  const decide = useCallback(
    async (approve: boolean) => {
      const run = detail?.run;
      if (!run || !isWaiting(run) || readOnly || busy) return;
      setBusy(true);
      setStatus(approve ? 'Approving' : 'Rejecting');
      try {
        if (approve) await api.approve(run.id);
        else await api.reject(run.id);
        setStatus(`${approve ? 'Approved' : 'Rejected'} ${run.name}`);
        await Promise.all([refreshRuns(), loadDetail(run.id)]);
      } catch (e) {
        setStatus(e instanceof Error ? e.message : String(e));
      } finally {
        setBusy(false);
      }
    },
    [detail, readOnly, busy, refreshRuns, loadDetail],
  );

  const move = useCallback(
    (delta: number) => {
      if (visible.length === 0) return;
      const i = visible.findIndex((r) => r.id === selected);
      const next = i < 0 ? 0 : Math.min(Math.max(i + delta, 0), visible.length - 1);
      if (visible[next].id !== selected) select(visible[next].id);
    },
    [visible, selected, select],
  );

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setPalette((o) => !o);
        return;
      }
      if (palette || isTyping(e) || e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === '/') {
        e.preventDefault();
        setPalette(true);
      } else if (e.key === 'j' && view === 'runs') {
        e.preventDefault();
        move(1);
      } else if (e.key === 'k' && view === 'runs') {
        e.preventDefault();
        move(-1);
      } else if (e.key === 'a') {
        void decide(true);
      } else if (e.key === 'r') {
        void decide(false);
      }
    };
    addEventListener('keydown', onKey);
    return () => removeEventListener('keydown', onKey);
  }, [palette, view, move, decide]);

  const commands = useMemo<Command[]>(() => {
    const out: Command[] = views.map((v) => ({
      id: `view-${v.key}`,
      label: `Go to ${v.label}`,
      run: () => {
        location.hash = `#/${v.key}`;
      },
    }));
    out.push(
      { id: 'theme-light', label: 'Switch to light theme', run: () => setTheme('light') },
      { id: 'theme-dark', label: 'Switch to dark theme', run: () => setTheme('dark') },
    );
    for (const r of runs.slice(0, 50)) {
      out.push({
        id: `run-${r.id}`,
        label: `${r.name} ${r.policyName}`,
        hint: phase(r.phase)[0],
        run: () => {
          location.hash = '#/runs';
          select(r.id);
        },
      });
    }
    return out;
  }, [runs, select]);

  const current = views.find((v) => v.key === view) ?? views[0];
  const autonomy = pause ? (pause.paused ? 'PAUSED' : 'RUNNING') : 'UNKNOWN';

  return (
    <div className="shell">
      <aside className="rail" aria-label="Proba navigation">
        <div className="rail-top">
          <div className="brand">
            <span className="brand-name">
              <svg width="18" height="18" viewBox="0 0 32 32" aria-hidden="true">
                <rect width="32" height="32" rx="7" fill="var(--blue)" />
                <path d="M10 25V11l4-4h10l-4 4h-6v14h-4Z" fill="#FFFFFF" />
                <path d="M8 15h14l-4 4H8v-4Z" fill="#FFFFFF" />
              </svg>
              Proba
            </span>
            <span className="brand-auto" aria-label={`Autonomy: ${autonomy}`}>
              <span className={`dot ${autonomy === 'RUNNING' ? 'ok' : autonomy === 'PAUSED' ? 'warn' : 'dim'}`} aria-hidden="true" />
              Autonomy: {autonomy}
            </span>
            <span className="ver mono">{boot.health?.version ?? 'dev'}</span>
          </div>
          <nav aria-label="Views">
            <div className="nav-label">Console</div>
            <div className="nav">
              {views.map((v) => (
                <a key={v.key} href={`#/${v.key}`} aria-current={v.key === view ? 'page' : undefined}>
                  <span>{v.label}</span>
                  {v.key === 'runs' && waitingCount > 0 ? (
                    <span className="nav-count mono" aria-label={`${waitingCount} awaiting approval`}>
                      {waitingCount}
                    </span>
                  ) : null}
                </a>
              ))}
            </div>
          </nav>
        </div>
        <div className="rail-foot">
          <div className="autonomy" role="status">
            <div className="r1">
              <span className={`dot ${autonomy === 'RUNNING' ? 'ok' : autonomy === 'PAUSED' ? 'warn' : 'dim'}`} aria-hidden="true" />
              Autonomy: {autonomy}
            </div>
            <div className="r2">
              {pause?.paused ? `Paused by ${pause.actor || 'an operator'}` : `${overview?.activeRuns ?? 0} active, kill switch off`}
            </div>
          </div>
          <button type="button" className="ghost-btn" onClick={() => setPalette(true)}>
            <span>Commands</span>
            <span className="kbd">Ctrl K</span>
          </button>
        </div>
      </aside>

      <main>
        <section className="center" aria-labelledby="view-title">
          <header className="topbar">
            <div className="topbar-l">
              <h1 id="view-title">{current.title}</h1>
              <span className={`live${live ? ' on' : ''}`} role="status">
                <span className={`dot ${live ? 'ok' : 'dim'}`} aria-hidden="true" />
                {live ? 'Live' : 'Offline'}
              </span>
            </div>
            <div className="topbar-r">
              {view === 'runs' ? (
                <Tabs
                  className="win-tabs"
                  label="Metrics window"
                  idPrefix="win"
                  panelId="metrics-panel"
                  value={win}
                  onChange={setWin}
                  items={[
                    { key: '7d', label: '7 days' },
                    { key: '30d', label: '30 days' },
                    { key: 'all', label: 'All time' },
                  ]}
                />
              ) : null}
              <button type="button" className="cmdk" onClick={() => setPalette(true)} aria-label="Open command palette">
                <span className="l-long">Jump to</span>
                <span className="kbd">Ctrl K</span>
                <span className="l-short">Commands</span>
              </button>
            </div>
          </header>

          {error ? <div className="notice" role="alert">{error}</div> : null}

          {view === 'runs' ? (
            <RunsPane
              runs={visible}
              total={runs.length}
              overview={overview}
              waiting={waitingCount}
              win={win}
              filter={filter}
              setFilter={setFilter}
              selected={selected}
              select={select}
              rowRefs={rowRefs.current}
            />
          ) : (
            <ResourceView view={view} />
          )}
        </section>

        <Inspector
          detail={detail}
          diff={diff}
          loading={loadingDetail}
          readOnly={readOnly}
          busy={busy}
          status={status}
          onApprove={() => void decide(true)}
          onReject={() => void decide(false)}
        />
      </main>

      <Palette open={palette} onOpenChange={setPalette} commands={commands} />
    </div>
  );
}

function ResourceView({ view }: { view: ViewKey }) {
  switch (view) {
    case 'automations':
      return <AutomationsView />;
    case 'scorecard':
      return <ScorecardView />;
    case 'catalog':
      return <CatalogView />;
    case 'connectors':
      return <ConnectorsView />;
    case 'repositories':
      return <RepositoriesView />;
    case 'trustpolicies':
      return <TrustPoliciesView />;
    case 'targetclusters':
      return <TargetClustersView />;
    case 'fleet':
      return <FleetView />;
    default:
      return null;
  }
}

function RunsPane(p: {
  runs: Run[];
  total: number;
  overview: Overview | null;
  waiting: number;
  win: Window;
  filter: Filter;
  setFilter: (f: Filter) => void;
  selected: string | null;
  select: (id: string) => void;
  rowRefs: Map<string, HTMLTableRowElement>;
}) {
  const o = p.overview;
  const w = o ? (p.win === '7d' ? o.runs7d : p.win === '30d' ? o.runs30d : null) : null;
  const total = w ? w.total : (o?.totalRuns ?? 0);
  const cost = w ? w.costUsd : (o?.totalCostUsd ?? 0);
  const ok = w ? (w.byPhase.Succeeded ?? 0) : null;
  const failed = w ? (w.byPhase.Failed ?? 0) : null;
  const winLabel = p.win === '7d' ? 'in 7 days' : p.win === '30d' ? 'in 30 days' : 'since install';

  return (
    <>
      <div className="metrics" id="metrics-panel" role="tabpanel" aria-labelledby={`win-${p.win}`}>
        <div className="metric">
          <div className="l">Runs {winLabel}</div>
          <div className="v mono">{total}</div>
          <div className="s">{ok === null ? `${o?.activeRuns ?? 0} active now` : `${ok} succeeded, ${failed} failed`}</div>
        </div>
        <div className="metric">
          <div className="l">Awaiting approval</div>
          <div className="v mono">{p.waiting}</div>
          <div className="s">{p.waiting > 0 ? 'press A or R in the inspector' : 'nothing to decide'}</div>
        </div>
        <div className="metric">
          <div className="l">Verified pull requests</div>
          <div className="v mono">{o?.prs.verified ?? 0}</div>
          <div className="s">{o?.prs.merged ?? 0} merged since install</div>
        </div>
        <div className="metric">
          <div className="l">Model spend {winLabel}</div>
          <div className="v mono">{usd(cost)}</div>
          <div className="s">{total > 0 ? `${usd(cost / total)} per run` : 'no runs yet'}</div>
        </div>
      </div>

      <div className="filterbar">
        <div className="scroll-x">
          <div className="seg" aria-label="Filter runs by phase">
            {filters.map((f) => (
              <button key={f.key} type="button" aria-pressed={p.filter === f.key} onClick={() => p.setFilter(f.key)}>
                {f.label}
              </button>
            ))}
          </div>
        </div>
        <span className="count nw mono">
          {p.runs.length} of {p.total}
        </span>
      </div>

      {p.runs.length === 0 ? (
        <div className="empty">
          <strong>No runs match</strong>
          {p.total === 0 ? (
            <>
              Runs appear when an Automation fires. Run <span className="mono">faberctl status</span> to check the controller.
            </>
          ) : (
            'Pick another phase filter.'
          )}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="tbl rows" aria-label="AutomationRuns" role="grid">
            <thead>
              <tr>
                <th scope="col">Run</th>
                <th scope="col">Automation</th>
                <th scope="col">Target</th>
                <th scope="col">Phase</th>
                <th scope="col">Trust</th>
                <th scope="col">Verdict sha256</th>
                <th scope="col" className="num">
                  Cost
                </th>
                <th scope="col" className="num">
                  Started
                </th>
              </tr>
            </thead>
            <tbody>
              {p.runs.map((r) => (
                <tr
                  key={r.id}
                  ref={(el) => {
                    if (el) p.rowRefs.set(r.id, el);
                    else p.rowRefs.delete(r.id);
                  }}
                  aria-selected={r.id === p.selected}
                  onClick={() => p.select(r.id)}
                >
                  <td className="mono">{r.name}</td>
                  <td>{r.policyName}</td>
                  <td className="mono ink2">{target(r)}</td>
                  <td>
                    <PhaseBadge phase={r.phase} />
                  </td>
                  <td className="mono">{r.trustDecision?.effective ?? <span className="muted">none</span>}</td>
                  <td className="mono ink2" title={r.evidence?.verdictDigest}>
                    {r.evidence?.verdictDigest ? shortHex(r.evidence.verdictDigest) : <span className="muted">none</span>}
                  </td>
                  <td className="num mono">{usd(r.costUsd)}</td>
                  <td className="num ink2">{ago(r.startedAt)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

