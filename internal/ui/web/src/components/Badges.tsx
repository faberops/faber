import React from 'react';
import { copyToClipboard } from '../api';
import type { CatalogCategory, CatalogSourceKind, CatalogTier, CorrelationStatus } from '../types';
import { IconCheck, IconCopy, IconCorrelate, IconExternal } from './Icons';

export type StatusTone = 'pass' | 'wait' | 'block' | 'accent' | 'neutral';

export function phaseTone(phase?: string): StatusTone {
  const normalized = (phase ?? '').toLowerCase();
  if (normalized === 'succeeded') return 'pass';
  if (normalized === 'failed') return 'block';
  if (normalized === 'running') return 'accent';
  if (
    normalized === 'verifying' ||
    normalized === 'pending' ||
    normalized === 'settling' ||
    normalized === 'waitingapproval'
  ) {
    return 'wait';
  }
  return 'neutral';
}

export function phaseLabel(phase?: string): string {
  if (!phase) return 'Idle';
  if (phase === 'WaitingApproval') return 'Waiting approval';
  return phase;
}

export function PhaseStatus({ phase }: { phase?: string }) {
  const tone = phaseTone(phase);
  return <span className={`status status-${tone}`}>{phaseLabel(phase)}</span>;
}

export function approvalTone(state?: string): StatusTone {
  const normalized = (state ?? '').toLowerCase();
  if (normalized === 'approved') return 'pass';
  if (normalized === 'rejected') return 'block';
  if (normalized === 'pending') return 'wait';
  return 'neutral';
}

export function fleetClusterStatusTone(status?: string): StatusTone {
  const normalized = (status ?? '').trim().toLowerCase();
  if (normalized === 'online') return 'pass';
  if (normalized === 'stale') return 'wait';
  if (normalized === 'offline') return 'block';
  return 'neutral';
}

export function fleetClusterStatusLabel(status?: string): string {
  switch ((status ?? '').trim().toLowerCase()) {
    case 'online':
      return 'Online';
    case 'stale':
      return 'Stale';
    case 'offline':
      return 'Offline';
    default:
      return status || 'Unknown';
  }
}

export function ApprovalProgressBadge({
  votes,
  required,
}: {
  votes: number;
  required: number;
}) {
  const safeReq = Math.max(1, required);
  const safeVotes = Math.max(0, votes);
  const met = safeVotes >= safeReq;
  return (
    <span
      className={`subtle-tag mono ${met ? '' : 'subtle-tag-accent'}`}
      title={`${safeVotes} of ${safeReq} required ${safeReq === 1 ? 'approval' : 'approvals'} recorded`}
    >
      {safeVotes}/{safeReq} {safeReq === 1 ? 'approval' : 'approvals'}
    </span>
  );
}

export function trustModeTone(mode?: string): StatusTone {
  const normalized = (mode ?? '').toLowerCase();
  if (normalized === 'auto') return 'pass';
  if (normalized === 'aitl') return 'accent';
  if (normalized === 'hitl') return 'wait';
  return 'neutral';
}

export function TrustModeBadge({
  mode,
  requestedMode,
}: {
  mode?: string;
  requestedMode?: string;
}) {
  const effective = mode || 'HITL';
  const downgraded = Boolean(requestedMode && requestedMode !== effective);
  return (
    <span
      className={`status status-${trustModeTone(effective)}`}
      title={
        downgraded
          ? `Trust mode downgraded from ${requestedMode} to ${effective}`
          : `Trust mode: ${effective}`
      }
    >
      {downgraded ? `${requestedMode} -> ${effective}` : effective}
    </span>
  );
}

export function actionStatusTone(status?: string): StatusTone {
  const normalized = (status ?? '').toLowerCase();
  if (normalized === 'succeeded') return 'pass';
  if (normalized === 'failed' || normalized === 'blocked') return 'block';
  if (normalized === 'pending_approval') return 'wait';
  if (normalized === 'shadow') return 'accent';
  return 'neutral';
}

export function formatActionStatus(status?: string): string {
  switch ((status ?? '').toLowerCase()) {
    case 'pending_approval':
      return 'Pending approval';
    case 'succeeded':
      return 'Succeeded';
    case 'failed':
      return 'Failed';
    case 'blocked':
      return 'Blocked';
    case 'shadow':
      return 'Shadow';
    case 'skipped':
      return 'Skipped';
    default:
      return status || 'Unknown';
  }
}

