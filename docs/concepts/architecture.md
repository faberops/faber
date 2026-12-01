# Architecture

Faber (`faberops.dev/v1alpha1`, maintained by FaberOps) is a single statically compiled Go Kubernetes operator (`CGO_ENABLED=0`, ~64Mi memory request) that automates GitOps cluster remediation and maintenance without deploying separate UI, webhook, or router pods.

## Core Design Principles

1. **Split Control and Execution Planes**: The operator pod (`faber-controller`) owns secrets, cluster watches, LLM calls, hard diff gates, persistence, and forge PR writes. Untrusted shell commands and manifest validation run inside ephemeral `kubernetes-sigs/agent-sandbox` (`v1beta1`) pods with zero secrets and zero network egress. For universal cluster compatibility, the Helm chart leaves `sandbox.runtimeClassName` empty by default and recommends `gvisor` for production kernel hardening.
2. **Engine vs GitOps Domain Split**: The reusable ReAct agent runtime lives under `internal/engine/` and is exposed publicly via `pkg/engine/` alongside the stdlib-only `pkg/trigger/` CloudEvents SDK. Boundary tests (`internal/engine/boundary_test.go`, `pkg/engine/boundary_test.go`, and `pkg/trigger/boundary_test.go`) verify that the engine never imports `internal/operator`, `api/v1alpha1`, `internal/ui`, or `internal/store`, and `TestApacheSDKLicenseBoundary` plus `TestTriggerStdlibOnlyBoundary` enforce Apache-2.0 isolation on the SDK subtrees.
3. **Single Binary, Embedded UI**: The controller embeds the Hubble-style React SPA (`internal/ui/dist/` via `embed.FS`, optional read-only or headless mode via `--ui-read-only` and `--ui-enabled`), REST/SSE API, synchronous `/v1/invoke/{policy}`, MCP server (`/mcp`), webhook/CloudEvents receiver (`/webhooks/*`, optionally split onto an ingest-only `--webhook-bind-address`), OpenAPI spec (`/openapi.json`), Prometheus `/metrics`, and OpenTelemetry tracing.

## Component Topology

```mermaid
flowchart LR
    Triggers["Triggers: Cron, Webhooks/CloudEvents, K8s Watches, Log/PodLog, Metric, HTTP Poll, GUI/API/MCP"] --> PreCheck["$0 Deterministic Pre-Checks"]
    PreCheck -->|"Fail / Evidence"| Reconcilers
    subgraph Control["Trusted Control Plane (faber-controller)"]
        Reconcilers["CR Reconcilers (9 CRDs: Profiles, PolicyTemplate, TargetCluster, GitOpsRepository, MaintenancePolicy, RemediationRun)"]
        Engine["Agent Engine + Starlark Code Mode (pkg/engine -> internal/engine)"]
        Gates["Hard Diff Gates + Verifier + Trust Gradient + Post-Check"]
        Store["Persistence (SQLite WAL or PostgreSQL HA + LISTEN/NOTIFY)"]
        UI["Embedded Web GUI (optional read-only/headless) + REST/SSE API + /v1/invoke + /mcp + /metrics"]
        Audit["Immutable JSONL Audit Logger"]
        Reconcilers --> Engine
        Engine --> Gates
        Reconcilers --> Store
        Reconcilers --> Audit
        UI --> Store
        UI --> Audit
    end
    subgraph Sandbox["Untrusted Execution Plane (agent-sandbox, gVisor recommended)"]
        SB["Ephemeral SandboxClaim (zero secrets, egress: [], offline kubeconform)"]
    end
    Engine -->|"sandboxd HTTP :8080 + gRPC :9090"| SB
    Gates -->|"Optional WaitingApproval checkpoint"| UI
    Gates -->|"PR, Issue, Webhook, or opt-in K8sAction"| Forge["GitHub / GitLab / Forgejo / Gitea / Cluster"]
```

## Custom Resources (`faberops.dev/v1alpha1`)

Faber exposes 9 orthogonal namespaced CRDs so shared profiles, organizational templates, and remote cluster targets stay decoupled from per-repository and per-job policies. See the generated [CRD API Reference](../reference/api.md) for every field and CEL validation rule.

