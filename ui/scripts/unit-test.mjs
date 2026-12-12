import assert from 'node:assert/strict';
import test from 'node:test';
import { APIError, defaultStatusMessage, describeAPIError, isRetryableStatus } from '../src/api.ts';
import { countCatalogEcosystems, filterCatalogPacks, packEcosystems, sortCatalogPacks } from '../src/catalogModel.ts';
import { ARM_DURATION_MS, canDecideRun, isArmedFor, nextApproveAction } from '../src/decisionGuard.ts';
import { MAX_DIFF_LINES, mergeHeadRuns, parseUnifiedDiff, runHeadline, runProposal } from '../src/format.ts';
import {
  buildUpgradesSummary,
  clusterHealthMeta,
  filterActiveRuns,
  filterObservations,
  filterQuarantines,
  formatQuarantineExpiry,
  formatSoakRemaining,
  formatUpgradeConcurrencyHold,
  isObservationQuarantined,
  observationKey,
  soakStatusMeta,
  splitPackageName,
  updateTypeTone,
} from '../src/upgradesModel.ts';
import { readFileSync } from 'node:fs';
import { buildActivityStages, buildActivityStory } from '../src/activityModel.ts';
import { buildRunTrail } from '../src/runTrailModel.ts';
import { formatFreezeWindow, protectedWorkloadScope } from '../src/trustPolicyModel.ts';
import { buildHash, buildNavGroups, parseRoute, VALID_VIEWS } from '../src/urlState.ts';

test('Upgrades formats a plain cap notice for the last scan', () => {
  const hold = {
    tenantNamespace: 'platform',
    automationName: 'platform-dependency-upgrades',
    triggerName: 'scan',
    repo: 'acme/platform-gitops',
    openPrs: 5,
    cap: 5,
    held: 3,
    scannedAt: '2026-01-01T00:00:00Z',
  };
  assert.equal(formatUpgradeConcurrencyHold(hold), '3 upgrades waiting: 5 of 5 open upgrade PRs');
  assert.equal(formatUpgradeConcurrencyHold({ ...hold, held: 1 }), '1 upgrade waiting: 5 of 5 open upgrade PRs');
});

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

test('URL state syncs non-runs filters and preserves backward compatibility', () => {
  const cat = parseRoute('#/catalog?cat=playbooks&eco=gke&sort=name-desc&q=autopilot&row=playbooks%2Fgke-autopilot-rightsizer');
  assert.equal(cat.route.view, 'catalog');
  assert.equal(cat.route.cat, 'playbooks');
  assert.equal(cat.route.eco, 'gke');
  assert.equal(cat.route.sort, 'name-desc');
  assert.equal(cat.route.q, 'autopilot');
  assert.equal(cat.route.row, 'playbooks/gke-autopilot-rightsizer');
  assert.equal(
    buildHash(cat.route),
    '#/catalog?row=playbooks%2Fgke-autopilot-rightsizer&q=autopilot&cat=playbooks&eco=gke&sort=name-desc',
  );

  const mem = parseRoute('#/memory?tier=bronze&auto=pvc-capacity-guard&q=resize');
  assert.equal(mem.route.tier, 'bronze');
  assert.equal(mem.route.auto, 'pvc-capacity-guard');
  assert.equal(buildHash(mem.route), '#/memory?q=resize&tier=bronze&auto=pvc-capacity-guard');

  const sc = parseRoute('#/scorecard?days=30');
  assert.equal(sc.route.days, 30);
  assert.equal(buildHash(sc.route), '#/scorecard?days=30');

  const upg = parseRoute('#/upgrades?utab=quarantines&soak=deferred&q=redis');
  assert.equal(upg.route.utab, 'quarantines');
  assert.equal(upg.route.soak, 'deferred');
  assert.equal(buildHash(upg.route), '#/upgrades?q=redis&utab=quarantines&soak=deferred');
});

