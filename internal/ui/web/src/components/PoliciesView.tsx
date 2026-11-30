import { useRef, useState, type KeyboardEvent } from 'react';
import {
  defaultSandboxTemplateForVariant,
  formatRelativeTime,
  formatTimestamp,
  isPlainLeftClick,
  prettyJSON,
} from '../api';
import type { ActionProfileView, ClusterView, PolicyView, ToolProfileView } from '../types';
import { CopyButton, SandboxVariantBadge, TrustModeBadge } from './Badges';
import { IconClock, IconPreCheck, IconRefresh } from './Icons';
import { PoliciesSkeleton } from './Skeletons';

export type PoliciesTab = 'policies' | 'actionprofiles' | 'toolprofiles' | 'clusters';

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
  toolProfiles = [],
  clusters = [],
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
  toolProfiles?: ToolProfileView[];
  clusters?: ClusterView[];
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
  const toolProfilesTabRef = useRef<HTMLButtonElement | null>(null);
  const clustersTabRef = useRef<HTMLButtonElement | null>(null);

  const namespaces = Array.from(
    new Set([
      ...policies.map((p) => p.namespace),
      ...actionProfiles.map((ap) => ap.namespace),
      ...toolProfiles.map((tp) => tp.namespace),
      ...clusters.map((c) => c.namespace),
    ]),
  ).sort();
  const visible = nsFilter ? policies.filter((p) => p.namespace === nsFilter) : policies;
  const visibleProfiles = nsFilter
    ? actionProfiles.filter((ap) => ap.namespace === nsFilter)
    : actionProfiles;
  const visibleToolProfiles = nsFilter
    ? toolProfiles.filter((tp) => tp.namespace === nsFilter)
    : toolProfiles;
  const visibleClusters = nsFilter
    ? clusters.filter((c) => c.namespace === nsFilter)
    : clusters;

  const toolProfileByKey = new Map<string, ToolProfileView>();
  for (const tp of toolProfiles) {
    toolProfileByKey.set(`${tp.namespace}/${tp.name}`, tp);
  }

  const handleTabKeyDown = (e: KeyboardEvent<HTMLButtonElement>, current: PoliciesTab) => {
    const order: PoliciesTab[] = ['policies', 'actionprofiles', 'toolprofiles', 'clusters'];
    const idx = order.indexOf(current);
    let nextIdx = -1;
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % order.length;
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + order.length) % order.length;
    else if (e.key === 'Home') nextIdx = 0;
    else if (e.key === 'End') nextIdx = order.length - 1;
    if (nextIdx >= 0) {
      e.preventDefault();
      const next = order[nextIdx];
      onChangeTab(next);
      const refMap = {
        policies: policiesTabRef,
        actionprofiles: profilesTabRef,
        toolprofiles: toolProfilesTabRef,
        clusters: clustersTabRef,
      };
      refMap[next].current?.focus();
    }
  };

  const headingTitle =
    activeTab === 'actionprofiles'
      ? 'ActionProfiles'
      : activeTab === 'toolprofiles'
        ? 'ToolProfiles'
        : activeTab === 'clusters'
          ? 'TargetClusters'
          : 'Policies';
  const headingCount =
    activeTab === 'actionprofiles'
      ? visibleProfiles.length
      : activeTab === 'toolprofiles'
        ? visibleToolProfiles.length
        : activeTab === 'clusters'
          ? visibleClusters.length
          : visible.length;
  const headingSub =
    activeTab === 'actionprofiles'
      ? 'Trust modes, change freeze windows, post-check rollback rules, and action destinations.'
      : activeTab === 'toolprofiles'
        ? 'Reusable MCP servers, read-only Kubernetes scopes, and specialized sandbox variants.'
        : activeTab === 'clusters'
          ? 'Remote Kubernetes cluster targets, connectivity status, and namespace guardrails.'
          : 'MaintenancePolicy definitions, triggers, budgets, and routes.';

  return (
    <div className="page-stack">
      <header className="page-head">
        <div className="stack-xs">
          <div className="row">
            <h1>{headingTitle}</h1>
            <span className="meta mono">{headingCount}</span>
            {refreshing && (
              <span className="meta" role="status" aria-live="polite">
                Syncing
              </span>
            )}
          </div>
          <p className="page-sub">{headingSub}</p>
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
        <div
          className="segmented segmented-scroll"
          role="tablist"
          aria-label="Policies and profile definitions"
        >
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
            <span className="label-desktop">MaintenancePolicies ({visible.length})</span>
            <span className="label-phone">Policies ({visible.length})</span>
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
            <span className="label-desktop">ActionProfiles ({visibleProfiles.length})</span>
            <span className="label-phone">Actions ({visibleProfiles.length})</span>
          </button>
          <button
            ref={toolProfilesTabRef}
            id="tab-toolprofiles"
            type="button"
            role="tab"
            aria-selected={activeTab === 'toolprofiles'}
            aria-controls="panel-toolprofiles"
            tabIndex={activeTab === 'toolprofiles' ? 0 : -1}
            className="seg-btn"
            onClick={() => onChangeTab('toolprofiles')}
            onKeyDown={(e) => handleTabKeyDown(e, 'toolprofiles')}
          >
            <span className="label-desktop">ToolProfiles ({visibleToolProfiles.length})</span>
            <span className="label-phone">Tools ({visibleToolProfiles.length})</span>
          </button>
          <button
            ref={clustersTabRef}
            id="tab-clusters"
            type="button"
            role="tab"
            aria-selected={activeTab === 'clusters'}
            aria-controls="panel-clusters"
            tabIndex={activeTab === 'clusters' ? 0 : -1}
            className="seg-btn"
            onClick={() => onChangeTab('clusters')}
            onKeyDown={(e) => handleTabKeyDown(e, 'clusters')}
          >
            <span className="label-desktop">TargetClusters ({visibleClusters.length})</span>
            <span className="label-phone">Clusters ({visibleClusters.length})</span>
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
      ) : activeTab === 'toolprofiles' ? (
        <div
          id="panel-toolprofiles"
          role="tabpanel"
          aria-labelledby="tab-toolprofiles"
          className="stack-md"
        >
          {loading && toolProfiles.length === 0 ? (
            <PoliciesSkeleton />
          ) : visibleToolProfiles.length === 0 ? (
            <div className="surface-panel">
              <div className="empty-state-row">
                <p className="empty-copy">
                  {nsFilter
                    ? `No ToolProfile resources found in namespace ${nsFilter}.`
                    : 'No ToolProfile resources configured yet.'}
                </p>
                {nsFilter && (
                  <button type="button" className="btn quiet sm" onClick={() => setNsFilter('')}>
                    Show all namespaces
                  </button>
                )}
              </div>
            </div>
          ) : (
            visibleToolProfiles.map((tp) => {
              const variant = tp.spec.sandbox?.variant?.trim();
              const templateName =
                tp.spec.sandbox?.templateRef?.name ?? defaultSandboxTemplateForVariant(variant);
              const mcpList = tp.spec.mcp ?? [];
              const k8sList = tp.spec.kubernetes ?? [];
              const extraCaps: string[] = [];
              if (tp.spec.codeMode?.enabled) extraCaps.push('CodeMode');
              if (tp.spec.oci?.enabled) extraCaps.push('OCI');
              if (tp.spec.httpFetch?.enabled) extraCaps.push('HTTPFetch');
              return (
                <article key={`${tp.namespace}/${tp.name}`} className="surface-panel stack-md">
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <div className="row">
                        <h2>{tp.name}</h2>
                        <span
                          className={`status ${tp.status.ready ? 'status-pass' : 'status-wait'}`}
                        >
                          {tp.status.ready ? 'Ready' : 'Not ready'}
                        </span>
                        {tp.default && (
                          <span className="subtle-tag subtle-tag-accent">Default</span>
                        )}
                        {variant && (
                          <SandboxVariantBadge variant={variant} templateName={templateName} />
                        )}
                      </div>
                      <div className="meta meta-pairs mono">
                        <span>{tp.namespace}</span>
                        <span>{mcpList.length} MCP</span>
                        <span>{k8sList.length} K8s scopes</span>
                        {extraCaps.length > 0 && <span>{extraCaps.join(', ')}</span>}
                      </div>
                    </div>
                  </div>

                  <dl className="meta-rows">
                    <div className="meta-row">
                      <dt>Sandbox</dt>
                      <dd className="meta-pairs mono">
                        {variant ? (
                          <SandboxVariantBadge variant={variant} templateName={templateName} />
                        ) : (
                          <span className="meta">Default (inherits repository template)</span>
                        )}
                        {templateName && (
                          <span className="meta">template {templateName}</span>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>MCP servers</dt>
                      <dd>
                        {mcpList.length === 0 ? (
                          <span className="meta">None configured</span>
                        ) : (
                          <div className="stack-xs mono body-xs">
                            {mcpList.map((m) => (
                              <div key={m.name} className="meta-pairs">
                                <span className="label-xs-strong">{m.name}</span>
                                <span className="meta wrap-anywhere">{m.url}</span>
                                <span>({m.allowTools?.join(', ') || 'all'})</span>
                              </div>
                            ))}
                          </div>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Kubernetes</dt>
                      <dd>
                        {k8sList.length === 0 ? (
                          <span className="meta">None configured</span>
                        ) : (
                          <div className="stack-xs mono body-xs">
                            {k8sList.map((k, idx) => (
                              <div key={idx} className="meta-pairs">
                                <span>{k.resources.join(', ')}</span>
                                {k.namespaces && k.namespaces.length > 0 && (
                                  <span className="meta">ns {k.namespaces.join(', ')}</span>
                                )}
                                {k.verbs && k.verbs.length > 0 && (
                                  <span className="meta">verbs {k.verbs.join(', ')}</span>
                                )}
                              </div>
                            ))}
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
      ) : activeTab === 'clusters' ? (
        <div
          id="panel-clusters"
          role="tabpanel"
          aria-labelledby="tab-clusters"
          className="stack-md"
        >
          {loading && clusters.length === 0 ? (
            <PoliciesSkeleton />
          ) : visibleClusters.length === 0 ? (
            <div className="surface-panel">
              <div className="empty-state-row">
                <p className="empty-copy">
                  {nsFilter
                    ? `No TargetCluster resources found in namespace ${nsFilter}.`
                    : 'No TargetCluster resources configured yet. Policies run against the local cluster by default.'}
                </p>
                {nsFilter && (
                  <button type="button" className="btn quiet sm" onClick={() => setNsFilter('')}>
                    Show all namespaces
                  </button>
                )}
              </div>
            </div>
          ) : (
            visibleClusters.map((tc) => {
              const allowedNS = tc.allowedNamespaces ?? [];
              const labelEntries = Object.entries(tc.labels ?? {});
              const conditions = tc.conditions ?? [];
              return (
                <article key={`${tc.namespace}/${tc.name}`} className="surface-panel stack-md">
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <div className="row row-snug">
                        <h2>{tc.name}</h2>
                        <span className={`status ${tc.ready ? 'status-pass' : 'status-wait'}`}>
                          {tc.ready ? 'Ready' : 'Not ready'}
                        </span>
                        <span className="subtle-tag mono">{tc.mode}</span>
                        <span
                          className={`status ${tc.readOnly ? 'status-neutral' : 'status-wait'}`}
                          title={
                            tc.readOnly
                              ? 'Read-only access enforced for this target cluster'
                              : 'Write actions permitted according to ActionProfile guardrails'
                          }
                        >
                          {tc.readOnly ? 'Read-only' : 'Read-write'}
                        </span>
                        {tc.kubernetesVersion && (
                          <span className="subtle-tag subtle-tag-accent mono">
                            {tc.kubernetesVersion}
                          </span>
                        )}
                      </div>
                      <div className="meta meta-pairs">
                        <span className="mono">{tc.namespace}</span>
                        {tc.creationTimestamp && (
                          <span>
                            Created{' '}
                            <time
                              dateTime={tc.creationTimestamp}
                              title={formatTimestamp(tc.creationTimestamp)}
                            >
                              {formatRelativeTime(tc.creationTimestamp)}
                            </time>
                          </span>
                        )}
                      </div>
                    </div>
                  </div>

                  <dl className="meta-rows">
                    <div className="meta-row">
                      <dt>Mode &amp; endpoint</dt>
                      <dd>
                        {tc.endpoint ? (
                          <span className="inline-copy-pair mono">
                            <span className="wrap-anywhere">{tc.endpoint}</span>
                            <CopyButton
                              text={tc.endpoint}
                              label="Copy cluster endpoint"
                              iconOnly
                              onCopied={onCopied}
                            />
                          </span>
                        ) : (
                          <span className="meta mono">
                            {tc.mode === 'kubeconfig'
                              ? 'kubeconfig secret reference (credentials hidden)'
                              : tc.mode}
                          </span>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Access &amp; default ns</dt>
                      <dd className="meta-pairs mono">
                        <span>{tc.readOnly ? 'Read-only' : 'Read-write'}</span>
                        <span>
                          defaultNamespace {tc.defaultNamespace || 'none'}
                        </span>
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Allowed namespaces</dt>
                      <dd>
                        {allowedNS.length === 0 ? (
                          <span className="meta">All accessible namespaces</span>
                        ) : (
                          <ul className="cluster-ns-list">
                            {allowedNS.map((ns) => (
                              <li key={ns}>
                                <span className="subtle-tag mono">{ns}</span>
                              </li>
                            ))}
                          </ul>
                        )}
                      </dd>
                    </div>

                    <div className="meta-row">
                      <dt>Kubernetes version</dt>
                      <dd className="meta-pairs mono">
                        <span>{tc.kubernetesVersion || 'Unknown'}</span>
                        {tc.lastCheckedAt && (
                          <span className="meta">
                            checked{' '}
                            <time
                              dateTime={tc.lastCheckedAt}
                              title={formatTimestamp(tc.lastCheckedAt)}
                            >
                              {formatRelativeTime(tc.lastCheckedAt)}
                            </time>
                          </span>
                        )}
                      </dd>
                    </div>

                    {labelEntries.length > 0 && (
                      <div className="meta-row">
                        <dt>Labels</dt>
                        <dd>
                          <div className="row row-snug">
                            {labelEntries.map(([k, v]) => (
                              <span key={k} className="subtle-tag mono">
                                {k}={v}
                              </span>
                            ))}
                          </div>
                        </dd>
                      </div>
                    )}

                    {conditions.length > 0 && (
                      <div className="meta-row">
                        <dt>Conditions</dt>
                        <dd>
                          <div className="stack-xs body-xs">
                            {conditions.map((cond, idx) => (
                              <div key={`${cond.type}-${idx}`} className="meta-pairs">
                                <span className="label-xs-strong mono">{cond.type}</span>
                                <span
                                  className={`status ${
                                    cond.status === 'True' ? 'status-pass' : 'status-wait'
                                  }`}
                                >
                                  {cond.status}
                                </span>
                                {cond.reason && <span className="mono">{cond.reason}</span>}
                                {cond.message && <span className="meta">{cond.message}</span>}
                              </div>
                            ))}
                          </div>
                        </dd>
                      </div>
                    )}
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
            let matchedProfileVariant: string | undefined;
            let matchedProfileTemplate: string | undefined;
            for (const tpName of toolProfileNames) {
              const tp = toolProfileByKey.get(`${p.namespace}/${tpName}`);
              if (tp?.spec.sandbox?.variant) {
                matchedProfileVariant = tp.spec.sandbox.variant;
              }
              if (tp?.spec.sandbox?.templateRef?.name) {
                matchedProfileTemplate = tp.spec.sandbox.templateRef.name;
              }
            }
            const sandboxVariant =
              p.effectiveTools?.sandbox?.variant?.trim() || matchedProfileVariant;
            const sandboxTemplate =
              p.spec.tools?.sandbox?.templateRef?.name ??
              p.effectiveTools?.sandbox?.templateRef?.name ??
              matchedProfileTemplate ??
              defaultSandboxTemplateForVariant(sandboxVariant) ??
              'repo default';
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
                      {sandboxVariant && (
                        <SandboxVariantBadge
                          variant={sandboxVariant}
                          templateName={sandboxTemplate}
                        />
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
                      {sandboxVariant && (
                        <SandboxVariantBadge
                          variant={sandboxVariant}
                          templateName={sandboxTemplate}
                        />
                      )}
                      {(isTier1 || sandboxVariant) && (
                        <span>template {sandboxTemplate}</span>
                      )}
                      {p.spec.correlation?.enabled && (
                        <span className="subtle-tag subtle-tag-accent">
                          correlate {p.spec.correlation.groupBy || 'signature'}
                          {p.spec.correlation.window ? ` (${p.spec.correlation.window})` : ''}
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
