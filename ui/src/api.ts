import type {
  AuditEvent,
  Automation,
  CatalogEntry,
  CatalogPackDetail,
  CatalogRenderResponse,
  Connector,
  FleetCluster,
  Health,
  List,
  MemoryEntry,
  MemoryListResponse,
  Overview,
  Pause,
  Repository,
  Run,
  RunDetail,
  Scorecard,
  TargetCluster,
  TrustPolicy,
  UpgradeQuarantineDeleteResponse,
  UpgradeQuarantineRequest,
  UpgradesListResponse,
  UpgradeTriggerRequest,
  UpgradeTriggerResponse,
  VersionQuarantine,
  WhoAmI,
} from './types';

// Proba talks to faber-controller through its own reverse proxy on /api/v1.
// X-Faber-Origin lets the controller apply --ui-enabled and --ui-read-only.
const ORIGIN_HEADER = { 'X-Faber-Origin': 'ui' };

export function isRetryableStatus(status: number): boolean {
  return status === 0 || status === 408 || status === 429 || status >= 500;
}

export class APIError extends Error {
  readonly status: number;
  readonly retryable: boolean;

  constructor(status: number, message: string, retryable?: boolean) {
    super(message);
    this.name = 'APIError';
    this.status = status;
    this.retryable = retryable ?? isRetryableStatus(status);
  }
}

export interface DescribedError {
  status: number;
  message: string;
  retryable: boolean;
}

export function defaultStatusMessage(status: number, statusText?: string): string {
  switch (status) {
    case 0:
      return 'Could not reach the Faber controller. Check your connection and try again.';
    case 401:
      return 'Sign in required to access this resource.';
    case 403:
      return 'Action blocked by read-only mode or missing permission.';
    case 404:
      return 'The requested resource was not found.';
    case 408:
      return 'The request timed out before the controller replied.';
    case 409:
      return 'State changed before this action finished. Refreshing the latest view.';
    case 429:
      return 'Too many requests. Wait a moment and try again.';
    case 502:
    case 503:
    case 504:
      return `The Faber controller is temporarily unavailable (HTTP ${status}).`;
    default:
      if (status >= 500) return `The Faber controller returned an internal error (HTTP ${status}).`;
      return statusText ? `${status} ${statusText}` : `Request failed (HTTP ${status}).`;
  }
}

export function describeAPIError(err: unknown): DescribedError {
  if (err instanceof APIError) {
    return { status: err.status, message: err.message, retryable: err.retryable };
  }
  if (err instanceof Error) {
    if (err.name === 'TypeError' || /failed to fetch|networkerror|load failed/i.test(err.message)) {
      return { status: 0, message: defaultStatusMessage(0), retryable: true };
    }
    return { status: 0, message: err.message || 'Unexpected error.', retryable: true };
  }
  return { status: 0, message: String(err) || 'Unexpected error.', retryable: true };
}

async function request(path: string, init?: RequestInit): Promise<Response> {
  let res: Response;
  try {
    res = await fetch(path, {
      credentials: 'same-origin',
      ...init,
      headers: { Accept: 'application/json', ...ORIGIN_HEADER, ...(init?.headers ?? {}) },
    });
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') throw err;
    if (err instanceof Error && err.name === 'AbortError') throw err;
    throw new APIError(0, defaultStatusMessage(0), true);
  }
  if (!res.ok) {
    let msg = defaultStatusMessage(res.status, res.statusText);
    try {
      const ct = res.headers.get('content-type') ?? '';
      if (ct.includes('json') || ct === '') {
        const body = (await res.json()) as { error?: string; message?: string };
        if (typeof body.error === 'string' && body.error.trim()) msg = body.error.trim();
        else if (typeof body.message === 'string' && body.message.trim()) msg = body.message.trim();
      }
    } catch {
      // Body was not valid JSON (for example a gateway HTML error page). Keep friendly status message.
    }
    throw new APIError(res.status, msg);
  }
  return res;
}

async function parseJSONResponse<T>(res: Response): Promise<T> {
  try {
    return (await res.json()) as T;
  } catch {
    throw new APIError(res.status, 'Received an unexpected non-JSON response from the server.', true);
  }
}

