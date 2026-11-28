import { useMemo } from 'react';
import { CopyButton } from './Badges';

interface DiffLine {
  kind: 'file' | 'hunk' | 'add' | 'del' | 'meta' | 'ctx';
  text: string;
  oldNum: number | null;
  newNum: number | null;
}

interface ParsedDiff {
  lines: DiffLine[];
  additions: number;
  deletions: number;
  files: string[];
}

function parseUnifiedDiff(diffText: string): ParsedDiff {
  const rawLines = diffText.replace(/\r\n/g, '\n').split('\n');
  const lines: DiffLine[] = [];
  const files: string[] = [];
  let additions = 0;
  let deletions = 0;
  let oldLine = 0;
  let newLine = 0;

  for (let i = 0; i < rawLines.length; i += 1) {
    const line = rawLines[i];
    if (i === rawLines.length - 1 && line === '') {
      continue;
    }

    if (line.startsWith('diff --git ')) {
      const parts = line.split(' ');
      const bPath = parts[3]?.replace(/^b\//, '');
      if (bPath) files.push(bPath);
      lines.push({ kind: 'file', text: line, oldNum: null, newNum: null });
      continue;
    }

    if (
      line.startsWith('--- ') ||
      line.startsWith('+++ ') ||
      line.startsWith('index ') ||
      line.startsWith('new file mode') ||
      line.startsWith('deleted file mode')
    ) {
      if (line.startsWith('+++ b/')) {
        const path = line.slice(6);
        if (!files.includes(path)) files.push(path);
      }
      lines.push({ kind: 'meta', text: line, oldNum: null, newNum: null });
      continue;
    }

    if (line.startsWith('@@ ')) {
      const match = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(line);
      if (match) {
        oldLine = Number.parseInt(match[1], 10);
        newLine = Number.parseInt(match[2], 10);
      }
      lines.push({ kind: 'hunk', text: line, oldNum: null, newNum: null });
      continue;
    }

    if (line.startsWith('+') && !line.startsWith('+++')) {
      additions += 1;
      lines.push({ kind: 'add', text: line, oldNum: null, newNum: newLine });
      newLine += 1;
      continue;
    }

    if (line.startsWith('-') && !line.startsWith('---')) {
      deletions += 1;
      lines.push({ kind: 'del', text: line, oldNum: oldLine, newNum: null });
      oldLine += 1;
      continue;
    }

    lines.push({
      kind: 'ctx',
      text: line,
      oldNum: oldLine > 0 ? oldLine : null,
      newNum: newLine > 0 ? newLine : null,
    });
    if (oldLine > 0) oldLine += 1;
    if (newLine > 0) newLine += 1;
  }

  return { lines, additions, deletions, files };
}

export function DiffViewer({
  diffText,
  artifactId,
  onCopied,
}: {
  diffText: string;
  artifactId?: string;
  onCopied?: (label: string) => void;
}) {
  const parsed = useMemo(() => parseUnifiedDiff(diffText), [diffText]);

  return (
    <div className="diff-shell">
      <div className="diff-toolbar">
        <div className="diff-stats">
          <span className="mono">{parsed.files.length || 1} file(s)</span>
          <span className="diff-stat-add mono">+{parsed.additions}</span>
          <span className="diff-stat-del mono">-{parsed.deletions}</span>
        </div>
        <div className="row-actions">
          <CopyButton text={diffText} label="Copy diff" onCopied={onCopied} />
          {artifactId && (
            <a
              className="btn btn-ghost btn-xs"
              href={`/api/v1/artifacts/${encodeURIComponent(artifactId)}?download=1`}
            >
              Download
            </a>
          )}
        </div>
      </div>

      <div className="diff-scroll mono">
        {parsed.lines.map((line, idx) => (
          <div key={idx} className={`diff-row diff-row-${line.kind}`}>
            <span className="diff-ln">{line.oldNum ?? ''}</span>
            <span className="diff-ln">{line.newNum ?? ''}</span>
            <span className="diff-code">{line.text || ' '}</span>
          </div>
        ))}
      </div>
    </div>
  );
}
