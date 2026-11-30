# Helm Chart Values Reference

Faber publishes a Cosign-signed OCI Helm chart at `oci://ghcr.io/faberops/charts/faber`. Values are validated against `charts/faber/values.schema.json` and parity-checked against `charts/faber/values.yaml` by `make check-docs`.

## Installing and Upgrading

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.1 \
  --namespace faber \
  --create-namespace
```

One-command Tier 1 install (bundles `kubernetes-sigs/agent-sandbox` CRDs, `agent-sandbox-controller` with extensions enabled, and Faber's `SandboxTemplate` and zero-replica `SandboxWarmPool`):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.1 \
  --namespace faber \
  --create-namespace \
  --set agentSandbox.enabled=true \
  --set sandbox.enabled=true
```

Multi-tenant namespaced install (zero `ClusterRole` or `ClusterRoleBinding`, controller automatically watches only the release namespace):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.1 \
  --namespace team-a \
  --create-namespace \
  --set rbac.namespaced=true
```

## Core Deployment, Image, and Scheduling

| Key | Default | Description |
| --- | --- | --- |
| `replicaCount` | `1` | Controller replicas. Must be `1` when `store.driver` is `sqlite`, or `2+` when `store.driver` is `postgres`. |
| `image.repository` | `ghcr.io/faberops/faber-controller` | Operator container image repository. |
| `image.tag` | `""` | Image tag override (defaults to chart `appVersion`). |
| `image.digest` | `""` | Optional immutable image digest (for example `sha256:<hex>`). |
| `image.pullPolicy` | `IfNotPresent` | Container image pull policy. |
| `imagePullSecrets` | `[]` | Image pull secrets for private registries. |
| `nameOverride` | `""` | Override the chart name component in generated resource names. |
| `fullnameOverride` | `""` | Override the full generated resource name. |
| `deploymentAnnotations` | `{}` | Additional annotations on the controller `Deployment`. |
| `podAnnotations` | `{}` | Additional annotations on controller pods. |
| `podLabels` | `{}` | Additional labels on controller pods. |
| `resources.requests.cpu` | `10m` | Controller CPU request. |
| `resources.requests.memory` | `64Mi` | Controller memory request. |
| `resources.limits.memory` | `256Mi` | Controller memory limit. |
| `nodeSelector` | `{}` | Pod node selector constraints. |
| `tolerations` | `[]` | Pod scheduling tolerations. |
| `affinity` | `{}` | Pod scheduling affinity rules (for example pinning off memory-tight nodes). |
| `topologySpreadConstraints` | `[]` | Pod topology spread constraints for multi-replica HA. |

## Security Contexts (`podSecurityContext.*`, `securityContext.*`)

| Key | Default | Description |
| --- | --- | --- |
| `podSecurityContext.runAsNonRoot` | `true` | Require non-root execution at pod level. |
| `podSecurityContext.runAsUser` | `65532` | Pod UID (`nonroot`). |
| `podSecurityContext.runAsGroup` | `65532` | Pod GID (`nonroot`). |
| `podSecurityContext.fsGroup` | `65532` | Volume filesystem group ID. |
| `podSecurityContext.fsGroupChangePolicy` | `OnRootMismatch` | Volume ownership change policy. |
| `podSecurityContext.seccompProfile.type` | `RuntimeDefault` | Pod seccomp profile type. |
| `securityContext.runAsNonRoot` | `true` | Require non-root execution on the controller container. |
| `securityContext.runAsUser` | `65532` | Controller container UID. |
| `securityContext.allowPrivilegeEscalation` | `false` | Disallow privilege escalation. |
| `securityContext.readOnlyRootFilesystem` | `true` | Mount root filesystem read-only. |
| `securityContext.capabilities.drop` | `["ALL"]` | Linux capabilities dropped from the container. |

## Controller Flags (`controller.*`)

| Key | Default | Description |
| --- | --- | --- |
| `controller.logLevel` | `info` | Structured slog level (`debug`, `info`, `warn`, `error`). |
| `controller.publicUrl` | `https://faber.example.com` | External base URL for run deep links in notifications and alerts. |
| `controller.apiPort` | `8080` | HTTP API, Web GUI, SSE, `/v1/invoke`, `/mcp`, and `/webhooks/*` port. |
| `controller.healthProbePort` | `8081` | `/healthz` and `/readyz` probe port. |
| `controller.metricsPort` | `9090` | Prometheus `/metrics` port. |
| `controller.prSyncInterval` | `10m` | Interval for syncing open PR/MR states and review feedback (`0` disables). |
| `controller.approvalSweepInterval` | `1m` | Interval for expiring overdue `WaitingApproval` checkpoints (`0` disables). |
| `controller.orphanSweepInterval` | `5m` | Interval for sweeping orphaned runs and interrupted sandbox claims (`0` disables). |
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
| `controller.extraArgs` | `[]` | Additional CLI flags passed to the controller container. |
| `controller.extraEnv` | `[]` | Additional environment variables passed to the controller container. |