- **`ModelProfile`** (`mprofile`, `mprof`): Declares reusable LLM endpoint, API key Secret reference, primary/fallback/verifier models, reasoning effort, output token ceiling, and default governor limits. Setting `spec.default: true` marks one `ModelProfile` per namespace as the automatic namespace default for policies without explicit or repository-inherited model profiles.
- **`ToolProfile`** (`tprofile`, `tprof`): Declares reusable Streamable HTTP MCP tool servers, scoped read-only Kubernetes inspection rules (including optional `cluster` targeting via `targetClusterRefs`, unconditionally denying core `v1` `Secret` access and deduplicating equivalent Kubernetes scopes automatically), optional hermetic Starlark Code Mode (`spec.codeMode`), SSRF-guarded read-only `oci` and `httpFetch` tools, and optional zero-egress sandbox variant or template selection (`spec.sandbox`). Supports `spec.default: true` per namespace. See [Specialized Zero-Egress Sandbox Variants](../guides/sandbox-variants.md) and [Multi-Cluster Inspection and Federated Fleet](../guides/multicluster-and-fleet.md).
- **`NotificationProfile`** (`fnp`): Declares reusable outbound notification targets (Webhook, Matrix, Slack, Discord, Apprise) and supports `spec.default: true` per namespace. Effective notifications resolve in ordered layers merged by `target.name` across namespace defaults, `GitOpsRepository.spec.defaultNotificationProfileRefs`, `PolicyTemplate`, and `MaintenancePolicy`.
- **`ActionProfile`** (`fap`, `aprof`): Declares reusable output action destinations (`openPR` including `draft`, `autoMerge`, `commentOnPR`, `pushToPR`, `createIssue`, signed `webhook`, and opt-in scoped `k8sAction`), progressive Trust Gradient mode (`Observe`, `HITL`, `AITL`, `Auto`), recurring `changeFreeze` windows, `postCheck` recovery verification with automated rollback and AITL-to-HITL demotion, and optional `approvers` (`OwnerACLConfig`) ownership ACLs and multi-approval quorums. Supports `spec.default: true` per namespace. See [Actions, Trust Gradient, and Safety Controls](../guides/actions-and-trust.md) and [Ownership ACLs, Multi-Approval Quorums, and Verified Identity](../guides/acls-and-ownership.md).
- **`PolicyTemplate`** (`fpt`): Declares a reusable organizational `MaintenancePolicy` template that can optionally extend a compiled-in `PolicyPreset`, supply default `spec.correlation` and `spec.owners` settings, and be referenced by `MaintenancePolicy.spec.templateRef`. Resolution layers compiled-in preset, `PolicyTemplate.spec`, and `MaintenancePolicy.spec` overrides.
- **`TargetCluster`** (`ftc`, `tcluster`): Declares a remote Kubernetes cluster registered via same-namespace `kubeconfigSecretRef` or `endpoint` (with bearer token Secret and optional CA Secret), read-only by default (`spec.readOnly`), with `allowedNamespaces` boundaries and credential-versioned client pooling. See [Multi-Cluster Inspection and Federated Fleet](../guides/multicluster-and-fleet.md).
- **`GitOpsRepository`** (`gitopsrepo`, `grepo`): Declares the target Git repository, forge provider (`github`, `gitlab`, `forgejo`, `gitea`), credentials Secret reference, Layer 1 repository standards, closed-loop active learning settings (`spec.learning`), default `ModelProfile`/`ToolProfile`/`NotificationProfile` references, default validation profiles/commands, and repository-wide hard guardrails.
- **`MaintenancePolicy`** (`mpolicy`, `mp`): Declares triggers (Cron, Webhook/CloudEvents, Kubernetes watches, `logQuery`, `podLog`, `metricQuery`, `httpPoll`), `$0` deterministic `preChecks`, watch storm guards (`settleWindow`, `maxQueuedRuns`), short-window cross-service incident correlation (`spec.correlation`), optional `spec.preset` or `spec.templateRef` (mutually exclusive), `shadowMode`, `trustMode`, `actionProfileRefs`, model/tool/notification overrides, hard execution budgets (`maxSteps`, input/output tokens, USD cost, wall timeout), Tier 1 sandbox configuration, diff policy, and deterministic CEL routing rules. See [Triggers and Zero-Cost Pre-Checks](../guides/triggers-and-prechecks.md) and [Active Learning and Cross-Service Incident Correlation](../guides/active-learning-and-correlation.md).
- **`RemediationRun`** (`remrun`, `rr`): Immutable audit record for one execution with phases `Pending`, `Settling`, `Running`, `Verifying`, `WaitingApproval`, `Succeeded`, `Failed`, `Skipped`, and `Cancelled`, plus optional compact `status.correlation` metadata when multiple trigger events were merged into one run. Large outputs over 64 KiB are automatically compacted off etcd into the backing store so `RemediationRun.status` stays strictly under 64 KiB.

## Multi-Tenancy and Namespace Scoping

Faber supports both cluster-wide operations and strict single-namespace or multi-namespace tenancy:

