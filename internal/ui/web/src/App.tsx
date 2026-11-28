import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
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
import { useLiveEvents } from './hooks/useLiveEvents';
import type {
  HealthResponse,
  OverviewStats,
  PolicyView,
  RepositoryView,
  Run,
  RunDetailResponse,
  RunEvent,
} from './types';

type Route =
  | { view: 'overview' }
  | { view: 'runs' }
  | { view: 'run-detail'; runId: string }
  | { view: 'policies' };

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
  const [overviewError, setOverviewError] = useState<string | null>(null);

  const [runFilter, setRunFilter] = useState<RunQuery>(() => readInitialRunFilter());
  const [runs, setRuns] = useState<Run[]>([]);
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsError, setRunsError] = useState<string | null>(null);
  const [autoRefresh, setAutoRefresh] = useState(true);

  const [runDetail, setRunDetail] = useState<RunDetailResponse | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState<string | null>(null);

  const [policies, setPolicies] = useState<PolicyView[]>([]);
  const [repositories, setRepositories] = useState<RepositoryView[]>([]);
  const [crLoading, setCrLoading] = useState(false);
  const [crError, setCrError] = useState<string | null>(null);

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

  const loadOverview = useCallback(async () => {
    setOverviewLoading(true);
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
    }
  }, []);

  const loadRuns = useCallback(async (q: RunQuery) => {
    setRunsLoading(true);
    setRunsError(null);
    try {
      const res = await fetchRuns({ ...q, limit: 100 });
      setRuns(res.items);
    } catch (err) {
      setRunsError(err instanceof Error ? err.message : 'Failed to load runs');
    } finally {
      setRunsLoading(false);
    }
  }, []);

  const loadDetail = useCallback(async (runId: string) => {
    setDetailLoading(true);
    setDetailError(null);
    try {
      const res = await fetchRunDetail(runId);
      setRunDetail(res);
    } catch (err) {
      setDetailError(err instanceof Error ? err.message : 'Failed to load run detail');
    } finally {
      setDetailLoading(false);
    }
  }, []);

  const loadPoliciesAndRepos = useCallback(async () => {
    setCrLoading(true);
    setCrError(null);
    try {
      const [polRes, repoRes] = await Promise.all([fetchPolicies(), fetchRepositories()]);
      setPolicies(polRes.items);
      setRepositories(repoRes.items);
    } catch (err) {
      setCrError(err instanceof Error ? err.message : 'Failed to load cluster CRs');
    } finally {
      setCrLoading(false);
    }
  }, []);

  useEffect(() => {
    if (route.view === 'overview') {
      void loadOverview();
    } else if (route.view === 'runs') {
      void loadRuns(runFilter);
    } else if (route.view === 'run-detail') {
      setRunDetail(null);
      void loadDetail(route.runId);
    } else if (route.view === 'policies') {
      void loadPoliciesAndRepos();
    }
  }, [route, runFilter, loadOverview, loadRuns, loadDetail, loadPoliciesAndRepos]);

  const refreshTimerRef = useRef<number | null>(null);

  const handleSSEEvent = useCallback(
    (ev: RunEvent) => {
      if (refreshTimerRef.current !== null) {
        window.clearTimeout(refreshTimerRef.current);
      }
      refreshTimerRef.current = window.setTimeout(() => {
        if (route.view === 'overview') {
          void loadOverview();
        } else if (route.view === 'runs' && autoRefresh) {
          void loadRuns(runFilter);
        } else if (route.view === 'run-detail' && ev.runId === route.runId) {
          void loadDetail(route.runId);
        }
      }, 250);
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
      </header>

      <main className="main-container">
        {route.view === 'overview' && (
          <OverviewView
            overview={overview}
            recentRuns={recentRuns}
            loading={overviewLoading}
            error={overviewError}
            onSelectRun={openRunDetail}
            onFilterPolicy={filterByPolicy}
            onNavigateRuns={() => navigate('/runs')}
          />
        )}

        {route.view === 'runs' && (
          <RunsExplorerView
            runs={runs}
            knownPolicies={knownPolicies}
            filter={runFilter}
            loading={runsLoading}
            error={runsError}
            autoRefresh={autoRefresh}
            onToggleAutoRefresh={() => setAutoRefresh((v) => !v)}
            onChangeFilter={setRunFilter}
            onResetFilter={() => setRunFilter({})}
            onRefresh={() => void loadRuns(runFilter)}
            onSelectRun={openRunDetail}
          />
        )}

        {route.view === 'run-detail' && (
          <RunDetailView
            detail={runDetail}
            loading={detailLoading}
            error={detailError}
            onBack={() => navigate('/runs')}
            onRefresh={() => void loadDetail(route.runId)}
          />
        )}

        {route.view === 'policies' && (
          <PoliciesBrowserView
            policies={policies}
            repositories={repositories}
            loading={crLoading}
            error={crError}
            onFilterRunsByPolicy={filterByPolicy}
            onRefresh={() => void loadPoliciesAndRepos()}
          />
        )}
      </main>
    </div>
  );
}
