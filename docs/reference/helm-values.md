# Helm Chart Values Reference

Faber publishes a Cosign-signed OCI Helm chart at `oci://ghcr.io/faberops/charts/faber`. Values are validated against `charts/faber/values.schema.json` and parity-checked against `charts/faber/values.yaml` by `make check-docs`.

## Installing and Upgrading

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.4.7 \
  --namespace faber \
  --create-namespace
```

One-command Tier 1 install (bundles `kubernetes-sigs/agent-sandbox` CRDs, `agent-sandbox-controller` with extensions enabled, and Faber's `SandboxTemplate` and zero-replica `SandboxWarmPool`):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.4.7 \
  --namespace faber \
  --create-namespace \
  --set agentSandbox.enabled=true \
  --set sandbox.enabled=true
```

Multi-tenant namespaced install (zero `ClusterRole` or `ClusterRoleBinding`, controller automatically watches only the release namespace):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.4.7 \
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

## Proba Console Access (`ui.*`)

The chart omits `--ui-enabled`, `--ui-read-only` and `--learning` from controller container args while `ui.enabled`, `ui.readOnly` and `learning.enabled` stay at their defaults. Each flag is rendered only when set to a non-default value. The controller serves no browser UI itself. These keys govern requests that carry `X-Faber-Origin: ui`, which the Proba proxy sets on every request.

| Key | Default | Description |
| --- | --- | --- |
| `ui.enabled` | `true` | Accept Proba console requests on the controller API. Set to `false` to pass `--ui-enabled=false`, which refuses every `X-Faber-Origin: ui` request with HTTP `403` and skips the Proba Deployment. CRDs, `faberctl` and the HTTP API stay active. |
| `ui.readOnly` | `false` | Keep Proba read-only. Set to `true` to pass `--ui-read-only=true`, which refuses mutating Proba requests (approve, reject, cancel, pause) with HTTP `403` while every view stays readable and CLI or API mutations keep working. |

## Proba Web Console (`proba.*`)

Proba is the Faber web console, shipped as `ghcr.io/faberops/proba`. It runs as its own unprivileged nginx Deployment (uid `101`, read-only root filesystem, no ServiceAccount token, no secrets) that serves the static console and proxies only `/api/v1` and the `/api/v1/events` stream to the controller Service. It renders when both `proba.enabled` and `ui.enabled` are `true`. Without an Ingress or HTTPRoute, open it with `faberctl proba`.

| Key | Default | Description |
| --- | --- | --- |
| `proba.enabled` | `true` | Render the Proba Deployment, Service and NetworkPolicy. |
| `proba.replicaCount` | `1` | Proba replicas. The pods are stateless. |
| `proba.image.repository` | `ghcr.io/faberops/proba` | Proba image repository. |
| `proba.image.tag` | `""` | Image tag override. Defaults to the chart `appVersion`. |
| `proba.image.digest` | `""` | Optional immutable `sha256:` digest appended to the image reference. |
| `proba.image.pullPolicy` | `IfNotPresent` | Image pull policy. |
| `proba.podAnnotations` | `{}` | Extra Proba pod annotations. |
| `proba.podLabels` | `{}` | Extra Proba pod labels. |
| `proba.resources.requests.cpu` | `10m` | CPU request. |
| `proba.resources.requests.memory` | `16Mi` | Memory request. |
| `proba.resources.limits.memory` | `64Mi` | Memory limit. |
| `proba.nodeSelector` | `{}` | Node selector for Proba pods. |
| `proba.tolerations` | `[]` | Tolerations for Proba pods. |
| `proba.affinity` | `{}` | Affinity for Proba pods. |
| `proba.service.type` | `ClusterIP` | Service type of `<fullname>-proba`. |
| `proba.service.port` | `80` | Service port, forwarded to container port `8080`. |
| `proba.service.annotations` | `{}` | Service annotations. |
| `proba.ingress.enabled` | `false` | Render an `Ingress` for Proba. |
| `proba.ingress.className` | `""` | `ingressClassName` of the Ingress. |
| `proba.ingress.annotations` | `{}` | Ingress annotations. |
| `proba.ingress.hosts` | `["proba.example.com"]` | Hosts routed to Proba. |
| `proba.ingress.tls` | `[]` | Ingress TLS entries. |
| `proba.httpRoute.enabled` | `false` | Render a Gateway API `HTTPRoute` for Proba. |
| `proba.httpRoute.annotations` | `{}` | HTTPRoute annotations. |
| `proba.httpRoute.labels` | `{}` | HTTPRoute labels. |
| `proba.httpRoute.parentRefs` | `[]` | Gateway `parentRefs` of the HTTPRoute. |
| `proba.httpRoute.hostnames` | `["proba.example.com"]` | Hostnames matched by the HTTPRoute. |
| `proba.networkPolicy.ingressFrom` | `[]` | Peers allowed to reach Proba on `8080` when `networkPolicy.enabled` is `true`. Empty allows any peer. Egress is always limited to DNS and the controller API port. |

