import assert from 'node:assert/strict';
import test from 'node:test';
import { APIError, defaultStatusMessage, describeAPIError, isRetryableStatus } from '../src/api.ts';
import { ARM_DURATION_MS, canDecideRun, isArmedFor, nextApproveAction } from '../src/decisionGuard.ts';
import { runProposal } from '../src/format.ts';
import {
  buildUpgradesSummary,
  clusterHealthMeta,
  filterActiveRuns,
  filterObservations,
  filterQuarantines,
  formatQuarantineExpiry,
  formatSoakRemaining,
  isObservationQuarantined,
  observationKey,
  soakStatusMeta,
  splitPackageName,
  updateTypeTone,
} from '../src/upgradesModel.ts';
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

  const upg = parseRoute('#/upgrades?row=q-8f2a1c');
  assert.equal(upg.route.view, 'upgrades');
  assert.equal(upg.route.row, 'q-8f2a1c');
  assert.equal(buildHash(upg.route), '#/upgrades?row=q-8f2a1c');
});

test('Upgrades: soak countdown and quarantine expiry formatting', () => {
  const now = Date.parse('2026-12-02T12:00:00Z');
  assert.equal(formatSoakRemaining(0, undefined, now), 'Ready now');
  assert.equal(formatSoakRemaining(45, undefined, now), '45s left');
  assert.equal(formatSoakRemaining(900, undefined, now), '15m left');
  assert.equal(formatSoakRemaining(3600 * 5 + 1200, undefined, now), '5h 20m left');
  assert.equal(formatSoakRemaining(3600 * 52, undefined, now), '2d 4h left');
  assert.equal(formatSoakRemaining(10, '2026-12-02T14:30:00Z', now), '2h 30m left');

  assert.equal(formatQuarantineExpiry(undefined, now), 'No expiry');
  assert.equal(formatQuarantineExpiry('2026-12-02T11:59:00Z', now), 'Expired');
  assert.equal(formatQuarantineExpiry('2026-12-02T12:25:00Z', now), 'In 25m');
  assert.equal(formatQuarantineExpiry('2026-12-02T20:00:00Z', now), 'In 8h');
  assert.equal(formatQuarantineExpiry('2026-12-16T12:00:00Z', now), 'In 14d');
});

