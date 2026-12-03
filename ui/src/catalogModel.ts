import type { CatalogEntry } from './types';

export type CatalogEcosystemKey = 'all' | 'aws' | 'azure' | 'gke' | 'alibaba' | 'hetzner' | 'gitops';
export type CatalogSortKey = 'recommended' | 'name-asc' | 'name-desc' | 'ecosystem' | 'trust' | 'category';

export interface CatalogSortMeta {
  key: CatalogSortKey;
  label: string;
}

export const CATALOG_SORTS: readonly CatalogSortMeta[] = [
  { key: 'recommended', label: 'Recommended' },
  { key: 'name-asc', label: 'Name (A to Z)' },
  { key: 'name-desc', label: 'Name (Z to A)' },
  { key: 'ecosystem', label: 'Cloud / ecosystem' },
  { key: 'trust', label: 'Trust level' },
  { key: 'category', label: 'Category' },
] as const;

const VALID_SORTS = new Set<string>(CATALOG_SORTS.map((s) => s.key));

export function normalizeCatalogSort(raw?: string | null): CatalogSortKey {
  if (!raw) return 'recommended';
  const k = raw.trim().toLowerCase();
  return (VALID_SORTS.has(k) ? k : 'recommended') as CatalogSortKey;
}

export interface CatalogEcosystemMeta {
  key: CatalogEcosystemKey;
  label: string;
  shortLabel: string;
}

export const CATALOG_ECOSYSTEMS: readonly CatalogEcosystemMeta[] = [
  { key: 'all', label: 'All ecosystems', shortLabel: 'All' },
  { key: 'aws', label: 'AWS', shortLabel: 'AWS' },
  { key: 'azure', label: 'Azure', shortLabel: 'Azure' },
  { key: 'gke', label: 'GKE', shortLabel: 'GKE' },
  { key: 'alibaba', label: 'Alibaba', shortLabel: 'Alibaba' },
  { key: 'hetzner', label: 'Hetzner / EU', shortLabel: 'Hetzner / EU' },
  { key: 'gitops', label: 'GitOps and Platform', shortLabel: 'GitOps' },
] as const;

const VALID_ECOSYSTEMS = new Set<string>(CATALOG_ECOSYSTEMS.map((e) => e.key));

export function normalizeEcosystem(raw?: string | null): CatalogEcosystemKey {
  if (!raw) return 'all';
  const k = raw.trim().toLowerCase();
  return (VALID_ECOSYSTEMS.has(k) ? k : 'all') as CatalogEcosystemKey;
}

const CLOUD_PATTERNS: { key: Exclude<CatalogEcosystemKey, 'all' | 'gitops'>; re: RegExp }[] = [
  {
    key: 'aws',
    re: /\b(aws|eks|ec2|ebs|efs|rds|ecr|iam|karpenter|cloudwatch|alb|route53|fargate|irsa|gp3|s3|sqs)\b/i,
  },
  {
    key: 'azure',
    re: /\b(azure|aks|keyvault|entra|azwi|cosmosdb|appgw|agic|agfc|aso|azurefile|azuredisk)\b/i,
  },
  {
    key: 'gke',
    re: /\b(gke|gcp|google|cloudsql|autopilot|binauth|config-connector|dataplane-v2|gmp|configsync|gkebackup|tau-t2a)\b/i,
  },
  {
    key: 'alibaba',
    re: /\b(alibaba|aliyun|alicloud|ack|oss|sls|arms|terway|ram|rrsa|eci|acr-cn)\b/i,
  },
  {
    key: 'hetzner',
    re: /\b(hetzner|hcloud|hccm|scaleway|kapsule|kosmos|ovh|ovhcloud|mks|digitalocean|doks|civo|oracle|oke|cloudflare|cloudflared|ionos|exoscale|stackit|eu-sovereign|sovereign|multicloud)\b/i,
  },
];

const GITOPS_PLATFORM_RE =
  /\b(gitops|flux|argocd|argo|helm|kustomize|renovate|terraform|opentofu|iac|kubeconform|kubernetes|k8s|cilium|hubble|tetragon|cert-manager|prometheus|alertmanager|grafana|loki|victorialogs|cnpg|postgres|pqc|tls|talos|kyverno|trivy|pluto|slack|pagerduty|matrix|webhook|mcp|llm|oci|external-secrets|crossplane|istio|strimzi|kafka|redis|valkey|vllm|keda)\b/i;

function packHaystack(entry: CatalogEntry): string {
  return [
    entry.id,
    entry.name,
    entry.title,
    entry.description,
    entry.category,
    entry.tier,
    entry.source ?? '',
    entry.connectorType ?? '',
    entry.defaultTrustMode ?? '',
    entry.validatorVariant ?? '',
    ...(entry.tags ?? []),
    ...(entry.profiles ?? []),
    ...(entry.capabilities ?? []),
    ...(entry.signatureSources ?? []),
  ]
    .join(' ')
    .toLowerCase();
}

/** Classifies a catalog pack into one or more ecosystems (AWS, Azure, GKE, Alibaba, Hetzner/EU, GitOps/Platform). */
export function packEcosystems(entry: CatalogEntry): Exclude<CatalogEcosystemKey, 'all'>[] {
  const hay = packHaystack(entry);
  const found: Exclude<CatalogEcosystemKey, 'all'>[] = [];
  for (const rule of CLOUD_PATTERNS) {
    if (rule.re.test(hay)) found.push(rule.key);
  }
  if (found.length === 0 || GITOPS_PLATFORM_RE.test(hay)) {
    // Only tag as gitops alongside a cloud pack when it explicitly references GitOps/platform tooling;
    // generic cloud-agnostic packs default to gitops (GitOps and Platform).
    if (found.length === 0) {
      found.push('gitops');
    } else if (/\b(gitops|flux|argocd|terraform|opentofu|helm|kustomize)\b/i.test(hay)) {
      found.push('gitops');
    }
  }
  return found;
}