async function readTextResponse(res: Response): Promise<string> {
  try {
    return await res.text();
  } catch {
    throw new APIError(res.status || 0, 'Could not read response body', true);
  }
}

async function getJSON<T>(path: string, signal?: AbortSignal): Promise<T> {
  return parseJSONResponse<T>(await request(path, { signal }));
}

async function postJSON<T>(path: string, body: unknown, signal?: AbortSignal): Promise<T> {
  const res = await request(path, {
    method: 'POST',
    signal,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return parseJSONResponse<T>(res);
}

async function deleteJSON<T>(path: string, signal?: AbortSignal): Promise<T> {
  const res = await request(path, { method: 'DELETE', signal });
  return parseJSONResponse<T>(res);
}

function queryString(params: Record<string, string | number | undefined>): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== '') q.set(k, String(v));
  }
  const s = q.toString();
  return s ? `?${s}` : '';
}

export interface RunsQuery {
  limit?: number;
  offset?: number;
  since?: string;
  policy?: string;
  phase?: string;
}

export interface MemoryQuery {
  q?: string;
  tier?: string;
  automation?: string;
  limit?: number;
}

export interface AuditQuery {
  since?: string;
  eventType?: string;
  limit?: number;
}

export interface UpgradesQuery {
  namespace?: string;
  repo?: string;
  package?: string;
  manager?: string;
  includeExpired?: boolean;
  limit?: number;
}

