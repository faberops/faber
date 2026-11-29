import type {
  ApprovalDecisionRequest,
  ApprovalDecisionResponse,
  CancelRunResponse,
  HealthResponse,
  ListResponse,
  OverviewStats,
  PolicyView,
  RepositoryView,
  RunDetailResponse,
  RunListResponse,
  TriggerRunRequest,
  TriggerRunResponse,
  WhoAmIResponse,
} from './types';

export class APIError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = 'APIError';
    this.status = status;
  }
}

async function fetchJSON<T>(url: string, signal?: AbortSignal): Promise<T> {
  const res = await fetch(url, {
    headers: { Accept: 'application/json' },
    signal,
  });
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    try {
      const data = (await res.json()) as { error?: string };
      if (data.error) {
        msg = data.error;
      }
    } catch {
      // keep default HTTP status message
    }
    throw new APIError(res.status, msg);
  }
  return (await res.json()) as T;
}

export function fetchHealth(signal?: AbortSignal): Promise<HealthResponse> {
  return fetchJSON<HealthResponse>('/api/v1/health', signal);
}

export function fetchWhoAmI(signal?: AbortSignal): Promise<WhoAmIResponse> {
  return fetchJSON<WhoAmIResponse>('/api/v1/whoami', signal);
}

export function fetchOverview(signal?: AbortSignal): Promise<OverviewStats> {
  return fetchJSON<OverviewStats>('/api/v1/overview', signal);
}

export interface RunQuery {
  policy?: string;
  phase?: string;
  tier?: string;
  prState?: string;
  dedupeKey?: string;
  since?: string;
  limit?: number;
  offset?: number;
}

export function fetchRuns(query: RunQuery = {}, signal?: AbortSignal): Promise<RunListResponse> {
  const params = new URLSearchParams();
  if (query.policy) params.set('policy', query.policy);
  if (query.phase) params.set('phase', query.phase);
  if (query.tier !== undefined && query.tier !== '') params.set('tier', query.tier);
  if (query.prState) params.set('prState', query.prState);
  if (query.dedupeKey) params.set('dedupeKey', query.dedupeKey);
  if (query.since) params.set('since', query.since);
  if (query.limit) params.set('limit', String(query.limit));
  if (query.offset) params.set('offset', String(query.offset));
  const qs = params.toString();
  return fetchJSON<RunListResponse>(qs ? `/api/v1/runs?${qs}` : '/api/v1/runs', signal);
}

export function fetchRunDetail(id: string, signal?: AbortSignal): Promise<RunDetailResponse> {
  return fetchJSON<RunDetailResponse>(`/api/v1/runs/${encodeURIComponent(id)}`, signal);
}

export async function fetchArtifactText(
  id: string,
  signal?: AbortSignal,
): Promise<{ text: string; contentType: string }> {
  const res = await fetch(`/api/v1/artifacts/${encodeURIComponent(id)}`, { signal });
  if (!res.ok) {
    throw new APIError(res.status, `Failed to load artifact (${res.status})`);
  }
  const text = await res.text();
  return {
    text,
    contentType: res.headers.get('Content-Type') ?? 'text/plain',
  };
}

export function fetchPolicies(namespace?: string, signal?: AbortSignal): Promise<ListResponse<PolicyView>> {
  const qs = namespace ? `?namespace=${encodeURIComponent(namespace)}` : '';
  return fetchJSON<ListResponse<PolicyView>>(`/api/v1/policies${qs}`, signal);
}

export function fetchRepositories(
  namespace?: string,
  signal?: AbortSignal,
): Promise<ListResponse<RepositoryView>> {
  const qs = namespace ? `?namespace=${encodeURIComponent(namespace)}` : '';
  return fetchJSON<ListResponse<RepositoryView>>(`/api/v1/repositories${qs}`, signal);
}

async function postJSON<T>(url: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const res = await fetch(url, {
    method: 'POST',
    headers: {
      Accept: 'application/json',
      'Content-Type': 'application/json',
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal,
  });
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    try {
      const data = (await res.json()) as { error?: string };
      if (data.error) {
        msg = data.error;
      }
    } catch {
      // keep default HTTP status message
    }
    throw new APIError(res.status, msg);
  }
  return (await res.json()) as T;
}

