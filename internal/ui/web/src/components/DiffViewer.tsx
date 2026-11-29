import { useMemo } from 'react';
import { CopyButton } from './Badges';
import { IconChevronDown, IconDownload } from './Icons';

interface DiffLine {
  kind: 'ctx' | 'add' | 'del' | 'hunk';
  number: string;
  text: string;
}

interface DiffFile {
  path: string;
  added: number;
  removed: number;
  lines: DiffLine[];
}

interface ParsedUnifiedDiff {
  files: DiffFile[];
  totalAdded: number;
  totalRemoved: number;
}

function parseUnifiedDiff(diffText: string): ParsedUnifiedDiff {
  const rawLines = diffText.replace(/\r\n/g, '\n').split('\n');
  const files: DiffFile[] = [];
  let current: DiffFile | null = null;
  let oldLine = 0;
  let newLine = 0;

  const createFile = (filePath: string): DiffFile => {
    const f: DiffFile = { path: filePath, added: 0, removed: 0, lines: [] };
    files.push(f);
    return f;
  };

  for (let i = 0; i < rawLines.length; i += 1) {
    const line = rawLines[i];
    if (i === rawLines.length - 1 && line === '') continue;

    if (line.startsWith('diff --git ')) {
      const parts = line.split(' ');
      const bPath = parts[3]?.replace(/^b\//, '') || parts[2]?.replace(/^a\//, '') || 'patch';
      current = createFile(bPath);
      continue;
    }

    if (line.startsWith('+++ ')) {
      const candidate = line.slice(4).replace(/^b\//, '').trim();
      if (!current) {
        current = createFile(candidate && candidate !== '/dev/null' ? candidate : 'patch');
      } else if (candidate && candidate !== '/dev/null' && current.path === 'patch') {
        current.path = candidate;
      }
      continue;
    }

    if (
      line.startsWith('--- ') ||
      line.startsWith('index ') ||
      line.startsWith('new file mode') ||
      line.startsWith('deleted file mode') ||
      line.startsWith('similarity index') ||
      line.startsWith('rename from') ||
      line.startsWith('rename to') ||
      line.startsWith('old mode') ||
      line.startsWith('new mode')
    ) {
      continue;
    }

    if (!current) {
      current = createFile('patch');
    }

    if (line.startsWith('@@ ')) {
      const match = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$/.exec(line);
      if (match) {
        oldLine = Number.parseInt(match[1], 10);
        newLine = Number.parseInt(match[2], 10);
      }
      current!.lines.push({
        kind: 'hunk',
        number: '',
        text: line,
      });
      continue;
    }

    if (line.startsWith('+')) {
      current!.added += 1;
      current!.lines.push({
        kind: 'add',
        number: newLine > 0 ? String(newLine) : '',
        text: line.slice(1),
      });
      newLine += 1;
      continue;
    }

    if (line.startsWith('-')) {
      current!.removed += 1;
      current!.lines.push({
        kind: 'del',
        number: oldLine > 0 ? String(oldLine) : '',
        text: line.slice(1),
      });
      oldLine += 1;
      continue;
    }

    if (line.startsWith('\\ No newline at end of file')) {
      continue;
    }

    const body = line.startsWith(' ') ? line.slice(1) : line;
    current!.lines.push({
      kind: 'ctx',
      number: newLine > 0 ? String(newLine) : oldLine > 0 ? String(oldLine) : '',
      text: body,
    });
    if (oldLine > 0) oldLine += 1;
    if (newLine > 0) newLine += 1;
  }

  let totalAdded = 0;
  let totalRemoved = 0;
  for (const f of files) {
    totalAdded += f.added;
    totalRemoved += f.removed;
  }

  return { files, totalAdded, totalRemoved };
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

  if (parsed.files.length === 0) {
    return <p className="meta">No files changed in this diff.</p>;
  }

  return (
    <div className="stack-sm">
      <div className="spread">
        <div className="meta-pairs meta mono">
          <span>
            {parsed.files.length} {parsed.files.length === 1 ? 'file' : 'files'}
          </span>
          <span
            className="diff-stats"
            aria-label={`${parsed.totalAdded} additions, ${parsed.totalRemoved} deletions`}
          >
            {parsed.totalAdded > 0 && <span className="plus">+{parsed.totalAdded}</span>}
            {parsed.totalRemoved > 0 && <span className="minus">{'\u2212'}{parsed.totalRemoved}</span>}
          </span>
        </div>
        <div className="row row-tight">
          <CopyButton text={diffText} label="Copy diff" onCopied={onCopied} />
          {artifactId && (
            <a
              className="btn quiet sm"
              href={`/api/v1/artifacts/${encodeURIComponent(artifactId)}?download=1`}
            >
              <IconDownload size={13} className="icon-sm" />
              <span>Download</span>
            </a>
          )}
        </div>
      </div>

      <div className="stack-sm">
        {parsed.files.map((file, idx) => (
          <details key={`${file.path}-${idx}`} className="diff-card" open={idx < 2}>
            <summary>
              <span className="diff-file">
                <span className="tool-chevron">
                  <IconChevronDown size={14} className="icon-sm" />
                </span>
                <span className="truncate">{file.path}</span>
              </span>
              <span
                className="diff-stats"
                aria-label={`${file.added} additions, ${file.removed} deletions`}
              >
                {file.added > 0 && <span className="plus">+{file.added}</span>}
                {file.removed > 0 && <span className="minus">{'\u2212'}{file.removed}</span>}
              </span>
            </summary>
            <pre
              className="diff"
              role="region"
              tabIndex={0}
              aria-label={`Diff for ${file.path}`}
            >{file.lines.map((line, lineIdx) => (
              <span
                key={lineIdx}
                className={
                  line.kind === 'add'
                    ? 'dl add'
                    : line.kind === 'del'
                      ? 'dl del'
                      : line.kind === 'hunk'
                        ? 'dl hunk'
                        : 'dl'
                }
              ><span className="ln" aria-hidden="true" data-gutter={line.number} /><span
                className="sig"
                aria-hidden="true"
                data-gutter={line.kind === 'add' ? '+' : line.kind === 'del' ? '\u2212' : ''}
              /><span>{line.text || ' '}</span></span>
            ))}</pre>
          </details>
        ))}
      </div>
    </div>
  );
}
