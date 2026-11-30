# Helm Chart Values Reference

`faber` publishes a Cosign-signed OCI Helm chart at `oci://ghcr.io/faberops/charts/faber`. Values are validated against `charts/faber/values.schema.json`.

## Installing and Upgrading

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.0 \
  --namespace faber \
  --create-namespace
```

One-command Tier 1 install (bundles `kubernetes-sigs/agent-sandbox` CRDs, `agent-sandbox-controller` with extensions enabled, and Faber's `SandboxTemplate` and zero-replica `SandboxWarmPool`):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.0 \
  --namespace faber \
  --create-namespace \
  --set agentSandbox.enabled=true \
  --set sandbox.enabled=true
```

Multi-tenant namespaced install (zero `ClusterRole` or `ClusterRoleBinding`, controller automatically watches only the release namespace):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.0 \
  --namespace team-a \
  --create-namespace \
  --set rbac.namespaced=true
```

## Core Deployment and Image

| Key | Default | Description |
| --- | --- | --- |
| `replicaCount` | `1` | Controller replicas. Must be `1` when `store.driver` is `sqlite`, or `2+` when `store.driver` is `postgres`. |
| `image.repository` | `ghcr.io/faberops/faber-controller` | Operator container image repository. |
| `image.tag` | `""` | Image tag override (defaults to chart `appVersion`). |
| `image.pullPolicy` | `IfNotPresent` | Container image pull policy. |
| `resources.requests.cpu` | `10m` | Controller CPU request. |
| `resources.requests.memory` | `64Mi` | Controller memory request. |
| `resources.limits.memory` | `256Mi` | Controller memory limit. |
| `nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `{}` | Pod scheduling constraints (for example pinning off memory-tight nodes). |

## Controller Flags (`controller.*`)

| Key | Default | Description |
| --- | --- | --- |
| `controller.logLevel` | `info` | Structured slog level (`debug`, `info`, `warn`, `error`). |
| `controller.publicUrl` | `https://faber.example.com` | External base URL for run deep links in notifications. |
| `controller.apiPort` | `8080` | HTTP API, Web GUI, SSE, `/v1/invoke`, `/mcp`, and `/webhooks/*` port. |
| `controller.healthProbePort` | `8081` | `/healthz` and `/readyz` probe port. |
| `controller.metricsPort` | `9090` | Prometheus `/metrics` port. |
| `controller.prSyncInterval` | `10m` | Interval for syncing open PR/MR states and review feedback (`0` disables). |
| `controller.approvalSweepInterval` | `1m` | Interval for expiring overdue `WaitingApproval` checkpoints (`0` disables). |
| `controller.globalMaxCostUsd24h` | `0` | Rolling 24h global USD spend cap (`0` disables). |
| `controller.namespaceMaxCostUsd24h` | `0` | Rolling 24h per-namespace USD spend cap (`0` disables). |
| `controller.allowCrossNamespaceRefs` | `false` | Permit `MaintenancePolicy` `sandbox.templateRef` to reference another namespace. |
| `controller.auditLogPath` | `""` | Immutable JSONL audit sink: `""` (memory ring), `stdout`, or a writable file path. |
| `controller.retentionDays` | `90` | Days to retain terminal run records and artifacts (`0` disables pruning). |
| `controller.retentionInterval` | `6h` | Background retention pruning and SQLite WAL compaction interval. |
| `controller.otelEndpoint` | `""` | Optional OTLP HTTP tracing endpoint. |
| `controller.attribution.enabled` | `true` | Append `Co-authored-by` commit trailers and PR footer attribution by default (overridable per `GitOpsRepository.spec.attribution`). |
| `controller.attribution.name` | `FaberOps` | Default `Co-authored-by` author name for automated commits. |
| `controller.attribution.email` | `noreply@faberops.dev` | Default `Co-authored-by` email address for automated commits. |
| `controller.watchNamespaces` | `[]` | Optional list of namespaces passed via `--watch-namespace=<comma-joined-list>`. When empty and `rbac.namespaced=true`, the chart automatically passes `--watch-namespace=<release namespace>`. |
| `controller.extraArgs` / `controller.extraEnv` | `[]` | Additional CLI flags or environment variables passed to the controller container. |

## Authentication (`auth.*`)

| Key | Default | Description |
| --- | --- | --- |
| `auth.mode` | `none` | Native HTTP API authentication mode (`none`, `oidc`, or `k8s`). |
| `auth.oidc.issuerUrl` | `""` | OIDC issuer URL (required when `auth.mode=oidc`). |
| `auth.oidc.audience` | `""` | Expected JWT `aud` claim (required when `auth.mode=oidc`). |
| `auth.oidc.jwksUrl` | `""` | Optional JWKS endpoint overriding OIDC discovery. |
| `auth.oidc.usernameClaim` | `email` | JWT claim used as principal subject (falls back to `sub`). |

