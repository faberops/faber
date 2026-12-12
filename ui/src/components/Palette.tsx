import { Dialog } from '@base-ui/react/dialog';
import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react';
import { SearchIcon } from './Icons';
import { PhaseBadge } from './Badge';
import { useDialogFocusRestore } from './Dialogs';

export type CommandGroup = 'Actions' | 'Views' | 'Runs';

export interface Command {
  id: string;
  group: CommandGroup;
  label: string;
  hint?: string;
  phase?: string;
  run: () => void;
}

const GROUP_ORDER: CommandGroup[] = ['Actions', 'Views', 'Runs'];

/** Cmd or Ctrl+K palette. Type to filter, arrows to move, Enter to run, Esc to close. */
export function Palette(props: { open: boolean; onOpenChange: (open: boolean) => void; commands: Command[] }) {
  useDialogFocusRestore(props.open);
  const [query, setQuery] = useState('');
  const [active, setActive] = useState(0);
  const itemRefs = useRef(new Map<number, HTMLLIElement>());

  const results = useMemo(() => {
    const q = query.trim().toLowerCase();
    const list = !q
      ? props.commands
      : props.commands.filter(
          (c) =>
            c.label.toLowerCase().includes(q) ||
            (c.hint?.toLowerCase().includes(q) ?? false) ||
            c.group.toLowerCase().includes(q),
        );
    return list.slice(0, 50);
  }, [query, props.commands]);

  const grouped = useMemo(() => {
    const out: { group: CommandGroup; items: { cmd: Command; idx: number }[] }[] = [];
    let flatIdx = 0;
    for (const g of GROUP_ORDER) {
      const matches = results.filter((c) => c.group === g);
      if (matches.length === 0) continue;
      out.push({
        group: g,
        items: matches.map((cmd) => ({ cmd, idx: flatIdx++ })),
      });
    }
    return out;
  }, [results]);

  const flatOrdered = useMemo(() => grouped.flatMap((g) => g.items.map((x) => x.cmd)), [grouped]);

  useEffect(() => {
    if (props.open) {
      setQuery('');
      setActive(0);
    }
  }, [props.open]);

  useEffect(() => {
    setActive(0);
  }, [query]);

  useEffect(() => {
    itemRefs.current.get(active)?.scrollIntoView({ block: 'nearest' });
  }, [active]);

  const runAt = (i: number) => {
    const c = flatOrdered[i];
    if (!c) return;
    props.onOpenChange(false);
    c.run();
  };

  const onKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setActive((a) => Math.min(a + 1, Math.max(0, flatOrdered.length - 1)));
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
        <Dialog.Popup className="pal" aria-modal="true">
          <Dialog.Title className="sr-only">Command palette</Dialog.Title>
          <div className="pal-search">
            <SearchIcon />
            <input
              autoFocus
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              onKeyDown={onKeyDown}
              placeholder="Search actions, views or runs"
              aria-label="Search commands"
              aria-controls="palette-list"
              aria-activedescendant={flatOrdered[active] ? `pal-${flatOrdered[active].id}` : undefined}
              role="combobox"
              aria-expanded="true"
            />
          </div>
          <ul id="palette-list" role="listbox">
            {flatOrdered.length === 0 ? <li className="pal-empty" aria-disabled="true">No matching commands</li> : null}
            {grouped.map((section) => (
              <li key={`grp-${section.group}`} role="presentation" className="pal-group">
                <div className="pal-group-label">{section.group}</div>
                <ul role="group" aria-label={section.group}>
                  {section.items.map(({ cmd, idx }) => (
                    <li
                      key={cmd.id}
                      ref={(el) => {
                        if (el) itemRefs.current.set(idx, el);
                        else itemRefs.current.delete(idx);
                      }}
                      id={`pal-${cmd.id}`}
                      role="option"
                      aria-selected={idx === active}
                      onMouseMove={() => setActive(idx)}
                      onClick={() => runAt(idx)}
                    >
                      <span className="pal-item-label" data-allow-clip title={cmd.label}>
                        {cmd.label}
                      </span>
                      <span className="pal-item-meta">
                        {cmd.hint ? <span className="hint mono">{cmd.hint}</span> : null}
                        {cmd.phase ? <PhaseBadge phase={cmd.phase} /> : null}
                      </span>
                    </li>
                  ))}
                </ul>
              </li>
            ))}
          </ul>
          <div className="pal-foot">
            <span>
              <span className="kbd">Up</span> <span className="kbd">Down</span> navigate
            </span>
            <span>
              <span className="kbd">Enter</span> run
            </span>
            <span>
              <span className="kbd">Esc</span> close
            </span>
          </div>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