## Embedded Web UI (`ui.*`)

| Key | Default | Description |
| --- | --- | --- |
| `ui.enabled` | `true` | Serve the embedded Hubble-style Web UI on `controller.apiPort` (`--ui-enabled`). Set to `false` to run headless with zero browser UI surface while keeping CRDs, `faberctl`, and the HTTP API active. |
| `ui.readOnly` | `false` | Restrict the embedded Web UI to read-only observability (`--ui-read-only`). Hides mutating UI controls and rejects browser-originated mutating requests (`X-Faber-Origin: ui`) with HTTP `403`, while keeping traces, scorecards, metrics, and CLI or API mutations available. |

## Dedicated Webhook Listener (`webhook.*`)

Run an isolated ingest-only listener when you want external alert or CI webhooks routed on a separate port with zero Web UI or `/api/v1/*` exposure.

| Key | Default | Description |
| --- | --- | --- |
| `webhook.separatePort` | `false` | Run a dedicated ingest-only HTTP listener (`--webhook-bind-address`) serving only `POST /webhooks/*` and `GET /healthz`. When `false`, webhooks stay on `controller.apiPort` and no extra webhook Service or HTTPRoute is rendered. |
| `webhook.port` | `8082` | Container listen port for the dedicated webhook listener when `webhook.separatePort` is `true` (must not collide with `apiPort`, `healthProbePort`, or `metricsPort`). |
| `webhook.ingressFrom` | `[]` | Optional `NetworkPolicy` ingress `from` peer rules allowed to reach `webhook.port` when `webhook.separatePort` is `true`. Leave empty to allow same-cluster or gateway access to `webhook.port`. |
| `webhook.service.type` | `ClusterIP` | Kubernetes `Service` type for `<fullname>-webhooks`. |
| `webhook.service.port` | `8082` | Service port exposed by `<fullname>-webhooks`. |
| `webhook.service.annotations` | `{}` | Additional annotations on the `<fullname>-webhooks` Service. |
| `webhook.httpRoute.enabled` | `false` | Render a dedicated Gateway API `HTTPRoute` targeting `<fullname>-webhooks` when `webhook.separatePort` is `true`. |
| `webhook.httpRoute.annotations` | `{}` | Additional annotations on the webhook `HTTPRoute`. |
| `webhook.httpRoute.labels` | `{}` | Additional labels on the webhook `HTTPRoute`. |
| `webhook.httpRoute.parentRefs` | `[]` | Gateway `parentRefs` for the webhook `HTTPRoute`. |
| `webhook.httpRoute.hostnames` | `["hooks.faber.example.com"]` | Hostnames matched by the webhook `HTTPRoute`. |
| `webhook.httpRoute.rules` | `[]` | Custom `HTTPRoute` rules override (defaults to forwarding `/webhooks` to `<fullname>-webhooks`). |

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
| `store.driver` | `sqlite` | Persistence backend: `sqlite` or `postgres`. |
| `store.sqlite.path` | `/data/faber.db` | SQLite WAL file path when `store.driver=sqlite`. |
| `store.postgres.existingSecret` | `""` | Required Secret name in the release namespace holding the PostgreSQL DSN when `store.driver=postgres`. Plaintext DSNs are disallowed. |
| `store.postgres.secretKey` | `dsn` | Key inside `store.postgres.existingSecret` containing the DSN. |
| `leaderElection.enabled` | `null` | `null` auto-enables for `postgres` and disables for `sqlite`, or set `true` or `false` explicitly. |
| `leaderElection.id` | `faber-controller.faberops.dev` | Kubernetes Lease lock name. |
| `leaderElection.namespace` | `""` | Optional Lease namespace override (defaults to release namespace). |
| `persistence.enabled` | `true` | Create a PersistentVolumeClaim when `store.driver=sqlite`. |
| `persistence.existingClaim` | `""` | Use an existing PersistentVolumeClaim instead of creating one. |
| `persistence.storageClassName` | `""` | StorageClass override for the SQLite PVC. |
| `persistence.accessModes` | `["ReadWriteOnce"]` | Access modes for the SQLite PVC. |
| `persistence.size` | `2Gi` | Requested storage capacity for the SQLite PVC. |
| `persistence.annotations` | `{}` | Additional annotations on the SQLite PVC. |
| `persistence.labels` | `{}` | Additional labels on the SQLite PVC. |

