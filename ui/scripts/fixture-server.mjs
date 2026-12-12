#!/usr/bin/env node
// Serves the built Proba console from dist/ with /api/v1/* answered from fixtures/.
// Used for craft-check and for working on the console without a controller.
//   node scripts/fixture-server.mjs [port]
// Fixture strings of the form "@-90s" become timestamps 90 seconds before the request.
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const dist = path.resolve(here, '../dist');
const fixtures = path.resolve(here, '../fixtures');
const port = Number(process.argv[2] || process.env.PORT || 4178);

const types = {
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css',
  '.js': 'text/javascript',
  '.svg': 'image/svg+xml',
  '.woff2': 'font/woff2',
  '.txt': 'text/plain; charset=utf-8',
};

function fixtureText(name) {
  const raw = fs.readFileSync(path.join(fixtures, name), 'utf8');
  const now = Date.now();
  return raw
    .replace(/"@-(\d+)s"/g, (_, s) => JSON.stringify(new Date(now - Number(s) * 1000).toISOString()))
    .replace(/"@\+(\d+)s"/g, (_, s) => JSON.stringify(new Date(now + Number(s) * 1000).toISOString()));
}

function fixtureJSON(name) {
  return JSON.parse(fixtureText(name));
}

// Mutable overlay state for interactive testing (pause, approve/reject/cancel, memory, audit, upgrades, triggered runs).
let pauseState = null;
const runOverrides = new Map();
const extraRuns = [];
let memoryState = null;
let auditState = null;
let upgradesState = null;
let readOnlyOverride = null;
const sseClients = new Set();

function broadcastSSE(payload) {
  const data = `data: ${JSON.stringify(payload)}\n\n`;
  for (const res of sseClients) {
    try {
      res.write(data);
    } catch {
      sseClients.delete(res);
    }
  }
}

function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', () => {
      const raw = Buffer.concat(chunks).toString('utf8').trim();
      if (!raw) return resolve({});
      try {
        resolve(JSON.parse(raw));
      } catch {
        resolve({});
      }
    });
  });
}

function parseSince(raw) {
  if (!raw) return null;
  const now = Date.now();
  if (/^\d+d$/.test(raw)) return now - Number(raw.slice(0, -1)) * 86400_000;
  if (/^\d+h$/.test(raw)) return now - Number(raw.slice(0, -1)) * 3600_000;
  if (/^\d+m$/.test(raw)) return now - Number(raw.slice(0, -1)) * 60_000;
  const t = Date.parse(raw);
  return Number.isNaN(t) ? null : t;
}

function getAllRuns() {
  const base = fixtureJSON('runs.json').items;
  return [...extraRuns, ...base].map((r) => {
    const ov = runOverrides.get(r.id);
    return ov ? { ...r, ...ov } : r;
  });
}

function getMemoryState() {
  if (!memoryState) memoryState = fixtureJSON('memory.json');
  return memoryState;
}

function getAuditState() {
  if (!auditState) auditState = fixtureJSON('audit.json');
  return auditState;
}

function getUpgradesState() {
  if (!upgradesState) upgradesState = fixtureJSON('upgrades.json');
  return upgradesState;
}

function parseGoDurationMs(raw) {
  if (!raw || typeof raw !== 'string') return null;
  const m = raw.trim().match(/^(\d+)(s|m|h)$/);
  if (!m) return null;
  const n = Number(m[1]);
  if (!Number.isFinite(n) || n <= 0) return null;
  const mult = m[2] === 's' ? 1000 : m[2] === 'm' ? 60_000 : 3_600_000;
  return n * mult;
}

function recomputeUpgradesSummary(st) {
  const summary = {
    observations: st.observations.length,
    soaking: 0,
    ready: 0,
    deferred: 0,
    activeRuns: st.activeRuns.length,
    openPrs: 0,
    quarantines: st.quarantines.length,
  };
  for (const obs of st.observations) {
    if (obs.soakStatus === 'soaking') summary.soaking++;
    else if (obs.soakStatus === 'deferred') summary.deferred++;
    else summary.ready++;
  }
  for (const run of st.activeRuns) {
    if (String(run.prState || '').toLowerCase() === 'open') summary.openPrs++;
  }
  return summary;
}

function isReadOnly() {
  if (readOnlyOverride !== null) return readOnlyOverride;
  return Boolean(fixtureJSON('whoami.json').uiReadOnly);
}

