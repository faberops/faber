import { Tooltip } from '@base-ui/react/tooltip';
import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent as ReactKeyEvent } from 'react';
import { api, APIError, describeAPIError, latestDiffArtifact, loadDiff } from './api';
import { Copy, PhaseBadge, TrustLabel } from './components/Badge';
import { DetailSheet, type SelectedResource } from './components/DetailSheet';
import {
  ConfirmActionDialog,
  DiffDialog,
  MobileNavDrawer,
  PauseDialog,
  QuarantineDialog,
  ShortcutDialog,
  type ConfirmActionRequest,
  type NavGroup,
  type QuarantineDialogTarget,
} from './components/Dialogs';
import { BrandMark, FilterIcon, MenuIcon, MoonIcon, NavIcon, SearchIcon, SunIcon } from './components/Icons';
import { ErrorState } from './components/ErrorState';
import { GuidedEmpty } from './components/GuidedEmpty';
import { Inspector, type DetailError, type InspectorMode } from './components/Inspector';
import { Palette, type Command } from './components/Palette';
import { Tabs } from './components/Tabs';
import { ToastRegion, type ToastItem } from './components/Toast';
import { ARM_DURATION_MS, canDecideRun, isArmedFor, nextApproveAction, type ArmState } from './decisionGuard';
import { absTime, ago, changeBadge, mergeHeadRuns, phase, runHeadline, runProposal, target, usd } from './format';
import type {
  Health,
  Overview,
  Pause,
  Run,
  RunDetail,
  UpgradeObservation,
  UpgradeQuarantineRequest,
  VersionQuarantine,
  WhoAmI,
} from './types';
import {
  buildNavGroups,
  commitRoute,
  parseRoute,
  type InspectorTab,
  type PhaseFilter,
  type RouteState,
  type ViewKey,
  type WindowKey,
} from './urlState';
import {
  AuditView,
  AutomationsView,
  CatalogView,
  ConnectorsView,
  FleetView,
  invalidateCache,
  MemoryView,
  RepositoriesView,
  ScorecardView,
  TargetClustersView,
  TrustPoliciesView,
} from './views/Resources';
import { UpgradesView } from './views/Upgrades';

export interface Boot {
  route: RouteState;
  health: Health | null;
  whoami: WhoAmI | null;
  overview: Overview | null;
  pause: Pause | null;
  runs: Run[];
  detail: RunDetail | null;
  detailError: DetailError | null;
  diff: string | null;
  error: string;
  lastUpdatedAt: string | null;
}

const VIEW_TITLES: Record<ViewKey, string> = {
  runs: 'Runs',
  automations: 'Automations',
  upgrades: 'Upgrades',
  scorecard: 'Scorecard',
  memory: 'Memory',
  audit: 'Audit',
  catalog: 'Catalog',
  connectors: 'Connectors',
  repositories: 'Repositories',
  trustpolicies: 'Trust policies',
  targetclusters: 'Target clusters',
  fleet: 'Fleet',
};

const PHASE_FILTERS: { key: PhaseFilter; label: string; fullLabel?: string }[] = [
  { key: 'all', label: 'All' },
  { key: 'waiting', label: 'Awaiting', fullLabel: 'Awaiting approval' },
  { key: 'running', label: 'Running' },
  { key: 'failed', label: 'Failed' },
  { key: 'done', label: 'Succeeded' },
];

const RUNS_PAGE_SIZE = 200;
const RUNS_MAX_PAGE_LIMIT = 500;

const SSE_EVENT_TYPES = [
  'run.created',
  'run.started',
  'run.step',
  'run.updated',
  'run.compacted',
  'run.verifying',
  'verifier.completed',
  'run.waiting_approval',
  'run.approved',
  'run.rejected',
  'run.approval_expired',
  'run.completed',
  'run.succeeded',
  'run.failed',
  'run.skipped',
  'run.cancelled',
  'pr.feedback_received',
  'pr.state_changed',
] as const;

async function fetchRunPages(
  targetCount: number,
  since: string | undefined,
  signal?: AbortSignal,
): Promise<{ items: Run[]; hasMore: boolean }> {
  const desired = Math.max(RUNS_PAGE_SIZE, targetCount);
  const pageSpecs: { offset: number; limit: number }[] = [];
  for (let offset = 0; offset < desired; offset += RUNS_MAX_PAGE_LIMIT) {
    pageSpecs.push({ offset, limit: Math.min(desired - offset, RUNS_MAX_PAGE_LIMIT) });
  }

  const results: Run[][] = new Array(pageSpecs.length);
  const concurrency = 3;
  let nextIdx = 0;
  let shortPageIdx = pageSpecs.length;

  async function worker() {
    while (true) {
      const idx = nextIdx++;
      if (idx >= pageSpecs.length || idx >= shortPageIdx) return;
      const spec = pageSpecs[idx];
      const res = await api.runs({ limit: spec.limit, offset: spec.offset, since }, signal);
      const page = res.items ?? [];
      results[idx] = page;
      if (page.length < spec.limit && idx < shortPageIdx) {
        shortPageIdx = idx;
      }
    }
  }

  await Promise.all(Array.from({ length: Math.min(concurrency, pageSpecs.length) }, () => worker()));

  const items: Run[] = [];
  const seen = new Set<string>();
  let hasMore = true;
  for (let i = 0; i < pageSpecs.length; i++) {
    const page = results[i] ?? [];
    for (const run of page) {
      if (!seen.has(run.id)) {
        seen.add(run.id);
        items.push(run);
      }
    }
    if (page.length < pageSpecs[i].limit) {
      hasMore = false;
      break;
    }
  }

  return { items, hasMore };
}

type SortField = 'started' | 'cost';
type SortDir = 'desc' | 'asc';

