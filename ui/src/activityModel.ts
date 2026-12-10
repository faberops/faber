import type { Evidence, Run, RunStep } from './types';

export type ActorKind =
  | 'triage'
  | 'planner'
  | 'codemode'
  | 'openshell'
  | 'gvisor'
  | 'tool'
  | 'verifier'
  | 'approval'
  | 'forge';

export type StageKey = 'triage' | 'investigate' | 'sandbox' | 'verify' | 'publish';

export type ChipKind =
  | 'k8s'
  | 'repo'
  | 'pr'
  | 'model'
  | 'egress'
  | 'broker'
  | 'blocked'
  | 'tool'
  | 'file'
  | 'policy'
  | 'zero-egress'
  | 'script';

export interface EntityChip {
  kind: ChipKind;
  label: string;
}

export interface ActivityBranchItem {
  id: string;
  actor: ActorKind;
  label: string;
  target?: string;
  durationMs?: number;
  status: 'ok' | 'bad' | 'blocked' | 'active';
  detail?: string;
}

export interface OpenShellInfo {
  runtime: string;
  sandboxName?: string;
  egressAllowlist: string[];
  providers: string[];
  blockedEgress: string[];
  landlock: boolean;
  credentialHandle?: string;
  command?: string;
  exitCode?: number;
}

export interface CodeModeInfo {
  description?: string;
  script?: string;
  executionSteps?: number;
  nestedToolCalls: number;
  resultBytes?: number;
  toolsInvoked: string[];
  logs: string[];
}

export interface ActivityItem {
  id: string;
  seq: number;
  stage: StageKey;
  actor: ActorKind;
  actorLabel: string;
  verb: string;
  summary?: string;
  chips: EntityChip[];
  branches: ActivityBranchItem[];
  durationMs: number;
  costUsd: number;
  createdAt?: string;
  status: 'ok' | 'warn' | 'bad' | 'active';
  openShell?: OpenShellInfo;
  codeMode?: CodeModeInfo;
  fields: { label: string; value: string }[];
  rawSteps: RunStep[];
}

export interface ActivityStage {
  key: StageKey;
  label: string;
  items: ActivityItem[];
}

interface ParsedPayload {
  obj: Record<string, unknown> | null;
  raw?: string;
}

const STAGE_LABELS: Record<StageKey, string> = {
  triage: 'Triage',
  investigate: 'Investigate',
  sandbox: 'Sandbox',
  verify: 'Verify',
  publish: 'Publish',
};

const ACTOR_LABELS: Record<ActorKind, string> = {
  triage: 'Triage',
  planner: 'Planner',
  codemode: 'Codemode',
  openshell: 'OpenShell',
  gvisor: 'gVisor',
  tool: 'Connector',
  verifier: 'Verifier',
  approval: 'Approval',
  forge: 'Forge',
};

function parseJSON(raw?: string): ParsedPayload {
  if (!raw) return { obj: null };
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return { obj: parsed as Record<string, unknown>, raw };
    }
  } catch {
    // Non-JSON payload kept as raw string.
  }
  return { obj: null, raw };
}

function asString(v: unknown): string {
  return typeof v === 'string' ? v.trim() : '';
}

function asStringList(v: unknown): string[] {
  if (!Array.isArray(v)) return [];
  return v.map((x) => (typeof x === 'string' ? x.trim() : '')).filter(Boolean);
}

