import type { ActivityStory, TurnAction, WaterfallCategory } from './activityModel';
import type { Evidence, Run } from './types';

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
  | 'model';

export type TrailTone = 'safe' | 'warn' | 'risk' | 'active';

export type TrailFilterKey = 'all' | 'evidence' | 'sandbox' | 'gates';

export interface RunTrailStep {
  id: string;
  index: number;
  verb: string;
  activeVerb: string;
  pillLabel: string;
  pillSub?: string;
  icon: TrailIconKind;
  tone: TrailTone;
  /** Signed deterministic confidence shift (-30..+25) from real execution evidence. */
  delta: number;
  /** Cumulative clamped position (-100..+100) driving the left SVG belief/safety curve. */
  score: number;
  /** Primary right-aligned delta/outcome text (e.g. "+18", "-16", "risk 2/5"). */
  signalLabel: string;
  /** Secondary compact hint (e.g. "exit 0", "3 calls", "420ms"). */
  metaLabel?: string;
  filterGroup: Exclude<TrailFilterKey, 'all'>;
  category: WaterfallCategory;
  isActive: boolean;
  isReasoning: boolean;
  /** Optional model reasoning sentence folded from the preceding llm_turn. */
  reasoningNote?: string;
  action: TurnAction;
}

export interface RunTrailModel {
  goal: string;
  steps: RunTrailStep[];
  allStepsWithReasoning: RunTrailStep[];
  finalScore: number;
  finalTone: TrailTone;
  completedCount: number;
  totalCount: number;
  progressRatio: number;
  statusLabel: string;
  totalDurationMs: number;
  primaryModel?: string;
  sandboxLabel?: string;
}

function clamp(v: number, lo: number, hi: number): number {
  return Math.max(lo, Math.min(hi, v));
}

function parseStepObj(action: TurnAction): Record<string, unknown> | null {
  for (let i = action.rawSteps.length - 1; i >= 0; i--) {
    const raw = action.rawSteps[i]?.payloadJson;
    if (!raw) continue;
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
    } catch {
      // ignore non-JSON payloads
    }
  }
  return null;
}

function firstStepObj(action: TurnAction): Record<string, unknown> | null {
  const raw = action.rawSteps[0]?.payloadJson;
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
  } catch {
    // ignore
  }
  return null;
}

function asStr(v: unknown): string {
  return typeof v === 'string' ? v.trim() : '';
}

