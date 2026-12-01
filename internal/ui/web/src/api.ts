import type {
  ActionProfileView,
  ActionResultStatus,
  ApprovalDecisionRequest,
  ApprovalDecisionResponse,
  CancelRunResponse,
  CatalogCategory,
  CatalogListResponse,
  CatalogPackDetailResponse,
  CatalogRenderRequest,
  CatalogRenderResponse,
  CatalogTier,
  CatalogTierFilter,
  ClusterView,
  CorrelationStatus,
  FleetCluster,
  FleetClusterSummary,
  FleetCommand,
  FleetDecisionRequest,
  FleetRunMeta,
  FleetRunSummary,
  HealthResponse,
  LearningProposal,
  LearningProposeNoopResponse,
  LearningProposeRequest,
  LearningProposeResult,
  LearningResponse,
  ListResponse,
  OverviewStats,
  PolicyView,
  PostCheckResultStatus,
  PreCheckResultStatus,
  PresetView,
  RepositoryView,
  Run,
  RunDetailResponse,
  RunListResponse,
  RunStep,
  ShadowPlanStatus,
  ShadowScorecard,
  SystemPauseRequest,
  SystemPauseState,
  ToolProfileView,
  TriggerOrigin,
  TriggerRunRequest,
  TriggerRunResponse,
  TrustVerdictStatus,
  WhoAmIResponse,
} from './types';

export const HEADER_FABER_ORIGIN = 'X-Faber-Origin';
export const FABER_ORIGIN_UI = 'ui';

export class APIError extends Error {
  status: number;
  data?: Record<string, unknown>;

  constructor(status: number, message: string, data?: Record<string, unknown>) {
    super(message);
    this.name = 'APIError';
    this.status = status;
    this.data = data;
  }
}

async function fetchJSON<T>(url: string, signal?: AbortSignal): Promise<T> {
  const res = await fetch(url, {
    headers: { Accept: 'application/json' },
    signal,
  });
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let payload: Record<string, unknown> | undefined;
    try {
      const raw = (await res.json()) as unknown;
      if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
        payload = raw as Record<string, unknown>;
        if (typeof payload.error === 'string' && payload.error.trim().length > 0) {
          msg = payload.error;
        }
      }
    } catch {
      // keep default HTTP status message
    }
    throw new APIError(res.status, msg, payload);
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

export function isAbortError(err: unknown): boolean {
  return err instanceof DOMException
    ? err.name === 'AbortError'
    : err instanceof Error && err.name === 'AbortError';
}

export function isPlainLeftClick(e: {
  button: number;
  metaKey: boolean;
  ctrlKey: boolean;
  shiftKey: boolean;
  altKey: boolean;
}): boolean {
  return e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey;
}