test('Catalog ecosystem classification and multi-cloud filtering scale cleanly', () => {
  const packs = [
    { id: 'playbooks/aws-eks-karpenter-drift', name: 'aws-eks-karpenter-drift', category: 'playbooks', version: '2.0.0', title: 'AWS EKS Karpenter', description: 'Reconcile EKS nodes via GitOps', tags: ['aws', 'eks', 'gitops'], tier: 'verified' },
    { id: 'playbooks/azure-aks-workload-identity', name: 'azure-aks-workload-identity', category: 'playbooks', version: '2.0.0', title: 'Azure AKS Workload Identity', description: 'Repair Entra bindings', tags: ['azure', 'aks'], tier: 'verified' },
    { id: 'playbooks/gke-autopilot', name: 'gke-autopilot', category: 'playbooks', version: '2.0.0', title: 'GKE Autopilot', description: 'Rightsize Autopilot pods', tags: ['gke', 'gcp'], tier: 'verified' },
    { id: 'playbooks/alibaba-ack-terway', name: 'alibaba-ack-terway', category: 'playbooks', version: '2.0.0', title: 'Alibaba ACK Terway', description: 'Triage ENI exhaustion', tags: ['alibaba', 'ack'], tier: 'verified' },
    { id: 'playbooks/hetzner-hcloud-csi', name: 'hetzner-hcloud-csi', category: 'playbooks', version: '2.0.0', title: 'Hetzner CSI', description: 'Resize EU sovereign volumes', tags: ['hetzner', 'hcloud'], tier: 'verified' },
    { id: 'validators/k8s-kubeconform', name: 'k8s-kubeconform', category: 'validators', version: '2.0.0', title: 'Kubeconform', description: 'Offline Kubernetes schema validation', tags: ['gitops', 'kubeconform'], tier: 'verified' },
  ];

  assert.ok(packEcosystems(packs[0]).includes('aws'));
  assert.ok(packEcosystems(packs[0]).includes('gitops'));
  assert.deepEqual(packEcosystems(packs[1]), ['azure']);
  assert.deepEqual(packEcosystems(packs[2]), ['gke']);
  assert.deepEqual(packEcosystems(packs[3]), ['alibaba']);
  assert.deepEqual(packEcosystems(packs[4]), ['hetzner']);
  assert.deepEqual(packEcosystems(packs[5]), ['gitops']);

  const counts = countCatalogEcosystems(packs, 'all');
  assert.equal(counts.all, 6);
  assert.equal(counts.aws, 1);
  assert.equal(counts.azure, 1);
  assert.equal(counts.gke, 1);
  assert.equal(counts.alibaba, 1);
  assert.equal(counts.hetzner, 1);
  assert.equal(counts.gitops, 2);

  assert.equal(filterCatalogPacks(packs, { category: 'all', ecosystem: 'hetzner', query: '' }).length, 1);
  assert.equal(filterCatalogPacks(packs, { category: 'playbooks', ecosystem: 'all', query: 'terway' }).length, 1);
  assert.equal(filterCatalogPacks(packs, { category: 'validators', ecosystem: 'aws', query: '' }).length, 0);

  const byAsc = sortCatalogPacks(packs, 'name-asc').map((p) => p.name);
  assert.equal(byAsc[0], 'alibaba-ack-terway');
  const byDesc = sortCatalogPacks(packs, 'name-desc').map((p) => p.name);
  assert.equal(byDesc[0], 'k8s-kubeconform');
  const byRec = sortCatalogPacks(
    [
      ...packs,
      { id: 'playbooks/alert-triage', name: 'alert-triage', category: 'playbooks', version: '2.0.0', title: 'Alert Triage', description: 'Triage alerts', tags: ['kubernetes'], tier: 'verified', defaultTrustMode: 'Observe' },
    ],
    'recommended',
  ).map((p) => p.name);
  assert.equal(byRec[0], 'alert-triage');
  assert.equal(byRec[1], 'gke-autopilot');
});