## Persistence and Leader Election (`store.*`, `persistence.*`, `leaderElection.*`)

| Key | Default | Description |
| --- | --- | --- |
| `store.driver` | `sqlite` | Persistence backend (`sqlite` or `postgres`). |
| `store.sqlite.path` | `/data/faber.db` | Database path inside the mounted PVC for `sqlite`. |
| `store.postgres.existingSecret` | `""` | Existing Secret holding the PostgreSQL DSN (plaintext DSNs are disallowed). |
| `store.postgres.secretKey` | `dsn` | Key inside `existingSecret` containing the PostgreSQL DSN. |
| `leaderElection.enabled` | `null` | `null` auto-enables for `postgres` and disables for `sqlite`, or set `true`/`false`. |
| `leaderElection.id` | `faber-controller.faberops.dev` | Lease object name for leader election. |
| `leaderElection.namespace` | `""` | Optional Lease namespace (defaults to pod namespace). |
| `persistence.enabled` | `true` | Provision a PVC when `store.driver` is `sqlite`. |
| `persistence.size` | `2Gi` | PVC storage request. |
| `persistence.storageClassName` | `""` | Optional StorageClass name. |
| `persistence.existingClaim` | `""` | Reuse an existing PVC instead of creating one. |

## RBAC, NetworkPolicy, Observability, and Gateway

| Key | Default | Description |
| --- | --- | --- |
| `rbac.create` | `true` | Create least-privilege Role and ClusterRole resources. |
| `rbac.namespaced` | `false` | Omit `ClusterRole` and `ClusterRoleBinding` and fold `faberops.dev` CRD and read-only workload inspection rules into the namespace-scoped `Role`. Automatically sets `--watch-namespace=<release namespace>` unless `controller.watchNamespaces` is set. Incompatible with `auth.mode=k8s`. |
| `rbac.argocdReadOnly` | `false` | Add read-only RBAC (`get`, `list`, `watch`) for `argoproj.io` `applications` and `applicationsets`. |
| `rbac.extraClusterRules` | `[]` | Optional extra `ClusterRole` PolicyRules (ignored when `rbac.namespaced=true`). |
| `rbac.extraNamespaceRules` | `[]` | Optional extra `Role` PolicyRules scoped to the release namespace. |
| `networkPolicy.enabled` | `true` | Deploy operator NetworkPolicy restricting ingress and egress. |
| `networkPolicy.defaultDenyNamespace` | `false` | Optional namespace-wide default-deny NetworkPolicy. |
| `networkPolicy.llmNamespaces` | `["ai"]` | Namespaces hosting LiteLLM and HTTP MCP endpoints reachable by the controller. |
| `networkPolicy.llmPorts` | `[4000, 8080, 8081]` | TCP ports allowed toward `llmNamespaces`. |
| `networkPolicy.allowPublicHTTPS` | `true` | Allow TCP `443` egress to public forge APIs while blocking RFC1918, CGNAT/tailnet, and link-local CIDRs. |
| `networkPolicy.extraEgress` | `[]` | Additional egress rules (for example PostgreSQL TCP `5432`). |
| `serviceMonitor.enabled` | `false` | Deploy a Prometheus `ServiceMonitor`. |
| `prometheusRule.enabled` | `false` | Deploy `PrometheusRule` alerts for failures, spend spikes, and circuit breakers. |
| `grafanaDashboard.enabled` | `false` | Deploy the bundled Grafana dashboard ConfigMap (and optional `GrafanaDashboard` CR). |
| `httpRoute.enabled` | `false` | Deploy a Gateway API `HTTPRoute` (default hostname `faber.example.com`). |

## Grafana Dashboard (`grafanaDashboard.*`)

