// Shapes of the faber-controller /api/v1 responses that Proba reads.

export type TrustLevel = 'Observe' | 'HITL' | 'AITL' | 'Auto';

export interface TrustDecision {
  effective: TrustLevel;
  requested?: TrustLevel;
  reason?: string;
  blockedBy?: string;
  freezeActive?: boolean;
  killSwitchActive?: boolean;
  budgetExceeded?: boolean;
}

export interface Evidence {
  verdictDigest?: string;
  inputsDigest?: string;
  modelDigest?: string;
  bundleDigest?: string;
  sandboxClaimName?: string;
  sandboxClass?: string;
  egressHosts?: string[];
  sandboxProviders?: string[];
  validatorCommand?: string;
  validatorExitCode?: number;
  dryRunPassed?: boolean;
  diffFiles?: number;
  diffLines?: number;
  secretScanPassed?: boolean;
  recordedAt?: string;
}

export interface Verification {
  state: 'Pending' | 'Verified' | 'Reverted' | 'Failed' | 'Skipped';
  checkedAt?: string;
  message?: string;
  commitSha?: string;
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
  inputJson?: string;
  outputJson?: string;
  triggerSource?: string;
  phase: string;
  tier: number;
  dryRun: boolean;
  modelPrimary?: string;
  steps: number;
  costUsd?: number;
  prUrl?: string;
  prNumber?: number;
  prState?: string;
  error?: string;
  startedAt: string;
  finishedAt?: string;
  updatedAt: string;
  trustDecision?: TrustDecision;
  evidence?: Evidence;
  verification?: Verification;
}

export interface RunStep {
  id: string;
  seq: number;
  kind: string;
  model?: string;
  name?: string;
  payloadJson?: string;
  durationMs?: number;
  inputTokens?: number;
  cachedTokens?: number;
  outputTokens?: number;
  costUsd?: number;
  createdAt?: string;
}

export interface ArtifactMeta {
  id: string;
  kind: string;
  contentType: string;
  sizeBytes: number;
  createdAt: string;
}

export interface Approval {
  required: boolean;
  state: string;
  decision: string;
  decidedBy?: string;
  expiresAt: string;
  requiredApprovals?: number;
}

export interface RunDetail {
  run: Run;
  steps: RunStep[];
  artifacts: ArtifactMeta[];
  approval?: Approval;
  trustDecision?: TrustDecision;
  evidence?: Evidence;
  verification?: Verification;
}

export interface WindowStats {
  total: number;
  byPhase: Record<string, number>;
  costUsd: number;
}

export interface Overview {
  generatedAt: string;
  activeRuns: number;
  runs7d: WindowStats;
  runs30d: WindowStats;
  prs: { opened: number; merged: number; verified: number };
  totalRuns: number;
  totalCostUsd: number;
}

export interface WhoAmI {
  authMode: string;
  authenticated: boolean;
  subject?: string;
  uiEnabled: boolean;
  uiReadOnly: boolean;
  fleetRole: string;
}

export interface Pause {
  paused: boolean;
  reason?: string;
  actor?: string;
  updatedAt?: string;
}

export interface Health {
  status: string;
  version: string;
}

export interface Condition {
  type: string;
  status: string;
  reason?: string;
  message?: string;
}

export interface Automation {
  name: string;
  namespace: string;
  effectiveModel?: string;
  effectiveTriggers?: { type?: string; name?: string }[];
  spec: {
    suspended?: boolean;
    playbookRef?: { name: string };
    trust?: TrustLevel;
    targetClusters?: { name: string }[];
  };
  status: { ready?: boolean; trustDecision?: string; lastRunName?: string; conditions?: Condition[] };
}

export interface Connector {
  name: string;
  namespace: string;
  type: string;
  default: boolean;
  ready: boolean;
  spec: { url: string; capabilities?: string[]; allowedTools?: string[] };
  status: { resolvedHost?: string; lastCheckedAt?: string; conditions?: Condition[] };
}

export interface Repository {
  name: string;
  namespace: string;
  forge: { provider?: string; webUrl?: string };
  spec: { url?: string; kind?: string; validator?: { image?: string } };
  status: { ready?: boolean; defaultBranchSha?: string; lastSyncedAt?: string; conditions?: Condition[] };
}

export interface ProtectedWorkloadRule {
  name?: string;
  namespaces?: string[];
  workloadNames?: string[];
  pathPatterns?: string[];
  forbidMemoryReduction?: boolean;
  ceiling?: TrustLevel;
  reason?: string;
}

/** Recurring window in which the controller caps autonomy to Observe. Hours follow trust.windowMatchesTime: start inclusive, end exclusive, start == end means the whole day, start > end wraps past midnight. */
export interface ChangeFreezeWindow {
  name: string;
  daysOfWeek?: string[];
  startHour: number;
  endHour: number;
  timezone?: string;
}

export interface TrustPolicy {
  name: string;
  namespace: string;
  spec: {
    defaultCeiling?: TrustLevel;
    actionCeilings?: { actionKind?: string; ceiling?: TrustLevel }[];
    protectedWorkloads?: ProtectedWorkloadRule[];
    changeFreeze?: ChangeFreezeWindow[];
    budgets?: { maxActionsPerHour?: number; maxActionsPerDay?: number; maxCostUsdPerDay?: string };
    approvers?: { minVotes?: number; allowedActors?: string[]; allowedGroups?: string[] };
    killSwitch?: boolean;
  };
  status: { matchedAutomations?: number; freezeActive?: boolean };
}

export interface TargetCluster {
  name: string;
  namespace: string;
  mode: string;
  endpoint?: string;
  readOnly: boolean;
  ready: boolean;
  kubernetesVersion?: string;
  lastCheckedAt?: string;
}