## ServiceAccount, RBAC, Service, NetworkPolicy, and HTTPRoute

| Key | Default | Description |
| --- | --- | --- |
| `serviceAccount.create` | `true` | Create a ServiceAccount for the controller. |
| `serviceAccount.name` | `""` | ServiceAccount name override (defaults to chart fullname). |
| `serviceAccount.annotations` | `{}` | Additional annotations on the ServiceAccount. |
| `serviceAccount.automountServiceAccountToken` | `true` | Mount the Kubernetes API token into the controller pod. |
| `rbac.create` | `true` | Create RBAC roles and bindings for the controller. |
| `rbac.namespaced` | `false` | Restrict all RBAC to a single namespace-scoped `Role` and `RoleBinding` with zero `ClusterRole` or `ClusterRoleBinding`. Automatically passes `--watch-namespace=<release namespace>` unless `controller.watchNamespaces` is set. Incompatible with `auth.mode=k8s`. |
| `rbac.argocdReadOnly` | `false` | Grant least-privilege read-only access (`get`, `list`, `watch`) to `argoproj.io` `applications` and `applicationsets`. |
| `rbac.extraClusterRules` | `[]` | Additional `ClusterRole` PolicyRules (used when `rbac.namespaced=false`, for example read-only ExternalSecrets or Certificates). |
| `rbac.extraNamespaceRules` | `[]` | Additional `Role` PolicyRules scoped strictly to the release namespace. |
| `rbac.writeRules` | `[]` | Strictly opt-in PolicyRules for read-write `K8sAction` policies (for example `rollout-restart`, `scale`, `delete-pod`, `cordon`, or `annotate`). Default workload RBAC stays strictly read-only for Tier 0 triage and Tier 1 GitOps PR remediation, so leave this empty unless you opt in to `ActionProfile.spec.k8sAction`. Appended to the `ClusterRole` when `rbac.namespaced=false`, or to the namespace-scoped `Role` when `rbac.namespaced=true`. For namespace-scoped writes in cluster mode, use `rbac.extraNamespaceRules` instead. |
| `service.type` | `ClusterIP` | Kubernetes Service type for the controller. |
| `service.httpPort` | `8080` | Service port exposing the HTTP API and embedded Web GUI. |
| `service.metricsPort` | `9090` | Service port exposing Prometheus `/metrics`. |
| `service.annotations` | `{}` | Additional annotations on the controller Service. |
| `networkPolicy.enabled` | `true` | Deploy a controller `NetworkPolicy`. |
| `networkPolicy.defaultDenyNamespace` | `false` | Deploy a namespace-wide default-deny `NetworkPolicy`. |
| `networkPolicy.llmNamespaces` | `["ai"]` | Namespaces hosting LiteLLM and HTTP MCP servers reachable by the controller. |
| `networkPolicy.llmPorts` | `[4000, 8080, 8081]` | TCP ports allowed toward `networkPolicy.llmNamespaces`. |
| `networkPolicy.allowPublicHTTPS` | `true` | Allow public TCP `443` egress for Git forges while blocking RFC1918, CGNAT/tailnet, and link-local CIDRs. |
| `networkPolicy.extraEgress` | `[]` | Additional egress rules (for example PostgreSQL TCP `5432` or OTLP TCP `4318`). |
| `httpRoute.enabled` | `false` | Deploy a Gateway API `HTTPRoute`. |
| `httpRoute.annotations` | `{}` | Additional annotations on the `HTTPRoute`. |
| `httpRoute.labels` | `{}` | Additional labels on the `HTTPRoute`. |
| `httpRoute.parentRefs` | `[]` | Gateway `parentRefs` for the `HTTPRoute`. |
| `httpRoute.hostnames` | `["faber.example.com"]` | Hostnames matched by the `HTTPRoute`. |
| `httpRoute.rules` | `[]` | Custom `HTTPRoute` rules override (defaults to forwarding all traffic to the HTTP service port). |

