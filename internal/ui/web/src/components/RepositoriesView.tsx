import { useState } from 'react';
import type { RepositoryView, ResolvedForge } from '../types';
import { CopyButton } from './Badges';
import { IconExternal, IconRefresh } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

function forgeDisplayName(provider?: string): string {
  switch ((provider ?? '').toLowerCase()) {
    case 'github':
      return 'GitHub';
    case 'gitlab':
      return 'GitLab';
    case 'forgejo':
      return 'Forgejo';
    case 'gitea':
      return 'Gitea';
    default:
      return provider || 'GitHub';
  }
}

function resolveRepositoryForge(r: RepositoryView): ResolvedForge {
  if (r.forge && (r.forge.provider || r.forge.owner || r.forge.repo)) {
    return r.forge;
  }
  if (r.spec.forge) {
    const f = r.spec.forge;
    const slug = `${f.owner}/${f.repo}`;
    let webUrl = '';
    const base = (f.baseUrl ?? '').replace(/\/+$/, '');
    if (f.provider === 'gitlab') {
      webUrl = `${(base || 'https://gitlab.com').replace(/\/api\/v4$/, '')}/${slug}`;
    } else if (f.provider === 'gitea' || f.provider === 'forgejo') {
      if (base) {
        webUrl = `${base.replace(/\/api\/v1$/, '')}/${slug}`;
      }
    } else if (f.provider === 'github') {
      webUrl =
        !base || base.toLowerCase() === 'https://api.github.com'
          ? `https://github.com/${slug}`
          : `${base.replace(/\/api\/v3$/, '')}/${slug}`;
    }
    return {
      provider: f.provider,
      baseUrl: f.baseUrl,
      webUrl,
      owner: f.owner,
      repo: f.repo,
      defaultBranch: f.defaultBranch || 'main',
      branchPrefix: f.branchPrefix || 'agent/',
      tokenSecretRef: f.tokenSecretRef,
    };
  }
  if (r.spec.github) {
    const gh = r.spec.github;
    const slug = `${gh.owner}/${gh.repo}`;
    const base = (gh.apiBaseUrl ?? '').replace(/\/+$/, '');
    const webUrl =
      !base || base.toLowerCase() === 'https://api.github.com'
        ? `https://github.com/${slug}`
        : `${base.replace(/\/api\/v3$/, '')}/${slug}`;
    return {
      provider: 'github',
      baseUrl: gh.apiBaseUrl,
      webUrl,
      owner: gh.owner,
      repo: gh.repo,
      defaultBranch: gh.defaultBranch || 'main',
      branchPrefix: gh.branchPrefix || 'agent/',
    };
  }
  return {
    provider: 'github',
    owner: '',
    repo: '',
    defaultBranch: 'main',
    branchPrefix: 'agent/',
  };
}

function isSafeExternalURL(raw?: string): boolean {
  if (!raw) return false;
  return raw.startsWith('https://') || raw.startsWith('http://');
}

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
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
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
          <button
            type="button"
            className="btn quiet sm"
            onClick={onRefresh}
            disabled={refreshing}
          >
            <IconRefresh size={13} className="icon-sm" />
            <span>Refresh</span>
          </button>
        </div>
      </header>

      {error && (
        <div className="callout callout-error" role="alert">
          <div className="spread">
            <span className="body-sm">{error}</span>
            <button type="button" className="btn sm" onClick={onRefresh}>
              Retry
            </button>
          </div>
        </div>
      )}

      {loading && repositories.length === 0 ? (
        <PoliciesSkeleton />
      ) : visible.length === 0 ? (
        <div className="surface-panel">
          <div className="empty-state-row">
            <p className="empty-copy">
              {nsFilter
                ? `No GitOpsRepository resources found in namespace ${nsFilter}.`
                : 'No GitOpsRepository resources found.'}
            </p>
            {nsFilter && (
              <button type="button" className="btn quiet sm" onClick={() => setNsFilter('')}>
                Show all namespaces
              </button>
            )}
          </div>
        </div>
      ) : (
        <div className="stack-md">
          {visible.map((r) => {
            const ef = resolveRepositoryForge(r);
            const repoSlug = [ef.owner, ef.repo].filter(Boolean).join('/');
            const providerLabel = forgeDisplayName(ef.provider);
            const isGitHubApp = ef.provider === 'github' && Boolean(r.spec.github);
            const validationProfiles = r.spec.validation?.validationProfiles ?? [];
            const validationCommands = r.spec.validation?.commands ?? [];
            return (
              <article key={`${r.namespace}/${r.name}`} className="surface-panel stack-md">
                <div className="spread">
                  <div className="stack-xs min-w-0">
                    <div className="row">
                      <h2>{r.name}</h2>
                      <span className="subtle-tag">{providerLabel}</span>
                      <span className={`status ${r.status.ready ? 'status-pass' : 'status-wait'}`}>
                        {r.status.ready ? 'Ready' : 'Not ready'}
                      </span>
                    </div>
                    <div className="meta meta-pairs mono">
                      <span>{r.namespace}</span>
                      {repoSlug &&
                        (isSafeExternalURL(ef.webUrl) ? (
                          <a
                            href={ef.webUrl}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="pr-link repo-url-link"
                          >
                            <span className="truncate">{ef.webUrl}</span>
                            <IconExternal size={12} className="icon-xs" />
                          </a>
                        ) : (
                          <span>{repoSlug}</span>
                        ))}
                    </div>
                  </div>
                </div>

                <dl className="meta-rows">
                  <div className="meta-row">
                    <dt>{isGitHubApp ? 'GitHub App' : `${providerLabel} forge`}</dt>
                    <dd className="meta-pairs mono">
                      <span>branch {ef.defaultBranch || 'main'}</span>
                      <span>prefix {ef.branchPrefix || 'agent/'}</span>
                      {isGitHubApp && r.spec.github ? (
                        <>
                          <span>app {r.spec.github.appId}</span>
                          <span>install {r.spec.github.installationId}</span>
                          {ef.baseUrl && <span className="meta">api {ef.baseUrl}</span>}
                          <span className="meta">
                            secret {r.spec.github.privateKeySecretRef.name}/
                            {r.spec.github.privateKeySecretRef.key}
                          </span>
                        </>
                      ) : (
                        <>
                          {ef.baseUrl && <span className="meta">url {ef.baseUrl}</span>}
                          {ef.tokenSecretRef && (
                            <span className="meta">
                              secret {ef.tokenSecretRef.name}/{ef.tokenSecretRef.key}
                            </span>
                          )}
                        </>
                      )}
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
                      {validationProfiles.length > 0 && (
                        <div className="row row-snug">
                          {validationProfiles.map((profile) => (
                            <span key={profile} className="subtle-tag mono">
                              {profile}
                            </span>
                          ))}
                        </div>
                      )}
                      {validationCommands.length > 0 ? (
                        <div className="stack-xs mono body-xs">
                          {validationCommands.map((cmd, idx) => (
                            <div key={idx} className="wrap-anywhere">
                              {cmd}
                            </div>
                          ))}
                        </div>
                      ) : validationProfiles.length === 0 ? (
                        <span className="meta">No default commands or profiles configured</span>
                      ) : null}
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