test('ActivityLog: pairs run_script codemode tool_call + tool_result into branched nested calls', () => {
  const run = {
    id: 'frun-cm',
    namespace: 'storefront',
    name: 'frun-cm',
    policyName: 'app-dependency-lockfile-upgrader',
    repoName: 'storefront-web',
    phase: 'WaitingApproval',
    tier: 1,
    dryRun: false,
    steps: 2,
    startedAt: '2026-12-10T10:00:00Z',
    updatedAt: '2026-12-10T10:00:10Z',
  };
  const steps = [
    {
      id: 's1',
      seq: 1,
      kind: 'tool_call',
      name: 'run_script',
      payloadJson: JSON.stringify({
        description: 'Checked pods and digests in one batch',
        script: 'result(batch([call(k8s.list_pods), call(oci.resolve_digest)]))',
      }),
    },
    {
      id: 's2',
      seq: 2,
      kind: 'tool_result',
      name: 'run_script',
      durationMs: 180,
      payloadJson: JSON.stringify({
        codeMode: true,
        executionSteps: 92,
        nestedToolCalls: 2,
        toolsInvoked: ['k8s_list_pods', 'oci_resolve_digest'],
        nestedCalls: [
          { tool: 'k8s_list_pods', starlarkName: 'k8s.list_pods', durationMs: 40 },
          { tool: 'oci_resolve_digest', starlarkName: 'oci.resolve_digest', durationMs: 110 },
        ],
      }),
    },
  ];
  const stages = buildActivityStages(run, steps, undefined, false);
  assert.equal(stages.length, 1);
  assert.equal(stages[0].key, 'investigate');
  assert.equal(stages[0].items.length, 1);
  const item = stages[0].items[0];
  assert.equal(item.actor, 'codemode');
  assert.equal(item.rawSteps.length, 2);
  assert.equal(item.branches.length, 2);
  assert.equal(item.branches[0].label, 'k8s.list_pods');
  assert.equal(item.codeMode?.script, 'result(batch([call(k8s.list_pods), call(oci.resolve_digest)]))');
});

test('ActivityLog: visualizes OpenShell egress allowlist, credential broker and blocked egress', () => {
  const run = {
    id: 'frun-os',
    namespace: 'storefront',
    name: 'frun-os',
    policyName: 'app-dependency-lockfile-upgrader',
    repoName: 'storefront-web',
    phase: 'Succeeded',
    tier: 1,
    dryRun: false,
    steps: 1,
    startedAt: '2026-12-10T10:00:00Z',
    updatedAt: '2026-12-10T10:00:10Z',
  };
  const steps = [
    {
      id: 'os1',
      seq: 1,
      kind: 'sandbox_exec',
      name: 'npm test',
      durationMs: 2100,
      payloadJson: JSON.stringify({
        sandbox: 'openshell',
        egressAllowlist: ['registry.npmjs.org'],
        providers: ['npm-registry-broker'],
        credentialHandle: 'openshell:resolve:env:v1_NPM_TOKEN',
        blockedEgress: ['example.com'],
        landlock: true,
        exitCode: 0,
      }),
    },
  ];
  const stages = buildActivityStages(run, steps, undefined, false);
  assert.equal(stages.length, 1);
  assert.equal(stages[0].key, 'sandbox');
  const item = stages[0].items[0];
  assert.equal(item.actor, 'openshell');
  assert.ok(item.chips.some((c) => c.kind === 'egress' && c.label === 'registry.npmjs.org'));
  assert.ok(item.chips.some((c) => c.kind === 'broker' && c.label === 'npm-registry-broker'));
  assert.ok(item.chips.some((c) => c.kind === 'blocked' && c.label === 'Blocked example.com'));
  assert.equal(item.branches.length, 3);
  assert.equal(item.branches[2].status, 'blocked');
  assert.equal(item.openShell?.credentialHandle, 'openshell:resolve:env:v1_NPM_TOKEN');
});