## Observability (`serviceMonitor.*`, `prometheusRule.*`, `grafanaDashboard.*`)

| Key | Default | Description |
| --- | --- | --- |
| `serviceMonitor.enabled` | `false` | Deploy a Prometheus `ServiceMonitor`. |
| `serviceMonitor.interval` | `30s` | Prometheus scrape interval. |
| `serviceMonitor.scrapeTimeout` | `10s` | Prometheus scrape timeout. |
| `serviceMonitor.labels` | `{}` | Additional labels on the `ServiceMonitor` (for example `release: kube-prometheus-stack`). |
| `serviceMonitor.annotations` | `{}` | Additional annotations on the `ServiceMonitor`. |
| `serviceMonitor.relabelings` | `[]` | Optional Prometheus target relabeling rules. |
| `serviceMonitor.metricRelabelings` | `[]` | Optional Prometheus metric relabeling rules. |
| `prometheusRule.enabled` | `false` | Deploy `PrometheusRule` alerts for failures, spend spikes, approvals, and circuit breakers. |
| `prometheusRule.additionalLabels` | `{}` | Additional labels on the `PrometheusRule` (for example `release: kube-prometheus-stack`). |
| `prometheusRule.annotations` | `{}` | Additional annotations on the `PrometheusRule`. |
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
| `sandbox.image.digest` | `""` | Optional immutable image digest (for example `sha256:<hex>`). |
| `sandbox.image.pullPolicy` | `IfNotPresent` | Sandbox container image pull policy. |
| `sandbox.resources.requests.cpu` | `100m` | Sandbox CPU request. |
| `sandbox.resources.requests.memory` | `256Mi` | Sandbox memory request. |
| `sandbox.resources.limits.cpu` | `"1"` | Sandbox CPU limit. |
| `sandbox.resources.limits.memory` | `1Gi` | Sandbox memory limit. |
| `sandbox.workspaceSizeLimit` | `1Gi` | Ephemeral `/workspace` emptyDir size limit. |
| `sandbox.tmpSizeLimit` | `256Mi` | Ephemeral `/tmp` emptyDir size limit. |
| `sandbox.nodeSelector` | `{}` | Sandbox pod node selector constraints. |
| `sandbox.tolerations` | `[]` | Sandbox pod scheduling tolerations. |
| `sandbox.affinity` | `{}` | Sandbox pod scheduling affinity rules. |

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
