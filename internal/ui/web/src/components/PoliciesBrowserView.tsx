import { useMemo, useState } from 'react';
import { formatRelativeTime, prettyJSON } from '../api';
import type { PolicyView, RepositoryView } from '../types';
import { CopyButton } from './Badges';
import { PoliciesSkeleton } from './Skeletons';

export function PoliciesBrowserView({
  policies,
  repositories,
  loading,
  refreshing,
  error,
  onFilterRunsByPolicy,
  onTriggerPolicy,
  onRefresh,
  onCopied,
}: {
  policies: PolicyView[];
  repositories: RepositoryView[];
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  onFilterRunsByPolicy: (policyName: string) => void;
  onTriggerPolicy: (policyName: string, namespace: string, dryRun: boolean) => void;
  onRefresh: () => void;
  onCopied: (label: string) => void;
}) {
  const [section, setSection] = useState<'policies' | 'repositories'>('policies');
  const [nsFilter, setNsFilter] = useState('');
  const [showAPIExamples, setShowAPIExamples] = useState(false);
  const [examplePolicyName, setExamplePolicyName] = useState('');

  const namespaces = Array.from(
    new Set([...policies.map((p) => p.namespace), ...repositories.map((r) => r.namespace)]),
  ).sort();

  const visiblePolicies = nsFilter
    ? policies.filter((p) => p.namespace === nsFilter)
    : policies;
  const visibleRepos = nsFilter
    ? repositories.filter((r) => r.namespace === nsFilter)
    : repositories;

  const origin =
    typeof window !== 'undefined' && window.location?.origin
      ? window.location.origin
      : 'https://faber.janpuc.com';
  const openAPIURL = `${origin}/openapi.json`;
  const mcpURL = `${origin}/mcp`;

  const activeExamplePolicy = useMemo(() => {
    if (examplePolicyName) {
      const found = visiblePolicies.find((p) => p.name === examplePolicyName);
      if (found) return found;
    }
    return visiblePolicies[0] ?? policies[0] ?? null;
  }, [examplePolicyName, visiblePolicies, policies]);

  const curlExample = useMemo(() => {
    const targetName = activeExamplePolicy?.name ?? 'ops-hygiene';
    const ns = activeExamplePolicy?.namespace;
    const bodyObj: Record<string, unknown> = {
      dryRun: true,
      input: {},
    };
    if (ns) bodyObj.namespace = ns;
    return `curl -sS -X POST "${origin}/v1/invoke/${targetName}" \\\n  -H "Content-Type: application/json" \\\n  -d '${JSON.stringify(bodyObj)}'`;
  }, [activeExamplePolicy, origin]);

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

  return (
    <div className="stack-md">
      <section className="panel api-access-bar">
        <div className="api-access-row">
          <div className="api-access-info">
            <span className="badge badge-cyan mono">API &amp; MCP</span>
            <a
              href="/openapi.json"
              target="_blank"
              rel="noreferrer"
              className="mono small api-link"
            >
              /openapi.json
            </a>
            <span className="muted xs mono api-url-chip">{mcpURL}</span>
          </div>
          <div className="row-actions">
            <CopyButton text={mcpURL} label="Copy /mcp URL" onCopied={onCopied} />
            <CopyButton text={openAPIURL} label="Copy OpenAPI URL" onCopied={onCopied} />
            <button
              type="button"
              className={`btn btn-xs ${showAPIExamples ? 'btn-primary' : 'btn-ghost'}`}
              onClick={() => setShowAPIExamples((v) => !v)}
              aria-expanded={showAPIExamples}
            >
              {showAPIExamples ? 'Hide examples' : 'API & MCP examples'}
            </button>
          </div>
        </div>

        {showAPIExamples && (
          <div className="api-examples-grid mt-sm">
            <div className="spec-box stack-xs">
              <div className="row-between wrap">
                <h4>Sync invoke curl</h4>
                <div className="row-actions">
                  {visiblePolicies.length > 1 && (
                    <select
                      className="compact-select xs"
                      aria-label="Example policy"
                      value={activeExamplePolicy?.name ?? ''}
                      onChange={(e) => setExamplePolicyName(e.target.value)}
                    >
                      {visiblePolicies.map((p) => (
                        <option key={`${p.namespace}/${p.name}`} value={p.name}>
                          {p.name}
                        </option>
                      ))}
                    </select>
                  )}
                  <CopyButton text={curlExample} label="Copy curl" onCopied={onCopied} />
                </div>
              </div>
              <pre className="code-block mono">{curlExample}</pre>
            </div>

            <div className="spec-box stack-xs">
              <div className="row-between wrap">
                <h4>Streamable HTTP MCP client config</h4>
                <CopyButton text={mcpSnippet} label="Copy MCP config" onCopied={onCopied} />
              </div>
              <pre className="code-block mono">{mcpSnippet}</pre>
            </div>
          </div>
        )}
      </section>

      <div className="row-between wrap">
        <div className="tabs-bar" role="tablist" aria-label="Cluster resources">
          <button
            type="button"
            role="tab"
            aria-selected={section === 'policies'}
            className={`tab-btn ${section === 'policies' ? 'active' : ''}`}
            onClick={() => setSection('policies')}
          >
            MaintenancePolicies ({visiblePolicies.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={section === 'repositories'}
            className={`tab-btn ${section === 'repositories' ? 'active' : ''}`}
            onClick={() => setSection('repositories')}
          >
            GitOpsRepositories ({visibleRepos.length})
          </button>
        </div>

        <div className="row-actions">
          {refreshing && <span className="sync-pill mono xs">Syncing</span>}
          {namespaces.length > 0 && (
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
          <button type="button" className="btn btn-ghost btn-xs" onClick={onRefresh}>
            Refresh
          </button>
        </div>
      </div>

      {error && (
        <div className="error-banner compact">
          <strong>Cluster CR browser notice:</strong> {error}
        </div>
      )}

      {loading && policies.length === 0 && repositories.length === 0 ? (
        <PoliciesSkeleton />
      ) : section === 'policies' ? (
        visiblePolicies.length === 0 ? (
          <div className="panel empty-state">No MaintenancePolicy resources found.</div>
        ) : (
          <div className="stack-md">
            {visiblePolicies.map((p) => (
              <article key={`${p.namespace}/${p.name}`} className="panel stack-md">
                <div className="detail-head">
                  <div className="min-w-0">
                    <div className="detail-title-row">
                      <h3 className="mono">
                        {p.namespace}/{p.name}
                      </h3>
                      <span className={`pill ${p.status.ready ? 'pill-emerald' : 'pill-amber'}`}>
                        {p.status.ready ? 'Ready' : 'NotReady'}
                      </span>
                      {p.spec.suspended && <span className="pill pill-rose">Suspended</span>}
                      {p.spec.tools?.sandbox?.enabled ? (
                        <span className="badge badge-cyan">Tier 1 sandbox</span>
                      ) : (
                        <span className="badge badge-slate">Tier 0 read-only</span>
                      )}
                      {p.spec.model.verifier && (
                        <span className="badge badge-violet mono">
                          verifier: {p.spec.model.verifier}
                        </span>
                      )}
                    </div>
                    <div className="muted small mono wrap-text">
                      repository: {p.spec.repositoryRef.name} | primary model: {p.spec.model.primary}
                      {p.spec.model.fallback ? ` | fallback: ${p.spec.model.fallback}` : ''}
                      {p.spec.model.verifier ? ` | verifier: ${p.spec.model.verifier}` : ''}
                      {p.status.lastRunTime
                        ? ` | last run ${formatRelativeTime(p.status.lastRunTime)}`
                        : ''}
                    </div>
                  </div>
                  <div className="row-actions">
                    <button
                      type="button"
                      className="btn btn-primary btn-xs"
                      onClick={() => onTriggerPolicy(p.name, p.namespace, false)}
                    >
                      Run Policy
                    </button>
                    <button
                      type="button"
                      className="btn btn-ghost btn-xs"
                      onClick={() => onTriggerPolicy(p.name, p.namespace, true)}
                    >
                      Dry Run
                    </button>
                    <button
                      type="button"
                      className="btn btn-ghost btn-xs"
                      onClick={() => onFilterRunsByPolicy(p.name)}
                    >
                      View runs
                    </button>
                  </div>
                </div>

                <div className="spec-grid">
                  <div className="spec-box">
                    <h4>Budgets and limits</h4>
                    <dl className="kv-list mono">
                      <dt>maxCostUsd</dt>
                      <dd>{p.spec.limits?.maxCostUsd ? `$${p.spec.limits.maxCostUsd}` : 'default'}</dd>
                      <dt>maxSteps</dt>
                      <dd>{p.spec.limits?.maxSteps ?? 20}</dd>
                      <dt>timeout</dt>
                      <dd>{p.spec.limits?.timeout ?? 'default'}</dd>
                      <dt>toolOutputBytes</dt>
                      <dd>{p.spec.limits?.toolOutputBytes ?? 16384}</dd>
                      <dt>maxConcurrent</dt>
                      <dd>{p.spec.policy?.maxConcurrent ?? 1}</dd>
                      <dt>cooldown / settle</dt>
                      <dd>
                        {p.spec.policy?.cooldown ?? 'none'} / {p.spec.policy?.settleWindow ?? 'none'}
                      </dd>
                    </dl>
                  </div>

                  <div className="spec-box">
                    <h4>Triggers</h4>
                    {!p.spec.triggers || p.spec.triggers.length === 0 ? (
                      <div className="muted small">Manual, GUI, sync API or MCP runs only.</div>
                    ) : (
                      <ul className="clean-list mono small">
                        {p.spec.triggers.map((t, i) => (
                          <li key={t.name || i}>
                            {t.cron && (
                              <span>
                                <strong>cron</strong> {t.cron.schedule}{' '}
                                {t.cron.timeZone ? `(${t.cron.timeZone})` : ''} [
                                {t.cron.concurrencyPolicy ?? 'Forbid'}]
                              </span>
                            )}
                            {t.webhook && (
                              <span>
                                <strong>{t.webhook.cloudEvent ? 'cloudevent' : 'webhook'}</strong>{' '}
                                /webhooks{t.webhook.path}
                                {t.webhook.match ? ` when ${t.webhook.match}` : ''}
                              </span>
                            )}
                            {t.kubernetes && (
                              <span>
                                <strong>k8s</strong> {t.kubernetes.apiVersion} {t.kubernetes.kind}
                              </span>
                            )}
                          </li>
                        ))}
                      </ul>
                    )}
                    {p.spec.policy?.dedupeKey && (
                      <div className="muted xs mono mt-xs">
                        dedupeKey CEL: {p.spec.policy.dedupeKey}
                      </div>
                    )}
                  </div>

                  <div className="spec-box">
                    <h4>Diff policy and guardrails</h4>
                    <div className="stack-xs">
                      <div>
                        <span className="metric-key">Allow paths</span>
                        <div className="chip-row">
                          {(p.spec.diffPolicy?.allowPaths ?? []).length > 0 ? (
                            p.spec.diffPolicy!.allowPaths!.map((g) => (
                              <span key={g} className="badge badge-emerald mono">
                                {g}
                              </span>
                            ))
                          ) : (
                            <span className="muted small">none configured</span>
                          )}
                        </div>
                      </div>
                      {(p.spec.diffPolicy?.denyPaths ?? []).length > 0 && (
                        <div>
                          <span className="metric-key">Extra deny paths</span>
                          <div className="chip-row">
                            {p.spec.diffPolicy!.denyPaths!.map((g) => (
                              <span key={g} className="badge badge-rose mono">
                                {g}
                              </span>
                            ))}
                          </div>
                        </div>
                      )}
                      <div className="muted xs mono">
                        maxFiles: {p.spec.diffPolicy?.maxChangedFiles ?? 'repo default'} | maxLines:{' '}
                        {p.spec.diffPolicy?.maxChangedLines ?? 'repo default'} | requireValidation:{' '}
                        {String(p.spec.diffPolicy?.requireValidation ?? true)}
                      </div>
                    </div>
                  </div>

                  <div className="spec-box">
                    <h4>Tools and routes</h4>
                    <div className="stack-xs small">
                      {(p.spec.tools?.mcp ?? []).map((m) => (
                        <div key={m.name} className="mono">
                          <strong>mcp:{m.name}</strong> ({m.allowTools?.join(', ') || 'all'})
                        </div>
                      ))}
                      {(p.spec.tools?.kubernetes ?? []).map((k, i) => (
                        <div key={i} className="mono">
                          <strong>k8s RO</strong> {k.resources.join(', ')}
                        </div>
                      ))}
                      {p.spec.tools?.sandbox?.enabled && (
                        <div className="mono">
                          <strong>sandbox</strong>{' '}
                          {p.spec.tools.sandbox.templateRef?.name ?? 'repo default'}
                        </div>
                      )}
                      {(p.spec.routes ?? []).map((r) => (
                        <div key={r.name} className="route-row">
                          <div className="mono muted xs">
                            route {r.name}: {r.when} -&gt; {r.action}
                          </div>
                          {(r.draft || (r.labels && r.labels.length > 0)) && (
                            <div className="chip-row mt-xs">
                              {r.draft && <span className="badge badge-amber mono">draft</span>}
                              {(r.labels ?? []).map((lbl) => (
                                <span key={lbl} className="badge badge-indigo mono">
                                  {lbl}
                                </span>
                              ))}
                            </div>
                          )}
                        </div>
                      ))}
                    </div>
                  </div>
                </div>

                <details className="expander">
                  <summary>System prompt and schemas</summary>
                  <div className="stack-sm mt-sm">
                    <div className="stack-xs">
                      <div className="row-between">
                        <span className="metric-key">System prompt</span>
                        <CopyButton
                          text={p.spec.systemPrompt}
                          label="Copy prompt"
                          onCopied={onCopied}
                        />
                      </div>
                      <pre className="code-block mono">{p.spec.systemPrompt}</pre>
                    </div>
                    {p.spec.outputSchema !== undefined && (
                      <div className="stack-xs">
                        <div className="row-between">
                          <span className="metric-key">Output JSON Schema</span>
                          <CopyButton
                            text={prettyJSON(p.spec.outputSchema)}
                            label="Copy schema"
                            onCopied={onCopied}
                          />
                        </div>
                        <pre className="code-block mono">{prettyJSON(p.spec.outputSchema)}</pre>
                      </div>
                    )}
                    {p.spec.inputSchema !== undefined && (
                      <div className="stack-xs">
                        <div className="row-between">
                          <span className="metric-key">Input JSON Schema</span>
                          <CopyButton
                            text={prettyJSON(p.spec.inputSchema)}
                            label="Copy schema"
                            onCopied={onCopied}
                          />
                        </div>
                        <pre className="code-block mono">{prettyJSON(p.spec.inputSchema)}</pre>
                      </div>
                    )}
                  </div>
                </details>
              </article>
            ))}
          </div>
        )
      ) : visibleRepos.length === 0 ? (
        <div className="panel empty-state">No GitOpsRepository resources found.</div>
      ) : (
        <div className="stack-md">
          {visibleRepos.map((r) => (
            <article key={`${r.namespace}/${r.name}`} className="panel stack-md">
              <div className="detail-head">
                <div>
                  <div className="detail-title-row">
                    <h3 className="mono">
                      {r.namespace}/{r.name}
                    </h3>
                    <span className={`pill ${r.status.ready ? 'pill-emerald' : 'pill-amber'}`}>
                      {r.status.ready ? 'Ready' : 'NotReady'}
                    </span>
                    <span className="badge badge-cyan mono">
                      {r.spec.github.owner}/{r.spec.github.repo}
                    </span>
                  </div>
                  <div className="muted small mono wrap-text">
                    base: {r.spec.github.defaultBranch || 'main'} | branchPrefix:{' '}
                    {r.spec.github.branchPrefix || 'agent/'} | appId: {r.spec.github.appId} |
                    installationId: {r.spec.github.installationId} | secretRef:{' '}
                    {r.spec.github.privateKeySecretRef.name}/{r.spec.github.privateKeySecretRef.key}
                  </div>
                </div>
              </div>

              <div className="spec-grid">
                <div className="spec-box">
                  <h4>Hard deny paths (enforced in Go)</h4>
                  <div className="chip-row">
                    {r.effectiveDenyPaths.map((p) => (
                      <span key={p} className="badge badge-rose mono">
                        {p}
                      </span>
                    ))}
                  </div>
                  <div className="muted xs mono mt-xs">
                    maxChangedFiles: {r.spec.guardrails?.maxChangedFiles ?? 20} | maxChangedLines:{' '}
                    {r.spec.guardrails?.maxChangedLines ?? 500} | secretScan:{' '}
                    {String(r.spec.guardrails?.secretScan ?? true)}
                  </div>
                </div>

                <div className="spec-box">
                  <h4>Default sandbox validation</h4>
                  <div className="muted xs mono">
                    template: {r.spec.validation?.sandboxTemplateRef?.name ?? 'none'} | timeout:{' '}
                    {r.spec.validation?.timeout ?? 'default'}
                  </div>
                  {(r.spec.validation?.commands ?? []).length > 0 ? (
                    <ul className="clean-list mono small mt-xs">
                      {r.spec.validation!.commands!.map((cmd, idx) => (
                        <li key={idx}>{cmd}</li>
                      ))}
                    </ul>
                  ) : (
                    <div className="muted small mt-xs">No default commands configured.</div>
                  )}
                </div>
              </div>

              {(r.spec.guardrails?.protectedPodSelectors ?? []).length > 0 && (
                <div className="stack-xs">
                  <h4>Protected pod selectors</h4>
                  <div className="spec-grid">
                    {r.spec.guardrails!.protectedPodSelectors!.map((sel) => (
                      <div key={sel.name} className="spec-box">
                        <div className="row-between">
                          <strong className="mono">{sel.name}</strong>
                          <span className="badge badge-amber">
                            {sel.forbidMemoryReduction === false
                              ? 'custom guard'
                              : 'forbid memory shrink'}
                          </span>
                        </div>
                        {sel.reason && <p className="muted small">{sel.reason}</p>}
                        {(sel.workloadNames ?? []).length > 0 && (
                          <div className="chip-row mt-xs">
                            {sel.workloadNames!.map((w) => (
                              <span key={w} className="badge badge-slate mono">
                                {w}
                              </span>
                            ))}
                          </div>
                        )}
                        {(sel.pathPatterns ?? []).length > 0 && (
                          <div className="muted xs mono mt-xs">
                            paths: {sel.pathPatterns!.join(', ')}
                          </div>
                        )}
                      </div>
                    ))}
                  </div>
                </div>
              )}

              <div className="stack-xs">
                <div className="row-between">
                  <h4>Curated repository standards (Layer 1 cached prefix)</h4>
                  {r.spec.context?.inline && (
                    <CopyButton
                      text={r.spec.context.inline}
                      label="Copy standards"
                      onCopied={onCopied}
                    />
                  )}
                </div>
                {r.spec.context?.inline ? (
                  <pre className="code-block mono">{r.spec.context.inline}</pre>
                ) : r.spec.context?.configMapRef ? (
                  <div className="muted small mono">
                    ConfigMap {r.spec.context.configMapRef.name} key {r.spec.context.configMapRef.key}
                  </div>
                ) : (
                  <div className="muted small">No curated standards configured.</div>
                )}
              </div>
            </article>
          ))}
        </div>
      )}
    </div>
  );
}
