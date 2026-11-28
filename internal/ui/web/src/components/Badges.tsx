import React from 'react';
import { copyToClipboard } from '../api';

export function PhasePill({ phase }: { phase?: string }) {
  const normalized = (phase ?? 'Unknown').toLowerCase();
  let tone = 'pill-neutral';
  if (normalized === 'succeeded') tone = 'pill-emerald';
  else if (normalized === 'failed') tone = 'pill-rose';
  else if (normalized === 'running') tone = 'pill-cyan';
  else if (normalized === 'verifying') tone = 'pill-indigo';
  else if (normalized === 'pending' || normalized === 'settling' || normalized === 'waitingapproval') {
    tone = 'pill-amber';
  } else if (normalized === 'cancelled') {
    tone = 'pill-cancelled';
  } else if (normalized === 'skipped') {
    tone = 'pill-slate';
  }

  return (
    <span className={`pill ${tone}`}>
      {(normalized === 'running' || normalized === 'verifying') && <span className="pill-dot pulse" />}
      {phase || 'Unknown'}
    </span>
  );
}

export function TierBadge({ tier }: { tier: number }) {
  return (
    <span className={`badge ${tier >= 1 ? 'badge-cyan' : 'badge-slate'}`}>
      {tier >= 1 ? 'Tier 1' : 'Tier 0'}
    </span>
  );
}

export function VerifiedBadge() {
  return (
    <span className="badge badge-emerald" title="GitHub signed Verified commit">
      Verified
    </span>
  );
}

export function PRBadge({
  prNumber,
  prUrl,
  prState,
  prVerified,
}: {
  prNumber?: number;
  prUrl?: string;
  prState?: string;
  prVerified?: boolean;
}) {
  if (!prNumber && !prUrl && !prState) {
    return <span className="muted">none</span>;
  }

  const state = (prState ?? '').toLowerCase();
  let tone = 'pill-slate';
  if (state === 'merged') tone = 'pill-emerald';
  else if (state === 'open') tone = 'pill-cyan';
  else if (state === 'closed' || state === 'failed') tone = 'pill-rose';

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
        </a>
      ) : (
        <span className="mono">{label}</span>
      )}
      {prState && <span className={`pill pill-sm ${tone}`}>{prState}</span>}
      {prVerified && <VerifiedBadge />}
    </span>
  );
}

export function StepKindBadge({ kind }: { kind: string }) {
  let tone = 'badge-slate';
  if (kind === 'llm_turn') tone = 'badge-indigo';
  else if (kind === 'tool_call' || kind === 'tool_result') tone = 'badge-cyan';
  else if (kind === 'sandbox_exec') tone = 'badge-amber';
  else if (kind === 'diff_gate') tone = 'badge-rose';
  else if (kind === 'pr_sync') tone = 'badge-emerald';
  else if (kind === 'verifier') tone = 'badge-violet';
  else if (kind === 'approval') tone = 'badge-amber';
  return <span className={`badge mono ${tone}`}>{kind}</span>;
}

export function CopyButton({
  text,
  label = 'Copy',
  onCopied,
}: {
  text: string;
  label?: string;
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

  return (
    <button
      type="button"
      className={`btn btn-ghost btn-xs ${copied ? 'btn-copied' : ''}`}
      onClick={(e) => void handleCopy(e)}
    >
      {copied ? 'Copied' : label}
    </button>
  );
}
