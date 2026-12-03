import type { CatalogEntry } from './types';

export type CatalogEcosystemKey = 'all' | 'aws' | 'azure' | 'gke' | 'alibaba' | 'hetzner' | 'gitops';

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
    re: /\b(aws|eks|ec2|ebs|efs|rds|ecr|iam|karpenter|cloudwatch|alb|route53|fargate|irsa)\b/i,
  },
  {
    key: 'azure',
    re: /\b(azure|aks|acr|keyvault|entra|azwi|cosmosdb|appgw|agic|azurefile|azuredisk)\b/i,
  },
  {
    key: 'gke',
    re: /\b(gke|gcp|google|cloudsql|autopilot|binauth|config-connector|dataplane-v2|gmp|gke-workload-identity)\b/i,
  },
  {
    key: 'alibaba',
    re: /\b(alibaba|aliyun|alicloud|ack|oss|sls|arms|terway|ram|rrsa|acr-cn)\b/i,
  },
  {
    key: 'hetzner',
    re: /\b(hetzner|hcloud|scaleway|ovh|ovhcloud|ionos|exoscale|stackit|eu-sovereign|sovereign)\b/i,
  },
];

const GITOPS_PLATFORM_RE =
  /\b(gitops|flux|argocd|argo|helm|kustomize|renovate|terraform|opentofu|iac|kubeconform|kubernetes|k8s|cilium|hubble|tetragon|cert-manager|prometheus|alertmanager|grafana|loki|victorialogs|cnpg|postgres|pqc|tls|talos|kyverno|trivy|pluto|slack|pagerduty|matrix|webhook|mcp|llm|oci|external-secrets)\b/i;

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