function asNumber(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

function asBool(v: unknown): boolean | undefined {
  return typeof v === 'boolean' ? v : undefined;
}

function shortModelName(model?: string): string {
  if (!model) return '';
  const parts = model.split('/');
  return parts[parts.length - 1] || model;
}

function stageForStep(kind: string): StageKey {
  switch (kind) {
    case 'pre_check':
      return 'triage';
    case 'llm_turn':
    case 'tool_call':
    case 'tool_result':
      return 'investigate';
    case 'sandbox_exec':
    case 'extract_diff':
      return 'sandbox';
    case 'diff_gate':
    case 'verifier':
      return 'verify';
    case 'pr_sync':
    case 'approval':
    case 'pr_feedback':
    case 'action':
      return 'publish';
    default:
      return 'investigate';
  }
}

function isErrorPayload(obj: Record<string, unknown> | null, raw?: string): boolean {
  if (obj) {
    if (obj.isError === true || obj.failed === true) return true;
    const errVal = asString(obj.error);
    if (errVal !== '') return true;
    const exitCode = asNumber(obj.exitCode);
    if (exitCode !== undefined && exitCode !== 0 && obj.egressBlocked !== true) return true;
  }
  if (raw && /"(error|failed)"\s*:\s*(true|"[^"]+")/.test(raw)) return true;
  return false;
}

function extractReadableFields(obj: Record<string, unknown> | null, raw?: string, skipKeys?: Set<string>): { label: string; value: string }[] {
  const rows: { label: string; value: string }[] = [];
  if (!obj) {
    if (raw) rows.push({ label: 'Output', value: raw });
    return rows;
  }
  for (const [k, v] of Object.entries(obj)) {
    if (skipKeys?.has(k)) continue;
    if (v === undefined || v === null || v === '') continue;
    if (Array.isArray(v) && v.length === 0) continue;
    const prettyKey = k.replace(/([A-Z])/g, ' $1').replace(/_/g, ' ').trim();
    const capKey = prettyKey.charAt(0).toUpperCase() + prettyKey.slice(1);
    const val =
      typeof v === 'string'
        ? v
        : typeof v === 'number' || typeof v === 'boolean'
          ? String(v)
          : JSON.stringify(v);
    rows.push({ label: capKey, value: val });
  }
  return rows;
}

function parseNestedCalls(v: unknown): ActivityBranchItem[] {
  if (!Array.isArray(v)) return [];
  const out: ActivityBranchItem[] = [];
  for (let i = 0; i < v.length; i++) {
    const raw = v[i];
    if (!raw || typeof raw !== 'object') continue;
    const rec = raw as Record<string, unknown>;
    const tool = asString(rec.tool) || asString(rec.starlarkName) || `call-${i + 1}`;
    const starlarkName = asString(rec.starlarkName);
    const durationMs = asNumber(rec.durationMs);
    const isErr = rec.isError === true;
    const target = asString(rec.target) || asString(rec.summary) || undefined;
    out.push({
      id: `cm-${i}-${tool}`,
      actor: tool.startsWith('sandbox_') ? 'gvisor' : 'tool',
      label: starlarkName && starlarkName !== tool ? starlarkName : tool,
      target,
      durationMs,
      status: isErr ? 'bad' : 'ok',
    });
  }
  return out;
}

function mergePayloads(a: Record<string, unknown> | null, b: Record<string, unknown> | null): Record<string, unknown> | null {
  if (!a && !b) return null;
  return { ...(a ?? {}), ...(b ?? {}) };
}

function isCodeModeStep(step: RunStep, payload: Record<string, unknown> | null): boolean {
  if (step.name === 'run_script') return true;
  if (payload?.codeMode === true) return true;
  if (Array.isArray(payload?.nestedCalls)) return true;
  return false;
}

function isOpenShellStep(step: RunStep, payload: Record<string, unknown> | null, evidence?: Evidence): boolean {
  if (step.kind !== 'sandbox_exec') return false;
  const sb = asString(payload?.sandbox).toLowerCase();
  if (sb === 'openshell') return true;
  if (Array.isArray(payload?.egressAllowlist) || Array.isArray(payload?.providers) || payload?.landlock === true || payload?.egressBlocked === true || Array.isArray(payload?.blockedEgress)) {
    return true;
  }
  if (evidence?.sandboxClass?.toLowerCase() === 'openshell' && step.name !== 'fetch_repo_bundle') {
    return true;
  }
  return false;
}

function commandString(step: RunStep, payload: Record<string, unknown> | null): string {
  const fromPayload = payload?.command;
  if (typeof fromPayload === 'string' && fromPayload.trim()) return fromPayload.trim();
  if (Array.isArray(fromPayload)) {
    const joined = fromPayload.map((c) => String(c)).join(' ').trim();
    if (joined) return joined;
  }
  return step.name?.trim() || '';
}

function buildStepItem(
  stepsGroup: RunStep[],
  run: Run | null,
  evidence: Evidence | undefined,
  isActiveLast: boolean,
): ActivityItem {
  const first = stepsGroup[0];
  const last = stepsGroup[stepsGroup.length - 1];
  const parsedFirst = parseJSON(first.payloadJson);
  const parsedLast = stepsGroup.length > 1 ? parseJSON(last.payloadJson) : { obj: null, raw: undefined };
  const payload = mergePayloads(parsedFirst.obj, parsedLast.obj);
  const rawFallback = parsedLast.raw ?? parsedFirst.raw;

  const durationMs = stepsGroup.reduce((sum, s) => sum + (s.durationMs ?? 0), 0);
  const costUsd = stepsGroup.reduce((sum, s) => sum + (s.costUsd ?? 0), 0);
  const createdAt = first.createdAt || last.createdAt;
  const stage = stageForStep(first.kind);
  const summary = asString(payload?.summary) || asString(payload?.description) || undefined;
  const hasErr = isErrorPayload(payload, rawFallback);

  let actor: ActorKind = 'tool';
  let verb = '';
  const chips: EntityChip[] = [];
  const branches: ActivityBranchItem[] = [];
  let openShell: OpenShellInfo | undefined;
  let codeMode: CodeModeInfo | undefined;
  let status: ActivityItem['status'] = isActiveLast ? 'active' : hasErr ? 'bad' : 'ok';

  const skipDetailKeys = new Set<string>(['summary']);

  if (first.kind === 'pre_check') {
    actor = 'triage';
    verb = summary || 'evaluated trigger signal at zero model cost';
    const pod = asString(payload?.pod);
    if (pod) chips.push({ kind: 'k8s', label: pod });
    const targetObj = asString(payload?.target);
    if (targetObj && targetObj !== pod) chips.push({ kind: 'k8s', label: targetObj });
  } else if (isCodeModeStep(first, payload)) {
    actor = 'codemode';
    const nested = parseNestedCalls(payload?.nestedCalls);
    const toolsInvoked = asStringList(payload?.toolsInvoked);
    const callCount = asNumber(payload?.nestedToolCalls) ?? (nested.length || toolsInvoked.length);
    const execSteps = asNumber(payload?.executionSteps);
    const script = asString(payload?.script) || undefined;
    const desc = asString(payload?.description) || undefined;
    const logs = asStringList(payload?.logs);
    const resultBytes = asNumber(payload?.resultBytes);

    if (nested.length > 0) {
      branches.push(...nested);
    } else if (toolsInvoked.length > 0) {
      toolsInvoked.forEach((t, idx) => {
        branches.push({
          id: `cm-tool-${idx}-${t}`,
          actor: 'tool',
          label: t,
          status: hasErr ? 'bad' : 'ok',
        });
      });
    }

    verb = desc
      ? desc
      : callCount > 0
        ? `ran ${callCount} ${callCount === 1 ? 'tool call' : 'tool calls'} in one Starlark script`
        : 'ran a hermetic Starlark script';
    if (callCount > 0) {
      chips.push({ kind: 'script', label: `${callCount} batched` });
    }
    if (execSteps !== undefined && execSteps > 0) {
      chips.push({ kind: 'tool', label: `${execSteps} steps` });
    }

    codeMode = {
      description: desc,
      script,
      executionSteps: execSteps,
      nestedToolCalls: callCount,
      resultBytes,
      toolsInvoked,
      logs,
    };
    ['codeMode', 'nestedCalls', 'toolsInvoked', 'nestedToolCalls', 'executionSteps', 'script', 'logs', 'resultBytes', 'description', 'durationMs'].forEach((k) =>
      skipDetailKeys.add(k),
    );
  } else if (first.kind === 'llm_turn') {
    actor = 'planner';
    verb = summary || 'planned the next step';
    const model = shortModelName(first.model || run?.modelPrimary);
    if (model) chips.push({ kind: 'model', label: model });
  } else if (first.kind === 'sandbox_exec' && first.name === 'fetch_repo_bundle') {
    actor = 'forge';
    const repo = asString(payload?.repository) || run?.repoName;
    const branch = asString(payload?.branch);
    verb = branch ? `fetched repository bundle from branch ${branch}` : 'fetched repository bundle';
    if (repo) chips.push({ kind: 'repo', label: repo });
  } else if (isOpenShellStep(first, payload, evidence)) {
    actor = 'openshell';
    const cmd = commandString(first, payload);
    const egressAllowlist = asStringList(payload?.egressAllowlist);
    const allowHosts = egressAllowlist.length > 0 ? egressAllowlist : (evidence?.egressHosts ?? []);
    const providers = asStringList(payload?.providers);
    const providerList = providers.length > 0 ? providers : (evidence?.sandboxProviders ?? []);
    const blockedList = asStringList(payload?.blockedEgress);
    const blockedFlag = asBool(payload?.egressBlocked) === true;
    const landlock = asBool(payload?.landlock) ?? true;
    const credentialHandle = asString(payload?.credentialHandle) || undefined;
    const exitCode = asNumber(payload?.exitCode);

    verb = summary || (cmd ? `validated ${cmd}` : 'validated change inside OpenShell sandbox');

    if (allowHosts.length > 0) {
      allowHosts.forEach((h) => chips.push({ kind: 'egress', label: h }));
    } else {
      chips.push({ kind: 'zero-egress', label: 'Zero egress' });
    }
    providerList.forEach((prov) => chips.push({ kind: 'broker', label: prov }));
    blockedList.forEach((host) => chips.push({ kind: 'blocked', label: `Blocked ${host}` }));
    if (blockedFlag && blockedList.length === 0) {
      chips.push({ kind: 'blocked', label: 'Egress blocked' });
    }

    // Build branched policy & boundary sub-items on the SVG rail.
    if (allowHosts.length > 0) {
      branches.push({
        id: `os-allow-${first.id}`,
        actor: 'openshell',
        label: 'Allowlisted egress',
        target: allowHosts.join(', '),
        status: 'ok',
      });
    }
    if (providerList.length > 0) {
      branches.push({
        id: `os-broker-${first.id}`,
        actor: 'openshell',
        label: 'Brokered credentials',
        target: credentialHandle ? `${providerList.join(', ')} (handle only)` : providerList.join(', '),
        status: 'ok',
      });
    }
    if (blockedList.length > 0 || blockedFlag) {
      branches.push({
        id: `os-blocked-${first.id}`,
        actor: 'openshell',
        label: 'Supervisor blocked egress',
        target: blockedList.length > 0 ? `${blockedList.join(', ')} (EACCES)` : 'connect denied (EACCES)',
        status: 'blocked',
      });
    }

    openShell = {
      runtime: 'OpenShell',
      sandboxName: asString(payload?.sandboxName) || evidence?.sandboxClaimName,
      egressAllowlist: allowHosts,
      providers: providerList,
      blockedEgress: blockedList,
      landlock,
      credentialHandle,
      command: cmd || undefined,
      exitCode,
    };
    ['sandbox', 'egressAllowlist', 'providers', 'blockedEgress', 'egressBlocked', 'landlock', 'credentialHandle', 'command', 'exitCode'].forEach((k) =>
      skipDetailKeys.add(k),
    );
  } else if (first.kind === 'sandbox_exec') {
    actor = 'gvisor';
    const cmd = commandString(first, payload);
    verb = summary || (cmd ? `ran ${cmd}` : 'validated diff in zero-egress sandbox');
    chips.push({ kind: 'zero-egress', label: 'Zero egress' });
    if (cmd && !verb.includes(cmd)) chips.push({ kind: 'tool', label: cmd });
  } else if (first.kind === 'extract_diff') {
    actor = 'gvisor';
    const files = asNumber(payload?.files);
    const added = asNumber(payload?.added);
    const removed = asNumber(payload?.removed);
    verb = summary || 'extracted repository diff from sandbox';
    if (files !== undefined) {
      const counts = added !== undefined || removed !== undefined ? ` +${added ?? 0} -${removed ?? 0}` : '';
      chips.push({ kind: 'file', label: `${files} ${files === 1 ? 'file' : 'files'}${counts}` });
    }
  } else if (first.kind === 'diff_gate') {
    actor = 'verifier';
    verb = summary || 'checked blast-radius and secret scan gates';
    const allowedPath = asString(payload?.allowedPath);
    if (allowedPath) chips.push({ kind: 'policy', label: allowedPath });
  } else if (first.kind === 'verifier') {
    actor = 'verifier';
    verb = summary || 'independently verified proposed change';
    const model = shortModelName(first.model);
    if (model) chips.push({ kind: 'model', label: model });
  } else if (first.kind === 'approval') {
    actor = 'approval';
    status = isActiveLast ? 'active' : 'warn';
    verb = summary || 'paused for HITL approval';
    const policy = asString(payload?.policy);
    if (policy) chips.push({ kind: 'policy', label: policy });
  } else if (first.kind === 'pr_sync' || first.kind === 'pr_feedback') {
    actor = 'forge';
    verb = summary || (first.kind === 'pr_sync' ? 'synced pull request on forge' : 'ingested pull request feedback');
    if (run?.prNumber) chips.push({ kind: 'pr', label: `PR #${run.prNumber}` });
    if (run?.repoName) chips.push({ kind: 'repo', label: run.repoName });
  } else {
    actor = 'tool';
    const toolName = first.name || first.kind;
    verb = summary || `invoked ${toolName}`;
    if (toolName) chips.push({ kind: 'tool', label: toolName });
  }

  return {
    id: first.id,
    seq: first.seq,
    stage,
    actor,
    actorLabel: ACTOR_LABELS[actor],
    verb,
    summary,
    chips,
    branches,
    durationMs,
    costUsd,
    createdAt,
    status,
    openShell,
    codeMode,
    fields: extractReadableFields(payload, rawFallback, skipDetailKeys),
    rawSteps: stepsGroup,
  };
}

/**
 * Converts a chronological list of raw RunSteps into stage-grouped Activity Log
 * entries with paired tool_call/tool_result steps, Codemode call branches, and
 * OpenShell policy/egress/broker visualization metadata.
 */
export function buildActivityStages(
  run: Run | null,
  steps: RunStep[],
  evidence: Evidence | undefined,
  running: boolean,
): ActivityStage[] {
  if (!steps.length) return [];

  // Pair sequential tool_call + tool_result with identical tool name.
  const grouped: RunStep[][] = [];
  for (let i = 0; i < steps.length; i++) {
    const cur = steps[i];
    const next = steps[i + 1];
    if (
      cur.kind === 'tool_call' &&
      next &&
      next.kind === 'tool_result' &&
      cur.name &&
      cur.name === next.name
    ) {
      grouped.push([cur, next]);
      i++;
    } else {
      grouped.push([cur]);
    }
  }

  const stages: ActivityStage[] = [];
  for (let i = 0; i < grouped.length; i++) {
    const isLast = running && i === grouped.length - 1;
    const item = buildStepItem(grouped[i], run, evidence, isLast);
    const prevStage = stages[stages.length - 1];
    if (prevStage && prevStage.key === item.stage) {
      prevStage.items.push(item);
    } else {
      stages.push({
        key: item.stage,
        label: STAGE_LABELS[item.stage],
        items: [item],
      });
    }
  }
  return stages;
}

export function formatStepTime(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
}
