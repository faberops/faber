import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  approveRun,
  cancelRun,
  fetchHealth,
  fetchOverview,
  fetchPolicies,
  fetchRepositories,
  fetchRunDetail,
  fetchRuns,
  fetchWhoAmI,
  rejectRun,
  type RunQuery,
} from './api';
import { ApiMcpModal } from './components/ApiMcpModal';
import { phaseTone, StatusDot, type StatusTone } from './components/Badges';
import {
  IconMoon,
  IconOverview,
  IconPolicies,
  IconRepos,
  IconRuns,
  IconSun,
  IconUser,
} from './components/Icons';
import { OverviewView } from './components/OverviewView';
import { PoliciesView } from './components/PoliciesView';
import { RepositoriesView } from './components/RepositoriesView';
import { RunDetailView } from './components/RunDetailView';
import { RunsExplorerView } from './components/RunsExplorerView';
import { ToastStack } from './components/ToastStack';
import { TriggerRunModal } from './components/TriggerRunModal';
import { useLiveEvents } from './hooks/useLiveEvents';
import { useTheme } from './hooks/useTheme';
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
  WhoAmIResponse,
} from './types';

type Route =
  | { view: 'overview' }
  | { view: 'runs' }
  | { view: 'run-detail'; runId: string }
  | { view: 'policies' }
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
  if (clean === '/policies') return { view: 'policies' };
  if (clean === '/repositories') return { view: 'repositories' };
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
  const { resolved: theme, toggleTheme } = useTheme();
  const [route, setRoute] = useState<Route>(() => parseLocation(window.location.pathname));
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [whoami, setWhoami] = useState<WhoAmIResponse | null>(null);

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
  const [apiModalOpen, setApiModalOpen] = useState(false);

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
      setRunFilter(readInitialRunFilter());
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
    fetchWhoAmI(controller.signal)
      .then(setWhoami)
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
      const [stats, recent] = await Promise.all([fetchOverview(), fetchRuns({ limit: 12 })]);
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

  // Keep left rail policy summaries hydrated even when landing on another route.
  useEffect(() => {
    if (!overview && route.view !== 'overview') {
      fetchOverview()
        .then(setOverview)
        .catch(() => {
          // non-fatal rail hydration
        });
    }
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
    async (runId: string, comment: string) => {
      try {
        await approveRun(runId, { actor: 'gui', comment: comment || undefined });
        pushToast('success', 'Approval recorded', 'Resuming from checkpoint to open PR');
        void loadDetail(runId, true);
      } catch (err) {
        const msg = err instanceof Error ? err.message : 'Failed to approve run';
        pushToast('error', 'Approve failed', msg);
      }
    },
    [loadDetail, pushToast],
  );

  const handleRejectRun = useCallback(
    async (runId: string, comment: string) => {
      try {
        await rejectRun(runId, { actor: 'gui', comment: comment || undefined });
        pushToast('warning', 'Run rejected', 'Feedback recorded for future runs');
        void loadDetail(runId, true);
      } catch (err) {
        const msg = err instanceof Error ? err.message : 'Failed to reject run';
        pushToast('error', 'Reject failed', msg);
      }
    },
    [loadDetail, pushToast],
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

  return (
    <div className="app-shell">
      <header className="band">
        <div className="band-left">
          <button type="button" className="brand" onClick={() => navigate('/')}>
            <span className="mark" aria-hidden="true">
              <svg width="22" height="22" viewBox="0 0 32 32" fill="none">
                <rect width="32" height="32" rx="7" fill="#2563EB" />
                <path d="M14 11h6l-2 2h-4v-2ZM14 19h4l-2 2h-2v-2Z" fill="#1D4ED8" />
                <path d="M10 25V11l4-4h10l-4 4h-6v14h-4Z" fill="#FFFFFF" />
                <path d="M8 15h14l-4 4H8v-4Z" fill="#FFFFFF" />
              </svg>
            </span>
            <span>faber</span>
          </button>
          {versionText && <span className="band-version mono meta">{versionText}</span>}
        </div>

        <div className="band-actions">
          {whoami?.authenticated && whoami.subject && (
            <span
              className="band-user mono"
              title={`${whoami.subject} (${whoami.authMode})`}
            >
              <IconUser size={12} className="icon-xs" />
              <span className="truncate">{whoami.subject}</span>
            </span>
          )}
          <button type="button" className="btn quiet sm" onClick={openApiModal}>
            <span className="label-desktop">API &amp; MCP</span>
            <span className="label-phone">API</span>
          </button>
          <button
            type="button"
            className="btn primary sm"
            onClick={() => openTriggerModal({ dryRun: true })}
          >
            <span className="label-desktop">Run policy</span>
            <span className="label-phone">Run</span>
          </button>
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

      <div className="shell-body">
        <aside className="rail" aria-label="Primary navigation">
          <nav>
            <button
              type="button"
              className="navitem"
              aria-current={route.view === 'overview' ? 'page' : undefined}
              onClick={() => navigate('/')}
            >
              <span className="navitem-label">
                <IconOverview size={15} />
                <span>Overview</span>
              </span>
            </button>
            <button
              type="button"
              className="navitem"
              aria-current={
                route.view === 'runs' || route.view === 'run-detail' ? 'page' : undefined
              }
              onClick={() => {
                setRunFilter({});
                navigate('/runs');
              }}
            >
              <span className="navitem-label">
                <IconRuns size={15} />
                <span>Runs</span>
              </span>
              {activeRunsCount > 0 && <span className="count">{activeRunsCount}</span>}
            </button>
            <button
              type="button"
              className="navitem"
              aria-current={route.view === 'policies' ? 'page' : undefined}
              onClick={() => navigate('/policies')}
            >
              <span className="navitem-label">
                <IconPolicies size={15} />
                <span>Policies</span>
              </span>
            </button>
            <button
              type="button"
              className="navitem"
              aria-current={route.view === 'repositories' ? 'page' : undefined}
              onClick={() => navigate('/repositories')}
            >
              <span className="navitem-label">
                <IconRepos size={15} />
                <span>Repositories</span>
              </span>
            </button>
          </nav>

          {railPolicies.length > 0 && (
            <section className="rail-section" aria-label="Pinned policies">
              <div className="rail-heading">Policies</div>
              {railPolicies.map((pol) => {
                const isSelected = route.view === 'runs' && runFilter.policy === pol.name;
                return (
                  <button
                    key={pol.name}
                    type="button"
                    className="navitem"
                    aria-pressed={isSelected || undefined}
                    onClick={() => filterByPolicy(pol.name)}
                    title={`${pol.name} (${pol.title})`}
                  >
                    <span className="truncate">{pol.name}</span>
                    <StatusDot tone={pol.tone} />
                  </button>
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
          className={`main-pane ${
            route.view === 'run-detail' || route.view === 'runs' ? 'main-pane-wide' : ''
          }`}
        >
          <div className="main-inner">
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
                onNavigateRuns={() => {
                  setRunFilter({});
                  navigate('/runs');
                }}
                onNavigatePolicies={() => navigate('/policies')}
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
                onResetFilter={() => {
                  setRunFilter({});
                  navigate('/runs');
                }}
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
                onApproveRun={handleApproveRun}
                onRejectRun={handleRejectRun}
                onCopied={handleCopied}
              />
            )}

            {route.view === 'policies' && (
              <PoliciesView
                policies={policies}
                loading={crLoading}
                refreshing={crRefreshing}
                error={crError}
                onFilterRunsByPolicy={filterByPolicy}
                onTriggerPolicy={(policyName, namespace, dryRun) =>
                  openTriggerModal({ policyName, namespace, dryRun })
                }
                onRefresh={() =>
                  void loadPoliciesAndRepos(policies.length > 0 || repositories.length > 0)
                }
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
      <nav className="phone-nav" aria-label="Mobile navigation">
        <button
          type="button"
          className="phone-nav-item"
          aria-current={route.view === 'overview' ? 'page' : undefined}
          onClick={() => navigate('/')}
        >
          <IconOverview size={18} />
          <span>Overview</span>
        </button>
        <button
          type="button"
          className="phone-nav-item"
          aria-current={route.view === 'runs' || route.view === 'run-detail' ? 'page' : undefined}
          onClick={() => {
            setRunFilter({});
            navigate('/runs');
          }}
        >
          <IconRuns size={18} />
          <span>Runs</span>
        </button>
        <button
          type="button"
          className="phone-nav-item"
          aria-current={route.view === 'policies' ? 'page' : undefined}
          onClick={() => navigate('/policies')}
        >
          <IconPolicies size={18} />
          <span>Policies</span>
        </button>
        <button
          type="button"
          className="phone-nav-item"
          aria-current={route.view === 'repositories' ? 'page' : undefined}
          onClick={() => navigate('/repositories')}
        >
          <IconRepos size={18} />
          <span>Repos</span>
        </button>
      </nav>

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

      <ApiMcpModal
        open={apiModalOpen}
        policies={policies}
        onClose={() => setApiModalOpen(false)}
        onCopied={handleCopied}
      />

      <ToastStack toasts={toasts} onDismiss={dismissToast} />
    </div>
  );
}
