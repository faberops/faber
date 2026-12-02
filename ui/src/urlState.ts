export type ViewKey =
  | 'runs'
  | 'automations'
  | 'upgrades'
  | 'scorecard'
  | 'memory'
  | 'audit'
  | 'catalog'
  | 'connectors'
  | 'repositories'
  | 'trustpolicies'
  | 'targetclusters'
  | 'fleet';

export type WindowKey = '7d' | '30d' | 'all';
export type PhaseFilter = 'all' | 'waiting' | 'running' | 'failed' | 'done';
export type InspectorTab = 'change' | 'evidence' | 'trace';

export interface RouteState {
  view: ViewKey;
  run: string | null;
  tab: InspectorTab;
  phase: PhaseFilter;
  window: WindowKey;
  q: string;
  policy: string;
  row: string | null;
}

const VALID_VIEWS = new Set<string>([
  'runs',
  'automations',
  'upgrades',
  'scorecard',
  'memory',
  'audit',
  'catalog',
  'connectors',
  'repositories',
  'trustpolicies',
  'targetclusters',
  'fleet',
]);

const VALID_TABS = new Set<string>(['change', 'evidence', 'trace']);
const VALID_PHASES = new Set<string>(['all', 'waiting', 'running', 'failed', 'done']);
const VALID_WINDOWS = new Set<string>(['7d', '30d', 'all']);

export function parseRoute(hash: string, search = ''): { route: RouteState; hadLegacyRun: boolean } {
  const cleaned = hash.replace(/^#\/?/, '');
  const qIdx = cleaned.indexOf('?');
  const pathPart = (qIdx >= 0 ? cleaned.slice(0, qIdx) : cleaned).split('/')[0];
  const hashParams = new URLSearchParams(qIdx >= 0 ? cleaned.slice(qIdx + 1) : '');
  const searchParams = new URLSearchParams(search);

  const view = (VALID_VIEWS.has(pathPart) ? pathPart : 'runs') as ViewKey;
  const legacyRun = searchParams.get('run');
  const runParam = hashParams.get('run') || legacyRun || null;
  const tabRaw = hashParams.get('tab') || 'change';
  const phaseRaw = hashParams.get('phase') || 'all';
  const winRaw = hashParams.get('window') || '7d';

  return {
    route: {
      view,
      run: runParam,
      tab: (VALID_TABS.has(tabRaw) ? tabRaw : 'change') as InspectorTab,
      phase: (VALID_PHASES.has(phaseRaw) ? phaseRaw : 'all') as PhaseFilter,
      window: (VALID_WINDOWS.has(winRaw) ? winRaw : '7d') as WindowKey,
      q: hashParams.get('q') || '',
      policy: hashParams.get('policy') || '',
      row: hashParams.get('row') || null,
    },
    hadLegacyRun: Boolean(legacyRun),
  };
}

export function buildHash(route: RouteState): string {
  const p = new URLSearchParams();
  if (route.view === 'runs') {
    if (route.run) p.set('run', route.run);
    if (route.tab && route.tab !== 'change') p.set('tab', route.tab);
    if (route.phase && route.phase !== 'all') p.set('phase', route.phase);
    if (route.window && route.window !== '7d') p.set('window', route.window);
    if (route.q) p.set('q', route.q);
    if (route.policy) p.set('policy', route.policy);
  } else {
    if (route.row) p.set('row', route.row);
  }
  const qs = p.toString();
  return `#/${route.view}${qs ? `?${qs}` : ''}`;
}

export function commitRoute(route: RouteState, mode: 'push' | 'replace', stripLegacyRun = false) {
  const u = new URL(location.href);
  if (stripLegacyRun && u.searchParams.has('run')) {
    u.searchParams.delete('run');
  }
  const nextHash = buildHash(route);
  const nextUrl = `${u.pathname}${u.search}${nextHash}`;
  if (`${location.pathname}${location.search}${location.hash}` === nextUrl) return;
  if (mode === 'push') history.pushState(null, '', nextUrl);
  else history.replaceState(null, '', nextUrl);
}