## Active Learning (`learning.*`)

| Key | Default | Description |
| --- | --- | --- |
| `learning.enabled` | `true` | Enable closed-loop active learning from PR reviews, closed PRs, human commits on Faber branches, HITL rejections, and agent-suggested rules. Omitted at default `true` for chart-first upgrade compatibility, and passes `--learning=false` only when set to `false`. See [Active Learning and Incident Correlation](../guides/active-learning-and-correlation.md). |

## Operational Memory (`memory.*`)

| Key | Default | Description |
| --- | --- | --- |
| `memory.enabled` | `false` | Enable slim SQLite FTS5 and PostgreSQL `tsvector` operational memory with Gold, Silver, and Bronze quarantine, PII and secret redaction, and cascading forget. Omitted at default `false` for chart-first upgrade compatibility, and passes `--memory-enabled=true` only when set to `true`. Individual Automations opt in via `spec.memory: true`. |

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
| `auth.trustedProxy.userHeader` | `""` | Optional trusted reverse-proxy header carrying the authenticated username or email (for example `Remote-User` from Authelia, Authentik, or Tailscale). Omitted from controller args when empty for chart-first upgrade compatibility. Only set when `controller.apiPort` is reachable exclusively through your trusted ingress proxy. See [Ownership ACLs and Verified Identity](../guides/acls-and-ownership.md). |
| `auth.trustedProxy.groupsHeader` | `""` | Optional trusted reverse-proxy header carrying comma-separated user groups (for example `Remote-Groups`). Omitted from controller args when empty. |

## Approval Ownership Admission Policy (`acl.*`)

| Key | Default | Description |
| --- | --- | --- |
| `acl.validatingAdmissionPolicy.enabled` | `false` | Render a cluster-scoped `admissionregistration.k8s.io/v1` `ValidatingAdmissionPolicy` and `ValidatingAdmissionPolicyBinding` (`Action: Deny`) preventing cluster users from forging `faberops.dev/approval-actor` via `kubectl annotate` on `RemediationRun` updates. Requires Kubernetes 1.30+ with `admissionregistration.k8s.io/v1` enabled. See [Ownership ACLs and Verified Identity](../guides/acls-and-ownership.md). |
| `acl.validatingAdmissionPolicy.controllerServiceAccount` | `""` | Optional controller ServiceAccount username exempted from the admission policy via `matchConditions`. Defaults to `system:serviceaccount:<release-namespace>:<serviceAccountName>`. |

## Federated Fleet (`fleet.*`)

To preserve chart-first upgrade compatibility, `--fleet-role` and spoke sync flags are omitted from controller container args whenever `fleet.role` remains `standalone`. See [Multi-Cluster Inspection and Federated Fleet](../guides/multicluster-and-fleet.md).

| Key | Default | Description |
| --- | --- | --- |
| `fleet.role` | `standalone` | Federated Fleet topology role: `standalone` (single-cluster default), `hub`, or `spoke`. |
| `fleet.hubUrl` | `""` | Fleet Hub base URL for outbound spoke heartbeats, summary pushes, and command polling (required when `fleet.role=spoke`). |
| `fleet.clusterId` | `""` | Stable unique cluster identifier reported to the Fleet Hub (required when `fleet.role=spoke`). |
| `fleet.displayName` | `""` | Optional human-friendly cluster display name shown in the Fleet Hub UI (used when `fleet.role=spoke`). |
| `fleet.region` | `""` | Optional cluster region label shown in the Fleet Hub UI (used when `fleet.role=spoke`). |
| `fleet.syncInterval` | `"15s"` | Interval between outbound spoke heartbeat and summary sync pushes (used when `fleet.role=spoke`). |
| `fleet.tokenExistingSecret` | `""` | Name of an existing Secret in the release namespace holding the shared Fleet bearer token (required when `fleet.role` is `hub` or `spoke`). Plaintext tokens are intentionally disallowed in `values.yaml`. |
| `fleet.tokenSecretKey` | `"token"` | Secret key inside `fleet.tokenExistingSecret` injected into the controller pod as `FABER_FLEET_TOKEN`. |

## Catalog Sources (`catalog.*`)

To preserve chart-first upgrade compatibility, `--catalog-source`, `--catalog-refresh-interval`, and `FABER_CATALOG_TOKEN` are omitted from the controller pod specification when left empty. By default, Faber serves only the embedded core catalog with zero outbound network calls. See [FaberOps Catalogs](../guides/catalogs.md).

