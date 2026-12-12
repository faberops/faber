import type { ActivityStory, TurnAction } from './activityModel';
import type { Evidence, Run } from './types';

export type TrailTone = 'ok' | 'warn' | 'fail' | 'active';
export type TrailFilterKey = 'all' | 'evidence' | 'sandbox' | 'gates';
export type TrailBranchKind = 'trunk' | 'batch' | 'blocked' | 'error' | 'gate';

export type TrailIconKind =
  | 'k8s'
  | 'codemode'
  | 'github'
  | 'upstream'
  | 'file'
  | 'validator'
  | 'openshell'
  | 'verifier'
  | 'approval'
  | 'model'
  | 'terminal';

export interface RunTrailStep {
  id: string;
  index: number;
  verb: string;
  activeVerb: string;
  pillLabel: string;
  /** Complete untruncated text for hover tooltips so clipped pills always expose full detail. */
  fullLabel: string;
  pillSub?: string;
  icon: TrailIconKind;
  tone: TrailTone;
  branchKind: TrailBranchKind;
  /** Only real runtime outcomes (e.g. "4 calls", "denied", "exit 1", "risk 2/5", "PR #2133"). */
  outcomeBadge?: string;
  durationMs?: number;
  filterGroup: Exclude<TrailFilterKey, 'all'>;
  isActive: boolean;
  isReasoningTurn: boolean;
  reasoningNote?: string;
  action: TurnAction;
}

export interface RunTrailModel {
  steps: RunTrailStep[];
  allStepsWithReasoning: RunTrailStep[];
  hiddenReasoningCount: number;
  goalLabel: string;
  statusLabel: string;
  statusTone: TrailTone;
  progressRatio: number;
  running: boolean;
  branchCount: number;
  counts: Record<TrailFilterKey, number>;
}

function trimMiddle(text: string, max: number): string {
  const clean = text.replace(/\s+/g, ' ').trim();
  if (clean.length <= max) return clean;
  return clean.slice(0, max - 1).trimEnd();
}

function shortFileName(path: string): string {
  const clean = path.replace(/^\/workspace\//, '').replace(/^\.\//, '').trim();
  const parts = clean.split('/').filter(Boolean);
  if (parts.length <= 2) return clean;
  return `${parts[parts.length - 2]}/${parts[parts.length - 1]}`;
}

function parseStepObj(action: TurnAction): Record<string, unknown> | null {
  for (let i = action.rawSteps.length - 1; i >= 0; i--) {
    const raw = action.rawSteps[i].payloadJson;
    if (!raw) continue;
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
    } catch {
      // Ignore non-JSON payloads.
    }
  }
  return null;
}

function firstStepObj(action: TurnAction): Record<string, unknown> | null {
  for (let i = 0; i < action.rawSteps.length; i++) {
    const raw = action.rawSteps[i].payloadJson;
    if (!raw) continue;
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
    } catch {
      // Ignore non-JSON payloads.
    }
  }
  return null;
}

function asStr(v: unknown): string {
  return typeof v === 'string' ? v.trim() : '';
}

