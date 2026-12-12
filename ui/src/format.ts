import type { Evidence, Run, RunStep } from './types';

export function ago(iso?: string, now = Date.now()): string {
  if (!iso) return 'never';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return 'unknown';
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return `${s}s ago`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h}h ago`;
  return `${Math.round(h / 24)}d ago`;
}

export function absTime(iso?: string): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  try {
    return new Date(t).toLocaleString();
  } catch {
    return iso;
  }
}

export function untilMinutes(iso?: string, now = Date.now()): number | null {
  if (!iso) return null;
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return null;
  return Math.round((t - now) / 60000);
}

export function until(iso?: string, now = Date.now()): string {
  const m = untilMinutes(iso, now);
  if (m === null) return '';
  if (m <= 0) return 'expired';
  if (m < 60) return `expires in ${m}m`;
  return `expires in ${Math.round(m / 60)}h`;
}

export function elapsed(iso?: string, now = Date.now()): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const rem = s % 60;
  return rem > 0 ? `${m}m ${rem}s` : `${m}m`;
}

export function usd(v?: number): string {
  if (v === undefined || v === null || !Number.isFinite(v)) return 'No data';
  if (v === 0) return '$0';
  if (v < 0.01) return `$${v.toFixed(4)}`;
  if (v < 100) return `$${v.toFixed(2)}`;
  return `$${Math.round(v).toLocaleString('en-US')}`;
}

export function ms(v?: number): string {
  if (!v || !Number.isFinite(v) || v <= 0) return '';
  if (v < 1000) return `${Math.round(v)} ms`;
  return `${(v / 1000).toFixed(1)} s`;
}

/** sha256:9f3a81c04b7e, enough to compare by eye, the copy button carries the full digest. */
export function shortDigest(d?: string): string {
  if (!d) return '';
  const [algo, hex] = d.includes(':') ? d.split(':', 2) : ['sha256', d];
  return `${algo}:${hex.slice(0, 12)}`;
}

/** First 8 hex digits of a digest, for dense tables. */
export function shortHex(d: string): string {
  const hex = d.includes(':') ? d.split(':', 2)[1] : d;
  return hex.slice(0, 8);
}

export type Tone = 'ok' | 'warn' | 'fail' | 'blue' | 'dim';

const phaseMap: Record<string, [string, Tone]> = {
  WaitingApproval: ['Awaiting approval', 'warn'],
  Succeeded: ['Succeeded', 'ok'],
  Completed: ['Completed', 'ok'],
  Failed: ['Failed', 'fail'],
  Rejected: ['Rejected', 'dim'],
  Cancelled: ['Cancelled', 'dim'],
  ApprovalExpired: ['Approval expired', 'warn'],
  Skipped: ['Skipped', 'dim'],
  Pending: ['Queued', 'dim'],
  Settling: ['Settling', 'blue'],
  Verifying: ['Verifying', 'blue'],
  Running: ['Running', 'blue'],
};

export function phase(p: string): [string, Tone] {
  return phaseMap[p] ?? [p ? 'Running' : 'Unknown', p ? 'blue' : 'dim'];
}

export function isWaiting(run?: Run): boolean {
  return run?.phase === 'WaitingApproval';
}

export function isRunning(run?: Run): boolean {
  if (!run) return false;
  if (run.phase === 'Pending' || run.phase === 'Running' || run.phase === 'Verifying') return true;
  return phase(run.phase)[1] === 'blue';
}

export function target(run: Run): string {
  return run.targetPath ? `${run.namespace}/${run.targetPath}` : run.namespace;
}

export function host(url?: string): string {
  if (!url) return '';
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}

export function safeUrlPath(raw?: string): string {
  if (!raw) return '';
  try {
    return new URL(raw).pathname;
  } catch {
    return '';
  }
}

export function safeHttpUrl(raw?: string): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
      return parsed.href;
    }
    return null;
  } catch {
    return null;
  }
}

export function fallbackLeadFromSteps(steps?: RunStep[]): string {
  if (!steps || steps.length === 0) return '';
  for (let i = steps.length - 1; i >= 0; i--) {
    const st = steps[i];
    if (st.kind !== 'llm_turn' || !st.payloadJson) continue;
    try {
      const p = JSON.parse(st.payloadJson) as Record<string, unknown>;
      if (typeof p.summary === 'string' && p.summary.trim()) return p.summary.trim();
    } catch {
      if (st.payloadJson.trim()) return st.payloadJson.trim().slice(0, 160);
    }
  }
  return '';
}

function proposalFromRunPayload(run: Run): string {
  if (run.outputJson) {
    try {
      const out = JSON.parse(run.outputJson) as Record<string, unknown>;
      const title =
        (typeof out.prTitle === 'string' && out.prTitle.trim()) ||
        (typeof out.title === 'string' && out.title.trim()) ||
        '';
      if (title) return title;
      if (typeof out.summary === 'string' && out.summary.trim()) {
        const firstLine = out.summary.trim().split(/\r?\n/)[0].trim();
        if (firstLine) {
          return firstLine.length > 140 ? firstLine.slice(0, 140).trimEnd() : firstLine;
        }
      }
    } catch {
      /* ignore malformed JSON */
    }
  }
  if (run.inputJson) {
    try {
      const inp = JSON.parse(run.inputJson) as Record<string, unknown>;
      const pkgRaw = typeof inp.packageName === 'string' ? inp.packageName.trim() : '';
      if (pkgRaw) {
        const slash = pkgRaw.indexOf('/');
        const shortPkg =
          slash > 0 && (pkgRaw.slice(0, slash).includes('.') || pkgRaw.slice(0, slash).includes(':'))
            ? pkgRaw.slice(slash + 1)
            : pkgRaw;
        const upg = inp.upgrade as Record<string, unknown> | undefined;
        const changes = Array.isArray(upg?.changes) ? (upg.changes as Array<Record<string, unknown>>) : [];
        const ch = changes[0];
        const dep = (ch?.Dependency ?? ch?.dependency) as Record<string, unknown> | undefined;
        const curV = typeof dep?.currentValue === 'string' ? dep.currentValue.trim() : '';
        const newV =
          (typeof ch?.NewVersion === 'string' && ch.NewVersion.trim()) ||
          (typeof ch?.newVersion === 'string' && ch.newVersion.trim()) ||
          '';
        if (curV && newV && curV !== newV) {
          return `Update ${shortPkg} (${curV} -> ${newV})`;
        }
        return `Update ${shortPkg}`;
      }
    } catch {
      /* ignore malformed JSON */
    }
  }
  if (run.dedupeKey && run.dedupeKey.startsWith('upgrade/')) {
    const raw = run.dedupeKey.slice('upgrade/'.length).split('#')[0];
    const colon = raw.indexOf(':');
    const pkgVer = colon >= 0 ? raw.slice(colon + 1) : raw;
    const at = pkgVer.lastIndexOf('@');
    const pkgRaw = at > 0 ? pkgVer.slice(0, at) : pkgVer;
    const ver = at > 0 ? pkgVer.slice(at + 1) : '';
    if (pkgRaw) {
      const slash = pkgRaw.indexOf('/');
      const shortPkg =
        slash > 0 && (pkgRaw.slice(0, slash).includes('.') || pkgRaw.slice(0, slash).includes(':'))
          ? pkgRaw.slice(slash + 1)
          : pkgRaw;
      return ver ? `Update ${shortPkg} to ${ver}` : `Update ${shortPkg}`;
    }
  }
  return '';
}

export function runProposal(run: Run, steps?: RunStep[]): string {
  if (run.rootCause && run.rootCause.trim()) return run.rootCause.trim();
  const fromPayload = proposalFromRunPayload(run);
  if (fromPayload) return fromPayload;
  const fromStep = fallbackLeadFromSteps(steps);
  if (fromStep) return fromStep;
  return `${run.policyName} on ${target(run)}`;
}

// runHeadline returns a concise, single-sentence headline for table rows and compact HUD chips
// so multi-paragraph model summaries never blow up table row heights.
export function runHeadline(run: Run, steps?: RunStep[]): string {
  if (run.outputJson) {
    try {
      const out = JSON.parse(run.outputJson) as Record<string, unknown>;
      const prTitle = typeof out.prTitle === 'string' ? out.prTitle.trim() : '';
      if (prTitle) return prTitle;
    } catch {
      // Ignore malformed JSON.
    }
  }
  const raw = runProposal(run, steps).replace(/\s+/g, ' ').trim();
  if (!raw) return `${run.policyName} on ${target(run)}`;

  // Take the first clean sentence if the summary is a long multi-sentence paragraph.
  if (raw.length > 110) {
    const sentenceEnd = raw.search(/[.!?](?:\s|$)/);
    if (sentenceEnd >= 18 && sentenceEnd <= 120) {
      return raw.slice(0, sentenceEnd + 1).trim();
    }
    const cut = raw.slice(0, 114);
    const lastSpace = cut.lastIndexOf(' ');
    return (lastSpace > 48 ? cut.slice(0, lastSpace) : cut).trim();
  }
  return raw;
}

export interface DiffLine {
  kind: 'hunk' | 'add' | 'del' | 'ctx';
  oldNum: number | null;
  newNum: number | null;
  sign: string;
  body: string;
}

export interface DiffFile {
  path: string;
  adds: number;
  dels: number;
  lines: DiffLine[];
}

export interface ParsedDiff {
  files: DiffFile[];
  totalAdds: number;
  totalDels: number;
  totalLines: number;
  truncated: boolean;
}

export const MAX_DIFF_LINES = 600;

export function parseUnifiedDiff(text: string, maxLines: number | null = MAX_DIFF_LINES): ParsedDiff {
  const rawLines = text.replace(/\n$/, '').split('\n');
  const totalLines = rawLines.length;
  const truncated = maxLines !== null && totalLines > maxLines;
  const slice = truncated ? rawLines.slice(0, maxLines) : rawLines;

  const files: DiffFile[] = [];
  let current: DiffFile | null = null;
  let oldNum = 0;
  let newNum = 0;
  let totalAdds = 0;
  let totalDels = 0;

  const ensureFile = (filePath: string): DiffFile => {
    const f: DiffFile = { path: filePath, adds: 0, dels: 0, lines: [] };
    files.push(f);
    current = f;
    return f;
  };

  for (const line of slice) {
    if (line.startsWith('diff --git ')) {
      const m = line.match(/^diff --git a\/(.+?) b\/(.+)$/);
      ensureFile(m ? m[2] : line.slice(11));
      continue;
    }
    if (line.startsWith('index ') || line.startsWith('--- ')) continue;
    if (line.startsWith('+++ ')) {
      const p = line.replace(/^\+\+\+ (b\/)?/, '');
      if (current === null) ensureFile(p);
      else if (p && p !== '/dev/null') (current as DiffFile).path = p;
      continue;
    }
    const file: DiffFile = current ?? ensureFile('patch');
    if (line.startsWith('@@')) {
      const m = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      if (m) {
        oldNum = Number(m[1]);
        newNum = Number(m[2]);
      }
      file.lines.push({ kind: 'hunk', oldNum: null, newNum: null, sign: '', body: line });
    } else if (line.startsWith('+')) {
      file.adds++;
      totalAdds++;
      file.lines.push({ kind: 'add', oldNum: null, newNum: newNum++, sign: '+', body: line.slice(1) });
    } else if (line.startsWith('-')) {
      file.dels++;
      totalDels++;
      file.lines.push({ kind: 'del', oldNum: oldNum++, newNum: null, sign: '-', body: line.slice(1) });
    } else if (line.startsWith('\\')) {
      file.lines.push({ kind: 'hunk', oldNum: null, newNum: null, sign: '', body: line });
    } else {
      file.lines.push({
        kind: 'ctx',
        oldNum: oldNum++,
        newNum: newNum++,
        sign: ' ',
        body: line.startsWith(' ') ? line.slice(1) : line,
      });
    }
  }

  return { files, totalAdds, totalDels, totalLines, truncated };
}

export function changeBadge(ev?: Evidence, parsed?: ParsedDiff | null): string {
  if (parsed && (parsed.totalAdds > 0 || parsed.totalDels > 0)) {
    return `+${parsed.totalAdds} -${parsed.totalDels}`;
  }
  if (ev && ev.diffLines && ev.diffLines > 0) {
    return `${ev.diffLines} ${ev.diffLines === 1 ? 'line' : 'lines'}`;
  }
  return '';
}

export function changeDetail(ev?: Evidence, parsed?: ParsedDiff | null): string {
  const files = parsed ? parsed.files.length : (ev?.diffFiles ?? 0);
  if (parsed && (parsed.totalAdds > 0 || parsed.totalDels > 0)) {
    return `+${parsed.totalAdds} -${parsed.totalDels} in ${files} ${files === 1 ? 'file' : 'files'}`;
  }
  if (ev && ev.diffLines && ev.diffLines > 0) {
    const f = files || 1;
    return `${ev.diffLines} ${ev.diffLines === 1 ? 'line' : 'lines'} in ${f} ${f === 1 ? 'file' : 'files'}`;
  }
  return 'No diff';
}

export const TRUST_EXPLANATIONS: Record<string, string> = {
  Observe: 'Observe: read-only findings and briefs, never opens pull requests or mutates cluster state.',
  HITL: 'HITL (Human in the loop): proposes a validated diff and waits for human approval before opening a pull request.',
  AITL: 'AITL (AI in the loop): a second verifier model checks the validated diff before opening a pull request.',
  Auto: 'Auto: opens and merges validated changes automatically when all safety checks pass.',
};

/**
 * Merges a freshly fetched page-0 head of runs into an existing loaded run list,
 * updating modified runs in place while preserving older loaded pages.
 */
export function mergeHeadRuns<T extends { id: string }>(head: T[], existing: T[]): T[] {
  const seen = new Set<string>();
  const out: T[] = [];
  for (const item of head) {
    if (!seen.has(item.id)) {
      seen.add(item.id);
      out.push(item);
    }
  }
  for (const item of existing) {
    if (!seen.has(item.id)) {
      seen.add(item.id);
      out.push(item);
    }
  }
  return out;
}
