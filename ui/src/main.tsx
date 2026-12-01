import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import './styles.css';
import { api, loadDiff } from './api';
import { App, type Boot } from './App';
import { commitRoute, parseRoute, type RouteState } from './urlState';
import { preload } from './views/Resources';
import type { Run } from './types';

function pickInitialRun(runs: Run[], route: RouteState): Run | undefined {
  if (route.run) return runs.find((r) => r.id === route.run);
  // Below 1024px the inspector is an explicit sheet opened by tapping a row (P2-2).
  if (typeof window !== 'undefined' && window.innerWidth < 1024) return undefined;
  return runs.find((r) => r.phase === 'WaitingApproval') ?? runs[0];
}

// Load the first screen before rendering so the shell paints once with its data
// and nothing shifts after load. Slow controllers fall back after 2.5s.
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
    diff: null,
    error: '',
    lastUpdatedAt: null,
  };
  const soft = <T,>(p: Promise<T>) =>
    p.catch((e: unknown) => {
      if (!boot.error) boot.error = e instanceof Error ? e.message : String(e);
      return null;
    });

  const since = route.window === 'all' ? undefined : route.window;
  const [health, whoami, overview, pause, runs] = await Promise.all([
    soft(api.health()),
    soft(api.whoami()),
    soft(api.overview()),
    soft(api.pause()),
    soft(api.runs({ limit: 200, since })),
    route.view !== 'runs' ? preload(route.view) : Promise.resolve(),
  ]);
  Object.assign(boot, {
    health,
    whoami,
    overview,
    pause,
    runs: runs?.items ?? [],
    lastUpdatedAt: runs || overview ? new Date().toISOString() : null,
  });

  if (route.view === 'runs') {
    const first = pickInitialRun(boot.runs, route);
    if (first) {
      boot.detail = await soft(api.run(first.id));
      if (boot.detail) boot.diff = await loadDiff(boot.detail).catch(() => null);
    }
  }
  return boot;
}

const initialRoute = parseRoute(location.hash, location.search).route;
const timeout = new Promise<Boot>((resolve) =>
  setTimeout(
    () =>
      resolve({
        route: initialRoute,
        health: null,
        whoami: null,
        overview: null,
        pause: null,
        runs: [],
        detail: null,
        diff: null,
        error: 'faber-controller did not answer within 2.5s',
        lastUpdatedAt: null,
      }),
    2500,
  ),
);

const fontsReady = Promise.race([
  Promise.all([document.fonts.load('13px "Geist"'), document.fonts.load('12px "JetBrains Mono"')]).catch(() => null),
  new Promise((resolve) => setTimeout(resolve, 1000)),
]);

const [boot] = await Promise.all([Promise.race([loadBoot(), timeout]), fontsReady]);

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App boot={boot} />
  </StrictMode>,
);
