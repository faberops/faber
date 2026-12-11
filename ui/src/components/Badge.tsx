import { Tooltip } from '@base-ui/react/tooltip';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { phase, TRUST_EXPLANATIONS, type Tone } from '../format';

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

export function TrustLabel(props: { level?: string }) {
  const val = props.level;
  if (!val) return <span className="muted">None</span>;
  const explanation = TRUST_EXPLANATIONS[val] ?? `Trust level ${val}`;
  return (
    <Tooltip.Root>
      <Tooltip.Trigger
        render={
          <button
            type="button"
            className="trust-tip"
            onClick={(e) => e.stopPropagation()}
          />
        }
      >
        {val}
      </Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Positioner sideOffset={6} className="tip-pos">
          <Tooltip.Popup className="tip-pop">{explanation}</Tooltip.Popup>
        </Tooltip.Positioner>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

/**
 * React-state Copy button with HTTP non-localhost fallback.
 * When navigator.clipboard is unavailable, opens an inline selected readonly input.
 */
export function Copy(props: { text: string; label: string }) {
  const [copied, setCopied] = useState(false);
  const [fallback, setFallback] = useState(false);
  const inputRef = useRef<HTMLInputElement>(null);
  const timerRef = useRef<number>(0);

  useEffect(() => () => window.clearTimeout(timerRef.current), []);

  useEffect(() => {
    if (fallback && inputRef.current) {
      inputRef.current.focus();
      inputRef.current.select();
    }
  }, [fallback]);

  const markCopied = () => {
    setCopied(true);
    window.clearTimeout(timerRef.current);
    timerRef.current = window.setTimeout(() => setCopied(false), 1600);
  };

  const handleCopy = async () => {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      try {
        await navigator.clipboard.writeText(props.text);
        setFallback(false);
        markCopied();
        return;
      } catch {
        // Fall through to manual selection fallback.
      }
    }
    setFallback(true);
    window.requestAnimationFrame(() => {
      const el = inputRef.current;
      if (!el) return;
      el.focus();
      el.select();
      try {
        if (document.execCommand('copy')) {
          markCopied();
        }
      } catch {
        // Leave input selected for Ctrl/Cmd+C.
      }
    });
  };

  return (
    <span className="copy-wrap">
      <button
        type="button"
        className="copy"
        aria-label={`Copy ${props.label}`}
        onClick={(e) => {
          e.stopPropagation();
          void handleCopy();
        }}
      >
        {copied ? 'Copied' : 'Copy'}
      </button>
      {fallback ? (
        <input
          ref={inputRef}
          type="text"
          readOnly
          value={props.text}
          aria-label={`Full ${props.label}`}
          className="copy-fallback mono"
          onClick={(e) => {
            e.stopPropagation();
            e.currentTarget.select();
          }}
          onBlur={() => setFallback(false)}
        />
      ) : null}
      <span className="sr-only" role="status" aria-live="polite">
        {copied ? `Copied ${props.label}` : ''}
      </span>
    </span>
  );
}
