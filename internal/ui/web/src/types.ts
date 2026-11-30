export interface HealthResponse {
  status: string;
  version: string;
  error?: string;
}

export interface WhoAmIResponse {
  authMode: 'none' | 'oidc' | 'k8s' | string;
  authenticated: boolean;
  subject?: string;
  groups?: string[];
}

export interface WindowStats {
  total: number;
  byPhase: Record<string, number>;
  costUsd: number;
  inputTokens: number;
  cachedTokens: number;
  outputTokens: number;
  reasoningTokens: number;
  cacheHitRatio: number;
}

export interface PRStats {
  opened: number;
  open: number;
  merged: number;
  closed: number;
  skipped: number;
  failed: number;
  verified: number;
}

export interface PolicySummary {
  policyName: string;
  repoName?: string;
  configured?: boolean;
  suspended?: boolean;
  activeRuns: number;
  runs7d: number;
  runs30d: number;
  succeeded30d: number;
  failed30d: number;
  skipped30d: number;
  costUsd7d: number;
  costUsd30d: number;
  inputTokens: number;
  cachedTokens: number;
  cacheHitRatio: number;
  prsOpened: number;
  prsMerged: number;
  prsClosed: number;
  prsVerified: number;
  policyDenials: number;
  lastPhase?: string;
  lastRunAt?: string;
}

export interface OverviewStats {
  generatedAt: string;
  activeRuns: number;
  activeByTier: Record<string, number>;
  runs7d: WindowStats;
  runs30d: WindowStats;
  prs: PRStats;
  totalRuns: number;
  totalCostUsd: number;
  totalInputTokens: number;
  totalCachedTokens: number;
  cacheHitRatio: number;
  policyDenialsTotal: number;
  policyDenials: Record<string, number>;
  policies: PolicySummary[];
}

export interface Run {
  id: string;
  namespace: string;
  name: string;
  policyName: string;
  repoName: string;
  dedupeKey?: string;
  targetPath?: string;
  rootCause?: string;
  triggerSource?: string;
  phase: string;
  tier: number;
  dryRun: boolean;
  inputJson?: string;
  outputJson?: string;
  modelPrimary?: string;
  modelVerifier?: string;
  steps: number;
  inputTokens: number;
  cachedTokens: number;
  outputTokens: number;
  reasoningTokens: number;
  costUsd: number;
  prUrl?: string;
  prNumber?: number;
  prBranch?: string;
  prCommitSha?: string;
  prVerified?: boolean;
  prState?: string;
  lesson?: string;
  suggestedRule?: string;
  error?: string;
  startedAt: string;
  finishedAt?: string;
  updatedAt: string;
}

export interface RunStep {
  id: string;
  runId: string;
  seq: number;
  kind: string;
  model?: string;
  name?: string;
  payloadJson?: string;
  truncated?: boolean;
  rawBlobId?: string;
  durationMs?: number;
  inputTokens?: number;
  cachedTokens?: number;
  outputTokens?: number;
  costUsd?: number;
  createdAt: string;
}

export interface ArtifactMeta {
  id: string;
  runId: string;
  kind: string;
  contentType: string;
  sizeBytes: number;
  createdAt: string;
}

export interface RunApproval {
  required: boolean;
  state: 'Pending' | 'Approved' | 'Rejected' | 'Expired' | string;
  decision: 'pending' | 'approved' | 'rejected' | 'expired' | string;
  decidedBy?: string;
  decidedAt?: string;
  comment?: string;
  expiresAt: string;
}

export interface RunDetailResponse {
  run: Run;
  steps: RunStep[];
  artifacts: ArtifactMeta[];
  approval?: RunApproval;
}

export interface ApprovalDecisionRequest {
  actor?: string;
  comment?: string;
}

export interface ApprovalDecisionResponse {
  runId: string;
  decision: string;
  state: string;
  decidedBy: string;
  decidedAt?: string;
  comment?: string;
  expiresAt: string;
}

export interface RunListResponse {
  items: Run[];
  count: number;
}

