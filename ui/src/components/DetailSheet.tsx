import { useEffect, useRef, useState } from 'react';
import { api, describeAPIError } from '../api';
import { categoryLabel } from '../catalogModel';
import { formatFreezeWindow, protectedWorkloadScope } from '../trustPolicyModel';
import { absTime, ago, host, safeHttpUrl, safeUrlPath, shortDigest, usd } from '../format';
import {
  clusterHealthMeta,
  formatQuarantineExpiry,
  formatSoakRemaining,
  observationKey,
  soakStatusMeta,
  updateTypeTone,
} from '../upgradesModel';
import type {
  AuditEvent,
  Automation,
  CatalogEntry,
  CatalogPackDetail,
  Connector,
  FleetCluster,
  MemoryEntry,
  Repository,
  Run,
  TargetCluster,
  TrustPolicy,
  UpgradeObservation,
  VersionQuarantine,
} from '../types';
import { Badge, Copy, PhaseBadge, Ready, TrustLabel } from './Badge';
import { useMobileSheetFocus } from './Dialogs';
import { BackIcon, CloseIcon } from './Icons';

export type SelectedResource =
  | { kind: 'automations'; item: Automation }
  | { kind: 'catalog'; item: CatalogEntry }
  | { kind: 'connectors'; item: Connector }
  | { kind: 'repositories'; item: Repository }
  | { kind: 'trustpolicies'; item: TrustPolicy }
  | { kind: 'targetclusters'; item: TargetCluster }
  | { kind: 'fleet'; item: FleetCluster }
  | { kind: 'memory'; item: MemoryEntry }
  | { kind: 'audit'; item: AuditEvent }
  | { kind: 'upgrade-observation'; item: UpgradeObservation; quarantined: boolean }
  | { kind: 'upgrade-quarantine'; item: VersionQuarantine };

export interface DetailSheetProps {
  resource: SelectedResource;
  runs: Run[];
  readOnly: boolean;
  onClose: () => void;
  onOpenRun: (runId: string) => void;
  onViewPolicyRuns: (policyName: string) => void;
  onTriggerAutomation: (ns: string, name: string) => Promise<void>;
  onResetCircuit: (ns: string, name: string) => Promise<void> | void;
  onPromoteMemory: (id: string) => Promise<void>;
  onDeleteMemory: (id: string) => Promise<void>;
  onTriggerUpgrade: (obs: UpgradeObservation) => Promise<void> | void;
  onOpenQuarantineDialog: (obs: UpgradeObservation) => void;
  onUnquarantineUpgrade: (q: VersionQuarantine) => Promise<void> | void;
  isMobileSheet?: boolean;
  now: number;
}

