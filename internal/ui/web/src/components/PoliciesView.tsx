import { useRef, useState, type KeyboardEvent } from 'react';
import { formatRelativeTime, formatTimestamp, isPlainLeftClick, prettyJSON } from '../api';
import type { ActionProfileView, PolicyView } from '../types';
import { CopyButton, TrustModeBadge } from './Badges';
import { IconClock, IconPreCheck, IconRefresh } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

export type PoliciesTab = 'policies' | 'actionprofiles';

function formatFreezeMode(mode?: string): string {
  switch ((mode ?? '').toLowerCase()) {
    case 'observe_only':
      return 'observe only';
    case 'block':
      return 'block';
    default:
      return 'downgrade to HITL';
  }
}

function formatPostCheckFailure(mode?: string): string {
  switch ((mode ?? '').toLowerCase()) {
    case 'rollback':
      return 'Rollback';
    case 'alert':
      return 'Alert only';
    default:
      return 'Rollback and demote';
  }
}

function padHour(h: number): string {
  return `${String(h).padStart(2, '0')}:00`;
}

export function PoliciesView({
  policies,
  actionProfiles,
  activeTab,
  loading,
  refreshing,
  error,
  uiReadOnly = false,
  onChangeTab,
  onFilterRunsByPolicy,
  onTriggerPolicy,
  onOpenCatalog,
  onRefresh,
  onCopied,
}: {
  policies: PolicyView[];
  actionProfiles: ActionProfileView[];
  activeTab: PoliciesTab;
  loading: boolean;
  refreshing: boolean;
  error: string | null;
  uiReadOnly?: boolean;
  onChangeTab: (tab: PoliciesTab) => void;
  onFilterRunsByPolicy: (policyName: string) => void;
  onTriggerPolicy: (policyName: string, namespace: string, dryRun: boolean) => void;
  onOpenCatalog: () => void;
  onRefresh: () => void;
  onCopied: (label: string) => void;
}) {
  const [nsFilter, setNsFilter] = useState('');
  const policiesTabRef = useRef<HTMLButtonElement | null>(null);
  const profilesTabRef = useRef<HTMLButtonElement | null>(null);

  const namespaces = Array.from(
    new Set([
      ...policies.map((p) => p.namespace),
      ...actionProfiles.map((ap) => ap.namespace),
    ]),
  ).sort();
  const visible = nsFilter ? policies.filter((p) => p.namespace === nsFilter) : policies;
  const visibleProfiles = nsFilter
    ? actionProfiles.filter((ap) => ap.namespace === nsFilter)
    : actionProfiles;

  const handleTabKeyDown = (e: KeyboardEvent<HTMLButtonElement>, current: PoliciesTab) => {
    if (e.key === 'ArrowRight' || e.key === 'ArrowLeft' || e.key === 'Home' || e.key === 'End') {
      e.preventDefault();
      const next: PoliciesTab =
        e.key === 'Home'
          ? 'policies'
          : e.key === 'End'
            ? 'actionprofiles'
            : current === 'policies'
              ? 'actionprofiles'
              : 'policies';
      onChangeTab(next);
      (next === 'policies' ? policiesTabRef : profilesTabRef).current?.focus();
    }
  };

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>{activeTab === 'actionprofiles' ? 'ActionProfiles' : 'Policies'}</h1>
            <span className="meta mono">
              {activeTab === 'actionprofiles' ? visibleProfiles.length : visible.length}
            </span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">
            {activeTab === 'actionprofiles'
              ? 'Trust modes, change freeze windows, post-check rollback rules, and action destinations.'
              : 'MaintenancePolicy definitions, triggers, budgets, and routes.'}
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
          {activeTab === 'policies' && (
            <button type="button" className="btn sm" onClick={onOpenCatalog}>
              Policy catalog
            </button>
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

      <div className="row">
        <div className="segmented" role="tablist" aria-label="Policies and ActionProfiles">
          <button
            ref={policiesTabRef}
            id="tab-policies"
            type="button"
            role="tab"
            aria-selected={activeTab === 'policies'}
            aria-controls="panel-policies"
            tabIndex={activeTab === 'policies' ? 0 : -1}
            className="seg-btn"
            onClick={() => onChangeTab('policies')}
            onKeyDown={(e) => handleTabKeyDown(e, 'policies')}
          >
            MaintenancePolicies ({visible.length})
          </button>
          <button
            ref={profilesTabRef}
            id="tab-actionprofiles"
            type="button"
            role="tab"
            aria-selected={activeTab === 'actionprofiles'}
            aria-controls="panel-actionprofiles"
            tabIndex={activeTab === 'actionprofiles' ? 0 : -1}
            className="seg-btn"
            onClick={() => onChangeTab('actionprofiles')}
            onKeyDown={(e) => handleTabKeyDown(e, 'actionprofiles')}
          >
            ActionProfiles ({visibleProfiles.length})
          </button>
        </div>
      </div>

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

      {activeTab === 'actionprofiles' ? (
        <div
          id="panel-actionprofiles"
          role="tabpanel"
          aria-labelledby="tab-actionprofiles"
          className="stack-md"
        >
          {loading && actionProfiles.length === 0 ? (
            <PoliciesSkeleton />
          ) : visibleProfiles.length === 0 ? (
            <div className="surface-panel">
              <div className="empty-state-row">
                <p className="empty-copy">
                  {nsFilter
                    ? `No ActionProfile resources found in namespace ${nsFilter}.`
                    : 'No ActionProfile resources configured yet. Policies default to HITL trust mode.'}
                </p>
                {nsFilter && (
                  <button type="button" className="btn quiet sm" onClick={() => setNsFilter('')}>
                    Show all namespaces
                  </button>
                )}
              </div>
            </div>
          ) : (
            visibleProfiles.map((ap) => {
              const freezeWindows = ap.spec.changeFreeze?.windows ?? [];
              const postCheckEnabled = Boolean(ap.spec.postCheck?.enabled);
              const capabilities: string[] = [];
              if (ap.spec.openPR) {
                const prFlags: string[] = [];
                if (ap.spec.openPR.draft) prFlags.push('draft');
                if (ap.spec.openPR.autoMerge) prFlags.push('auto-merge');
                if (ap.spec.openPR.commentOnPR) prFlags.push('comment');
                if (ap.spec.openPR.pushToPR?.enabled) prFlags.push('push-to-PR');
                capabilities.push(
                  prFlags.length > 0 ? `OpenPR (${prFlags.join(', ')})` : 'OpenPR',
                );
              }
              if (ap.spec.createIssue?.enabled) capabilities.push('CreateIssue');
              if (ap.spec.webhook?.enabled) {
                capabilities.push(
                  ap.spec.webhook.cloudEventType
                    ? `Webhook (${ap.spec.webhook.cloudEventType})`
                    : 'Webhook',
                );
              }
              if (ap.spec.k8sAction?.enabled) {
                const ops = ap.spec.k8sAction.allowedOperations?.join(', ') || 'scoped';
                capabilities.push(`K8sAction (${ops})`);
              }
              const postCheckKinds: string[] = [];
              if (ap.spec.postCheck?.kubernetes) postCheckKinds.push('Kubernetes');
              if (ap.spec.postCheck?.http) postCheckKinds.push('HTTP');
              if (ap.spec.postCheck?.prometheus) postCheckKinds.push('Prometheus');

              return (
                <article key={`${ap.namespace}/${ap.name}`} className="surface-panel stack-md">
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <div className="row">
                        <h2>{ap.name}</h2>
                        <span className={`status ${ap.ready ? 'status-pass' : 'status-wait'}`}>
                          {ap.ready ? 'Ready' : 'Not ready'}
                        </span>
                        {ap.default && (
                          <span className="subtle-tag subtle-tag-accent">Default</span>
                        )}
                        <TrustModeBadge mode={ap.trustMode} />
                        {ap.demotedAt && (
                          <span
                            className="status status-block"
                            title={`Demoted to HITL at ${formatTimestamp(ap.demotedAt)}`}
                          >
                            Demoted {formatRelativeTime(ap.demotedAt)}
                          </span>
                        )}
                      </div>
                      <div className="meta meta-pairs">
                        <span className="mono">{ap.namespace}</span>
                        <span
                          className="mono"
                          title="Consecutive approved and regression-free executions"
                        >
                          streak {ap.trustStreak}
                        </span>
                        {freezeWindows.length > 0 ? (
                          <span className="inline-icon-meta">
                            <IconClock size={12} className="icon-xs" />
                            <span>
                              Change freeze ({freezeWindows.length}{' '}
                              {freezeWindows.length === 1 ? 'window' : 'windows'})
                            </span>
                          </span>
                        ) : (
                          <span>No change freeze</span>
                        )}
                        {postCheckEnabled ? (
                          <span className="inline-icon-meta text-working">
                            <IconPreCheck size={12} className="icon-xs" />
                            <span>
                              Post-check ({formatPostCheckFailure(ap.spec.postCheck?.onFailure)})
                            </span>
                          </span>
                        ) : (
                          <span>Post-check off</span>
                        )}
                      </div>
                    </div>
                  </div>

                  <dl className="meta-rows">
                    <div className="meta-row">
                      <dt>Trust gradient</dt>
                      <dd className="meta-pairs">
                        <TrustModeBadge mode={ap.trustMode} />
                        <span className="mono meta">trustStreak {ap.trustStreak}</span>
                        {ap.demotedAt && (
                          <span className="text-blocked mono body-xs">
                            demoted{' '}
                            <time
                              dateTime={ap.demotedAt}
                              title={formatTimestamp(ap.demotedAt)}
                            >
                              {formatTimestamp(ap.demotedAt)}
                            </time>
                          </span>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Change freeze</dt>
                      <dd>
                        {freezeWindows.length === 0 ? (
                          <span className="meta">None configured</span>
                        ) : (
                          <div className="stack-xs mono body-xs">
                            {freezeWindows.map((win) => (
                              <div key={win.name} className="meta-pairs">
                                <span className="label-xs-strong">{win.name}</span>
                                <span>
                                  {win.daysOfWeek && win.daysOfWeek.length > 0
                                    ? win.daysOfWeek.join(', ')
                                    : 'Daily'}
                                </span>
                                <span>
                                  {padHour(win.startHour)} to {padHour(win.endHour)}{' '}
                                  {win.timezone || 'UTC'}
                                </span>
                                <span className="subtle-tag">{formatFreezeMode(win.mode)}</span>
                              </div>
                            ))}
                          </div>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Post-check</dt>
                      <dd>
                        {postCheckEnabled ? (
                          <div className="meta-pairs mono body-xs">
                            <span className="status status-pass">Enabled</span>
                            <span>onFailure {formatPostCheckFailure(ap.spec.postCheck?.onFailure)}</span>
                            {ap.spec.postCheck?.delay && (
                              <span>delay {ap.spec.postCheck.delay}</span>
                            )}
                            {ap.spec.postCheck?.timeout && (
                              <span>timeout {ap.spec.postCheck.timeout}</span>
                            )}
                            {postCheckKinds.length > 0 && (
                              <span>checks {postCheckKinds.join(', ')}</span>
                            )}
                          </div>
                        ) : (
                          <span className="meta">Disabled</span>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Actions</dt>
                      <dd>
                        {capabilities.length === 0 ? (
                          <span className="meta">Default PR and notification routing</span>
                        ) : (
                          <div className="stack-xs">
                            <div className="row row-snug">
                              {capabilities.map((cap) => (
                                <span key={cap} className="subtle-tag mono">
                                  {cap}
                                </span>
                              ))}
                            </div>
                            {ap.spec.k8sAction?.enabled && (
                              <div className="meta meta-pairs mono">
                                {ap.spec.k8sAction.allowedNamespaces &&
                                  ap.spec.k8sAction.allowedNamespaces.length > 0 && (
                                    <span>
                                      namespaces {ap.spec.k8sAction.allowedNamespaces.join(', ')}
                                    </span>
                                  )}
                                {ap.spec.k8sAction.allowedKinds &&
                                  ap.spec.k8sAction.allowedKinds.length > 0 && (
                                    <span>kinds {ap.spec.k8sAction.allowedKinds.join(', ')}</span>
                                  )}
                                <span>maxTargets {ap.spec.k8sAction.maxTargets ?? 1}</span>
                              </div>
                            )}
                          </div>
                        )}
                      </dd>
                    </div>
                  </dl>
                </article>
              );
            })
          )}
        </div>
      ) : (
        <div
          id="panel-policies"
          role="tabpanel"
          aria-labelledby="tab-policies"
          className="stack-md"
        >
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
                    {!uiReadOnly && (
                      <>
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
                      </>
                    )}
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
      )}
    </div>
  );
}