function matchPhase(r: Run, f: PhaseFilter): boolean {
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

function isTyping(e: KeyboardEvent): boolean {
  const t = e.target as HTMLElement | null;
  if (!t) return false;
  return t.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(t.tagName);
}

function isApplePlatform(): boolean {
  if (typeof navigator === 'undefined') return false;
  const plat = (navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData?.platform || navigator.platform || '';
  return /Mac|iPhone|iPad|iPod/i.test(plat);
}

function applyTheme(mode: 'light' | 'dark') {
  document.documentElement.dataset.theme = mode;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', mode === 'dark' ? '#0E1116' : '#F7F9FC');
  try {
    localStorage.setItem('proba-theme', mode);
  } catch {
    // Storage is optional.
  }
  try {
    const u = new URL(location.href);
    if (u.searchParams.has('mode')) {
      u.searchParams.set('mode', mode);
      history.replaceState(null, '', u);
    }
  } catch {
    // Location URL update is optional.
  }
}

function currentTheme(): 'light' | 'dark' {
  return document.documentElement.dataset.theme === 'dark' ? 'dark' : 'light';
}

export function App({ boot }: { boot: Boot }) {
  const [route, setRoute] = useState<RouteState>(() => {
    const r = boot.route;
    // On desktop/tablet keep initial selected run synced with boot detail if none specified.
    if (r.view === 'runs' && !r.run && boot.detail?.run.id) {
      return { ...r, run: boot.detail.run.id };
    }
    return r;
  });

  const [runs, setRuns] = useState<Run[]>(boot.runs);
  const [hasMoreRuns, setHasMoreRuns] = useState<boolean>(boot.runs.length >= RUNS_PAGE_SIZE);
  const [loadingMore, setLoadingMore] = useState<boolean>(false);
  const [overview, setOverview] = useState<Overview | null>(boot.overview);
  const [pause, setPause] = useState<Pause | null>(boot.pause);
  const [health, setHealth] = useState<Health | null>(boot.health);
  const [whoami, setWhoami] = useState<WhoAmI | null>(boot.whoami);

  const [detail, setDetail] = useState<RunDetail | null>(boot.detail);
  const [detailError, setDetailError] = useState<DetailError | null>(boot.detailError);
  const [diff, setDiff] = useState<string | null>(boot.diff);
  const [diffError, setDiffError] = useState<string | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [loadingDiff, setLoadingDiff] = useState(false);

  const [liveState, setLiveState] = useState<'connecting' | 'live' | 'reconnecting'>('connecting');
  const [error, setError] = useState(boot.error);
  const [lastUpdatedAt, setLastUpdatedAt] = useState<string | null>(boot.lastUpdatedAt);
  const [now, setNow] = useState<number>(() => Date.now());
  const [theme, setThemeState] = useState<'light' | 'dark'>(currentTheme);

  const [paletteOpen, setPaletteOpen] = useState(false);
  const [pauseOpen, setPauseOpen] = useState(false);
  const [pauseBusy, setPauseBusy] = useState(false);
  const [quarantineTarget, setQuarantineTarget] = useState<QuarantineDialogTarget | null>(null);
  const [quarantineBusy, setQuarantineBusy] = useState(false);
  const [confirmAction, setConfirmAction] = useState<ConfirmActionRequest | null>(null);
  const [confirmBusy, setConfirmBusy] = useState(false);
  const [expandedRun, setExpandedRun] = useState<string | null>(null);
  const [shortcutsOpen, setShortcutsOpen] = useState(false);
  const [mobileNavOpen, setMobileNavOpen] = useState(false);

  const [busy, setBusy] = useState(false);
  const [arm, setArm] = useState<ArmState | null>(null);
  const [rejectOpen, setRejectOpen] = useState(false);
  const [toast, setToast] = useState<ToastItem | null>(null);
  const [flashedRunId, setFlashedRunId] = useState<string | null>(null);

  const [sortField, setSortField] = useState<SortField>('started');
  const [sortDir, setSortDir] = useState<SortDir>('desc');

  const [selectedResource, setSelectedResource] = useState<SelectedResource | null>(null);
  const [resourceRev, setResourceRev] = useState(0);
  const [inspMode, setInspMode] = useState<InspectorMode>(() => {
    try {
      const saved = localStorage.getItem('proba-insp-mode');
      if (saved === 'float' || saved === 'focus') return saved;
    } catch {
      // Ignore storage errors.
    }
    return 'focus';
  });
  const [floatingRunId, setFloatingRunId] = useState<string | null>(null);
  const changeInspMode = useCallback((next: InspectorMode) => {
    setInspMode(next);
    if (next === 'focus' || next === 'float') {
      try {
        localStorage.setItem('proba-insp-mode', next);
      } catch {
        // Ignore storage errors.
      }
    }
    if (next === 'float' || next === 'mini') {
      setFloatingRunId((prev) => route.run ?? prev);
    } else {
      setFloatingRunId(null);
    }
  }, [route.run]);
  const [isNarrow, setIsNarrow] = useState<boolean>(() =>
    typeof window !== 'undefined' ? window.innerWidth < 1024 : false,
  );

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
    const mq = window.matchMedia('(width < 1024px)');
    const onChange = () => setIsNarrow(mq.matches);
    onChange();
    mq.addEventListener('change', onChange);
    return () => mq.removeEventListener('change', onChange);
  }, []);

  const rowRefs = useRef(new Map<string, HTMLElement>());
  const searchRef = useRef<HTMLInputElement>(null);
  const detailAbortRef = useRef<AbortController | null>(null);
  const refreshAbortRef = useRef<AbortController | null>(null);
  const loadMoreAbortRef = useRef<AbortController | null>(null);
  const refreshSeqRef = useRef(0);
  const loadedTargetRef = useRef<number>(Math.max(RUNS_PAGE_SIZE, boot.runs.length));
  const toastTimerRef = useRef<number>(0);
  const armTimerRef = useRef<number>(0);
  const flashTimerRef = useRef<number>(0);
  const followUpTimersRef = useRef<number[]>([]);
  const runsStaleRef = useRef(false);
  const toastSeq = useRef(0);

  const runsRef = useRef(runs);
  runsRef.current = runs;
  const healthRef = useRef(health);
  healthRef.current = health;
  const whoamiRef = useRef(whoami);
  whoamiRef.current = whoami;
  const detailRef = useRef(detail);
  detailRef.current = detail;
  const detailErrorRef = useRef(detailError);
  detailErrorRef.current = detailError;
  const loadingDetailRef = useRef(loadingDetail);
  loadingDetailRef.current = loadingDetail;
  const liveStateRef = useRef(liveState);
  liveStateRef.current = liveState;
  const routeViewRef = useRef(route.view);
  routeViewRef.current = route.view;
  const routeRunRef = useRef(route.run);
  routeRunRef.current = route.run;
  const isNarrowRef = useRef(isNarrow);
  isNarrowRef.current = isNarrow;

  const clearFollowUpTimers = useCallback(() => {
    for (const id of followUpTimersRef.current) window.clearTimeout(id);
    followUpTimersRef.current = [];
  }, []);

  useEffect(() => {
    return () => {
      detailAbortRef.current?.abort();
      refreshAbortRef.current?.abort();
      loadMoreAbortRef.current?.abort();
      clearFollowUpTimers();
    };
  }, [clearFollowUpTimers]);

  const readOnly = whoami?.uiReadOnly ?? false;
  const shortcutK = useMemo(() => (isApplePlatform() ? '⌘K' : 'Ctrl K'), []);

  const navGroups = useMemo<NavGroup[]>(() => buildNavGroups(whoami?.fleetRole), [whoami?.fleetRole]);

  const showToast = useCallback((tone: 'ok' | 'fail' | 'info', title: string, detailText?: string, onRetry?: () => void) => {
    window.clearTimeout(toastTimerRef.current);
    const id = ++toastSeq.current;
    setToast({ id, tone, title, detail: detailText, onRetry });
    if (tone !== 'fail') {
      toastTimerRef.current = window.setTimeout(() => {
        setToast((cur) => (cur?.id === id ? null : cur));
      }, 4500);
    }
  }, []);

  const updateRoute = useCallback((patch: Partial<RouteState>, mode: 'push' | 'replace' = 'replace') => {
    setRoute((prev) => {
      const next: RouteState = { ...prev, ...patch };
      commitRoute(next, mode);
      return next;
    });
  }, []);

  // Re-render relative timestamps every 30s (P1-9).
  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => window.clearInterval(id);
  }, []);

  // Live elapsed tick every 1s when viewing a Running run.
  const selectedRunObj = useMemo(
    () => runs.find((r) => r.id === route.run || r.name === route.run) ?? null,
    [runs, route.run],
  );

  // Update document.title dynamically per view and active selection.
  useEffect(() => {
    const viewTitle = VIEW_TITLES[route.view] ?? 'Runs';
    let prefix = '';
    if (route.view === 'runs' && selectedRunObj?.name) {
      prefix = selectedRunObj.name;
    } else if (route.view !== 'runs' && selectedResource) {
      if (selectedResource.kind === 'catalog') prefix = selectedResource.item.name;
      else if (selectedResource.kind === 'fleet') prefix = selectedResource.item.displayName || selectedResource.item.clusterId;
      else if (selectedResource.kind === 'memory') prefix = selectedResource.item.id;
      else if (selectedResource.kind === 'audit') prefix = selectedResource.item.eventType;
      else if (selectedResource.kind === 'upgrade-observation') prefix = selectedResource.item.packageName;
      else if (selectedResource.kind === 'upgrade-quarantine') prefix = `${selectedResource.item.packageName} ${selectedResource.item.version}`;
      else prefix = selectedResource.item.name;
    }
    document.title = prefix ? `${prefix} - ${viewTitle} - Proba` : `${viewTitle} - Proba`;
  }, [route.view, selectedRunObj?.name, selectedResource]);

  useEffect(() => {
    if (route.view !== 'runs' || selectedRunObj?.phase !== 'Running') return;
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [route.view, selectedRunObj?.phase]);

  const loadDiffForDetail = useCallback(async (d: RunDetail, signal?: AbortSignal) => {
    setLoadingDiff(true);
    setDiffError(null);
    try {
      const text = await loadDiff(d, signal);
      if (signal?.aborted) return;
      setDiff(text);
    } catch (e) {
      if (signal?.aborted) return;
      setDiff(null);
      setDiffError(describeAPIError(e).message);
    } finally {
      if (!signal?.aborted) {
        setLoadingDiff(false);
      }
    }
  }, []);

  // Load detail with AbortController (P1-6).
  const loadDetail = useCallback(async (id: string) => {
    detailAbortRef.current?.abort();
    const ac = new AbortController();
    detailAbortRef.current = ac;
    if (detailRef.current && detailRef.current.run.id !== id && detailRef.current.run.name !== id) {
      setDiff(null);
    }
    setLoadingDetail(true);
    setLoadingDiff(false);
    setDetailError(null);
    setDiffError(null);
    try {
      const d = await api.run(id, ac.signal);
      if (ac.signal.aborted) return;
      setDetail(d);
      setDetailError(null);
      setDiff(null);
      setLoadingDetail(false);
      if (d.run.id && d.run.id !== id) {
        updateRoute({ run: d.run.id }, 'replace');
      }
      await loadDiffForDetail(d, ac.signal);
    } catch (e) {
      if (ac.signal.aborted) return;
      const info = describeAPIError(e);
      setDetail(null);
      setDiff(null);
      setDiffError(null);
      setDetailError({ ...info, runId: id });
    } finally {
      if (!ac.signal.aborted) {
        setLoadingDetail(false);
        setLoadingDiff(false);
      }
    }
  }, [updateRoute, loadDiffForDetail]);

  // Kick off initial run detail + diff load asynchronously after Stage 1 boot mounts.
  useEffect(() => {
    if (boot.route.view === 'runs' && boot.route.run && !boot.detail && !boot.detailError) {
      void loadDetail(boot.route.run);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // Listen to Back/Forward navigation (P1-8).
  useEffect(() => {
    const onNav = () => {
      const { route: next } = parseRoute(location.hash, location.search);
      setRoute(next);
      setArm(null);
      setRejectOpen(false);
      if (next.view === 'runs' && next.run) {
        void loadDetail(next.run);
      }
      if (next.view !== 'runs' && !next.row) {
        setSelectedResource(null);
      }
    };
    addEventListener('popstate', onNav);
    addEventListener('hashchange', onNav);
    return () => {
      removeEventListener('popstate', onNav);
      removeEventListener('hashchange', onNav);
    };
  }, [loadDetail]);

  const refreshRuns = useCallback(
    async (overrideWindow?: WindowKey, overrideTarget?: number, opts?: { headOnly?: boolean }) => {
      refreshAbortRef.current?.abort();
      loadMoreAbortRef.current?.abort();
      const ac = new AbortController();
      refreshAbortRef.current = ac;
      const seq = ++refreshSeqRef.current;

      const w = overrideWindow ?? route.window;
      const targetCount = overrideTarget ?? loadedTargetRef.current;
      const since = w === 'all' ? undefined : w;
      const headOnly = Boolean(opts?.headOnly) && runsRef.current.length > RUNS_PAGE_SIZE;
      try {
        const [r, o, p, h, who] = await Promise.all([
          headOnly
            ? api.runs({ limit: RUNS_PAGE_SIZE, offset: 0, since }, ac.signal).then((res) => ({
                items: mergeHeadRuns(res.items ?? [], runsRef.current),
                hasMore: (res.items?.length ?? 0) >= RUNS_PAGE_SIZE,
              }))
            : fetchRunPages(targetCount, since, ac.signal),
          api.overview(ac.signal),
          api.pause(ac.signal),
          healthRef.current ? Promise.resolve(healthRef.current) : api.health(ac.signal).catch(() => null),
          whoamiRef.current ? Promise.resolve(whoamiRef.current) : api.whoami(ac.signal).catch(() => null),
        ]);
        if (ac.signal.aborted || refreshSeqRef.current !== seq) return;
        const list = r.items;
        runsStaleRef.current = false;
        setRuns(list);
        if (!headOnly) setHasMoreRuns(r.hasMore);
        setLoadingMore(false);
        setOverview(o);
        setPause(p);
        if (h) setHealth(h);
        if (who) setWhoami(who);
        setError('');
        setLastUpdatedAt(new Date().toISOString());

        // Recover selected run detail after a boot timeout or initial empty load.
        if (routeViewRef.current === 'runs') {
          const activeRunId = routeRunRef.current;
          if (activeRunId) {
            if (
              !detailRef.current &&
              !loadingDetailRef.current &&
              (!detailErrorRef.current || detailErrorRef.current.retryable)
            ) {
              void loadDetail(activeRunId);
            }
          }
        }
      } catch (e) {
        if (ac.signal.aborted || refreshSeqRef.current !== seq) return;
        setError(describeAPIError(e).message);
      }
    },
    [route.window, loadDetail, updateRoute],
  );

  const loadMoreRuns = useCallback(async () => {
    if (loadingMore || !hasMoreRuns) return;
    loadMoreAbortRef.current?.abort();
    const ac = new AbortController();
    loadMoreAbortRef.current = ac;
    setLoadingMore(true);
    const offset = runsRef.current.length;
    const since = route.window === 'all' ? undefined : route.window;
    try {
      const res = await api.runs({ limit: RUNS_PAGE_SIZE, offset, since }, ac.signal);
      if (ac.signal.aborted) return;
      const page = res.items ?? [];
      setRuns((prev) => {
        const seen = new Set(prev.map((item) => item.id));
        const appended = page.filter((item) => !seen.has(item.id));
        return appended.length > 0 ? [...prev, ...appended] : prev;
      });
      loadedTargetRef.current = Math.max(loadedTargetRef.current, offset + RUNS_PAGE_SIZE);
      setHasMoreRuns(page.length >= RUNS_PAGE_SIZE);
    } catch (e) {
      if (ac.signal.aborted) return;
      showToast('fail', 'Could not load more runs', describeAPIError(e).message);
    } finally {
      if (!ac.signal.aborted) setLoadingMore(false);
    }
  }, [loadingMore, hasMoreRuns, route.window, showToast]);

  // Refetch runs whenever window changes (P1-7).
  const firstWindowMount = useRef(true);
  useEffect(() => {
    if (firstWindowMount.current) {
      firstWindowMount.current = false;
      return;
    }
    loadedTargetRef.current = RUNS_PAGE_SIZE;
    void refreshRuns(route.window, RUNS_PAGE_SIZE);
  }, [route.window, refreshRuns]);

  // Retry boot with backoff if initial load failed and there is no data (P1-10).
  useEffect(() => {
    if (!error || runs.length > 0) return;
    let cancelled = false;
    let attempt = 0;
    let timer = 0;
    const schedule = () => {
      if (cancelled) return;
      const delay = Math.min(3000 * 2 ** attempt, 15_000);
      attempt++;
      timer = window.setTimeout(async () => {
        await refreshRuns();
        if (!cancelled) schedule();
      }, delay);
    };
    schedule();
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [error, runs.length, refreshRuns]);

  // Poll every 15s while SSE is down (P1-10).
  useEffect(() => {
    if (liveState === 'live') return;
    const id = window.setInterval(() => {
      void refreshRuns();
    }, 15_000);
    return () => window.clearInterval(id);
  }, [liveState, refreshRuns]);

  // SSE stream with named event listeners and row flash on update (P1-10, P2-11).
  const refreshRunsRef = useRef(refreshRuns);
  refreshRunsRef.current = refreshRuns;
  useEffect(() => {
    if (typeof EventSource === 'undefined') return;
    let es: EventSource | null = null;
    let timer = 0;
    let pendingDetailRunId: string | null = null;

    const onEvent = (evt: Event) => {
      const m = evt as MessageEvent<string>;
      let runId = '';
      try {
        runId = (JSON.parse(m.data) as { runId?: string }).runId ?? '';
      } catch {
        return;
      }
      if (runId) {
        setFlashedRunId(runId);
        window.clearTimeout(flashTimerRef.current);
        flashTimerRef.current = window.setTimeout(() => setFlashedRunId(null), 1200);
        if (runId === routeRunRef.current) {
          pendingDetailRunId = runId;
        }
      }
      window.clearTimeout(timer);
      timer = window.setTimeout(() => {
        const detailId = pendingDetailRunId;
        pendingDetailRunId = null;
        if (detailId && detailId === routeRunRef.current) {
          clearFollowUpTimers();
        }
        if (routeViewRef.current === 'runs') {
          void refreshRunsRef.current(undefined, undefined, { headOnly: true });
          if (detailId && detailId === routeRunRef.current) {
            void loadDetail(detailId);
          }
        } else {
          runsStaleRef.current = true;
          void Promise.all([api.overview().catch(() => null), api.pause().catch(() => null)]).then(([o, p]) => {
            if (o) setOverview(o);
            if (p) setPause(p);
          });
        }
      }, 350);
    };

    const start = () => {
      es = new EventSource('/api/v1/events');
      es.onopen = () => setLiveState('live');
      es.onerror = () => setLiveState('reconnecting');
      es.onmessage = onEvent;
      for (const evType of SSE_EVENT_TYPES) {
        es.addEventListener(evType, onEvent);
      }
    };
    if (document.readyState === 'complete') start();
    else addEventListener('load', start, { once: true });
    return () => {
      if (es) {
        es.onmessage = null;
        for (const evType of SSE_EVENT_TYPES) {
          es.removeEventListener(evType, onEvent);
        }
        es.close();
      }
      window.clearTimeout(timer);
      window.clearTimeout(flashTimerRef.current);
      removeEventListener('load', start);
    };
  }, [loadDetail]);

  const selectRun = useCallback(
    (id: string, mode: 'push' | 'replace' = 'push') => {
      setArm(null);
      setRejectOpen(false);
      updateRoute({ view: 'runs', run: id }, mode);
      rowRefs.current.get(id)?.scrollIntoView({ block: 'nearest' });
      if (inspMode === 'mini') {
        setInspMode('float');
      }
      if (inspMode === 'float' || inspMode === 'mini') {
        setFloatingRunId(id);
      }
      void loadDetail(id);
    },
    [updateRoute, loadDetail, inspMode],
  );

  const navigateView = useCallback(
    (v: ViewKey, extra?: Partial<RouteState>) => {
      setArm(null);
      setRejectOpen(false);
      if (v !== 'runs') setSelectedResource(null);
      const nextRun = v === 'runs' ? (extra?.run ?? route.run ?? null) : null;
      updateRoute(
        {
          view: v,
          row: null,
          q: '',
          cat: 'all',
          eco: 'all',
          tier: 'all',
          auto: '',
          utab: 'queue',
          soak: 'all',
          since: '7d',
          event: '',
          ...extra,
          run: nextRun,
        },
        'push',
      );
      if (v === 'runs') {
        if (runsStaleRef.current) void refreshRunsRef.current();
        if (nextRun) void loadDetail(nextRun);
      }
    },
    [route.run, runs, updateRoute, loadDetail],
  );

  // Filtered and sorted runs for Runs pane (P1-7).
  const policyOptions = useMemo(() => {
    const s = new Set<string>();
    for (const r of runs) s.add(r.policyName);
    if (route.policy) s.add(route.policy);
    return [...s].sort();
  }, [runs, route.policy]);

  const baseFilteredRuns = useMemo(() => {
    const needle = route.q.trim().toLowerCase();
    return runs.filter((r) => {
      if (route.policy && r.policyName !== route.policy) return false;
      if (!needle) return true;
      return `${r.name} ${r.policyName} ${r.namespace} ${r.targetPath ?? ''} ${r.rootCause ?? ''}`
        .toLowerCase()
        .includes(needle);
    });
  }, [runs, route.policy, route.q]);

  const phaseCounts = useMemo(() => {
    const c: Record<PhaseFilter, number> = { all: baseFilteredRuns.length, waiting: 0, running: 0, failed: 0, done: 0 };
    for (const r of baseFilteredRuns) {
      if (matchPhase(r, 'waiting')) c.waiting++;
      if (matchPhase(r, 'running')) c.running++;
      if (matchPhase(r, 'failed')) c.failed++;
      if (matchPhase(r, 'done')) c.done++;
    }
    return c;
  }, [baseFilteredRuns]);

  const visibleRuns = useMemo(() => {
    const list = baseFilteredRuns.filter((r) => matchPhase(r, route.phase));
    const mult = sortDir === 'asc' ? 1 : -1;
    return [...list].sort((a, b) => {
      if (sortField === 'cost') return ((a.costUsd ?? 0) - (b.costUsd ?? 0)) * mult;
      return (Date.parse(a.startedAt) - Date.parse(b.startedAt)) * mult;
    });
  }, [baseFilteredRuns, route.phase, sortField, sortDir]);

  const waitingRuns = useMemo(() => runs.filter((r) => r.phase === 'WaitingApproval'), [runs]);
  const waitingCount = waitingRuns.length;
  const oldestWaitingAge = useMemo(() => {
    if (waitingRuns.length === 0) return '';
    let oldest = Infinity;
    for (const r of waitingRuns) {
      const t = Date.parse(r.startedAt);
      if (!Number.isNaN(t) && t < oldest) oldest = t;
    }
    if (!Number.isFinite(oldest)) return '';
    const mins = Math.max(1, Math.round((now - oldest) / 60_000));
    return mins < 60 ? `${mins}m` : `${Math.round(mins / 60)}h`;
  }, [waitingRuns, now]);

  // Decision guard (P1-1).
  const decisionCtx = useMemo(
    () => ({
      view: route.view,
      selectedId: route.run,
      detailRunId: detail?.run.id ?? null,
      detailPhase: detail?.run.phase ?? null,
      approvalState: detail?.approval?.state ?? null,
      loadingDetail,
      readOnly,
      busy,
    }),
    [route.view, route.run, detail?.run.id, detail?.run.phase, detail?.approval?.state, loadingDetail, readOnly, busy],
  );
  const canDecide = canDecideRun(decisionCtx);
  const armedApprove = isArmedFor(arm, route.run);

  const commitDecision = useCallback(
    async (approve: boolean, comment?: string) => {
      if (!canDecideRun(decisionCtx) || !detail?.run) return;
      const targetRun = detail.run;
      setBusy(true);
      setArm(null);
      setRejectOpen(false);
      try {
        const res = approve ? await api.approve(targetRun.id) : await api.reject(targetRun.id, comment);
        const decidedState = res.pendingQuorum ? 'Pending' : res.state || (approve ? 'Approved' : 'Rejected');
        const decidedValue = res.decision || (approve ? 'approved' : 'rejected');
        setDetail((prev) =>
          prev && prev.run.id === targetRun.id
            ? {
                ...prev,
                approval: {
                  required: prev.approval?.required ?? true,
                  expiresAt: prev.approval?.expiresAt ?? '',
                  requiredApprovals: prev.approval?.requiredApprovals,
                  state: decidedState,
                  decision: decidedValue,
                  decidedBy: res.decidedBy ?? prev.approval?.decidedBy,
                },
              }
            : prev,
        );
        if (res.pendingQuorum) {
          showToast(
            'info',
            `Approval recorded for ${targetRun.name}`,
            'Waiting for remaining approvers before the run resumes',
          );
          await Promise.all([refreshRuns(), loadDetail(targetRun.id)]);
        } else {
          showToast(
            'ok',
            `${approve ? 'Approved' : 'Rejected'} ${targetRun.name}`,
            approve ? 'Resuming run to open pull request' : comment ? `Reason: ${comment}` : 'Decision recorded',
          );
          const nextWaiting = runs.find((r) => r.id !== targetRun.id && r.phase === 'WaitingApproval');
          if (nextWaiting) {
            selectRun(nextWaiting.id, 'push');
            await refreshRuns();
          } else {
            await Promise.all([refreshRuns(), loadDetail(targetRun.id)]);
            if (approve && liveStateRef.current !== 'live') {
              clearFollowUpTimers();
              // Follow-up refreshes so the opened PR link and Succeeded phase appear promptly when SSE is down.
              for (const delay of [1500, 4500]) {
                const tid = window.setTimeout(() => {
                  void refreshRunsRef.current(undefined, undefined, { headOnly: true });
                  if (routeRunRef.current === targetRun.id) void loadDetail(targetRun.id);
                }, delay);
                followUpTimersRef.current.push(tid);
              }
            }
          }
        }
      } catch (e) {
        const info = describeAPIError(e);
        if (e instanceof APIError && (e.status === 404 || e.status === 409)) {
          await Promise.all([refreshRuns(), loadDetail(targetRun.id)]);
          if (e.status === 409 && /already been recorded/i.test(info.message)) {
            showToast('info', `${targetRun.name} already decided`, 'Refreshed latest run state');
            return;
          }
        } else {
          await refreshRuns();
        }
        showToast(
          'fail',
          `Could not ${approve ? 'approve' : 'reject'} ${targetRun.name}`,
          info.message,
          info.retryable ? () => void commitDecision(approve, comment) : undefined,
        );
      } finally {
        setBusy(false);
      }
    },
    [decisionCtx, detail, runs, refreshRuns, selectRun, loadDetail, showToast],
  );

  const handleApproveStep = useCallback(() => {
    const res = nextApproveAction(decisionCtx, arm);
    if (res.action === 'noop') return;
    if (res.action === 'arm') {
      setArm(res.nextArm);
      window.clearTimeout(armTimerRef.current);
      armTimerRef.current = window.setTimeout(() => setArm(null), ARM_DURATION_MS);
    } else if (res.action === 'commit') {
      void commitDecision(true);
    }
  }, [decisionCtx, arm, commitDecision]);

  const handleCancelRun = useCallback(
    async (runId: string) => {
      if (readOnly || busy) return;
      setBusy(true);
      setRuns((prev) => prev.map((r) => (r.id === runId ? { ...r, phase: 'Cancelled' } : r)));
      try {
        await api.cancel(runId);
        showToast('ok', `Cancelled ${runId}`, 'Execution halted');
        await Promise.all([refreshRuns(), loadDetail(runId)]);
      } catch (e) {
        const info = describeAPIError(e);
        await Promise.all([refreshRuns(), loadDetail(runId)]);
        showToast(
          'fail',
          `Could not cancel ${runId}`,
          info.message,
          info.retryable ? () => void handleCancelRun(runId) : undefined,
        );
      } finally {
        setBusy(false);
      }
    },
    [readOnly, busy, refreshRuns, loadDetail, showToast],
  );

  const handleRetryRun = useCallback(
    async (runId: string) => {
      if (readOnly || busy) return;
      setBusy(true);
      try {
        const res = await api.retry(runId);
        showToast('ok', 'Retry queued', res.runId ? `Started run ${res.runId}` : 'New run queued');
        await refreshRuns();
        if (res.runId) {
          updateRoute({ run: res.runId }, 'push');
          void loadDetail(res.runId);
        }
      } catch (e) {
        const info = describeAPIError(e);
        showToast(
          'fail',
          `Could not retry ${runId}`,
          info.message,
          info.retryable ? () => void handleRetryRun(runId) : undefined,
        );
      } finally {
        setBusy(false);
      }
    },
    [readOnly, busy, refreshRuns, updateRoute, loadDetail, showToast],
  );

  const handlePauseConfirm = useCallback(
    async (paused: boolean, reason: string) => {
      setPauseBusy(true);
      try {
        const next = await api.setPause(paused, reason);
        setPause(next);
        setPauseOpen(false);
        showToast('ok', paused ? 'Autonomy paused' : 'Autonomy resumed', reason || undefined);
      } catch (e) {
        showToast('fail', paused ? 'Could not pause autonomy' : 'Could not resume autonomy', describeAPIError(e).message);
      } finally {
        setPauseBusy(false);
      }
    },
    [showToast],
  );

  const handleTriggerAutomation = useCallback(
    async (ns: string, name: string) => {
      try {
        const res = await api.triggerAutomation(ns, name);
        showToast('ok', `Started ${name}`, res.runId ? `Run ${res.runId} queued` : 'Run queued');
        await refreshRuns();
        if (res.runId) {
          navigateView('runs', { run: res.runId });
        }
      } catch (e) {
        showToast('fail', `Could not start ${name}`, describeAPIError(e).message);
      }
    },
    [refreshRuns, navigateView, showToast],
  );

  const handleResetCircuit = useCallback(
    async (ns: string, name: string) => {
      try {
        const res = await api.resetCircuit(name, ns);
        invalidateCache('automations');
        setResourceRev((r) => r + 1);
        showToast(
          'ok',
          `Reset circuit for ${name}`,
          res.wasOpen ? 'Circuit breaker closed' : 'Circuit breaker was already closed',
        );
      } catch (e) {
        showToast('fail', `Could not reset circuit for ${name}`, describeAPIError(e).message);
      }
    },
    [showToast],
  );

  const handlePromoteMemory = useCallback(
    async (id: string) => {
      try {
        await api.promoteMemory(id);
        invalidateCache('memory');
        setResourceRev((r) => r + 1);
        showToast('ok', 'Promoted memory entry to gold');
      } catch (e) {
        showToast('fail', 'Could not promote memory entry', describeAPIError(e).message);
      }
    },
    [showToast],
  );

  const handleDeleteMemory = useCallback(
    async (id: string) => {
      try {
        await api.deleteMemory(id);
        invalidateCache('memory');
        setSelectedResource(null);
        updateRoute({ row: null }, 'replace');
        setResourceRev((r) => r + 1);
        showToast('ok', 'Deleted memory entry');
      } catch (e) {
        showToast('fail', 'Could not delete memory entry', describeAPIError(e).message);
      }
    },
    [updateRoute, showToast],
  );

  const handleBulkDeleteMemory = useCallback(
    async (ids: string[]) => {
      if (readOnly || ids.length === 0) return;
      let succeeded = 0;
      let failed = 0;
      let lastError = '';
      for (let i = 0; i < ids.length; i += 4) {
        const batch = ids.slice(i, i + 4);
        const results = await Promise.allSettled(batch.map((id) => api.deleteMemory(id)));
        for (const r of results) {
          if (r.status === 'fulfilled') succeeded++;
          else {
            failed++;
            lastError = describeAPIError(r.reason).message;
          }
        }
      }
      invalidateCache('memory');
      if (selectedResource?.kind === 'memory' && ids.includes(selectedResource.item.id)) {
        setSelectedResource(null);
        updateRoute({ row: null }, 'replace');
      }
      setResourceRev((r) => r + 1);
      if (failed === 0) {
        showToast('ok', `Deleted ${succeeded} memory ${succeeded === 1 ? 'entry' : 'entries'}`);
      } else {
        showToast(
          'fail',
          `Deleted ${succeeded} of ${ids.length} memory entries`,
          `${failed} failed: ${lastError}`,
        );
      }
    },
    [readOnly, selectedResource, updateRoute, showToast],
  );

  const handleTriggerUpgrade = useCallback(
    async (obs: UpgradeObservation) => {
      try {
        const res = await api.triggerUpgrade({
          namespace: obs.tenantNamespace,
          automation: obs.automationName || undefined,
          repo: obs.repo,
          packageName: obs.packageName,
          targetVersion: obs.version,
        });
        invalidateCache('upgrades');
        setResourceRev((r) => r + 1);
        await refreshRuns();
        showToast(
          'ok',
          `Triggered ${obs.packageName} ${obs.version}`,
          res.runName ? `Run ${res.runName} started` : 'Immediate upgrade run queued',
        );
      } catch (e) {
        showToast('fail', `Could not trigger ${obs.packageName}`, describeAPIError(e).message);
      }
    },
    [refreshRuns, showToast],
  );

  const handleQuarantineUpgrade = useCallback(
    async (req: UpgradeQuarantineRequest) => {
      setQuarantineBusy(true);
      try {
        await api.quarantineUpgrade(req);
        setQuarantineTarget(null);
        invalidateCache('upgrades');
        setResourceRev((r) => r + 1);
        showToast('ok', `Quarantined ${req.packageName} ${req.version}`, req.reason || 'Version blocked from auto-upgrade');
      } catch (e) {
        showToast('fail', `Could not quarantine ${req.packageName}`, describeAPIError(e).message);
      } finally {
        setQuarantineBusy(false);
      }
    },
    [showToast],
  );

  const handleBulkQuarantineUpgrades = useCallback(
    async (observations: UpgradeObservation[], reason: string) => {
      if (readOnly || observations.length === 0) return;
      let succeeded = 0;
      let failed = 0;
      let lastError = '';
      for (let i = 0; i < observations.length; i += 4) {
        const batch = observations.slice(i, i + 4);
        const results = await Promise.allSettled(
          batch.map((obs) =>
            api.quarantineUpgrade({
              namespace: obs.tenantNamespace,
              repo: obs.repo,
              packageName: obs.packageName,
              version: obs.version,
              reason: reason || 'Bulk quarantined from Proba',
            }),
          ),
        );
        for (const r of results) {
          if (r.status === 'fulfilled') succeeded++;
          else {
            failed++;
            lastError = describeAPIError(r.reason).message;
          }
        }
      }
      invalidateCache('upgrades');
      setResourceRev((r) => r + 1);
      if (failed === 0) {
        showToast('ok', `Quarantined ${succeeded} ${succeeded === 1 ? 'upgrade' : 'upgrades'}`, reason || 'Blocked from auto-upgrade');
      } else {
        showToast('fail', `Quarantined ${succeeded} of ${observations.length} upgrades`, `${failed} failed: ${lastError}`);
      }
    },
    [readOnly, showToast],
  );

  const handleUnquarantineUpgrade = useCallback(
    async (q: VersionQuarantine) => {
      try {
        await api.unquarantineUpgrade(q.id);
        invalidateCache('upgrades');
        if (selectedResource?.kind === 'upgrade-quarantine' && selectedResource.item.id === q.id) {
          setSelectedResource(null);
          updateRoute({ row: null }, 'replace');
        }
        setResourceRev((r) => r + 1);
        showToast('ok', `Unquarantined ${q.packageName} ${q.version}`, 'Version eligible for upgrade again');
      } catch (e) {
        showToast('fail', `Could not unquarantine ${q.packageName}`, describeAPIError(e).message);
      }
    },
    [selectedResource, updateRoute, showToast],
  );

  const requestResetCircuit = useCallback(
    (ns: string, name: string) => {
      if (readOnly) return;
      setConfirmAction({
        title: 'Reset circuit breaker',
        summary: 'Automated runs for this Automation will resume immediately once the circuit breaker is cleared.',
        confirmLabel: 'Reset circuit',
        busyLabel: 'Resetting circuit',
        tone: 'danger',
        details: [
          { label: 'Automation', value: name, mono: true },
          { label: 'Namespace', value: ns, mono: true },
        ],
        onConfirm: () => handleResetCircuit(ns, name),
      });
    },
    [readOnly, handleResetCircuit],
  );

  const requestTriggerUpgrade = useCallback(
    (obs: UpgradeObservation) => {
      if (readOnly) return;
      const versionRange = obs.currentVersion ? `${obs.currentVersion} -> ${obs.version}` : obs.version;
      setConfirmAction({
        title: 'Confirm immediate upgrade trigger',
        summary: 'Queue an immediate upgrade run for this package, bypassing any remaining soak window.',
        confirmLabel: 'Confirm trigger',
        busyLabel: 'Triggering',
        tone: 'primary',
        details: [
          { label: 'Package', value: obs.packageName, mono: true },
          { label: 'Version', value: versionRange, mono: true },
          { label: 'Repository', value: obs.repo, mono: true },
          ...(obs.tenantNamespace ? [{ label: 'Namespace', value: obs.tenantNamespace, mono: true }] : []),
        ],
        onConfirm: () => handleTriggerUpgrade(obs),
      });
    },
    [readOnly, handleTriggerUpgrade],
  );

  const requestUnquarantineUpgrade = useCallback(
    (q: VersionQuarantine) => {
      if (readOnly) return;
      setConfirmAction({
        title: 'Remove version quarantine',
        summary: 'This version will become eligible for automated upgrades again.',
        confirmLabel: 'Confirm unquarantine',
        busyLabel: 'Removing quarantine',
        tone: 'danger',
        details: [
          { label: 'Package', value: q.packageName, mono: true },
          { label: 'Version', value: q.version, mono: true },
          { label: 'Repository', value: q.repo, mono: true },
        ],
        onConfirm: () => handleUnquarantineUpgrade(q),
      });
    },
    [readOnly, handleUnquarantineUpgrade],
  );

  const executeConfirmAction = useCallback(async () => {
    if (!confirmAction || confirmBusy) return;
    setConfirmBusy(true);
    try {
      await confirmAction.onConfirm();
      setConfirmAction(null);
    } finally {
      setConfirmBusy(false);
    }
  }, [confirmAction, confirmBusy]);

  const toggleTheme = useCallback(() => {
    const next = theme === 'dark' ? 'light' : 'dark';
    applyTheme(next);
    setThemeState(next);
  }, [theme]);

  const moveRun = useCallback(
    (delta: number) => {
      if (visibleRuns.length === 0) return;
      const i = visibleRuns.findIndex((r) => r.id === route.run);
      const next = i < 0 ? 0 : Math.min(Math.max(i + delta, 0), visibleRuns.length - 1);
      if (visibleRuns[next].id !== route.run) selectRun(visibleRuns[next].id, 'push');
    },
    [visibleRuns, route.run, selectRun],
  );

  const matchedDetailForRoute = useMemo(() => {
    if (!detail) return null;
    if (!route.run || route.view !== 'runs') return null;
    return detail.run.id === route.run || detail.run.name === route.run ? detail : null;
  }, [detail, route.run, route.view]);
  const matchedDiffForRoute = matchedDetailForRoute ? diff : null;
  const diffOpen = route.view === 'runs' && expandedRun !== null && expandedRun === route.run;
  useEffect(() => {
    if (!diffOpen) setExpandedRun(null);
  }, [diffOpen]);

  // Global keyboard shortcuts (P0-7, P1-1, P1-7, P2-5).
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (pauseOpen || quarantineTarget || confirmAction || diffOpen || shortcutsOpen || mobileNavOpen) return;
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setPaletteOpen((o) => !o);
        return;
      }
      if (paletteOpen) return;

      if (e.key === 'Escape') {
        if (arm) {
          setArm(null);
          return;
        }
        if (rejectOpen) {
          setRejectOpen(false);
          return;
        }
        if (route.view !== 'runs' && selectedResource) {
          setSelectedResource(null);
          updateRoute({ row: null }, 'push');
          return;
        }
        if (route.view === 'runs' && route.run && (window.innerWidth < 1024 || inspMode === 'focus')) {
          setFloatingRunId(null);
          updateRoute({ run: null }, 'push');
          return;
        }
      }

      if (isTyping(e) || e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented) return;

      if (e.key === '?') {
        e.preventDefault();
        setShortcutsOpen(true);
      } else if (e.key === '/') {
        e.preventDefault();
        if (route.view === 'runs' && searchRef.current) {
          searchRef.current.focus();
        } else {
          const activeSearch = document.querySelector<HTMLInputElement>('#main-content input.filter-input');
          if (activeSearch) activeSearch.focus();
          else setPaletteOpen(true);
        }
      } else if (e.key === 'j' && route.view === 'runs') {
        e.preventDefault();
        moveRun(1);
      } else if (e.key === 'k' && route.view === 'runs') {
        e.preventDefault();
        moveRun(-1);
      } else if (route.view === 'runs' && (e.key === '1' || e.key === '2' || e.key === '3')) {
        e.preventDefault();
        const tabMap: Record<string, InspectorTab> = { '1': 'change', '2': 'evidence', '3': 'trace' };
        updateRoute({ tab: tabMap[e.key] }, 'replace');
      } else if (route.view === 'runs' && e.key.toLowerCase() === 'x' && matchedDiffForRoute) {
        e.preventDefault();
        setExpandedRun(route.run);
      } else if (e.key.toLowerCase() === 'a') {
        if (canDecideRun(decisionCtx)) {
          e.preventDefault();
          handleApproveStep();
        }
      } else if (e.key === 'Enter' && isArmedFor(arm, route.run)) {
        e.preventDefault();
        void commitDecision(true);
      } else if (e.key.toLowerCase() === 'r') {
        if (canDecideRun(decisionCtx)) {
          e.preventDefault();
          setArm(null);
          setRejectOpen(true);
        }
      }
    };
    addEventListener('keydown', onKey);
    return () => removeEventListener('keydown', onKey);
  }, [
    paletteOpen,
    pauseOpen,
    quarantineTarget,
    confirmAction,
    diffOpen,
    shortcutsOpen,
    mobileNavOpen,
    arm,
    rejectOpen,
    route.view,
    route.run,
    selectedResource,
    matchedDiffForRoute,
    decisionCtx,
    moveRun,
    handleApproveStep,
    commitDecision,
    updateRoute,
  ]);

  // Grouped command palette commands (P1-16).
  const commands = useMemo<Command[]>(() => {
    const out: Command[] = [];
    // Actions
    if (canDecide && detail?.run) {
      out.push({
        id: 'act-approve',
        group: 'Actions',
        label: `Approve ${detail.run.name}`,
        hint: 'A',
        run: () => handleApproveStep(),
      });
      out.push({
        id: 'act-reject',
        group: 'Actions',
        label: `Reject ${detail.run.name}`,
        hint: 'R',
        run: () => {
          setArm(null);
          setRejectOpen(true);
        },
      });
    }
    if (!readOnly) {
      out.push({
        id: 'act-pause',
        group: 'Actions',
        label: pause?.paused ? 'Resume all automation' : 'Pause all automation',
        run: () => setPauseOpen(true),
      });
    }
    const verdict = detail?.evidence?.verdictDigest ?? selectedRunObj?.evidence?.verdictDigest;
    if (route.view === 'runs' && verdict) {
      out.push({
        id: 'act-copy-digest',
        group: 'Actions',
        label: 'Copy verdict digest',
        hint: verdict.slice(0, 19),
        run: () => {
          void navigator.clipboard?.writeText(verdict).then(() => showToast('ok', 'Copied verdict digest'));
        },
      });
    }
    out.push({
      id: 'act-theme',
      group: 'Actions',
      label: theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme',
      run: toggleTheme,
    });
    out.push({
      id: 'act-shortcuts',
      group: 'Actions',
      label: 'Show keyboard shortcuts',
      hint: '?',
      run: () => setShortcutsOpen(true),
    });

    // Views
    for (const g of navGroups) {
      for (const item of g.items) {
        out.push({
          id: `view-${item.key}`,
          group: 'Views',
          label: `Go to ${item.label}`,
          hint: g.label,
          run: () => navigateView(item.key),
        });
      }
    }

    // Runs
    for (const r of runs.slice(0, 50)) {
      out.push({
        id: `run-${r.id}`,
        group: 'Runs',
        label: `${r.name} ${r.policyName}`,
        hint: target(r),
        phase: r.phase,
        run: () => selectRun(r.id, 'push'),
      });
    }
    return out;
  }, [
    canDecide,
    detail,
    readOnly,
    pause?.paused,
    selectedRunObj,
    route.view,
    theme,
    navGroups,
    runs,
    handleApproveStep,
    toggleTheme,
    navigateView,
    selectRun,
    showToast,
  ]);

  const isPaused = Boolean(pause?.paused);
  const pauseAction = isPaused ? 'Resume automation' : 'Pause automation';
  const subjectLabel = whoami?.subject || (whoami?.authMode === 'none' ? 'Local operator' : 'Operator');
  const versionLabel = health?.version ?? 'dev';

  // Adaptive workbench inspector visibility:
  // Tables always own 100% width. Runs open in Focus 2-pane modal or draggable Pop-out / Mini HUD.
  const activeInspRunId =
    route.view === 'runs'
      ? route.run
      : !isNarrow && (inspMode === 'float' || inspMode === 'mini')
        ? floatingRunId
        : null;
  const activeInspRunObj = useMemo(
    () => (activeInspRunId ? (runs.find((r) => r.id === activeInspRunId) ?? (detail?.run?.id === activeInspRunId ? detail.run : null)) : null),
    [activeInspRunId, runs, detail],
  );
  const activeInspIdx = activeInspRunId ? visibleRuns.findIndex((r) => r.id === activeInspRunId) : -1;
  const hasPrevRun = route.view === 'runs' && activeInspIdx > 0;
  const hasNextRun = route.view === 'runs' && activeInspIdx >= 0 && activeInspIdx < visibleRuns.length - 1;

  const hasMobileRunSheet = isNarrow && route.view === 'runs' && route.run !== null;
  const hasRunInspector = activeInspRunId !== null;
  const hasDetailSheet = route.view !== 'runs' && selectedResource !== null;
  const sheetOpen = hasMobileRunSheet || hasDetailSheet;
  const mobileSheetActive = isNarrow && (hasMobileRunSheet || hasDetailSheet);

  // The dialog unmounts on close. Remember the selected button while it still exists.
  useEffect(() => {
    if (!mobileSheetActive && !hasDetailSheet) return;
    const invokingRow = Array.from(document.querySelectorAll<HTMLElement>('#main-content [aria-pressed=true]'))
      .find((el) => el.matches('.row-select-btn, .runs-mobile-btn, .upg-mc-select') && el.getClientRects().length);
    return () => {
      requestAnimationFrame(() => {
        if (document.activeElement === document.body && invokingRow?.isConnected) invokingRow.focus();
      });
    };
  }, [mobileSheetActive, hasDetailSheet, route.row, route.run]);

  const connection = error && runs.length > 0 ? 'Stale'
    : liveState === 'reconnecting' ? 'Reconnecting' : liveState === 'connecting' ? 'Connecting' : null;

  const onSelectResourceRow = useCallback(
    (key: string, res: SelectedResource) => {
      setSelectedResource(res);
      updateRoute({ row: key }, 'push');
    },
    [updateRoute],
  );

  const onSyncSelectedResource = useCallback((res: SelectedResource | null) => {
    setSelectedResource(res);
  }, []);

  const handleSort = (field: SortField) => {
    if (sortField === field) {
      setSortDir((d) => (d === 'desc' ? 'asc' : 'desc'));
    } else {
      setSortField(field);
      setSortDir('desc');
    }
  };

  return (
    <Tooltip.Provider delay={200}>
      <div className={`shell shell-no-insp${sheetOpen ? ' mobile-sheet-open' : ''}`}>
        <a
          href="#main-content"
          inert={mobileSheetActive || undefined}
          className="skip-link"
          onClick={(e) => {
            e.preventDefault();
            const targetEl = document.getElementById('main-content');
            targetEl?.focus();
          }}
        >
          Skip to content
        </a>
        {/* Mobile uses the brand bar and drawer instead of the persistent rail. */}
        <aside className="rail" aria-label="Proba navigation" inert={mobileSheetActive || undefined}>
          <div className="rail-top">
            <div className="brand">
              <div className="brand-l">
                <button
                  type="button"
                  className="icon-btn mobile-menu-btn"
                  aria-label="Open navigation menu"
                  onClick={() => setMobileNavOpen(true)}
                >
                  <MenuIcon />
                </button>
                <a
                  href="#/runs"
                  className="brand-name"
                  onClick={(e) => {
                    e.preventDefault();
                    navigateView('runs');
                  }}
                >
                  <BrandMark />
                  <span className="brand-text">Proba</span>
                </a>
              </div>
              <div className="mobile-head-r">
                <button
                  type="button"
                  className="icon-btn"
                  aria-label="Open command palette"
                  onClick={() => setPaletteOpen(true)}
                >
                  <SearchIcon />
                </button>
              </div>
            </div>

            <nav className="rail-nav" aria-label="Views">
              {navGroups.map((g) => (
                <div key={g.label} className="nav-group">
                  <div className="nav-label">{g.label}</div>
                  <div className="nav">
                    {g.items.map((item) => (
                      <a
                        key={item.key}
                        href={`#/${item.key}`}
                        title={item.label}
                        aria-current={item.key === route.view ? 'page' : undefined}
                        onClick={(e) => {
                          e.preventDefault();
                          navigateView(item.key);
                        }}
                      >
                        <span className="nav-item-l">
                          <NavIcon view={item.key} />
                          <span className="nav-text">{item.label}</span>
                        </span>
                        {item.key === 'runs' && waitingCount > 0 ? (
                          <span className="nav-count mono" aria-label={`${waitingCount} awaiting approval`}>
                            {waitingCount}
                          </span>
                        ) : null}
                      </a>
                    ))}
                  </div>
                </div>
              ))}
            </nav>
          </div>

          <div className="rail-foot">
            <button
              type="button"
              className={`autonomy-btn${isPaused ? ' paused' : ''}`}
              title={pauseAction}
              onClick={() => setPauseOpen(true)}
            >
              <span className="r1">
                <svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
                  <path d={isPaused ? 'M4 2l9 6-9 6z' : 'M5 2v12M11 2v12'} stroke="currentColor" strokeWidth="1.6" fill="none" />
                </svg>
                <span className="autonomy-label">{pauseAction}</span>
              </span>
              {isPaused ? <span className="r2 autonomy-sub">Paused by {pause?.actor || 'operator'}</span> : null}
            </button>
            <div className="rail-meta">
              <span className="rail-subject" data-allow-clip title={subjectLabel}>
                {subjectLabel}
              </span>
              <div className="rail-meta-r">
                <button
                  type="button"
                  className="icon-btn"
                  title={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
                  aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
                  onClick={toggleTheme}
                >
                  {theme === 'dark' ? <SunIcon /> : <MoonIcon />}
                </button>
                <span className="rail-ver mono muted">{versionLabel}</span>
              </div>
            </div>
          </div>
        </aside>

        <main>
          <section
            id="main-content"
            tabIndex={-1}
            className="center"
            data-view={route.view}
            onFocusCapture={(event) => {
              if (!hasDetailSheet || isNarrow) return;
              const sheet = document.querySelector('.detail-sheet');
              if (sheet && event.target !== event.currentTarget &&
                  event.target.getBoundingClientRect().right > sheet.getBoundingClientRect().left) {
                setSelectedResource(null);
                updateRoute({ row: null }, 'push');
              }
            }}
            aria-labelledby="view-title"
            inert={mobileSheetActive || undefined}
          >
            {/* P0-9 Global pause banner visible on every view when paused */}
            {isPaused ? (
              <div className="pause-banner" role="alert">
                <div className="pause-banner-text">
                  <span className="dot warn" aria-hidden="true" />
                  <span>
                    Autonomy paused by <strong>{pause?.actor || 'operator'}</strong>{' '}
                    {pause?.updatedAt ? ago(pause.updatedAt, now) : ''}.{' '}
                    {pause?.reason ? pause.reason : 'No reason provided.'}
                  </span>
                </div>
                {readOnly ? (
                  <span className="pause-ro">
                    <code className="mono">faberctl resume</code>
                    <Copy text="faberctl resume" label="resume command" />
                  </span>
                ) : (
                  <button type="button" className="btn btn-sm" onClick={() => setPauseOpen(true)}>
                    Resume
                  </button>
                )}
              </div>
            ) : null}

            <header className="topbar">
              <div className="topbar-l">
                <h1 id="view-title">{VIEW_TITLES[route.view]}</h1>
                <span className="live" role="status">{connection}</span>
              </div>
              <div className="topbar-r">
                {route.view === 'runs' ? (
                  <Tabs<WindowKey>
                    className="win-tabs"
                    label="Metrics window"
                    idPrefix="win"
                    panelId="metrics-panel"
                    value={route.window}
                    onChange={(w) => updateRoute({ window: w }, 'replace')}
                    items={[
                      { key: '7d', label: '7 days' },
                      { key: '30d', label: '30 days' },
                      { key: 'all', label: 'All time' },
                    ]}
                  />
                ) : null}
                <button
                  type="button"
                  className="cmdk"
                  onClick={() => setPaletteOpen(true)}
                  aria-keyshortcuts="Control+K Meta+K"
                >
                  <SearchIcon />
                  <span>Jump to</span>
                  <span className="kbd" aria-hidden="true">{shortcutK}</span>
                </button>
              </div>
            </header>

            {/* Show compact error bar only on Runs when stale rows exist; empty Runs and other views render ErrorState */}
            {error && route.view === 'runs' && runs.length > 0 ? (
              <div className="error-bar" role="alert">
                <div className="error-bar-l">
                  <strong>Cannot reach the Faber controller</strong>
                  <span>{error}</span>
                  {lastUpdatedAt ? (
                    <span className="muted" title={absTime(lastUpdatedAt)}>
                      Last updated {ago(lastUpdatedAt, now)}
                    </span>
                  ) : null}
                </div>
                <button type="button" className="btn btn-sm" onClick={() => void refreshRuns()}>
                  Retry
                </button>
              </div>
            ) : null}

            {route.view === 'runs' ? (
              <RunsPane
                runs={visibleRuns}
                total={runs.length}
                overview={overview}
                waiting={waitingCount}
                oldestWaitingAge={oldestWaitingAge}
                win={route.window}
                phaseFilter={route.phase}
                phaseCounts={phaseCounts}
                query={route.q}
                policy={route.policy}
                policyOptions={policyOptions}
                sortField={sortField}
                sortDir={sortDir}
                selected={route.run}
                flashedRunId={flashedRunId}
                hasMore={hasMoreRuns}
                loadingMore={loadingMore}
                searchRef={searchRef}
                rowRefs={rowRefs.current}
                now={now}
                error={error}
                onRetry={() => void refreshRuns()}
                onPhaseChange={(f) => updateRoute({ phase: f }, 'replace')}
                onQueryChange={(q) => updateRoute({ q }, 'replace')}
                onPolicyChange={(policy) => updateRoute({ policy }, 'replace')}
                onClearFilters={() => updateRoute({ phase: 'all', q: '', policy: '' }, 'replace')}
                onSort={handleSort}
                onSelect={(id) => selectRun(id, 'push')}
                onLoadMore={() => void loadMoreRuns()}
                onNavigateView={navigateView}
              />
            ) : (
              <ResourceViewSwitch
                view={route.view}
                route={route}
                onUpdateRoute={updateRoute}
                onNavigateView={navigateView}
                selectedRowKey={route.row}
                onSelectRow={onSelectResourceRow}
                onSyncSelected={onSyncSelectedResource}
                onOpenRun={(id) => navigateView('runs', { run: id })}
                onTriggerUpgrade={requestTriggerUpgrade}
                onOpenQuarantineDialog={(target) => setQuarantineTarget(target)}
                onUnquarantineUpgrade={requestUnquarantineUpgrade}
                onBulkDeleteMemory={handleBulkDeleteMemory}
                onBulkQuarantineUpgrades={handleBulkQuarantineUpgrades}
                readOnly={readOnly}
                now={now}
                rev={resourceRev}
              />
            )}
          </section>

          {/* Adaptive Run Inspector: 2-pane Focus workspace, draggable Pop-out window, or Live Mini Pill HUD */}
          {hasRunInspector ? (
            <Inspector
              selectedRunId={activeInspRunId}
              selectedRun={activeInspRunObj}
              detail={detail}
              detailError={detailError}
              diff={diff}
              diffError={diffError}
              loading={loadingDetail}
              loadingDiff={loadingDiff}
              readOnly={readOnly}
              busy={busy}
              canDecide={canDecide && inspMode !== 'mini'}
              armedApprove={armedApprove}
              rejectOpen={rejectOpen}
              tab={route.tab}
              onTabChange={(tab) => updateRoute({ tab }, 'replace')}
              onApproveClick={handleApproveStep}
              onCancelApproveArm={() => setArm(null)}
              onRejectOpenChange={(open) => {
                setArm(null);
                setRejectOpen(open);
              }}
              onRejectSubmit={(comment) => void commitDecision(false, comment)}
              onCancelRun={(id) => void handleCancelRun(id)}
              onRetryRun={(id) => void handleRetryRun(id)}
              onExpandDiff={() => setExpandedRun(activeInspRunId)}
              onRetryDiff={matchedDetailForRoute ? () => void loadDiffForDetail(matchedDetailForRoute) : undefined}
              onRetryDetail={activeInspRunId ? () => void loadDetail(activeInspRunId) : undefined}
              onClearSelection={() => {
                setDetailError(null);
                setFloatingRunId(null);
                if (route.view === 'runs') updateRoute({ run: null }, 'push');
              }}
              clearSelectionLabel="Back to runs"
              onCloseSheet={() => {
                setFloatingRunId(null);
                if (route.view === 'runs') updateRoute({ run: null }, 'push');
              }}
              isMobileSheet={hasMobileRunSheet}
              mode={inspMode}
              onModeChange={changeInspMode}
              onPrevRun={hasPrevRun ? () => selectRun(visibleRuns[activeInspIdx - 1].id, 'replace') : undefined}
              onNextRun={hasNextRun ? () => selectRun(visibleRuns[activeInspIdx + 1].id, 'replace') : undefined}
              hasPrevRun={hasPrevRun}
              hasNextRun={hasNextRun}
              now={now}
            />
          ) : null}

          {hasDetailSheet && selectedResource ? (
            <DetailSheet
              key={selectedResource.kind === 'catalog' ? selectedResource.item.id : selectedResource.kind}
              resource={selectedResource}
              runs={runs}
              isMobileSheet={isNarrow && hasDetailSheet}
              readOnly={readOnly}
              onClose={() => {
                setSelectedResource(null);
                updateRoute({ row: null }, 'push');
              }}
              onOpenRun={(id) => navigateView('runs', { run: id })}
              onViewPolicyRuns={(policyName) => navigateView('runs', { policy: policyName, phase: 'all', q: '' })}
              onTriggerAutomation={handleTriggerAutomation}
              onResetCircuit={requestResetCircuit}
              onPromoteMemory={handlePromoteMemory}
              onDeleteMemory={handleDeleteMemory}
              onTriggerUpgrade={requestTriggerUpgrade}
              onOpenQuarantineDialog={(obs) =>
                setQuarantineTarget({
                  namespace: obs.tenantNamespace,
                  repo: obs.repo,
                  packageName: obs.packageName,
                  version: obs.version,
                  locked: true,
                })
              }
              onUnquarantineUpgrade={requestUnquarantineUpgrade}
              now={now}
            />
          ) : null}
        </main>

        <Palette open={paletteOpen} onOpenChange={setPaletteOpen} commands={commands} />
        <PauseDialog
          open={pauseOpen}
          onOpenChange={setPauseOpen}
          pause={pause}
          readOnly={readOnly}
          busy={pauseBusy}
          onConfirm={(pVal, reason) => void handlePauseConfirm(pVal, reason)}
        />
        <QuarantineDialog
          open={quarantineTarget !== null}
          onOpenChange={(open) => {
            if (!open) setQuarantineTarget(null);
          }}
          target={quarantineTarget}
          busy={quarantineBusy}
          onSubmit={handleQuarantineUpgrade}
        />
        <ConfirmActionDialog
          request={confirmAction}
          busy={confirmBusy}
          onClose={() => setConfirmAction(null)}
          onConfirm={() => void executeConfirmAction()}
        />
        <DiffDialog
          open={diffOpen}
          onOpenChange={(open) => setExpandedRun(open ? route.run : null)}
          runName={selectedRunObj?.name ?? matchedDetailForRoute?.run.name ?? 'run'}
          diff={matchedDiffForRoute}
          diffError={diffError}
          onRetryDiff={matchedDetailForRoute ? () => void loadDiffForDetail(matchedDetailForRoute) : undefined}
          artifactId={matchedDetailForRoute ? (latestDiffArtifact(matchedDetailForRoute)?.id ?? null) : null}
        />
        <ShortcutDialog open={shortcutsOpen} onOpenChange={setShortcutsOpen} />
        <MobileNavDrawer
          open={mobileNavOpen}
          onOpenChange={setMobileNavOpen}
          groups={navGroups}
          view={route.view}
          waitingCount={waitingCount}
          onSelectView={(v) => navigateView(v)}
          autonomyPaused={isPaused}
          pauseAction={pauseAction}
          onOpenPause={() => setPauseOpen(true)}
          subject={subjectLabel}
          theme={theme}
          onToggleTheme={toggleTheme}
          version={versionLabel}
        />
        <ToastRegion toast={toast} onDismiss={() => setToast(null)} />
      </div>
    </Tooltip.Provider>
  );
}

function ResourceViewSwitch(p: {
  view: Exclude<ViewKey, 'runs'>;
  route: RouteState;
  onUpdateRoute: (patch: Partial<RouteState>, mode?: 'push' | 'replace') => void;
  onNavigateView: (view: ViewKey, patch?: Partial<RouteState>) => void;
  selectedRowKey: string | null;
  onSelectRow: (key: string, resource: SelectedResource) => void;
  onSyncSelected: (resource: SelectedResource | null) => void;
  onOpenRun: (runId: string) => void;
  onTriggerUpgrade: (obs: UpgradeObservation) => Promise<void> | void;
  onOpenQuarantineDialog: (target: QuarantineDialogTarget) => void;
  onUnquarantineUpgrade: (q: VersionQuarantine) => Promise<void> | void;
  onBulkDeleteMemory: (ids: string[]) => Promise<void>;
  onBulkQuarantineUpgrades: (observations: UpgradeObservation[], reason: string) => Promise<void>;
  readOnly: boolean;
  now: number;
  rev: number;
}) {
  switch (p.view) {
    case 'automations':
      return <AutomationsView {...p} />;
    case 'upgrades':
      return <UpgradesView {...p} />;
    case 'scorecard':
      return <ScorecardView route={p.route} onUpdateRoute={p.onUpdateRoute} />;
    case 'memory':
      return <MemoryView {...p} />;
    case 'audit':
      return <AuditView {...p} />;
    case 'catalog':
      return <CatalogView {...p} />;
    case 'connectors':
      return <ConnectorsView {...p} />;
    case 'repositories':
      return <RepositoriesView {...p} />;
    case 'trustpolicies':
      return <TrustPoliciesView {...p} />;
    case 'targetclusters':
      return <TargetClustersView {...p} />;
    case 'fleet':
      return <FleetView {...p} />;
  }
}

function RunsPane(p: {
  runs: Run[];
  total: number;
  overview: Overview | null;
  waiting: number;
  oldestWaitingAge: string;
  win: WindowKey;
  phaseFilter: PhaseFilter;
  phaseCounts: Record<PhaseFilter, number>;
  query: string;
  policy: string;
  policyOptions: string[];
  sortField: SortField;
  sortDir: SortDir;
  selected: string | null;
  flashedRunId: string | null;
  hasMore: boolean;
  loadingMore: boolean;
  searchRef: React.RefObject<HTMLInputElement | null>;
  rowRefs: Map<string, HTMLElement>;
  now: number;
  error: string | null;
  onRetry: () => void;
  onPhaseChange: (f: PhaseFilter) => void;
  onQueryChange: (q: string) => void;
  onPolicyChange: (policy: string) => void;
  onClearFilters: () => void;
  onSort: (field: SortField) => void;
  onSelect: (id: string) => void;
  onLoadMore: () => void;
  onNavigateView: (view: ViewKey, patch?: Partial<RouteState>) => void;
}) {
  const o = p.overview;
  const w = o ? (p.win === '7d' ? o.runs7d : p.win === '30d' ? o.runs30d : null) : null;
  const total = w ? w.total : (o?.totalRuns ?? 0);
  const cost = w ? w.costUsd : (o?.totalCostUsd ?? 0);
  const ok = w ? (w.byPhase.Succeeded ?? 0) : null;
  const failed = w ? (w.byPhase.Failed ?? 0) : null;

  const onRowKey = (e: ReactKeyEvent<HTMLElement>, id: string) => {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      p.onSelect(id);
    }
  };

  return (
    <>
      <div className="metrics" id="metrics-panel" role="tabpanel" aria-labelledby={`win-${p.win}`}>
        <div className="metric">
          <div className="l">Runs</div>
          <div className="v">{o ? total : 'N/A'}</div>
          <div className="s">{!o ? 'Unavailable' : ok === null ? `${o.activeRuns} active now` : `${ok} succeeded, ${failed} failed`}</div>
        </div>
        <button
          type="button"
          aria-pressed={p.phaseFilter === 'waiting'}
          className={`metric metric-btn${p.phaseFilter === 'waiting' ? ' active' : ''}`}
          onClick={() => p.onPhaseChange(p.phaseFilter === 'waiting' ? 'all' : 'waiting')}
        >
          <div className="l">Awaiting approval <FilterIcon /></div>
          <div className="v mono">{p.error && !p.total ? 'N/A' : p.waiting}</div>
          <div className="s">{p.error && !p.total ? 'Unavailable' : p.waiting > 0 && p.oldestWaitingAge ? `Oldest ${p.oldestWaitingAge}` : 'nothing to decide'}</div>
        </button>
        <div className="metric">
          <div className="l">Verified PRs</div>
          <div className="v">{o ? o.prs.verified : 'N/A'}</div>
          <div className="s">{o ? `${o.prs.merged} merged all time` : 'Unavailable'}</div>
        </div>
        <div className="metric">
          <div className="l">Model spend</div>
          <div className="v">{o ? usd(cost) : 'N/A'}</div>
          <div className="s">{!o ? 'Unavailable' : total > 0 ? `${usd(cost / total)} per run` : 'no runs yet'}</div>
        </div>
      </div>

      <div className="filterbar">
        <div className="filterbar-l">
          <input
            ref={p.searchRef}
            type="search"
            className="filter-input runs-search"
            value={p.query}
            onChange={(e) => p.onQueryChange(e.target.value)}
            placeholder="Search runs (/)"
            aria-label="Search runs"
          />
          {p.policyOptions.length > 0 ? (
            <select
              className="select-input"
              aria-label="Filter by automation"
              value={p.policy}
              onChange={(e) => p.onPolicyChange(e.target.value)}
            >
              <option value="">All automations</option>
              {p.policyOptions.map((pol) => (
                <option key={pol} value={pol}>{pol}</option>
              ))}
            </select>
          ) : null}
        </div>
        <div className="phase-filters">
          <div className="seg" role="group" aria-label="Filter runs by phase">
            {PHASE_FILTERS.map((f) => (
              <button
                key={f.key}
                type="button"
                title={f.fullLabel ?? f.label}
                aria-pressed={p.phaseFilter === f.key}
                onClick={() => p.onPhaseChange(f.key)}
              >
                <span>{f.label}</span>
                <span className="seg-count mono">{p.phaseCounts[f.key]}</span>
              </button>
            ))}
          </div>
        </div>
        <span className="count nw mono" aria-live="polite">{`${p.runs.length} of ${p.total}`}</span>
      </div>

      {p.runs.length === 0 ? (
        p.error && p.total === 0 ? (
          <ErrorState message={p.error} onRetry={p.onRetry} />
        ) : (
          <div className="empty">
            {p.total === 0 ? (
              <GuidedEmpty
                title="No runs yet"
                description="Runs appear when an Automation fires on a trigger or manual invocation. Install a playbook from the Catalog or trigger an existing Automation."
                primaryAction={{
                  label: 'Browse Catalog playbooks',
                  onClick: () => p.onNavigateView('catalog', { cat: 'playbooks' }),
                }}
                secondaryAction={{
                  label: 'Open Automations',
                  onClick: () => p.onNavigateView('automations'),
                }}
                docsHref="https://faberops.dev/docs/getting-started/"
                docsLabel="Quickstart docs"
                command="faberctl runs trigger <automation>"
                commandLabel="trigger command"
              />
            ) : (
              <>
                <strong>No runs match these filters</strong>
                <button type="button" className="btn mt-2" onClick={p.onClearFilters}>
                  Clear filters
                </button>
              </>
            )}
          </div>
        )
      ) : (
        <div className="table-wrap">
          {/* Desktop and tablet table (no role="grid" per P2-5) */}
          <table className="tbl rows runs-table" aria-label="Runs">
            <thead>
              <tr>
                <th scope="col">Run</th>
                <th scope="col" className="col-wide">Change</th>
                <th scope="col">Phase</th>
                <th scope="col" className="col-xl">Trust</th>
                <th scope="col" className="num col-wide" aria-sort={p.sortField === 'cost' ? (p.sortDir === 'desc' ? 'descending' : 'ascending') : 'none'}>
                  <button type="button" className="sort-btn" onClick={() => p.onSort('cost')}>
                    Cost{p.sortField === 'cost' ? (p.sortDir === 'desc' ? ' ↓' : ' ↑') : ''}
                  </button>
                </th>
                <th scope="col" className="num" aria-sort={p.sortField === 'started' ? (p.sortDir === 'desc' ? 'descending' : 'ascending') : 'none'}>
                  <button type="button" className="sort-btn" onClick={() => p.onSort('started')}>
                    Started{p.sortField === 'started' ? (p.sortDir === 'desc' ? ' ↓' : ' ↑') : ''}
                  </button>
                </th>
              </tr>
            </thead>
            <tbody>
              {p.runs.map((r) => {
                const fullSummary = runProposal(r);
                const headline = runHeadline(r);
                const chg = changeBadge(r.evidence);
                const isSelected = r.id === p.selected;
                return (
                  <tr
                    key={r.id}
                    className={p.flashedRunId === r.id ? 'sse-flash' : undefined}
                    ref={(el) => {
                      if (el) p.rowRefs.set(r.id, el);
                      else p.rowRefs.delete(r.id);
                    }}
                    data-selected={isSelected || undefined}
                    onClick={(e) => {
                      if (!(e.target as Element).closest('button, a, input')) p.onSelect(r.id);
                    }}
                  >
                    <td>
                      <button
                        type="button"
                        className="row-select-btn"
                        aria-pressed={isSelected}
                        onClick={(e) => {
                          e.stopPropagation();
                          p.onSelect(r.id);
                        }}
                        onKeyDown={(e) => onRowKey(e, r.id)}
                      >
                        <div className="run-cell-stack">
                          <span className="run-cell-title" data-allow-clip title={fullSummary}>
                            {headline}
                          </span>
                          <span className="run-cell-sub ink2" data-allow-clip title={`${r.policyName} / ${r.name}`}>
                            <span className="mono">{r.name}</span>
                            {!r.name.startsWith(`${r.policyName}-`) ? (
                              <>
                                <span className="sep" aria-hidden="true"> / </span>
                                <span>{r.policyName}</span>
                              </>
                            ) : null}
                          </span>
                        </div>
                      </button>
                    </td>
                    <td className="mono ink2 nw col-wide">{chg || <span className="muted">None</span>}</td>
                    <td>
                      <PhaseBadge phase={r.phase} />
                    </td>
                    <td className="col-xl">
                      <TrustLabel level={r.trustDecision?.effective} />
                    </td>
                    <td className="num mono col-wide nw">{usd(r.costUsd)}</td>
                    <td className="num ink2 nw" title={absTime(r.startedAt)}>
                      {ago(r.startedAt, p.now)}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>

          {/* Phone (<720px) list cards with zero horizontal scroll (P2-1) */}
          <ul className="runs-mobile-list" aria-label="Runs">
            {p.runs.map((r) => {
              const fullSummary = runProposal(r);
              const headline = runHeadline(r);
              const isSelected = r.id === p.selected;
              return (
                <li
                  key={r.id}
                  className={`runs-mobile-row${isSelected ? ' is-selected' : ''}${p.flashedRunId === r.id ? ' sse-flash' : ''}`}
                  data-selected={isSelected || undefined}
                >
                  <button
                    type="button"
                    className="runs-mobile-btn"
                    aria-pressed={isSelected}
                    onClick={() => p.onSelect(r.id)}
                    onKeyDown={(e) => onRowKey(e, r.id)}
                  >
                    <div className="rm-line1">
                      <span className="rm-policy" data-allow-clip title={fullSummary}>
                        {headline}
                      </span>
                      <PhaseBadge phase={r.phase} />
                    </div>
                    <div className="rm-line2">
                      <span className="rm-name" title={`${r.name} / ${r.policyName}`}>
                        <span className="mono">{r.name}</span> / {r.policyName}
                      </span>
                      <span className="rm-age ink2 nw" title={absTime(r.startedAt)}>
                        {ago(r.startedAt, p.now)}
                      </span>
                    </div>
                    {target(r) ? (
                      <div className="rm-target ink2 mono" data-allow-clip title={target(r)}>
                        {target(r)}
                      </div>
                    ) : null}
                  </button>
                </li>
              );
            })}
          </ul>

          {p.hasMore ? (
            <div className="load-more-bar">
              <span className="muted">Showing {p.runs.length} runs</span>
              <button type="button" className="btn btn-sm" disabled={p.loadingMore} onClick={p.onLoadMore}>
                {p.loadingMore ? 'Loading' : 'Load more'}
              </button>
            </div>
          ) : null}
        </div>
      )}
    </>
  );
}