| Key | Default | Description |
| --- | --- | --- |
| `grafanaDashboard.enabled` | `false` | Render a `ConfigMap` containing the bundled `faber.json` Grafana dashboard. |
| `grafanaDashboard.configMapName` | `""` | Optional `ConfigMap` name override (defaults to `<fullname>-dashboard`). |
| `grafanaDashboard.labels` | `{}` | Additional labels added to the dashboard `ConfigMap`. |
| `grafanaDashboard.annotations` | `{}` | Additional annotations added to the dashboard `ConfigMap`. |
| `grafanaDashboard.sidecar.enabled` | `true` | Add the Grafana sidecar discovery label (and optional folder annotation) to the `ConfigMap`. |
| `grafanaDashboard.sidecar.label` | `grafana_dashboard` | Sidecar discovery label key on the `ConfigMap`. |
| `grafanaDashboard.sidecar.labelValue` | `"1"` | Sidecar discovery label value on the `ConfigMap`. |
| `grafanaDashboard.sidecar.folder` | `""` | Optional Grafana folder annotation value when `sidecar.enabled` is `true`. |
| `grafanaDashboard.sidecar.folderAnnotation` | `grafana_folder` | Annotation key used for `grafanaDashboard.sidecar.folder`. |
| `grafanaDashboard.grafanaOperator.enabled` | `false` | Also render a `grafana.integreatly.org/v1beta1` `GrafanaDashboard` CR referencing the `ConfigMap`. |
| `grafanaDashboard.grafanaOperator.allowCrossNamespaceImport` | `true` | Value for `spec.allowCrossNamespaceImport` on the `GrafanaDashboard` CR. |
| `grafanaDashboard.grafanaOperator.folder` | `""` | Optional `spec.folder` on the `GrafanaDashboard` CR. |
| `grafanaDashboard.grafanaOperator.instanceSelector` | `{matchLabels: {dashboards: grafana}}` | `spec.instanceSelector` matching the target Grafana instance. |

## Tier 1 Sandbox (`sandbox.*`)

| Key | Default | Description |
| --- | --- | --- |
| `sandbox.enabled` | `false` | Deploy `v1beta1` `SandboxTemplate` and zero-replica `SandboxWarmPool` for `kubernetes-sigs/agent-sandbox`. |
| `sandbox.name` | `faber-validator` | Name of the `SandboxTemplate` and `SandboxWarmPool`. |
| `sandbox.warmPoolReplicas` | `0` | Pre-warmed sandbox pod count (`0` for zero idle RAM). |
| `sandbox.runtimeClassName` | `""` | Optional RuntimeClass for sandbox pods. Omitted when empty for universal cluster compatibility (EKS, GKE, AKS, kind). Set to `gvisor` (recommended for production kernel hardening) when a gVisor RuntimeClass is installed. |
| `sandbox.image.repository` | `ghcr.io/faberops/faber-sandbox` | Offline validator sandbox image. |
| `sandbox.image.tag` | `""` | Tag override (defaults to chart `appVersion`). |
| `sandbox.resources.requests.memory` | `256Mi` | Sandbox memory request (`limits.memory` defaults to `1Gi`). |
| `sandbox.workspaceSizeLimit` | `1Gi` | Ephemeral `/workspace` emptyDir size limit. |
| `sandbox.tmpSizeLimit` | `256Mi` | Ephemeral `/tmp` emptyDir size limit. |

## Agent Sandbox Subchart (`agentSandbox.*`)

Faber vendors the upstream `kubernetes-sigs/agent-sandbox` Helm chart (`v1.0.12`, chart `0.1.5`, Apache-2.0) under `charts/faber/charts/agent-sandbox/` with alias `agentSandbox`. It is disabled by default so clusters that already run `agent-sandbox` suffer zero CRD or controller conflicts. Any upstream `agent-sandbox` chart value can be passed under `agentSandbox.*`.

| Key | Default | Description |
| --- | --- | --- |
| `agentSandbox.enabled` | `false` | Install the bundled `kubernetes-sigs/agent-sandbox` CRDs and `agent-sandbox-controller`. Pair with `sandbox.enabled=true` for a one-command Tier 1 setup. |
| `agentSandbox.image.tag` | `"v1.0.12"` | Pinned `agent-sandbox-controller` image tag (kept in sync with `sandbox-image/Dockerfile`). |
| `agentSandbox.controller.extensions` | `true` | Pass `--extensions=true` to enable `SandboxTemplate`, `SandboxWarmPool`, and `SandboxClaim` controllers. |
| `agentSandbox.resources` | `requests: 10m / 64Mi`, `limits: 256Mi` | Resource requests and memory limit for `agent-sandbox-controller`. |
| `agentSandbox.podSecurityContext` | `runAsNonRoot: true`, `seccompProfile: RuntimeDefault` | Hardened pod security context for `agent-sandbox-controller`. |
| `agentSandbox.containerSecurityContext` | `runAsNonRoot: true`, `allowPrivilegeEscalation: false`, `drop: [ALL]`, `seccompProfile: RuntimeDefault` | Hardened container security context for `agent-sandbox-controller`. |