- **Watched Namespaces (`--watch-namespace`)**: Restricts controller caches, Kubernetes watches, webhooks, `/v1/invoke`, `/mcp`, and HTTP API list/detail/mutation endpoints strictly to the configured namespaces (configured in Helm via `controller.watchNamespaces`).
- **Namespaced RBAC Mode (`rbac.namespaced=true`)**: Deploys a single namespace-scoped `Role` and `RoleBinding` with zero `ClusterRole` or `ClusterRoleBinding` resources and automatically scopes `--watch-namespace` to the release namespace.
- **Same-Namespace Reference Isolation**: Cross-namespace `repositoryRef`, `secretRef`, and `sandbox.templateRef` references are denied by default (`--allow-cross-namespace-refs=false`), and `--namespace-max-cost-usd-24h` bounds rolling 24-hour LLM spend per namespace.
- **RBAC Pre-Flight (`SelfSubjectAccessReview`)**: On `MaintenancePolicy` reconciliation, Faber checks whether its ServiceAccount holds the required read verbs for watched and inspected Kubernetes resources (scoped to the watched namespace when namespaced) and surfaces actionable `MissingRBAC` status conditions.

## Execution Tiers

- **Tier 0 (Read-Only Investigation and Triage)**: Uses the LLM client (with deterministic prompt prefix caching and 429/5xx model fallback), external `Governor` hard caps, strict JSON Schema input/output validation with single-turn repair, read-only Kubernetes tools (which unconditionally refuse `Secret` access), and allowlisted Streamable HTTP MCP tools. No sandbox is provisioned.
- **Tier 1 (Isolated Code Edit and Validation)**: Before the ReAct loop starts, the operator downloads a repository archive from the configured forge, prepares an offline baseline plus recent commit history bundle, creates a `v1beta1` `SandboxClaim` (binding to a 0-replica `SandboxWarmPool` and `SandboxTemplate`, either base `faber-validator` or an opt-in specialized variant such as `faber-validator-security` or `faber-validator-iac` via [Specialized Zero-Egress Sandbox Variants](../guides/sandbox-variants.md)), connects directly to `sandboxd` over `ConnectivityInClusterService` (HTTP `:8080` + gRPC `:9090`, no `sandbox-router` pod), and injects the archive into `/workspace`. Inside `BeforeSandboxClose`, the operator runs configured offline validation profiles and commands, extracts the unified diff and changed file set operator-side against the clean baseline, tears down the sandbox, runs hard operator-side diff gates and an optional independent verifier turn, and then either pauses in `WaitingApproval` or opens/updates a PR or MR.

## Three-Layer Context Model

1. **Layer 1 (Pinned Standards and Learned Rules)**: ~1 to 2 KiB of curated repository conventions declared on `GitOpsRepository.spec.context` (`inline` or `configMapRef`), plus merged `.faber/rules.md` learned rules (auto-fetched from the default branch and capped at `2048` bytes), pinned in the cached prompt prefix.
2. **Layer 2 (Local History and Comments)**: Inline `# Note:` comments in repository files plus recent commit rationale replayed into the offline git repository inside `/workspace` so `git log -n 10 -- <path>` works with zero network egress.
3. **Layer 3 (Target-Scoped Past Runs and Active Learning)**: Recent outcomes and operator approval/rejection lessons queried from `internal/store` for the target path or dedupe key. Closed-loop active learning distills `pr_review`, `pr_closed`, `pr_human_edit`, `hitl_rejection`, and `suggested_rule` signals into a single cooldown-capped `.faber/rules.md` PR on branch `agent/learning/rules-update`, never via silent self-mutation. See [Active Learning and Cross-Service Incident Correlation](../guides/active-learning-and-correlation.md).

## Public Go SDKs (`pkg/engine` and `pkg/trigger`)

External Go applications can embed Faber's bounded agent runtime and CloudEvents incident emitter directly without Kubernetes or GitOps dependencies:

- `github.com/faberops/faber/pkg/engine` (Apache-2.0): Exports `Runner`, `RunRequest`, `RunResult`, `Event`, `EventSink`, `LLMClient`, `OpenAIClient`, `AnthropicClient`, `Governor`, `Tool`, `MCPClient`, `Sandbox`, `StrictSchema`, `CodeModeConfig`, `OCIToolkit`, and `HTTPFetchToolkit`.
- `github.com/faberops/faber/pkg/trigger` (Apache-2.0, stdlib-only): Exports `Client`, `ClientConfig`, `IncidentEvent`, and `EmitResult` for pushing signed `dev.faberops.app.incident` CloudEvents v1.0 payloads to Faber.

See [Starlark Code Mode, Built-In Read-Only Tools, and Go SDKs](../guides/codemode-and-sdk.md) for usage examples.
