import React from 'react';
import { copyToClipboard } from '../api';
import { IconCheck, IconCopy, IconExternal } from './Icons';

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

export function StatusDot({ tone, title }: { tone: StatusTone; title?: string }) {
  return <span className={`dot dot-${tone}`} title={title} aria-hidden="true" />;
}

export function PRMeta({
  prNumber,
  prUrl,
  prState,
  prVerified,
  compact = false,
}: {
  prNumber?: number;
  prUrl?: string;
  prState?: string;
  prVerified?: boolean;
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

  return (
    <span className="pr-inline">
      {prUrl ? (
        <a
          href={prUrl}
          target="_blank"
          rel="noreferrer"
          className="pr-link mono"
          onClick={(e) => e.stopPropagation()}
        >
          {label}
          <IconExternal size={12} className="icon-xs" />
        </a>
      ) : (
        <span className="mono">{label}</span>
      )}
      {prState && <span className={stateClass}>{prState}</span>}
      {prVerified && (
        <span className="pr-verified" title="GitHub signed Verified commit">
          <IconCheck size={12} className="icon-xs" />
          {!compact && <span>Verified</span>}
        </span>
      )}
    </span>
  );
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
    case 'diff_gate':
      return 'Diff gate';
    case 'pr_sync':
      return 'PR sync';
    case 'verifier':
      return 'Verifier';
    case 'approval':
      return 'Approval';
    default:
      return kind.replace(/_/g, ' ');
  }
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

  const handleCopy = async (e: React.MouseEvent) => {
    e.stopPropagation();
    const ok = await copyToClipboard(text);
    if (ok) {
      setCopied(true);
      onCopied?.(label);
      window.setTimeout(() => setCopied(false), 1800);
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
