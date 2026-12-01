import { Dialog } from '@base-ui/react/dialog';
import { useEffect, useMemo, useState, type KeyboardEvent } from 'react';

export interface Command {
  id: string;
  label: string;
  hint?: string;
  run: () => void;
}

/** Cmd or Ctrl+K palette. Type to filter, arrows to move, Enter to run, Esc to close. */
export function Palette(props: { open: boolean; onOpenChange: (open: boolean) => void; commands: Command[] }) {
  const [query, setQuery] = useState('');
  const [active, setActive] = useState(0);

  const results = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return props.commands.slice(0, 40);
    return props.commands
      .filter((c) => c.label.toLowerCase().includes(q) || c.hint?.toLowerCase().includes(q))
      .slice(0, 40);
  }, [query, props.commands]);

  useEffect(() => {
    if (props.open) {
      setQuery('');
      setActive(0);
    }
  }, [props.open]);

  useEffect(() => {
    setActive(0);
  }, [query]);

  const runAt = (i: number) => {
    const c = results[i];
    if (!c) return;
    props.onOpenChange(false);
    c.run();
  };

  const onKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setActive((a) => Math.min(a + 1, results.length - 1));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      setActive((a) => Math.max(a - 1, 0));
    } else if (e.key === 'Enter') {
      e.preventDefault();
      runAt(active);
    }
  };

  return (
    <Dialog.Root open={props.open} onOpenChange={props.onOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="pal-backdrop" />
        <Dialog.Popup className="pal" aria-label="Command palette">
          <Dialog.Title className="sr-only">Command palette</Dialog.Title>
          <input
            autoFocus
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={onKeyDown}
            placeholder="Jump to a view or run, or switch theme"
            aria-label="Search commands"
            aria-controls="palette-list"
            aria-activedescendant={results[active] ? `pal-${results[active].id}` : undefined}
            role="combobox"
            aria-expanded="true"
          />
          <ul id="palette-list" role="listbox">
            {results.length === 0 ? <li aria-disabled="true">No match</li> : null}
            {results.map((c, i) => (
              <li
                key={c.id}
                id={`pal-${c.id}`}
                role="option"
                aria-selected={i === active}
                onMouseMove={() => setActive(i)}
                onClick={() => runAt(i)}
              >
                <span>{c.label}</span>
                {c.hint ? <span className="hint mono">{c.hint}</span> : null}
              </li>
            ))}
          </ul>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
