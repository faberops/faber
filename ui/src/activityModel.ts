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

export type StageKey = 'setup' | 'triage' | 'investigate' | 'sandbox' | 'verify' | 'publish';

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
  egressBlocked: boolean;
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
  setup: 'Setup',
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
  gvisor: 'Sandbox',
  tool: 'Tool',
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

export function shortModelName(model?: string): string {
  if (!model) return '';
  const parts = model.split('/');
  return parts[parts.length - 1] || model;
}

function firstSentence(text: string, maxLen = 115): string {
  const flat = text.replace(/\s+/g, ' ').trim();
  if (!flat) return '';
  const m = flat.match(/^(.+?[.!?])(?:\s|$)/);
  const candidate = m && m[1].length >= 18 ? m[1] : flat;
  if (candidate.length <= maxLen) return candidate;
  return candidate.slice(0, maxLen - 1).trimEnd();
}

function stripShellWrapper(cmd: string): string {
  const s = cmd.trim();
  if (s.startsWith('sh -c ')) return s.slice(6).trim();
  if (s.startsWith('/bin/sh -c ')) return s.slice(11).trim();
  if (s.startsWith('bash -c ')) return s.slice(8).trim();
  return s;
}

function compactCommand(cmd: string, maxLen = 76): string {
  const cleaned = stripShellWrapper(cmd).replace(/\s+/g, ' ').trim();
  if (cleaned.length <= maxLen) return cleaned;
  // Prefer stopping cleanly before a shell pipeline or && separator when near the limit.
  const cut = cleaned.slice(0, maxLen);
  const pipeIdx = cut.lastIndexOf(' && ');
  if (pipeIdx > 20) return cut.slice(0, pipeIdx);
  return cut.trimEnd();
}

function shortPath(p: string): string {
  const clean = p.replace(/^\/+/, '').trim();
  const segs = clean.split('/').filter(Boolean);
  if (segs.length <= 2) return clean;
  return segs.slice(-2).join('/');
}

function isValidationOrMutationCommand(cmd: string): boolean {
  const s = stripShellWrapper(cmd).toLowerCase();
  return /^(kubeconform|helm|kustomize|flate|pluto|trivy|kyverno|tofu|terraform|npm|pnpm|go\s+(test|vet|build)|pytest|mvn|cargo|dotnet)\b/.test(s);
}

function stageForGroup(stepsGroup: RunStep[], payload: Record<string, unknown> | null): StageKey {
  const first = stepsGroup[0];
  if (first.kind === 'pre_check') return 'triage';
  if (first.kind === 'sandbox_exec' && (first.name === 'fetch_repo_bundle' || first.name === 'fetch_pr_diff' || first.name === 'gather_pr_checks')) return 'setup';
  if (first.kind === 'extract_diff') return 'sandbox';
  if (first.kind === 'diff_gate' || first.kind === 'verifier') return 'verify';
  if (first.kind === 'pr_sync' || first.kind === 'approval' || first.kind === 'pr_feedback' || first.kind === 'action') {
    return 'publish';
  }
  // Distinguish read-only sandbox investigation (git log/show/read_file/list_files) from validation/edits!
  if (first.name === 'sandbox_write_file' || first.name === 'sandbox_delete_file') return 'sandbox';
  if (first.name === 'sandbox_read_file' || first.name === 'sandbox_list_files' || first.name === 'sandbox_search') {
    return 'investigate';
  }
  const hasSandboxExec = stepsGroup.some((s) => s.kind === 'sandbox_exec');
  if (hasSandboxExec) {
    if (isOpenShellStep(stepsGroup, payload, undefined)) return 'sandbox';
    const cmd = commandString(stepsGroup, payload);
    return isValidationOrMutationCommand(cmd) ? 'sandbox' : 'investigate';
  }
  return 'investigate';
}