function appendAudit(ev) {
  const st = getAuditState();
  st.items.unshift({ timestamp: new Date().toISOString(), ...ev });
  st.count = st.items.length;
}

function buildScorecard(days) {
  const base = fixtureJSON('scorecard.json');
  if (days === 30) {
    return {
      ...base,
      windowDays: 30,
      totalRuns: 131,
      shadowRuns: 94,
      proposedActions: 56,
      totalCostUsd: 0.2751,
      modelSpendUsd: 0.2751,
      costPerRunUsd: 0.0021,
      saasBenchmarkTotalUsd: 524.0,
      estimatedSavingsUsd: 523.72,
      verifiedRuns: 84,
      verifiedOutcomes: 81,
      verifiedPrecision: 0.9643,
      medianTimeToBriefSeconds: 26.8,
      timeSavedVsHumanSeconds: 873.2,
      preCheckSkippedTriggers: 41,
      preCheckSkipRate: 0.313,
      byPolicy: [
        { policyName: 'crashloop-triage', namespace: 'faber', runs: 68, proposedActions: 37, costUsd: 0.194 },
        { policyName: 'hpa-flap-damper', namespace: 'faber', runs: 26, proposedActions: 19, costUsd: 0.0811 },
      ],
    };
  }
  return { ...base, windowDays: days || 7 };
}

function scorecardMarkdown(card) {
  return [
    `# Faber Shadow Scorecard (${card.windowDays} days)`,
    '',
    `- Shadow runs: ${card.shadowRuns}`,
    `- Proposed actions: ${card.proposedActions}`,
    `- Verified precision: ${(card.verifiedPrecision * 100).toFixed(1)}% (${card.verifiedOutcomes}/${card.verifiedRuns})`,
    `- Pre-check skip rate: ${(card.preCheckSkipRate * 100).toFixed(1)}%`,
    `- Model spend: $${card.modelSpendUsd.toFixed(4)}`,
    `- Estimated savings vs SaaS: $${card.estimatedSavingsUsd.toFixed(2)}`,
    '',
  ].join('\n');
}

function catalogPackDetail(entry) {
  const yaml = [
    `apiVersion: faberops.dev/v1beta1`,
    `kind: ${entry.category === 'connectors' ? 'Connector' : entry.category === 'playbooks' ? 'Automation' : 'Playbook'}`,
    `metadata:`,
    `  name: ${entry.name}`,
    `  namespace: faber`,
    `spec:`,
    `  trust: ${entry.defaultTrustMode ?? 'Observe'}`,
    `  playbookRef:`,
    `    name: ${entry.name}`,
  ].join('\n');
  return {
    ...entry,
    tags: [entry.category, entry.tier],
    maintainers: ['faberops-maintainers'],
    minFaberVersion: 'v2.0.0',
    parameters: [
      { name: 'namespace', description: 'Target namespace for installation', default: 'faber', required: false },
      { name: 'trust', description: 'Initial trust level', default: entry.defaultTrustMode ?? 'Observe', required: false },
    ],
    requiredRBAC: { clusterScoped: false, rules: [{ apiGroups: [''], resources: ['pods', 'events'], verbs: ['get', 'list', 'watch'] }] },
    requiredSecrets: entry.category === 'connectors' ? ['faber/connector-token'] : [],
    rbacDelta: { addedRules: 1, clusterScoped: false },
    templateYaml: yaml,
    sourceRef: `oci://ghcr.io/faberops/catalog:v2`,
    digest: 'sha256:8c7b6a5f4e3d2c1b0a9f8e7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b2a1f0e9d8c7b',
  };
}

const staticRoutes = [
  [/^\/api\/v1\/health$/, 'health.json'],
  [/^\/api\/v1\/whoami$/, 'whoami.json'],
  [/^\/api\/v1\/overview$/, 'overview.json'],
  [/^\/api\/v1\/(automations|policies)$/, 'automations.json'],
  [/^\/api\/v1\/connectors$/, 'connectors.json'],
  [/^\/api\/v1\/repositories$/, 'repositories.json'],
  [/^\/api\/v1\/trustpolicies$/, 'trustpolicies.json'],
  [/^\/api\/v1\/clusters$/, 'clusters.json'],
  [/^\/api\/v1\/catalog$/, 'catalog.json'],
  [/^\/api\/v1\/fleet\/clusters$/, 'fleet-clusters.json'],
];

