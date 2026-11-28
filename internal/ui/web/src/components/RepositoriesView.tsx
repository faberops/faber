import { useState } from 'react';
import type { RepositoryView } from '../types';
import { CopyButton } from './Badges';
import { IconExternal, IconRefresh } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

export function RepositoriesView({
  repositories,
  loading,
  refreshing,
  error,
  onRefresh,
  onCopied,
}: {
  repositories: RepositoryView[];
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  onRefresh: () => void;
  onCopied: (label: string) => void;
}) {
  const [nsFilter, setNsFilter] = useState('');
  const namespaces = Array.from(new Set(repositories.map((r) => r.namespace))).sort();
  const visible = nsFilter ? repositories.filter((r) => r.namespace === nsFilter) : repositories;

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Repositories</h1>
            <span className="meta mono">{visible.length}</span>
            {refreshing && <span className="meta">Syncing</span>}
          </div>
          <p className="page-sub">
            GitOpsRepository guardrails, sandbox validation, and Layer 1 standards.
          </p>
        </div>
        <div className="row">
          {namespaces.length > 1 && (
            <select
              className="compact-select"
              aria-label="Filter by namespace"
              value={nsFilter}
              onChange={(e) => setNsFilter(e.target.value)}
            >
              <option value="">All namespaces</option>
              {namespaces.map((ns) => (
                <option key={ns} value={ns}>
                  {ns}
                </option>
              ))}
            </select>
          )}
          <button type="button" className="btn quiet sm" onClick={onRefresh}>
            <IconRefresh size={13} className="icon-sm" />
            <span>Refresh</span>
          </button>
        </div>
      </header>

      {error && (
        <div className="callout callout-error">
          <span className="body-sm">{error}</span>
        </div>
      )}

      {loading && repositories.length === 0 ? (
        <PoliciesSkeleton />
      ) : visible.length === 0 ? (
        <div className="surface-panel">
          <p className="empty-copy">No GitOpsRepository resources found.</p>
        </div>
      ) : (
        <div className="stack-md">
          {visible.map((r) => {
            const ghRepo = `${r.spec.github.owner}/${r.spec.github.repo}`;
            return (
              <article key={`${r.namespace}/${r.name}`} className="surface-panel stack-md">
                <div className="spread">
                  <div className="stack-xs min-w-0">
                    <div className="row">
                      <h2>{r.name}</h2>
                      <span className={`status ${r.status.ready ? 'status-pass' : 'status-wait'}`}>
                        {r.status.ready ? 'Ready' : 'Not ready'}
                      </span>
                    </div>
                    <div className="meta meta-pairs mono">
                      <span>{r.namespace}</span>
                      <a
                        href={`https://github.com/${ghRepo}`}
                        target="_blank"
                        rel="noreferrer"
                        className="pr-link"
                      >
                        {ghRepo}
                        <IconExternal size={12} className="icon-xs" />
                      </a>
                    </div>
                  </div>
                </div>

                <dl className="meta-rows">
                  <div className="meta-row">
                    <dt>GitHub App</dt>
                    <dd className="meta-pairs mono">
                      <span>branch {r.spec.github.defaultBranch || 'main'}</span>
                      <span>prefix {r.spec.github.branchPrefix || 'agent/'}</span>
                      <span>app {r.spec.github.appId}</span>
                      <span>install {r.spec.github.installationId}</span>
                      <span className="meta">
                        secret {r.spec.github.privateKeySecretRef.name}/
                        {r.spec.github.privateKeySecretRef.key}
                      </span>
                    </dd>
                  </div>

                  <div className="meta-row">
                    <dt>Hard deny paths</dt>
                    <dd className="stack-xs">
                      <div className="mono body-xs">{r.effectiveDenyPaths.join(', ')}</div>
                      <div className="meta mono meta-pairs">
                        <span>maxFiles {r.spec.guardrails?.maxChangedFiles ?? 20}</span>
                        <span>maxLines {r.spec.guardrails?.maxChangedLines ?? 500}</span>
                        <span>
                          secretScan {r.spec.guardrails?.secretScan === false ? 'off' : 'on'}
                        </span>
                      </div>
                    </dd>
                  </div>

                  <div className="meta-row">
                    <dt>Sandbox validation</dt>
                    <dd className="stack-xs">
                      <div className="meta mono meta-pairs">
                        <span>template {r.spec.validation?.sandboxTemplateRef?.name ?? 'none'}</span>
                        <span>timeout {r.spec.validation?.timeout ?? 'default'}</span>
                      </div>
                      {(r.spec.validation?.commands ?? []).length > 0 ? (
                        <div className="stack-xs mono body-xs">
                          {r.spec.validation!.commands!.map((cmd, idx) => (
                            <div key={idx}>{cmd}</div>
                          ))}
                        </div>
                      ) : (
                        <span className="meta">No default commands configured</span>
                      )}
                    </dd>
                  </div>

                  {(r.spec.guardrails?.protectedPodSelectors ?? []).length > 0 && (
                    <div className="meta-row">
                      <dt>Protected workloads</dt>
                      <dd className="stack-sm">
                        {r.spec.guardrails!.protectedPodSelectors!.map((sel) => (
                          <div key={sel.name} className="stack-xs">
                            <div className="row row-snug">
                              <span className="label-xs-strong mono">{sel.name}</span>
                              <span className="meta">
                                {sel.forbidMemoryReduction === false
                                  ? 'Custom guard'
                                  : 'Forbid memory reduction'}
                              </span>
                            </div>
                            {sel.reason && <p className="meta">{sel.reason}</p>}
                            <div className="meta mono meta-pairs">
                              {(sel.workloadNames ?? []).length > 0 && (
                                <span>workloads {sel.workloadNames!.join(', ')}</span>
                              )}
                              {(sel.pathPatterns ?? []).length > 0 && (
                                <span>paths {sel.pathPatterns!.join(', ')}</span>
                              )}
                            </div>
                          </div>
                        ))}
                      </dd>
                    </div>
                  )}

                  <div className="meta-row">
                    <dt>Layer 1 standards</dt>
                    <dd className="stack-xs">
                      {r.spec.context?.inline ? (
                        <>
                          <div className="spread">
                            <span className="meta">Inline cached prompt prefix</span>
                            <CopyButton
                              text={r.spec.context.inline}
                              label="Copy standards"
                              onCopied={onCopied}
                            />
                          </div>
                          <pre className="code-block">{r.spec.context.inline}</pre>
                        </>
                      ) : r.spec.context?.configMapRef ? (
                        <span className="mono body-xs">
                          ConfigMap {r.spec.context.configMapRef.name} · key{' '}
                          {r.spec.context.configMapRef.key}
                        </span>
                      ) : (
                        <span className="meta">No curated standards configured</span>
                      )}
                    </dd>
                  </div>
                </dl>
              </article>
            );
          })}
        </div>
      )}
    </div>
  );
}
