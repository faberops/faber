import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import './styles.css';
import { api, describeAPIError } from './api';
import { App, type Boot } from './App';
import { ErrorBoundary } from './components/ErrorBoundary';
import { commitRoute, parseRoute, type RouteState } from './urlState';
import { preload } from './views/Resources';
import type { Run } from './types';

function pickInitialRun(runs: Run[], route: RouteState): Run | undefined {
  if (route.run) return runs.find((r) => r.id === route.run || r.name === route.run);
  // Below 1024px the inspector is an explicit sheet opened by tapping a row (P2-2).
  if (typeof window !== 'undefined' && window.innerWidth < 1024) return undefined;
  return runs.find((r) => r.phase === 'WaitingApproval') ?? runs[0];
}

// Load Stage 1 shell data before mount; run detail and diff stream in asynchronously.
// If Stage 1 exceeds 2.5s, mount immediately with whatever fields have already settled.
async function loadBoot(): Promise<Boot> {
  const { route, hadLegacyRun } = parseRoute(location.hash, location.search);
  if (hadLegacyRun) {
    commitRoute(route, 'replace', true);
  }

  const boot: Boot = {
    route,
    health: null,
    whoami: null,
    overview: null,
    pause: null,
    runs: [],
    detail: null,
    detailError: null,
    diff: null,
    error: '',
    lastUpdatedAt: null,
  };
  const soft = <T,>(p: Promise<T>, onValue: (v: T) => void) =>
    p.then(
      (v) => {
        onValue(v);
        return v;
      },
      (e: unknown) => {
        if (!boot.error) boot.error = describeAPIError(e).message;
        return null;
      },
    );

  const since = route.window === 'all' ? undefined : route.window;
  const stage1 = Promise.all([
    soft(api.health(), (v) => {
      boot.health = v;
    }),
    soft(api.whoami(), (v) => {
      boot.whoami = v;
    }),
    soft(api.overview(), (v) => {
      boot.overview = v;
      boot.lastUpdatedAt = new Date().toISOString();
    }),
    soft(api.pause(), (v) => {
      boot.pause = v;
    }),
    soft(api.runs({ limit: 200, since }), (v) => {
      boot.runs = v.items ?? [];
      boot.lastUpdatedAt = new Date().toISOString();
    }),
    route.view !== 'runs' ? preload(route.view) : Promise.resolve(),
  ]);

  let timedOut = false;
  await Promise.race([
    stage1,
    new Promise<void>((resolve) =>
      setTimeout(() => {
        timedOut = true;
        resolve();
      }, 2500),
    ),
  ]);

  if (timedOut && !boot.lastUpdatedAt && !boot.error) {
    boot.error = 'The Faber controller did not answer within 2.5s';
  }

  if (boot.route.view === 'runs' && !boot.route.run && boot.runs.length > 0) {
    const first = pickInitialRun(boot.runs, boot.route);
    if (first?.id) {
      boot.route = { ...boot.route, run: first.id };
      commitRoute(boot.route, 'replace');
    }
  }
  return boot;
}

const boot = await loadBoot();

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <ErrorBoundary>
      <App boot={boot} />
    </ErrorBoundary>
  </StrictMode>,
);