export function DetailSheet(p: DetailSheetProps) {
  const { resource } = p;
  const [confirmAction, setConfirmAction] = useState<string | null>(null);
  const [actionBusy, setActionBusy] = useState(false);

  // Catalog detail fetch + render preview state
  const [packDetail, setPackDetail] = useState<CatalogPackDetail | null>(null);
  const [packLoading, setPackLoading] = useState(false);
  const [packError, setPackError] = useState<string | null>(null);
  const [packRetryKey, setPackRetryKey] = useState(0);
  const [renderedYaml, setRenderedYaml] = useState<string | null>(null);
  const [renderBusy, setRenderBusy] = useState(false);
  const [renderError, setRenderError] = useState<string | null>(null);
  const [packNamespace, setPackNamespace] = useState('faber');
  const [packParams, setPackParams] = useState<Record<string, string>>({});
  const renderSeqRef = useRef(0);
  const backBtnRef = useRef<HTMLButtonElement>(null);

  const itemKey =
    resource.kind === 'catalog'
      ? resource.item.id
      : resource.kind === 'fleet'
        ? resource.item.clusterId
        : resource.kind === 'memory'
          ? resource.item.id
          : resource.kind === 'audit'
            ? `${resource.item.timestamp}-${resource.item.eventType}`
            : resource.kind === 'upgrade-observation'
              ? observationKey(resource.item)
              : resource.kind === 'upgrade-quarantine'
                ? resource.item.id
                : `${resource.item.namespace}/${resource.item.name}`;

  useMobileSheetFocus(Boolean(p.isMobileSheet), itemKey, backBtnRef);

  useEffect(() => {
    renderSeqRef.current++;
    setConfirmAction(null);
    setRenderedYaml(null);
    setRenderError(null);
    setRenderBusy(false);
    setPackDetail(null);
    setPackError(null);
    setPackNamespace('faber');
    setPackParams({});
    if (resource.kind !== 'catalog') return;
    const ac = new AbortController();
    setPackLoading(true);
    void api
      .catalogPack(resource.item.category, resource.item.name, ac.signal)
      .then((d) => {
        if (!ac.signal.aborted) {
          setPackDetail(d);
          setPackError(null);
          const defaults: Record<string, string> = {};
          for (const param of d.parameters ?? []) {
            defaults[param.name] = param.default ?? '';
          }
          setPackParams(defaults);
        }
      })
      .catch((e: unknown) => {
        if (!ac.signal.aborted) {
          setPackDetail(null);
          setPackError(describeAPIError(e).message);
        }
      })
      .finally(() => {
        if (!ac.signal.aborted) setPackLoading(false);
      });
    return () => ac.abort();
  }, [resource.kind, itemKey, packRetryKey]);

  const title =
    resource.kind === 'catalog'
      ? resource.item.name
      : resource.kind === 'fleet'
        ? resource.item.displayName || resource.item.clusterId
        : resource.kind === 'memory'
          ? resource.item.id
          : resource.kind === 'audit'
            ? resource.item.eventType
            : resource.kind === 'upgrade-observation'
              ? resource.item.packageName
              : resource.kind === 'upgrade-quarantine'
                ? `${resource.item.packageName} ${resource.item.version}`
                : resource.item.name;

  const headerKindLabel: Record<SelectedResource['kind'], string> = {
    automations: 'Automation',
    catalog: 'Catalog pack',
    connectors: 'Connector',
    repositories: 'Repository',
    trustpolicies: 'Trust policy',
    targetclusters: 'Target cluster',
    fleet: 'Fleet cluster',
    memory: 'Operational memory',
    audit: 'Audit event',
    'upgrade-observation': 'Upgrade observation',
    'upgrade-quarantine': 'Version quarantine',
  };

  const headerNamespace =
    'namespace' in resource.item && resource.item.namespace
      ? resource.item.namespace
      : 'tenantNamespace' in resource.item && resource.item.tenantNamespace
        ? resource.item.tenantNamespace
        : '';

  const relatedRuns =
    resource.kind === 'automations'
      ? p.runs.filter((r) => r.namespace === resource.item.namespace && r.policyName === resource.item.name).slice(0, 6)
      : resource.kind === 'repositories'
        ? p.runs.filter((r) => r.namespace === resource.item.namespace && r.repoName === resource.item.name).slice(0, 6)
        : [];

  return (
    <section
      className="inspector detail-sheet"
      aria-label={`Details for ${title}`}
      role={p.isMobileSheet ? 'dialog' : undefined}
      aria-modal={p.isMobileSheet ? true : undefined}
    >
      <header className="insp-head">
        <div className="insp-r1">
          <div className="insp-r1-l">
            <button ref={backBtnRef} type="button" className="sheet-back" onClick={p.onClose} aria-label="Back to list">
              <BackIcon />
              <span>Back</span>
            </button>
            <h2 className="insp-id mono">{title}</h2>
          </div>
          <button type="button" className="icon-btn sheet-close-desktop" onClick={p.onClose} aria-label="Close detail sheet">
            <CloseIcon />
          </button>
        </div>
        <div className="parts">
          <span className="ink2">{headerKindLabel[resource.kind]}</span>
          {headerNamespace ? (
            <>
              <span className="sep" aria-hidden="true">/</span>
              <span className="ink2">{headerNamespace}</span>
            </>
          ) : null}
        </div>
      </header>

      <div className="insp-body">
        <div key={itemKey} className="insp-fade">
          {resource.kind === 'automations' ? (() => {
            const circuitCond = resource.item.status.conditions?.find((c) => c.type === 'CircuitOpen');
            const circuitOpen = circuitCond?.status === 'True';
            const circuitHalfOpen = circuitCond?.status === 'False' && circuitCond.reason === 'CircuitHalfOpen';
            return (
              <>
                <div className="insp-sec">
                  <h3><span>Automation</span></h3>
                  <div className="kv">
                    <span className="k">Namespace</span>
                    <span className="v">{resource.item.namespace}</span>
                    <span className="k">Playbook</span>
                    <span className="v mono">{resource.item.spec.playbookRef?.name ?? 'inline'}</span>
                    <span className="k">Requested trust</span>
                    <span className="v"><TrustLabel level={resource.item.spec.trust ?? 'Observe'} /></span>
                    <span className="k">Effective trust</span>
                    <span className="v"><TrustLabel level={resource.item.status.trustDecision ?? resource.item.spec.trust ?? 'Observe'} /></span>
                    <span className="k">Model</span>
                    <span className="v">{resource.item.effectiveModel ?? 'Default'}</span>
                    <span className="k">State</span>
                    <span className="v">
                      {resource.item.spec.suspended ? <Badge tone="dim">Suspended</Badge> : <Ready ready={resource.item.status.ready} />}
                    </span>
                    {circuitOpen || circuitHalfOpen ? (
                      <>
                        <span className="k">Circuit breaker</span>
                        <span className="v">
                          {circuitOpen ? <Badge tone="fail">Open</Badge> : <Badge tone="warn">Half-open</Badge>}
                        </span>
                      </>
                    ) : null}
                    <span className="k">Last run</span>
                    <span className="v">
                      {resource.item.status.lastRunName ? (
                        <button
                          type="button"
                          className="link mono"
                          onClick={() => p.onOpenRun(resource.item.status.lastRunName!)}
                        >
                          {resource.item.status.lastRunName}
                        </button>
                      ) : (
                        <span className="muted">None</span>
                      )}
                    </span>
                  </div>
                  {circuitOpen && circuitCond?.message ? (
                    <div className="failure-block mt-3" role="alert">
                      <h3>Circuit breaker open</h3>
                      <p>{circuitCond.message}</p>
                    </div>
                  ) : null}
                  {circuitHalfOpen && circuitCond.message ? <p className="muted mt-3">{circuitCond.message}</p> : null}
                </div>

                <div className="sheet-actions">
                  <button type="button" className="btn" onClick={() => p.onViewPolicyRuns(resource.item.name)}>
                    View runs
                  </button>
                  {circuitOpen && !p.readOnly ? (
                    <button
                      type="button"
                      className="btn-danger btn-sm"
                      disabled={actionBusy}
                      onClick={async () => {
                        setActionBusy(true);
                        try {
                          await p.onResetCircuit(resource.item.namespace, resource.item.name);
                        } finally {
                          setActionBusy(false);
                        }
                      }}
                    >
                      {actionBusy ? 'Resetting circuit' : 'Reset circuit'}
                    </button>
                  ) : null}
                  {!p.readOnly ? (
                    confirmAction === 'run-now' ? (
                      <div className="foot-confirm-pair">
                        <button type="button" className="btn btn-sm-h" onClick={() => setConfirmAction(null)}>
                          Cancel
                        </button>
                        <button
                          type="button"
                          className="btn-primary btn-sm-h"
                          disabled={actionBusy}
                          onClick={async () => {
                            setActionBusy(true);
                            try {
                              await p.onTriggerAutomation(resource.item.namespace, resource.item.name);
                              setConfirmAction(null);
                            } finally {
                              setActionBusy(false);
                            }
                          }}
                        >
                          {actionBusy ? 'Starting' : 'Confirm run now'}
                        </button>
                      </div>
                    ) : (
                      <button type="button" className="btn-primary btn-sm-h" onClick={() => setConfirmAction('run-now')}>
                        Run now
                      </button>
                    )
                  ) : null}
                </div>
              </>
            );
          })() : null}

          {resource.kind === 'catalog' ? (
            <>
              <div className="lead-block">
                <p className="lead-title">{resource.item.title}</p>
                <p className="ink2 text-[12.5px] mt-1">{packDetail?.description || resource.item.description || 'No description provided.'}</p>
              </div>
              <div className="insp-sec mt-4">
                <h3>
                  <span>Pack details</span>
                  <Badge tone="dim">{categoryLabel(resource.item.category)}</Badge>
                </h3>
                <div className="kv">
                  <span className="k">ID</span>
                  <span className="v mono">{resource.item.id}</span>
                  <span className="k">Version</span>
                  <span className="v mono">{resource.item.version}</span>
                  <span className="k">Tier</span>
                  <span className="v">{resource.item.tier}</span>
                  <span className="k">Source</span>
                  <span className="v">{resource.item.source ?? 'embedded'}</span>
                  {resource.item.safety ? (
                    <>
                      <span className="k">Safety</span>
                      <span className="v">
                        Default {resource.item.safety.defaultTrust}, ceiling {resource.item.safety.ceiling}
                        {resource.item.safety.rollbackStrategy ? `, rollback ${resource.item.safety.rollbackStrategy}` : ''}
                      </span>
                    </>
                  ) : null}
                  {packDetail?.minFaberVersion ? (
                    <>
                      <span className="k">Min Faber</span>
                      <span className="v mono">{packDetail.minFaberVersion}</span>
                    </>
                  ) : null}
                  {packDetail?.digest ? (
                    <>
                      <span className="k">Digest</span>
                      <span className="v digest">
                        <span className="mono">{packDetail.digest.slice(0, 19)}</span>
                        <Copy text={packDetail.digest} label="pack digest" />
                      </span>
                    </>
                  ) : null}
                </div>
                {((packDetail?.tags && packDetail.tags.length > 0) || (resource.item.tags && resource.item.tags.length > 0)) ? (
                  <div className="pack-tags" aria-label="Pack tags">
                    {(packDetail?.tags?.length ? packDetail.tags : resource.item.tags ?? []).map((t) => (
                      <Badge key={t} tone="dim">{t}</Badge>
                    ))}
                  </div>
                ) : null}
              </div>

              {(() => {
                const ns = packNamespace.trim() || 'faber';
                const paramsList = packDetail?.parameters ?? [];
                const missingRequired = paramsList.filter((param) => param.required && !(packParams[param.name] ?? '').trim());
                const setFlags = paramsList
                  .map((param) => {
                    const val = (packParams[param.name] ?? '').trim();
                    return val ? ` --set ${param.name}=${val}` : '';
                  })
                  .join('');
                const installCmd = `faberctl catalog install ${resource.item.id}${ns !== 'faber' ? ` -n ${ns}` : ''}${setFlags}`;
                return (
                  <>
                    <div className="insp-sec mt-4">
                      <h3><span>Manifest parameters</span></h3>
                      <div className="param-grid">
                        <div className="param-field">
                          <label className="field-label" htmlFor="catalog-pack-namespace">
                            Namespace
                          </label>
                          <input
                            id="catalog-pack-namespace"
                            type="text"
                            className="text-input mono"
                            value={packNamespace}
                            onChange={(e) => {
                              setPackNamespace(e.target.value);
                              setRenderedYaml(null);
                            }}
                            placeholder="faber"
                          />
                        </div>
                        {paramsList.map((param) => {
                          const inputId = `catalog-param-${param.name}`;
                          return (
                            <div key={param.name} className="param-field">
                              <label className="field-label" htmlFor={inputId}>
                                <span className="mono">{param.name}</span>
                                {param.required ? <span className="param-req"> (required)</span> : null}
                              </label>
                              <input
                                id={inputId}
                                type="text"
                                className="text-input mono"
                                value={packParams[param.name] ?? ''}
                                onChange={(e) => {
                                  const nextVal = e.target.value;
                                  setPackParams((prev) => ({ ...prev, [param.name]: nextVal }));
                                  setRenderedYaml(null);
                                }}
                                placeholder={param.default || ''}
                              />
                              {param.description ? <p className="muted text-[11px]">{param.description}</p> : null}
                            </div>
                          );
                        })}
                      </div>
                    </div>

                    {packDetail?.requiredSecrets && packDetail.requiredSecrets.length > 0 ? (
                      <div className="insp-sec mt-4">
                        <h3><span>Required secrets</span></h3>
                        <ul className="secret-checklist">
                          {packDetail.requiredSecrets.map((sec) => {
                            const secCmd = `kubectl create secret generic ${sec} -n ${ns} --from-literal=token=<value>`;
                            return (
                              <li key={sec} className="secret-checklist-item">
                                <span className="mono">{sec}</span>
                                <div className="cmd-row">
                                  <code className="mono">{secCmd}</code>
                                  <Copy text={secCmd} label={`create secret ${sec} command`} />
                                </div>
                              </li>
                            );
                          })}
                        </ul>
                      </div>
                    ) : null}

                    <div className="insp-sec mt-4">
                      <h3><span>Install command</span></h3>
                      <div className="cmd-row">
                        <code className="mono">{installCmd}</code>
                        <Copy text={installCmd} label="install command" />
                      </div>
                    </div>

                    {packLoading ? <p className="muted text-[12px] mt-3" role="status">Loading pack schema</p> : null}
                    {packError ? (
                      <div className="failure-block mt-3" role="alert">
                        <p>Could not load pack schema: {packError}</p>
                        <button
                          type="button"
                          className="btn btn-sm mt-2"
                          onClick={() => setPackRetryKey((k) => k + 1)}
                        >
                          Retry
                        </button>
                      </div>
                    ) : null}

                    <div className="sheet-actions mt-4">
                      <button
                        type="button"
                        className="btn"
                        disabled={renderBusy || missingRequired.length > 0}
                        title={
                          missingRequired.length > 0
                            ? `Fill required parameters first: ${missingRequired.map((m) => m.name).join(', ')}`
                            : undefined
                        }
                        onClick={async () => {
                          const seq = ++renderSeqRef.current;
                          setRenderBusy(true);
                          setRenderError(null);
                          try {
                            const cleanParams: Record<string, string> = {};
                            for (const [k, v] of Object.entries(packParams)) {
                              const trimmed = v.trim();
                              if (trimmed !== '') cleanParams[k] = trimmed;
                            }
                            const res = await api.catalogRender({
                              category: resource.item.category,
                              name: resource.item.name,
                              namespace: ns,
                              params: Object.keys(cleanParams).length > 0 ? cleanParams : undefined,
                            });
                            if (renderSeqRef.current === seq) setRenderedYaml(res.yaml);
                          } catch (e) {
                            if (renderSeqRef.current === seq) setRenderError(describeAPIError(e).message);
                          } finally {
                            if (renderSeqRef.current === seq) setRenderBusy(false);
                          }
                        }}
                      >
                        {renderBusy ? 'Rendering' : 'Preview manifest YAML'}
                      </button>
                      {missingRequired.length > 0 ? (
                        <span className="muted text-[12px]">
                          Missing required: {missingRequired.map((m) => m.name).join(', ')}
                        </span>
                      ) : null}
                    </div>
                  </>
                );
              })()}
              {renderError ? (
                <div className="failure-block mt-3" role="alert">
                  <h3>Could not render manifest</h3>
                  <p>{renderError}</p>
                </div>
              ) : null}
              {renderedYaml ? (
                <div className="insp-sec mt-4">
                  <h3>
                    <span>Rendered YAML</span>
                    <Copy text={renderedYaml} label="rendered YAML" />
                  </h3>
                  <pre className="code-block mono">{renderedYaml}</pre>
                </div>
              ) : null}
            </>
          ) : null}

          {resource.kind === 'connectors' ? (
            <>
              <div className="insp-sec">
                <h3>
                  <span>Connector</span>
                  <Ready ready={resource.item.ready} />
                </h3>
                <div className="kv">
                  <span className="k">Namespace</span>
                  <span className="v">{resource.item.namespace}</span>
                  <span className="k">Type</span>
                  <span className="v">{resource.item.type}</span>
                  <span className="k">Default</span>
                  <span className="v">{resource.item.default ? 'Yes' : 'No'}</span>
                  <span className="k">Endpoint</span>
                  <span className="v mono">{resource.item.spec.url}</span>
                  <span className="k">Resolved host</span>
                  <span className="v mono">{resource.item.status.resolvedHost || 'Unknown'}</span>
                  <span className="k">Last checked</span>
                  <span className="v" title={absTime(resource.item.status.lastCheckedAt)}>
                    {ago(resource.item.status.lastCheckedAt, p.now)}
                  </span>
                  {resource.item.spec.capabilities?.length ? (
                    <>
                      <span className="k">Capabilities</span>
                      <span className="v">{resource.item.spec.capabilities.join(', ')}</span>
                    </>
                  ) : null}
                  {resource.item.spec.allowedTools?.length ? (
                    <>
                      <span className="k">Allowed tools</span>
                      <span className="v mono">{resource.item.spec.allowedTools.join(', ')}</span>
                    </>
                  ) : null}
                </div>
              </div>
              {resource.item.status.conditions?.length ? (
                <div className="insp-sec mt-4">
                  <h3><span>Conditions</span></h3>
                  {resource.item.status.conditions.map((c, idx) => (
                    <div key={idx} className={c.status === 'False' ? 'failure-block mt-2' : 'cond-box mt-2'}>
                      <div className="cond-head">
                        <strong>{c.type}</strong>
                        <Badge tone={c.status === 'True' ? 'ok' : 'fail'}>{c.reason || c.status}</Badge>
                      </div>
                      {c.message ? <p className="text-[12px] mt-1">{c.message}</p> : null}
                    </div>
                  ))}
                </div>
              ) : null}
            </>
          ) : null}

          {resource.kind === 'repositories' ? (
            <div className="insp-sec">
              <h3>
                <span>Repository</span>
                <Ready ready={resource.item.status.ready} />
              </h3>
              <div className="kv">
                <span className="k">Namespace</span>
                <span className="v">{resource.item.namespace}</span>
                <span className="k">Forge</span>
                <span className="v">{resource.item.forge.provider ?? 'Unknown'}</span>
                <span className="k">Web URL</span>
                <span className="v">
                  {(() => {
                    const webHref = safeHttpUrl(resource.item.forge.webUrl);
                    if (webHref) {
                      return (
                        <a className="link mono" href={webHref} target="_blank" rel="noopener noreferrer">
                          {resource.item.forge.webUrl}
                        </a>
                      );
                    }
                    return <span className="mono">{resource.item.forge.webUrl || resource.item.spec.url}</span>;
                  })()}
                </span>
                <span className="k">Validator</span>
                <span className="v mono">{resource.item.spec.validator?.image ?? 'Default'}</span>
                <span className="k">Head SHA</span>
                <span className="v mono">{resource.item.status.defaultBranchSha ?? 'None'}</span>
                <span className="k">Last synced</span>
                <span className="v" title={absTime(resource.item.status.lastSyncedAt)}>
                  {ago(resource.item.status.lastSyncedAt, p.now)}
                </span>
              </div>
            </div>
          ) : null}

          {resource.kind === 'trustpolicies' ? (
            <div className="insp-sec">
              <h3>
                <span>Trust policy</span>
                {resource.item.spec.killSwitch ? (
                  <Badge tone="fail">Kill switch on</Badge>
                ) : resource.item.status.freezeActive ? (
                  <Badge tone="warn">Freeze active</Badge>
                ) : (
                  <Badge tone="dim">Normal</Badge>
                )}
              </h3>
              <div className="kv">
                <span className="k">Namespace</span>
                <span className="v">{resource.item.namespace}</span>
                <span className="k">Default ceiling</span>
                <span className="v"><TrustLabel level={resource.item.spec.defaultCeiling ?? 'HITL'} /></span>
                <span className="k">Matched automations</span>
                <span className="v mono">{resource.item.status.matchedAutomations ?? 0}</span>
                <span className="k">Approvals needed</span>
                <span className="v mono">{resource.item.spec.approvers?.minVotes || 1}</span>
                {resource.item.spec.budgets?.maxActionsPerDay ? (
                  <>
                    <span className="k">Actions per day</span>
                    <span className="v mono">{resource.item.spec.budgets.maxActionsPerDay}</span>
                  </>
                ) : null}
                {resource.item.spec.budgets?.maxCostUsdPerDay ? (
                  <>
                    <span className="k">Spend per day</span>
                    <span className="v mono">{`$${resource.item.spec.budgets.maxCostUsdPerDay}`}</span>
                  </>
                ) : null}
              </div>
              <div className="insp-sec mt-4">
                <h3><span>Change freeze windows</span></h3>
                {resource.item.spec.changeFreeze?.length ? (
                  <div className="kv">
                    {resource.item.spec.changeFreeze.map((w, i) => (
                      <div key={`${w.name}-${i}`} className="contents">
                        <span className="k">{w.name}</span>
                        <span className="v">{formatFreezeWindow(w)}</span>
                      </div>
                    ))}
                  </div>
                ) : (
                  <p className="muted">None. Autonomy is never capped by schedule.</p>
                )}
              </div>
              <div className="insp-sec mt-4">
                <h3><span>Protected workloads</span></h3>
                {resource.item.spec.protectedWorkloads?.length ? (
                  resource.item.spec.protectedWorkloads.map((r, i) => (
                    <div key={`${r.name ?? ''}-${i}`} className="kv mt-2">
                      <span className="k">Rule</span>
                      <span className="v mono">{r.name || `rule ${i + 1}`}</span>
                      {protectedWorkloadScope(r).map((s) => (
                        <div key={s.k} className="contents">
                          <span className="k">{s.k}</span>
                          <span className="v">{s.v}</span>
                        </div>
                      ))}
                      <span className="k">Ceiling</span>
                      <span className="v"><TrustLabel level={r.ceiling || 'HITL'} /></span>
                      {r.reason ? (
                        <>
                          <span className="k">Reason</span>
                          <span className="v">{r.reason}</span>
                        </>
                      ) : null}
                    </div>
                  ))
                ) : (
                  <p className="muted">None</p>
                )}
              </div>
              {resource.item.spec.actionCeilings?.length ? (
                <div className="insp-sec mt-4">
                  <h3><span>Action ceilings</span></h3>
                  <div className="kv">
                    {resource.item.spec.actionCeilings.map((a, i) => (
                      <div key={i} className="contents">
                        <span className="k">{a.actionKind}</span>
                        <span className="v"><TrustLabel level={a.ceiling} /></span>
                      </div>
                    ))}
                  </div>
                </div>
              ) : null}
            </div>
          ) : null}

          {resource.kind === 'targetclusters' ? (
            <div className="insp-sec">
              <h3>
                <span>Target cluster</span>
                <Ready ready={resource.item.ready} />
              </h3>
              <div className="kv">
                <span className="k">Namespace</span>
                <span className="v">{resource.item.namespace}</span>
                <span className="k">Mode</span>
                <span className="v">{resource.item.mode}</span>
                <span className="k">Endpoint</span>
                <span className="v mono">{resource.item.endpoint || 'in-cluster'}</span>
                <span className="k">Kubernetes</span>
                <span className="v mono">{resource.item.kubernetesVersion ?? 'Unknown'}</span>
                <span className="k">Access</span>
                <span className="v">{resource.item.readOnly ? 'Read only' : 'Read and write'}</span>
                <span className="k">Last checked</span>
                <span className="v" title={absTime(resource.item.lastCheckedAt)}>
                  {ago(resource.item.lastCheckedAt, p.now)}
                </span>
              </div>
            </div>
          ) : null}

          {resource.kind === 'fleet' ? (
            <div className="insp-sec">
              <h3>
                <span>Spoke cluster</span>
                <Ready ready={resource.item.status === 'online'} yes="Online" no={resource.item.status} />
              </h3>
              <div className="kv">
                <span className="k">Cluster ID</span>
                <span className="v mono">{resource.item.clusterId}</span>
                <span className="k">Display name</span>
                <span className="v">{resource.item.displayName ?? resource.item.clusterId}</span>
                <span className="k">Region</span>
                <span className="v">{resource.item.region ?? 'None'}</span>
                <span className="k">Version</span>
                <span className="v mono">{resource.item.version ?? 'Unknown'}</span>
                <span className="k">Last heartbeat</span>
                <span className="v" title={absTime(resource.item.lastHeartbeatAt)}>
                  {ago(resource.item.lastHeartbeatAt, p.now)}
                </span>
              </div>
            </div>
          ) : null}

          {resource.kind === 'memory' ? (
            <>
              <div className="lead-block">
                <p className="lead-title">{resource.item.summary}</p>
              </div>
              <div className="insp-sec mt-4">
                <h3>
                  <span>Operational memory</span>
                  <Badge tone={resource.item.tier === 'gold' ? 'ok' : resource.item.tier === 'silver' ? 'blue' : 'warn'}>
                    {resource.item.tier.charAt(0).toUpperCase() + resource.item.tier.slice(1)}
                  </Badge>
                </h3>
                <div className="kv">
                  <span className="k">ID</span>
                  <span className="v mono">{resource.item.id}</span>
                  <span className="k">Tenant namespace</span>
                  <span className="v">{resource.item.tenantNamespace}</span>
                  <span className="k">Automation</span>
                  <span className="v">{resource.item.automationName || 'Global'}</span>
                  <span className="k">Source</span>
                  <span className="v">{resource.item.source}</span>
                  <span className="k">Reinforcements</span>
                  <span className="v mono">{resource.item.reinforcementCount}</span>
                  <span className="k">Verified run</span>
                  <span className="v">
                    {resource.item.verifiedRunId ? (
                      <button type="button" className="link mono" onClick={() => p.onOpenRun(resource.item.verifiedRunId!)}>
                        {resource.item.verifiedRunId}
                      </button>
                    ) : (
                      <span className="muted">None</span>
                    )}
                  </span>
                  <span className="k">Updated</span>
                  <span className="v" title={absTime(resource.item.updatedAt)}>
                    {ago(resource.item.updatedAt, p.now)}
                  </span>
                </div>
              </div>
              <div className="insp-sec mt-4">
                <h3><span>Content</span></h3>
                <div className="content-box">{resource.item.content}</div>
              </div>
              {!p.readOnly ? (
                <div className="sheet-actions mt-4">
                  {resource.item.tier !== 'gold' ? (
                    confirmAction === 'promote' ? (
                      <div className="foot-confirm-pair">
                        <button type="button" className="btn btn-sm-h" disabled={actionBusy} onClick={() => setConfirmAction(null)}>Cancel</button>
                        <button
                          type="button"
                          className="btn-primary btn-sm-h"
                          disabled={actionBusy}
                          onClick={async () => {
                            setActionBusy(true);
                            try {
                              await p.onPromoteMemory(resource.item.id);
                              setConfirmAction(null);
                            } finally {
                              setActionBusy(false);
                            }
                          }}
                        >
                          {actionBusy ? 'Promoting' : 'Confirm promote'}
                        </button>
                      </div>
                    ) : (
                      <button type="button" className="btn" onClick={() => setConfirmAction('promote')}>
                        Promote to gold
                      </button>
                    )
                  ) : null}
                  {confirmAction === 'delete' ? (
                    <div className="foot-confirm-pair">
                      <button type="button" className="btn btn-sm-h" disabled={actionBusy} onClick={() => setConfirmAction(null)}>Cancel</button>
                      <button
                        type="button"
                        className="btn-danger-solid btn-sm-h"
                        disabled={actionBusy}
                        onClick={async () => {
                          setActionBusy(true);
                          try {
                            await p.onDeleteMemory(resource.item.id);
                            setConfirmAction(null);
                          } finally {
                            setActionBusy(false);
                          }
                        }}
                      >
                        {actionBusy ? 'Deleting' : 'Confirm delete'}
                      </button>
                    </div>
                  ) : (
                    <button type="button" className="btn-danger btn-sm" onClick={() => setConfirmAction('delete')}>
                      Delete
                    </button>
                  )}
                </div>
              ) : null}
            </>
          ) : null}

          {resource.kind === 'audit' ? (
            <>
              <div className="insp-sec">
                <h3>
                  <span>Audit record</span>
                  {resource.item.outcome ? (
                    <Badge
                      tone={
                        ['passed', 'verified', 'merged', 'approved', 'gold', 'resumed', 'started'].includes(resource.item.outcome)
                          ? 'ok'
                          : ['failed', 'denied'].includes(resource.item.outcome)
                            ? 'fail'
                            : ['pending', 'paused'].includes(resource.item.outcome)
                              ? 'warn'
                              : 'dim'
                      }
                    >
                      {resource.item.outcome}
                    </Badge>
                  ) : null}
                </h3>
                <div className="kv">
                  <span className="k">Time</span>
                  <span className="v">{absTime(resource.item.timestamp)} ({ago(resource.item.timestamp, p.now)})</span>
                  <span className="k">Event</span>
                  <span className="v mono">{resource.item.eventType}</span>
                  <span className="k">Actor</span>
                  <span className="v">{resource.item.actor || 'System'}</span>
                  {resource.item.namespace ? (
                    <>
                      <span className="k">Namespace</span>
                      <span className="v">{resource.item.namespace}</span>
                    </>
                  ) : null}
                  {resource.item.policy ? (
                    <>
                      <span className="k">Automation</span>
                      <span className="v">{resource.item.policy}</span>
                    </>
                  ) : null}
                  {resource.item.runId ? (
                    <>
                      <span className="k">Run</span>
                      <span className="v">
                        <button type="button" className="link mono" onClick={() => p.onOpenRun(resource.item.runId!)}>
                          {resource.item.runId}
                        </button>
                      </span>
                    </>
                  ) : null}
                  {resource.item.reason ? (
                    <>
                      <span className="k">Reason</span>
                      <span className="v">{resource.item.reason}</span>
                    </>
                  ) : null}
                  {resource.item.commitSha ? (
                    <>
                      <span className="k">Commit</span>
                      <span className="v mono">{resource.item.commitSha}</span>
                    </>
                  ) : null}
                  {resource.item.prUrl ? (() => {
                    const prHref = safeHttpUrl(resource.item.prUrl);
                    const prLabel = `${host(resource.item.prUrl)}${safeUrlPath(resource.item.prUrl)}`;
                    return (
                      <>
                        <span className="k">Pull request</span>
                        <span className="v">
                          {prHref ? (
                            <a className="link" href={prHref} target="_blank" rel="noopener noreferrer">
                              {prLabel}
                            </a>
                          ) : (
                            <span className="mono">{resource.item.prUrl}</span>
                          )}
                        </span>
                      </>
                    );
                  })() : null}
                  {resource.item.costUsd !== undefined && resource.item.costUsd > 0 ? (
                    <>
                      <span className="k">Cost</span>
                      <span className="v mono">{usd(resource.item.costUsd)}</span>
                    </>
                  ) : null}
                </div>
              </div>
              {resource.item.details && Object.keys(resource.item.details).length > 0 ? (
                <div className="insp-sec mt-4">
                  <h3><span>Details</span></h3>
                  <div className="kv">
                    {Object.entries(resource.item.details).map(([k, v]) => (
                      <div key={k} className="contents">
                        <span className="k">{k}</span>
                        <span className="v mono">{typeof v === 'string' ? v : JSON.stringify(v)}</span>
                      </div>
                    ))}
                  </div>
                </div>
              ) : null}
            </>
          ) : null}

          {resource.kind === 'upgrade-observation' ? (() => {
            const obs = resource.item;
            const [soakLabel, soakTone] = soakStatusMeta(obs.soakStatus);
            const [healthLabel, healthTone] = clusterHealthMeta(obs.clusterHealth);
            const triggerCmd = `faberctl upgrades trigger --package ${obs.packageName} --version ${obs.version} --repo ${obs.repo}`;
            const quarantineCmd = `faberctl upgrades quarantine --package ${obs.packageName} --version ${obs.version} --repo ${obs.repo}`;
            return (
              <>
                <div className="insp-sec">
                  <h3>
                    <span>Package update</span>
                    <Badge tone={soakTone}>{soakLabel}</Badge>
                  </h3>
                  <div className="kv">
                    <span className="k">Package</span>
                    <span className="v mono">{obs.packageName}</span>
                    <span className="k">Version</span>
                    <span className="v mono">
                      {obs.currentVersion ? `${obs.currentVersion} -> ${obs.version}` : obs.version}
                    </span>
                    <span className="k">Update type</span>
                    <span className="v">
                      <Badge tone={updateTypeTone(obs.updateType)}>{obs.updateType || 'unknown'}</Badge>
                    </span>
                    <span className="k">Repository</span>
                    <span className="v mono">{obs.repo}</span>
                    <span className="k">Manager</span>
                    <span className="v">{obs.manager}</span>
                    <span className="k">Namespace</span>
                    <span className="v">{obs.tenantNamespace}</span>
                    {obs.automationName ? (
                      <>
                        <span className="k">Automation</span>
                        <span className="v mono">{obs.automationName}</span>
                      </>
                    ) : null}
                    {obs.digest ? (
                      <>
                        <span className="k">Digest</span>
                        <span className="v digest">
                          <span className="mono">{shortDigest(obs.digest)}</span>
                          <Copy text={obs.digest} label="package digest" />
                        </span>
                      </>
                    ) : null}
                  </div>
                </div>

                <div className="insp-sec mt-4">
                  <h3>
                    <span>Soak and pre-flight</span>
                    <Badge tone={healthTone}>{healthLabel}</Badge>
                  </h3>
                  <div className="kv">
                    <span className="k">Soak status</span>
                    <span className="v">
                      {soakLabel}
                      {obs.soakStatus === 'soaking'
                        ? ` (${formatSoakRemaining(obs.soakRemainingSeconds, obs.soakReadyAt, p.now)})`
                        : ''}
                    </span>
                    {obs.soakReadyAt ? (
                      <>
                        <span className="k">Soak ready</span>
                        <span className="v">{absTime(obs.soakReadyAt)}</span>
                      </>
                    ) : null}
                    <span className="k">First seen</span>
                    <span className="v">{absTime(obs.firstSeenAt)} ({ago(obs.firstSeenAt, p.now)})</span>
                    {obs.releasePublishedAt ? (
                      <>
                        <span className="k">Published</span>
                        <span className="v">{absTime(obs.releasePublishedAt)} ({ago(obs.releasePublishedAt, p.now)})</span>
                      </>
                    ) : null}
                    <span className="k">External exposure</span>
                    <span className="v">
                      {obs.externallyExposed ? <Badge tone="warn">Externally exposed</Badge> : 'Internal only'}
                    </span>
                    {obs.bypassSoak ? (
                      <>
                        <span className="k">Soak bypass</span>
                        <span className="v">{obs.bypassSoakReason || 'Bypassed'}</span>
                      </>
                    ) : null}
                    {obs.preflightReason ? (
                      <>
                        <span className="k">Defer reason</span>
                        <span className="v">{obs.preflightReason}</span>
                      </>
                    ) : null}
                  </div>
                </div>

                {obs.activeCves && obs.activeCves.length > 0 ? (
                  <div className="insp-sec mt-4">
                    <h3>
                      <span>Active CVEs</span>
                      <Badge tone="fail">{obs.activeCves.length}</Badge>
                    </h3>
                    <div className="upg-cve-list">
                      {obs.activeCves.map((cve) => (
                        <span key={cve} className="badge b-fail mono">{cve}</span>
                      ))}
                    </div>
                  </div>
                ) : null}

                <div className="insp-sec mt-4">
                  <h3><span>Actions</span></h3>
                  {p.readOnly ? (
                    <>
                      <p className="ink2 text-[12px] mb-2">
                        Proba is in read-only mode. Run upgrade actions from the CLI instead.
                      </p>
                      <div className="upg-cmd-stack">
                        <div className="cmd-row">
                          <code className="mono">{triggerCmd}</code>
                          <Copy text={triggerCmd} label="trigger command" />
                        </div>
                        <div className="cmd-row">
                          <code className="mono">{quarantineCmd}</code>
                          <Copy text={quarantineCmd} label="quarantine command" />
                        </div>
                      </div>
                    </>
                  ) : (
                    <div className="sheet-actions">
                      <button
                        type="button"
                        className="btn-primary btn-sm-h"
                        disabled={actionBusy}
                        onClick={async () => {
                          setActionBusy(true);
                          try {
                            await p.onTriggerUpgrade(obs);
                          } finally {
                            setActionBusy(false);
                          }
                        }}
                      >
                        {actionBusy ? 'Triggering' : 'Trigger now'}
                      </button>
                      <button
                        type="button"
                        className="btn"
                        disabled={actionBusy || resource.quarantined}
                        onClick={() => p.onOpenQuarantineDialog(obs)}
                      >
                        {resource.quarantined ? 'Already quarantined' : 'Quarantine'}
                      </button>
                    </div>
                  )}
                </div>
              </>
            );
          })() : null}

          {resource.kind === 'upgrade-quarantine' ? (() => {
            const q = resource.item;
            const unqCmd = `faberctl upgrades unquarantine ${q.id}`;
            return (
              <>
                <div className="insp-sec">
                  <h3>
                    <span>Quarantined version</span>
                    <Badge tone="warn">Blocked</Badge>
                  </h3>
                  <div className="kv">
                    <span className="k">ID</span>
                    <span className="v mono">{q.id}</span>
                    <span className="k">Package</span>
                    <span className="v mono">{q.packageName}</span>
                    <span className="k">Version</span>
                    <span className="v mono">{q.version}</span>
                    <span className="k">Repository</span>
                    <span className="v mono">{q.repo}</span>
                    <span className="k">Namespace</span>
                    <span className="v">{q.tenantNamespace}</span>
                    <span className="k">Created</span>
                    <span className="v">{absTime(q.createdAt)} ({ago(q.createdAt, p.now)})</span>
                    <span className="k">Expires</span>
                    <span className="v">
                      {q.expiresAt ? `${absTime(q.expiresAt)} (${formatQuarantineExpiry(q.expiresAt, p.now)})` : 'No expiry'}
                    </span>
                    {q.runId ? (
                      <>
                        <span className="k">Source run</span>
                        <span className="v">
                          <button type="button" className="link mono" onClick={() => p.onOpenRun(q.runId!)}>
                            {q.runId}
                          </button>
                        </span>
                      </>
                    ) : null}
                  </div>
                </div>

                <div className="insp-sec mt-4">
                  <h3><span>Reason</span></h3>
                  <div className="content-box">{q.reason || 'No reason recorded.'}</div>
                </div>

                <div className="insp-sec mt-4">
                  <h3><span>Actions</span></h3>
                  {p.readOnly ? (
                    <>
                      <p className="ink2 text-[12px] mb-2">
                        Proba is in read-only mode. Remove this quarantine from the CLI instead.
                      </p>
                      <div className="cmd-row">
                        <code className="mono">{unqCmd}</code>
                        <Copy text={unqCmd} label="unquarantine command" />
                      </div>
                    </>
                  ) : (
                    <div className="sheet-actions">
                      <button
                        type="button"
                        className="btn-danger btn-sm"
                        disabled={actionBusy}
                        onClick={async () => {
                          setActionBusy(true);
                          try {
                            await p.onUnquarantineUpgrade(q);
                          } finally {
                            setActionBusy(false);
                          }
                        }}
                      >
                        {actionBusy ? 'Removing' : 'Unquarantine'}
                      </button>
                    </div>
                  )}
                </div>
              </>
            );
          })() : null}

          {relatedRuns.length > 0 ? (
            <div className="insp-sec mt-5">
              <h3><span>Recent runs</span></h3>
              <ul className="related-runs">
                {relatedRuns.map((r) => (
                  <li key={r.id}>
                    <button type="button" className="related-run-btn" onClick={() => p.onOpenRun(r.id)}>
                      <span className="mono">{r.name}</span>
                      <PhaseBadge phase={r.phase} />
                      <span className="muted text-[11.5px]">{ago(r.startedAt, p.now)}</span>
                    </button>
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
        </div>
      </div>
    </section>
  );
}