function isErrorPayload(obj: Record<string, unknown> | null, raw: string | undefined, kind: string): boolean {
  if (obj) {
    if (obj.isError === true || obj.failed === true) return true;
    const errVal = asString(obj.error);
    if (errVal !== '') return true;
    const exitCode = asNumber(obj.exitCode);
    // A pre-check can report the workload's exit code, not a tool failure.
    if (kind !== 'pre_check' && exitCode !== undefined && exitCode !== 0 && obj.egressBlocked !== true) return true;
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

function mergeGroupPayloads(group: RunStep[]): { obj: Record<string, unknown> | null; raw?: string } {
  let merged: Record<string, unknown> | null = null;
  let lastRaw: string | undefined;
  for (const st of group) {
    const p = parseJSON(st.payloadJson);
    if (p.raw) lastRaw = p.raw;
    if (p.obj) {
      merged = { ...(merged ?? {}), ...p.obj };
    }
  }
  return { obj: merged, raw: lastRaw };
}

function isCodeModeStep(group: RunStep[], payload: Record<string, unknown> | null): boolean {
  if (group.some((s) => s.name === 'run_script')) return true;
  if (payload?.codeMode === true) return true;
  if (Array.isArray(payload?.nestedCalls)) return true;
  return false;
}

function isOpenShellStep(group: RunStep[], payload: Record<string, unknown> | null, evidence?: Evidence): boolean {
  const hasSandboxExec = group.some((s) => s.kind === 'sandbox_exec');
  if (!hasSandboxExec) return false;
  if (group[0].name === 'fetch_repo_bundle') return false;
  const sb = asString(payload?.sandbox).toLowerCase();
  if (sb === 'openshell') return true;
  if (
    Array.isArray(payload?.egressAllowlist) ||
    Array.isArray(payload?.providers) ||
    payload?.landlock === true ||
    payload?.egressBlocked === true ||
    Array.isArray(payload?.blockedEgress)
  ) {
    return true;
  }
  if (evidence?.sandboxClass?.toLowerCase() === 'openshell') {
    return true;
  }
  return false;
}

function commandString(group: RunStep[], payload: Record<string, unknown> | null): string {
  // Prefer tool_call's clean command string over sandbox_exec's ["sh","-c",...] array when both exist.
  for (const s of group) {
    if (s.kind === 'tool_call') {
      const p = parseJSON(s.payloadJson).obj;
      const c = asString(p?.command);
      if (c) return c;
    }
  }
  const fromPayload = payload?.command;
  if (typeof fromPayload === 'string' && fromPayload.trim()) return fromPayload.trim();
  if (Array.isArray(fromPayload)) {
    const parts = fromPayload.map((c) => String(c));
    if (parts.length >= 3 && (parts[0] === 'sh' || parts[0] === '/bin/sh' || parts[0] === 'bash') && parts[1] === '-c') {
      return parts.slice(2).join(' ').trim();
    }
    const joined = parts.join(' ').trim();
    if (joined) return joined;
  }
  for (const s of group) {
    if (s.kind === 'sandbox_exec' && s.name) return stripShellWrapper(s.name);
  }
  return group[0].name?.trim() || '';
}

function buildStepItem(
  stepsGroup: RunStep[],
  run: Run | null,
  evidence: Evidence | undefined,
  isActiveLast: boolean,
): ActivityItem {
  const first = stepsGroup[0];
  const last = stepsGroup[stepsGroup.length - 1];
  const { obj: payload, raw: rawFallback } = mergeGroupPayloads(stepsGroup);

  // When a sandbox_run_cmd triple [tool_call, sandbox_exec, tool_result] is collapsed,
  // sandbox_exec and tool_result measure the same wall time: take max instead of double-counting!
  const isSandboxTriple =
    stepsGroup.length === 3 &&
    stepsGroup[0].kind === 'tool_call' &&
    stepsGroup[1].kind === 'sandbox_exec' &&
    stepsGroup[2].kind === 'tool_result';
  const durationMs = isSandboxTriple
    ? Math.max(stepsGroup[1].durationMs ?? 0, stepsGroup[2].durationMs ?? 0)
    : stepsGroup.reduce((sum, s) => sum + (s.durationMs ?? 0), 0);
  const costUsd = stepsGroup.reduce((sum, s) => sum + (s.costUsd ?? 0), 0);
  const createdAt = first.createdAt || last.createdAt;
  const stage = stageForGroup(stepsGroup, payload);
  const summary = asString(payload?.summary) || asString(payload?.description) || undefined;
  const hasErr = isErrorPayload(payload, rawFallback, first.kind);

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
  } else if (isCodeModeStep(stepsGroup, payload)) {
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
    const contentText = firstSentence(asString(payload?.content));
    const reasonText = firstSentence(asString(payload?.reasoning));
    const tcCount = asNumber(payload?.toolCalls);
    verb =
      summary ||
      contentText ||
      reasonText ||
      (tcCount && tcCount > 0 ? `dispatched ${tcCount} ${tcCount === 1 ? 'tool call' : 'tool calls'}` : 'planned the next step');
    // Only attach a model chip when it differs from run.modelPrimary (avoids repeating the same model on 20 turns).
    const model = shortModelName(first.model);
    const primary = shortModelName(run?.modelPrimary);
    if (model && (!primary || model !== primary)) {
      chips.push({ kind: 'model', label: model });
    }
  } else if (first.kind === 'sandbox_exec' && first.name === 'fetch_repo_bundle') {
    actor = 'forge';
    const repo = asString(payload?.repository) || run?.repoName;
    const branch = asString(payload?.branch);
    verb = branch ? `fetched branch ${branch} from` : 'fetched repository bundle from';
    if (repo) chips.push({ kind: 'repo', label: repo });
  } else if (isOpenShellStep(stepsGroup, payload, evidence)) {
    actor = 'openshell';
    const cmd = commandString(stepsGroup, payload);
    const egressAllowlist = asStringList(payload?.egressAllowlist);
    const allowHosts = egressAllowlist.length > 0 ? egressAllowlist : (evidence?.egressHosts ?? []);
    const providers = asStringList(payload?.providers);
    const providerList = providers.length > 0 ? providers : (evidence?.sandboxProviders ?? []);
    const blockedList = asStringList(payload?.blockedEgress);
    const blockedFlag = asBool(payload?.egressBlocked) === true;
    const landlock = asBool(payload?.landlock) === true;
    const credentialHandle = asString(payload?.credentialHandle) || undefined;
    const exitCode = asNumber(payload?.exitCode);

    verb = summary || (cmd ? `ran ${compactCommand(cmd)}` : 'validated change inside OpenShell');

    if (allowHosts.length > 0) {
      allowHosts.forEach((h) => chips.push({ kind: 'egress', label: h }));
    }
    providerList.forEach((prov) => chips.push({ kind: 'broker', label: prov }));
    blockedList.forEach((host) => chips.push({ kind: 'blocked', label: `Blocked ${host}` }));
    if (blockedFlag && blockedList.length === 0) {
      chips.push({ kind: 'blocked', label: 'Egress blocked' });
    }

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
      egressBlocked: blockedFlag || blockedList.length > 0,
      landlock,
      credentialHandle,
      command: cmd || undefined,
      exitCode,
    };
    ['sandbox', 'egressAllowlist', 'providers', 'blockedEgress', 'egressBlocked', 'landlock', 'credentialHandle', 'command', 'exitCode'].forEach((k) =>
      skipDetailKeys.add(k),
    );
  } else if (stepsGroup.some((s) => s.kind === 'sandbox_exec') || first.name === 'sandbox_run_cmd') {
    actor = 'gvisor';
    const cmd = commandString(stepsGroup, payload);
    verb = summary || (cmd ? `ran` : 'validated diff in sandbox');
    if (cmd && !summary) {
      chips.push({ kind: 'tool', label: compactCommand(cmd) });
    }
  } else if (first.name === 'sandbox_read_file') {
    actor = 'gvisor';
    const p = asString(payload?.path);
    verb = 'read';
    if (p) chips.push({ kind: 'file', label: shortPath(p) });
  } else if (first.name === 'sandbox_list_files') {
    actor = 'gvisor';
    const p = asString(payload?.path) || '.';
    verb = 'listed';
    chips.push({ kind: 'file', label: p });
  } else if (first.name === 'sandbox_write_file') {
    actor = 'gvisor';
    const p = asString(payload?.path);
    verb = 'edited';
    if (p) chips.push({ kind: 'file', label: shortPath(p) });
  } else if (first.name === 'sandbox_search') {
    actor = 'gvisor';
    const q = asString(payload?.pattern) || asString(payload?.query);
    verb = q ? `searched workspace for ${q}` : 'searched workspace';
  } else if (first.kind === 'extract_diff') {
    actor = 'gvisor';
    const files = asNumber(payload?.files);
    const added = asNumber(payload?.added);
    const removed = asNumber(payload?.removed);
    verb = summary || 'extracted repository diff';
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
    verb = summary || (first.kind === 'pr_sync' ? 'synced pull request' : 'ingested pull request feedback');
    if (run?.prNumber) chips.push({ kind: 'pr', label: `PR #${run.prNumber}` });
    if (run?.repoName) chips.push({ kind: 'repo', label: run.repoName });
  } else if (first.name?.startsWith('k8s_')) {
    actor = 'tool';
    const res = asString(payload?.resource) || asString(payload?.kind);
    const ns = asString(payload?.namespace);
    const name = asString(payload?.name) || asString(payload?.involvedObjectName);
    const targetLabel = [ns, name].filter(Boolean).join('/') || res;
    const actionWord =
      first.name === 'k8s_list'
        ? 'listed'
        : first.name === 'k8s_events'
          ? 'checked events for'
          : first.name === 'k8s_pod_logs'
            ? 'read logs for'
            : 'inspected';
    verb = summary || (res && targetLabel !== res ? `${actionWord} ${res}` : actionWord);
    if (targetLabel) chips.push({ kind: 'k8s', label: targetLabel });
  } else {
    actor = 'tool';
    const toolName = first.name || first.kind;
    if (summary) {
      verb = summary;
      if (toolName) chips.push({ kind: 'tool', label: toolName });
    } else if (toolName === 'submit_result') {
      const act = asString(payload?.action);
      verb = act ? `submitted result (${act})` : 'submitted final result';
    } else {
      verb = `called`;
      if (toolName) chips.push({ kind: 'tool', label: toolName });
    }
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
 * Converts raw chronological RunSteps into compact, stage-grouped Activity Log
 * entries: collapses [tool_call, sandbox_exec, tool_result] triples and
 * [tool_call, tool_result] pairs, keeps read-only sandbox inspection in
 * Investigate to avoid stage ping-pong, and preserves every raw step for Raw JSON.
 */
export function buildActivityStages(
  run: Run | null,
  steps: RunStep[],
  evidence: Evidence | undefined,
  running: boolean,
): ActivityStage[] {
  if (!steps.length) return [];

  const grouped: RunStep[][] = [];
  for (let i = 0; i < steps.length; i++) {
    const cur = steps[i];
    const next = steps[i + 1];
    const third = steps[i + 2];

    // 1. Collapse [tool_call(sandbox_run_cmd), sandbox_exec, tool_result(sandbox_run_cmd)] into ONE row!
    if (
      cur.kind === 'tool_call' &&
      next &&
      next.kind === 'sandbox_exec' &&
      third &&
      third.kind === 'tool_result' &&
      cur.name &&
      cur.name === third.name
    ) {
      grouped.push([cur, next, third]);
      i += 2;
      continue;
    }

    // 2. Collapse [tool_call, sandbox_exec] when still running (result not written yet).
    if (cur.kind === 'tool_call' && cur.name === 'sandbox_run_cmd' && next && next.kind === 'sandbox_exec') {
      grouped.push([cur, next]);
      i += 1;
      continue;
    }

    // 3. Collapse sequential [tool_call, tool_result] with matching tool name.
    if (
      cur.kind === 'tool_call' &&
      next &&
      next.kind === 'tool_result' &&
      cur.name &&
      cur.name === next.name
    ) {
      grouped.push([cur, next]);
      i += 1;
      continue;
    }

    grouped.push([cur]);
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
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
}

export type WaterfallCategory = 'setup' | 'reasoning' | 'codemode' | 'cluster' | 'sandbox' | 'verify';

export interface WaterfallSegment {
  category: WaterfallCategory;
  label: string;
  durationMs: number;
  count: number;
}

export interface TurnAction {
  id: string;
  actor: ActorKind;
  category: WaterfallCategory;
  toolName: string;
  label: string;
  summary?: string;
  branches: ActivityBranchItem[];
  target?: string;
  outcomeHint?: string;
  durationMs: number;
  status: 'ok' | 'warn' | 'bad' | 'active';
  command?: string;
  outputPreview?: string;
  codeMode?: CodeModeInfo;
  openShell?: OpenShellInfo;
  fields: { label: string; value: string }[];
  rawSteps: RunStep[];
}

export interface StoryCard {
  id: string;
  kind: 'milestone' | 'turn';
  turnNumber?: number;
  milestoneKind?: 'setup' | 'finalize';
  category: WaterfallCategory;
  actor: ActorKind;
  headline: string;
  reasoning?: string;
  fullReasoning?: string;
  durationMs: number;
  modelEvent?: TurnAction;
  toolDurationMs?: number;
  createdAt?: string;
  status: 'ok' | 'warn' | 'bad' | 'active';
  actions: TurnAction[];
  rawSteps: RunStep[];
}

export interface ActivityStory {
  cards: StoryCard[];
  events: TurnAction[];
  longestEventMs: number;
  waterfall: WaterfallSegment[];
  totalDurationMs: number;
  turnCount: number;
  actionCount: number;
  codeModeBatches: number;
  codeModeNestedCalls: number;
  primaryModel?: string;
  sandboxLabel?: string;
  verdict?: {
    action: string;
    summary: string;
    tone: 'ok' | 'warn' | 'bad';
  };
}

const WATERFALL_LABELS: Record<WaterfallCategory, string> = {
  setup: 'Gather',
  reasoning: 'Model',
  codemode: 'Code Mode',
  cluster: 'Tools',
  sandbox: 'Sandbox',
  verify: 'Checks',
};

function cleanIntentSentence(raw: string, maxLen = 116): string {
  const cleaned = raw
    .replace(/\r?\n+/g, ' ')
    .replace(/\s+/g, ' ')
    .replace(/\*\*|__/g, '')
    .replace(/`/g, '')
    .trim();
  if (!cleaned) return '';
  const firstSent = cleaned.split(/(?<=[.!?])\s+/)[0] || cleaned;
  const stripped = firstSent
    .replace(/^(Okay,?\s*|Alright,?\s*|Now\s+|Next,?\s*|Great,?\s*|Good,?\s*|First,?\s*)/i, '')
    .replace(/^(Let me\s+(now\s+)?|I'll\s+(start by\s+)?|I will\s+(now\s+)?|I need to\s+)/i, '')
    .replace(/\.$/, '')
    .trim();
  if (!stripped) return '';
  const capped = stripped.charAt(0).toUpperCase() + stripped.slice(1);
  if (capped.length <= maxLen) return capped;
  return capped.slice(0, maxLen).trimEnd();
}

function classifyShellCommand(cmd: string): { label: string; target?: string } {
  const c = compactCommand(cmd);
  const lower = c.toLowerCase();
  if (/openssl|x509|LS0tLS1CRUdJTi|b64\.txt|base64\s+-d|begin certificate|cabundle/i.test(c)) {
    return { label: 'Decoded TLS certificate', target: 'x509 / caBundle' };
  }
  if (/\bflate\b/.test(lower)) {
    return { label: 'Rendered GitOps diff', target: 'flate' };
  }
  if (/\bkubeconform\b/.test(lower)) {
    return { label: 'Validated schemas', target: 'kubeconform' };
  }
  if (/\bpluto\b/.test(lower)) {
    return { label: 'Checked deprecated APIs', target: 'pluto' };
  }
  if (/\bhelm\s+template\b/.test(lower)) {
    return { label: 'Rendered Helm chart', target: 'helm template' };
  }
  if (/\bkustomize\s+build\b/.test(lower)) {
    return { label: 'Built Kustomize overlay', target: 'kustomize' };
  }
  if (/\b(rg|grep)\b/.test(lower)) {
    const fileMatch = c.match(/([\w./-]+\.ya?ml|[\w./-]+\.go|[\w./-]+\.ts)/i);
    return { label: 'Searched workspace', target: fileMatch ? shortPath(fileMatch[1]) : undefined };
  }
  if (/\bgit\s+(diff|log|show|status|cat-file)\b/.test(lower)) {
    const sub = lower.match(/\bgit\s+(diff|log|show|status|cat-file)\b/)?.[1] || 'diff';
    return { label: `Inspected git ${sub}` };
  }
  if (/^\s*(cat|head|tail|sed)\b/.test(lower)) {
    const fileMatch = c.match(/([\w./-]+\.(?:ya?ml|json|md|patch|toml|go|ts|tf))/i);
    return { label: 'Read file', target: fileMatch ? shortPath(fileMatch[1]) : undefined };
  }
  if (/^\s*(ls|find)\b/.test(lower)) {
    const dirMatch = c.match(/\s([./\w-]+)\s*$/);
    return { label: 'Listed files', target: dirMatch ? shortPath(dirMatch[1]) : undefined };
  }
  return { label: 'Ran sandbox command', target: c };
}

function formatBytesCompact(n: number): string {
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${n} B`;
}

function extractOutcomeHint(item: ActivityItem, stepsGroup: RunStep[]): { hint?: string; preview?: string } {
  const resStep = [...stepsGroup].reverse().find((s) => s.kind === 'tool_result') || stepsGroup[stepsGroup.length - 1];
  const parsed = parseJSON(resStep?.payloadJson);
  const obj = parsed.obj;
  const rawOut = asString(obj?.output) || (!obj ? parsed.raw : '') || '';

  if (item.codeMode) {
    const n = item.codeMode.nestedToolCalls || item.codeMode.toolsInvoked.length;
    const hint = n > 0 ? `${n} ${n === 1 ? 'call' : 'calls'} batched` : 'script ran';
    return { hint, preview: rawOut.slice(0, 1200) || undefined };
  }
  if (item.rawSteps[0]?.name === 'fetch_pr_diff') {
    const b = asNumber(parseJSON(item.rawSteps[0].payloadJson).obj?.bytes);
    return { hint: b ? formatBytesCompact(b) : 'fetched' };
  }
  if (item.rawSteps[0]?.name === 'fetch_repo_bundle') {
    const br = asString(parseJSON(item.rawSteps[0].payloadJson).obj?.branch);
    return { hint: br || 'loaded' };
  }
  if (item.rawSteps[0]?.name === 'gather_pr_checks') {
    const passed = asBool(parseJSON(item.rawSteps[0].payloadJson).obj?.passed);
    return { hint: passed ? 'passed' : 'findings', preview: rawOut.slice(0, 1200) || undefined };
  }
  if (item.rawSteps[0]?.name === 'memory_search') {
    const inner = parseJSON(rawOut).obj;
    const entries = Array.isArray(inner?.entries) ? inner.entries.length : undefined;
    return {
      hint: entries !== undefined ? `${entries} ${entries === 1 ? 'hit' : 'hits'}` : undefined,
      preview: rawOut.slice(0, 1200) || undefined,
    };
  }
  if (item.rawSteps[0]?.name === 'k8s_list') {
    const inner = parseJSON(rawOut).obj;
    const items = Array.isArray(inner?.items) ? inner.items.length : undefined;
    return {
      hint: items !== undefined ? `${items} ${items === 1 ? 'object' : 'objects'}` : undefined,
      preview: rawOut.slice(0, 1200) || undefined,
    };
  }
  if (item.rawSteps[0]?.name === 'k8s_get') {
    const isErr = asBool(obj?.isError);
    return {
      hint: isErr ? 'error' : 'loaded',
      preview: rawOut.slice(0, 1200) || undefined,
    };
  }
  if (item.rawSteps[0]?.name === 'submit_result') {
    const callObj = parseJSON(item.rawSteps[0].payloadJson).obj;
    const act = asString(callObj?.action);
    return { hint: act || 'submitted', preview: rawOut.slice(0, 800) || undefined };
  }
  if (item.rawSteps[0]?.name === 'sandbox_read_file') {
    const lines = rawOut ? rawOut.split('\n').length : 0;
    return { hint: lines > 0 ? `${lines} lines` : undefined, preview: rawOut.slice(0, 1200) || undefined };
  }
  if (item.rawSteps[0]?.name === 'sandbox_write_file') {
    return { hint: 'updated', preview: rawOut.slice(0, 800) || undefined };
  }
  const execStep = stepsGroup.find((s) => s.kind === 'sandbox_exec');
  const exitCode = asNumber(parseJSON(execStep?.payloadJson).obj?.exitCode);
  if (exitCode !== undefined) {
    return {
      hint: exitCode === 0 ? 'exit 0' : `exit ${exitCode}`,
      preview: rawOut.slice(0, 1200) || undefined,
    };
  }
  if (asBool(obj?.isError)) {
    return { hint: 'error', preview: rawOut.slice(0, 1200) || undefined };
  }
  return { preview: rawOut.slice(0, 1200) || undefined };
}

function itemToTurnAction(item: ActivityItem): TurnAction {
  const first = item.rawSteps[0];
  const toolName = first?.name || first?.kind || 'step';
  const callObj = parseJSON(first?.payloadJson).obj;
  const { hint, preview } = extractOutcomeHint(item, item.rawSteps);

  let category: WaterfallCategory = 'cluster';
  let label = item.verb;
  let target: string | undefined = item.chips[0]?.label;
  let command: string | undefined;

  if (first?.kind === 'llm_turn') {
    category = 'reasoning';
  } else if (item.codeMode) {
    category = 'codemode';
    label = item.codeMode.description || 'Starlark Code Mode batch';
    target = item.codeMode.toolsInvoked.slice(0, 3).join(', ') || undefined;
    command = item.codeMode.script;
  } else if (item.stage === 'setup' || item.stage === 'triage') {
    category = 'setup';
    if (toolName === 'fetch_repo_bundle') {
      label = 'Loaded repository bundle';
      target = asString(callObj?.repository) || target;
    } else if (toolName === 'fetch_pr_diff') {
      const prNum = asNumber(callObj?.prNumber);
      label = prNum ? `Fetched PR #${prNum} diff` : 'Fetched pull request diff';
      target = undefined;
    } else if (toolName === 'gather_pr_checks') {
      label = 'Ran deterministic PR checks';
      target = undefined;
    }
  } else if (item.stage === 'verify' || item.stage === 'publish' || first?.kind === 'extract_diff' || toolName === 'submit_result') {
    category = 'verify';
    if (toolName === 'submit_result') {
      label = 'Submitted verdict';
      target = asString(callObj?.action);
    } else if (first?.kind === 'extract_diff') {
      label = 'Extracted repository diff';
    } else if (first?.kind === 'diff_gate') {
      label = 'Checked policy gates';
    }
  } else if (item.openShell) {
    category = 'sandbox';
    const cls = item.openShell.command ? classifyShellCommand(item.openShell.command) : { label: 'Ran in OpenShell' };
    label = cls.label;
    target = cls.target;
    command = item.openShell.command;
  } else if (toolName === 'sandbox_run_cmd' || first?.kind === 'sandbox_exec') {
    category = 'sandbox';
    const cmd = commandString(item.rawSteps, callObj);
    const cls = cmd ? classifyShellCommand(cmd) : { label: 'Ran sandbox step' };
    label = cls.label;
    target = cls.target;
    command = cmd || undefined;
  } else if (toolName === 'sandbox_read_file') {
    category = 'sandbox';
    label = 'Read file';
    target = asString(callObj?.path) ? shortPath(asString(callObj?.path)!) : target;
  } else if (toolName === 'sandbox_list_files') {
    category = 'sandbox';
    label = 'Listed workspace';
    target = asString(callObj?.path) || '.';
  } else if (toolName === 'sandbox_write_file') {
    category = 'sandbox';
    label = 'Edited file';
    target = asString(callObj?.path) ? shortPath(asString(callObj?.path)!) : target;
  } else if (toolName === 'sandbox_search') {
    category = 'sandbox';
    label = 'Searched files';
    target = asString(callObj?.pattern) || asString(callObj?.query) || target;
  } else if (toolName.startsWith('k8s_')) {
    category = 'cluster';
    const res = asString(callObj?.resource) || asString(callObj?.kind) || 'resource';
    const ns = asString(callObj?.namespace);
    const name = asString(callObj?.name);
    const verbWord = toolName === 'k8s_list' ? 'Listed' : toolName === 'k8s_events' ? 'Events' : toolName === 'k8s_pod_logs' ? 'Logs' : 'Inspected';
    label = `${verbWord} ${res}`;
    target = [ns, name].filter(Boolean).join('/') || undefined;
  } else if (toolName === 'memory_search') {
    category = 'cluster';
    label = 'Searched operational memory';
    const q = asString(callObj?.query);
    target = q;
  } else if (toolName.startsWith('prometheus') || toolName.includes('mcp')) {
    category = 'cluster';
    label = toolName.startsWith('prometheus') ? 'Query Prometheus' : toolName.replace(/_/g, ' ');
  }

  return {
    id: item.id,
    actor: item.actor,
    category,
    toolName,
    label,
    summary: item.summary,
    branches: item.branches,
    target,
    outcomeHint: hint,
    durationMs: item.durationMs,
    status: item.status,
    command,
    outputPreview: preview,
    codeMode: item.codeMode,
    openShell: item.openShell,
    fields: item.fields.filter((field) =>
      !(field.label === 'Output' && preview) && !(field.label === 'Command' && command),
    ),
    rawSteps: item.rawSteps,
  };
}

function synthesizeTurnHeadline(actions: TurnAction[]): string {
  if (actions.length === 0) return 'Planned next investigation step';
  const cm = actions.find((a) => a.codeMode);
  if (cm) {
    const n = cm.codeMode?.nestedToolCalls || cm.codeMode?.toolsInvoked.length || 0;
    if (cm.codeMode?.description) return cleanIntentSentence(cm.codeMode.description);
    return n > 0 ? `Ran Starlark Code Mode batch across ${n} read-only calls` : 'Executed Starlark Code Mode script';
  }
  const sub = actions.find((a) => a.toolName === 'submit_result');
  if (sub) {
    return sub.target ? `Finalized run with ${sub.target} verdict` : 'Submitted final run verdict';
  }
  if (actions.length === 1) {
    const a = actions[0];
    return a.target ? `${a.label} (${a.target})` : a.label;
  }
  const labels = Array.from(new Set(actions.map((a) => a.label)));
  if (labels.length <= 2) return labels.join(' and ');
  return `${labels[0]}, ${labels[1]}, and ${actions.length - 2} more actions`;
}

/**
 * Builds a reasoning-first Execution Story grouping each LLM turn together with
 * all tools, sandbox commands, and Starlark Code Mode batches it dispatched,
 * plus an accurate proportional duration waterfall and verdict summary.
 */
export function buildActivityStory(
  run: Run | null,
  steps: RunStep[],
  evidence: Evidence | undefined,
  running: boolean,
): ActivityStory {
  const stages = buildActivityStages(run, steps, evidence, running);
  const flatItems = stages.flatMap((st) => st.items);

  const cards: StoryCard[] = [];
  const catDur: Record<WaterfallCategory, number> = {
    setup: 0,
    reasoning: 0,
    codemode: 0,
    cluster: 0,
    sandbox: 0,
    verify: 0,
  };
  const catCount: Record<WaterfallCategory, number> = {
    setup: 0,
    reasoning: 0,
    codemode: 0,
    cluster: 0,
    sandbox: 0,
    verify: 0,
  };

  let turnCount = 0;
  let actionCount = 0;
  let codeModeBatches = 0;
  let codeModeNestedCalls = 0;
  let primaryModel: string | undefined;
  let sandboxLabel: string | undefined;
  let verdict: ActivityStory['verdict'];

  for (const s of steps) {
    if (!primaryModel && s.model) primaryModel = shortModelName(s.model);
  }
  if (evidence?.sandboxClass) {
    sandboxLabel = evidence.sandboxClass === 'openshell' ? 'OpenShell'
      : evidence.sandboxClass === 'gvisor' ? 'gVisor' : evidence.sandboxClass;
    if (evidence.egressHosts?.length === 0 && !evidence.sandboxProviders?.length) {
      sandboxLabel += ', zero egress';
    }
  }

  let setupActions: TurnAction[] = [];
  let finalizeActions: TurnAction[] = [];
  let currentTurn: StoryCard | null = null;

  const flushSetup = () => {
    if (setupActions.length === 0) return;
    const dur = setupActions.reduce((acc, a) => acc + a.durationMs, 0);
    const hasErr = setupActions.some((a) => a.status === 'bad');
    cards.push({
      id: `milestone-setup-${setupActions[0].id}`,
      kind: 'milestone',
      milestoneKind: 'setup',
      category: 'setup',
      actor: 'forge',
      headline: setupActions.map((a) => (a.target ? `${a.label} (${a.target})` : a.label)).join(' / '),
      durationMs: dur,
      createdAt: setupActions[0].rawSteps[0]?.createdAt,
      status: hasErr ? 'bad' : 'ok',
      actions: setupActions,
      rawSteps: setupActions.flatMap((a) => a.rawSteps),
    });
    setupActions = [];
  };

  const flushTurn = () => {
    if (!currentTurn) return;
    if (!currentTurn.headline) {
      currentTurn.headline = synthesizeTurnHeadline(currentTurn.actions);
    }
    if (currentTurn.actions.some((a) => a.codeMode)) {
      currentTurn.category = 'codemode';
      currentTurn.actor = 'codemode';
    } else if (currentTurn.actions.some((a) => a.openShell)) {
      currentTurn.category = 'sandbox';
      currentTurn.actor = 'openshell';
    } else if (currentTurn.actions.some((a) => a.toolName === 'submit_result')) {
      currentTurn.category = 'verify';
      currentTurn.actor = 'verifier';
    } else if (currentTurn.actions.some((a) => a.category === 'sandbox')) {
      currentTurn.category = 'sandbox';
    } else if (currentTurn.actions.some((a) => a.category === 'cluster')) {
      currentTurn.category = 'cluster';
    }
    if (currentTurn.actions.some((a) => a.status === 'bad')) {
      currentTurn.status = 'bad';
    }
    cards.push(currentTurn);
    currentTurn = null;
  };

  const flushFinalize = () => {
    if (finalizeActions.length === 0) return;
    const dur = finalizeActions.reduce((acc, a) => acc + a.durationMs, 0);
    const hasErr = finalizeActions.some((a) => a.status === 'bad');
    const hasWarn = finalizeActions.some((a) => a.status === 'warn');
    cards.push({
      id: `milestone-finalize-${finalizeActions[0].id}`,
      kind: 'milestone',
      milestoneKind: 'finalize',
      category: 'verify',
      actor: 'verifier',
      headline: finalizeActions.map((a) => a.label).join(' / '),
      durationMs: dur,
      createdAt: finalizeActions[0].rawSteps[0]?.createdAt,
      status: hasErr ? 'bad' : hasWarn ? 'warn' : 'ok',
      actions: finalizeActions,
      rawSteps: finalizeActions.flatMap((a) => a.rawSteps),
    });
    finalizeActions = [];
  };

  for (const item of flatItems) {
    const first = item.rawSteps[0];
    if ((item.stage === 'setup' || item.stage === 'triage') && !currentTurn) {
      flushFinalize();
      const act = itemToTurnAction(item);
      setupActions.push(act);
      catDur.setup += act.durationMs;
      catCount.setup += 1;
      actionCount += 1;
      continue;
    }

    if (first?.kind === 'llm_turn') {
      flushSetup();
      flushFinalize();
      flushTurn();
      turnCount += 1;
      const obj = parseJSON(first.payloadJson).obj;
      const content = asString(obj?.content) || '';
      const reasoningRaw = asString(obj?.reasoning) || '';
      const headline = content ? cleanIntentSentence(content) : item.summary || '';
      let reasoningExcerpt: string | undefined;
      if (reasoningRaw) {
        const flat = reasoningRaw.replace(/\s+/g, ' ').trim();
        if (!headline || flat.toLowerCase() !== content.replace(/\s+/g, ' ').trim().toLowerCase()) {
          reasoningExcerpt = flat.slice(0, 260);
        }
      }
      const combinedThought = content && reasoningRaw ? `${content}\n\n${reasoningRaw}` : reasoningRaw || content;
      catDur.reasoning += item.durationMs;
      catCount.reasoning += 1;
      currentTurn = {
        id: item.id,
        kind: 'turn',
        turnNumber: turnCount,
        category: 'reasoning',
        actor: 'planner',
        headline,
        reasoning: reasoningExcerpt,
        fullReasoning: (content && reasoningRaw ? `${content}\n\n${reasoningRaw}` : combinedThought) || undefined,
        durationMs: item.durationMs,
        modelEvent: itemToTurnAction(item),
        toolDurationMs: 0,
        createdAt: item.createdAt,
        status: item.status,
        actions: [],
        rawSteps: [...item.rawSteps],
      };
      continue;
    }

    const act = itemToTurnAction(item);
    actionCount += 1;
    if (act.codeMode) {
      codeModeBatches += 1;
      codeModeNestedCalls += act.codeMode.nestedToolCalls || act.codeMode.toolsInvoked.length;
    }
    if (act.openShell) {
      sandboxLabel = act.openShell.landlock ? 'OpenShell Landlock' : 'OpenShell';
    }
    if (act.toolName === 'submit_result') {
      const subObj = parseJSON(first?.payloadJson).obj;
      const subAct = asString(subObj?.action) || 'completed';
      const subSum = asString(subObj?.summary) || asString(subObj?.reviewBody) || '';
      if (subSum) {
        verdict = {
          action: subAct,
          summary: subSum,
          tone: subAct === 'noop' ? 'ok' : subAct === 'notify' ? 'warn' : 'ok',
        };
      }
    }

    const isPostTurnMilestone =
      first?.kind === 'extract_diff' ||
      first?.kind === 'diff_gate' ||
      first?.kind === 'verifier' ||
      first?.kind === 'approval' ||
      first?.kind === 'pr_sync' ||
      first?.kind === 'pr_feedback';

    if (isPostTurnMilestone) {
      flushSetup();
      flushTurn();
      finalizeActions.push(act);
      catDur.verify += act.durationMs;
      catCount.verify += 1;
      continue;
    }

    if (currentTurn) {
      currentTurn.actions.push(act);
      currentTurn.rawSteps.push(...act.rawSteps);
      currentTurn.toolDurationMs = (currentTurn.toolDurationMs || 0) + act.durationMs;
      currentTurn.durationMs += act.durationMs;
      catDur[act.category] += act.durationMs;
      catCount[act.category] += 1;
    } else {
      flushSetup();
      flushFinalize();
      catDur[act.category] += act.durationMs;
      catCount[act.category] += 1;
      cards.push({
        id: item.id,
        kind: 'turn',
        category: act.category,
        actor: act.actor,
        headline: synthesizeTurnHeadline([act]),
        durationMs: act.durationMs,
        toolDurationMs: act.durationMs,
        createdAt: item.createdAt,
        status: act.status,
        actions: [act],
        rawSteps: [...item.rawSteps],
      });
    }
  }

  flushSetup();
  flushTurn();
  flushFinalize();

  if (run?.phase === 'Failed' && run.error) {
    verdict = {
      action: 'failed',
      summary: run.error,
      tone: 'bad',
    };
  }

  // Pair calls with their results, but keep model time separate from the tools it dispatched.
  const events = cards.flatMap((card) => card.modelEvent
    ? [{ ...card.modelEvent, label: `Model turn ${card.turnNumber}`, summary: card.headline }, ...card.actions]
    : card.actions);
  const longestEventMs = events.reduce((max, event) => Math.max(max, event.durationMs), 0);
  const totalDurationMs = Object.values(catDur).reduce((a, b) => a + b, 0);
  const order: WaterfallCategory[] = ['setup', 'reasoning', 'codemode', 'cluster', 'sandbox', 'verify'];
  const waterfall: WaterfallSegment[] = order
    .filter((cat) => catCount[cat] > 0)
    .map((cat) => ({
      category: cat,
      label: WATERFALL_LABELS[cat],
      durationMs: catDur[cat],
      count: catCount[cat],
    }));

  return {
    cards,
    events,
    longestEventMs,
    waterfall,
    totalDurationMs,
    turnCount,
    actionCount,
    codeModeBatches,
    codeModeNestedCalls,
    primaryModel,
    sandboxLabel,
    verdict,
  };
}
