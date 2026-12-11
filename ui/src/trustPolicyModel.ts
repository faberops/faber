import type { ChangeFreezeWindow, ProtectedWorkloadRule } from './types';

const pad = (h: number) => String(h).padStart(2, '0');

/**
 * Formats a change freeze window the way the controller evaluates it
 * (internal/operator/trust windowMatchesTime): start hour inclusive, end hour
 * exclusive, equal hours cover the whole day, and start after end wraps past midnight.
 */
export function formatFreezeWindow(w: ChangeFreezeWindow): string {
  const days = w.daysOfWeek?.length ? w.daysOfWeek.join(', ') : 'Every day';
  const tz = w.timezone?.trim() || 'UTC';
  const start = w.startHour ?? 0;
  const end = w.endHour ?? 0;
  let hours: string;
  if (start === end) hours = 'all day';
  else if (start < end) hours = `${pad(start)}:00 to ${pad(end)}:00`;
  else hours = `${pad(start)}:00 to ${pad(end)}:00 next day`;
  return `${days}, ${hours} ${tz}`;
}

/** Lists the selectors of a protected workload rule as label and value pairs. The ceiling is rendered separately. */
export function protectedWorkloadScope(r: ProtectedWorkloadRule): { k: string; v: string }[] {
  const out: { k: string; v: string }[] = [];
  out.push({ k: 'Namespaces', v: r.namespaces?.length ? r.namespaces.join(', ') : 'All' });
  if (r.workloadNames?.length) out.push({ k: 'Workloads', v: r.workloadNames.join(', ') });
  if (r.pathPatterns?.length) out.push({ k: 'Paths', v: r.pathPatterns.join(', ') });
  if (r.forbidMemoryReduction) out.push({ k: 'Memory', v: 'No reductions' });
  return out;
}