function asNum(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

function trimMiddle(s: string, maxLen: number): string {
  const clean = s.replace(/\s+/g, ' ').trim();
  if (clean.length <= maxLen) return clean;
  return clean.slice(0, maxLen).trimEnd();
}

function shortFileName(p: string): string {
  const parts = p.replace(/^\/workspace\//, '').split('/').filter(Boolean);
  if (parts.length <= 2) return parts.join('/');
  return parts.slice(-2).join('/');
}

function deriveGoal(run: Run, story: ActivityStory): string {
  if (run.prNumber && run.targetPath) {
    return `${shortFileName(run.targetPath)} · PR #${run.prNumber}`;
  }
  if (run.targetPath) {
    return shortFileName(run.targetPath);
  }
  if (run.dedupeKey && run.dedupeKey.includes('/')) {
    return run.dedupeKey.replace(/^(deps|upgrade)\//, '');
  }
  if (story.verdict?.summary) {
    return trimMiddle(story.verdict.summary, 76);
  }
  return run.policyName || run.name || 'Automation run';
}

interface StepClassification {
  verb: string;
  activeVerb: string;
  pillLabel: string;
  pillSub?: string;
  icon: TrailIconKind;
  tone: TrailTone;
  delta: number;
  signalOverride?: string;
  filterGroup: Exclude<TrailFilterKey, 'all'>;
}

function classifyAction(action: TurnAction, run: Run): StepClassification {
  const step = action.rawSteps[0];
  const kind = step?.kind || '';
  const name = (action.toolName || step?.name || '').toLowerCase();
  const callObj = firstStepObj(action);
  const resObj = parseStepObj(action);
  const cmd = (action.command || '').trim();
  const cmdLower = cmd.toLowerCase();
  const isBad = action.status === 'bad';
  const isWarn = action.status === 'warn';

  // 1. OpenShell sandbox / egress boundary
  if (action.openShell) {
    const os = action.openShell;
    if (os.egressBlocked) {
      const blocked = os.blockedEgress[0] || 'egress denied';
      return {
        verb: 'blocked',
        activeVerb: 'is enforcing',
        pillLabel: `OpenShell · ${trimMiddle(blocked, 36)}`,
        pillSub: os.providers[0] ? `brokered ${os.providers.join(', ')}` : undefined,
        icon: 'openshell',
        tone: 'risk',
        delta: -18,
        signalOverride: 'denied',
        filterGroup: 'sandbox',
      };
    }
    return {
      verb: 'isolated',
      activeVerb: 'is isolating',
      pillLabel: `OpenShell · ${os.egressAllowlist.length ? os.egressAllowlist.slice(0, 2).join(', ') : 'zero-egress'}`,
      pillSub: os.providers.length ? `broker: ${os.providers.join(', ')}` : undefined,
      icon: 'openshell',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -14 : 12,
      filterGroup: 'sandbox',
    };
  }

  // 2. Starlark Code Mode batch
  if (action.codeMode) {
    const cm = action.codeMode;
    const count = cm.nestedToolCalls || cm.toolsInvoked.length || action.branches.length;
    const failedBranches = action.branches.filter((b) => b.status === 'bad').length;
    const targetTools = cm.toolsInvoked.slice(0, 2).join(' · ') || 'cluster batch';
    const label = cm.description
      ? trimMiddle(cm.description, 44)
      : `Code Mode · ${targetTools}`;
    return {
      verb: 'batched',
      activeVerb: 'is batching',
      pillLabel: label,
      pillSub: count > 0 ? `${count} ${count === 1 ? 'call' : 'calls'}` : undefined,
      icon: 'codemode',
      tone: isBad || failedBranches > 0 ? 'risk' : 'safe',
      delta: isBad || failedBranches > 0 ? -12 : Math.min(18, 8 + count * 2),
      filterGroup: 'evidence',
    };
  }

  // 3. Cross-vendor verifier / AITL gatekeeper
  if (kind === 'verifier' || name.includes('aitl') || name.includes('verifier')) {
    const decision = asStr(resObj?.decision).toUpperCase();
    const guardFailure = asStr(resObj?.guardFailure);
    const riskScore = asNum(resObj?.riskScore);
    const verifierModel = asStr(resObj?.verifierModel) || step?.model || 'Cross-vendor verifier';
    const shortModel = verifierModel.includes('/') ? verifierModel.split('/').pop() || verifierModel : verifierModel;
    const escalated = decision === 'ESCALATE_HITL' || Boolean(guardFailure) || isBad;
    const riskText = riskScore !== undefined ? `risk ${riskScore}/5` : undefined;
    return {
      verb: escalated ? 'escalated' : 'verified',
      activeVerb: 'is verifying',
      pillLabel: shortModel,
      pillSub: guardFailure ? guardFailure.replace(/_/g, ' ') : riskText || 'AITL gate',
      icon: 'verifier',
      tone: escalated ? 'risk' : 'safe',
      delta: escalated ? -18 : 22,
      signalOverride: escalated && riskText ? riskText : undefined,
      filterGroup: 'gates',
    };
  }

  // 4. Diff policy gate
  if (kind === 'diff_gate' || name.includes('diff_policy_gate') || name.includes('diff_gate')) {
    const passed = !isBad;
    return {
      verb: passed ? 'cleared' : 'blocked',
      activeVerb: 'is checking',
      pillLabel: 'Diff & blast-radius gate',
      pillSub: action.outcomeHint,
      icon: 'validator',
      tone: passed ? 'safe' : 'risk',
      delta: passed ? 16 : -24,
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
      pillLabel: approved ? 'Human approval granted' : rejected ? 'Approval declined' : 'Waiting for human approval',
      pillSub: run.prNumber ? `PR #${run.prNumber}` : undefined,
      icon: 'approval',
      tone: approved ? 'safe' : rejected ? 'risk' : 'warn',
      delta: approved ? 20 : rejected ? -24 : -6,
      filterGroup: 'gates',
    };
  }

  // 6. PR sync / open_pr / merge actions
  if (kind === 'pr_sync' || kind === 'pr_feedback' || name.includes('open-upgrade-pr') || name.includes('open_pr') || name.includes('open-pr') || name.includes('fetch_pr')) {
    const isFetch = name.includes('fetch_pr');
    const prRef = run.prNumber ? `PR #${run.prNumber}` : 'Pull request';
    const branchRaw = asStr(resObj?.branch) || asStr(callObj?.branch);
    const branch = branchRaw ? shortFileName(branchRaw) : undefined;
    return {
      verb: isFetch ? 'fetched' : kind === 'pr_feedback' ? 'reviewed' : 'opened',
      activeVerb: isFetch ? 'is fetching' : 'is opening',
      pillLabel: isFetch ? `${prRef} diff` : branch ? `${prRef} · ${trimMiddle(branch, 28)}` : prRef,
      pillSub: run.prState || action.outcomeHint,
      icon: 'github',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -14 : isFetch ? 8 : 16,
      filterGroup: isFetch ? 'evidence' : 'gates',
    };
  }

  // 7. Pre-check / Kubernetes reads
  if (kind === 'pre_check' || name.startsWith('k8s_') || name.includes('precheck') || name.includes('cluster')) {
    const resKind = asStr(callObj?.kind);
    const resName = asStr(callObj?.name);
    const resNs = asStr(callObj?.namespace);
    const k8sTarget = resKind
      ? `${resKind}${resNs ? ` ${resNs}/` : ' '}${resName || '*'}`
      : action.target || action.label || 'Cluster state';
    return {
      verb: 'checked',
      activeVerb: 'is checking',
      pillLabel: trimMiddle(k8sTarget, 46),
      pillSub: action.outcomeHint,
      icon: 'k8s',
      tone: isBad ? 'risk' : isWarn ? 'warn' : 'safe',
      delta: isBad ? -14 : isWarn ? -4 : 12,
      filterGroup: 'evidence',
    };
  }

  // 8. Sandbox commands & file reads/writes
  if (name === 'sandbox_read_file' || cmdLower.includes('upstream-diff.md')) {
    const pathArg = asStr(callObj?.path) || (cmdLower.includes('upstream-diff.md') ? 'upstream-diff.md' : action.target || 'workspace file');
    const isUpstream = pathArg.includes('upstream-diff') || cmdLower.includes('upstream-diff');
    return {
      verb: isUpstream ? 'inspected' : 'read',
      activeVerb: isUpstream ? 'is inspecting' : 'is reading',
      pillLabel: isUpstream ? 'upstream-diff.md' : shortFileName(pathArg),
      pillSub: action.outcomeHint,
      icon: isUpstream ? 'upstream' : 'file',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -8 : isUpstream ? 12 : 7,
      filterGroup: 'evidence',
    };
  }

  if (name === 'sandbox_write_file' || /\bsed\s+-i\b/.test(cmdLower)) {
    const pathArg = asStr(callObj?.path) || action.target || 'manifest';
    return {
      verb: 'edited',
      activeVerb: 'is editing',
      pillLabel: shortFileName(pathArg),
      pillSub: action.outcomeHint,
      icon: 'file',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -14 : 10,
      filterGroup: 'sandbox',
    };
  }

  if (/\b(kubeconform|pluto|yq|flate|helm\s+template|kustomize|openssl)\b/.test(cmdLower)) {
    const toolMatch = cmdLower.match(/\b(kubeconform|pluto|yq|flate|helm|kustomize|openssl)\b/);
    const tool = toolMatch ? toolMatch[1] : 'validator';
    return {
      verb: 'validated',
      activeVerb: 'is validating',
      pillLabel: `${tool}${action.target && action.target !== tool ? ` · ${trimMiddle(action.target, 28)}` : ''}`,
      icon: 'validator',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -22 : 18,
      filterGroup: 'sandbox',
    };
  }

  if (name === 'submit_result') {
    const act = asStr(callObj?.action) || action.outcomeHint || 'result';
    const isNotify = act === 'notify';
    return {
      verb: 'proposed',
      activeVerb: 'is submitting',
      pillLabel: `submit_result · ${act}`,
      icon: 'github',
      tone: isBad ? 'risk' : isNotify ? 'warn' : 'safe',
      delta: isBad ? -14 : isNotify ? -4 : 14,
      filterGroup: 'gates',
    };
  }

  if (kind === 'llm_turn') {
    const model = step?.model || run.modelPrimary || 'Model';
    const shortModel = model.includes('/') ? model.split('/').pop() || model : model;
    return {
      verb: 'reasoned',
      activeVerb: 'is thinking',
      pillLabel: `${shortModel}${action.summary ? ` · ${trimMiddle(action.summary, 36)}` : ''}`,
      icon: 'model',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -10 : 4,
      filterGroup: 'evidence',
    };
  }

  if (kind === 'extract_diff') {
    return {
      verb: 'extracted',
      activeVerb: 'is extracting',
      pillLabel: 'Sandbox git diff',
      pillSub: action.outcomeHint,
      icon: 'file',
      tone: isBad ? 'risk' : 'safe',
      delta: isBad ? -12 : 10,
      filterGroup: 'sandbox',
    };
  }

  // Fallback for other tools / sandbox shell commands
  const label = trimMiddle(action.label || action.toolName || 'step', 42);
  const sub = action.target && action.target !== action.label
    ? trimMiddle(action.target, 28)
    : action.outcomeHint;
  return {
    verb: action.category === 'sandbox' ? 'ran' : 'checked',
    activeVerb: action.category === 'sandbox' ? 'is running' : 'is checking',
    pillLabel: label,
    pillSub: sub,
    icon: action.category === 'sandbox' ? 'file' : 'k8s',
    tone: isBad ? 'risk' : isWarn ? 'warn' : 'safe',
    delta: isBad ? -14 : isWarn ? -4 : 8,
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

  let scoreCompact = 0;
  let scoreAll = 0;
  let pendingReasoning: string | undefined;

  const events = story.events;
  for (let i = 0; i < events.length; i++) {
    const ev = events[i];
    const isLast = i === events.length - 1;
    const isActive = running && (ev.status === 'active' || isLast);
    const isReasoning = ev.category === 'reasoning' && ev.rawSteps[0]?.kind === 'llm_turn';

    const cls = classifyAction(ev, run);

    // Track full trail including reasoning turns
    scoreAll = clamp(scoreAll + cls.delta, -92, 92);
    const deltaSign = cls.delta >= 0 ? `+${cls.delta}` : `${cls.delta}`;
    const signalLabel = cls.signalOverride || deltaSign;
    const hasSub = Boolean(cls.pillSub);
    const metaLabel = !hasSub && ev.outcomeHint && ev.outcomeHint !== signalLabel ? ev.outcomeHint : undefined;

    allWithReasoning.push({
      id: ev.id,
      index: allWithReasoning.length,
      verb: isActive ? cls.activeVerb : cls.verb,
      activeVerb: cls.activeVerb,
      pillLabel: cls.pillLabel,
      pillSub: cls.pillSub,
      icon: cls.icon,
      tone: isActive ? 'active' : cls.tone,
      delta: cls.delta,
      score: scoreAll,
      signalLabel,
      metaLabel,
      filterGroup: cls.filterGroup,
      category: ev.category,
      isActive,
      isReasoning,
      action: ev,
    });

    // Fold bare reasoning turns into the next concrete procedure step so the
    // default Run Trail stays crisp, vivid, and informative.
    if (isReasoning && !isLast) {
      if (ev.summary) pendingReasoning = ev.summary;
      continue;
    }

    scoreCompact = clamp(scoreCompact + cls.delta, -92, 92);
    compactSteps.push({
      id: ev.id,
      index: compactSteps.length,
      verb: isActive ? cls.activeVerb : cls.verb,
      activeVerb: cls.activeVerb,
      pillLabel: cls.pillLabel,
      pillSub: cls.pillSub,
      icon: cls.icon,
      tone: isActive ? 'active' : cls.tone,
      delta: cls.delta,
      score: scoreCompact,
      signalLabel,
      metaLabel,
      filterGroup: cls.filterGroup,
      category: ev.category,
      isActive,
      isReasoning,
      reasoningNote: pendingReasoning,
      action: ev,
    });
    pendingReasoning = undefined;
  }

  const completedCount = compactSteps.length;
  const totalCount = running ? Math.max(completedCount + 2, 6) : Math.max(completedCount, 1);
  const progressRatio = running
    ? clamp(completedCount / totalCount, 0.12, 0.92)
    : 1;

  const finalScore = compactSteps.length > 0 ? compactSteps[compactSteps.length - 1].score : 0;
  let finalTone: TrailTone = 'safe';
  if (running) finalTone = 'active';
  else if (run.phase === 'Failed' || finalScore < 0) finalTone = 'risk';
  else if (run.phase === 'WaitingApproval') finalTone = 'warn';

  let statusLabel = `${completedCount} ${completedCount === 1 ? 'step' : 'steps'}`;
  if (running) {
    statusLabel = `Step ${completedCount}/${totalCount}`;
  } else if (run.phase === 'WaitingApproval') {
    statusLabel = `Escalated · ${completedCount} steps`;
  } else if (run.phase === 'Failed') {
    statusLabel = `Failed · ${completedCount} steps`;
  } else if (run.phase === 'Succeeded') {
    statusLabel = `Verified · ${completedCount} steps`;
  }

  return {
    goal: deriveGoal(run, story),
    steps: compactSteps,
    allStepsWithReasoning: allWithReasoning,
    finalScore,
    finalTone,
    completedCount,
    totalCount,
    progressRatio,
    statusLabel,
    totalDurationMs: story.totalDurationMs,
    primaryModel: story.primaryModel,
    sandboxLabel: story.sandboxLabel,
  };
}
