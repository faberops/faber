import { Copy } from './Badge';

export interface GuidedEmptyProps {
  title: string;
  description: string;
  command: string;
  commandLabel: string;
  primaryAction?: { label: string; onClick: () => void };
  secondaryAction?: { label: string; onClick: () => void };
  docsHref?: string;
  docsLabel?: string;
}

export function GuidedEmpty(p: GuidedEmptyProps) {
  return (
    <div className="empty-guide">
      <strong className="empty-guide-title">{p.title}</strong>
      <p className="empty-guide-desc">{p.description}</p>
      <div className="empty-guide-actions">
        {p.primaryAction ? (
          <button type="button" className="btn-primary btn-sm" onClick={p.primaryAction.onClick}>
            {p.primaryAction.label}
          </button>
        ) : null}
        {p.secondaryAction ? (
          <button type="button" className="btn btn-sm" onClick={p.secondaryAction.onClick}>
            {p.secondaryAction.label}
          </button>
        ) : null}
        {p.docsHref ? (
          <a className="btn btn-sm" href={p.docsHref} target="_blank" rel="noopener noreferrer">
            {p.docsLabel || 'Read docs'}
          </a>
        ) : null}
      </div>
      <div className="cmd-row empty-guide-cmd">
        <code className="mono">{p.command}</code>
        <Copy text={p.command} label={p.commandLabel} />
      </div>
    </div>
  );
}
