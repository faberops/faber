import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import './styles.css';
import { api, loadDiff } from './api';
import { App, type Boot } from './App';
import { preload } from './views/Resources';
import type { Run } from './types';

function pickInitialRun(runs: Run[]): Run | undefined {
  const wanted = new URLSearchParams(location.search).get('run');
  return runs.find((r) => r.id === wanted) ?? runs.find((r) => r.phase === 'WaitingApproval') ?? runs[0];
}

// Load the first screen before rendering so the shell paints once with its data
// and nothing shifts after load. Slow controllers fall back after 2.5s.
async function loadBoot(): Promise<Boot> {
  const boot: Boot = { health: null, whoami: null, overview: null, pause: null, runs: [], detail: null, diff: null, error: '' };
  const soft = <T,>(p: Promise<T>) => p.catch((e: unknown) => {
    if (!boot.error) boot.error = e instanceof Error ? e.message : String(e);
    return null;
  });
  const [health, whoami, overview, pause, runs] = await Promise.all([
    soft(api.health()),
    soft(api.whoami()),
    soft(api.overview()),
    soft(api.pause()),
    soft(api.runs()),
    preload(location.hash.replace(/^#\/?/, '').split(/[/?]/)[0]),
  ]);
  Object.assign(boot, { health, whoami, overview, pause, runs: runs?.items ?? [] });
  const first = pickInitialRun(boot.runs);
  if (first) {
    boot.detail = await soft(api.run(first.id));
    if (boot.detail) boot.diff = await loadDiff(boot.detail).catch(() => null);
  }
  return boot;
}

const timeout = new Promise<Boot>((resolve) =>
  setTimeout(
    () => resolve({ health: null, whoami: null, overview: null, pause: null, runs: [], detail: null, diff: null, error: 'faber-controller did not answer within 2.5s' }),
    2500,
  ),
);

// Hold the first paint for the preloaded fonts, capped at 1s, so the swap from
// the metric-matched fallback never reflows the console in front of the user.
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
