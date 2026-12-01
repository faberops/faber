import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  approveFleetRun,
  approveRun,
  buildCatalogPath,
  buildFleetPath,
  buildLearningPath,
  buildRunsPath,
  cancelRun,
  classifyApprovalError,
  fetchActionProfiles,
  fetchCatalog,
  fetchClusters,
  fetchFleetClusters,
  fetchFleetRuns,
  fetchHealth,
  fetchLearning,
  fetchOverview,
  fetchPolicies,
  fetchRepositories,
  fetchRunDetail,
  fetchRuns,
  fetchScorecard,
  fetchSystemPause,
  fetchToolProfiles,
  fetchWhoAmI,
  formatRelativeTime,
  formatTimestamp,
  isAbortError,
  isPlainLeftClick,
  proposeLearningRules,
  rejectFleetRun,
  rejectRun,
  setSystemPause,
  type CatalogFilterState,
  type FleetRunsQuery,
  type LearningQuery,
  type RunQuery,
} from './api';
import { ApiMcpModal } from './components/ApiMcpModal';
import {
  catalogCategoryPluralLabel,
  phaseTone,
  StatusDot,
  type StatusTone,
} from './components/Badges';
import { CatalogView } from './components/CatalogView';
import { FleetView } from './components/FleetView';
import {
  IconCatalog,
  IconFleet,
  IconLearning,
  IconLock,
  IconMoon,
  IconOverview,
  IconPause,
  IconPlay,
  IconPolicies,
  IconRepos,
  IconRuns,
  IconSun,
  IconUser,
} from './components/Icons';
import { LearningView } from './components/LearningView';
import { OverviewView } from './components/OverviewView';
import { PoliciesView, type PoliciesTab } from './components/PoliciesView';
import { PolicyCatalogModal } from './components/PolicyCatalogModal';
import { RepositoriesView } from './components/RepositoriesView';
import { RunDetailView } from './components/RunDetailView';
import { RunsExplorerView } from './components/RunsExplorerView';
import { SystemPauseModal } from './components/SystemPauseModal';
import { ToastStack } from './components/ToastStack';
import { TriggerRunModal } from './components/TriggerRunModal';
import { useLiveEvents } from './hooks/useLiveEvents';
import { useTheme } from './hooks/useTheme';
import type {
  ActionProfileView,
  ApprovalDecisionResponse,
  CatalogCategory,
  CatalogListResponse,
  CatalogTierFilter,
  ClusterView,
  FleetCluster,
  FleetCommand,
  FleetRunSummary,
  HealthResponse,
  LearningResponse,
  OverviewStats,
  PolicyView,
  RepositoryView,
  Run,
  RunDetailResponse,
  RunEvent,
  ShadowScorecard,
  SystemPauseState,
  ToastItem,
  ToastTone,
  ToolProfileView,
  TriggerRunResponse,
  WhoAmIResponse,
} from './types';

type Route =
  | { view: 'overview' }
  | { view: 'runs' }
  | { view: 'run-detail'; runId: string }
  | { view: 'fleet' }
  | { view: 'policies' }
  | { view: 'catalog' }
  | { view: 'learning' }
  | { view: 'repositories' };

interface TriggerModalState {
  open: boolean;
  policyName?: string;
  namespace?: string;
  dryRun: boolean;
}

function parseLocation(pathname: string): Route {
  const clean = pathname.replace(/\/+$/, '') || '/';
  if (clean === '/' || clean === '/overview') return { view: 'overview' };
  if (clean === '/runs') return { view: 'runs' };
  if (clean.startsWith('/runs/')) {
    const runId = decodeURIComponent(clean.slice('/runs/'.length));
    if (runId) return { view: 'run-detail', runId };
  }
  if (clean === '/fleet') return { view: 'fleet' };
  if (
    clean === '/policies' ||
    clean === '/actionprofiles' ||
    clean === '/toolprofiles' ||
    clean === '/clusters'
  ) {
    return { view: 'policies' };
  }
  if (clean === '/catalog') return { view: 'catalog' };
  if (clean === '/learning') return { view: 'learning' };
  if (clean === '/repositories') return { view: 'repositories' };
  return { view: 'overview' };
}

function readInitialPoliciesTab(pathname = window.location.pathname, search = window.location.search): PoliciesTab {
  const clean = pathname.replace(/\/+$/, '') || '/';
  if (clean === '/actionprofiles') return 'actionprofiles';
  if (clean === '/toolprofiles') return 'toolprofiles';
  if (clean === '/clusters') return 'clusters';
  const params = new URLSearchParams(search);
  const tab = params.get('tab');
  if (tab === 'actionprofiles') return 'actionprofiles';
  if (tab === 'toolprofiles') return 'toolprofiles';
  if (tab === 'clusters') return 'clusters';
  return 'policies';
}

function readInitialFleetFilter(search = window.location.search): FleetRunsQuery {
  const params = new URLSearchParams(search);
  return {
    cluster: params.get('cluster') || undefined,
    status: params.get('status') || undefined,
    approvalState: params.get('approvalState') || undefined,
    policy: params.get('policy') || undefined,
    namespace: params.get('namespace') || undefined,
  };
}

function readInitialCatalogFilter(search = window.location.search): CatalogFilterState {
  const params = new URLSearchParams(search);
  const rawTab = (params.get('tab') ?? '').trim().toLowerCase();
  let tab: CatalogCategory = 'recipes';
  if (rawTab === 'inputs' || rawTab === 'tools' || rawTab === 'outputs' || rawTab === 'recipes') {
    tab = rawTab;
  }
  const rawTier = (params.get('tier') ?? '').trim().toLowerCase();
  let tier: CatalogTierFilter = 'all';
  if (rawTier === 'ro' || rawTier === 'rw') {
    tier = rawTier;
  }
  const q = params.get('q') ?? '';
  const source = params.get('source') ?? '';
  const pack = params.get('pack') ?? '';
  return {
    tab,
    q: q || undefined,
    tier,
    source: source || undefined,
    pack: pack || undefined,
  };
}

function readInitialLearningFilter(search = window.location.search): LearningQuery {
  const params = new URLSearchParams(search);
  const namespace = params.get('namespace') ?? '';
  const repo = params.get('repo') ?? '';
  const unconsumed = params.get('unconsumed') === 'true';
  return {
    namespace: namespace || undefined,
    repo: repo || undefined,
    unconsumed: unconsumed || undefined,
  };
}

function readInitialRunFilter(): RunQuery {
  const params = new URLSearchParams(window.location.search);
  return {
    policy: params.get('policy') ?? '',
    phase: params.get('phase') ?? '',
    tier: params.get('tier') ?? '',
    prState: params.get('prState') ?? '',
    dedupeKey: params.get('dedupeKey') ?? '',
    since: params.get('since') ?? '',
  };
}