export function OriginBadge({ origin, actor }: { origin?: string; actor?: string }) {
  if (!origin && !actor) return null;
  const norm = (origin ?? '').trim().toLowerCase();
  const originClass =
    norm === 'ui' || norm === 'cli'
      ? 'origin-tag origin-tag-human'
      : norm === 'trigger'
        ? 'origin-tag origin-tag-auto'
        : 'origin-tag';
  return (
    <span className="row row-tight">
      {origin && (
        <span className={`${originClass} mono`} title={`Trigger origin: ${origin}`}>
          origin {origin}
        </span>
      )}
      {actor && (
        <span className="subtle-tag mono" title={`Initiated by ${actor}`}>
          actor {actor}
        </span>
      )}
    </span>
  );
}

export function CorrelationBadge({ correlation }: { correlation: CorrelationStatus }) {
  const absorbed = correlation.absorbedCount ?? 0;
  const workloadCount = correlation.affectedWorkloads?.length ?? 0;
  if (absorbed <= 0 && workloadCount === 0) return null;
  const label =
    absorbed > 0
      ? `Correlated (+${absorbed} absorbed)`
      : `Correlated (${workloadCount} ${workloadCount === 1 ? 'workload' : 'workloads'})`;
  const parts: string[] = [];
  if (correlation.groupBy) parts.push(`grouped by ${correlation.groupBy}`);
  if (correlation.groupId) parts.push(`group ${correlation.groupId}`);
  if (workloadCount > 0) parts.push(`${workloadCount} affected workloads`);
  return (
    <span
      className="subtle-tag subtle-tag-accent correlation-tag"
      title={parts.length > 0 ? `Cross-service correlation (${parts.join(', ')})` : 'Cross-service correlation'}
    >
      <IconCorrelate size={11} className="icon-xs" />
      <span>{label}</span>
    </span>
  );
}

export function SandboxVariantBadge({
  variant,
  templateName,
}: {
  variant?: string;
  templateName?: string;
}) {
  const norm = (variant ?? '').trim().toLowerCase();
  if (!norm) return null;
  let variantClass = 'sandbox-variant-base';
  let description = 'Base offline validation sandbox (kubeconform, Helm, Kustomize)';
  if (norm === 'security') {
    variantClass = 'sandbox-variant-security';
    description = 'Zero-egress security scanner sandbox (Trivy, Kyverno, Pluto)';
  } else if (norm === 'iac') {
    variantClass = 'sandbox-variant-iac';
    description = 'Zero-egress IaC validation sandbox (OpenTofu, TFLint)';
  }
  const title = templateName ? `${description}. Template: ${templateName}` : description;
  return (
    <span className={`sandbox-variant-badge ${variantClass} mono`} title={title}>
      sandbox:{norm}
    </span>
  );
}

export function learningSourceLabel(source?: string): string {
  switch ((source ?? '').trim().toLowerCase()) {
    case 'pr_review':
      return 'PR review';
    case 'pr_closed':
      return 'PR closed';
    case 'pr_human_edit':
      return 'Human edit';
    case 'hitl_rejection':
      return 'HITL rejection';
    case 'suggested_rule':
      return 'Suggested rule';
    default:
      return source ? source.replace(/_/g, ' ') : 'Signal';
  }
}

export function learningSourceTone(source?: string): StatusTone {
  switch ((source ?? '').trim().toLowerCase()) {
    case 'pr_review':
      return 'accent';
    case 'pr_closed':
    case 'hitl_rejection':
      return 'block';
    case 'pr_human_edit':
      return 'wait';
    case 'suggested_rule':
      return 'pass';
    default:
      return 'neutral';
  }
}

export function learningProposalStatusLabel(status?: string): string {
  switch ((status ?? '').trim().toLowerCase()) {
    case 'pr_opened':
      return 'PR opened';
    case 'merged':
      return 'Merged';
    case 'pending':
      return 'Pending';
    case 'rejected':
      return 'Rejected';
    case 'superseded':
      return 'Superseded';
    default:
      return status ? status.replace(/_/g, ' ') : 'Pending';
  }
}