export interface RunEvent {
  id: number;
  runId: string;
  policyName?: string;
  type: string;
  payloadJson?: string;
  createdAt: string;
}

export interface SecretKeyRef {
  name: string;
  key: string;
}

export interface ConfigMapKeyRef {
  name: string;
  key: string;
}

export interface ProtectedPodSelector {
  name: string;
  namespaces?: string[];
  workloadNames?: string[];
  pathPatterns?: string[];
  forbidMemoryReduction?: boolean;
  reason?: string;
}

export interface PolicyView {
  name: string;
  namespace: string;
  creationTimestamp: string;
  effectiveModel?: {
    profileName?: string;
    primary: string;
    fallback?: string;
    verifier?: string;
    reasoningEffort?: string;
    maxOutputTokens?: number;
  };
  effectiveLimits?: {
    maxSteps?: number;
    maxInputTokens?: number;
    maxOutputTokens?: number;
    maxCostUsd?: string;
    timeout?: string;
    toolOutputBytes?: number;
  };
  effectiveTools?: {
    profileNames?: string[];
    mcp?: Array<{
      name: string;
      url: string;
      allowTools?: string[];
    }>;
    kubernetes?: Array<{
      apiGroups: string[];
      resources: string[];
      namespaces?: string[];
      verbs?: string[];
    }>;
  };
  effectiveRoutes?: Array<{
    name: string;
    when: string;
    action: string;
    target?: string;
    maxDepth?: number;
    draft?: boolean;
    labels?: string[];
    requireApproval?: boolean;
  }>;
  effectiveTriggers?: Array<{
    name?: string;
    cron?: {
      schedule: string;
      timeZone?: string;
      concurrencyPolicy?: string;
    };
    webhook?: {
      path: string;
      cloudEvent?: boolean;
      match?: string;
      input?: string;
    };
    kubernetes?: {
      apiVersion: string;
      kind: string;
      namespaces?: string[];
      match?: string;
    };
  }>;
  spec: {
    preset?: string;
    suspended?: boolean;
    repositoryRef?: { name: string };
    model?: {
      profileRef?: { name: string };
      endpointRef?: {
        baseUrl: string;
        protocol?: string;
        apiKeySecretRef: SecretKeyRef;
      };
      primary?: string;
      fallback?: string;
      verifier?: string;
      disableVerifier?: boolean;
      reasoningEffort?: string;
      maxOutputTokens?: number;
    };
    triggers?: Array<{
      name?: string;
      cron?: {
        schedule: string;
        timeZone?: string;
        concurrencyPolicy?: string;
      };
      webhook?: {
        path: string;
        cloudEvent?: boolean;
        match?: string;
        input?: string;
      };
      kubernetes?: {
        apiVersion: string;
        kind: string;
        namespaces?: string[];
        match?: string;
      };
    }>;
    policy?: {
      dedupeKey?: string;
      settleWindow?: string;
      cooldown?: string;
      maxConcurrent?: number;
      maxRunsPerKey?: number;
      maxQueuedRuns?: number;
      approvalTimeout?: string;
      respondToPRFeedback?: boolean;
      closeStalePRs?: boolean;
    };
    limits?: {
      maxSteps?: number;
      maxInputTokens?: number;
      maxOutputTokens?: number;
      maxCostUsd?: string;
      timeout?: string;
      toolOutputBytes?: number;
    };
    systemPrompt?: string;
    tools?: {
      profileRefs?: Array<{ name: string }>;
      mcp?: Array<{
        name: string;
        url: string;
        allowTools?: string[];
      }>;
      kubernetes?: Array<{
        apiGroups: string[];
        resources: string[];
        namespaces?: string[];
        verbs?: string[];
      }>;
      sandbox?: {
        enabled: boolean;
        templateRef?: { name: string; namespace?: string };
        timeout?: string;
        validationProfiles?: string[];
        validationCommands?: string[];
      };
    };
    diffPolicy?: {
      allowPaths?: string[];
      denyPaths?: string[];
      maxChangedFiles?: number;
      maxChangedLines?: number;
      requireValidation?: boolean;
    };
    inputSchema?: unknown;
    outputSchema?: unknown;
    routes?: Array<{
      name: string;
      when: string;
      action: string;
      target?: string;
      maxDepth?: number;
      draft?: boolean;
      labels?: string[];
      requireApproval?: boolean;
    }>;
    notifications?: Array<{
      name: string;
      type: 'webhook' | 'matrix' | 'slack' | 'discord' | 'apprise' | string;
      url?: string;
      roomId?: string;
      secretRef?: SecretKeyRef;
      authMode?: string;
      events?: string[];
    }>;
  };
  status: {
    observedGeneration?: number;
    ready?: boolean;
    lastRunTime?: string;
    activeRuns?: number;
    effectiveModel?: string;
    effectiveVerifier?: string;
    modelProfile?: string;
    activePreset?: string;
  };
}

