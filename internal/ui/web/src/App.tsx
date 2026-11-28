import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  cancelRun,
  fetchHealth,
  fetchOverview,
  fetchPolicies,
  fetchRepositories,
  fetchRunDetail,
  fetchRuns,
  type RunQuery,
} from './api';
import { OverviewView } from './components/OverviewView';
import { PoliciesBrowserView } from './components/PoliciesBrowserView';
import { RunDetailView } from './components/RunDetailView';
import { RunsExplorerView } from './components/RunsExplorerView';
import { ToastStack } from './components/ToastStack';
import { TriggerRunModal } from './components/TriggerRunModal';
import { useLiveEvents } from './hooks/useLiveEvents';
import type {
  HealthResponse,
  OverviewStats,
  PolicyView,
  RepositoryView,
  Run,
  RunDetailResponse,
  RunEvent,
  ToastItem,
  ToastTone,
  TriggerRunResponse,
} from './types';

type Route =
  | { view: 'overview' }
  | { view: 'runs' }
  | { view: 'run-detail'; runId: string }
  | { view: 'policies' };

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
  if (clean === '/policies' || clean === '/repositories') return { view: 'policies' };
  return { view: 'overview' };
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
  const [route, setRoute] = useState<Route>(() => parseLocation(window.location.pathname));
  const [health, setHealth] = useState<HealthResponse | null>(null);

  const [overview, setOverview] = useState<OverviewStats | null>(null);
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
  const [repositories, setRepositories] = useState<RepositoryView[]>([]);
  const [crLoading, setCrLoading] = useState(false);
  const [crRefreshing, setCrRefreshing] = useState(false);
  const [crError, setCrError] = useState<string | null>(null);

  const [triggerModal, setTriggerModal] = useState<TriggerModalState>({
    open: false,
    dryRun: true,
  });

  const [toasts, setToasts] = useState<ToastItem[]>([]);
  const toastSeqRef = useRef(0);

  const dismissToast = useCallback((id: string) => {
    setToasts((prev) => prev.filter((t) => t.id !== id));
  }, []);

  const pushToast = useCallback(
    (tone: ToastTone, title: string, detail?: string) => {
      toastSeqRef.current += 1;
      const id = `toast-${toastSeqRef.current}`;
      setToasts((prev) => [...prev.slice(-3), { id, tone, title, detail }]);
      window.setTimeout(() => {
        setToasts((prev) => prev.filter((t) => t.id !== id));
      }, 4500);
    },
    [],
  );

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
    setRoute(parseLocation(path.split('?')[0]));
  }, []);

  useEffect(() => {
    const onPopState = () => {
      setRoute(parseLocation(window.location.pathname));
    };
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    fetchHealth(controller.signal)
      .then(setHealth)
      .catch(() => {
        // non-fatal header metadata
      });
    return () => controller.abort();
  }, []);

  const loadOverview = useCallback(async (background = false) => {
    if (background) {
      setOverviewRefreshing(true);
    } else {
      setOverviewLoading(true);
    }
    setOverviewError(null);
    try {
      const [stats, recent] = await Promise.all([
        fetchOverview(),
        fetchRuns({ limit: 12 }),
      ]);
      setOverview(stats);
      setRecentRuns(recent.items);
    } catch (err) {
      setOverviewError(err instanceof Error ? err.message : 'Failed to load overview');
    } finally {
      setOverviewLoading(false);
      setOverviewRefreshing(false);
    }
  }, []);

  const loadRuns = useCallback(async (q: RunQuery, background = false) => {
    if (background) {
      setRunsRefreshing(true);
    } else {
      setRunsLoading(true);
    }
    setRunsError(null);
    try {
      const res = await fetchRuns({ ...q, limit: 100 });
      setRuns(res.items);
    } catch (err) {
      setRunsError(err instanceof Error ? err.message : 'Failed to load runs');
    } finally {
      setRunsLoading(false);
      setRunsRefreshing(false);
    }
  }, []);

  const loadDetail = useCallback(async (runId: string, background = false) => {
    if (background) {
      setDetailRefreshing(true);
    } else {
      setDetailLoading(true);
    }
    setDetailError(null);
    try {
      const res = await fetchRunDetail(runId);
      setRunDetail(res);
    } catch (err) {
      setDetailError(err instanceof Error ? err.message : 'Failed to load run detail');
    } finally {
      setDetailLoading(false);
      setDetailRefreshing(false);
    }
  }, []);

  const loadPoliciesAndRepos = useCallback(async (background = false) => {
    if (background) {
      setCrRefreshing(true);
    } else {
      setCrLoading(true);
    }
    setCrError(null);
    try {
      const [polRes, repoRes] = await Promise.all([fetchPolicies(), fetchRepositories()]);
      setPolicies(polRes.items);
      setRepositories(repoRes.items);
    } catch (err) {
      setCrError(err instanceof Error ? err.message : 'Failed to load cluster CRs');
    } finally {
      setCrLoading(false);
      setCrRefreshing(false);
    }
  }, []);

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
    } else if (route.view === 'policies') {
      void loadPoliciesAndRepos(policies.length > 0 || repositories.length > 0);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [route, runFilter]);

  const refreshTimerRef = useRef<number | null>(null);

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

  const openTriggerModal = useCallback(
    (opts?: { policyName?: string; namespace?: string; dryRun?: boolean }) => {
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
    [policies.length, crLoading, loadPoliciesAndRepos],
  );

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

  return (
    <div className="app-shell">
      <header className="topbar">
        <div className="topbar-inner">
          <div className="brand-group">
            <button type="button" className="brand-btn" onClick={() => navigate('/')}>
              <span className="brand-mark">f</span>
              <span className="brand-name">faber</span>
            </button>
            <span className="badge badge-slate mono">
              {health?.version ? `v${health.version.replace(/^v/, '')}` : 'control plane'}
            </span>
          </div>

          <nav className="topnav" aria-label="Main navigation">
            <button
              type="button"
              className={`nav-btn ${route.view === 'overview' ? 'active' : ''}`}
              onClick={() => navigate('/')}
            >
              Overview
            </button>
            <button
              type="button"
              className={`nav-btn ${
                route.view === 'runs' || route.view === 'run-detail' ? 'active' : ''
              }`}
              onClick={() => navigate('/runs')}
            >
              Runs
            </button>
            <button
              type="button"
              className={`nav-btn ${route.view === 'policies' ? 'active' : ''}`}
              onClick={() => navigate('/policies')}
            >
              Policies &amp; Repos
            </button>
          </nav>

          <div className="topbar-actions">
            <button
              type="button"
              className="btn btn-primary btn-xs"
              onClick={() => openTriggerModal({ dryRun: true })}
            >
              Run Policy
            </button>
            <div className="sse-indicator" title="Live Server-Sent Events stream">
              <span
                className={`sse-dot ${
                  sse.status === 'live'
                    ? 'sse-live'
                    : sse.status === 'reconnecting'
                      ? 'sse-warn'
                      : 'sse-init'
                }`}
              />
              <span className="mono xs">
                SSE {sse.status}
                {sse.eventCount > 0 ? ` (${sse.eventCount})` : ''}
              </span>
            </div>
          </div>
        </div>
      </header>

      <main className="main-container">
        {route.view === 'overview' && (
          <OverviewView
            overview={overview}
            recentRuns={recentRuns}
            loading={overviewLoading}
            refreshing={overviewRefreshing}
            error={overviewError}
            onSelectRun={openRunDetail}
            onFilterPolicy={filterByPolicy}
            onTriggerPolicy={(policyName) => openTriggerModal({ policyName, dryRun: true })}
            onNavigateRuns={() => navigate('/runs')}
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
            onToggleAutoRefresh={() => setAutoRefresh((v) => !v)}
            onChangeFilter={setRunFilter}
            onResetFilter={() => setRunFilter({})}
            onRefresh={() => void loadRuns(runFilter, runs.length > 0)}
            onSelectRun={openRunDetail}
            onCancelRun={handleCancelRun}
          />
        )}

        {route.view === 'run-detail' && (
          <RunDetailView
            detail={runDetail}
            loading={detailLoading}
            refreshing={detailRefreshing}
            error={detailError}
            onBack={() => navigate('/runs')}
            onRefresh={() => void loadDetail(route.runId, runDetail !== null)}
            onCancelRun={handleCancelRun}
            onCopied={handleCopied}
          />
        )}

        {route.view === 'policies' && (
          <PoliciesBrowserView
            policies={policies}
            repositories={repositories}
            loading={crLoading}
            refreshing={crRefreshing}
            error={crError}
            onFilterRunsByPolicy={filterByPolicy}
            onTriggerPolicy={(policyName, namespace, dryRun) =>
              openTriggerModal({ policyName, namespace, dryRun })
            }
            onRefresh={() => void loadPoliciesAndRepos(policies.length > 0 || repositories.length > 0)}
            onCopied={handleCopied}
          />
        )}
      </main>

      <TriggerRunModal
        open={triggerModal.open}
        policies={policies}
        policiesLoading={crLoading}
        initialPolicyName={triggerModal.policyName}
        initialNamespace={triggerModal.namespace}
        initialDryRun={triggerModal.dryRun}
        onClose={() => setTriggerModal((prev) => ({ ...prev, open: false }))}
        onStarted={handleRunStarted}
      />

      <ToastStack toasts={toasts} onDismiss={dismissToast} />
    </div>
  );
}
