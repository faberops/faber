import { useRef, type KeyboardEvent } from 'react';
import { flushSync } from 'react-dom';

export interface TabItem<K extends string> {
  key: K;
  label: string;
}

/** WAI-ARIA tabs with roving tabindex, ArrowLeft, ArrowRight, Home and End. */
export function Tabs<K extends string>(props: {
  label: string;
  className?: string;
  items: TabItem<K>[];
  value: K;
  onChange: (k: K) => void;
  panelId: string;
  idPrefix: string;
}) {
  const refs = useRef<(HTMLButtonElement | null)[]>([]);
  const index = props.items.findIndex((t) => t.key === props.value);

  const onKeyDown = (e: KeyboardEvent<HTMLButtonElement>) => {
    const n = props.items.length;
    let next = -1;
    if (e.key === 'ArrowRight') next = (index + 1) % n;
    else if (e.key === 'ArrowLeft') next = (index - 1 + n) % n;
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = n - 1;
    if (next < 0) return;
    e.preventDefault();
    // Commit the selection before moving focus so aria-selected and focus agree.
    flushSync(() => props.onChange(props.items[next].key));
    refs.current[next]?.focus();
  };

  return (
    <div className={`seg ${props.className ?? ''}`} role="tablist" aria-orientation="horizontal" aria-label={props.label}>
      {props.items.map((t, i) => (
        <button
          key={t.key}
          ref={(el) => {
            refs.current[i] = el;
          }}
          id={`${props.idPrefix}-${t.key}`}
          type="button"
          role="tab"
          aria-selected={t.key === props.value}
          aria-controls={props.panelId}
          tabIndex={t.key === props.value ? 0 : -1}
          onClick={() => props.onChange(t.key)}
          onKeyDown={onKeyDown}
        >
          {t.label}
        </button>
      ))}
    </div>
  );
}