| Key | Default | Description |
| --- | --- | --- |
| `catalog.sources` | `[]` | Optional list of OCI or local catalog sources served by the Web UI Catalog Browser and `/api/v1/catalog` API (for example `["oci://ghcr.io/faberops/catalog:v1"]`). Leave empty to serve only the embedded starter packs with zero network calls. |
| `catalog.refreshInterval` | `""` | Optional cache refresh interval for external catalog sources (for example `"15m"`). Leave empty to use the controller default (`15m`). |
| `catalog.registryAuthExistingSecret` | `""` | Name of an existing Secret in the release namespace holding the OCI registry pull token (`token` or `user:password`) for private catalog sources. Plaintext tokens are intentionally disallowed in `values.yaml`. |
| `catalog.registryAuthSecretKey` | `"token"` | Secret key inside `catalog.registryAuthExistingSecret` injected into the controller pod as `FABER_CATALOG_TOKEN`. |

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
| `networkPolicy.kubeAPIServerPorts` | `[443, 6443]` | TCP ports allowed for Kubernetes API server egress (`443` for managed control planes such as GKE, EKS, and AKS where `kubernetes.default.svc` DNATs to `443`, and `6443` for kubeadm, Talos, k3s, and kind). |
| `networkPolicy.kubeAPIServerCIDRs` | `[]` | Optional CIDR allowlist for Kubernetes API server egress (for example `["10.128.0.2/32"]`). When empty, renders a destination-free port rule so Cilium clusters can reach host and `kube-apiserver` endpoints alongside managed control planes. |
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
| `sandbox.variants.security.enabled` | `false` | Deploy the opt-in zero-egress security validator `SandboxTemplate` and zero-replica `SandboxWarmPool` (`trivy config`, `kyverno`, `pluto`, offline `kubeconform`). Rendered only when `sandbox.enabled` is also `true`. See [Specialized Sandbox Variants](../guides/sandbox-variants.md). |
| `sandbox.variants.security.templateName` | `faber-validator-security` | Name of the security variant `SandboxTemplate` and `SandboxWarmPool`. |
| `sandbox.variants.security.image.repository` | `ghcr.io/faberops/faber-sandbox-security` | Zero-egress security scanner sandbox image repository. |
| `sandbox.variants.security.image.tag` | `""` | Security sandbox image tag override (defaults to chart `appVersion`). |
| `sandbox.variants.security.image.digest` | `""` | Optional immutable image digest for the security sandbox image (for example `sha256:<hex>`). |
| `sandbox.variants.security.image.pullPolicy` | `IfNotPresent` | Image pull policy for the security sandbox container. |
| `sandbox.variants.iac.enabled` | `false` | Deploy the opt-in zero-egress IaC validator `SandboxTemplate` and zero-replica `SandboxWarmPool` (`tofu`, `tflint`). Rendered only when `sandbox.enabled` is also `true`. See [Specialized Sandbox Variants](../guides/sandbox-variants.md). |
| `sandbox.variants.iac.templateName` | `faber-validator-iac` | Name of the IaC variant `SandboxTemplate` and `SandboxWarmPool`. |
| `sandbox.variants.iac.image.repository` | `ghcr.io/faberops/faber-sandbox-iac` | Zero-egress IaC validator sandbox image repository. |
| `sandbox.variants.iac.image.tag` | `""` | IaC sandbox image tag override (defaults to chart `appVersion`). |
| `sandbox.variants.iac.image.digest` | `""` | Optional immutable image digest for the IaC sandbox image (for example `sha256:<hex>`). |
| `sandbox.variants.iac.image.pullPolicy` | `IfNotPresent` | Image pull policy for the IaC sandbox container. |
| `sandbox.variants.gitops.enabled` | `false` | Deploy the opt-in zero-egress GitOps diff validator `SandboxTemplate` and zero-replica `SandboxWarmPool` (`flate`, offline `kubeconform`, `pluto`, `yq`, `rg`, `fd`). Rendered only when `sandbox.enabled` is also `true`. See [Specialized Sandbox Variants](../guides/sandbox-variants.md). |
| `sandbox.variants.gitops.templateName` | `faber-validator-gitops` | Name of the GitOps diff variant `SandboxTemplate` and `SandboxWarmPool`. |
| `sandbox.variants.gitops.image.repository` | `ghcr.io/faberops/faber-sandbox-gitops` | Zero-egress GitOps diff validator sandbox image repository. |
| `sandbox.variants.gitops.image.tag` | `""` | GitOps diff sandbox image tag override (defaults to chart `appVersion`). |
| `sandbox.variants.gitops.image.digest` | `""` | Optional immutable image digest for the GitOps diff sandbox image (for example `sha256:<hex>`). |
| `sandbox.variants.gitops.image.pullPolicy` | `IfNotPresent` | Image pull policy for the GitOps diff sandbox container. |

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