test('ActivityLog: collapses live sandbox_run_cmd triples without Investigate/Sandbox stage ping-pong', () => {
  const run = {
    id: 'frun-live',
    namespace: 'faber',
    name: 'frun-live',
    policyName: 'pr-change-reviewer',
    repoName: 'home-ops',
    modelPrimary: 'opencode-go/deepseek-v4.1-flash',
    phase: 'Failed',
    tier: 1,
    dryRun: false,
    steps: 6,
    startedAt: '2026-12-10T10:07:00Z',
    updatedAt: '2026-12-10T10:08:00Z',
  };
  const steps = [
    { id: 's1', seq: 1, kind: 'sandbox_exec', name: 'fetch_repo_bundle', durationMs: 2353, payloadJson: JSON.stringify({ repository: 'home-ops', branch: 'feat/test' }) },
    { id: 's2', seq: 2, kind: 'llm_turn', model: 'opencode-go/deepseek-v4.1-flash', durationMs: 2405, payloadJson: JSON.stringify({ content: 'Inspecting workspace changes.', toolCalls: 2 }) },
    { id: 's3', seq: 3, kind: 'tool_call', name: 'sandbox_run_cmd', payloadJson: JSON.stringify({ command: 'git log --oneline -5' }) },
    { id: 's4', seq: 4, kind: 'sandbox_exec', name: 'sh -c git log --oneline -5', durationMs: 482, payloadJson: JSON.stringify({ command: ['sh', '-c', 'git log --oneline -5'], exitCode: 0 }) },
    { id: 's5', seq: 5, kind: 'tool_result', name: 'sandbox_run_cmd', durationMs: 482, payloadJson: JSON.stringify({ isError: false, output: 'abc123 commit' }) },
    { id: 's6', seq: 6, kind: 'tool_call', name: 'sandbox_list_files', payloadJson: JSON.stringify({ path: '.faber-context' }) },
    { id: 's7', seq: 7, kind: 'tool_result', name: 'sandbox_list_files', durationMs: 1, payloadJson: JSON.stringify({ isError: true, output: 'not found' }) },
  ];
  const stages = buildActivityStages(run, steps, { sandboxClass: 'gvisor', egressHosts: [] }, false);
  // Expect exactly 2 stages (Setup + Investigate), ZERO ping-ponging!
  assert.equal(stages.length, 2);
  assert.equal(stages[0].key, 'setup');
  assert.equal(stages[1].key, 'investigate');
  assert.equal(stages[1].items.length, 3);
  assert.equal(stages[1].items[0].verb, 'Inspecting workspace changes.');
  assert.equal(stages[1].items[0].chips.length, 0); // primary model not repeated per turn
  assert.equal(stages[1].items[1].rawSteps.length, 3); // triple collapsed into 1 row
  assert.equal(stages[1].items[1].durationMs, 482); // not double-counted
  assert.equal(stages[1].items[2].verb, 'listed');
  assert.equal(stages[1].items[2].chips[0].label, '.faber-context');
});

test('ActivityStory: frun-8c1a keeps model and tool durations separate in recorded order', () => {
  const { run, steps } = JSON.parse(readFileSync(new URL('../fixtures/run-frun-8c1a.json', import.meta.url)));
  const story = buildActivityStory(run, steps, run.evidence, false);
  assert.deepEqual(story.events.map(e => e.id), steps.map(s => s.id));
  assert.deepEqual(story.events.map(e => e.durationMs), steps.map(s => s.durationMs));
  assert.equal(story.longestEventMs, 1730);
  assert.equal(story.events[0].status, 'ok');
  assert.equal(story.turnCount, 2);
  assert.equal(story.events.filter(e => e.category === 'reasoning').length, 2);
  assert.equal(story.sandboxLabel, 'gVisor, zero egress');
  assert.equal(buildActivityStory(run, steps, { sandboxClass: 'gvisor' }, false).sandboxLabel, 'gVisor');
});

test('ActivityStory: frun-8d04 batches four calls once and records the OpenShell boundary', () => {
  const { run, steps } = JSON.parse(readFileSync(new URL('../fixtures/run-frun-8d04.json', import.meta.url)));
  const story = buildActivityStory(run, steps, run.evidence, false);
  assert.equal(story.events.length, 7);
  assert.equal(story.turnCount, 1);
  assert.equal(story.longestEventMs, 4280);
  const batch = story.events[1];
  assert.equal(batch.durationMs, 312);
  assert.deepEqual(batch.branches.map(b => b.durationMs), [42, 115, 64, 88]);
  assert.match(batch.command, /batch/);
  assert.equal(batch.codeMode.logs.length, 1);
  const boundary = story.events[3].openShell;
  assert.deepEqual(boundary.egressAllowlist, ['registry.npmjs.org']);
  assert.deepEqual(boundary.providers, ['npm-registry-broker']);
  assert.deepEqual(boundary.blockedEgress, ['example.com']);
  assert.equal(story.sandboxLabel, 'OpenShell Landlock');
});

