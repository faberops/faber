import assert from 'node:assert/strict';
import test from 'node:test';
import { ARM_DURATION_MS, canDecideRun, isArmedFor, nextApproveAction } from '../src/decisionGuard.ts';
import { buildHash, parseRoute } from '../src/urlState.ts';

test('P1-1: approve/reject is blocked on any non-runs view', () => {
  const ctx = {
    view: 'fleet',
    selectedId: 'frun-8c1a',
    detailRunId: 'frun-8c1a',
    detailPhase: 'WaitingApproval',
    loadingDetail: false,
    readOnly: false,
    busy: false,
  };
  assert.equal(canDecideRun(ctx), false);
  assert.deepEqual(nextApproveAction(ctx, null, 1000), { action: 'noop' });
});

test('P1-1: j then fast a race is blocked when detail lags behind selected row', () => {
  // User pressed j so selectedId moved to frun-8b97 while detail still holds frun-8c1a.
  const raceCtx = {
    view: 'runs',
    selectedId: 'frun-8b97',
    detailRunId: 'frun-8c1a',
    detailPhase: 'WaitingApproval',
    loadingDetail: true,
    readOnly: false,
    busy: false,
  };
  assert.equal(canDecideRun(raceCtx), false);
  assert.deepEqual(nextApproveAction(raceCtx, null, 1000), { action: 'noop' });

  // Even if loadingDetail flickers false before detail updates, mismatched IDs still block.
  assert.equal(canDecideRun({ ...raceCtx, loadingDetail: false }), false);
});

test('P1-1: two-step approve arms for 4s then commits on second step', () => {
  const ctx = {
    view: 'runs',
    selectedId: 'frun-8c1a',
    detailRunId: 'frun-8c1a',
    detailPhase: 'WaitingApproval',
    loadingDetail: false,
    readOnly: false,
    busy: false,
  };
  assert.equal(canDecideRun(ctx), true);

  const first = nextApproveAction(ctx, null, 1000);
  assert.equal(first.action, 'arm');
  if (first.action !== 'arm') throw new Error('expected arm');
  assert.equal(first.nextArm.runId, 'frun-8c1a');
  assert.equal(first.nextArm.expiresAt, 1000 + ARM_DURATION_MS);

  // Within 4s, second step commits.
  assert.equal(isArmedFor(first.nextArm, 'frun-8c1a', 3500), true);
  assert.deepEqual(nextApproveAction(ctx, first.nextArm, 3500), { action: 'commit', runId: 'frun-8c1a' });

  // After 4s expiry, it must re-arm rather than commit.
  assert.equal(isArmedFor(first.nextArm, 'frun-8c1a', 5500), false);
  assert.equal(nextApproveAction(ctx, first.nextArm, 5500).action, 'arm');

  // Armed for another run never commits for a different run.
  assert.equal(isArmedFor(first.nextArm, 'frun-8b97', 2000), false);
});

test('P1-8: unified hash URL state parses, serializes, and migrates legacy ?run=', () => {
  const { route, hadLegacyRun } = parseRoute('#/runs', '?run=frun-8c1a');
  assert.equal(hadLegacyRun, true);
  assert.equal(route.view, 'runs');
  assert.equal(route.run, 'frun-8c1a');
  assert.equal(buildHash(route), '#/runs?run=frun-8c1a');

  const deep = parseRoute('#/runs?run=frun-8c1a&tab=evidence&phase=failed&window=30d&q=pvc');
  assert.equal(deep.route.tab, 'evidence');
  assert.equal(deep.route.phase, 'failed');
  assert.equal(deep.route.window, '30d');
  assert.equal(deep.route.q, 'pvc');
  assert.equal(buildHash(deep.route), '#/runs?run=frun-8c1a&tab=evidence&phase=failed&window=30d&q=pvc');

  const res = parseRoute('#/repositories?row=faber%2Fhome-ops');
  assert.equal(res.route.view, 'repositories');
  assert.equal(res.route.row, 'faber/home-ops');
  assert.equal(buildHash(res.route), '#/repositories?row=faber%2Fhome-ops');
});