export function learningProposalStatusTone(status?: string): StatusTone {
  switch ((status ?? '').trim().toLowerCase()) {
    case 'merged':
      return 'pass';
    case 'pr_opened':
      return 'accent';
    case 'pending':
      return 'wait';
    case 'rejected':
      return 'block';
    default:
      return 'neutral';
  }
}

export function StatusDot({ tone, title }: { tone: StatusTone; title?: string }) {
  return <span className={`dot dot-${tone}`} title={title} aria-hidden="true" />;
}

export function PRMeta({
  prNumber,
  prUrl,
  prState,
  prVerified,
  prCommitSha,
  prRole,
  compact = false,
}: {
  prNumber?: number;
  prUrl?: string;
  prState?: string;
  prVerified?: boolean;
  prCommitSha?: string;
  prRole?: 'opened' | 'updated';
  compact?: boolean;
}) {
  if (!prNumber && !prUrl && !prState) {
    return <span className="meta">None</span>;
  }

  const state = (prState ?? '').toLowerCase();
  let stateClass = 'meta';
  if (state === 'merged') stateClass = 'pr-state pr-state-merged';
  else if (state === 'open') stateClass = 'pr-state pr-state-open';
  else if (state === 'closed' || state === 'failed') stateClass = 'pr-state pr-state-closed';

  const label = prNumber ? `#${prNumber}` : prState || 'PR';
  const shortSha = prCommitSha ? prCommitSha.slice(0, 7) : '';
  const linkTitle = shortSha ? `Pull request ${label} at commit ${shortSha}` : `Pull request ${label}`;

  const roleMeta = prRole ? (
    <span className="pr-role-line">
      <span
        className="subtle-tag"
        title={
          prRole === 'updated'
            ? `Pushed a follow-up commit${shortSha ? ` (${shortSha})` : ''} to the existing PR branch`
            : `Initial run that opened PR ${label}${shortSha ? ` (${shortSha})` : ''}`
        }
      >
        {prRole === 'updated' ? 'Updated' : 'Opened'}
      </span>
      {shortSha && (
        <span className="meta mono pr-commit-chip" title={`Commit ${prCommitSha}`}>
          {shortSha}
        </span>
      )}
    </span>
  ) : null;

  const mainLine = (
    <span className="pr-inline">
      {prUrl ? (
        <a
          href={prUrl}
          target="_blank"
          rel="noopener noreferrer"
          className="pr-link mono"
          title={linkTitle}
          onClick={(e) => e.stopPropagation()}
        >
          {label}
          <IconExternal size={12} className="icon-xs" />
        </a>
      ) : (
        <span className="mono" title={linkTitle}>
          {label}
        </span>
      )}
      {prState && <span className={stateClass}>{prState}</span>}
      {!compact && roleMeta}
      {prVerified && (
        <span className="pr-verified" title="GitHub signed Verified commit">
          <IconCheck size={12} className="icon-xs" />
          {compact ? <span className="sr-only">Verified commit</span> : <span>Verified</span>}
        </span>
      )}
    </span>
  );

  if (compact && roleMeta) {
    return (
      <span className="pr-stack">
        {mainLine}
        {roleMeta}
      </span>
    );
  }

  return mainLine;
}

export function stepKindLabel(kind: string): string {
  switch (kind) {
    case 'llm_turn':
      return 'LLM turn';
    case 'tool_call':
      return 'Tool call';
    case 'tool_result':
      return 'Tool result';
    case 'sandbox_exec':
      return 'Sandbox';
    case 'extract_diff':
      return 'Extract diff';
    case 'diff_gate':
      return 'Diff gate';
    case 'pr_sync':
      return 'PR sync';
    case 'verifier':
      return 'Verifier';
    case 'approval':
      return 'Approval';
    case 'pr_feedback':
      return 'PR feedback';
    case 'pre_check':
    case 'precheck':
      return 'Pre-check';
    case 'action':
      return 'Action';
    default:
      return kind.replace(/_/g, ' ');
  }
}

export function catalogCategoryLabel(category?: CatalogCategory | string): string {
  switch ((category ?? '').trim().toLowerCase()) {
    case 'recipes':
      return 'Recipe';
    case 'inputs':
      return 'Input';
    case 'tools':
      return 'Tool';
    case 'outputs':
      return 'Output';
    default:
      return category || 'Pack';
  }
}