test('ActivityStory: groups llm_turn with dispatched tools, extracts reasoning headline, waterfall, and codemode batch', async () => {
  const run = { id: 'run-story-1', phase: 'Succeeded', policyName: 'webhook-cert-expiry', repoName: 'home-ops' };
  const steps = [
    { id: 's1', seq: 1, kind: 'sandbox_exec', name: 'fetch_repo_bundle', durationMs: 1200, payloadJson: JSON.stringify({ repository: 'home-ops', branch: 'main' }) },
    { id: 's2', seq: 2, kind: 'llm_turn', name: 'turn-1', model: 'opencode-go/deepseek-v4.1-flash', durationMs: 4200, payloadJson: JSON.stringify({ content: "I'll start by inspecting the webhook configuration and checking prior memory.", reasoning: 'Need to verify whether envoy-gateway carries an inline caBundle without cert-manager injection.' }) },
    { id: 's3', seq: 3, kind: 'tool_call', name: 'run_script', durationMs: 0, payloadJson: JSON.stringify({ description: 'Batch inspect webhooks and memory', script: 'result(batch([call(k8s.list), call(memory.search)]))' }) },
    { id: 's4', seq: 4, kind: 'tool_result', name: 'run_script', durationMs: 310, payloadJson: JSON.stringify({ executionSteps: 420, nestedToolCalls: 2, toolsInvoked: ['k8s.list', 'memory.search'], output: '{"ok":true}' }) },
    { id: 's5', seq: 5, kind: 'llm_turn', name: 'turn-2', model: 'opencode-go/deepseek-v4.1-flash', durationMs: 3100, payloadJson: JSON.stringify({ reasoning: 'Decoding the inline caBundle PEM certificate to verify expiry.' }) },
    { id: 's6', seq: 6, kind: 'tool_call', name: 'sandbox_run_cmd', durationMs: 0, payloadJson: JSON.stringify({ command: 'base64 -d /tmp/b64.txt | openssl x509 -noout -dates' }) },
    { id: 's7', seq: 7, kind: 'sandbox_exec', name: 'sh -c base64 -d /tmp/b64.txt | openssl x509 -noout -dates', durationMs: 45, payloadJson: JSON.stringify({ command: ['sh', '-c', 'base64 -d /tmp/b64.txt | openssl x509 -noout -dates'], exitCode: 0 }) },
    { id: 's8', seq: 8, kind: 'tool_result', name: 'sandbox_run_cmd', durationMs: 45, payloadJson: JSON.stringify({ isError: false, output: 'notAfter=Nov 9 2036 GMT' }) },
    { id: 's9', seq: 9, kind: 'tool_call', name: 'submit_result', durationMs: 0, payloadJson: JSON.stringify({ action: 'noop', summary: 'All webhook certificates are valid for over 9 years.' }) },
    { id: 's10', seq: 10, kind: 'tool_result', name: 'submit_result', durationMs: 5, payloadJson: JSON.stringify({ isError: false }) },
  ];
  const story = buildActivityStory(run, steps, { sandboxClass: 'gvisor' }, false);
  assert.equal(story.turnCount, 2);
  assert.equal(story.codeModeBatches, 1);
  assert.equal(story.codeModeNestedCalls, 2);
  assert.equal(story.verdict?.action, 'noop');
  assert.equal(story.cards[0].kind, 'milestone');
  assert.equal(story.cards[1].kind, 'turn');
  assert.equal(story.cards[1].category, 'codemode');
  assert.ok(story.cards[1].headline.includes('Inspecting the webhook configuration'));
  assert.equal(story.cards[2].actions[0].label, 'Decoded TLS certificate');
  assert.ok(story.waterfall.some((w) => w.category === 'codemode'));
});

