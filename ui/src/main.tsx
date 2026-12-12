import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import './styles.css';
import { api, describeAPIError } from './api';
import { App, type Boot } from './App';
import { ErrorBoundary } from './components/ErrorBoundary';
import { commitRoute, parseRoute } from './urlState';
import { preload } from './views/Resources';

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