export const api = {
  health: (signal?: AbortSignal) => getJSON<Health>('/api/v1/health', signal),
  whoami: (signal?: AbortSignal) => getJSON<WhoAmI>('/api/v1/whoami', signal),
  overview: (signal?: AbortSignal) => getJSON<Overview>('/api/v1/overview', signal),
  pause: (signal?: AbortSignal) => getJSON<Pause>('/api/v1/system/pause', signal),
  setPause: (paused: boolean, reason: string) => postJSON<Pause>('/api/v1/system/pause', { paused, reason }),

  runs: (opts: RunsQuery = {}, signal?: AbortSignal) =>
    getJSON<List<Run>>(
      `/api/v1/runs${queryString({
        limit: opts.limit ?? 200,
        offset: opts.offset,
        since: opts.since,
        policy: opts.policy,
        phase: opts.phase,
      })}`,
      signal,
    ),
  run: (id: string, signal?: AbortSignal) => getJSON<RunDetail>(`/api/v1/runs/${encodeURIComponent(id)}`, signal),
  artifactText: async (id: string, signal?: AbortSignal) =>
    (await request(`/api/v1/artifacts/${encodeURIComponent(id)}`, { signal })).text(),
  approve: (id: string) =>
    postJSON<{ runId?: string; decision?: string; state?: string; decidedBy?: string; pendingQuorum?: boolean }>(
      `/api/v1/runs/${encodeURIComponent(id)}/approve`,
      {},
    ),
  reject: (id: string, comment?: string) =>
    postJSON<{ runId?: string; decision?: string; state?: string; decidedBy?: string; pendingQuorum?: boolean }>(
      `/api/v1/runs/${encodeURIComponent(id)}/reject`,
      comment ? { comment } : {},
    ),
  cancel: (id: string) => postJSON<unknown>(`/api/v1/runs/${encodeURIComponent(id)}/cancel`, {}),
  retry: (id: string) =>
    postJSON<{
      runId?: string;
      name?: string;
      namespace?: string;
      policyName?: string;
      phase?: string;
      retriedFromRunId?: string;
    }>(`/api/v1/runs/${encodeURIComponent(id)}/retry`, {}),

  automations: (signal?: AbortSignal) => getJSON<List<Automation>>('/api/v1/automations', signal),
  triggerAutomation: (namespace: string, name: string) =>
    postJSON<{ runId?: string }>(`/api/v1/policies/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/run`, {}),
  resetCircuit: (name: string, namespace?: string) =>
    postJSON<{ reset: boolean; automation: string; namespace: string; wasOpen: boolean }>(
      `/api/v1/automations/${encodeURIComponent(name)}/circuit/reset${queryString({ namespace })}`,
      {},
    ),

  connectors: (signal?: AbortSignal) => getJSON<List<Connector>>('/api/v1/connectors', signal),
  repositories: (signal?: AbortSignal) => getJSON<List<Repository>>('/api/v1/repositories', signal),
  trustPolicies: (signal?: AbortSignal) => getJSON<List<TrustPolicy>>('/api/v1/trustpolicies', signal),
  clusters: (signal?: AbortSignal) => getJSON<TargetCluster[]>('/api/v1/clusters', signal),

  catalog: (signal?: AbortSignal) => getJSON<List<CatalogEntry>>('/api/v1/catalog', signal),
  catalogPack: (category: string, name: string, signal?: AbortSignal) =>
    getJSON<CatalogPackDetail>(`/api/v1/catalog/${encodeURIComponent(category)}/${encodeURIComponent(name)}`, signal),
  catalogRender: (req: { category: string; name: string; namespace?: string; params?: Record<string, string> }) =>
    postJSON<CatalogRenderResponse>('/api/v1/catalog/render', req),

  scorecard: (days = 7, signal?: AbortSignal) => getJSON<Scorecard>(`/api/v1/scorecard?days=${days}`, signal),
  scorecardMarkdown: async (days = 7) =>
    readTextResponse(
      await request(`/api/v1/scorecard?days=${days}&format=markdown`, { headers: { Accept: 'text/markdown' } }),
    ),

  fleetClusters: (signal?: AbortSignal) => getJSON<FleetCluster[]>('/api/v1/fleet/clusters', signal),

  memory: (opts: MemoryQuery = {}, signal?: AbortSignal) =>
    getJSON<MemoryListResponse>(
      `/api/v1/memory${queryString({
        q: opts.q,
        tier: opts.tier,
        automation: opts.automation,
        limit: opts.limit ?? 200,
      })}`,
      signal,
    ),
  promoteMemory: (id: string) => postJSON<MemoryEntry>(`/api/v1/memory/${encodeURIComponent(id)}/promote`, {}),
  deleteMemory: (id: string) => deleteJSON<{ status: string; id: string }>(`/api/v1/memory/${encodeURIComponent(id)}`),

  audit: (opts: AuditQuery = {}, signal?: AbortSignal) =>
    getJSON<List<AuditEvent>>(
      `/api/v1/audit${queryString({
        since: opts.since,
        eventType: opts.eventType,
        limit: opts.limit ?? 200,
      })}`,
      signal,
    ),
  auditJSONL: async (opts: AuditQuery = {}) =>
    readTextResponse(
      await request(
        `/api/v1/audit${queryString({
          since: opts.since,
          eventType: opts.eventType,
          limit: opts.limit ?? 500,
          format: 'jsonl',
        })}`,
        { headers: { Accept: 'application/x-ndjson' } },
      ),
    ),

  upgrades: (opts: UpgradesQuery = {}, signal?: AbortSignal) =>
    getJSON<UpgradesListResponse>(
      `/api/v1/upgrades${queryString({
        namespace: opts.namespace,
        repo: opts.repo,
        package: opts.package,
        manager: opts.manager,
        includeExpired: opts.includeExpired ? 'true' : undefined,
        limit: opts.limit ?? 200,
      })}`,
      signal,
    ),
  quarantineUpgrade: (req: UpgradeQuarantineRequest) =>
    postJSON<VersionQuarantine>('/api/v1/upgrades/quarantine', req),
  unquarantineUpgrade: (id: string) =>
    deleteJSON<UpgradeQuarantineDeleteResponse>(`/api/v1/upgrades/quarantine/${encodeURIComponent(id)}`),
  triggerUpgrade: (req: UpgradeTriggerRequest) =>
    postJSON<UpgradeTriggerResponse>('/api/v1/upgrades/trigger', req),
};

/** Returns the latest git_diff artifact metadata for a run, if any. */
export function latestDiffArtifact(detail: RunDetail) {
  const diffs = detail.artifacts.filter((a) => a.kind === 'git_diff');
  if (diffs.length === 0) return null;
  diffs.sort((a, b) => a.createdAt.localeCompare(b.createdAt));
  return diffs[diffs.length - 1];
}

/** Loads the latest git_diff artifact text for a run, or null when there is none. */
export async function loadDiff(detail: RunDetail, signal?: AbortSignal): Promise<string | null> {
  const latest = latestDiffArtifact(detail);
  if (!latest) return null;
  return api.artifactText(latest.id, signal);
}