test('Navigation: every active view in VALID_VIEWS is reachable from buildNavGroups', () => {
  const standaloneKeys = new Set(buildNavGroups().flatMap((g) => g.items.map((i) => i.key)));
  const hubKeys = new Set(buildNavGroups('hub').flatMap((g) => g.items.map((i) => i.key)));
  const fleetOnly = new Set(['targetclusters', 'fleet']);

  for (const view of VALID_VIEWS) {
    assert.ok(hubKeys.has(view), `hub navGroups missing view: ${view}`);
    if (!fleetOnly.has(view)) {
      assert.ok(standaloneKeys.has(view), `standalone navGroups missing view: ${view}`);
    }
  }
  const evidence = buildNavGroups().find((g) => g.label === 'Evidence');
  assert.ok(evidence, 'Evidence nav group exists');
  assert.deepEqual(
    evidence.items.map((i) => i.key),
    ['scorecard', 'memory', 'audit'],
  );
});

test('SSE head merge updates changed runs in place while preserving older loaded pages', () => {
  const existing = [
    { id: 'r-3', phase: 'WaitingApproval' },
    { id: 'r-2', phase: 'Succeeded' },
    { id: 'r-1', phase: 'Succeeded' },
  ];
  const head = [
    { id: 'r-4', phase: 'Running' },
    { id: 'r-3', phase: 'Approved' },
  ];
  assert.deepEqual(mergeHeadRuns(head, existing), [
    { id: 'r-4', phase: 'Running' },
    { id: 'r-3', phase: 'Approved' },
    { id: 'r-2', phase: 'Succeeded' },
    { id: 'r-1', phase: 'Succeeded' },
  ]);
});

test('trust policy freeze windows follow the controller hour rules', () => {
  assert.equal(formatFreezeWindow({ name: 'w', daysOfWeek: ['Sat', 'Sun'], startHour: 0, endHour: 0 }), 'Sat, Sun, all day UTC');
  assert.equal(formatFreezeWindow({ name: 'w', startHour: 9, endHour: 17, timezone: 'Europe/Berlin' }), 'Every day, 09:00 to 17:00 Europe/Berlin');
  assert.equal(formatFreezeWindow({ name: 'w', daysOfWeek: ['Fri'], startHour: 22, endHour: 6 }), 'Fri, 22:00 to 06:00 next day UTC');
});

test('protected workload scope lists every selector and defaults namespaces to All', () => {
  assert.deepEqual(protectedWorkloadScope({ name: 'p', workloadNames: ['api'], forbidMemoryReduction: true }), [
    { k: 'Namespaces', v: 'All' },
    { k: 'Workloads', v: 'api' },
    { k: 'Memory', v: 'No reductions' },
  ]);
  assert.deepEqual(protectedWorkloadScope({ namespaces: ['data'], pathPatterns: ['apps/data/**'] }), [
    { k: 'Namespaces', v: 'data' },
    { k: 'Paths', v: 'apps/data/**' },
  ]);
});

test('parseUnifiedDiff flags truncation at MAX_DIFF_LINES and supports untruncated full diff', () => {
  const header = ['diff --git a/big.yaml b/big.yaml', '--- a/big.yaml', '+++ b/big.yaml', '@@ -1,1 +1,650 @@'];
  const body = Array.from({ length: 650 }, (_, i) => `+line-${i + 1}`);
  const text = [...header, ...body].join('\n');

  const capped = parseUnifiedDiff(text);
  assert.equal(capped.truncated, true);
  assert.equal(capped.totalLines, 654);
  assert.ok(capped.totalAdds < 650);
  assert.equal(MAX_DIFF_LINES, 600);

  const full = parseUnifiedDiff(text, null);
  assert.equal(full.truncated, false);
  assert.equal(full.totalLines, 654);
  assert.equal(full.totalAdds, 650);
});

