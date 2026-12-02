# Triggers, Connectors, and Zero-Cost Pre-Checks

In `faberops.dev/v1beta1`, every external signal source is declared once as a typed **`Connector`** (`fconn`) and referenced from `Playbook.spec.triggers[]` and `Playbook.spec.preChecks[]`. This gives security teams a single egress inventory (`kubectl get fconn`) and keeps credentials out of playbooks.

To keep LLM spend at `$0.00` when systems are healthy, attach deterministic `spec.preChecks` to a `Playbook`. Faber evaluates pre-checks first and short-circuits healthy triggers before calling the model, tracking the exact skip rate in Shadow Scorecard.

## Trigger Types Overview

| Trigger | Spec Field | Use Case |
| --- | --- | --- |
| Normalized alert webhooks | `spec.triggers[].connector` (`alertmanager`, `grafana`, `pagerduty`) | Normalize Alertmanager, Grafana Alerting, and PagerDuty v3 / Events v2 webhooks into a uniform `AlertEnvelope` |
| Cilium eBPF Connectors | `spec.triggers[].connector` (`hubble`, `tetragon`) | Read kernel-level `DROPPED` flows, DNS errors, TCP RSTs, L7 5xx, and runtime security events over gRPC with no privileged Faber DaemonSet |
| Log backend query | `spec.triggers[].connector` (`victorialogs`, `loki`) | Poll VictoriaLogs or Loki with LogsQL/LogQL and curated `signaturePack` rules |
| Metric threshold | `spec.triggers[].connector` (`prometheus`) | Poll Prometheus or VictoriaMetrics with PromQL, CEL `condition`, and `forDuration` |
| Kubernetes watch | `spec.triggers[].kubernetes` | Watch any CRD or core resource with CEL `match` and 3-layer storm guards |
| Cron schedule | `spec.triggers[].cron` | Scheduled audits and hygiene runs with timezone and `concurrencyPolicy` |
| Dependency scan | `spec.triggers[].dependencyScan` | Zero-cost GitOps and Kubernetes dependency scanning with soak windows, lockstep groups, and fan-out rollout waves |
| Webhook and CloudEvents | `spec.triggers[].webhook` (`cloudEvent: true`) | Push signed `dev.faberops.app.incident` CloudEvents v1.0 payloads over HTTP |

