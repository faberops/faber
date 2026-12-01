import { useEffect, useState, type ReactNode } from 'react';
import { api } from '../api';
import { ago, host, usd } from '../format';
import { Badge, Ready } from '../components/Badge';
import type { Automation, CatalogEntry, Connector, Repository, TrustPolicy } from '../types';

interface Column<T> {
  head: string;
  num?: boolean;
  cell: (row: T) => ReactNode;
}

type Load<T> = { state: 'loading' } | { state: 'error'; error: string } | { state: 'ok'; data: T };

const items = <T,>(p: Promise<{ items: T[] }>) => p.then((r) => r.items ?? []);

// One loader per view. Results are cached so the first paint of a deep link
// already holds its rows and nothing below the table moves when they arrive.
export const loaders = {
  automations: () => items<Automation>(api.automations()),
  scorecard: () => api.scorecard(),
  catalog: () => items<CatalogEntry>(api.catalog()),
  connectors: () => items<Connector>(api.connectors()),
  repositories: () => items<Repository>(api.repositories()),
  trustpolicies: () => items<TrustPolicy>(api.trustPolicies()),
  targetclusters: () => api.clusters(),
  fleet: () => api.fleetClusters(),
};
type LoaderKey = keyof typeof loaders;
type Loaded<K extends LoaderKey> = Awaited<ReturnType<(typeof loaders)[K]>>;

const cache = new Map<LoaderKey, Load<unknown>>();

function settle<K extends LoaderKey>(key: K): Promise<Load<Loaded<K>>> {
  return (loaders[key]() as Promise<Loaded<K>>).then(
    (data) => ({ state: 'ok', data }) as const,
    (e: unknown) => ({ state: 'error', error: e instanceof Error ? e.message : String(e) }) as const,
  );
}

/** Loads a view's data into the cache. Used before the first render. */
export async function preload(key: string): Promise<void> {
  if (!(key in loaders)) return;
  const k = key as LoaderKey;
  cache.set(k, await settle(k));
}

function useLoad<K extends LoaderKey>(key: K): Load<Loaded<K>> {
  const [s, set] = useState<Load<Loaded<K>>>(() => (cache.get(key) as Load<Loaded<K>> | undefined) ?? { state: 'loading' });
  useEffect(() => {
    let live = true;
    void settle(key).then((next) => {
      cache.set(key, next);
      if (live) set(next);
    });
    return () => {
      live = false;
    };
  }, [key]);
  return s;
}

