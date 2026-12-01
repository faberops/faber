export interface HealthResponse {
  status: string;
  version: string;
  error?: string;
}

export type FleetRole = 'standalone' | 'hub' | 'spoke' | string;

export interface WhoAmIResponse {
  authMode: 'none' | 'oidc' | 'k8s' | 'trusted-proxy' | string;
  authenticated: boolean;
  trustedProxy?: boolean;
  fleetRole?: FleetRole;
  subject?: string;
  groups?: string[];
  watchNamespaces?: string[];
  catalogSources?: string[];
  uiEnabled?: boolean;
  uiReadOnly?: boolean;
  webhookDedicated?: boolean;
  learningEnabled?: boolean;
}

export interface ClusterCondition {
  type: string;
  status: string;
  reason?: string;
  message?: string;
  lastTransitionTime?: string;
}

export interface ClusterView {
  name: string;
  namespace: string;
  mode: 'kubeconfig' | 'endpoint' | string;
  endpoint?: string;
  readOnly: boolean;
  defaultNamespace?: string;
  allowedNamespaces?: string[];
  ready: boolean;
  kubernetesVersion?: string;
  lastCheckedAt?: string;
  labels?: Record<string, string>;
  conditions?: ClusterCondition[];
  creationTimestamp: string;
}

export type FleetClusterStatus = 'online' | 'stale' | 'offline' | string;

export interface FleetClusterSummary {
  activeRuns?: number;
  pendingApprovals?: number;
  runs7d?: number;
  runs30d?: number;
  totalRuns?: number;
  costUsd7d?: number;
  costUsd30d?: number;
  totalCostUsd?: number;
  paused?: boolean;
  pauseReason?: string;
}

