import { useEffect, useMemo, useRef, useState } from 'react';
import type { PolicyView } from '../types';
import { CopyButton } from './Badges';
import { IconClose, IconExternal } from './Icons';

export function ApiMcpModal({
  open,
  policies,
  onClose,
  onCopied,
}: {
  open: boolean;
  policies: PolicyView[];
  onClose: () => void;
  onCopied: (label: string) => void;
}) {
  const [selectedPolicyName, setSelectedPolicyName] = useState('');
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    if (!open) return undefined;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';

    const focusTimer = window.setTimeout(() => {
      closeBtnRef.current?.focus();
    }, 10);

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', onKeyDown);

    return () => {
      window.clearTimeout(focusTimer);
      window.removeEventListener('keydown', onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, onClose]);

  const origin =
    typeof window !== 'undefined' &&
    window.location?.origin &&
    !window.location.origin.startsWith('http://127.0.0.1') &&
    !window.location.origin.startsWith('http://localhost')
      ? window.location.origin
      : 'https://faber.janpuc.com';

  const openAPIURL = `${origin}/openapi.json`;
  const mcpURL = `${origin}/mcp`;

  const activePolicy = useMemo(() => {
    if (selectedPolicyName) {
      const found = policies.find((p) => p.name === selectedPolicyName);
      if (found) return found;
    }
    return policies[0] ?? null;
  }, [selectedPolicyName, policies]);

  const curlExample = useMemo(() => {
    const targetName = activePolicy?.name ?? 'ops-hygiene';
    const bodyObj: Record<string, unknown> = {
      dryRun: true,
      input: {},
    };
    if (activePolicy?.namespace) {
      bodyObj.namespace = activePolicy.namespace;
    }
    return `curl -sS -X POST "${origin}/v1/invoke/${targetName}" \\\n  -H "Content-Type: application/json" \\\n  -d '${JSON.stringify(bodyObj)}'`;
  }, [activePolicy, origin]);

  const mcpSnippet = useMemo(
    () =>
      JSON.stringify(
        {
          mcpServers: {
            faber: {
              type: 'streamable-http',
              url: mcpURL,
            },
          },
        },
        null,
        2,
      ),
    [mcpURL],
  );

  if (!open) return null;

  return (
    <div className="modal-backdrop" role="presentation" onClick={onClose}>
      <div
        className="modal-dialog modal-dialog-wide"
        role="dialog"
        aria-modal="true"
        aria-labelledby="api-mcp-modal-title"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div className="stack-xs">
            <h2 id="api-mcp-modal-title">API &amp; MCP</h2>
            <p className="meta">
              OpenAPI schema, synchronous policy invoke, and Streamable HTTP MCP server.
            </p>
          </div>
          <button
            ref={closeBtnRef}
            type="button"
            className="modal-close"
            onClick={onClose}
            aria-label="Close modal"
          >
            <IconClose size={16} className="icon" />
          </button>
        </div>

        <div className="modal-body stack-md">
          <dl className="meta-rows">
            <div className="meta-row">
              <dt>OpenAPI spec</dt>
              <dd className="spread">
                <a
                  href="/openapi.json"
                  target="_blank"
                  rel="noreferrer"
                  className="pr-link mono body-xs"
                >
                  /openapi.json
                  <IconExternal size={12} className="icon-xs" />
                </a>
                <CopyButton text={openAPIURL} label="Copy URL" onCopied={onCopied} />
              </dd>
            </div>
            <div className="meta-row">
              <dt>MCP endpoint</dt>
              <dd className="spread">
                <span className="mono body-xs truncate">{mcpURL}</span>
                <CopyButton text={mcpURL} label="Copy URL" onCopied={onCopied} />
              </dd>
            </div>
          </dl>

          <div className="stack-xs">
            <div className="spread">
              <h3>Sync invoke</h3>
              <div className="row row-tight">
                {policies.length > 1 && (
                  <select
                    className="compact-select"
                    aria-label="Example policy"
                    value={activePolicy?.name ?? ''}
                    onChange={(e) => setSelectedPolicyName(e.target.value)}
                  >
                    {policies.map((p) => (
                      <option key={`${p.namespace}/${p.name}`} value={p.name}>
                        {p.name}
                      </option>
                    ))}
                  </select>
                )}
                <CopyButton text={curlExample} label="Copy curl" onCopied={onCopied} />
              </div>
            </div>
            <pre className="code-block">{curlExample}</pre>
          </div>

          <div className="stack-xs">
            <div className="spread">
              <h3>Streamable HTTP MCP config</h3>
              <CopyButton text={mcpSnippet} label="Copy JSON" onCopied={onCopied} />
            </div>
            <pre className="code-block">{mcpSnippet}</pre>
          </div>
        </div>
      </div>
    </div>
  );
}