export interface PresetRBACRule {
  apiGroups: string[];
  resources: string[];
  verbs: string[];
}

export interface PresetView {
  name: string;
  title: string;
  description: string;
  tier: number;
  category?: string;
  rbacRules?: PresetRBACRule[];
  helmRbacValues?: string;
  sampleYaml: string;
  expandedYaml: string;
  validationProfiles?: string[];
}

export type ForgeProvider = 'github' | 'gitlab' | 'gitea' | 'forgejo' | string;

export interface ForgeConfig {
  provider: ForgeProvider;
  baseUrl?: string;
  owner: string;
  repo: string;
  defaultBranch?: string;
  branchPrefix?: string;
  tokenSecretRef?: SecretKeyRef;
}

export interface ResolvedForge {
  provider: ForgeProvider;
  baseUrl?: string;
  webUrl?: string;
  owner: string;
  repo: string;
  defaultBranch: string;
  branchPrefix: string;
  tokenSecretRef?: SecretKeyRef;
}

export interface RepositoryView {
  name: string;
  namespace: string;
  creationTimestamp: string;
  effectiveDenyPaths: string[];
  forge?: ResolvedForge;
  spec: {
    github?: {
      owner: string;
      repo: string;
      defaultBranch?: string;
      appId: number;
      installationId: number;
      privateKeySecretRef: SecretKeyRef;
      branchPrefix?: string;
      apiBaseUrl?: string;
    };
    forge?: ForgeConfig;
    context?: {
      inline?: string;
      configMapRef?: ConfigMapKeyRef;
    };
    validation?: {
      sandboxTemplateRef?: { name: string; namespace?: string };
      validationProfiles?: string[];
      commands?: string[];
      timeout?: string;
    };
    guardrails?: {
      denyPaths?: string[];
      maxChangedFiles?: number;
      maxChangedLines?: number;
      secretScan?: boolean;
      protectedPodSelectors?: ProtectedPodSelector[];
    };
  };
  status: {
    observedGeneration?: number;
    ready?: boolean;
  };
}

export interface ListResponse<T> {
  items: T[];
  count: number;
}

export interface TriggerRunRequest {
  namespace?: string;
  input?: unknown;
  dryRun?: boolean;
  dedupeKey?: string;
}

export interface TriggerRunResponse {
  runId: string;
  name: string;
  namespace: string;
  policyName: string;
  dedupeKey?: string;
  dryRun: boolean;
  phase: string;
}

export interface CancelRunResponse {
  runId: string;
  phase: string;
  cancelRequested: boolean;
}

export interface JSONSchemaProperty {
  type?: string | string[];
  description?: string;
  enum?: unknown[];
  default?: unknown;
  minimum?: number;
  maximum?: number;
  items?: JSONSchemaProperty;
  properties?: Record<string, JSONSchemaProperty>;
  required?: string[];
}

export interface JSONSchemaObject {
  type?: string;
  description?: string;
  properties?: Record<string, JSONSchemaProperty>;
  required?: string[];
  additionalProperties?: boolean | JSONSchemaProperty;
}

export type ToastTone = 'success' | 'info' | 'warning' | 'error';

export interface ToastItem {
  id: string;
  tone: ToastTone;
  title: string;
  detail?: string;
}