export function primaryEcosystemLabel(entry: CatalogEntry): string {
  const ecos = packEcosystems(entry);
  const first = ecos[0] ?? 'gitops';
  return CATALOG_ECOSYSTEMS.find((e) => e.key === first)?.shortLabel ?? 'GitOps';
}

export function categoryLabel(category: string): string {
  switch (category) {
    case 'playbooks':
      return 'Playbook';
    case 'connectors':
      return 'Connector';
    case 'signatures':
      return 'Signature';
    case 'validators':
      return 'Validator';
    default:
      return category ? category.charAt(0).toUpperCase() + category.slice(1) : 'Pack';
  }
}

export function filterCatalogPacks(
  rows: CatalogEntry[],
  opts: { category: string; ecosystem: CatalogEcosystemKey; query: string },
): CatalogEntry[] {
  const needle = opts.query.trim().toLowerCase();
  return rows.filter((r) => {
    if (opts.category !== 'all' && r.category !== opts.category) return false;
    if (opts.ecosystem !== 'all' && !packEcosystems(r).includes(opts.ecosystem)) return false;
    if (!needle) return true;
    return packHaystack(r).includes(needle);
  });
}

const FLAGSHIP_ORDER = new Map<string, number>([
  ['alert-triage', 1],
  ['failed-rollout-revert', 2],
  ['oomkill-rightsizer', 3],
  ['pqc-tls-migrator', 4],
  ['pqc-readiness-audit', 5],
  ['gitops-dependency-upgrader', 6],
  ['flux-failure-fixer', 7],
  ['argocd-sync-fixer', 8],
  ['image-cve-patch', 9],
  ['pr-change-reviewer', 10],
  ['cert-secret-expiry', 11],
  ['hubble-drop-triage', 12],
  ['ops-hygiene', 13],
]);

const CATEGORY_ORDER: Record<string, number> = {
  playbooks: 0,
  connectors: 1,
  signatures: 2,
  validators: 3,
};

const ECOSYSTEM_ORDER: Record<string, number> = {
  gitops: 0,
  gke: 1,
  aws: 2,
  azure: 3,
  hetzner: 4,
  alibaba: 5,
};

const TRUST_ORDER: Record<string, number> = {
  observe: 0,
  hitl: 1,
  aitl: 2,
  auto: 3,
};

function recommendedRank(entry: CatalogEntry): number {
  const catRank = (CATEGORY_ORDER[entry.category] ?? 9) * 1000;
  const flagship = FLAGSHIP_ORDER.get(entry.name);
  if (flagship !== undefined) return catRank + flagship;
  const eco = packEcosystems(entry)[0] ?? 'gitops';
  return catRank + 100 + (ECOSYSTEM_ORDER[eco] ?? 9) * 50;
}

function trustRank(entry: CatalogEntry): number {
  const raw = (entry.defaultTrustMode ?? '').trim().toLowerCase();
  return raw in TRUST_ORDER ? TRUST_ORDER[raw] : 9;
}

export function sortCatalogPacks(rows: CatalogEntry[], sort: CatalogSortKey): CatalogEntry[] {
  return [...rows].sort((a, b) => {
    const nameA = (a.title || a.name || a.id).toLowerCase();
    const nameB = (b.title || b.name || b.id).toLowerCase();
    switch (sort) {
      case 'name-asc':
        return nameA.localeCompare(nameB) || a.id.localeCompare(b.id);
      case 'name-desc':
        return nameB.localeCompare(nameA) || b.id.localeCompare(a.id);
      case 'ecosystem': {
        const ea = ECOSYSTEM_ORDER[packEcosystems(a)[0] ?? 'gitops'] ?? 9;
        const eb = ECOSYSTEM_ORDER[packEcosystems(b)[0] ?? 'gitops'] ?? 9;
        return ea - eb || nameA.localeCompare(nameB);
      }
      case 'trust':
        return trustRank(a) - trustRank(b) || nameA.localeCompare(nameB);
      case 'category': {
        const ca = CATEGORY_ORDER[a.category] ?? 9;
        const cb = CATEGORY_ORDER[b.category] ?? 9;
        return ca - cb || nameA.localeCompare(nameB);
      }
      case 'recommended':
      default:
        return recommendedRank(a) - recommendedRank(b) || nameA.localeCompare(nameB);
    }
  });
}

export function countCatalogEcosystems(
  rows: CatalogEntry[],
  category: string,
  query = '',
): Record<CatalogEcosystemKey, number> {
  const counts: Record<CatalogEcosystemKey, number> = {
    all: 0,
    aws: 0,
    azure: 0,
    gke: 0,
    alibaba: 0,
    hetzner: 0,
    gitops: 0,
  };
  const needle = query.trim().toLowerCase();
  for (const r of rows) {
    if (category !== 'all' && r.category !== category) continue;
    if (needle && !packHaystack(r).includes(needle)) continue;
    counts.all++;
    for (const eco of packEcosystems(r)) {
      counts[eco]++;
    }
  }
  return counts;
}