export function catalogCategoryPluralLabel(category: CatalogCategory): string {
  switch (category) {
    case 'recipes':
      return 'Recipes';
    case 'inputs':
      return 'Inputs';
    case 'tools':
      return 'Tools';
    case 'outputs':
      return 'Outputs';
  }
}

export function catalogTierLabel(tier?: CatalogTier | string): string {
  switch ((tier ?? '').trim().toLowerCase()) {
    case 'readonly':
      return 'Read-only';
    case 'gitops-pr':
      return 'GitOps PR';
    case 'rw':
      return 'RW';
    default:
      return tier || 'Unknown';
  }
}

export function catalogTierTone(tier?: CatalogTier | string): StatusTone {
  switch ((tier ?? '').trim().toLowerCase()) {
    case 'readonly':
      return 'pass';
    case 'gitops-pr':
      return 'accent';
    case 'rw':
      return 'wait';
    default:
      return 'neutral';
  }
}

export function CatalogCategoryBadge({ category }: { category: CatalogCategory | string }) {
  return <span className="subtle-tag">{catalogCategoryLabel(category)}</span>;
}

export function CatalogTierBadge({
  tier,
  defaultTrustMode,
}: {
  tier: CatalogTier | string;
  defaultTrustMode?: string;
}) {
  const normTier = (tier ?? '').trim().toLowerCase();
  const isRW = normTier === 'rw';
  const effectiveTrust = (defaultTrustMode ?? '').trim() || (isRW ? 'HITL' : 'Observe');

  return (
    <span className="row row-tight">
      <span
        className={`catalog-tier-badge catalog-tier-${normTier === 'gitops-pr' ? 'gitops' : normTier || 'readonly'}`}
        title={
          isRW
            ? `Read-write live cluster action pack, defaults to ${effectiveTrust}`
            : normTier === 'gitops-pr'
              ? 'Read-only cluster inspection with GitOps pull request output'
              : 'Read-only observation pack with zero cluster mutations'
        }
      >
        {catalogTierLabel(tier)}
      </span>
      <span
        className={`status status-${trustModeTone(effectiveTrust)}`}
        title={`Default trust mode: ${effectiveTrust}`}
      >
        Default {effectiveTrust}
      </span>
    </span>
  );
}

export function CatalogSourceKindBadge({ kind }: { kind: CatalogSourceKind }) {
  const norm = (kind ?? '').trim().toLowerCase();
  const label = norm === 'oci' ? 'OCI' : norm === 'local' ? 'Local' : norm === 'embedded' ? 'Embedded' : kind;
  return (
    <span className={`subtle-tag mono ${norm === 'oci' ? 'subtle-tag-accent' : ''}`}>
      {label}
    </span>
  );
}

export function CopyButton({
  text,
  label = 'Copy',
  iconOnly = false,
  onCopied,
}: {
  text: string;
  label?: string;
  iconOnly?: boolean;
  onCopied?: (label: string) => void;
}) {
  const [copied, setCopied] = React.useState(false);
  const timerRef = React.useRef<number | null>(null);

  React.useEffect(() => {
    return () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
    };
  }, []);

  const handleCopy = async (e: React.MouseEvent) => {
    e.stopPropagation();
    const ok = await copyToClipboard(text);
    if (ok) {
      setCopied(true);
      onCopied?.(label);
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
      timerRef.current = window.setTimeout(() => {
        setCopied(false);
        timerRef.current = null;
      }, 1800);
    }
  };

  if (iconOnly) {
    return (
      <button
        type="button"
        className={`icon-copy-btn ${copied ? 'copied' : ''}`}
        onClick={(e) => void handleCopy(e)}
        aria-label={copied ? 'Copied' : label}
        title={copied ? 'Copied' : label}
      >
        {copied ? <IconCheck size={13} className="icon-sm" /> : <IconCopy size={13} className="icon-sm" />}
      </button>
    );
  }

  return (
    <button
      type="button"
      className={`btn quiet sm ${copied ? 'is-copied' : ''}`}
      onClick={(e) => void handleCopy(e)}
    >
      {copied ? <IconCheck size={13} className="icon-sm" /> : <IconCopy size={13} className="icon-sm" />}
      <span>{copied ? 'Copied' : label}</span>
    </button>
  );
}
