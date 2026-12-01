import type {
  CatalogEntry,
  Connector,
  FleetCluster,
  Health,
  List,
  Overview,
  Pause,
  Repository,
  Run,
  RunDetail,
  Scorecard,
  TargetCluster,
  TrustPolicy,
  Automation,
  WhoAmI,
} from './types';

// Proba talks to faber-controller through its own reverse proxy on /api/v1.
// X-Faber-Origin lets the controller apply --ui-enabled and --ui-read-only.
const ORIGIN_HEADER = { 'X-Faber-Origin': 'ui' };

export class APIError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

async function request(path: string, init?: RequestInit): Promise<Response> {
  const res = await fetch(path, {
    credentials: 'same-origin',
    ...init,
    headers: { Accept: 'application/json', ...ORIGIN_HEADER, ...(init?.headers ?? {}) },
  });
  if (!res.ok) {
    let msg = `${res.status} ${res.statusText}`;
    try {
      const body = (await res.json()) as { error?: string };
      if (body.error) msg = body.error;
    } catch {
      // Body was not JSON, keep the status line.
    }
    throw new APIError(res.status, msg);
  }
  return res;
}

async function getJSON<T>(path: string): Promise<T> {
  return (await request(path)).json() as Promise<T>;
}

async function postJSON<T>(path: string, body: unknown): Promise<T> {
  const res = await request(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return res.json() as Promise<T>;
}

export const api = {
  health: () => getJSON<Health>('/api/v1/health'),
  whoami: () => getJSON<WhoAmI>('/api/v1/whoami'),
  overview: () => getJSON<Overview>('/api/v1/overview'),
  pause: () => getJSON<Pause>('/api/v1/system/pause'),
  runs: (limit = 200) => getJSON<List<Run>>(`/api/v1/runs?limit=${limit}`),
  run: (id: string) => getJSON<RunDetail>(`/api/v1/runs/${encodeURIComponent(id)}`),
  artifactText: async (id: string) => (await request(`/api/v1/artifacts/${encodeURIComponent(id)}`)).text(),
  approve: (id: string) => postJSON<unknown>(`/api/v1/runs/${encodeURIComponent(id)}/approve`, {}),
  reject: (id: string, comment?: string) =>
    postJSON<unknown>(`/api/v1/runs/${encodeURIComponent(id)}/reject`, comment ? { comment } : {}),
  automations: () => getJSON<List<Automation>>('/api/v1/automations'),
  connectors: () => getJSON<List<Connector>>('/api/v1/connectors'),
  repositories: () => getJSON<List<Repository>>('/api/v1/repositories'),
  trustPolicies: () => getJSON<List<TrustPolicy>>('/api/v1/trustpolicies'),
  clusters: () => getJSON<TargetCluster[]>('/api/v1/clusters'),
  catalog: () => getJSON<List<CatalogEntry>>('/api/v1/catalog'),
  scorecard: (days = 7) => getJSON<Scorecard>(`/api/v1/scorecard?days=${days}`),
  scorecardMarkdown: async (days = 7) =>
    (await request(`/api/v1/scorecard?days=${days}&format=markdown`, { headers: { Accept: 'text/markdown' } })).text(),
  fleetClusters: () => getJSON<FleetCluster[]>('/api/v1/fleet/clusters'),
};

/** Loads the latest git_diff artifact text for a run, or null when there is none. */
export async function loadDiff(detail: RunDetail): Promise<string | null> {
  const diffs = detail.artifacts.filter((a) => a.kind === 'git_diff');
  if (diffs.length === 0) return null;
  diffs.sort((a, b) => a.createdAt.localeCompare(b.createdAt));
  return api.artifactText(diffs[diffs.length - 1].id);
}