test('Upgrades: status tones, filtering, quarantine matching, and summary counts', () => {
  assert.deepEqual(soakStatusMeta('soaking'), ['Soaking', 'blue']);
  assert.deepEqual(soakStatusMeta('ready'), ['Ready', 'ok']);
  assert.deepEqual(soakStatusMeta('bypassed'), ['Bypassed', 'warn']);
  assert.deepEqual(soakStatusMeta('deferred'), ['Deferred', 'fail']);
  assert.deepEqual(clusterHealthMeta('healthy'), ['Healthy', 'ok']);
  assert.deepEqual(clusterHealthMeta('unhealthy'), ['Unhealthy', 'fail']);
  assert.equal(updateTypeTone('major'), 'warn');
  assert.equal(updateTypeTone('minor'), 'blue');
  assert.equal(updateTypeTone('patch'), 'dim');

  const observations = [
    {
      tenantNamespace: 'platform',
      repo: 'acme/platform-gitops',
      manager: 'helm',
      packageName: 'cert-manager',
      currentVersion: '1.17.1',
      version: '1.17.2',
      updateType: 'patch',
      firstSeenAt: '2026-12-01T12:00:00Z',
      updatedAt: '2026-12-02T12:00:00Z',
      soakStatus: 'soaking',
      soakRemainingSeconds: 3600,
      clusterHealth: 'healthy',
    },
    {
      tenantNamespace: 'edge',
      repo: 'acme/edge-services',
      manager: 'docker',
      packageName: 'envoyproxy/envoy',
      currentVersion: 'v1.33.0',
      version: 'v1.33.2',
      updateType: 'patch',
      firstSeenAt: '2026-12-02T10:00:00Z',
      updatedAt: '2026-12-02T12:00:00Z',
      soakStatus: 'bypassed',
      soakRemainingSeconds: 0,
      clusterHealth: 'healthy',
      externallyExposed: true,
      activeCves: ['CVE-2026-21409'],
      bypassSoak: true,
      bypassSoakReason: 'External ingress workload with active CVE',
    },
    {
      tenantNamespace: 'checkout',
      repo: 'acme/platform-gitops',
      manager: 'helm',
      packageName: 'redis',
      currentVersion: '20.1.0',
      version: '20.2.0',
      updateType: 'minor',
      firstSeenAt: '2026-12-01T00:00:00Z',
      updatedAt: '2026-12-02T12:00:00Z',
      soakStatus: 'deferred',
      soakRemainingSeconds: 0,
      clusterHealth: 'unhealthy',
      preflightReason: 'Pod CrashLoopBackOff',
    },
  ];
  const activeRuns = [
    {
      runId: 'frun-upg-914',
      name: 'frun-upg-914',
      namespace: 'platform',
      automation: 'platform-dependency-upgrades',
      repo: 'acme/platform-gitops',
      packageName: 'cert-manager',
      phase: 'WaitingApproval',
      prUrl: 'https://github.com/acme/platform-gitops/pull/412',
      prNumber: 412,
      prState: 'open',
      verdictDigest: 'sha256:6b8e3f2a9c4d',
      startedAt: '2026-12-02T11:50:00Z',
    },
  ];
  const quarantines = [
    {
      id: 'q-1',
      tenantNamespace: 'platform',
      repo: 'acme/platform-gitops',
      packageName: 'cert-manager',
      version: '1.17.2',
      reason: 'Canary alert',
      createdAt: '2026-12-02T11:00:00Z',
    },
  ];

  assert.equal(observationKey(observations[0]), 'platform/acme/platform-gitops/helm/cert-manager@1.17.2');
  assert.equal(isObservationQuarantined(observations[0], quarantines), true);
  assert.equal(isObservationQuarantined(observations[2], quarantines), false);
  assert.equal(filterObservations(observations, 'CVE-2026-21409', 'all').length, 1);
  assert.equal(filterObservations(observations, '', 'deferred').length, 1);
  assert.equal(filterActiveRuns(activeRuns, '412').length, 1);
  assert.equal(filterActiveRuns(activeRuns, 'cert-manager').length, 1);
  assert.equal(filterActiveRuns(activeRuns, 'nonexistent').length, 0);
  assert.equal(filterQuarantines(quarantines, 'canary').length, 1);

  assert.deepEqual(buildUpgradesSummary(observations, activeRuns, quarantines), {
    observations: 3,
    soaking: 1,
    ready: 1,
    deferred: 1,
    activeRuns: 1,
    openPrs: 1,
    quarantines: 1,
  });

  assert.deepEqual(splitPackageName('ghcr.io/home-operations/charts/chaski'), {
    display: 'home-operations/charts/chaski',
    registry: 'ghcr.io',
  });
  assert.deepEqual(splitPackageName('oci://registry.erwanleboucher.dev/eleboucher/charts/memini'), {
    display: 'eleboucher/charts/memini',
    registry: 'registry.erwanleboucher.dev',
  });
  assert.deepEqual(splitPackageName('home-operations/flate'), {
    display: 'home-operations/flate',
    registry: '',
  });
});

test('API error classification separates 404/409 from retryable network/5xx errors', () => {
  assert.equal(isRetryableStatus(404), false);
  assert.equal(isRetryableStatus(403), false);
  assert.equal(isRetryableStatus(409), false);
  assert.equal(isRetryableStatus(0), true);
  assert.equal(isRetryableStatus(429), true);
  assert.equal(isRetryableStatus(502), true);
  assert.equal(isRetryableStatus(503), true);

  const notFound = describeAPIError(new APIError(404, 'run not found'));
  assert.equal(notFound.status, 404);
  assert.equal(notFound.retryable, false);
  assert.equal(notFound.message, 'run not found');

  const gateway = defaultStatusMessage(502, 'Bad Gateway');
  assert.match(gateway, /temporarily unavailable \(HTTP 502\)/);

  const network = describeAPIError(new TypeError('Failed to fetch'));
  assert.equal(network.status, 0);
  assert.equal(network.retryable, true);
  assert.match(network.message, /Could not reach the Faber controller/);
});

test('runProposal falls back to upgrade dedupeKey for cancelled or early runs', () => {
  const title = runProposal({
    id: 'run-1',
    namespace: 'faber',
    name: 'gitops-dependency-upgrader-4e5b74b458',
    policyName: 'gitops-dependency-upgrader',
    repoName: 'home-ops',
    dedupeKey: 'upgrade/kubernetes/apps/media/plex/app/helmrelease.yaml:ghcr.io/home-operations/plex-next@1.43.6.11212#hitl-demo-1',
    phase: 'Cancelled',
    tier: 1,
    dryRun: false,
    steps: 0,
    inputTokens: 0,
    cachedTokens: 0,
    outputTokens: 0,
    costUsd: 0,
    startedAt: '2026-12-03T00:23:00Z',
    updatedAt: '2026-12-03T00:24:00Z',
  });
  assert.equal(title, 'Update home-operations/plex-next to 1.43.6.11212');
});