See the [CRD API Reference](../reference/api.md#playbook) for full schema and CEL validation details.

## Normalized Alert Connectors (Alertmanager, Grafana, PagerDuty)

Declare a `Connector` with `type: alertmanager`, `type: grafana`, or `type: pagerduty` and `capabilities: [read, trigger]`. Faber normalizes incoming alerts into a single `AlertEnvelope` (`source`, `fingerprint`, `severity`, `status`, `summary`, `namespace`, `workload`, `labels`, `annotations`, `startsAt`) so one `Playbook` works across alerting backends without rewriting prompts or routes.

## Cilium Hubble and Tetragon eBPF Connectors

Faber integrates with kernel-level eBPF telemetry through native zero-dependency `protowire` + gRPC clients rather than deploying its own privileged DaemonSet:

- **`type: hubble`**: Connects to `hubble-relay` over gRPC (`grpc://hubble-relay.kube-system.svc.cluster.local:80`) to ingest `DROPPED` flow verdicts, policy denials, DNS failures, TCP resets, and L7 5xx spikes, and to verify flow recovery inside `postCheck`.
- **`type: tetragon`**: Connects to Tetragon over gRPC to ingest runtime process execution and kprobe security events (such as unexpected container shells or sensitive file reads) for read-only security triage briefs.

```yaml
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: cilium-hubble
  namespace: faber
spec:
  type: hubble
  default: true
  url: grpc://hubble-relay.kube-system.svc.cluster.local:80
  capabilities:
    - read
    - trigger
```

## Curated Failure-Signature Packs

Log and connector triggers support `signaturePack`, expanding into safe Go RE2 patterns and backend query fragments aligned with Catalog `signatures/` packs:

| Pack Name | Failure Mode Detected |
| --- | --- |
| `k8s-oom-crashloop` | Kernel `OOMKilled`, memory cgroup kills, `CrashLoopBackOff`, and runtime heap OOM lines |
| `flux-argocd-sync` | Flux Kustomization/HelmRelease reconciliation failures and Argo CD `ComparisonError` or `Degraded` states |
| `tls-cert-expiry` | Expired or untrusted `x509` certificates and unready `cert-manager` Certificates |
| `cilium-hubble-drops` | Hubble `DROPPED` flow verdicts, `POLICY_DENIED`, and conntrack insertion failures |
| `tetragon-runtime` | Tetragon container shell execs, `/etc/shadow` reads, and privilege escalation kprobes |
| `db-pool-exhausted` | `SQLSTATE 08006` or `53300`, connection pool exhaustion, HikariPool or `pgxpool` timeouts |
| `tls-cert-expired-in-memory` | In-memory expired TLS certificate handshake errors |
| `redis-readonly-failover` | Redis `READONLY` replica write errors, `CLUSTERDOWN`, `MASTERDOWN` |
| `soft-oom-heap` | Node.js, Java, and Python heap exhaustion prior to kernel OOMKill |
| `dns-wedged` | `no such host`, port 53 `i/o timeout`, `EAI_AGAIN` |

## Dependency Scan Triggers and Datasource Connectors

Faber supports deterministic zero-cost dependency scanning via `Playbook.spec.triggers[].dependencyScan` paired with read-only `type: oci` and `type: datasource` Connectors.

Declare read-only upstream datasources (`github-releases`, `github-tags`, `helm-index`, `grafana-dashboards`, or `talos-factory`) as `Connector` resources so every outbound version lookup stays visible in the cluster egress inventory and benefits from conditional ETag (`304 Not Modified`) caching:

```yaml
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: github-releases
  namespace: faber
spec:
  type: datasource
  url: https://api.github.com
  capabilities:
    - read
  config:
    kind: github-releases
```

Configure `spec.triggers[].dependencyScan` on a `Playbook` to select extractors (`flux-oci`, `flux-helm`, `helm-chart`, `k8s-image`, `dockerfile`, `github-actions`, `inline-annotations`, `mise`, `aqua`, `grafana-dashboard`, `talos`), soak windows (`minimumReleaseAge`), lockstep `groups`, `protectedPaths`, `ignorePatterns`, `maxConcurrentPRs`, and shared-chart fan-out rollout controls (`fanOutThreshold` and `canaryCount`):

```yaml
triggers:
  - name: nightly-dependency-scan
    dependencyScan:
      interval: 6h
      managers:
        - flux-oci
        - flux-helm
        - k8s-image
        - github-actions
        - inline-annotations
      minimumReleaseAge:
        default: 72h
        digest: 72h
        patch: 72h
        minor: 168h
      groups:
        - name: flux-operator
          matchPackages:
            - "ghcr.io/controlplaneio-fluxcd/*"
          minimumGroupSize: 2
      protectedPaths:
        - "kubernetes/bootstrap/**"
      maxConcurrentPRs: 10
      fanOutThreshold: 3
      canaryCount: 1
```

## Zero-Cost Deterministic Pre-Checks (`spec.preChecks`)

Attach `spec.preChecks` to evaluate Kubernetes state, Prometheus queries, Connector checks, or HTTP endpoints (`statusCode` CEL variable) at `$0.00` before waking an LLM:

```yaml
preChecks:
  - name: deployment-ready
    kubernetes:
      apiVersion: apps/v1
      kind: Deployment
      namespace: production
      labelSelector:
        matchLabels:
          app: checkout
      passWhen: 'count > 0 && items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
```

When every pre-check passes, the run completes immediately with `0` LLM steps and `$0.00` spend, and is recorded in Shadow Scorecard's pre-check skip rate.

## Application CloudEvents (`dev.faberops.app.incident`)

Applications can push structured incidents directly into a Faber webhook trigger (`cloudEvent: true`) over plain HTTP using either structured JSON (`Content-Type: application/cloudevents+json`) or binary CloudEvents v1.0 headers (`ce-specversion`, `ce-id`, `ce-source`, `ce-type`, `ce-subject`, `ce-faberdedupekey`).

Sign the raw request body with HMAC-SHA256 in `X-Faber-Signature-256: sha256=<hex>` (or authenticate with `Authorization: Bearer <token>`) matching the `Connector` secret referenced by the webhook trigger, and optionally include `X-Faber-Policy` to target a specific automation:

```bash
payload='{"specversion":"1.0","id":"evt-001","source":"app://checkout-service","type":"dev.faberops.app.incident","subject":"deployment/checkout-api","faberdedupekey":"checkout-api/db-pool","data":{"severity":"critical","summary":"Database connection pool saturated for 3m","component":"pgxpool"}}'
sig="sha256=$(printf '%s' "$payload" | openssl dgst -sha256 -hmac "$FABER_WEBHOOK_HMAC" | awk '{print $2}')"

curl -fsS -X POST \
  -H 'Content-Type: application/cloudevents+json' \
  -H "X-Faber-Signature-256: $sig" \
  -d "$payload" \
  http://faber.faber.svc.cluster.local:8080/webhooks/app-incidents
```
