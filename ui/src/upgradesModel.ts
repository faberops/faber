import type { Tone } from './format';
import type {
  UpgradeActiveRun,
  UpgradeConcurrencyHold,
  UpgradeObservation,
  UpgradesSummary,
  VersionQuarantine,
} from './types';

export type UpgradeQueueFilter = 'all' | 'soaking' | 'ready' | 'bypassed' | 'deferred';

export function formatUpgradeConcurrencyHold({ held, openPrs, cap }: UpgradeConcurrencyHold): string {
  return `${held} ${held === 1 ? 'upgrade' : 'upgrades'} waiting: ${openPrs} of ${cap} open upgrade PRs`;
}

export function observationKey(obs: UpgradeObservation): string {
  return `${obs.tenantNamespace}/${obs.repo}/${obs.manager}/${obs.packageName}@${obs.version}`;
}

export function soakStatusMeta(status?: string): [string, Tone] {
  switch ((status ?? '').toLowerCase()) {
    case 'soaking':
      return ['Soaking', 'blue'];
    case 'ready':
      return ['Ready', 'ok'];
    case 'bypassed':
      return ['Bypassed', 'warn'];
    case 'deferred':
      return ['Deferred', 'fail'];
    default:
      return [status ? status : 'Unknown', 'dim'];
  }
}

export function clusterHealthMeta(health?: string): [string, Tone] {
  switch ((health ?? '').toLowerCase()) {
    case 'healthy':
      return ['Healthy', 'ok'];
    case 'unhealthy':
      return ['Unhealthy', 'fail'];
    default:
      return ['Unknown', 'dim'];
  }
}

export function updateTypeTone(updateType?: string): Tone {
  switch ((updateType ?? '').toLowerCase()) {
    case 'major':
      return 'warn';
    case 'minor':
      return 'blue';
    case 'patch':
    case 'digest':
    default:
      return 'dim';
  }
}

export function formatSoakRemaining(seconds?: number, readyAt?: string, now = Date.now()): string {
  let rem = typeof seconds === 'number' && Number.isFinite(seconds) ? Math.max(0, Math.round(seconds)) : 0;
  if (readyAt) {
    const parsed = Date.parse(readyAt);
    if (!Number.isNaN(parsed)) {
      rem = Math.max(0, Math.round((parsed - now) / 1000));
    }
  }
  if (rem <= 0) return 'Ready now';
  if (rem < 60) return `${rem}s left`;
  const mins = Math.floor(rem / 60);
  if (mins < 60) return `${mins}m left`;
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  if (hours < 48) {
    return remMins > 0 ? `${hours}h ${remMins}m left` : `${hours}h left`;
  }
  const days = Math.floor(hours / 24);
  const remHours = hours % 24;
  return remHours > 0 ? `${days}d ${remHours}h left` : `${days}d left`;
}

export function formatQuarantineExpiry(expiresAt?: string, now = Date.now()): string {
  if (!expiresAt) return 'No expiry';
  const parsed = Date.parse(expiresAt);
  if (Number.isNaN(parsed)) return 'No expiry';
  const diffSec = Math.round((parsed - now) / 1000);
  if (diffSec <= 0) return 'Expired';
  const mins = Math.round(diffSec / 60);
  if (mins < 60) return `In ${Math.max(1, mins)}m`;
  const hours = Math.round(mins / 60);
  if (hours < 48) return `In ${hours}h`;
  const days = Math.round(hours / 24);
  return `In ${days}d`;
}

export function isObservationQuarantined(
  obs: Pick<UpgradeObservation, 'repo' | 'packageName' | 'version'>,
  quarantines: VersionQuarantine[],
): boolean {
  const repo = obs.repo.toLowerCase();
  const pkg = obs.packageName.toLowerCase();
  const ver = obs.version.trim();
  return quarantines.some(
    (q) => q.repo.toLowerCase() === repo && q.packageName.toLowerCase() === pkg && q.version.trim() === ver,
  );
}

export function filterObservations(
  observations: UpgradeObservation[],
  query: string,
  status: UpgradeQueueFilter,
): UpgradeObservation[] {
  const needle = query.trim().toLowerCase();
  return observations.filter((obs) => {
    if (status !== 'all' && obs.soakStatus.toLowerCase() !== status) return false;
    if (!needle) return true;
    const hay = [
      obs.packageName,
      obs.repo,
      obs.manager,
      obs.tenantNamespace,
      obs.currentVersion ?? '',
      obs.version,
      obs.updateType ?? '',
      obs.soakStatus,
      obs.clusterHealth,
      obs.preflightReason ?? '',
      obs.bypassSoakReason ?? '',
      obs.automationName ?? '',
      ...(obs.activeCves ?? []),
    ]
      .join(' ')
      .toLowerCase();
    return hay.includes(needle);
  });
}

export function filterActiveRuns(runs: UpgradeActiveRun[], query: string): UpgradeActiveRun[] {
  const needle = query.trim().toLowerCase();
  if (!needle) return runs;
  return runs.filter((r) => {
    const hay = [
      r.name,
      r.runId,
      r.automation,
      r.repo ?? '',
      r.packageName ?? '',
      r.phase,
      r.prNumber ? `#${r.prNumber}` : '',
      r.prState ?? '',
      r.prBranch ?? '',
      r.verdictDigest ?? '',
    ]
      .join(' ')
      .toLowerCase();
    return hay.includes(needle);
  });
}

export function filterQuarantines(quarantines: VersionQuarantine[], query: string): VersionQuarantine[] {
  const needle = query.trim().toLowerCase();
  if (!needle) return quarantines;
  return quarantines.filter((q) => {
    const hay = [q.id, q.packageName, q.repo, q.version, q.reason ?? '', q.runId ?? '', q.tenantNamespace]
      .join(' ')
      .toLowerCase();
    return hay.includes(needle);
  });
}

export function buildUpgradesSummary(
  observations: UpgradeObservation[],
  activeRuns: UpgradeActiveRun[],
  quarantines: VersionQuarantine[],
): UpgradesSummary {
  const summary: UpgradesSummary = {
    observations: observations.length,
    soaking: 0,
    ready: 0,
    deferred: 0,
    activeRuns: activeRuns.length,
    openPrs: 0,
    quarantines: quarantines.length,
  };
  for (const obs of observations) {
    switch (obs.soakStatus) {
      case 'soaking':
        summary.soaking++;
        break;
      case 'deferred':
        summary.deferred++;
        break;
      default:
        summary.ready++;
        break;
    }
  }
  for (const run of activeRuns) {
    if ((run.prState ?? '').toLowerCase() === 'open') {
      summary.openPrs++;
    }
  }
  return summary;
}

/**
 * Splits an OCI or registry-prefixed package name into a concise display name
 * and registry host so tables remain scannable without truncating distinct
 * packages to identical prefixes like "ghcr.io/home-operations/c...".
 */
export function splitPackageName(raw: string): { display: string; registry: string } {
  const trimmed = (raw || '').trim().replace(/^oci:\/\//, '');
  const slash = trimmed.indexOf('/');
  if (slash > 0) {
    const first = trimmed.slice(0, slash);
    const rest = trimmed.slice(slash + 1);
    if ((first.includes('.') || first.includes(':')) && rest) {
      return { display: rest, registry: first };
    }
  }
  return { display: trimmed, registry: '' };
}
