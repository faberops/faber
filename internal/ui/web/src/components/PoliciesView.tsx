import { useState } from 'react';
import { formatRelativeTime, formatTimestamp, isPlainLeftClick, prettyJSON } from '../api';
import type { PolicyView } from '../types';
import { CopyButton } from './Badges';
import { IconRefresh } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

export function PoliciesView({
  policies,
  loading,
  refreshing,
  error,
  onFilterRunsByPolicy,
  onTriggerPolicy,
  onOpenCatalog,
  onRefresh,
  onCopied,
}: {
  policies: PolicyView[];
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  onFilterRunsByPolicy: (policyName: string) => void;
  onTriggerPolicy: (policyName: string, namespace: string, dryRun: boolean) => void;
  onOpenCatalog: () => void;
  onRefresh: () => void;
  onCopied: (label: string) => void;
}) {
  const [nsFilter, setNsFilter] = useState('');
  const namespaces = Array.from(new Set(policies.map((p) => p.namespace))).sort();
  const visible = nsFilter ? policies.filter((p) => p.namespace === nsFilter) : policies;

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>Policies</h1>
            <span className="meta mono">{visible.length}</span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">MaintenancePolicy definitions, triggers, budgets, and routes.</p>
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
          <button type="button" className="btn sm" onClick={onOpenCatalog}>
            Policy catalog
          </button>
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

      {loading && policies.length === 0 ? (
        <PoliciesSkeleton />
      ) : visible.length === 0 ? (
        <div className="surface-panel">
          <div className="empty-state-row">
            <p className="empty-copy">
              {nsFilter
                ? `No MaintenancePolicy resources found in namespace ${nsFilter}.`
                : 'No MaintenancePolicy resources found.'}
            </p>
            {nsFilter ? (
              <button type="button" className="btn quiet sm" onClick={() => setNsFilter('')}>
                Show all namespaces
              </button>
            ) : (
              <button type="button" className="btn primary sm" onClick={onOpenCatalog}>
                Browse policy catalog
              </button>
            )}
          </div>
        </div>
      ) : (
        <div className="stack-md">
          {visible.map((p) => {
            const effectivePrimary =
              p.effectiveModel?.primary ?? p.status.effectiveModel ?? p.spec.model?.primary ?? 'unset';
            const effectiveFallback = p.effectiveModel?.fallback ?? p.spec.model?.fallback;
            const effectiveVerifier =
              p.effectiveModel?.verifier ?? p.status.effectiveVerifier ?? (p.spec.model?.disableVerifier ? undefined : p.spec.model?.verifier);
            const modelProfileName =
              p.effectiveModel?.profileName ?? p.status.modelProfile ?? p.spec.model?.profileRef?.name;
            const limits = p.effectiveLimits ?? p.spec.limits;
            const mcpTools = p.effectiveTools?.mcp ?? p.spec.tools?.mcp ?? [];
            const k8sTools = p.effectiveTools?.kubernetes ?? p.spec.tools?.kubernetes ?? [];
            const toolProfileNames =
              p.effectiveTools?.profileNames ?? (p.spec.tools?.profileRefs ?? []).map((r) => r.name);
            const routes = p.effectiveRoutes ?? p.spec.routes ?? [];
            const triggers = p.effectiveTriggers ?? p.spec.triggers ?? [];
            const activePreset = p.status.activePreset ?? p.spec.preset;
            const repoName = p.spec.repositoryRef?.name?.trim() || '';
            const isTier1 =
              Boolean(p.spec.tools?.sandbox?.enabled) ||
              routes.some((r) => r.action === 'OpenPR');
            return (
              <article key={`${p.namespace}/${p.name}`} className="surface-panel stack-md">
                <div className="spread">
                  <div className="stack-xs min-w-0">
                    <div className="row">
                      <h2>{p.name}</h2>
                      <span className={`status ${p.status.ready ? 'status-pass' : 'status-wait'}`}>
                        {p.status.ready ? 'Ready' : 'Not ready'}
                      </span>
                      {activePreset && (
                        <span className="subtle-tag mono">preset {activePreset}</span>
                      )}
                      {p.spec.suspended && <span className="subtle-tag">Suspended</span>}
                    </div>
                    <div className="meta meta-pairs">
                      <span className="mono">{p.namespace}</span>
                      <span>{isTier1 ? 'Tier 1 sandbox' : 'Tier 0 read-only'}</span>
                      {p.status.lastRunTime && (
                        <span>
                          Last run{' '}
                          <time
                            dateTime={p.status.lastRunTime}
                            title={formatTimestamp(p.status.lastRunTime)}
                          >
                            {formatRelativeTime(p.status.lastRunTime)}
                          </time>
                        </span>
                      )}
                    </div>
                  </div>

                  <div className="row row-snug">
                    <button
                      type="button"
                      className="btn primary sm"
                      onClick={() => onTriggerPolicy(p.name, p.namespace, false)}
                    >
                      Run
                    </button>
                    <button
                      type="button"
                      className="btn sm"
                      onClick={() => onTriggerPolicy(p.name, p.namespace, true)}
                    >
                      Dry run
                    </button>
                    <a
                      href={`/runs?policy=${encodeURIComponent(p.name)}`}
                      className="btn quiet sm"
                      onClick={(e) => {
                        if (isPlainLeftClick(e)) {
                          e.preventDefault();
                          onFilterRunsByPolicy(p.name);
                        }
                      }}
                    >
                      View runs
                    </a>
                  </div>
                </div>

                <dl className="meta-rows">
                  <div className="meta-row">
                    <dt>Repository</dt>
                    <dd className="mono">
                      {repoName || <span className="meta">None (cluster-only Tier 0)</span>}
                    </dd>
                  </div>

                  <div className="meta-row">
                    <dt>Models</dt>
                    <dd className="meta-pairs mono">
                      <span>{effectivePrimary}</span>
                      {modelProfileName && (
                        <span className="subtle-tag">profile {modelProfileName}</span>
                      )}
                      {effectiveFallback && (
                        <span className="meta">fallback {effectiveFallback}</span>
                      )}
                      {effectiveVerifier && (
                        <span className="meta">verifier {effectiveVerifier}</span>
                      )}
                    </dd>
                  </div>

                  <div className="meta-row">
                    <dt>Triggers</dt>
                    <dd>
                      {triggers.length === 0 ? (
                        <span className="meta">Manual, sync API, or MCP only</span>
                      ) : (
                        <div className="stack-xs mono body-xs">
                          {triggers.map((t, i) => (
                            <div key={t.name || i}>
                              {t.cron && (
                                <span>
                                  cron {t.cron.schedule}
                                  {t.cron.timeZone ? ` (${t.cron.timeZone})` : ''} ·{' '}
                                  {t.cron.concurrencyPolicy ?? 'Forbid'}
                                </span>
                              )}
                              {t.webhook && (
                                <span>
                                  {t.webhook.cloudEvent ? 'cloudevent' : 'webhook'} /webhooks
                                  {t.webhook.path}
                                  {t.webhook.match ? ` when ${t.webhook.match}` : ''}
                                </span>
                              )}
                              {t.kubernetes && (
                                <span>
                                  k8s {t.kubernetes.apiVersion} {t.kubernetes.kind}
                                  {t.kubernetes.match ? ` when ${t.kubernetes.match}` : ''}
                                </span>
                              )}
                            </div>
                          ))}
                        </div>
                      )}
                      {p.spec.policy?.dedupeKey && (
                        <div className="meta mono mt-1">dedupeKey: {p.spec.policy.dedupeKey}</div>
                      )}
                    </dd>
                  </div>

                  <div className="meta-row">
                    <dt>Sandbox &amp; budgets</dt>
                    <dd className="meta-pairs mono">
                      {isTier1 && (
                        <span>
                          template {p.spec.tools?.sandbox?.templateRef?.name ?? 'repo default'}
                        </span>
                      )}
                      <span>
                        maxCost {limits?.maxCostUsd ? `$${limits.maxCostUsd}` : 'default'}
                      </span>
                      <span>maxSteps {limits?.maxSteps ?? 20}</span>
                      <span>timeout {limits?.timeout ?? 'default'}</span>
                      <span>maxConcurrent {p.spec.policy?.maxConcurrent ?? 1}</span>
                      {p.spec.policy?.maxRunsPerKey !== undefined && (
                        <span title="Maximum runs allowed per dedupe key within the cooldown window">
                          maxRunsPerKey {p.spec.policy.maxRunsPerKey}
                        </span>
                      )}
                      {p.spec.policy?.maxQueuedRuns !== undefined && (
                        <span>maxQueue {p.spec.policy.maxQueuedRuns}</span>
                      )}
                      {p.spec.policy?.cooldown && <span>cooldown {p.spec.policy.cooldown}</span>}
                      {p.spec.policy?.settleWindow && (
                        <span>settle {p.spec.policy.settleWindow}</span>
                      )}
                      {p.spec.policy?.approvalTimeout && (
                        <span>approvalTimeout {p.spec.policy.approvalTimeout}</span>
                      )}
                      {p.spec.policy?.respondToPRFeedback && (
                        <span title="Automatically runs a bounded follow-up when a reviewer requests changes on an open agent PR">
                          prFeedback on
                        </span>
                      )}
                      {p.spec.policy?.closeStalePRs && (
                        <span title="Closes open agent PRs automatically if a follow-up run confirms no changes are needed">
                          closeStalePRs on
                        </span>
                      )}
                    </dd>
                  </div>

                  {p.spec.diffPolicy && (
                    <div className="meta-row">
                      <dt>Diff guardrails</dt>
                      <dd className="stack-xs">
                        {(p.spec.diffPolicy.allowPaths ?? []).length > 0 && (
                          <div className="mono body-xs">
                            <span className="meta">allow </span>
                            {p.spec.diffPolicy.allowPaths!.join(', ')}
                          </div>
                        )}
                        {(p.spec.diffPolicy.denyPaths ?? []).length > 0 && (
                          <div className="mono body-xs">
                            <span className="meta">deny </span>
                            {p.spec.diffPolicy.denyPaths!.join(', ')}
                          </div>
                        )}
                        <div className="meta mono meta-pairs">
                          <span>
                            maxFiles {p.spec.diffPolicy.maxChangedFiles ?? 'repo default'}
                          </span>
                          <span>
                            maxLines {p.spec.diffPolicy.maxChangedLines ?? 'repo default'}
                          </span>
                          <span>
                            validation {p.spec.diffPolicy.requireValidation === false ? 'optional' : 'required'}
                          </span>
                        </div>
                      </dd>
                    </div>
                  )}

                  <div className="meta-row">
                    <dt>Tools &amp; routes</dt>
                    <dd className="stack-xs">
                      <div className="meta-pairs mono body-xs">
                        {toolProfileNames.map((name) => (
                          <span key={`tp:${name}`} className="subtle-tag">
                            toolProfile:{name}
                          </span>
                        ))}
                        {mcpTools.map((m) => (
                          <span key={m.name}>
                            mcp:{m.name} ({m.allowTools?.join(', ') || 'all'})
                          </span>
                        ))}
                        {k8sTools.map((k, i) => (
                          <span key={i}>k8s:{k.resources.join(', ')}</span>
                        ))}
                        {mcpTools.length === 0 &&
                          k8sTools.length === 0 &&
                          !isTier1 && <span className="meta">None</span>}
                      </div>
                      {routes.length > 0 && (
                        <div className="stack-xs">
                          {routes.map((r) => (
                            <div key={r.name} className="meta mono">
                              {r.name}: {r.when} -&gt; {r.action}
                              {r.target ? ` (${r.target})` : ''}
                              {r.draft ? ' (draft)' : ''}
                              {r.labels && r.labels.length > 0
                                ? ` [${r.labels.join(', ')}]`
                                : ''}
                              {r.requireApproval ? ' · approval required' : ''}
                              {r.action === 'Notify' && (p.spec.notifications ?? []).length === 0
                                ? ' · UI and audit log only (no external sink)'
                                : ''}
                            </div>
                          ))}
                        </div>
                      )}
                    </dd>
                  </div>

                  {(p.spec.notifications ?? []).length > 0 && (
                    <div className="meta-row">
                      <dt>Notifications</dt>
                      <dd className="stack-xs mono body-xs">
                        {p.spec.notifications!.map((n) => (
                          <div key={n.name} className="meta-pairs">
                            <span>{n.name}</span>
                            <span className="subtle-tag">{n.type}</span>
                            <span className="meta">
                              {n.events && n.events.length > 0
                                ? n.events.join(', ')
                                : 'route target'}
                            </span>
                          </div>
                        ))}
                      </dd>
                    </div>
                  )}
                </dl>

                <details className="quiet-disclosure">
                  <summary>System prompt and schemas</summary>
                  <div className="disclosure-body stack-md">
                    {p.spec.systemPrompt ? (
                      <div className="stack-xs">
                        <div className="spread">
                          <span className="eyebrow">System prompt</span>
                          <CopyButton
                            text={p.spec.systemPrompt}
                            label="Copy prompt"
                            onCopied={onCopied}
                          />
                        </div>
                        <pre className="code-block">{p.spec.systemPrompt}</pre>
                      </div>
                    ) : (
                      <p className="meta">
                        Inherits built-in prompt and schemas from preset{' '}
                        <span className="mono">{activePreset}</span>.
                      </p>
                    )}

                    {p.spec.inputSchema !== undefined && (
                      <div className="stack-xs">
                        <div className="spread">
                          <span className="eyebrow">Input JSON Schema</span>
                          <CopyButton
                            text={prettyJSON(p.spec.inputSchema)}
                            label="Copy schema"
                            onCopied={onCopied}
                          />
                        </div>
                        <pre className="code-block">{prettyJSON(p.spec.inputSchema)}</pre>
                      </div>
                    )}

                    {p.spec.outputSchema !== undefined && (
                      <div className="stack-xs">
                        <div className="spread">
                          <span className="eyebrow">Output JSON Schema</span>
                          <CopyButton
                            text={prettyJSON(p.spec.outputSchema)}
                            label="Copy schema"
                            onCopied={onCopied}
                          />
                        </div>
                        <pre className="code-block">{prettyJSON(p.spec.outputSchema)}</pre>
                      </div>
                    )}
                  </div>
                </details>
              </article>
            );
          })}
        </div>
      )}
    </div>
  );
}