function send(res, status, type, body) {
  res.writeHead(status, { 'content-type': type, 'cache-control': 'no-store' });
  res.end(body);
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://x');
  const p = url.pathname;
  const delay = Number(url.searchParams.get('delay') || 0);
  if (delay > 0 && delay <= 5000) await new Promise((r) => setTimeout(r, delay));

  if (p === '/api/v1/events') {
    res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-store', connection: 'keep-alive' });
    res.write(': proba fixtures\n\n');
    sseClients.add(res);
    const t = setInterval(() => res.write(': keepalive\n\n'), 15000);
    req.on('close', () => {
      clearInterval(t);
      sseClients.delete(res);
    });
    return;
  }

  if (p === '/api/v1/_test/sse' && req.method === 'POST') {
    const body = await readBody(req);
    broadcastSSE({ runId: body.runId || 'frun-8c1a', type: body.type || 'run.updated' });
    return send(res, 200, 'application/json', '{"ok":true}');
  }

  if (p === '/api/v1/_test/reset' && req.method === 'POST') {
    pauseState = null;
    runOverrides.clear();
    extraRuns.length = 0;
    memoryState = null;
    auditState = null;
    upgradesState = null;
    readOnlyOverride = null;
    return send(res, 200, 'application/json', '{"ok":true}');
  }

  if (p === '/api/v1/_test/readonly' && req.method === 'POST') {
    const body = await readBody(req);
    readOnlyOverride = Boolean(body.readOnly);
    return send(res, 200, 'application/json', JSON.stringify({ uiReadOnly: readOnlyOverride }));
  }

  if (p.startsWith('/api/')) {
    if (p === '/api/v1/whoami' && req.method === 'GET') {
      const data = fixtureJSON('whoami.json');
      if (readOnlyOverride !== null) data.uiReadOnly = readOnlyOverride;
      return send(res, 200, 'application/json', JSON.stringify(data));
    }

    if (p === '/api/v1/upgrades' && req.method === 'GET') {
      const st = getUpgradesState();
      const nsFilter = (url.searchParams.get('namespace') || '').trim();
      const repoFilter = (url.searchParams.get('repo') || '').trim().toLowerCase();
      const pkgFilter = (url.searchParams.get('package') || '').trim().toLowerCase();
      const mgrFilter = (url.searchParams.get('manager') || '').trim().toLowerCase();
      const includeExpired = url.searchParams.get('includeExpired') === 'true';
      const limit = Number(url.searchParams.get('limit') || 200);
      const nowMs = Date.now();

      let observations = st.observations.filter((o) => {
        if (nsFilter && o.tenantNamespace !== nsFilter) return false;
        if (repoFilter && o.repo.toLowerCase() !== repoFilter) return false;
        if (pkgFilter && o.packageName.toLowerCase() !== pkgFilter) return false;
        if (mgrFilter && o.manager.toLowerCase() !== mgrFilter) return false;
        return true;
      });
      let activeRuns = st.activeRuns.filter((r) => {
        if (nsFilter && r.namespace !== nsFilter) return false;
        if (repoFilter && (r.repo || '').toLowerCase() !== repoFilter) return false;
        if (pkgFilter && (r.packageName || '').toLowerCase() !== pkgFilter) return false;
        return true;
      });
      let quarantines = st.quarantines.filter((q) => {
        if (nsFilter && q.tenantNamespace !== nsFilter) return false;
        if (repoFilter && q.repo.toLowerCase() !== repoFilter) return false;
        if (pkgFilter && q.packageName.toLowerCase() !== pkgFilter) return false;
        if (!includeExpired && q.expiresAt && Date.parse(q.expiresAt) <= nowMs) return false;
        return true;
      });
      observations = observations.slice(0, limit);
      activeRuns = activeRuns.slice(0, limit);
      quarantines = quarantines.slice(0, limit);
      const summary = recomputeUpgradesSummary({ observations, activeRuns, quarantines });
      const concurrencyHolds = (st.concurrencyHolds ?? []).filter((hold) =>
        (!nsFilter || hold.tenantNamespace === nsFilter) &&
        (!repoFilter || hold.repo.toLowerCase() === repoFilter));
      return send(res, 200, 'application/json', JSON.stringify({ observations, activeRuns, quarantines, summary, concurrencyHolds }));
    }

    if (p === '/api/v1/upgrades/quarantine' && req.method === 'POST') {
      if (isReadOnly()) {
        return send(res, 403, 'application/json', '{"error":"ui is in read-only mode"}');
      }
      const body = await readBody(req);
      const repo = String(body.repo || '').trim();
      const packageName = String(body.packageName || '').trim();
      const version = String(body.version || '').trim();
      if (!repo) return send(res, 400, 'application/json', '{"error":"repo is required"}');
      if (!packageName) return send(res, 400, 'application/json', '{"error":"packageName is required"}');
      if (!version) return send(res, 400, 'application/json', '{"error":"version is required"}');

      const nowMs = Date.now();
      let expiresAt;
      if (body.expiresAt) {
        expiresAt = new Date(body.expiresAt).toISOString();
      } else if (body.ttl) {
        const durMs = parseGoDurationMs(String(body.ttl));
        if (!durMs) {
          return send(res, 400, 'application/json', '{"error":"ttl must be a positive Go duration"}');
        }
        expiresAt = new Date(nowMs + durMs).toISOString();
      }

      const st = getUpgradesState();
      const created = {
        id: `q-${Math.random().toString(16).slice(2, 8)}`,
        tenantNamespace: String(body.namespace || '').trim() || 'platform',
        repo,
        packageName,
        version,
        reason: String(body.reason || '').trim() || undefined,
        runId: String(body.runId || '').trim() || undefined,
        createdAt: new Date(nowMs).toISOString(),
        ...(expiresAt ? { expiresAt } : {}),
      };
      st.quarantines.unshift(created);
      appendAudit({
        eventType: 'upgrade.quarantined',
        namespace: created.tenantNamespace,
        runId: created.runId,
        actor: 'operator@faberops.dev',
        outcome: 'quarantined',
        reason: created.reason || `Quarantined ${packageName} ${version}`,
        details: { id: created.id, repo, packageName, version },
      });
      return send(res, 201, 'application/json', JSON.stringify(created));
    }

    const qDel = p.match(/^\/api\/v1\/upgrades\/quarantine\/([^/]+)$/);
    if (qDel && req.method === 'DELETE') {
      if (isReadOnly()) {
        return send(res, 403, 'application/json', '{"error":"ui is in read-only mode"}');
      }
      const id = decodeURIComponent(qDel[1]);
      const st = getUpgradesState();
      const idx = st.quarantines.findIndex((q) => q.id === id);
      if (idx < 0) return send(res, 404, 'application/json', '{"error":"version quarantine not found"}');
      const [removed] = st.quarantines.splice(idx, 1);
      appendAudit({
        eventType: 'upgrade.unquarantined',
        namespace: removed.tenantNamespace,
        actor: 'operator@faberops.dev',
        outcome: 'deleted',
        details: { id: removed.id, repo: removed.repo, packageName: removed.packageName, version: removed.version },
      });
      return send(res, 200, 'application/json', JSON.stringify({ status: 'deleted', id: removed.id }));
    }

    if (p === '/api/v1/upgrades/trigger' && req.method === 'POST') {
      if (isReadOnly()) {
        return send(res, 403, 'application/json', '{"error":"ui is in read-only mode"}');
      }
      const body = await readBody(req);
      const packageName = String(body.packageName || '').trim();
      if (!packageName) return send(res, 400, 'application/json', '{"error":"packageName is required"}');
      const ns = String(body.namespace || '').trim() || 'platform';
      const automation = String(body.automation || '').trim() || 'platform-dependency-upgrades';
      const repo = String(body.repo || '').trim() || 'acme/platform-gitops';
      const targetVersion = String(body.targetVersion || '').trim();
      const runName = `frun-upg-${Math.random().toString(16).slice(2, 6)}`;
      const nowIso = new Date().toISOString();

      const st = getUpgradesState();
      const matchedObs = st.observations.find(
        (o) =>
          o.packageName.toLowerCase() === packageName.toLowerCase() &&
          (!repo || o.repo.toLowerCase() === repo.toLowerCase()),
      );
      if (matchedObs) {
        matchedObs.soakStatus = 'bypassed';
        matchedObs.soakRemainingSeconds = 0;
        matchedObs.soakReadyAt = undefined;
        matchedObs.bypassSoak = true;
        matchedObs.bypassSoakReason = 'Manual trigger from Proba';
      }

      const activeRun = {
        runId: runName,
        name: runName,
        namespace: ns,
        automation,
        repo,
        packageName,
        updateType: matchedObs?.updateType || 'patch',
        phase: 'Running',
        prBranch: `agent/${automation}/${packageName.replace(/[^a-z0-9-]/gi, '-')}-${targetVersion || 'latest'}`,
        startedAt: nowIso,
      };
      st.activeRuns.unshift(activeRun);

      extraRuns.unshift({
        id: runName,
        namespace: ns,
        name: runName,
        policyName: automation,
        repoName: repo,
        targetPath: packageName,
        rootCause: `Immediate upgrade triggered for ${packageName}${targetVersion ? ` to ${targetVersion}` : ''}`,
        triggerSource: 'dependencyScan',
        phase: 'Running',
        tier: 1,
        dryRun: false,
        modelPrimary: 'deepseek-v4.1-flash',
        steps: 2,
        costUsd: 0.0012,
        startedAt: nowIso,
        updatedAt: nowIso,
        trustDecision: { effective: 'HITL', requested: 'HITL', reason: 'Manual upgrade trigger' },
      });

      appendAudit({
        eventType: 'upgrade.triggered',
        namespace: ns,
        policy: automation,
        runId: runName,
        actor: 'operator@faberops.dev',
        outcome: 'triggered',
        details: { repo, packageName, targetVersion, runName },
      });
      broadcastSSE({ runId: runName, type: 'run.updated' });
      return send(
        res,
        201,
        'application/json',
        JSON.stringify({
          status: 'triggered',
          namespace: ns,
          automation,
          runName,
          packageName,
          ...(targetVersion ? { targetVersion } : {}),
        }),
      );
    }
    if (p === '/api/v1/system/pause') {
      if (req.method === 'POST') {
        const body = await readBody(req);
        pauseState = {
          paused: Boolean(body.paused),
          reason: String(body.reason || '').trim(),
          actor: 'jan@faberops.dev',
          updatedAt: new Date().toISOString(),
        };
        appendAudit({
          eventType: pauseState.paused ? 'system.paused' : 'system.resumed',
          actor: pauseState.actor,
          outcome: pauseState.paused ? 'paused' : 'resumed',
          reason: pauseState.reason,
        });
        broadcastSSE({ type: 'system.pause' });
        return send(res, 200, 'application/json', JSON.stringify(pauseState));
      }
      return send(res, 200, 'application/json', JSON.stringify(pauseState ?? fixtureJSON('pause.json')));
    }

    if (p === '/api/v1/scorecard') {
      const days = Number(url.searchParams.get('days') || 7);
      const card = buildScorecard(days);
      if (url.searchParams.get('format') === 'markdown') {
        return send(res, 200, 'text/markdown; charset=utf-8', scorecardMarkdown(card));
      }
      return send(res, 200, 'application/json', JSON.stringify(card));
    }

    if (p === '/api/v1/runs' && req.method === 'GET') {
      let items = getAllRuns();
      const since = parseSince(url.searchParams.get('since'));
      if (since) items = items.filter((r) => Date.parse(r.startedAt) >= since);
      const policy = url.searchParams.get('policy');
      if (policy) items = items.filter((r) => r.policyName === policy);
      const phaseParam = url.searchParams.get('phase');
      if (phaseParam) items = items.filter((r) => r.phase === phaseParam);
      const offset = Number(url.searchParams.get('offset') || 0);
      const limit = Number(url.searchParams.get('limit') || 200);
      const sliced = items.slice(offset, offset + limit);
      return send(res, 200, 'application/json', JSON.stringify({ items: sliced, count: sliced.length }));
    }

    if (req.method === 'POST' && /^\/api\/v1\/runs\/([^/]+)\/(approve|reject|cancel)$/.test(p)) {
      const parts = p.split('/');
      const runId = decodeURIComponent(parts[4]);
      const action = parts[5];
      const body = await readBody(req);
      const nextPhase = action === 'approve' ? 'Succeeded' : action === 'reject' ? 'Rejected' : 'Cancelled';
      const now = new Date().toISOString();
      const prev = runOverrides.get(runId) ?? {};
      runOverrides.set(runId, {
        ...prev,
        phase: nextPhase,
        updatedAt: now,
        finishedAt: now,
        ...(action === 'approve' ? { prNumber: 215, prState: 'open', prUrl: 'https://github.com/faberops/home-ops/pull/215' } : {}),
        _approvalDecidedBy: 'jan@faberops.dev',
        _approvalDecision: action === 'approve' ? 'Approved' : action === 'reject' ? 'Rejected' : 'Cancelled',
        _comment: body.comment || '',
      });
      appendAudit({
        eventType: action === 'cancel' ? 'run.cancelled' : 'approval.decided',
        runId,
        actor: 'jan@faberops.dev',
        outcome: action === 'approve' ? 'approved' : action === 'reject' ? 'rejected' : 'cancelled',
        reason: body.comment || `Run ${action}d from Proba`,
      });
      broadcastSSE({ runId, type: 'run.updated' });
      return send(res, 200, 'application/json', JSON.stringify({ runId, decision: action, state: 'Decided' }));
    }

    const retryMatch = p.match(/^\/api\/v1\/runs\/([^/]+)\/retry$/);
    if (req.method === 'POST' && retryMatch) {
      const sourceId = decodeURIComponent(retryMatch[1]);
      const source = getAllRuns().find((r) => r.id === sourceId || r.name === sourceId);
      if (!source) return send(res, 404, 'application/json', '{"error":"run not found"}');
      const id = `frun-${Math.random().toString(16).slice(2, 6)}`;
      const now = new Date().toISOString();
      const created = {
        ...source,
        id,
        name: `${source.policyName}-${id}`,
        phase: 'Pending',
        error: '',
        prUrl: '',
        prNumber: 0,
        prState: '',
        startedAt: now,
        finishedAt: undefined,
        updatedAt: now,
      };
      extraRuns.unshift(created);
      appendAudit({
        eventType: 'trigger.accepted',
        namespace: source.namespace,
        policy: source.policyName,
        runId: id,
        actor: 'jan@faberops.dev',
        outcome: 'accepted',
        reason: `Retried from ${source.id}`,
      });
      broadcastSSE({ runId: id, type: 'run.created' });
      return send(
        res,
        201,
        'application/json',
        JSON.stringify({
          runId: id,
          name: created.name,
          namespace: created.namespace,
          policyName: created.policyName,
          phase: created.phase,
          dryRun: Boolean(created.dryRun),
          retriedFromRunId: source.id,
        }),
      );
    }

    const triggerMatch = p.match(/^\/api\/v1\/policies\/([^/]+)\/([^/]+)\/run$/);
    if (req.method === 'POST' && triggerMatch) {
      const ns = decodeURIComponent(triggerMatch[1]);
      const name = decodeURIComponent(triggerMatch[2]);
      const id = `frun-${Math.random().toString(16).slice(2, 6)}`;
      const now = new Date().toISOString();
      const created = {
        id,
        namespace: ns,
        name: id,
        policyName: name,
        repoName: 'home-ops',
        targetPath: 'manual',
        rootCause: `Manual run triggered for ${name}`,
        triggerSource: 'gui:manual',
        phase: 'Running',
        tier: 1,
        dryRun: false,
        modelPrimary: 'qwen3-coder-30b',
        steps: 1,
        costUsd: 0,
        startedAt: now,
        updatedAt: now,
        trustDecision: { effective: 'HITL', requested: 'HITL', reason: 'Manual trigger' },
      };
      extraRuns.unshift(created);
      appendAudit({
        eventType: 'trigger.accepted',
        namespace: ns,
        policy: name,
        runId: id,
        actor: 'jan@faberops.dev',
        outcome: 'started',
        reason: 'Manual run from Proba',
      });
      broadcastSSE({ runId: id, type: 'run.created' });
      return send(res, 201, 'application/json', JSON.stringify({ runId: id, run: created }));
    }

    if (p === '/api/v1/catalog/render' && req.method === 'POST') {
      const body = await readBody(req);
      const list = fixtureJSON('catalog.json').items;
      const entry = list.find((e) => (e.category === body.category && e.name === body.name) || e.id === body.id) ?? list[0];
      const d = catalogPackDetail(entry);
      const ns = (body.namespace && String(body.namespace).trim()) || 'faber';
      const params = body.params && typeof body.params === 'object' ? body.params : {};
      let yaml = String(d.templateYaml || '').replace(/namespace:\s*\S+/g, `namespace: ${ns}`);
      const paramLines = Object.entries(params)
        .filter(([, v]) => String(v).trim() !== '')
        .map(([k, v]) => `  # param ${k}: ${v}`)
        .join('\n');
      if (paramLines) {
        yaml = `${yaml.trimEnd()}\n${paramLines}\n`;
      }
      return send(
        res,
        200,
        'application/json',
        JSON.stringify({
          packId: d.id,
          name: d.name,
          category: d.category,
          version: d.version,
          title: d.title,
          description: d.description,
          tier: d.tier,
          defaultTrustMode: d.defaultTrustMode,
          source: d.source,
          sourceRef: d.sourceRef,
          digest: d.digest,
          pinnedRef: `${d.sourceRef}@${d.digest}`,
          yaml,
          params,
          rbacDelta: d.rbacDelta,
          requiredSecrets: d.requiredSecrets,
        }),
      );
    }

    const catMatch = p.match(/^\/api\/v1\/catalog\/([^/]+)\/([^/]+)$/);
    if (catMatch && req.method === 'GET') {
      const category = decodeURIComponent(catMatch[1]);
      const name = decodeURIComponent(catMatch[2]);
      const list = fixtureJSON('catalog.json').items;
      const entry = list.find((e) => e.category === category && e.name === name);
      if (!entry) return send(res, 404, 'application/json', '{"error":"catalog pack not found"}');
      return send(res, 200, 'application/json', JSON.stringify(catalogPackDetail(entry)));
    }

    if (p === '/api/v1/memory' && req.method === 'GET') {
      const st = getMemoryState();
      let entries = [...st.entries];
      const q = (url.searchParams.get('q') || '').trim().toLowerCase();
      const tier = (url.searchParams.get('tier') || '').trim().toLowerCase();
      const auto = (url.searchParams.get('automation') || '').trim();
      if (tier) entries = entries.filter((e) => e.tier === tier);
      if (auto) entries = entries.filter((e) => e.automationName === auto);
      if (q) entries = entries.filter((e) => `${e.summary} ${e.content} ${e.automationName || ''}`.toLowerCase().includes(q));
      return send(res, 200, 'application/json', JSON.stringify({ enabled: st.enabled, entries }));
    }

    const memPromote = p.match(/^\/api\/v1\/memory\/([^/]+)\/promote$/);
    if (memPromote && req.method === 'POST') {
      const id = decodeURIComponent(memPromote[1]);
      const st = getMemoryState();
      const entry = st.entries.find((e) => e.id === id);
      if (!entry) return send(res, 404, 'application/json', '{"error":"memory entry not found"}');
      entry.tier = 'gold';
      entry.reinforcementCount = Math.max(entry.reinforcementCount + 1, 2);
      entry.updatedAt = new Date().toISOString();
      appendAudit({ eventType: 'memory.promoted', namespace: entry.tenantNamespace, policy: entry.automationName, actor: 'jan@faberops.dev', outcome: 'gold', reason: `Promoted ${id}` });
      return send(res, 200, 'application/json', JSON.stringify(entry));
    }

    const memDel = p.match(/^\/api\/v1\/memory\/([^/]+)$/);
    if (memDel && req.method === 'DELETE') {
      const id = decodeURIComponent(memDel[1]);
      const st = getMemoryState();
      const idx = st.entries.findIndex((e) => e.id === id);
      if (idx < 0) return send(res, 404, 'application/json', '{"error":"memory entry not found"}');
      const [removed] = st.entries.splice(idx, 1);
      appendAudit({ eventType: 'memory.deleted', namespace: removed.tenantNamespace, policy: removed.automationName, actor: 'jan@faberops.dev', outcome: 'deleted', reason: `Deleted ${id}` });
      return send(res, 200, 'application/json', JSON.stringify({ status: 'deleted', id }));
    }

    if (p === '/api/v1/audit' && req.method === 'GET') {
      const st = getAuditState();
      let items = [...st.items];
      const since = parseSince(url.searchParams.get('since'));
      if (since) items = items.filter((e) => Date.parse(e.timestamp) >= since);
      const et = (url.searchParams.get('eventType') || '').trim();
      if (et) items = items.filter((e) => e.eventType === et);
      const limit = Number(url.searchParams.get('limit') || 200);
      items = items.slice(0, limit);
      if (url.searchParams.get('format') === 'jsonl') {
        const body = items.map((e) => JSON.stringify(e)).join('\n') + (items.length ? '\n' : '');
        return send(res, 200, 'application/x-ndjson', body);
      }
      return send(res, 200, 'application/json', JSON.stringify({ items, count: items.length }));
    }

    for (const [re, file] of staticRoutes) {
      if (re.test(p)) return send(res, 200, 'application/json', fixtureText(file));
    }

    const runMatch = p.match(/^\/api\/v1\/runs\/([\w-]+)$/);
    if (runMatch) {
      const id = runMatch[1];
      const file = `run-${id}.json`;
      const ov = runOverrides.get(id);
      if (fs.existsSync(path.join(fixtures, file))) {
        const data = fixtureJSON(file);
        if (ov) {
          data.run = { ...data.run, ...ov };
          if (data.approval && ov._approvalDecision) {
            data.approval = { ...data.approval, state: 'Decided', decision: ov._approvalDecision, decidedBy: ov._approvalDecidedBy };
          }
        }
        return send(res, 200, 'application/json', JSON.stringify(data));
      }
      const summary = getAllRuns().find((r) => r.id === id);
      if (summary) {
        return send(
          res,
          200,
          'application/json',
          JSON.stringify({
            run: summary,
            steps: [
              {
                id: `${id}-s1`,
                seq: 1,
                kind: 'pre_check',
                payloadJson: JSON.stringify({ summary: summary.rootCause || 'Trigger pre-check evaluated' }),
                durationMs: 8,
                costUsd: 0,
              },
            ],
            artifacts: [],
            evidence: summary.evidence,
            trustDecision: summary.trustDecision,
            verification: summary.verification,
          }),
        );
      }
      const upgRun = getUpgradesState().activeRuns.find((r) => r.runId === id || r.name === id);
      if (upgRun) {
        const synthesized = {
          id: upgRun.runId,
          namespace: upgRun.namespace,
          name: upgRun.name,
          policyName: upgRun.automation,
          repoName: upgRun.repo || 'acme/platform-gitops',
          targetPath: upgRun.packageName || 'dependencies',
          rootCause: `Upgrade ${upgRun.packageName || upgRun.name} in ${upgRun.repo || 'repository'}`,
          triggerSource: 'dependencyScan',
          phase: upgRun.phase,
          tier: 1,
          dryRun: false,
          modelPrimary: 'deepseek-v4.1-flash',
          steps: 5,
          costUsd: 0.0018,
          prUrl: upgRun.prUrl,
          prNumber: upgRun.prNumber,
          prState: upgRun.prState,
          startedAt: upgRun.startedAt,
          updatedAt: upgRun.startedAt,
          trustDecision: { effective: 'HITL', requested: 'HITL', reason: 'Dependency upgrade policy' },
          evidence: upgRun.verdictDigest
            ? {
                verdictDigest: upgRun.verdictDigest,
                sandboxClass: 'gvisor',
                egressHosts: [],
                validatorCommand: 'kubeconform -strict',
                validatorExitCode: 0,
                dryRunPassed: true,
                diffFiles: 1,
                diffLines: 4,
                secretScanPassed: true,
                recordedAt: upgRun.startedAt,
              }
            : undefined,
        };
        return send(
          res,
          200,
          'application/json',
          JSON.stringify({
            run: synthesized,
            steps: [
              {
                id: `${id}-s1`,
                seq: 1,
                kind: 'pre_check',
                payloadJson: JSON.stringify({ summary: 'Cluster health pre-flight passed before upgrade run' }),
                durationMs: 14,
                costUsd: 0,
              },
              {
                id: `${id}-s2`,
                seq: 2,
                kind: 'sandbox_validate',
                payloadJson: JSON.stringify({ summary: 'Offline kubeconform validation passed with exit code 0' }),
                durationMs: 420,
                costUsd: 0,
              },
            ],
            artifacts: [],
            evidence: synthesized.evidence,
            trustDecision: synthesized.trustDecision,
          }),
        );
      }
      return send(res, 404, 'application/json', '{"error":"run not found"}');
    }

    const art = p.match(/^\/api\/v1\/artifacts\/([\w-]+)$/);
    if (art && fs.existsSync(path.join(fixtures, `artifact-${art[1]}.diff`))) {
      return send(res, 200, 'text/x-diff; charset=utf-8', fs.readFileSync(path.join(fixtures, `artifact-${art[1]}.diff`)));
    }
    return send(res, 404, 'application/json', '{"error":"not found"}');
  }

  let file = path.resolve(dist, '.' + decodeURIComponent(p));
  if (!file.startsWith(dist) || !fs.existsSync(file) || !fs.statSync(file).isFile()) file = path.join(dist, 'index.html');
  send(res, 200, types[path.extname(file)] || 'application/octet-stream', fs.readFileSync(file));
});

server.listen(port, '127.0.0.1', () => console.log(`Proba fixtures on http://127.0.0.1:${port}/`));