function Table<T>(props: { rows: T[]; cols: Column<T>[]; rowKey: (r: T) => string; label: string }) {
  return (
    <div className="table-wrap">
      <table className="tbl" aria-label={props.label}>
        <thead>
          <tr>
            {props.cols.map((c) => (
              <th key={c.head} className={c.num ? 'num' : undefined} scope="col">
                {c.head}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {props.rows.map((r) => (
            <tr key={props.rowKey(r)}>
              {props.cols.map((c) => (
                <td key={c.head} className={c.num ? 'num' : undefined}>
                  {c.cell(r)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Body<T>(props: { load: Load<T[]>; empty: ReactNode; children: (rows: T[]) => ReactNode }) {
  if (props.load.state === 'loading') return <div className="empty">Loading</div>;
  if (props.load.state === 'error')
    return (
      <div className="empty">
        <strong>Could not load this view</strong>
        {props.load.error}
      </div>
    );
  if (props.load.data.length === 0) return <div className="empty">{props.empty}</div>;
  return <>{props.children(props.load.data)}</>;
}

const nsName = (r: { namespace: string; name: string }) => `${r.namespace}/${r.name}`;

export function AutomationsView() {
  const load = useLoad('automations');
  return (
    <Body
      load={load}
      empty={
        <>
          <strong>No Automations yet</strong>
          Install one from the Catalog view or run <span className="mono">faberctl catalog install</span>.
        </>
      }
    >
      {(rows) => (
        <Table
          label="Automations"
          rows={rows}
          rowKey={nsName}
          cols={[
            { head: 'Automation', cell: (r) => <span className="mono">{r.name}</span> },
            { head: 'Namespace', cell: (r) => <span className="mono ink2">{r.namespace}</span> },
            { head: 'Playbook', cell: (r) => <span className="mono ink2">{r.spec.playbookRef?.name ?? 'inline'}</span> },
            { head: 'Trust', cell: (r) => <span className="mono">{r.status.trustDecision ?? r.spec.trust ?? 'Observe'}</span> },
            { head: 'Model', cell: (r) => <span className="mono ink2">{r.effectiveModel ?? 'default'}</span> },
            { head: 'State', cell: (r) => (r.spec.suspended ? <Badge tone="dim">Suspended</Badge> : <Ready ready={r.status.ready} />) },
            { head: 'Last run', cell: (r) => <span className="mono ink2">{r.status.lastRunName ?? 'none'}</span> },
          ]}
        />
      )}
    </Body>
  );
}

function downloadBlob(filename: string, content: string, mime: string) {
  const blob = new Blob([content], { type: mime });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

export function ScorecardView() {
  const initial = useLoad('scorecard');
  const [days, setDays] = useState<number>(7);
  const [customLoad, setCustomLoad] = useState<Load<Loaded<'scorecard'>> | null>(null);
  const [exportErr, setExportErr] = useState<string | null>(null);

  const s = days === 7 && customLoad === null ? initial : (customLoad ?? initial);

  function selectWindow(nextDays: number) {
    setDays(nextDays);
    setExportErr(null);
    if (nextDays === 7) {
      setCustomLoad(null);
      return;
    }
    setCustomLoad({ state: 'loading' });
    void api.scorecard(nextDays).then(
      (data) => setCustomLoad({ state: 'ok', data }),
      (e: unknown) => setCustomLoad({ state: 'error', error: e instanceof Error ? e.message : String(e) }),
    );
  }

  async function handleExportMarkdown() {
    setExportErr(null);
    try {
      const md = await api.scorecardMarkdown(days);
      downloadBlob(`faber-scorecard-${days}d.md`, md, 'text/markdown;charset=utf-8');
    } catch (e: unknown) {
      setExportErr(e instanceof Error ? e.message : String(e));
    }
  }

  function handleExportJSON(card: Loaded<'scorecard'>) {
    setExportErr(null);
    downloadBlob(`faber-scorecard-${card.windowDays}d.json`, JSON.stringify(card, null, 2) + '\n', 'application/json;charset=utf-8');
  }

  if (s.state === 'loading') return <div className="empty">Loading</div>;
  if (s.state === 'error')
    return (
      <div className="empty">
        <strong>Could not load this view</strong>
        {s.error}
      </div>
    );
  const card = s.data;
  const precisionPct = card.verifiedRuns > 0 ? `${(card.verifiedPrecision * 100).toFixed(1)}%` : 'n/a';
  const precisionSub =
    card.verifiedRuns > 0
      ? `${card.verifiedOutcomes} of ${card.verifiedRuns} verified outcomes`
      : 'no verified runs yet';
  const ttbVal = card.medianTimeToBriefSeconds > 0 ? `${card.medianTimeToBriefSeconds.toFixed(1)}s` : 'n/a';
  const humanBaseline = card.humanAckBaselineSeconds > 0 ? card.humanAckBaselineSeconds : 900;
  const ttbSub =
    card.medianTimeToBriefSeconds > 0
      ? `${card.timeSavedVsHumanSeconds.toFixed(0)}s faster than ${Math.round(humanBaseline / 60)}m human ack`
      : `baseline ${Math.round(humanBaseline / 60)}m human ack`;
  const skipPct = `${(card.preCheckSkipRate * 100).toFixed(1)}%`;
  const spend = card.modelSpendUsd || card.totalCostUsd;
  const saasRate = card.saasBenchmarkPerRunUsd > 0 ? card.saasBenchmarkPerRunUsd : 4;

  return (
    <>
      <div className="view-toolbar" aria-label="Scorecard controls">
        <div className="seg" role="group" aria-label="Scorecard window">
          {[7, 30].map((w) => (
            <button key={w} type="button" aria-pressed={days === w} onClick={() => selectWindow(w)}>
              {w}d window
            </button>
          ))}
        </div>
        <div className="view-toolbar-actions">
          {exportErr && <span className="ink2">{exportErr}</span>}
          <button type="button" className="btn-secondary" onClick={() => void handleExportMarkdown()}>
            Export Markdown
          </button>
          <button type="button" className="btn-secondary" onClick={() => handleExportJSON(card)}>
            Export JSON
          </button>
        </div>
      </div>

      <div className="metrics" aria-label="Scorecard precision and speed summary">
        <div className="metric">
          <div className="l">Verified precision</div>
          <div className="v mono">{precisionPct}</div>
          <div className="s">{precisionSub}</div>
        </div>
        <div className="metric">
          <div className="l">Median time to brief</div>
          <div className="v mono">{ttbVal}</div>
          <div className="s">{ttbSub}</div>
        </div>
        <div className="metric">
          <div className="l">Pre-check skip rate</div>
          <div className="v mono">{skipPct}</div>
          <div className="s">{card.preCheckSkippedTriggers} of {card.totalRuns} skipped at $0</div>
        </div>
        <div className="metric">
          <div className="l">Savings vs SaaS</div>
          <div className="v mono">{usd(card.estimatedSavingsUsd)}</div>
          <div className="s">vs ${saasRate.toFixed(2)}/run benchmark</div>
        </div>
      </div>

      <div className="metrics" aria-label="Shadow scorecard volume and spend">
        <div className="metric">
          <div className="l">Model spend</div>
          <div className="v mono">{usd(spend)}</div>
          <div className="s">{usd(card.costPerRunUsd)} per run</div>
        </div>
        <div className="metric">
          <div className="l">Total runs</div>
          <div className="v mono">{card.totalRuns}</div>
          <div className="s">in {card.windowDays} days</div>
        </div>
        <div className="metric">
          <div className="l">Shadow runs</div>
          <div className="v mono">{card.shadowRuns}</div>
          <div className="s">{card.byPolicy.length} automations in shadow</div>
        </div>
        <div className="metric">
          <div className="l">Proposed actions</div>
          <div className="v mono">{card.proposedActions}</div>
          <div className="s">not executed, Observe trust</div>
        </div>
      </div>

      {card.byPolicy.length === 0 ? (
        <div className="empty">
          <strong>No shadow runs in this window</strong>
          Set an Automation to Observe trust to see what it would have done before you raise its ceiling.
        </div>
      ) : (
        <Table
          label="Shadow scorecard by Automation"
          rows={card.byPolicy}
          rowKey={(r) => `${r.namespace}/${r.policyName}`}
          cols={[
            { head: 'Automation', cell: (r) => <span className="mono">{r.policyName}</span> },
            { head: 'Namespace', cell: (r) => <span className="mono ink2">{r.namespace}</span> },
            { head: 'Shadow runs', num: true, cell: (r) => <span className="mono">{r.runs}</span> },
            { head: 'Proposed actions', num: true, cell: (r) => <span className="mono">{r.proposedActions}</span> },
            { head: 'Cost', num: true, cell: (r) => <span className="mono">{usd(r.costUsd)}</span> },
          ]}
        />
      )}
    </>
  );
}

const CATALOG_CATEGORIES = [
  { id: 'all', label: 'All' },
  { id: 'playbooks', label: 'Playbooks' },
  { id: 'connectors', label: 'Connectors' },
  { id: 'signatures', label: 'Signatures' },
  { id: 'validators', label: 'Validators' },
] as const;

function catalogDetailSummary(r: CatalogEntry): string {
  switch (r.category) {
    case 'playbooks': {
      const ceiling = r.safety?.ceiling ?? r.defaultTrustMode ?? 'Observe';
      const defTrust = r.safety?.defaultTrust ?? r.defaultTrustMode ?? 'Observe';
      return `${defTrust} default, ${ceiling} ceiling`;
    }
    case 'connectors':
      return r.connectorType
        ? `${r.connectorType}${r.priority ? ` (${r.priority})` : ''}`
        : (r.capabilities ?? []).join(', ') || 'connector';
    case 'signatures':
      return (r.signatureSources ?? []).join(', ') || 'signature';
    case 'validators':
      return r.validatorVariant ? `variant ${r.validatorVariant}` : 'validator';
    default:
      return r.defaultTrustMode ?? 'Observe';
  }
}

export function CatalogView() {
  const load = useLoad('catalog');
  const [category, setCategory] = useState<string>('all');

  return (
    <Body load={load} empty={<strong>The catalog is empty</strong>}>
      {(rows) => {
        const counts: Record<string, number> = { all: rows.length, playbooks: 0, connectors: 0, signatures: 0, validators: 0 };
        for (const r of rows) {
          counts[r.category] = (counts[r.category] ?? 0) + 1;
        }
        const filtered = category === 'all' ? rows : rows.filter((r) => r.category === category);
        return (
          <>
            <div className="view-toolbar" aria-label="Catalog category filter">
              <div className="seg" role="group" aria-label="Catalog categories">
                {CATALOG_CATEGORIES.map((c) => (
                  <button
                    key={c.id}
                    type="button"
                    aria-pressed={category === c.id}
                    onClick={() => setCategory(c.id)}
                  >
                    {c.label} ({counts[c.id] ?? 0})
                  </button>
                ))}
              </div>
              <span className="mono ink2">Catalog v2</span>
            </div>
            {filtered.length === 0 ? (
              <div className="empty">No packs in this category.</div>
            ) : (
              <Table
                label="Catalog packs"
                rows={filtered}
                rowKey={(r) => r.id}
                cols={[
                  { head: 'Pack', cell: (r) => <span className="mono">{r.id}</span> },
                  { head: 'Category', cell: (r) => <Badge tone="dim">{r.category}</Badge> },
                  { head: 'Title', cell: (r) => r.title },
                  { head: 'Tier', cell: (r) => <span className="mono ink2">{r.tier}</span> },
                  { head: 'Contract', cell: (r) => <span className="mono ink2">{catalogDetailSummary(r)}</span> },
                  { head: 'Version', cell: (r) => <span className="mono ink2">{r.version}</span> },
                  { head: 'Source', cell: (r) => <span className="ink2">{r.source ?? 'embedded'}</span> },
                ]}
              />
            )}
          </>
        );
      }}
    </Body>
  );
}

export function ConnectorsView() {
  const load = useLoad('connectors');
  return (
    <Body
      load={load}
      empty={
        <>
          <strong>No Connectors declared</strong>
          Runs cannot reach a model or a forge until you create an <span className="mono">fconn</span>.
        </>
      }
    >
      {(rows) => (
        <Table
          label="Connectors"
          rows={rows}
          rowKey={nsName}
          cols={[
            { head: 'Connector', cell: (r) => <span className="mono">{`fconn/${r.name}`}</span> },
            { head: 'Type', cell: (r) => <span className="mono ink2">{r.type}</span> },
            { head: 'Egress host', cell: (r) => <span className="mono ink2">{r.status.resolvedHost ?? host(r.spec.url)}</span> },
            { head: 'Default', cell: (r) => (r.default ? 'Yes' : <span className="muted">No</span>) },
            { head: 'State', cell: (r) => <Ready ready={r.ready} /> },
            { head: 'Checked', cell: (r) => <span className="ink2">{ago(r.status.lastCheckedAt)}</span> },
          ]}
        />
      )}
    </Body>
  );
}

export function RepositoriesView() {
  const load = useLoad('repositories');
  return (
    <Body load={load} empty={<strong>No Repositories declared</strong>}>
      {(rows) => (
        <Table
          label="Repositories"
          rows={rows}
          rowKey={nsName}
          cols={[
            { head: 'Repository', cell: (r) => <span className="mono">{r.name}</span> },
            { head: 'Forge', cell: (r) => <span className="ink2">{r.forge.provider ?? 'unknown'}</span> },
            {
              head: 'URL',
              cell: (r) =>
                r.forge.webUrl ? (
                  <a className="link mono" href={r.forge.webUrl} target="_blank" rel="noreferrer">
                    {host(r.forge.webUrl)}
                    {new URL(r.forge.webUrl).pathname}
                  </a>
                ) : (
                  <span className="mono ink2">{r.spec.url}</span>
                ),
            },
            { head: 'Validator', cell: (r) => <span className="mono ink2">{r.spec.validator?.image ?? 'default'}</span> },
            { head: 'Head', cell: (r) => <span className="mono ink2">{r.status.defaultBranchSha?.slice(0, 7) ?? 'none'}</span> },
            { head: 'State', cell: (r) => <Ready ready={r.status.ready} /> },
            { head: 'Synced', cell: (r) => <span className="ink2">{ago(r.status.lastSyncedAt)}</span> },
          ]}
        />
      )}
    </Body>
  );
}

export function TrustPoliciesView() {
  const load = useLoad('trustpolicies');
  return (
    <Body
      load={load}
      empty={
        <>
          <strong>No TrustPolicies</strong>
          Without one every Automation is capped at its own trust setting.
        </>
      }
    >
      {(rows) => (
        <Table
          label="TrustPolicies"
          rows={rows}
          rowKey={nsName}
          cols={[
            { head: 'TrustPolicy', cell: (r) => <span className="mono">{`ftp/${r.name}`}</span> },
            { head: 'Namespace', cell: (r) => <span className="mono ink2">{r.namespace}</span> },
            { head: 'Default ceiling', cell: (r) => <span className="mono">{r.spec.defaultCeiling ?? 'HITL'}</span> },
            {
              head: 'Action ceilings',
              cell: (r) => (
                <span className="mono ink2">
                  {(r.spec.actionCeilings ?? []).map((a) => `${a.actionKind} ${a.ceiling}`).join(', ') || 'none'}
                </span>
              ),
            },
            { head: 'Protected', num: true, cell: (r) => <span className="mono">{r.spec.protectedWorkloads?.length ?? 0}</span> },
            { head: 'Matched', num: true, cell: (r) => <span className="mono">{r.status.matchedAutomations ?? 0}</span> },
            { head: 'Freeze', cell: (r) => (r.status.freezeActive ? <Badge tone="warn">Active</Badge> : <span className="muted">Off</span>) },
          ]}
        />
      )}
    </Body>
  );
}

export function TargetClustersView() {
  const load = useLoad('targetclusters');
  return (
    <Body
      load={load}
      empty={
        <>
          <strong>Only the local cluster</strong>
          Declare a TargetCluster to let Automations act on another cluster.
        </>
      }
    >
      {(rows) => (
        <Table
          label="TargetClusters"
          rows={rows}
          rowKey={nsName}
          cols={[
            { head: 'TargetCluster', cell: (r) => <span className="mono">{r.name}</span> },
            { head: 'Mode', cell: (r) => <span className="ink2">{r.mode}</span> },
            { head: 'Endpoint', cell: (r) => <span className="mono ink2">{host(r.endpoint) || 'in-cluster'}</span> },
            { head: 'Kubernetes', cell: (r) => <span className="mono ink2">{r.kubernetesVersion ?? 'unknown'}</span> },
            { head: 'Access', cell: (r) => (r.readOnly ? 'Read only' : 'Read and write') },
            { head: 'State', cell: (r) => <Ready ready={r.ready} /> },
            { head: 'Checked', cell: (r) => <span className="ink2">{ago(r.lastCheckedAt)}</span> },
          ]}
        />
      )}
    </Body>
  );
}

export function FleetView() {
  const load = useLoad('fleet');
  return (
    <Body
      load={load}
      empty={
        <>
          <strong>No spoke clusters</strong>
          Fleet lists spokes when this controller runs with <span className="mono">fleet.role=hub</span>.
        </>
      }
    >
      {(rows) => (
        <Table
          label="Fleet clusters"
          rows={rows}
          rowKey={(r) => r.clusterId}
          cols={[
            { head: 'Cluster', cell: (r) => <span className="mono">{r.clusterId}</span> },
            { head: 'Name', cell: (r) => r.displayName ?? r.clusterId },
            { head: 'Region', cell: (r) => <span className="mono ink2">{r.region ?? 'none'}</span> },
            { head: 'Version', cell: (r) => <span className="mono ink2">{r.version ?? 'unknown'}</span> },
            {
              head: 'Status',
              cell: (r) => {
                const label = r.status ? r.status[0].toUpperCase() + r.status.slice(1) : 'Unknown';
                return <Ready ready={r.status === 'online'} yes={label} no={label} />;
              },
            },
            { head: 'Heartbeat', cell: (r) => <span className="ink2">{ago(r.lastHeartbeatAt)}</span> },
          ]}
        />
      )}
    </Body>
  );
}