export interface FleetCluster {
  clusterId: string;
  displayName?: string;
  region?: string;
  version?: string;
  status: FleetClusterStatus;
  summaryJson?: string;
  lastHeartbeatAt: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface FleetRunMeta {
  name?: string;
  repoName?: string;
  triggerSource?: string;
  approvalsCount?: number;
  requiredApprovals?: number;
  expiresAt?: string;
}

export interface FleetRunSummary {
  clusterId: string;
  runId: string;
  namespace: string;
  policyName: string;
  phase: string;
  tier: number;
  costUsd: number;
  prUrl?: string;
  approvalState?: string;
  summaryJson?: string;
  startedAt: string;
  updatedAt: string;
}

export interface FleetCommand {
  id: string;
  clusterId: string;
  runId?: string;
  action: 'approve' | 'reject' | 'pause' | 'resume' | string;
  actor: string;
  groupsJson?: string;
  comment?: string;
  reason?: string;
  status: 'pending' | 'acked' | 'failed' | string;
  resultMessage?: string;
  createdAt: string;
  ackedAt?: string;
}

export interface FleetDecisionRequest {
  actor?: string;
  comment?: string;
  reason?: string;
}

export interface CorrelationStatus {
  groupId?: string;
  groupBy?: string;
  absorbedCount?: number;
  affectedWorkloads?: string[];
  summary?: string;
  windowStartedAt?: string;
  windowClosedAt?: string;
}

export type SandboxVariant = 'base' | 'security' | 'iac' | string;

export interface SandboxVariantConfig {
  variant?: SandboxVariant;
  templateRef?: { name: string; namespace?: string };
}

export type LearningSignalSource =
  | 'pr_review'
  | 'pr_closed'
  | 'pr_human_edit'
  | 'hitl_rejection'
  | 'suggested_rule'
  | string;

export interface LearningSignal {
  id: string;
  repoNamespace: string;
  repoName: string;
  policyName?: string;
  runId?: string;
  source: LearningSignalSource;
  prNumber?: number;
  actor?: string;
  summary: string;
  ruleCandidate?: string;
  fingerprint: string;
  createdAt: string;
  consumedByProposalId?: string;
}

export type LearningProposalStatus =
  | 'pending'
  | 'pr_opened'
  | 'merged'
  | 'rejected'
  | 'superseded'
  | string;

export interface LearningProposal {
  id: string;
  repoNamespace: string;
  repoName: string;
  rulesFile: string;
  rulesMarkdown: string;
  signalIds: string[];
  prNumber?: number;
  prUrl?: string;
  status: LearningProposalStatus;
  createdAt: string;
  updatedAt: string;
}

export interface LearningResponse {
  enabled: boolean;
  signals: LearningSignal[];
  proposals: LearningProposal[];
}

export interface LearningProposeRequest {
  namespace?: string;
  repo: string;
  force?: boolean;
}

export interface LearningProposeNoopResponse {
  status: 'noop';
  reason: string;
}

export type LearningProposeResult =
  | { outcome: 'created'; proposal: LearningProposal }
  | { outcome: 'noop'; reason: string };

export interface ToolProfileView {
  name: string;
  namespace: string;
  default: boolean;
  creationTimestamp: string;
  spec: {
    default?: boolean;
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
    sandbox?: SandboxVariantConfig;
    codeMode?: {
      enabled: boolean;
    };
    oci?: {
      enabled: boolean;
    };
    httpFetch?: {
      enabled: boolean;
    };
  };
  status: {
    observedGeneration?: number;
    mcpCount?: number;
    k8sCount?: number;
    ready?: boolean;
  };
}

export interface SystemPauseState {
  paused: boolean;
  reason?: string;
  actor?: string;
  origin?: string;
  updatedAt: string;
}

export interface SystemPauseRequest {
  paused: boolean;
  reason?: string;
}

export interface PolicyShadowSummary {
  policyName: string;
  namespace: string;
  runs: number;
  proposedActions: number;
  costUsd: number;
}

export interface ShadowScorecard {
  windowDays: number;
  totalRuns: number;
  shadowRuns: number;
  proposedActions: number;
  totalCostUsd: number;
  byPolicy: PolicyShadowSummary[];
}

export type TrustMode = 'Observe' | 'HITL' | 'AITL' | 'Auto' | string;

export type TriggerOrigin = 'trigger' | 'crd' | 'cli' | 'api' | 'ui' | string;

export interface PreCheckResultStatus {
  passed: boolean;
  shortCircuited?: boolean;
  checkName?: string;
  summary?: string;
  evaluatedAt?: string;
}

export interface TrustVerdictStatus {
  requestedMode?: TrustMode;
  effectiveMode?: TrustMode;
  allowed: boolean;
  reason?: string;
  freezeWindow?: string;
  decidedAt?: string;
}

export interface ActionResultStatus {
  routeName: string;
  action: string;
  status: 'succeeded' | 'failed' | 'skipped' | 'blocked' | 'pending_approval' | 'shadow' | string;
  target?: string;
  message?: string;
  executedAt?: string;
}

export interface PostCheckResultStatus {
  passed: boolean;
  rolledBack?: boolean;
  demoted?: boolean;
  summary?: string;
  evaluatedAt?: string;
}

export interface ShadowPlanStatus {
  wouldExecute?: string[];
  targets?: string[];
  summary?: string;
}

export interface ChangeFreezeWindow {
  name: string;
  daysOfWeek?: string[];
  startHour: number;
  endHour: number;
  timezone?: string;
  mode?: 'downgrade_to_hitl' | 'observe_only' | 'block' | string;
}

export interface ActionProfileView {
  name: string;
  namespace: string;
  default: boolean;
  trustMode: TrustMode;
  trustStreak: number;
  demotedAt?: string;
  ready: boolean;
  creationTimestamp: string;
  spec: {
    default?: boolean;
    trustMode?: TrustMode;
    changeFreeze?: {
      windows?: ChangeFreezeWindow[];
    };
    openPR?: {
      draft?: boolean;
      autoMerge?: boolean;
      commentOnPR?: boolean;
      pushToPR?: {
        enabled: boolean;
        allowedAuthors?: string[];
      };
    };
    createIssue?: {
      enabled: boolean;
      labels?: string[];
      assignees?: string[];
      dedupeByTitle?: boolean;
    };
    webhook?: {
      enabled: boolean;
      url?: string;
      method?: string;
      cloudEventType?: string;
    };
    k8sAction?: {
      enabled: boolean;
      allowedOperations?: string[];
      allowedNamespaces?: string[];
      allowedKinds?: string[];
      maxTargets?: number;
      cooldown?: string;
      minReplicas?: number;
      maxReplicas?: number;
    };
    postCheck?: {
      enabled: boolean;
      delay?: string;
      timeout?: string;
      onFailure?: 'rollback_and_demote' | 'rollback' | 'alert' | string;
      kubernetes?: unknown;
      http?: unknown;
      prometheus?: unknown;
    };
  };
  status: {
    observedGeneration?: number;
    ready?: boolean;
    trustStreak?: number;
    demotedAt?: string;
  };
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
  triggerOrigin?: TriggerOrigin;
  actor?: string;
  phase: string;
  tier: number;
  dryRun: boolean;
  inputJson?: string;
  outputJson?: string;
  correlation?: CorrelationStatus;
  preCheckResult?: PreCheckResultStatus;
  trustVerdict?: TrustVerdictStatus;
  shadowPlan?: ShadowPlanStatus;
  actionResults?: ActionResultStatus[];
  postCheckResult?: PostCheckResultStatus;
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
  approval?: RunApproval;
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

export interface ApprovalVote {
  actor: string;
  decidedAt: string;
  comment?: string;
}

export interface RunApproval {
  required: boolean;
  state: 'Pending' | 'Approved' | 'Rejected' | 'Expired' | string;
  decision: 'pending' | 'approved' | 'rejected' | 'expired' | string;
  decidedBy?: string;
  decidedAt?: string;
  comment?: string;
  expiresAt: string;
  approvals?: ApprovalVote[];
  requiredApprovals?: number;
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
  pendingQuorum?: boolean;
  approvals?: ApprovalVote[];
  requiredApprovals?: number;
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
    sandbox?: SandboxVariantConfig;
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
    correlation?: {
      enabled: boolean;
      window?: string;
      groupBy?: string;
      maxGroupSize?: number;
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

export type CatalogCategory = 'recipes' | 'inputs' | 'tools' | 'outputs';

export type CatalogTier = 'readonly' | 'gitops-pr' | 'rw';

export type CatalogTierFilter = 'all' | 'ro' | 'rw';

export type CatalogSourceKind = 'embedded' | 'local' | 'oci' | string;

export interface RBACRule {
  apiGroups: string[];
  resources: string[];
  verbs: string[];
}

export interface PackRequiredRBAC {
  read?: RBACRule[];
  write?: RBACRule[];
}

export interface RBACDelta {
  read?: RBACRule[];
  write?: RBACRule[];
  helmRbacValues?: string;
}

export interface PackParameter {
  name: string;
  description?: string;
  required?: boolean;
  default?: string;
  enum?: string[];
}

export interface PackDependency {
  name: string;
  version?: string;
}

export interface PackDependencies {
  inputs?: PackDependency[];
  tools?: PackDependency[];
  outputs?: PackDependency[];
  recipes?: PackDependency[];
}

export interface SourceStatus {
  name: string;
  kind: CatalogSourceKind;
  url: string;
  packCount: number;
  lastSync?: string;
  digest?: string;
  lastError?: string;
}

export interface CatalogIndexEntry {
  id: string;
  name: string;
  category: CatalogCategory;
  version: string;
  title: string;
  description: string;
  tags?: string[];
  maintainers?: string[];
  minFaberVersion?: string;
  tier: CatalogTier;
  defaultTrustMode?: string;
  parameters?: PackParameter[];
  requiredRBAC?: PackRequiredRBAC;
  requiredSecrets?: string[];
  path?: string;
  digest?: string;
  source?: string;
  sourceRef?: string;
}

export interface CatalogListResponse {
  items: CatalogIndexEntry[];
  count: number;
  sources: SourceStatus[];
  syncWarning?: string;
}

export interface CatalogPackDetailResponse {
  id: string;
  name: string;
  category: CatalogCategory;
  version: string;
  title: string;
  description: string;
  tags?: string[];
  maintainers?: string[];
  minFaberVersion?: string;
  tier: CatalogTier;
  defaultTrustMode?: string;
  dependsOn?: PackDependencies;
  parameters: PackParameter[];
  requiredRBAC: PackRequiredRBAC;
  requiredSecrets: string[];
  rbacDelta: RBACDelta;
  templateYaml: string;
  readmeMd?: string;
  source?: string;
  sourceRef?: string;
  digest?: string;
}

export interface CatalogRenderRequest {
  category?: string;
  name?: string;
  id?: string;
  source?: string;
  namespace?: string;
  params?: Record<string, string>;
}

export interface CatalogRenderResponse {
  packId: string;
  name: string;
  category: CatalogCategory;
  version: string;
  title: string;
  description: string;
  tier: CatalogTier;
  defaultTrustMode?: string;
  source?: string;
  sourceRef: string;
  digest: string;
  pinnedRef: string;
  yaml: string;
  params?: Record<string, string>;
  rbacDelta: RBACDelta;
  requiredSecrets: string[];
}

export type ToastTone = 'success' | 'info' | 'warning' | 'error';

export interface ToastItem {
  id: string;
  tone: ToastTone;
  title: string;
  detail?: string;
}