test('buildRunTrail folds bare reasoning turns and computes directional safety curve', () => {
  const run = {
    id: 'run-trail-1',
    name: 'deps-tuppr-9ebd1b',
    namespace: 'faber',
    policyName: 'gitops-dependency-upgrader',
    phase: 'WaitingApproval',
    prNumber: 2127,
    prState: 'open',
    targetPath: 'kubernetes/apps/system-upgrade/tuppr/app/ocirepository.yaml',
    startedAt: '2026-12-12T10:57:56Z',
  };
  const steps = [
    {
      seq: 1,
      kind: 'llm_turn',
      name: 'turn-1',
      model: 'opencode-go/deepseek-v4.1-flash',
      durationMs: 1200,
      payloadJson: JSON.stringify({ content: 'Inspecting tuppr upstream diff and live HelmRelease health.' }),
    },
    {
      seq: 2,
      kind: 'tool_call',
      name: 'sandbox_run_cmd',
      durationMs: 420,
      payloadJson: JSON.stringify({ command: 'kubeconform -strict kubernetes/apps/system-upgrade/tuppr' }),
    },
    {
      seq: 3,
      kind: 'sandbox_exec',
      name: 'kubeconform -strict kubernetes/apps/system-upgrade/tuppr',
      durationMs: 420,
      payloadJson: JSON.stringify({ command: 'kubeconform -strict kubernetes/apps/system-upgrade/tuppr', exitCode: 0 }),
    },
    {
      seq: 4,
      kind: 'tool_result',
      name: 'sandbox_run_cmd',
      payloadJson: JSON.stringify({ output: 'valid: 2, invalid: 0' }),
    },
    {
      seq: 5,
      kind: 'verifier',
      name: 'aitl_gatekeeper',
      model: 'minimax/MiniMax-M3.1-Flash',
      durationMs: 1800,
      payloadJson: JSON.stringify({
        decision: 'ESCALATE_HITL',
        riskScore: 2,
        guardFailure: 'risk_score_exceeded',
        verifierModel: 'minimax/MiniMax-M3.1-Flash',
      }),
    },
  ];
  const story = buildActivityStory(run, steps, undefined, false);
  const trail = buildRunTrail(run, story, undefined, false);

  assert.equal(trail.steps.length, 2);
  assert.equal(trail.allStepsWithReasoning.length, 3);
  assert.equal(trail.steps[0].verb, 'validated');
  assert.equal(trail.steps[0].tone, 'ok');
  assert.equal(trail.steps[0].branchKind, 'trunk');
  assert.ok(trail.steps[0].reasoningNote?.includes('tuppr'));
  assert.equal(trail.steps[1].verb, 'escalated');
  assert.equal(trail.steps[1].tone, 'warn');
  assert.equal(trail.steps[1].branchKind, 'blocked');
  assert.equal(trail.steps[1].outcomeBadge, 'risk 2/5');
});

test('runHeadline extracts concise first sentence and prefers prTitle over paragraph summaries', () => {
  const longSummary =
    'Transient reconnect/revision churn, not a manifest defect. The trigger snapshot showed conditions[{type:Ready,status:False}] and 2201 total reconciliations across the cluster with a 5.2s duration.';
  const headline = runHeadline({
    id: 'run-flux-1',
    name: 'flux-failure-fixer-holyarrs-fe7bf1',
    policyName: 'flux-failure-fixer',
    namespace: 'faber',
    phase: 'Succeeded',
    rootCause: longSummary,
    steps: 6,
    costUsd: 0.005,
    startedAt: '2026-12-12T13:00:00Z',
  });
  assert.equal(headline, 'Transient reconnect/revision churn, not a manifest defect.');

  const prHeadline = runHeadline({
    id: 'run-deps-1',
    name: 'deps-cloudflared-d2a1a4',
    policyName: 'gitops-dependency-upgrader',
    namespace: 'faber',
    phase: 'Succeeded',
    rootCause: longSummary,
    outputJson: JSON.stringify({ prTitle: 'chore(deps): update cloudflared 2026.11.2 to 2026.12.0' }),
    steps: 8,
    costUsd: 0.015,
    startedAt: '2026-12-12T13:00:00Z',
  });
  assert.equal(prHeadline, 'chore(deps): update cloudflared 2026.11.2 to 2026.12.0');
});