function asNum(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

function extractReasoningNote(action: TurnAction): string | undefined {
  if (action.summary && action.summary.trim()) {
    return trimMiddle(action.summary, 160);
  }
  const obj = parseStepObj(action);
  const txt = asStr(obj?.reasoning) || asStr(obj?.thought) || asStr(obj?.content) || asStr(obj?.text);
  if (txt) return trimMiddle(txt, 160);
  return undefined;
}

function deriveGoalLabel(run: Run, story: ActivityStory): string {
  if (run.targetPath) {
    return shortFileName(run.targetPath);
  }
  if (run.dedupeKey && run.dedupeKey.includes('/')) {
    return run.dedupeKey.replace(/^(deps|upgrade)\//, '');
  }
  if (story.verdict?.summary) {
    return trimMiddle(story.verdict.summary, 72);
  }
  return run.policyName || run.name || 'Automation run';
}

function summarizeShellCommand(rawCmd: string): { verb: string; activeVerb: string; label: string; icon: TrailIconKind } | null {
  const cmd = rawCmd.replace(/^sh\s+-c\s+/, '').replace(/^cd\s+\/workspace\s*&&\s*/, '').trim();
  if (!cmd) return null;
  const lower = cmd.toLowerCase();

  if (lower.includes('upstream-diff.md')) {
    return { verb: 'inspected', activeVerb: 'inspecting', label: 'upstream-diff.md', icon: 'upstream' };
  }
  const valMatch = lower.match(/\b(kubeconform|pluto|yq|kustomize|openssl)\b/);
  if (valMatch) {
    return { verb: 'validated', activeVerb: 'validating', label: valMatch[1], icon: 'validator' };
  }
  if (/\bgit\s+diff\b/.test(lower)) {
    return { verb: 'checked', activeVerb: 'checking', label: 'git diff', icon: 'file' };
  }
  if (/\bgit\s+log\b/.test(lower)) {
    return { verb: 'checked', activeVerb: 'checking', label: 'git log', icon: 'file' };
  }
  if (/\bsed\s+-i\b/.test(lower)) {
    const fileMatch = cmd.match(/([\w./-]+\.(?:ya?ml|json|toml|md))/i);
    return {
      verb: 'edited',
      activeVerb: 'editing',
      label: fileMatch ? shortFileName(fileMatch[1]) : 'manifest',
      icon: 'file',
    };
  }
  const fileMatch = cmd.match(/(?:cat|head|tail|sed\s+-n|grep|rg)\b[^|;&]*?([\w./-]+\.(?:ya?ml|json|toml|md|go|sh))/i);
  if (fileMatch) {
    return {
      verb: 'read',
      activeVerb: 'reading',
      label: shortFileName(fileMatch[1]),
      icon: 'file',
    };
  }
  if (/^\s*ls\b/.test(lower) || /^\s*find\b/.test(lower)) {
    const dirMatch = cmd.match(/kubernetes\/apps\/([\w./-]+)/);
    return {
      verb: 'listed',
      activeVerb: 'listing',
      label: dirMatch ? trimMiddle(dirMatch[1], 36) : 'workspace files',
      icon: 'file',
    };
  }
  if (/\bgrep\b|\brg\b/.test(lower)) {
    return { verb: 'searched', activeVerb: 'searching', label: trimMiddle(cmd, 38), icon: 'terminal' };
  }
  return { verb: 'ran', activeVerb: 'running', label: trimMiddle(cmd, 40), icon: 'terminal' };
}

interface StepClassification {
  verb: string;
  activeVerb: string;
  pillLabel: string;
  pillSub?: string;
  icon: TrailIconKind;
  tone: TrailTone;
  branchKind: TrailBranchKind;
  outcomeBadge?: string;
  filterGroup: Exclude<TrailFilterKey, 'all'>;
}

function classifyAction(action: TurnAction, run: Run): StepClassification {
  const step = action.rawSteps[0];
  const kind = step?.kind || '';
  const rawName = action.toolName || step?.name || '';
  const name = rawName.toLowerCase();
  const callObj = firstStepObj(action);
  const resObj = parseStepObj(action);
  const cmd = (action.command || (kind === 'sandbox_exec' ? rawName : '')).trim();
  const isBad = action.status === 'bad';
  const isWarn = action.status === 'warn';
  const exitCode = asNum(resObj?.exitCode) ?? asNum(resObj?.exit_code);
  const exitBadge = isBad && exitCode !== undefined && exitCode !== 0 ? `exit ${exitCode}` : isBad ? 'failed' : undefined;

  // 1. OpenShell sandbox / egress boundary
  if (action.openShell) {
    const os = action.openShell;
    if (os.egressBlocked) {
      const blocked = os.blockedEgress[0] || 'egress denied';
      return {
        verb: 'blocked',
        activeVerb: 'enforcing',
        pillLabel: `OpenShell: ${trimMiddle(blocked, 34)}`,
        pillSub: os.providers[0] ? `brokered ${os.providers.join(', ')}` : undefined,
        icon: 'openshell',
        tone: 'fail',
        branchKind: 'blocked',
        outcomeBadge: 'denied',
        filterGroup: 'sandbox',
      };
    }
    return {
      verb: 'isolated',
      activeVerb: 'isolating',
      pillLabel: `OpenShell (${os.egressAllowlist.length ? os.egressAllowlist.slice(0, 2).join(', ') : 'zero-egress'})`,
      pillSub: os.providers.length ? `broker: ${os.providers.join(', ')}` : undefined,
      icon: 'openshell',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'sandbox',
    };
  }

  // 2. Starlark Code Mode batch (branches visibly off the trunk!)
  if (action.codeMode) {
    const cm = action.codeMode;
    const count = action.branches.length || cm.nestedToolCalls || cm.toolsInvoked.length;
    const failedBranches = action.branches.filter((b) => b.status === 'bad').length;
    const targetTools = cm.toolsInvoked.slice(0, 3).join(', ') || 'cluster batch';
    const label = cm.description
      ? trimMiddle(cm.description, 46)
      : trimMiddle(targetTools, 46);
    const badge = failedBranches > 0
      ? `${failedBranches}/${count} failed`
      : count > 0
        ? `${count} ${count === 1 ? 'call' : 'calls'}`
        : undefined;
    return {
      verb: 'batched',
      activeVerb: 'batching',
      pillLabel: label,
      pillSub: cm.description && cm.toolsInvoked.length ? cm.toolsInvoked.slice(0, 2).join(', ') : undefined,
      icon: 'codemode',
      tone: isBad || failedBranches > 0 ? 'fail' : 'ok',
      branchKind: action.branches.length > 0 ? 'batch' : isBad ? 'error' : 'trunk',
      outcomeBadge: badge,
      filterGroup: 'evidence',
    };
  }

  // 3. Cross-vendor verifier / AITL gatekeeper
  if (kind === 'verifier' || name.includes('aitl') || name.includes('verifier')) {
    const decision = asStr(resObj?.decision).toUpperCase();
    const guardFailure = asStr(resObj?.guardFailure);
    const riskScore = asNum(resObj?.riskScore);
    const verifierModel = asStr(resObj?.verifierModel) || step?.model || 'Verifier';
    const shortModel = verifierModel.includes('/') ? verifierModel.split('/').pop() || verifierModel : verifierModel;
    const escalated = decision === 'ESCALATE_HITL' || Boolean(guardFailure) || isBad;
    const riskText = riskScore !== undefined ? `risk ${riskScore}/5` : undefined;
    return {
      verb: escalated ? 'escalated' : 'verified',
      activeVerb: 'verifying',
      pillLabel: shortModel,
      pillSub: guardFailure ? guardFailure.replace(/_/g, ' ') : 'AITL verifier',
      icon: 'verifier',
      tone: escalated ? 'warn' : 'ok',
      branchKind: escalated ? 'blocked' : 'gate',
      outcomeBadge: riskText || (escalated ? 'HITL' : 'approved'),
      filterGroup: 'gates',
    };
  }

  // 4. Diff policy gate
  if (kind === 'diff_gate' || name.includes('diff_policy_gate') || name.includes('diff_gate')) {
    const passed = !isBad;
    return {
      verb: passed ? 'cleared' : 'blocked',
      activeVerb: 'checking',
      pillLabel: 'Diff & blast-radius gate',
      pillSub: action.outcomeHint,
      icon: 'validator',
      tone: passed ? 'ok' : 'fail',
      branchKind: passed ? 'gate' : 'blocked',
      outcomeBadge: passed ? 'passed' : 'blocked',
      filterGroup: 'gates',
    };
  }

  // 5. Approval checkpoint
  if (kind === 'approval' || name.includes('approval')) {
    const state = asStr(resObj?.state).toLowerCase();
    const approved = state === 'approved';
    const rejected = state === 'rejected' || state === 'expired';
    return {
      verb: approved ? 'approved' : rejected ? 'rejected' : 'paused',
      activeVerb: 'awaiting',
      pillLabel: approved ? 'Human approval granted' : rejected ? 'Approval declined' : 'Awaiting human approval',
      pillSub: run.prNumber ? `PR #${run.prNumber}` : undefined,
      icon: 'approval',
      tone: approved ? 'ok' : rejected ? 'fail' : 'warn',
      branchKind: 'gate',
      outcomeBadge: approved ? 'approved' : rejected ? state : 'HITL',
      filterGroup: 'gates',
    };
  }

  // 6. PR sync / open_pr / merge actions
  if (
    kind === 'pr_sync' ||
    kind === 'pr_feedback' ||
    name.includes('open-upgrade-pr') ||
    name.includes('open_pr') ||
    name.includes('open-pr') ||
    name.includes('fetch_pr')
  ) {
    const isFetch = name.includes('fetch_pr');
    const prRef = run.prNumber ? `PR #${run.prNumber}` : 'Pull request';
    const branchRaw = asStr(resObj?.branch) || asStr(callObj?.branch);
    const branch = branchRaw ? shortFileName(branchRaw) : undefined;
    return {
      verb: isFetch ? 'fetched' : kind === 'pr_feedback' ? 'reviewed' : 'opened',
      activeVerb: isFetch ? 'fetching' : 'opening',
      pillLabel: isFetch ? `${prRef} diff` : branch ? `${prRef} (${trimMiddle(branch, 28)})` : prRef,
      pillSub: run.prState || action.outcomeHint,
      icon: 'github',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'gate',
      outcomeBadge: run.prState || exitBadge,
      filterGroup: isFetch ? 'evidence' : 'gates',
    };
  }

  // 7. Built-in controller pre-checks (clean readable names instead of raw internal strings!)
  if (name === 'fetch_upstream_diff') {
    return {
      verb: 'fetched',
      activeVerb: 'fetching',
      pillLabel: 'upstream-diff.md',
      icon: 'upstream',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'evidence',
    };
  }
  if (name === 'fetch_repo_bundle') {
    return {
      verb: 'loaded',
      activeVerb: 'loading',
      pillLabel: 'Repository snapshot',
      icon: 'file',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'sandbox',
    };
  }
  if (name === 'upgrade_fanout_triage') {
    return {
      verb: 'triaged',
      activeVerb: 'triaging',
      pillLabel: 'Upgrade fan-out scope',
      icon: 'k8s',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'evidence',
    };
  }

  // 8. Kubernetes reads & pre-checks
  if (kind === 'pre_check' || name.startsWith('k8s_') || name.includes('precheck') || name.includes('cluster')) {
    const resKind = asStr(callObj?.kind);
    const resName = asStr(callObj?.name);
    const resNs = asStr(callObj?.namespace);
    const k8sTarget = resKind
      ? `${resKind}${resNs ? ` ${resNs}/` : ' '}${resName || '*'}`
      : action.target || action.label || 'Cluster state';
    return {
      verb: 'checked',
      activeVerb: 'checking',
      pillLabel: trimMiddle(k8sTarget, 44),
      pillSub: action.outcomeHint,
      icon: 'k8s',
      tone: isBad ? 'fail' : isWarn ? 'warn' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'evidence',
    };
  }

  // 9. Sandbox file reads/writes & shell commands
  if (name === 'sandbox_read_file') {
    const pathArg = asStr(callObj?.path) || action.target || 'workspace file';
    const isUpstream = pathArg.includes('upstream-diff');
    return {
      verb: isUpstream ? 'inspected' : 'read',
      activeVerb: isUpstream ? 'inspecting' : 'reading',
      pillLabel: isUpstream ? 'upstream-diff.md' : shortFileName(pathArg),
      icon: isUpstream ? 'upstream' : 'file',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'evidence',
    };
  }

  if (name === 'sandbox_write_file') {
    const pathArg = asStr(callObj?.path) || action.target || 'manifest';
    return {
      verb: 'edited',
      activeVerb: 'editing',
      pillLabel: shortFileName(pathArg),
      icon: 'file',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'sandbox',
    };
  }

  if (cmd) {
    const parsed = summarizeShellCommand(cmd);
    if (parsed) {
      return {
        verb: parsed.verb,
        activeVerb: parsed.activeVerb,
        pillLabel: parsed.label,
        icon: parsed.icon,
        tone: isBad ? 'fail' : 'ok',
        branchKind: isBad ? 'error' : 'trunk',
        outcomeBadge: exitBadge,
        filterGroup: parsed.icon === 'upstream' ? 'evidence' : 'sandbox',
      };
    }
  }

  if (name === 'submit_result') {
    const act = asStr(callObj?.action) || action.outcomeHint || 'result';
    const isNotify = act === 'notify';
    return {
      verb: 'proposed',
      activeVerb: 'submitting',
      pillLabel: `submit_result (${act})`,
      icon: 'github',
      tone: isBad ? 'fail' : isNotify ? 'warn' : 'ok',
      branchKind: isBad ? 'error' : 'gate',
      outcomeBadge: act,
      filterGroup: 'gates',
    };
  }

  if (kind === 'llm_turn') {
    const model = step?.model || run.modelPrimary || 'Model';
    const shortModel = model.includes('/') ? model.split('/').pop() || model : model;
    return {
      verb: 'reasoned',
      activeVerb: 'thinking',
      pillLabel: shortModel,
      pillSub: action.summary ? trimMiddle(action.summary, 40) : undefined,
      icon: 'model',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'evidence',
    };
  }

  if (kind === 'extract_diff') {
    return {
      verb: 'extracted',
      activeVerb: 'extracting',
      pillLabel: 'Sandbox git diff',
      pillSub: action.outcomeHint,
      icon: 'file',
      tone: isBad ? 'fail' : 'ok',
      branchKind: isBad ? 'error' : 'trunk',
      outcomeBadge: exitBadge,
      filterGroup: 'sandbox',
    };
  }

  // Fallback for other tools
  const label = trimMiddle(action.label || action.toolName || 'step', 42);
  const sub = action.target && action.target !== action.label
    ? trimMiddle(action.target, 28)
    : action.outcomeHint;
  return {
    verb: action.category === 'sandbox' ? 'ran' : 'checked',
    activeVerb: action.category === 'sandbox' ? 'running' : 'checking',
    pillLabel: label,
    pillSub: sub,
    icon: action.category === 'sandbox' ? 'terminal' : 'k8s',
    tone: isBad ? 'fail' : isWarn ? 'warn' : 'ok',
    branchKind: isBad ? 'error' : 'trunk',
    outcomeBadge: exitBadge,
    filterGroup: action.category === 'sandbox' ? 'sandbox' : action.category === 'verify' ? 'gates' : 'evidence',
  };
}

export function buildRunTrail(
  run: Run,
  story: ActivityStory,
  _evidence?: Evidence,
  running = false,
): RunTrailModel {
  const allWithReasoning: RunTrailStep[] = [];
  const compactSteps: RunTrailStep[] = [];

  let pendingReasoning: string | undefined;
  let branchCount = 0;

  const events = story.events;
  for (let i = 0; i < events.length; i++) {
    const ev = events[i];
    const isLast = i === events.length - 1;
    const isActive = running && (ev.status === 'active' || isLast);
    const isReasoning = ev.category === 'reasoning' && ev.rawSteps[0]?.kind === 'llm_turn';

    const cls = classifyAction(ev, run);
    const fullLabel =
      ev.command?.trim() ||
      ev.codeMode?.description?.trim() ||
      (ev.openShell?.blockedEgress?.length ? `OpenShell blocked egress: ${ev.openShell.blockedEgress.join(', ')}` : '') ||
      (ev.target && ev.label && ev.target !== ev.label ? `${ev.label} (${ev.target})` : '') ||
      ev.summary?.trim() ||
      ev.target?.trim() ||
      ev.label?.trim() ||
      cls.pillLabel;
    const stepBase: RunTrailStep = {
      id: ev.id,
      index: allWithReasoning.length,
      verb: cls.verb,
      activeVerb: cls.activeVerb,
      pillLabel: cls.pillLabel,
      fullLabel,
      pillSub: cls.pillSub,
      icon: cls.icon,
      tone: isActive ? 'active' : cls.tone,
      branchKind: cls.branchKind,
      outcomeBadge: cls.outcomeBadge,
      durationMs: ev.durationMs,
      filterGroup: cls.filterGroup,
      isActive,
      isReasoningTurn: isReasoning,
      action: ev,
    };
    allWithReasoning.push(stepBase);

    // Fold bare model reasoning turns into the concrete action that followed them.
    if (isReasoning && !isActive) {
      const note = extractReasoningNote(ev);
      if (note) pendingReasoning = note;
      continue;
    }

    if (cls.branchKind === 'batch' || cls.branchKind === 'blocked' || cls.branchKind === 'error') {
      branchCount++;
    }

    compactSteps.push({
      ...stepBase,
      index: compactSteps.length,
      reasoningNote: pendingReasoning,
    });
    pendingReasoning = undefined;
  }

  const finalSteps = compactSteps.length > 0 ? compactSteps : allWithReasoning;
  const hiddenReasoningCount = Math.max(0, allWithReasoning.length - finalSteps.length);

  const counts: Record<TrailFilterKey, number> = {
    all: finalSteps.length,
    evidence: finalSteps.filter((s) => s.filterGroup === 'evidence').length,
    sandbox: finalSteps.filter((s) => s.filterGroup === 'sandbox').length,
    gates: finalSteps.filter((s) => s.filterGroup === 'gates').length,
  };

  let statusLabel = 'Completed';
  let statusTone: TrailTone = 'ok';
  let progressRatio = 1;
  if (running) {
    statusLabel = `Step ${Math.max(1, finalSteps.length)}`;
    statusTone = 'active';
    progressRatio = Math.min(0.88, Math.max(0.18, finalSteps.length / Math.max(finalSteps.length + 2, 6)));
  } else if (run.phase === 'Failed' || run.phase === 'Rejected') {
    statusLabel = run.phase;
    statusTone = 'fail';
  } else if (run.phase === 'WaitingApproval') {
    statusLabel = 'Awaiting approval';
    statusTone = 'warn';
  } else if (run.phase === 'Cancelled' || run.phase === 'Skipped') {
    statusLabel = run.phase;
    statusTone = 'warn';
  }

  return {
    steps: finalSteps,
    allStepsWithReasoning: allWithReasoning,
    hiddenReasoningCount,
    goalLabel: deriveGoalLabel(run, story),
    statusLabel,
    statusTone,
    progressRatio,
    running,
    branchCount,
    counts,
  };
}
