import type { Run } from './types';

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

export function until(iso?: string, now = Date.now()): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const m = Math.round((t - now) / 60000);
  if (m <= 0) return 'expired';
  if (m < 60) return `expires in ${m}m`;
  return `expires in ${Math.round(m / 60)}h`;
}

export function usd(v?: number): string {
  if (v === undefined || v === null) return '$0';
  if (v === 0) return '$0';
  if (v < 0.01) return `$${v.toFixed(4)}`;
  if (v < 100) return `$${v.toFixed(2)}`;
  return `$${Math.round(v).toLocaleString('en-US')}`;
}

export function ms(v?: number): string {
  if (!v) return '0 ms';
  if (v < 1000) return `${v} ms`;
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
  Rejected: ['Rejected', 'fail'],
  Cancelled: ['Cancelled', 'fail'],
  ApprovalExpired: ['Approval expired', 'fail'],
  Skipped: ['Skipped', 'dim'],
  Pending: ['Queued', 'dim'],
  Verifying: ['Verifying', 'blue'],
};

export function phase(p: string): [string, Tone] {
  return phaseMap[p] ?? [p ? 'Running' : 'Unknown', p ? 'blue' : 'dim'];
}

export function isWaiting(run?: Run): boolean {
  return run?.phase === 'WaitingApproval';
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
