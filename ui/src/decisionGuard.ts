export interface DecisionContext {
  view: string;
  selectedId: string | null;
  detailRunId: string | null;
  detailPhase: string | null;
  approvalState?: string | null;
  loadingDetail: boolean;
  readOnly: boolean;
  busy: boolean;
}

/**
 * Pure guard enforcing P1-1 safety rules:
 * decisions only execute on the Runs view when the loaded detail strictly
 * matches the currently highlighted row, is still Pending approval, and is
 * not loading or busy.
 */
export function canDecideRun(ctx: DecisionContext): boolean {
  if (ctx.view !== 'runs') return false;
  if (ctx.readOnly || ctx.busy || ctx.loadingDetail) return false;
  if (!ctx.selectedId || !ctx.detailRunId) return false;
  if (ctx.selectedId !== ctx.detailRunId) return false;
  if (ctx.approvalState && ctx.approvalState !== 'Pending') return false;
  return ctx.detailPhase === 'WaitingApproval';
}

export interface ArmState {
  runId: string;
  expiresAt: number;
}

export const ARM_DURATION_MS = 4000;

export function isArmedFor(arm: ArmState | null, runId: string | null, now = Date.now()): boolean {
  if (!arm || !runId) return false;
  return arm.runId === runId && now < arm.expiresAt;
}

export function nextApproveAction(
  ctx: DecisionContext,
  arm: ArmState | null,
  now = Date.now(),
): { action: 'noop' } | { action: 'arm'; nextArm: ArmState } | { action: 'commit'; runId: string } {
  if (!canDecideRun(ctx) || !ctx.selectedId) return { action: 'noop' };
  if (isArmedFor(arm, ctx.selectedId, now)) {
    return { action: 'commit', runId: ctx.selectedId };
  }
  return {
    action: 'arm',
    nextArm: { runId: ctx.selectedId, expiresAt: now + ARM_DURATION_MS },
  };
}