export function triggerPolicyRun(
  policyName: string,
  req: TriggerRunRequest,
  signal?: AbortSignal,
): Promise<TriggerRunResponse> {
  return postJSON<TriggerRunResponse>(
    `/api/v1/policies/${encodeURIComponent(policyName)}/runs`,
    req,
    signal,
  );
}

export function cancelRun(runId: string, signal?: AbortSignal): Promise<CancelRunResponse> {
  return postJSON<CancelRunResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/cancel`,
    undefined,
    signal,
  );
}

export function approveRun(
  runId: string,
  req?: ApprovalDecisionRequest,
  signal?: AbortSignal,
): Promise<ApprovalDecisionResponse> {
  return postJSON<ApprovalDecisionResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/approve`,
    req ?? {},
    signal,
  );
}

export function rejectRun(
  runId: string,
  req?: ApprovalDecisionRequest,
  signal?: AbortSignal,
): Promise<ApprovalDecisionResponse> {
  return postJSON<ApprovalDecisionResponse>(
    `/api/v1/runs/${encodeURIComponent(runId)}/reject`,
    req ?? {},
    signal,
  );
}

export function isActivePhase(phase?: string): boolean {
  const normalized = (phase ?? '').toLowerCase();
  return (
    normalized === 'pending' ||
    normalized === 'settling' ||
    normalized === 'running' ||
    normalized === 'verifying' ||
    normalized === 'waitingapproval'
  );
}

export async function copyToClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to textarea copy fallback
  }
  try {
    const el = document.createElement('textarea');
    el.value = text;
    el.setAttribute('readonly', 'true');
    el.style.position = 'fixed';
    el.style.opacity = '0';
    document.body.appendChild(el);
    el.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(el);
    return ok;
  } catch {
    return false;
  }
}

export function formatUSD(amount: number): string {
  if (!Number.isFinite(amount) || amount === 0) return '$0.0000';
  if (amount >= 1) return `$${amount.toFixed(2)}`;
  if (amount >= 0.01) return `$${amount.toFixed(3)}`;
  return `$${amount.toFixed(4)}`;
}

export function formatPct(ratio: number): string {
  if (!Number.isFinite(ratio) || ratio <= 0) return '0%';
  return `${(ratio * 100).toFixed(1)}%`;
}

export function computeCachePct(inputTokens: number, cachedTokens: number): string {
  if (inputTokens <= 0 || cachedTokens <= 0) return '0%';
  const ratio = Math.min(1, cachedTokens / inputTokens);
  return `${(ratio * 100).toFixed(0)}%`;
}

export function formatInt(n: number): string {
  return new Intl.NumberFormat('en-US').format(n);
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
}

export function formatDuration(startedAt?: string, finishedAt?: string): string {
  if (!startedAt) return 'n/a';
  const start = Date.parse(startedAt);
  const end = finishedAt ? Date.parse(finishedAt) : Date.now();
  if (Number.isNaN(start) || Number.isNaN(end)) return 'n/a';
  const diffMs = Math.max(0, end - start);
  return formatDurationMs(diffMs);
}

export function formatDurationMs(ms?: number): string {
  if (!ms || ms < 0) return '0ms';
  if (ms < 1000) return `${ms}ms`;
  const sec = ms / 1000;
  if (sec < 60) return `${sec.toFixed(1)}s`;
  const mins = Math.floor(sec / 60);
  const rem = Math.round(sec % 60);
  return `${mins}m ${rem}s`;
}

export function formatRelativeTime(iso?: string): string {
  if (!iso) return 'never';
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  const diffSec = Math.round((Date.now() - ts) / 1000);
  if (diffSec < 5) return 'just now';
  if (diffSec < 60) return `${diffSec}s ago`;
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.floor(hours / 24);
  return `${days}d ago`;
}

export function formatTimestamp(iso?: string): string {
  if (!iso) return 'n/a';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString(undefined, {
    year: 'numeric',
    month: 'short',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
}

export function prettyJSON(raw?: string | unknown): string {
  if (raw === undefined || raw === null || raw === '') return '';
  if (typeof raw === 'string') {
    try {
      return JSON.stringify(JSON.parse(raw), null, 2);
    } catch {
      return raw;
    }
  }
  try {
    return JSON.stringify(raw, null, 2);
  } catch {
    return String(raw);
  }
}