export function buildRunsPath(query: RunQuery): string {
  const params = new URLSearchParams();
  if (query.policy) params.set('policy', query.policy);
  if (query.phase) params.set('phase', query.phase);
  if (query.tier !== undefined && query.tier !== '') params.set('tier', query.tier);
  if (query.prState) params.set('prState', query.prState);
  if (query.since) params.set('since', query.since);
  if (query.dedupeKey) params.set('dedupeKey', query.dedupeKey);
  const qs = params.toString();
  return qs ? `/runs?${qs}` : '/runs';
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

export function fetchPresets(signal?: AbortSignal): Promise<ListResponse<PresetView>> {
  return fetchJSON<ListResponse<PresetView>>('/api/v1/presets', signal);
}

export interface CatalogQuery {
  category?: CatalogCategory;
  q?: string;
  tag?: string;
  tier?: CatalogTier;
  source?: string;
  refresh?: boolean;
}

export interface CatalogFilterState {
  tab?: CatalogCategory;
  q?: string;
  tier?: CatalogTierFilter;
  source?: string;
  pack?: string;
}

export function buildCatalogPath(state: CatalogFilterState): string {
  const params = new URLSearchParams();
  if (state.tab && state.tab !== 'recipes') params.set('tab', state.tab);
  if (state.q && state.q.trim()) params.set('q', state.q.trim());
  if (state.tier && state.tier !== 'all') params.set('tier', state.tier);
  if (state.source && state.source.trim()) params.set('source', state.source.trim());
  if (state.pack && state.pack.trim()) params.set('pack', state.pack.trim());
  const qs = params.toString();
  return qs ? `/catalog?${qs}` : '/catalog';
}

export function fetchCatalog(
  query: CatalogQuery = {},
  signal?: AbortSignal,
): Promise<CatalogListResponse> {
  const params = new URLSearchParams();
  if (query.category) params.set('category', query.category);
  if (query.q && query.q.trim()) params.set('q', query.q.trim());
  if (query.tag && query.tag.trim()) params.set('tag', query.tag.trim());
  if (query.tier) params.set('tier', query.tier);
  if (query.source && query.source.trim()) params.set('source', query.source.trim());
  if (query.refresh) params.set('refresh', 'true');
  const qs = params.toString();
  return fetchJSON<CatalogListResponse>(qs ? `/api/v1/catalog?${qs}` : '/api/v1/catalog', signal);
}

export function fetchCatalogPack(
  category: CatalogCategory,
  name: string,
  source?: string,
  signal?: AbortSignal,
): Promise<CatalogPackDetailResponse> {
  const qs = source && source.trim() ? `?source=${encodeURIComponent(source.trim())}` : '';
  return fetchJSON<CatalogPackDetailResponse>(
    `/api/v1/catalog/${encodeURIComponent(category)}/${encodeURIComponent(name)}${qs}`,
    signal,
  );
}

export function renderCatalogPack(
  req: CatalogRenderRequest,
  signal?: AbortSignal,
): Promise<CatalogRenderResponse> {
  return postJSON<CatalogRenderResponse>('/api/v1/catalog/render', req, signal);
}

export function downloadTextFile(
  filename: string,
  content: string,
  mimeType = 'text/yaml;charset=utf-8',
): void {
  const blob = new Blob([content], { type: mimeType });
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  link.style.display = 'none';
  document.body.appendChild(link);
  link.click();
  document.body.removeChild(link);
  window.setTimeout(() => {
    URL.revokeObjectURL(url);
  }, 1000);
}

export function fetchRepositories(
  namespace?: string,
  signal?: AbortSignal,
): Promise<ListResponse<RepositoryView>> {
  const qs = namespace ? `?namespace=${encodeURIComponent(namespace)}` : '';
  return fetchJSON<ListResponse<RepositoryView>>(`/api/v1/repositories${qs}`, signal);
}

export function fetchActionProfiles(
  namespace?: string,
  signal?: AbortSignal,
): Promise<ListResponse<ActionProfileView>> {
  const qs = namespace ? `?namespace=${encodeURIComponent(namespace)}` : '';
  return fetchJSON<ListResponse<ActionProfileView>>(`/api/v1/actionprofiles${qs}`, signal);
}

export function fetchToolProfiles(
  namespace?: string,
  signal?: AbortSignal,
): Promise<ListResponse<ToolProfileView>> {
  const qs = namespace ? `?namespace=${encodeURIComponent(namespace)}` : '';
  return fetchJSON<ListResponse<ToolProfileView>>(`/api/v1/toolprofiles${qs}`, signal);
}

export function fetchClusters(
  namespace?: string,
  signal?: AbortSignal,
): Promise<ClusterView[]> {
  const qs = namespace ? `?namespace=${encodeURIComponent(namespace)}` : '';
  return fetchJSON<ClusterView[]>(`/api/v1/clusters${qs}`, signal);
}

export interface FleetRunsQuery {
  cluster?: string;
  status?: string;
  approvalState?: string;
  policy?: string;
  namespace?: string;
  limit?: number;
}

export function buildFleetPath(query: FleetRunsQuery): string {
  const params = new URLSearchParams();
  if (query.cluster) params.set('cluster', query.cluster);
  if (query.status) params.set('status', query.status);
  if (query.approvalState) params.set('approvalState', query.approvalState);
  if (query.policy) params.set('policy', query.policy);
  if (query.namespace) params.set('namespace', query.namespace);
  const qs = params.toString();
  return qs ? `/fleet?${qs}` : '/fleet';
}

export function fetchFleetClusters(signal?: AbortSignal): Promise<FleetCluster[]> {
  return fetchJSON<FleetCluster[]>('/api/v1/fleet/clusters', signal);
}

export function fetchFleetRuns(
  query: FleetRunsQuery = {},
  signal?: AbortSignal,
): Promise<FleetRunSummary[]> {
  const params = new URLSearchParams();
  if (query.cluster) params.set('cluster', query.cluster);
  if (query.status) params.set('status', query.status);
  if (query.approvalState) params.set('approvalState', query.approvalState);
  if (query.policy) params.set('policy', query.policy);
  if (query.namespace) params.set('namespace', query.namespace);
  if (query.limit) params.set('limit', String(query.limit));
  const qs = params.toString();
  return fetchJSON<FleetRunSummary[]>(qs ? `/api/v1/fleet/runs?${qs}` : '/api/v1/fleet/runs', signal);
}

export interface LearningQuery {
  namespace?: string;
  repo?: string;
  unconsumed?: boolean;
  limit?: number;
}

export function buildLearningPath(query: LearningQuery): string {
  const params = new URLSearchParams();
  if (query.namespace) params.set('namespace', query.namespace);
  if (query.repo) params.set('repo', query.repo);
  if (query.unconsumed) params.set('unconsumed', 'true');
  const qs = params.toString();
  return qs ? `/learning?${qs}` : '/learning';
}

export function fetchLearning(
  query: LearningQuery = {},
  signal?: AbortSignal,
): Promise<LearningResponse> {
  const params = new URLSearchParams();
  if (query.namespace) params.set('namespace', query.namespace);
  if (query.repo) params.set('repo', query.repo);
  if (query.unconsumed) params.set('unconsumed', 'true');
  if (query.limit) params.set('limit', String(query.limit));
  const qs = params.toString();
  return fetchJSON<LearningResponse>(qs ? `/api/v1/learning?${qs}` : '/api/v1/learning', signal);
}

export function fetchScorecard(
  days = 7,
  namespace?: string,
  signal?: AbortSignal,
): Promise<ShadowScorecard> {
  const params = new URLSearchParams();
  params.set('days', String(days));
  if (namespace) params.set('namespace', namespace);
  return fetchJSON<ShadowScorecard>(`/api/v1/scorecard?${params.toString()}`, signal);
}

export function fetchSystemPause(signal?: AbortSignal): Promise<SystemPauseState> {
  return fetchJSON<SystemPauseState>('/api/v1/system/pause', signal);
}

type MutatingMethod = 'POST' | 'PUT' | 'PATCH' | 'DELETE';

async function mutateJSON<T>(
  method: MutatingMethod,
  url: string,
  body?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  const res = await fetch(url, {
    method,
    headers: {
      Accept: 'application/json',
      'Content-Type': 'application/json',
      [HEADER_FABER_ORIGIN]: FABER_ORIGIN_UI,
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal,
  });
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let payload: Record<string, unknown> | undefined;
    try {
      const raw = (await res.json()) as unknown;
      if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
        payload = raw as Record<string, unknown>;
        if (typeof payload.error === 'string' && payload.error.trim().length > 0) {
          msg = payload.error;
        }
      }
    } catch {
      // keep default HTTP status message
    }
    throw new APIError(res.status, msg, payload);
  }
  return (await res.json()) as T;
}