export interface CatalogSafety {
  ceiling: TrustLevel;
  defaultTrust: TrustLevel;
  rollbackStrategy?: string;
}

export interface CatalogEntry {
  id: string;
  name: string;
  category: 'playbooks' | 'connectors' | 'signatures' | 'validators' | string;
  version: string;
  title: string;
  description: string;
  tags?: string[];
  profiles?: string[];
  tier: string;
  defaultTrustMode?: string;
  safety?: CatalogSafety;
  evalKinds?: string[];
  connectorType?: string;
  priority?: string;
  capabilities?: string[];
  signatureSources?: string[];
  validatorVariant?: string;
  validatorImage?: string;
  source?: string;
}

export interface CatalogPackDetail extends CatalogEntry {
  tags?: string[];
  maintainers?: string[];
  minFaberVersion?: string;
  parameters?: { name: string; description?: string; default?: string; required?: boolean }[];
  requiredSecrets?: string[];
  templateYaml?: string;
  readmeMd?: string;
  sourceRef?: string;
  digest?: string;
}

export interface CatalogRenderResponse {
  packId: string;
  name: string;
  category: string;
  version: string;
  yaml: string;
  pinnedRef?: string;
  requiredSecrets?: string[];
}

export interface Scorecard {
  windowDays: number;
  totalRuns: number;
  shadowRuns: number;
  proposedActions: number;
  totalCostUsd: number;
  modelSpendUsd: number;
  costPerRunUsd: number;
  saasBenchmarkPerRunUsd: number;
  saasBenchmarkTotalUsd: number;
  estimatedSavingsUsd: number;
  verifiedRuns: number;
  verifiedOutcomes: number;
  verifiedPrecision: number;
  medianTimeToBriefSeconds: number;
  humanAckBaselineSeconds: number;
  timeSavedVsHumanSeconds: number;
  preCheckSkippedTriggers: number;
  preCheckSkipRate: number;
  byPolicy: { policyName: string; namespace: string; runs: number; proposedActions: number; costUsd: number }[];
}

export interface FleetCluster {
  clusterId: string;
  displayName?: string;
  region?: string;
  version?: string;
  status: string;
  lastHeartbeatAt: string;
}

export type MemoryTier = 'gold' | 'silver' | 'bronze';

export interface MemoryEntry {
  id: string;
  tenantNamespace: string;
  automationName?: string;
  tier: MemoryTier;
  source: string;
  summary: string;
  content: string;
  reinforcementCount: number;
  verifiedRunId?: string;
  parentId?: string;
  createdAt: string;
  updatedAt: string;
}

export interface MemoryListResponse {
  enabled: boolean;
  entries: MemoryEntry[];
}

export interface AuditEvent {
  timestamp: string;
  eventType: string;
  namespace?: string;
  policy?: string;
  runId?: string;
  actor?: string;
  outcome?: string;
  reason?: string;
  commitSha?: string;
  prUrl?: string;
  costUsd?: number;
  details?: Record<string, unknown>;
}

export interface List<T> {
  items: T[];
  count: number;
}

export type UpgradeSoakStatus = 'soaking' | 'ready' | 'deferred' | 'bypassed';
export type UpgradeClusterHealth = 'healthy' | 'unhealthy' | 'unknown';

export interface UpgradeObservation {
  tenantNamespace: string;
  repo: string;
  manager: string;
  packageName: string;
  currentVersion?: string;
  version: string;
  digest?: string;
  updateType?: string;
  firstSeenAt: string;
  releasePublishedAt?: string;
  updatedAt: string;
  soakStatus: UpgradeSoakStatus | string;
  soakRemainingSeconds: number;
  soakReadyAt?: string;
  clusterHealth: UpgradeClusterHealth | string;
  preflightReason?: string;
  externallyExposed?: boolean;
  activeCves?: string[];
  bypassSoak?: boolean;
  bypassSoakReason?: string;
  automationName?: string;
}

export interface UpgradeActiveRun {
  runId: string;
  name: string;
  namespace: string;
  automation: string;
  repo?: string;
  packageName?: string;
  updateType?: string;
  phase: string;
  prUrl?: string;
  prNumber?: number;
  prState?: string;
  prBranch?: string;
  verdictDigest?: string;
  startedAt: string;
}

export interface VersionQuarantine {
  id: string;
  tenantNamespace: string;
  repo: string;
  packageName: string;
  version: string;
  reason?: string;
  runId?: string;
  createdAt: string;
  expiresAt?: string;
}

export interface UpgradesSummary {
  observations: number;
  soaking: number;
  ready: number;
  deferred: number;
  activeRuns: number;
  openPrs: number;
  quarantines: number;
}

export interface UpgradeConcurrencyHold {
  tenantNamespace: string;
  automationName: string;
  triggerName: string;
  repo: string;
  openPrs: number;
  cap: number;
  held: number;
  scannedAt: string;
}

export interface UpgradesListResponse {
  observations: UpgradeObservation[];
  activeRuns: UpgradeActiveRun[];
  quarantines: VersionQuarantine[];
  summary: UpgradesSummary;
  concurrencyHolds?: UpgradeConcurrencyHold[];
}

export interface UpgradeQuarantineRequest {
  namespace?: string;
  repo: string;
  packageName: string;
  version: string;
  reason?: string;
  runId?: string;
  ttl?: string;
  expiresAt?: string;
}

export interface UpgradeQuarantineDeleteResponse {
  status: string;
  id: string;
}

export interface UpgradeTriggerRequest {
  namespace?: string;
  automation?: string;
  repo?: string;
  packageName: string;
  targetVersion?: string;
}

export interface UpgradeTriggerResponse {
  status: string;
  namespace: string;
  automation: string;
  runName: string;
  packageName: string;
  targetVersion?: string;
}
