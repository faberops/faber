import type { ReactNode } from 'react';
import { phase, type Tone } from '../format';

export function Badge(props: { tone: Tone; children: ReactNode }) {
  return <span className={`badge b-${props.tone}`}>{props.children}</span>;
}

export function PhaseBadge(props: { phase: string }) {
  const [label, tone] = phase(props.phase);
  return <Badge tone={tone}>{label}</Badge>;
}

export function Ready(props: { ready?: boolean; yes?: string; no?: string }) {
  return (
    <span className="nw inline-flex items-center gap-1.5">
      <span className={`dot ${props.ready ? 'ok' : 'warn'}`} aria-hidden="true" />
      {props.ready ? (props.yes ?? 'Ready') : (props.no ?? 'Not ready')}
    </span>
  );
}

export function Pass(props: { value?: boolean; none?: string }) {
  if (props.value === undefined) return <Badge tone="dim">{props.none ?? 'Not run'}</Badge>;
  return props.value ? <Badge tone="ok">Pass</Badge> : <Badge tone="fail">Fail</Badge>;
}

export function Copy(props: { text: string; label: string }) {
  return (
    <button
      type="button"
      className="copy"
      aria-label={`Copy ${props.label}`}
      onClick={(e) => {
        const btn = e.currentTarget;
        void navigator.clipboard?.writeText(props.text).then(() => {
          btn.textContent = 'Copied';
          window.setTimeout(() => {
            btn.textContent = 'Copy';
          }, 1400);
        });
      }}
    >
      Copy
    </button>
  );
}