function postJSON<T>(url: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  return mutateJSON<T>('POST', url, body, signal);
}

export function setSystemPause(
  req: SystemPauseRequest,
  signal?: AbortSignal,
): Promise<SystemPauseState> {
  return postJSON<SystemPauseState>('/api/v1/system/pause', req, signal);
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

export function approveFleetRun(
  clusterId: string,
  runId: string,
  req?: FleetDecisionRequest,
  signal?: AbortSignal,
): Promise<FleetCommand> {
  return postJSON<FleetCommand>(
    `/api/v1/fleet/clusters/${encodeURIComponent(clusterId)}/runs/${encodeURIComponent(runId)}/approve`,
    req ?? {},
    signal,
  );
}

export function rejectFleetRun(
  clusterId: string,
  runId: string,
  req?: FleetDecisionRequest,
  signal?: AbortSignal,
): Promise<FleetCommand> {
  return postJSON<FleetCommand>(
    `/api/v1/fleet/clusters/${encodeURIComponent(clusterId)}/runs/${encodeURIComponent(runId)}/reject`,
    req ?? {},
    signal,
  );
}

export async function proposeLearningRules(
  req: LearningProposeRequest,
  signal?: AbortSignal,
): Promise<LearningProposeResult> {
  const data = await postJSON<LearningProposal | LearningProposeNoopResponse>(
    '/api/v1/learning/propose',
    req,
    signal,
  );
  if (
    data &&
    typeof data === 'object' &&
    'status' in data &&
    data.status === 'noop' &&
    !('id' in data)
  ) {
    const noop = data as LearningProposeNoopResponse;
    return {
      outcome: 'noop',
      reason: noop.reason || 'No eligible learning signals',
    };
  }
  return {
    outcome: 'created',
    proposal: data as LearningProposal,
  };
}

export function isSafeExternalURL(raw?: string): boolean {
  if (!raw) return false;
  return raw.startsWith('https://') || raw.startsWith('http://');
}

export function defaultSandboxTemplateForVariant(variant?: string): string | undefined {
  switch ((variant ?? '').trim().toLowerCase()) {
    case 'base':
      return 'faber-validator';
    case 'security':
      return 'faber-validator-security';
    case 'iac':
      return 'faber-validator-iac';
    default:
      return undefined;
  }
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
  const totalSec = Math.round(sec);
  const mins = Math.floor(totalSec / 60);
  const rem = totalSec % 60;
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

export function formatExpiryTime(iso?: string): string {
  if (!iso) return 'n/a';
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  const remainingSec = Math.round((ts - Date.now()) / 1000);
  if (remainingSec <= 0) {
    return `expired (${formatRelativeTime(iso)})`;
  }
  if (remainingSec < 60) return `in ${remainingSec}s`;
  const mins = Math.floor(remainingSec / 60);
  if (mins < 60) return `in ${mins}m`;
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  if (hours < 24) return remMins > 0 ? `in ${hours}h ${remMins}m` : `in ${hours}h`;
  const days = Math.floor(hours / 24);
  return `in ${days}d`;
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

export function formatTriggerSource(source?: string): string {
  switch ((source ?? '').trim().toLowerCase()) {
    case 'kubernetes':
      return 'K8s watch';
    case 'cron':
      return 'Cron';
    case 'pr_feedback':
      return 'PR feedback';
    case 'sync_api':
      return 'Sync API';
    case 'gui':
      return 'GUI';
    case 'manual':
      return 'Manual';
    case 'mcp':
      return 'MCP';
    case 'webhook':
      return 'Webhook';
    case 'cloudevent':
      return 'CloudEvent';
    case 'policy':
      return 'Policy route';
    case 'log_query':
      return 'Log query';
    case 'pod_log':
      return 'Pod log';
    case 'metric_query':
      return 'Metric query';
    case 'http_poll':
      return 'HTTP poll';
    case 'correlated':
      return 'Correlated';
    default:
      return source ? source.replace(/_/g, ' ') : '';
  }
}

export function formatTriggerOrigin(origin?: string): string {
  switch ((origin ?? '').trim().toLowerCase()) {
    case 'trigger':
      return 'trigger';
    case 'crd':
      return 'crd';
    case 'cli':
      return 'cli';
    case 'api':
      return 'api';
    case 'ui':
      return 'ui';
    default:
      return origin ? origin.trim() : '';
  }
}

export interface RunV140Meta {
  triggerOrigin?: TriggerOrigin;
  actor?: string;
  preCheckResult?: PreCheckResultStatus;
  trustVerdict?: TrustVerdictStatus;
  shadowPlan?: ShadowPlanStatus;
  actionResults: ActionResultStatus[];
  postCheckResult?: PostCheckResultStatus;
}

function asRecord(v: unknown): Record<string, unknown> | null {
  if (!v || typeof v !== 'object' || Array.isArray(v)) return null;
  return v as Record<string, unknown>;
}

function asString(v: unknown): string | undefined {
  return typeof v === 'string' && v.trim().length > 0 ? v.trim() : undefined;
}

function asStringArray(v: unknown): string[] {
  if (!Array.isArray(v)) return [];
  return v
    .filter((item): item is string => typeof item === 'string' && item.trim().length > 0)
    .map((s) => s.trim());
}

export function extractRunV140Meta(run: Run, steps: RunStep[] = []): RunV140Meta {
  let outputObj: Record<string, unknown> | null = null;
  if (run.outputJson) {
    try {
      outputObj = asRecord(JSON.parse(run.outputJson));
    } catch {
      outputObj = null;
    }
  }

  const triggerOrigin =
    asString(run.triggerOrigin) ??
    asString(outputObj?.triggerOrigin);

  const actor =
    asString(run.actor) ??
    asString(outputObj?.actor);

  let preCheckResult = run.preCheckResult;
  if (!preCheckResult && outputObj) {
    const rawPre = asRecord(outputObj.preCheckResult);
    if (rawPre && typeof rawPre.passed === 'boolean') {
      preCheckResult = {
        passed: rawPre.passed,
        shortCircuited:
          typeof rawPre.shortCircuited === 'boolean' ? rawPre.shortCircuited : rawPre.passed,
        checkName: asString(rawPre.checkName),
        summary: asString(rawPre.summary),
        evaluatedAt: asString(rawPre.evaluatedAt),
      };
    } else if (typeof outputObj.preCheckPassed === 'boolean') {
      preCheckResult = {
        passed: outputObj.preCheckPassed,
        shortCircuited: outputObj.preCheckPassed,
        summary: asString(outputObj.summary),
      };
    }
  }
  if (!preCheckResult) {
    const preStep = steps.find((s) => s.kind === 'pre_check' || s.kind === 'precheck');
    if (preStep?.payloadJson) {
      try {
        const parsed = asRecord(JSON.parse(preStep.payloadJson));
        if (parsed && typeof parsed.passed === 'boolean') {
          preCheckResult = {
            passed: parsed.passed,
            shortCircuited:
              typeof parsed.shortCircuited === 'boolean' ? parsed.shortCircuited : parsed.passed,
            checkName: asString(parsed.checkName),
            summary: asString(parsed.summary),
            evaluatedAt: preStep.createdAt,
          };
        }
      } catch {
        // ignore malformed step JSON
      }
    }
  }

  let trustVerdict = run.trustVerdict;
  if (!trustVerdict && outputObj) {
    const rawTrust = asRecord(outputObj.trustVerdict);
    if (rawTrust && (rawTrust.effectiveMode || rawTrust.requestedMode || typeof rawTrust.allowed === 'boolean')) {
      trustVerdict = {
        requestedMode: asString(rawTrust.requestedMode),
        effectiveMode: asString(rawTrust.effectiveMode),
        allowed: typeof rawTrust.allowed === 'boolean' ? rawTrust.allowed : true,
        reason: asString(rawTrust.reason),
        freezeWindow: asString(rawTrust.freezeWindow),
        decidedAt: asString(rawTrust.decidedAt),
      };
    }
  }

  let shadowPlan = run.shadowPlan;
  if (!shadowPlan && outputObj) {
    const rawPlan = asRecord(outputObj.shadowPlan);
    if (rawPlan) {
      const wouldExecute = asStringArray(rawPlan.wouldExecute);
      const targets = asStringArray(rawPlan.targets);
      const summary = asString(rawPlan.summary);
      if (wouldExecute.length > 0 || targets.length > 0 || summary) {
        shadowPlan = { wouldExecute, targets, summary };
      }
    }
  }

  let actionResults: ActionResultStatus[] = Array.isArray(run.actionResults)
    ? run.actionResults
    : [];
  if (actionResults.length === 0 && outputObj && Array.isArray(outputObj.actionResults)) {
    actionResults = outputObj.actionResults
      .map((item) => asRecord(item))
      .filter((r): r is Record<string, unknown> => r !== null)
      .map((r) => ({
        routeName: asString(r.routeName) ?? 'action',
        action: asString(r.action) ?? 'unknown',
        status: asString(r.status) ?? 'unknown',
        target: asString(r.target),
        message: asString(r.message),
        executedAt: asString(r.executedAt),
      }));
  }
  if (actionResults.length === 0) {
    const derived: ActionResultStatus[] = [];
    for (const s of steps) {
      if (s.kind !== 'action' || !s.payloadJson) continue;
      try {
        const parsed = asRecord(JSON.parse(s.payloadJson));
        if (!parsed) continue;
        derived.push({
          routeName: asString(parsed.routeName) ?? s.name ?? 'action',
          action: asString(parsed.action) ?? 'action',
          status: asString(parsed.status) ?? (parsed.shadow ? 'shadow' : 'succeeded'),
          target: asString(parsed.target),
          message: asString(parsed.message),
          executedAt: s.createdAt,
        });
      } catch {
        // ignore malformed step JSON
      }
    }
    actionResults = derived;
  }

  let postCheckResult = run.postCheckResult;
  if (!postCheckResult && outputObj) {
    const rawPost = asRecord(outputObj.postCheckResult);
    if (rawPost && typeof rawPost.passed === 'boolean') {
      postCheckResult = {
        passed: rawPost.passed,
        rolledBack: Boolean(rawPost.rolledBack),
        demoted: Boolean(rawPost.demoted),
        summary: asString(rawPost.summary),
        evaluatedAt: asString(rawPost.evaluatedAt),
      };
    }
  }

  return {
    triggerOrigin,
    actor,
    preCheckResult,
    trustVerdict,
    shadowPlan,
    actionResults,
    postCheckResult,
  };
}

function parseCorrelationObject(raw: unknown): CorrelationStatus | null {
  const rec = asRecord(raw);
  if (!rec) return null;
  const absorbedCount =
    typeof rec.absorbedCount === 'number' && Number.isFinite(rec.absorbedCount) && rec.absorbedCount > 0
      ? Math.floor(rec.absorbedCount)
      : 0;
  const affectedWorkloads = asStringArray(rec.affectedWorkloads);
  if (absorbedCount <= 0 && affectedWorkloads.length === 0) {
    return null;
  }
  return {
    groupId: asString(rec.groupId),
    groupBy: asString(rec.groupBy),
    absorbedCount,
    affectedWorkloads: affectedWorkloads.length > 0 ? affectedWorkloads : undefined,
    summary: asString(rec.summary),
    windowStartedAt: asString(rec.windowStartedAt),
    windowClosedAt: asString(rec.windowClosedAt),
  };
}

export function extractRunCorrelation(run: Run): CorrelationStatus | null {
  if (run.correlation) {
    const direct = parseCorrelationObject(run.correlation);
    if (direct) return direct;
  }
  for (const rawJson of [run.inputJson, run.outputJson]) {
    if (!rawJson) continue;
    try {
      const parsed = asRecord(JSON.parse(rawJson));
      if (!parsed) continue;
      const corr = parseCorrelationObject(parsed.correlation);
      if (corr) return corr;
    } catch {
      // ignore non-JSON payload
    }
  }
  return null;
}

export function formatTierLabel(
  tier: number,
  phase?: string,
  steps?: number,
): { label: string; longLabel: string; title: string } {
  if (phase === 'Skipped' && (steps ?? 0) === 0) {
    return {
      label: 'n/a',
      longLabel: 'Pre-execution skip',
      title: 'Skipped before execution tier allocation',
    };
  }
  if (tier === 1) {
    return {
      label: 'T1',
      longLabel: 'Tier 1 (Sandbox)',
      title: 'Tier 1: isolated gVisor sandbox with repository access',
    };
  }
  return {
    label: 'T0',
    longLabel: 'Tier 0 (Read-only)',
    title: 'Tier 0: read-only inspection without sandbox',
  };
}

export interface RunOutputSummary {
  action?: string;
  summary?: string;
  recommendedAction?: string;
}

export function parseRunOutputSummary(outputJson?: string): RunOutputSummary | null {
  if (!outputJson) return null;
  try {
    const parsed = JSON.parse(outputJson) as Record<string, unknown>;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    const action = typeof parsed.action === 'string' ? parsed.action.trim() : undefined;
    const summary = typeof parsed.summary === 'string' ? parsed.summary.trim() : undefined;
    const recommendedAction =
      typeof parsed.recommendedAction === 'string' ? parsed.recommendedAction.trim() : undefined;
    if (!action && !summary && !recommendedAction) return null;
    return { action, summary, recommendedAction };
  } catch {
    return null;
  }
}

export interface RunOutcomeHint {
  text: string;
  title?: string;
  tone: 'neutral' | 'error' | 'wait' | 'pass';
}

export function summarizeRunError(raw?: string): string {
  if (!raw) return '';
  const single = raw.replace(/\s+/g, ' ').trim();
  const lower = single.toLowerCase();
  if (lower.includes('condition cleared during settlewindow')) {
    return 'Condition cleared during settle';
  }
  if (lower.includes('policy cooldown window')) {
    return 'Policy cooldown active';
  }
  if (lower.includes('already exists for key')) {
    const match = single.match(/PR\s+#(\d+)/i);
    return match ? `Open PR #${match[1]} already exists` : 'Open PR already exists';
  }
  if (lower.includes('orphaned run')) {
    return 'Orphaned run (CR removed or restarted)';
  }
  if (lower.includes('policy gate denied diff')) {
    const match = single.match(/\[([a-z0-9_]+)\]/i);
    if (match) {
      return `Diff gate: ${match[1].replace(/_/g, ' ')}`;
    }
    return 'Diff gate denied changes';
  }
  if (lower.includes('context deadline exceeded') || lower.includes('timed out')) {
    return 'Request timed out';
  }
  if (lower.includes('circuit breaker') || lower.includes('spend cap')) {
    return 'Circuit breaker tripped';
  }
  if (single.length > 72) {
    return single.slice(0, 72).trimEnd();
  }
  return single;
}

export function summarizeRunOutcome(run: Run): RunOutcomeHint | null {
  if (run.phase === 'Skipped') {
    const text = summarizeRunError(run.error) || 'Skipped before execution';
    return { text, title: run.error || text, tone: 'neutral' };
  }
  if (run.phase === 'Cancelled') {
    const text = summarizeRunError(run.error) || 'Cancelled by operator';
    return { text, title: run.error || text, tone: 'wait' };
  }
  if (run.phase === 'Failed') {
    const text = summarizeRunError(run.error);
    return text ? { text, title: run.error, tone: 'error' } : null;
  }
  if (run.phase === 'Succeeded' && !run.prNumber && !run.prUrl) {
    const out = parseRunOutputSummary(run.outputJson);
    if (out?.action) {
      const act = out.action.toLowerCase();
      if (act === 'noop') {
        return {
          text: 'No action needed',
          title: out.summary || 'Agent reported no changes or alerts needed',
          tone: 'neutral',
        };
      }
      if (act === 'notify') {
        return {
          text: 'Finding reported',
          title: out.summary || 'Agent reported a finding for operator review',
          tone: 'wait',
        };
      }
      if (act === 'open_pr' && run.dryRun) {
        return {
          text: 'PR simulated (dry run)',
          title: out.summary || 'Dry run validated changes without opening a pull request',
          tone: 'pass',
        };
      }
      return {
        text: `Action: ${out.action}`,
        title: out.summary || out.action,
        tone: 'neutral',
      };
    }
    if (run.dryRun) {
      return { text: 'Dry run completed', tone: 'neutral' };
    }
  }
  return null;
}

export function computePRRunRoles(runs: Run[]): Map<string, 'opened' | 'updated'> {
  const groups = new Map<string, Run[]>();
  for (const r of runs) {
    if (!r.prNumber) continue;
    const key = `${r.repoName}#${r.prNumber}`;
    const list = groups.get(key);
    if (list) list.push(r);
    else groups.set(key, [r]);
  }
  const roles = new Map<string, 'opened' | 'updated'>();
  for (const list of groups.values()) {
    if (list.length < 2) continue;
    const sorted = [...list].sort(
      (a, b) => Date.parse(a.startedAt) - Date.parse(b.startedAt),
    );
    sorted.forEach((run, idx) => {
      roles.set(run.id, idx === 0 ? 'opened' : 'updated');
    });
  }
  return roles;
}

export function formatPassRate(succeeded: number, failed: number): string {
  const executed = succeeded + failed;
  if (executed <= 0) return 'n/a';
  return `${((succeeded / executed) * 100).toFixed(1)}%`;
}

function asFiniteNumber(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

export function parseFleetClusterSummary(summaryJson?: string): FleetClusterSummary | null {
  if (!summaryJson) return null;
  try {
    const rec = asRecord(JSON.parse(summaryJson));
    if (!rec) return null;
    return {
      activeRuns: asFiniteNumber(rec.activeRuns),
      pendingApprovals: asFiniteNumber(rec.pendingApprovals),
      runs7d: asFiniteNumber(rec.runs7d),
      runs30d: asFiniteNumber(rec.runs30d),
      totalRuns: asFiniteNumber(rec.totalRuns),
      costUsd7d: asFiniteNumber(rec.costUsd7d),
      costUsd30d: asFiniteNumber(rec.costUsd30d),
      totalCostUsd: asFiniteNumber(rec.totalCostUsd),
      paused: typeof rec.paused === 'boolean' ? rec.paused : undefined,
      pauseReason: asString(rec.pauseReason),
    };
  } catch {
    return null;
  }
}

export function parseFleetRunMeta(summaryJson?: string): FleetRunMeta | null {
  if (!summaryJson) return null;
  try {
    const rec = asRecord(JSON.parse(summaryJson));
    if (!rec) return null;
    return {
      name: asString(rec.name),
      repoName: asString(rec.repoName),
      triggerSource: asString(rec.triggerSource),
      approvalsCount: asFiniteNumber(rec.approvalsCount),
      requiredApprovals: asFiniteNumber(rec.requiredApprovals),
      expiresAt: asString(rec.expiresAt),
    };
  } catch {
    return null;
  }
}

export interface RunApprovalProgressHint {
  votes: number;
  required: number;
}

export function extractRunApprovalHint(run: Run): RunApprovalProgressHint | null {
  if (run.approval) {
    const required = Math.max(1, run.approval.requiredApprovals ?? 1);
    const votes = run.approval.approvals?.length ?? 0;
    if (required > 1 || votes > 0) {
      return { votes, required };
    }
  }
  if (run.outputJson) {
    try {
      const rec = asRecord(JSON.parse(run.outputJson));
      const ap = asRecord(rec?.approval);
      if (ap) {
        const required = Math.max(1, asFiniteNumber(ap.requiredApprovals) ?? 1);
        const votes = Array.isArray(ap.approvals)
          ? ap.approvals.length
          : (asFiniteNumber(ap.approvalsCount) ?? 0);
        if (required > 1 || votes > 0) {
          return { votes, required };
        }
      }
    } catch {
      // ignore non-JSON output
    }
  }
  return null;
}

export type ApprovalErrorKind =
  | 'distinct-approver'
  | 'ownership-acl'
  | 'duplicate-vote'
  | 'conflict'
  | 'error';

export interface ClassifiedApprovalError {
  kind: ApprovalErrorKind;
  tone: 'error' | 'warn';
  title: string;
  message: string;
  guidance?: string;
  shouldRefresh: boolean;
}

export function classifyApprovalError(err: unknown): ClassifiedApprovalError {
  if (err instanceof APIError) {
    const lower = err.message.toLowerCase();
    if (err.status === 403) {
      if (lower.includes('distinct approver') || lower.includes('triggered')) {
        return {
          kind: 'distinct-approver',
          tone: 'error',
          title: 'Distinct approver required',
          message: err.message,
          guidance: 'A different authorized approver must approve a run that you triggered.',
          shouldRefresh: false,
        };
      }
      if (lower.includes('ownership acl') || lower.includes('authorized owner') || lower.includes('approver')) {
        return {
          kind: 'ownership-acl',
          tone: 'error',
          title: 'Ownership ACL denied',
          message: err.message,
          guidance: lower.includes('authentication') || lower.includes('trusted proxy')
            ? 'Authenticate via OIDC, Kubernetes token, or trusted proxy headers to satisfy policy ownership ACLs.'
            : 'Your user or group is not listed in this policy or ActionProfile approvers list.',
          shouldRefresh: false,
        };
      }
      return {
        kind: 'ownership-acl',
        tone: 'error',
        title: 'Access denied',
        message: err.message,
        shouldRefresh: false,
      };
    }
    if (err.status === 409) {
      const alreadyVoted =
        err.data?.alreadyVoted === true || lower.includes('already voted');
      if (alreadyVoted) {
        return {
          kind: 'duplicate-vote',
          tone: 'warn',
          title: 'Already voted',
          message: err.message,
          guidance: 'Your approval vote is already recorded. Another authorized approver is needed to reach quorum.',
          shouldRefresh: true,
        };
      }
      return {
        kind: 'conflict',
        tone: 'warn',
        title: 'Approval state changed',
        message: err.message,
        guidance: 'The checkpoint was updated elsewhere. Run detail has been refreshed.',
        shouldRefresh: true,
      };
    }
    return {
      kind: 'error',
      tone: 'error',
      title: 'Approval request failed',
      message: err.message,
      shouldRefresh: false,
    };
  }
  return {
    kind: 'error',
    tone: 'error',
    title: 'Approval request failed',
    message: err instanceof Error ? err.message : 'Unexpected error submitting approval decision',
    shouldRefresh: false,
  };
}
