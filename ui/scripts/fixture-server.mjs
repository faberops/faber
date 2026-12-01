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

const types = { '.html': 'text/html; charset=utf-8', '.css': 'text/css', '.js': 'text/javascript', '.svg': 'image/svg+xml', '.woff2': 'font/woff2', '.txt': 'text/plain; charset=utf-8' };

function fixture(name) {
  const raw = fs.readFileSync(path.join(fixtures, name), 'utf8');
  const now = Date.now();
  return raw.replace(/"@-(\d+)s"/g, (_, s) => JSON.stringify(new Date(now - Number(s) * 1000).toISOString()))
    .replace(/"@\+(\d+)s"/g, (_, s) => JSON.stringify(new Date(now + Number(s) * 1000).toISOString()));
}

const routes = [
  [/^\/api\/v1\/health$/, 'health.json'],
  [/^\/api\/v1\/whoami$/, 'whoami.json'],
  [/^\/api\/v1\/overview$/, 'overview.json'],
  [/^\/api\/v1\/system\/pause$/, 'pause.json'],
  [/^\/api\/v1\/runs$/, 'runs.json'],
  [/^\/api\/v1\/(automations|policies)$/, 'automations.json'],
  [/^\/api\/v1\/connectors$/, 'connectors.json'],
  [/^\/api\/v1\/repositories$/, 'repositories.json'],
  [/^\/api\/v1\/trustpolicies$/, 'trustpolicies.json'],
  [/^\/api\/v1\/clusters$/, 'clusters.json'],
  [/^\/api\/v1\/catalog$/, 'catalog.json'],
  [/^\/api\/v1\/scorecard$/, 'scorecard.json'],
  [/^\/api\/v1\/fleet\/clusters$/, 'fleet-clusters.json'],
];

function send(res, status, type, body) {
  res.writeHead(status, { 'content-type': type, 'cache-control': 'no-store' });
  res.end(body);
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url, 'http://x');
  const p = url.pathname;
  if (p === '/api/v1/events') {
    res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-store', connection: 'keep-alive' });
    res.write(': proba fixtures\n\n');
    const t = setInterval(() => res.write(': keepalive\n\n'), 15000);
    req.on('close', () => clearInterval(t));
    return;
  }
  if (p.startsWith('/api/')) {
    if (req.method === 'POST' && /^\/api\/v1\/runs\/[^/]+\/(approve|reject)$/.test(p)) {
      return send(res, 200, 'application/json', JSON.stringify({ runId: p.split('/')[4], decision: p.endsWith('approve') ? 'approved' : 'rejected', state: 'Decided' }));
    }
    for (const [re, file] of routes) if (re.test(p)) return send(res, 200, 'application/json', fixture(file));
    const run = p.match(/^\/api\/v1\/runs\/([\w-]+)$/);
    if (run) {
      const file = `run-${run[1]}.json`;
      if (fs.existsSync(path.join(fixtures, file))) return send(res, 200, 'application/json', fixture(file));
      const summary = JSON.parse(fixture('runs.json')).items.find((r) => r.id === run[1]);
      if (!summary) return send(res, 404, 'application/json', '{"error":"run not found"}');
      return send(res, 200, 'application/json', JSON.stringify({ run: summary, steps: [], artifacts: [], evidence: summary.evidence, trustDecision: summary.trustDecision }));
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