export function App() {
  const { resolved: theme, toggleTheme } = useTheme();
  const [route, setRoute] = useState<Route>(() => parseLocation(window.location.pathname));
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [whoami, setWhoami] = useState<WhoAmIResponse | null>(null);
  const [pauseState, setPauseState] = useState<SystemPauseState | null>(null);
  const [pauseModalOpen, setPauseModalOpen] = useState(false);
  const [pauseSubmitting, setPauseSubmitting] = useState(false);
  const [pauseError, setPauseError] = useState<string | null>(null);

  const [overview, setOverview] = useState<OverviewStats | null>(null);
  const [scorecard, setScorecard] = useState<ShadowScorecard | null>(null);
  const [recentRuns, setRecentRuns] = useState<Run[]>([]);
  const [overviewLoading, setOverviewLoading] = useState(false);
  const [overviewRefreshing, setOverviewRefreshing] = useState(false);
  const [overviewError, setOverviewError] = useState<string | null>(null);

  const [runFilter, setRunFilter] = useState<RunQuery>(() => readInitialRunFilter());
  const [runs, setRuns] = useState<Run[]>([]);
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsRefreshing, setRunsRefreshing] = useState(false);
  const [runsError, setRunsError] = useState<string | null>(null);
  const [autoRefresh, setAutoRefresh] = useState(true);

  const [runDetail, setRunDetail] = useState<RunDetailResponse | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailRefreshing, setDetailRefreshing] = useState(false);
  const [detailError, setDetailError] = useState<string | null>(null);

  const [policies, setPolicies] = useState<PolicyView[]>([]);
  const [actionProfiles, setActionProfiles] = useState<ActionProfileView[]>([]);
  const [toolProfiles, setToolProfiles] = useState<ToolProfileView[]>([]);
  const [clusters, setClusters] = useState<ClusterView[]>([]);
  const [policiesTab, setPoliciesTab] = useState<PoliciesTab>(() => readInitialPoliciesTab());
  const [repositories, setRepositories] = useState<RepositoryView[]>([]);
  const [crLoading, setCrLoading] = useState(false);
  const [crRefreshing, setCrRefreshing] = useState(false);
  const [crError, setCrError] = useState<string | null>(null);

  const [fleetFilter, setFleetFilter] = useState<FleetRunsQuery>(() => readInitialFleetFilter());
  const [fleetClusters, setFleetClusters] = useState<FleetCluster[]>([]);
  const [fleetRuns, setFleetRuns] = useState<FleetRunSummary[]>([]);
  const [fleetLoading, setFleetLoading] = useState(false);
  const [fleetRefreshing, setFleetRefreshing] = useState(false);
  const [fleetError, setFleetError] = useState<string | null>(null);

  const [learningFilter, setLearningFilter] = useState<LearningQuery>(() =>
    readInitialLearningFilter(),
  );
  const [learningData, setLearningData] = useState<LearningResponse | null>(null);
  const [learningLoading, setLearningLoading] = useState(false);
  const [learningRefreshing, setLearningRefreshing] = useState(false);
  const [learningError, setLearningError] = useState<string | null>(null);

  const [catalogFilter, setCatalogFilter] = useState<CatalogFilterState>(() =>
    readInitialCatalogFilter(),
  );
  const [catalogData, setCatalogData] = useState<CatalogListResponse | null>(null);
  const [catalogLoading, setCatalogLoading] = useState(false);
  const [catalogRefreshing, setCatalogRefreshing] = useState(false);
  const [catalogError, setCatalogError] = useState<string | null>(null);

  const [triggerModal, setTriggerModal] = useState<TriggerModalState>({
    open: false,
    dryRun: true,
  });
  const [apiModalOpen, setApiModalOpen] = useState(false);
  const [catalogModalOpen, setCatalogModalOpen] = useState(false);

  const [toasts, setToasts] = useState<ToastItem[]>([]);
  const toastSeqRef = useRef(0);
  const toastTimersRef = useRef<Map<string, number>>(new Map());

  const overviewSeqRef = useRef(0);
  const overviewAbortRef = useRef<AbortController | null>(null);
  const runsSeqRef = useRef(0);
  const runsAbortRef = useRef<AbortController | null>(null);
  const detailSeqRef = useRef(0);
  const detailAbortRef = useRef<AbortController | null>(null);
  const crSeqRef = useRef(0);
  const crAbortRef = useRef<AbortController | null>(null);
  const learningSeqRef = useRef(0);
  const learningAbortRef = useRef<AbortController | null>(null);
  const fleetSeqRef = useRef(0);
  const fleetAbortRef = useRef<AbortController | null>(null);
  const catalogSeqRef = useRef(0);
  const catalogAbortRef = useRef<AbortController | null>(null);

  const dismissToast = useCallback((id: string) => {
    const timer = toastTimersRef.current.get(id);
    if (timer !== undefined) {
      window.clearTimeout(timer);
      toastTimersRef.current.delete(id);
    }
    setToasts((prev) => prev.filter((t) => t.id !== id));
  }, []);

  const pushToast = useCallback(
    (tone: ToastTone, title: string, detail?: string) => {
      toastSeqRef.current += 1;
      const id = `toast-${toastSeqRef.current}`;
      setToasts((prev) => [...prev.slice(-3), { id, tone, title, detail }]);
      const timer = window.setTimeout(() => {
        toastTimersRef.current.delete(id);
        setToasts((prev) => prev.filter((t) => t.id !== id));
      }, 4500);
      toastTimersRef.current.set(id, timer);
    },
    [],
  );

  useEffect(() => {
    return () => {
      for (const timer of toastTimersRef.current.values()) {
        window.clearTimeout(timer);
      }
      toastTimersRef.current.clear();
      overviewAbortRef.current?.abort();
      runsAbortRef.current?.abort();
      detailAbortRef.current?.abort();
      crAbortRef.current?.abort();
      learningAbortRef.current?.abort();
      fleetAbortRef.current?.abort();
      catalogAbortRef.current?.abort();
    };
  }, []);

  const handleCopied = useCallback(
    (label: string) => {
      pushToast('info', 'Copied to clipboard', label);
    },
    [pushToast],
  );

  const navigate = useCallback((path: string) => {
    if (window.location.pathname + window.location.search !== path) {
      window.history.pushState(null, '', path);
    }
    const [pathname, searchPart] = path.split('?');
    const search = searchPart ? `?${searchPart}` : '';
    setRoute(parseLocation(pathname));
    if (
      pathname === '/policies' ||
      pathname === '/actionprofiles' ||
      pathname === '/toolprofiles' ||
      pathname === '/clusters'
    ) {
      setPoliciesTab(readInitialPoliciesTab(pathname, search));
    }
    if (pathname === '/learning') {
      setLearningFilter(readInitialLearningFilter(search));
    }
    if (pathname === '/fleet') {
      setFleetFilter(readInitialFleetFilter(search));
    }
    if (pathname === '/catalog') {
      setCatalogFilter(readInitialCatalogFilter(search));
    }
  }, []);

  useEffect(() => {
    const onPopState = () => {
      setRoute(parseLocation(window.location.pathname));
      setRunFilter(readInitialRunFilter());
      setPoliciesTab(readInitialPoliciesTab());
      setLearningFilter(readInitialLearningFilter());
      setFleetFilter(readInitialFleetFilter());
      setCatalogFilter(readInitialCatalogFilter());
    };
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, []);

  useEffect(() => {
    let title = 'faber';
    if (route.view === 'overview') {
      title = 'Overview · faber';
    } else if (route.view === 'runs') {
      title = runFilter.policy ? `Runs (${runFilter.policy}) · faber` : 'Runs · faber';
    } else if (route.view === 'run-detail') {
      const label = runDetail?.run.id === route.runId ? runDetail.run.name : route.runId;
      title = `${label} · Runs · faber`;
    } else if (route.view === 'fleet') {
      title = fleetFilter.cluster ? `Fleet Hub (${fleetFilter.cluster}) · faber` : 'Fleet Hub · faber';
    } else if (route.view === 'policies') {
      title =
        policiesTab === 'actionprofiles'
          ? 'ActionProfiles · faber'
          : policiesTab === 'toolprofiles'
            ? 'ToolProfiles · faber'
            : policiesTab === 'clusters'
              ? 'TargetClusters · faber'
              : 'Policies · faber';
    } else if (route.view === 'catalog') {
      const tabLabel = catalogCategoryPluralLabel(catalogFilter.tab ?? 'recipes');
      title = `${tabLabel} · Catalog · faber`;
    } else if (route.view === 'learning') {
      title = 'Active Learning · faber';
    } else if (route.view === 'repositories') {
      title = 'Repositories · faber';
    }
    document.title = title;
  }, [route, runDetail, runFilter.policy, fleetFilter.cluster, policiesTab, catalogFilter.tab]);

  const handleChangeRunFilter = useCallback((next: RunQuery) => {
    setRunFilter(next);
    const nextPath = buildRunsPath(next);
    if (window.location.pathname + window.location.search !== nextPath) {
      window.history.replaceState(null, '', nextPath);
    }
  }, []);

  const handleChangeFleetFilter = useCallback((next: FleetRunsQuery) => {
    setFleetFilter(next);
    const nextPath = buildFleetPath(next);
    if (window.location.pathname + window.location.search !== nextPath) {
      window.history.replaceState(null, '', nextPath);
    }
  }, []);

  const handleChangeLearningFilter = useCallback((next: LearningQuery) => {
    setLearningFilter(next);
    const nextPath = buildLearningPath(next);
    if (window.location.pathname + window.location.search !== nextPath) {
      window.history.replaceState(null, '', nextPath);
    }
  }, []);

  const handleChangeCatalogFilter = useCallback(
    (next: CatalogFilterState | ((prev: CatalogFilterState) => CatalogFilterState)) => {
      setCatalogFilter((prev) => {
        const resolved = typeof next === 'function' ? next(prev) : next;
        const nextPath = buildCatalogPath(resolved);
        if (window.location.pathname === '/catalog' && window.location.pathname + window.location.search !== nextPath) {
          window.history.replaceState(null, '', nextPath);
        }
        return resolved;
      });
    },
    [],
  );

  useEffect(() => {
    const controller = new AbortController();
    fetchHealth(controller.signal)
      .then(setHealth)
      .catch(() => {
        // non-fatal header metadata
      });
    fetchWhoAmI(controller.signal)
      .then(setWhoami)
      .catch(() => {
        // non-fatal header metadata
      });
    fetchSystemPause(controller.signal)
      .then(setPauseState)
      .catch(() => {
        // non-fatal kill switch metadata
      });
    return () => controller.abort();
  }, []);

  const loadOverview = useCallback(async (background = false) => {
    overviewAbortRef.current?.abort();
    const controller = new AbortController();
    overviewAbortRef.current = controller;
    const seq = ++overviewSeqRef.current;

    if (background) {
      setOverviewRefreshing(true);
    } else {
      setOverviewLoading(true);
    }
    setOverviewError(null);
    try {
      const [stats, recent, card, pause] = await Promise.all([
        fetchOverview(controller.signal),
        fetchRuns({ limit: 12 }, controller.signal),
        fetchScorecard(7, undefined, controller.signal).catch(() => null),
        fetchSystemPause(controller.signal).catch(() => null),
      ]);
      if (seq !== overviewSeqRef.current || controller.signal.aborted) return;
      setOverview(stats);
      setRecentRuns(recent.items);
      if (card !== null) setScorecard(card);
      if (pause !== null) setPauseState(pause);
    } catch (err) {
      if (seq !== overviewSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setOverviewError(err instanceof Error ? err.message : 'Failed to load overview');
    } finally {
      if (seq === overviewSeqRef.current) {
        setOverviewLoading(false);
        setOverviewRefreshing(false);
      }
    }
  }, []);

  const loadRuns = useCallback(async (q: RunQuery, background = false) => {
    runsAbortRef.current?.abort();
    const controller = new AbortController();
    runsAbortRef.current = controller;
    const seq = ++runsSeqRef.current;

    if (background) {
      setRunsRefreshing(true);
    } else {
      setRunsLoading(true);
    }
    setRunsError(null);
    try {
      const res = await fetchRuns({ ...q, limit: 100 }, controller.signal);
      if (seq !== runsSeqRef.current || controller.signal.aborted) return;
      setRuns(res.items);
    } catch (err) {
      if (seq !== runsSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setRunsError(err instanceof Error ? err.message : 'Failed to load runs');
    } finally {
      if (seq === runsSeqRef.current) {
        setRunsLoading(false);
        setRunsRefreshing(false);
      }
    }
  }, []);

  const loadDetail = useCallback(async (runId: string, background = false) => {
    detailAbortRef.current?.abort();
    const controller = new AbortController();
    detailAbortRef.current = controller;
    const seq = ++detailSeqRef.current;

    if (background) {
      setDetailRefreshing(true);
    } else {
      setDetailLoading(true);
    }
    setDetailError(null);
    try {
      const res = await fetchRunDetail(runId, controller.signal);
      if (seq !== detailSeqRef.current || controller.signal.aborted) return;
      setRunDetail(res);
    } catch (err) {
      if (seq !== detailSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setDetailError(err instanceof Error ? err.message : 'Failed to load run detail');
    } finally {
      if (seq === detailSeqRef.current) {
        setDetailLoading(false);
        setDetailRefreshing(false);
      }
    }
  }, []);

  const loadPoliciesAndRepos = useCallback(async (background = false) => {
    crAbortRef.current?.abort();
    const controller = new AbortController();
    crAbortRef.current = controller;
    const seq = ++crSeqRef.current;

    if (background) {
      setCrRefreshing(true);
    } else {
      setCrLoading(true);
    }
    setCrError(null);
    try {
      const [polRes, repoRes, apRes, tpRes, clusterRes] = await Promise.all([
        fetchPolicies(undefined, controller.signal),
        fetchRepositories(undefined, controller.signal),
        fetchActionProfiles(undefined, controller.signal).catch(() => ({ items: [], count: 0 })),
        fetchToolProfiles(undefined, controller.signal).catch(() => ({ items: [], count: 0 })),
        fetchClusters(undefined, controller.signal).catch(() => [] as ClusterView[]),
      ]);
      if (seq !== crSeqRef.current || controller.signal.aborted) return;
      setPolicies(polRes.items);
      setRepositories(repoRes.items);
      setActionProfiles(apRes.items);
      setToolProfiles(tpRes.items);
      setClusters(Array.isArray(clusterRes) ? clusterRes : []);
    } catch (err) {
      if (seq !== crSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setCrError(err instanceof Error ? err.message : 'Failed to load cluster CRs');
    } finally {
      if (seq === crSeqRef.current) {
        setCrLoading(false);
        setCrRefreshing(false);
      }
    }
  }, []);

  const loadLearning = useCallback(async (q: LearningQuery, background = false) => {
    learningAbortRef.current?.abort();
    const controller = new AbortController();
    learningAbortRef.current = controller;
    const seq = ++learningSeqRef.current;

    if (background) {
      setLearningRefreshing(true);
    } else {
      setLearningLoading(true);
    }
    setLearningError(null);
    try {
      const [learnRes, repoRes] = await Promise.all([
        fetchLearning({ ...q, limit: 100 }, controller.signal),
        fetchRepositories(undefined, controller.signal).catch(() => null),
      ]);
      if (seq !== learningSeqRef.current || controller.signal.aborted) return;
      setLearningData(learnRes);
      if (repoRes !== null) {
        setRepositories(repoRes.items);
      }
    } catch (err) {
      if (seq !== learningSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setLearningError(err instanceof Error ? err.message : 'Failed to load learning data');
    } finally {
      if (seq === learningSeqRef.current) {
        setLearningLoading(false);
        setLearningRefreshing(false);
      }
    }
  }, []);

  const loadFleet = useCallback(async (q: FleetRunsQuery, background = false) => {
    fleetAbortRef.current?.abort();
    const controller = new AbortController();
    fleetAbortRef.current = controller;
    const seq = ++fleetSeqRef.current;

    if (background) {
      setFleetRefreshing(true);
    } else {
      setFleetLoading(true);
    }
    setFleetError(null);
    try {
      const [clustersRes, runsRes] = await Promise.all([
        fetchFleetClusters(controller.signal),
        fetchFleetRuns({ ...q, limit: 100 }, controller.signal),
      ]);
      if (seq !== fleetSeqRef.current || controller.signal.aborted) return;
      setFleetClusters(Array.isArray(clustersRes) ? clustersRes : []);
      setFleetRuns(Array.isArray(runsRes) ? runsRes : []);
    } catch (err) {
      if (seq !== fleetSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setFleetError(err instanceof Error ? err.message : 'Failed to load fleet data');
    } finally {
      if (seq === fleetSeqRef.current) {
        setFleetLoading(false);
        setFleetRefreshing(false);
      }
    }
  }, []);

  const loadCatalog = useCallback(async (forceRefresh = false, background = false) => {
    catalogAbortRef.current?.abort();
    const controller = new AbortController();
    catalogAbortRef.current = controller;
    const seq = ++catalogSeqRef.current;

    if (background || forceRefresh) {
      setCatalogRefreshing(true);
    } else {
      setCatalogLoading(true);
    }
    setCatalogError(null);
    try {
      const res = await fetchCatalog(
        forceRefresh ? { refresh: true } : {},
        controller.signal,
      );
      if (seq !== catalogSeqRef.current || controller.signal.aborted) return;
      setCatalogData(res);
    } catch (err) {
      if (seq !== catalogSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
      setCatalogError(err instanceof Error ? err.message : 'Failed to load catalog');
    } finally {
      if (seq === catalogSeqRef.current) {
        setCatalogLoading(false);
        setCatalogRefreshing(false);
      }
    }
  }, []);

  // Keep left rail policy summaries hydrated even when landing on another route.
  useEffect(() => {
    if (!overview && route.view !== 'overview') {
      const controller = new AbortController();
      fetchOverview(controller.signal)
        .then(setOverview)
        .catch(() => {
          // non-fatal rail hydration
        });
      return () => controller.abort();
    }
    return undefined;
  }, [overview, route.view]);

  useEffect(() => {
    if (route.view === 'overview') {
      void loadOverview(overview !== null);
    } else if (route.view === 'runs') {
      void loadRuns(runFilter, runs.length > 0);
    } else if (route.view === 'run-detail') {
      if (runDetail?.run.id !== route.runId) {
        setRunDetail(null);
        void loadDetail(route.runId, false);
      } else {
        void loadDetail(route.runId, true);
      }
    } else if (route.view === 'policies' || route.view === 'repositories') {
      void loadPoliciesAndRepos(policies.length > 0 || repositories.length > 0 || clusters.length > 0);
    } else if (route.view === 'catalog') {
      void loadCatalog(false, catalogData !== null);
    } else if (route.view === 'learning') {
      void loadLearning(learningFilter, learningData !== null);
    } else if (route.view === 'fleet' && whoami?.fleetRole === 'hub') {
      void loadFleet(fleetFilter, fleetClusters.length > 0 || fleetRuns.length > 0);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [route, runFilter, learningFilter, fleetFilter, whoami?.fleetRole]);

  const refreshTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (refreshTimerRef.current !== null) {
        window.clearTimeout(refreshTimerRef.current);
      }
    };
  }, []);

  const handleSSEEvent = useCallback(
    (ev: RunEvent) => {
      if (refreshTimerRef.current !== null) {
        window.clearTimeout(refreshTimerRef.current);
      }
      refreshTimerRef.current = window.setTimeout(() => {
        if (route.view === 'overview') {
          void loadOverview(true);
        } else if (route.view === 'runs' && autoRefresh) {
          void loadRuns(runFilter, true);
        } else if (route.view === 'run-detail' && ev.runId === route.runId) {
          void loadDetail(route.runId, true);
        }
      }, 220);
    },
    [route, autoRefresh, runFilter, loadOverview, loadRuns, loadDetail],
  );

  const sse = useLiveEvents(handleSSEEvent);

  const knownPolicies = useMemo(() => {
    const names = new Set<string>();
    for (const p of overview?.policies ?? []) names.add(p.policyName);
    for (const p of policies) names.add(p.name);
    for (const r of runs) names.add(r.policyName);
    return Array.from(names).sort();
  }, [overview?.policies, policies, runs]);

  const railPolicies = useMemo(() => {
    const suspendedMap = new Map<string, boolean>();
    const configuredMap = new Map<string, boolean>();
    for (const p of overview?.policies ?? []) {
      if (p.configured !== undefined) configuredMap.set(p.policyName, p.configured);
      if (p.suspended) suspendedMap.set(p.policyName, true);
    }
    for (const p of policies) {
      configuredMap.set(p.name, true);
      suspendedMap.set(p.name, Boolean(p.spec.suspended));
    }

    const summaryMap = new Map<string, { lastPhase?: string; activeRuns: number }>();
    for (const p of overview?.policies ?? []) {
      summaryMap.set(p.policyName, { lastPhase: p.lastPhase, activeRuns: p.activeRuns });
    }

    const activeNames = new Set<string>();
    for (const p of overview?.policies ?? []) {
      if (p.configured !== false) activeNames.add(p.policyName);
    }
    for (const p of policies) activeNames.add(p.name);

    return Array.from(activeNames)
      .sort()
      .map((name) => {
        const sum = summaryMap.get(name);
        const suspended = suspendedMap.get(name) ?? false;
        let tone: StatusTone = 'neutral';
        if (suspended) {
          tone = 'neutral';
        } else if (sum?.activeRuns && sum.activeRuns > 0) {
          tone = 'accent';
        } else if (sum?.lastPhase) {
          tone = phaseTone(sum.lastPhase);
        }
        return {
          name,
          tone,
          title: suspended ? 'Suspended' : sum?.lastPhase || 'Idle',
        };
      });
  }, [overview?.policies, policies]);

  const openRunDetail = useCallback(
    (runId: string) => {
      navigate(`/runs/${encodeURIComponent(runId)}`);
    },
    [navigate],
  );

  const filterByPolicy = useCallback(
    (policyName: string) => {
      setRunFilter({ policy: policyName });
      navigate(`/runs?policy=${encodeURIComponent(policyName)}`);
    },
    [navigate],
  );

  const uiReadOnly = Boolean(whoami?.uiReadOnly);
  const isFleetHub = whoami?.fleetRole === 'hub';

  const openTriggerModal = useCallback(
    (opts?: { policyName?: string; namespace?: string; dryRun?: boolean }) => {
      if (uiReadOnly) return;
      setTriggerModal({
        open: true,
        policyName: opts?.policyName,
        namespace: opts?.namespace,
        dryRun: opts?.dryRun ?? true,
      });
      if (policies.length === 0 && !crLoading) {
        void loadPoliciesAndRepos(false);
      }
    },
    [uiReadOnly, policies.length, crLoading, loadPoliciesAndRepos],
  );

  const handleChangePoliciesTab = useCallback((nextTab: PoliciesTab) => {
    setPoliciesTab(nextTab);
    const nextPath =
      nextTab === 'actionprofiles'
        ? '/policies?tab=actionprofiles'
        : nextTab === 'toolprofiles'
          ? '/policies?tab=toolprofiles'
          : nextTab === 'clusters'
            ? '/policies?tab=clusters'
            : '/policies';
    if (window.location.pathname + window.location.search !== nextPath) {
      window.history.replaceState(null, '', nextPath);
    }
  }, []);

  const handleProposeLearning = useCallback(
    async (namespace: string, repo: string) => {
      const result = await proposeLearningRules({
        namespace: namespace || undefined,
        repo,
      });
      if (result.outcome === 'created') {
        const prLabel = result.proposal.prNumber ? `PR #${result.proposal.prNumber}` : 'rules PR';
        pushToast('success', 'Rules PR opened', `${repo} (${prLabel})`);
        void loadLearning(learningFilter, true);
      } else {
        pushToast('info', 'No rules PR opened', result.reason);
      }
      return result;
    },
    [learningFilter, loadLearning, pushToast],
  );

  const handleConfirmPause = useCallback(
    async (reason: string) => {
      if (uiReadOnly || pauseSubmitting) return;
      setPauseSubmitting(true);
      setPauseError(null);
      try {
        const next = await setSystemPause({ paused: true, reason: reason || undefined });
        setPauseState(next);
        setPauseModalOpen(false);
        pushToast('warning', 'Automation paused', next.reason || 'Global kill switch enabled');
      } catch (err) {
        const msg = err instanceof Error ? err.message : 'Failed to pause automation';
        setPauseError(msg);
      } finally {
        setPauseSubmitting(false);
      }
    },
    [uiReadOnly, pauseSubmitting, pushToast],
  );

  const handleResumeAutomation = useCallback(async () => {
    if (uiReadOnly || pauseSubmitting) return;
    setPauseSubmitting(true);
    try {
      const next = await setSystemPause({ paused: false });
      setPauseState(next);
      pushToast('success', 'Automation resumed', 'Global kill switch cleared');
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to resume automation';
      pushToast('error', 'Resume failed', msg);
    } finally {
      setPauseSubmitting(false);
    }
  }, [uiReadOnly, pauseSubmitting, pushToast]);

  const openApiModal = useCallback(() => {
    setApiModalOpen(true);
    if (policies.length === 0 && !crLoading) {
      void loadPoliciesAndRepos(false);
    }
  }, [policies.length, crLoading, loadPoliciesAndRepos]);

  const handleRunStarted = useCallback(
    (res: TriggerRunResponse) => {
      setTriggerModal((prev) => ({ ...prev, open: false }));
      pushToast(
        'success',
        res.dryRun ? `Dry run started for ${res.policyName}` : `Live run started for ${res.policyName}`,
        res.name,
      );
      navigate(`/runs/${encodeURIComponent(res.runId)}`);
    },
    [navigate, pushToast],
  );

  const handleCancelRun = useCallback(
    async (runId: string) => {
      try {
        const res = await cancelRun(runId);
        pushToast(
          'warning',
          res.phase === 'Cancelled' ? 'Run cancelled' : 'Cancellation requested',
          runId,
        );
        if (route.view === 'run-detail' && route.runId === runId) {
          void loadDetail(runId, true);
        } else if (route.view === 'runs') {
          void loadRuns(runFilter, true);
        } else if (route.view === 'overview') {
          void loadOverview(true);
        }
      } catch (err) {
        const msg = err instanceof Error ? err.message : 'Failed to cancel run';
        pushToast('error', 'Cancel failed', msg);
      }
    },
    [route, runFilter, loadDetail, loadRuns, loadOverview, pushToast],
  );

  const handleApproveRun = useCallback(
    async (runId: string, comment: string): Promise<ApprovalDecisionResponse> => {
      try {
        const res = await approveRun(runId, {
          actor: whoami?.authenticated ? undefined : 'gui',
          comment: comment || undefined,
        });
        if (res.pendingQuorum) {
          const votes = res.approvals?.length ?? 1;
          const req = Math.max(1, res.requiredApprovals ?? 2);
          pushToast(
            'info',
            'Approval vote recorded',
            `${votes}/${req} approvals collected. Waiting for quorum.`,
          );
        } else {
          pushToast('success', 'Approval recorded', 'Resuming from checkpoint to open PR');
        }
        void loadDetail(runId, true);
        return res;
      } catch (err) {
        const classified = classifyApprovalError(err);
        pushToast(classified.tone === 'warn' ? 'warning' : 'error', classified.title, classified.message);
        if (classified.shouldRefresh) {
          void loadDetail(runId, true);
        }
        throw err;
      }
    },
    [whoami?.authenticated, loadDetail, pushToast],
  );

  const handleRejectRun = useCallback(
    async (runId: string, comment: string): Promise<ApprovalDecisionResponse> => {
      try {
        const res = await rejectRun(runId, {
          actor: whoami?.authenticated ? undefined : 'gui',
          comment: comment || undefined,
        });
        pushToast('warning', 'Run rejected', 'Feedback recorded for future runs');
        void loadDetail(runId, true);
        return res;
      } catch (err) {
        const classified = classifyApprovalError(err);
        pushToast(classified.tone === 'warn' ? 'warning' : 'error', classified.title, classified.message);
        if (classified.shouldRefresh) {
          void loadDetail(runId, true);
        }
        throw err;
      }
    },
    [whoami?.authenticated, loadDetail, pushToast],
  );

  const handleApproveFleetRun = useCallback(
    async (clusterId: string, runId: string, comment: string): Promise<FleetCommand> => {
      try {
        const cmd = await approveFleetRun(clusterId, runId, {
          comment: comment || undefined,
        });
        pushToast(
          'success',
          'Remote approval queued',
          `${clusterId} (${cmd.id.slice(0, 8)})`,
        );
        return cmd;
      } catch (err) {
        const classified = classifyApprovalError(err);
        pushToast(classified.tone === 'warn' ? 'warning' : 'error', classified.title, classified.message);
        throw err;
      }
    },
    [pushToast],
  );

  const handleRejectFleetRun = useCallback(
    async (clusterId: string, runId: string, comment: string): Promise<FleetCommand> => {
      try {
        const cmd = await rejectFleetRun(clusterId, runId, {
          comment: comment || undefined,
        });
        pushToast(
          'warning',
          'Remote rejection queued',
          `${clusterId} (${cmd.id.slice(0, 8)})`,
        );
        return cmd;
      } catch (err) {
        const classified = classifyApprovalError(err);
        pushToast(classified.tone === 'warn' ? 'warning' : 'error', classified.title, classified.message);
        throw err;
      }
    },
    [pushToast],
  );

  const versionText = health?.version ? `v${health.version.replace(/^v/, '')}` : '';
  const sseTone: StatusTone =
    sse.status === 'live' ? 'pass' : sse.status === 'reconnecting' ? 'wait' : 'neutral';
  const sseLabel =
    sse.status === 'live'
      ? 'SSE live'
      : sse.status === 'reconnecting'
        ? 'SSE reconnecting'
        : 'SSE connecting';

  const activeRunsCount = overview?.activeRuns ?? 0;
  const runsBackHref = buildRunsPath(runFilter);

  return (
    <div className="app-shell">
      <a href="#main-content" className="skip-link">
        Skip to main content
      </a>

      <header className="band">
        <div className="band-left">
          <a
            href="/"
            className="brand"
            onClick={(e) => {
              if (isPlainLeftClick(e)) {
                e.preventDefault();
                navigate('/');
              }
            }}
          >
            <span className="mark" aria-hidden="true">
              <svg width="22" height="22" viewBox="0 0 32 32" fill="none">
                <rect width="32" height="32" rx="7" fill="#2563EB" />
                <path d="M14 11h6l-2 2h-4v-2ZM14 19h4l-2 2h-2v-2Z" fill="#1D4ED8" />
                <path d="M10 25V11l4-4h10l-4 4h-6v14h-4Z" fill="#FFFFFF" />
                <path d="M8 15h14l-4 4H8v-4Z" fill="#FFFFFF" />
              </svg>
            </span>
            <span>faber</span>
          </a>
          {versionText && <span className="band-version mono meta">{versionText}</span>}
        </div>

        <div className="band-actions">
          {uiReadOnly && (
            <span
              className="band-readonly"
              role="status"
              title="Web GUI mutations are disabled on this server"
            >
              <IconLock size={12} className="icon-xs" />
              <span className="label-desktop">Read-only mode</span>
              <span className="label-phone">Read-only</span>
            </span>
          )}
          {whoami?.authenticated && whoami.subject && (
            <span
              className="band-user mono"
              title={`${whoami.subject} (${whoami.trustedProxy ? 'trusted-proxy' : whoami.authMode})`}
            >
              <IconUser size={12} className="icon-xs" />
              <span className="truncate">{whoami.subject}</span>
            </span>
          )}
          {!uiReadOnly && !pauseState?.paused && (
            <button
              type="button"
              className="btn quiet sm"
              aria-label="Pause automation"
              onClick={() => {
                setPauseError(null);
                setPauseModalOpen(true);
              }}
              title="Pause all remediation actions globally"
            >
              <IconPause size={12} className="icon-xs" />
              <span className="label-desktop">Pause</span>
            </button>
          )}
          <button type="button" className="btn quiet sm" onClick={openApiModal}>
            <span className="label-desktop">API &amp; MCP</span>
            <span className="label-phone">API</span>
          </button>
          {!uiReadOnly && (
            <button
              type="button"
              className="btn primary sm"
              onClick={() => openTriggerModal({ dryRun: true })}
            >
              <span className="label-desktop">Run policy</span>
              <span className="label-phone">Run</span>
            </button>
          )}
          <button
            type="button"
            className="btn iconbtn theme-toggle"
            onClick={toggleTheme}
            aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
            title={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
          >
            {theme === 'dark' ? <IconSun size={15} /> : <IconMoon size={15} />}
          </button>
        </div>
      </header>

      {pauseState?.paused && (
        <div className="kill-switch-banner" role="status" aria-live="polite">
          <div className="kill-switch-inner">
            <div className="kill-switch-copy">
              <span className="kill-switch-pill">
                <IconPause size={12} className="icon-xs" />
                <span>Automation paused</span>
              </span>
              <span className="kill-switch-detail">
                Paused by <strong className="mono">{pauseState.actor || 'operator'}</strong>
                {pauseState.reason ? ` for: ${pauseState.reason}` : ''}
                {pauseState.updatedAt && (
                  <>
                    {' '}
                    <time
                      dateTime={pauseState.updatedAt}
                      title={formatTimestamp(pauseState.updatedAt)}
                      className="kill-switch-time mono"
                    >
                      ({formatRelativeTime(pauseState.updatedAt)})
                    </time>
                  </>
                )}
              </span>
            </div>
            {!uiReadOnly && (
              <button
                type="button"
                className="btn sm kill-switch-resume"
                onClick={() => void handleResumeAutomation()}
                disabled={pauseSubmitting}
              >
                <IconPlay size={12} className="icon-xs" />
                <span>{pauseSubmitting ? 'Resuming' : 'Resume'}</span>
              </button>
            )}
          </div>
        </div>
      )}

      <div className="shell-body">
        <aside className="rail" aria-label="Workspace sidebar">
          <nav aria-label="Primary navigation">
            <a
              href="/"
              className="navitem"
              aria-current={route.view === 'overview' ? 'page' : undefined}
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  navigate('/');
                }
              }}
            >
              <span className="navitem-label">
                <IconOverview size={15} />
                <span>Overview</span>
              </span>
            </a>
            <a
              href="/runs"
              className="navitem"
              aria-current={
                route.view === 'runs' || route.view === 'run-detail' ? 'page' : undefined
              }
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  setRunFilter({});
                  navigate('/runs');
                }
              }}
            >
              <span className="navitem-label">
                <IconRuns size={15} />
                <span>Runs</span>
              </span>
              {activeRunsCount > 0 && <span className="count">{activeRunsCount}</span>}
            </a>
            {isFleetHub && (
              <a
                href="/fleet"
                className="navitem"
                aria-current={route.view === 'fleet' ? 'page' : undefined}
                onClick={(e) => {
                  if (isPlainLeftClick(e)) {
                    e.preventDefault();
                    navigate('/fleet');
                  }
                }}
              >
                <span className="navitem-label">
                  <IconFleet size={15} />
                  <span>Fleet</span>
                </span>
                {fleetClusters.length > 0 && (
                  <span className="count">{fleetClusters.length}</span>
                )}
              </a>
            )}
            <a
              href="/policies"
              className="navitem"
              aria-current={route.view === 'policies' ? 'page' : undefined}
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  navigate('/policies');
                }
              }}
            >
              <span className="navitem-label">
                <IconPolicies size={15} />
                <span>Policies</span>
              </span>
            </a>
            <a
              href="/catalog"
              className="navitem"
              aria-current={route.view === 'catalog' ? 'page' : undefined}
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  navigate('/catalog');
                }
              }}
            >
              <span className="navitem-label">
                <IconCatalog size={15} />
                <span>Catalog</span>
              </span>
              {catalogData && catalogData.count > 0 && (
                <span className="count">{catalogData.count}</span>
              )}
            </a>
            <a
              href="/learning"
              className="navitem"
              aria-current={route.view === 'learning' ? 'page' : undefined}
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  navigate('/learning');
                }
              }}
            >
              <span className="navitem-label">
                <IconLearning size={15} />
                <span>Learning</span>
              </span>
            </a>
            <a
              href="/repositories"
              className="navitem"
              aria-current={route.view === 'repositories' ? 'page' : undefined}
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  navigate('/repositories');
                }
              }}
            >
              <span className="navitem-label">
                <IconRepos size={15} />
                <span>Repositories</span>
              </span>
            </a>
          </nav>

          {railPolicies.length > 0 && (
            <section className="rail-section" aria-label="Pinned policies">
              <div className="rail-heading">Policies</div>
              {railPolicies.map((pol) => {
                const isSelected = route.view === 'runs' && runFilter.policy === pol.name;
                return (
                  <a
                    key={pol.name}
                    href={`/runs?policy=${encodeURIComponent(pol.name)}`}
                    className="navitem"
                    aria-current={isSelected ? 'page' : undefined}
                    onClick={(e) => {
                      if (isPlainLeftClick(e)) {
                        e.preventDefault();
                        filterByPolicy(pol.name);
                      }
                    }}
                    title={`${pol.name} (${pol.title})`}
                  >
                    <span className="truncate">{pol.name}</span>
                    <StatusDot tone={pol.tone} />
                    <span className="sr-only"> ({pol.title})</span>
                  </a>
                );
              })}
            </section>
          )}

          <div className="rail-foot">
            <div className="rail-status">
              <StatusDot tone={sseTone} />
              <span className="meta">
                {sseLabel}
                {sse.eventCount > 0 ? ` (${sse.eventCount})` : ''}
              </span>
            </div>
            {versionText && <div className="meta mono">{versionText}</div>}
          </div>
        </aside>

        <main
          id="main-content"
          tabIndex={-1}
          className={`main-pane ${
            route.view === 'run-detail' ||
            route.view === 'runs' ||
            route.view === 'fleet' ||
            route.view === 'catalog'
              ? 'main-pane-wide'
              : ''
          }`}
        >
          <div className="main-inner">
            {route.view === 'overview' && (
              <OverviewView
                overview={overview}
                scorecard={scorecard}
                recentRuns={recentRuns}
                loading={overviewLoading}
                refreshing={overviewRefreshing}
                error={overviewError}
                uiReadOnly={uiReadOnly}
                onRefresh={() => void loadOverview(overview !== null)}
                onSelectRun={openRunDetail}
                onFilterPolicy={filterByPolicy}
                onTriggerPolicy={(policyName) => openTriggerModal({ policyName, dryRun: true })}
                onNavigateRuns={() => {
                  setRunFilter({});
                  navigate('/runs');
                }}
                onNavigatePolicies={() => navigate('/policies')}
                onNavigateActionProfiles={() => navigate('/policies?tab=actionprofiles')}
              />
            )}

            {route.view === 'runs' && (
              <RunsExplorerView
                runs={runs}
                knownPolicies={knownPolicies}
                filter={runFilter}
                loading={runsLoading}
                refreshing={runsRefreshing}
                error={runsError}
                autoRefresh={autoRefresh}
                uiReadOnly={uiReadOnly}
                onToggleAutoRefresh={() => setAutoRefresh((v) => !v)}
                onChangeFilter={handleChangeRunFilter}
                onResetFilter={() => {
                  handleChangeRunFilter({});
                }}
                onRefresh={() => void loadRuns(runFilter, runs.length > 0)}
                onSelectRun={openRunDetail}
                onCancelRun={handleCancelRun}
              />
            )}

            {route.view === 'run-detail' && (
              <RunDetailView
                detail={runDetail}
                whoami={whoami}
                loading={detailLoading}
                refreshing={detailRefreshing}
                error={detailError}
                uiReadOnly={uiReadOnly}
                backHref={runsBackHref}
                onBack={() => navigate(runsBackHref)}
                onRefresh={() => void loadDetail(route.runId, runDetail !== null)}
                onCancelRun={handleCancelRun}
                onApproveRun={handleApproveRun}
                onRejectRun={handleRejectRun}
                onCopied={handleCopied}
              />
            )}

            {route.view === 'fleet' && (
              <FleetView
                fleetRole={whoami?.fleetRole}
                clusters={fleetClusters}
                runs={fleetRuns}
                filter={fleetFilter}
                loading={fleetLoading}
                refreshing={fleetRefreshing}
                error={fleetError}
                uiReadOnly={uiReadOnly}
                onChangeFilter={handleChangeFleetFilter}
                onResetFilter={() => handleChangeFleetFilter({})}
                onRefresh={() =>
                  void loadFleet(fleetFilter, fleetClusters.length > 0 || fleetRuns.length > 0)
                }
                onApproveRun={handleApproveFleetRun}
                onRejectRun={handleRejectFleetRun}
                onCopied={handleCopied}
              />
            )}

            {route.view === 'policies' && (
              <PoliciesView
                policies={policies}
                actionProfiles={actionProfiles}
                toolProfiles={toolProfiles}
                clusters={clusters}
                activeTab={policiesTab}
                loading={crLoading}
                refreshing={crRefreshing}
                error={crError}
                uiReadOnly={uiReadOnly}
                onChangeTab={handleChangePoliciesTab}
                onFilterRunsByPolicy={filterByPolicy}
                onTriggerPolicy={(policyName, namespace, dryRun) =>
                  openTriggerModal({ policyName, namespace, dryRun })
                }
                onOpenCatalog={() => setCatalogModalOpen(true)}
                onRefresh={() =>
                  void loadPoliciesAndRepos(
                    policies.length > 0 || repositories.length > 0 || clusters.length > 0,
                  )
                }
                onCopied={handleCopied}
              />
            )}

            {route.view === 'catalog' && (
              <CatalogView
                data={catalogData}
                whoamiCatalogSources={whoami?.catalogSources}
                defaultNamespace={whoami?.watchNamespaces?.[0]}
                filter={catalogFilter}
                loading={catalogLoading}
                refreshing={catalogRefreshing}
                error={catalogError}
                onChangeFilter={handleChangeCatalogFilter}
                onRefresh={(forceSync) => void loadCatalog(forceSync, catalogData !== null)}
                onCopied={handleCopied}
              />
            )}

            {route.view === 'learning' && (
              <LearningView
                data={learningData}
                whoamiLearningEnabled={whoami?.learningEnabled}
                repositories={repositories}
                filter={learningFilter}
                loading={learningLoading}
                refreshing={learningRefreshing}
                error={learningError}
                uiReadOnly={uiReadOnly}
                onChangeFilter={handleChangeLearningFilter}
                onRefresh={() => void loadLearning(learningFilter, learningData !== null)}
                onSelectRun={openRunDetail}
                onProposeRules={handleProposeLearning}
                onCopied={handleCopied}
              />
            )}

            {route.view === 'repositories' && (
              <RepositoriesView
                repositories={repositories}
                loading={crLoading}
                refreshing={crRefreshing}
                error={crError}
                onRefresh={() =>
                  void loadPoliciesAndRepos(policies.length > 0 || repositories.length > 0)
                }
                onCopied={handleCopied}
              />
            )}
          </div>
        </main>
      </div>

      {/* Mobile bottom tab bar */}
      <nav
        className={`phone-nav ${isFleetHub ? 'phone-nav-7' : 'phone-nav-6'}`}
        aria-label="Mobile navigation"
      >
        <a
          href="/"
          className="phone-nav-item"
          aria-current={route.view === 'overview' ? 'page' : undefined}
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              navigate('/');
            }
          }}
        >
          <IconOverview size={18} />
          <span>Overview</span>
        </a>
        <a
          href="/runs"
          className="phone-nav-item"
          aria-current={route.view === 'runs' || route.view === 'run-detail' ? 'page' : undefined}
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              setRunFilter({});
              navigate('/runs');
            }
          }}
        >
          <IconRuns size={18} />
          <span>Runs</span>
        </a>
        {isFleetHub && (
          <a
            href="/fleet"
            className="phone-nav-item"
            aria-current={route.view === 'fleet' ? 'page' : undefined}
            onClick={(e) => {
              if (isPlainLeftClick(e)) {
                e.preventDefault();
                navigate('/fleet');
              }
            }}
          >
            <IconFleet size={18} />
            <span>Fleet</span>
          </a>
        )}
        <a
          href="/policies"
          className="phone-nav-item"
          aria-current={route.view === 'policies' ? 'page' : undefined}
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              navigate('/policies');
            }
          }}
        >
          <IconPolicies size={18} />
          <span>Policies</span>
        </a>
        <a
          href="/catalog"
          className="phone-nav-item"
          aria-current={route.view === 'catalog' ? 'page' : undefined}
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              navigate('/catalog');
            }
          }}
        >
          <IconCatalog size={18} />
          <span>Catalog</span>
        </a>
        <a
          href="/learning"
          className="phone-nav-item"
          aria-current={route.view === 'learning' ? 'page' : undefined}
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              navigate('/learning');
            }
          }}
        >
          <IconLearning size={18} />
          <span>Learning</span>
        </a>
        <a
          href="/repositories"
          className="phone-nav-item"
          aria-current={route.view === 'repositories' ? 'page' : undefined}
          onClick={(e) => {
            if (isPlainLeftClick(e)) {
              e.preventDefault();
              navigate('/repositories');
            }
          }}
        >
          <IconRepos size={18} />
          <span>Repos</span>
        </a>
      </nav>

      <TriggerRunModal
        open={!uiReadOnly && triggerModal.open}
        policies={policies}
        policiesLoading={crLoading}
        policiesError={crError}
        onRetryPolicies={() => void loadPoliciesAndRepos(false)}
        initialPolicyName={triggerModal.policyName}
        initialNamespace={triggerModal.namespace}
        initialDryRun={triggerModal.dryRun}
        onClose={() => setTriggerModal((prev) => ({ ...prev, open: false }))}
        onStarted={handleRunStarted}
      />

      <SystemPauseModal
        open={!uiReadOnly && pauseModalOpen}
        submitting={pauseSubmitting}
        error={pauseError}
        onClose={() => {
          setPauseError(null);
          setPauseModalOpen(false);
        }}
        onConfirmPause={handleConfirmPause}
      />

      <ApiMcpModal
        open={apiModalOpen}
        policies={policies}
        onClose={() => setApiModalOpen(false)}
        onCopied={handleCopied}
      />

      <PolicyCatalogModal
        open={catalogModalOpen}
        defaultNamespace={whoami?.watchNamespaces?.[0]}
        onClose={() => setCatalogModalOpen(false)}
        onNavigateCatalog={(path) => {
          setCatalogModalOpen(false);
          navigate(path);
        }}
        onCopied={handleCopied}
      />

      <ToastStack toasts={toasts} onDismiss={dismissToast} />
    </div>
  );
}
