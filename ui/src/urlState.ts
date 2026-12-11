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
export type UpgradesTabKey = 'queue' | 'prs' | 'quarantines';
export type AuditWindowKey = '24h' | '7d' | '30d' | 'all';
export type ScorecardDaysKey = 7 | 30;

export interface RouteState {
  view: ViewKey;
  run: string | null;
  tab: InspectorTab;
  phase: PhaseFilter;
  window: WindowKey;
  q: string;
  policy: string;
  row: string | null;
  cat: string;
  eco: string;
  sort: string;
  tier: string;
  auto: string;
  utab: UpgradesTabKey;
  soak: string;
  days: ScorecardDaysKey;
  since: AuditWindowKey;
  event: string;
}

export const VALID_VIEWS = new Set<string>([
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

export interface NavGroupDef {
  label: string;
  items: { key: ViewKey; label: string }[];
}

export function buildNavGroups(fleetRole?: string): NavGroupDef[] {
  const cfgItems: { key: ViewKey; label: string }[] = [
    { key: 'catalog', label: 'Catalog' },
    { key: 'connectors', label: 'Connectors' },
    { key: 'repositories', label: 'Repositories' },
    { key: 'trustpolicies', label: 'Trust policies' },
  ];
  if (fleetRole === 'hub') {
    cfgItems.push({ key: 'targetclusters', label: 'Target clusters' });
    cfgItems.push({ key: 'fleet', label: 'Fleet' });
  }
  return [
    {
      label: 'Operate',
      items: [
        { key: 'runs', label: 'Runs' },
        { key: 'automations', label: 'Automations' },
        { key: 'upgrades', label: 'Upgrades' },
      ],
    },
    {
      label: 'Evidence',
      items: [
        { key: 'scorecard', label: 'Scorecard' },
        { key: 'memory', label: 'Memory' },
        { key: 'audit', label: 'Audit' },
      ],
    },
    {
      label: 'Configure',
      items: cfgItems,
    },
  ];
}

const VALID_TABS = new Set<string>(['change', 'evidence', 'trace']);
const VALID_PHASES = new Set<string>(['all', 'waiting', 'running', 'failed', 'done']);
const VALID_WINDOWS = new Set<string>(['7d', '30d', 'all']);
const VALID_UTABS = new Set<string>(['queue', 'prs', 'quarantines']);
const VALID_SOAKS = new Set<string>(['all', 'soaking', 'ready', 'bypassed', 'deferred']);
const VALID_TIERS = new Set<string>(['all', 'gold', 'silver', 'bronze']);
const VALID_ECOS = new Set<string>(['all', 'aws', 'azure', 'gke', 'alibaba', 'hetzner', 'gitops']);
const VALID_SORTS = new Set<string>(['recommended', 'name-asc', 'name-desc', 'ecosystem', 'trust', 'category']);
const VALID_AUDIT_WINDOWS = new Set<string>(['24h', '7d', '30d', 'all']);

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
  const utabRaw = hashParams.get('utab') || 'queue';
  const soakRaw = hashParams.get('soak') || 'all';
  const tierRaw = hashParams.get('tier') || 'all';
  const ecoRaw = hashParams.get('eco') || 'all';
  const sortRaw = hashParams.get('sort') || 'recommended';
  const sinceRaw = hashParams.get('since') || '7d';
  const daysRaw = Number(hashParams.get('days') || '7');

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
      cat: hashParams.get('cat') || 'all',
      eco: VALID_ECOS.has(ecoRaw) ? ecoRaw : 'all',
      sort: VALID_SORTS.has(sortRaw) ? sortRaw : 'recommended',
      tier: VALID_TIERS.has(tierRaw) ? tierRaw : 'all',
      auto: hashParams.get('auto') || '',
      utab: (VALID_UTABS.has(utabRaw) ? utabRaw : 'queue') as UpgradesTabKey,
      soak: VALID_SOAKS.has(soakRaw) ? soakRaw : 'all',
      days: daysRaw === 30 ? 30 : 7,
      since: (VALID_AUDIT_WINDOWS.has(sinceRaw) ? sinceRaw : '7d') as AuditWindowKey,
      event: hashParams.get('event') || '',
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
    if (route.q && route.view !== 'scorecard') p.set('q', route.q);
    if (route.view === 'catalog') {
      if (route.cat && route.cat !== 'all') p.set('cat', route.cat);
      if (route.eco && route.eco !== 'all') p.set('eco', route.eco);
      if (route.sort && route.sort !== 'recommended') p.set('sort', route.sort);
    } else if (route.view === 'memory') {
      if (route.tier && route.tier !== 'all') p.set('tier', route.tier);
      if (route.auto) p.set('auto', route.auto);
    } else if (route.view === 'upgrades') {
      if (route.utab && route.utab !== 'queue') p.set('utab', route.utab);
      if (route.soak && route.soak !== 'all') p.set('soak', route.soak);
    } else if (route.view === 'scorecard') {
      if (route.days === 30) p.set('days', '30');
    } else if (route.view === 'audit') {
      if (route.since && route.since !== '7d') p.set('since', route.since);
      if (route.event) p.set('event', route.event);
    }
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
