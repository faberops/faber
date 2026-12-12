# Triggers, Connectors, and Zero-Cost Pre-Checks

In `faberops.dev/v1beta1`, every external signal source is declared once as a typed **`Connector`** (`fconn`) and referenced from `Playbook.spec.triggers[]` and `Playbook.spec.preChecks[]`. This gives security teams a single egress inventory (`kubectl get fconn`) and keeps credentials out of playbooks.

To keep LLM spend at `$0.00` when systems are healthy, attach deterministic `spec.preChecks` to a `Playbook`. Faber evaluates pre-checks before calling the model. When all checks pass, the run succeeds at zero model cost without needing an LLM Connector. A run that needs investigation still requires a model. Shadow Scorecard tracks the skip rate.

HTTP polling and HTTP pre-check queries must use paths or query strings relative to the Connector URL. Set the destination host on the Connector. Pre-checks reject redirects from HTTPS to HTTP. Prometheus pre-check queries remain PromQL expressions.

## Trigger Types Overview

| Trigger | Spec Field | Use Case |
| --- | --- | --- |
| Normalized alert webhooks | `spec.triggers[].connector` (`alertmanager`, `grafana`, `pagerduty`) | Normalize Alertmanager, Grafana Alerting, and PagerDuty v3 / Events v2 webhooks into a uniform `AlertEnvelope` |
| Cilium eBPF Connectors | `spec.triggers[].connector` (`hubble`, `tetragon`) | Read kernel-level `DROPPED` flows, DNS errors, TCP RSTs, L7 5xx, and runtime security events over gRPC with no privileged Faber DaemonSet |
| Log backend query | `spec.triggers[].connector` (`victorialogs`, `loki`) | Poll VictoriaLogs or Loki with LogsQL/LogQL and curated `signaturePack` rules |
| Metric threshold | `spec.triggers[].connector` (`prometheus`) | Poll Prometheus or VictoriaMetrics with PromQL, CEL `condition`, and `forDuration` |
| Kubernetes watch | `spec.triggers[].kubernetes` | Watch CRDs and core resources other than Secrets with CEL `match` and 3-layer storm guards |
| Cron schedule | `spec.triggers[].cron` | Scheduled audits and hygiene runs with timezone and `concurrencyPolicy` |
| Dependency scan | `spec.triggers[].dependencyScan` | Zero-cost GitOps and Kubernetes dependency scanning with soak windows, lockstep groups, and fan-out rollout waves |
| Webhook and CloudEvents | `spec.triggers[].webhook` (`cloudEvent: true`) | Push signed `dev.faberops.app.incident` CloudEvents v1.0 payloads over HTTP |

See the [CRD API Reference](../reference/api.md#playbook) for full schema and CEL validation details.

## Kubernetes Watch CEL Variables

`spec.triggers[].kubernetes.match` and `spec.triggers[].kubernetes.input` are CEL expressions over one watch event:

| Variable | What it holds |
| --- | --- |
| `object` | The watched Kubernetes object. The same value as `event.object`. |
| `event.type` | `Added`, `Modified` or `Deleted`. |
| `event.object` | The watched Kubernetes object. |
| `event.oldObject` | The previous object on a modification, otherwise null. |
| `event.initialList` | True when an `Added` event replays an object that already existed when the watch started, for example after a controller restart. False otherwise. |
| `headers` | Empty for watches. Webhook triggers carry the request headers. |
| `pr` | Empty for watches. Webhook triggers carry the pull request context. |

`match` returns a boolean and filters events. `input` returns the run input JSON. When `input` is omitted, the event envelope becomes the run input.

Every controller start replays an `Added` event for each existing object. A trigger that means "this object changed" should add `!event.initialList` to its match, and leave existing objects to a cron trigger. A trigger that looks for a bad state, such as a stuck rollout, can keep the replay so it catches objects that broke while the controller was down.

```yaml
triggers:
  - name: broken-pod
    kubernetes:
      apiVersion: v1
      kind: Pod
      namespaces:
        - demo-app
      match: 'has(object.status.containerStatuses) && object.status.containerStatuses.exists(c, has(c.state.waiting) && (c.state.waiting.reason == "ImagePullBackOff" || c.state.waiting.reason == "ErrImagePull"))'
      input: '{"pod": object.metadata.name, "eventType": event.type}'
```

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

### Upgrade pull request lifecycle

`maxConcurrentPRs` limits open upgrade pull requests for an automation. Only PRs attached to non-terminal runs count toward the cap. This includes approved PRs that Faber is still trying to merge. Runs that have not opened a PR and terminal runs do not count. Set the cap to `0` to disable it.

When approval expires, an operator cancels a run, or a newer upgrade supersedes a pending approval, Faber comments on the abandoned PR with the reason and closes it. Faber records the close in run status and leaves the branch alone. If the forge operation fails, Faber logs the error and still ends the run. After the PR closes, the next scan can plan the upgrade again if it is still needed.

If the forge refuses a merge after human approval, Faber records the reason on the run, comments on the PR, and sends a `pr_merge_blocked` notification with the next steps. On GitHub, add the Faber GitHub App as a bypass actor on the branch ruleset if that ruleset prevents the App from merging. Alternatively, merge the approved PR by hand.

Faber retries with backoff for up to 24 hours after the first refusal. If you merge during that window, PR sync records the merge and the run succeeds without attempting another merge. If the playbook configures post-merge verification, it resumes when the forge reports the merge commit SHA and the merged head matches the approved head. Faber skips verification if it cannot confirm both. If the retry window ends without a merge, the run fails with the last refusal and the PR stays open for manual merge.

### Cluster-Aware Pre-Flight and Two-Tier Execution

Before opening any upgrade run, the dependency scan poller runs a zero-cost cluster pre-flight pass over live target cluster resources:

- **Unhealthy workload deferral**: Candidates whose Flux `HelmRelease` or `Kustomization` reports `Ready=False`, or whose backing Pods are in `CrashLoopBackOff`, `ImagePullBackOff`, `OOMKilled`, or `Failed` states, are deferred with a clear pre-flight reason instead of piling pull requests onto broken apps.
- **Exposure and CVE soak bypass**: Container image updates exposed via external Gateway API `HTTPRoute` or Kubernetes `Ingress` resources, or flagged by active Trivy `VulnerabilityReport` Critical or High CVEs, receive a priority boost and bypass `minimumReleaseAge` automatically.

Each planned upgrade executes atomically inside one `AutomationRun`:

1. **Zero-cost fast path (`0` LLM calls)**: Eligible digest and patch updates outside protected paths apply deterministic surgical patches inside the zero-egress sandbox, run offline validation (`flate` and `kubeconform`), verify zero CRD, PVC, RBAC, or destructive breaks, seal a SHA-256 verdict digest, and route straight to `open_pr` under the Automation `TrustPolicy` (`HITL` by default). Without a sandbox, as in standalone mode, Faber reads the target files from the forge and applies the same patches in memory. No offline validation runs there, so the diff policy gate allows the pull request only when the repository sets `guardrails.requireValidation: false`.
2. **Seamless escalation and fan-out triage**: When fast-path validation fails, or when an update is a chart bump, major version, protected path, or shared-chart fan-out, Faber escalates inside the same `AutomationRun`. The controller mounts read-only multi-version changelogs, filtered upstream source diffs, and OCI image config diffs at `/workspace/.faber-context/upstream-diff.md`, triages affected apps into `Zero-diff / clean`, `Migration needed`, and `Protected / stateful`, passes only failing apps to the model in gVisor, re-validates offline, and opens one verified pull request with a per-app impact matrix.
3. **Verified-run duplicate review suppression**: Faber stamps its atomic upgrade pull requests with the `faber-verified-upgrade` label and footer `<!-- faber-verified-run: <run-name> digest=<sha256> -->`. PR review webhooks verify both the verdict digest and recorded head commit SHA against the owning `AutomationRun` and skip duplicate re-reviews at `$0.00` (posting a `skipped` commit status when configured), while still reviewing human pull requests, external bot pull requests, and subsequent human commits pushed onto a Faber pull request.
4. **Earned AITL gatekeeper and closed-loop post-merge verification**: Once an upgrade automation earns `AITL` trust through verified outcomes, Faber checks live CI status (`GetPRChecks`) and head SHA on the opened pull request, runs the independent cross-vendor verifier model with hard-artifact context and six deterministic Go hard-guards (failing closed to `HITL` on any violation), merges approved pull requests, and monitors Flux `HelmRelease`, `Kustomization`, and pod health across single apps and every affected release in shared-chart fan-out upgrades. Any post-merge regression triggers an idempotent revert pull request, automatic version quarantine so the dependency scan poller skips the broken version, a redacted Bronze memory observation, instant trust demotion to `HITL`, and a high-signal notification.

### Upgrades REST API and `faberctl upgrades`

Inspect soaking observations, active upgrade runs (including `verificationState`, `revertPrUrl`, `quarantinedVersions`, and `aitlDecision`), and version quarantines via the tenant-scoped REST API or CLI:

- `GET /api/v1/upgrades` or `faberctl upgrades list`
- `POST /api/v1/upgrades/quarantine` or `faberctl upgrades quarantine --repo <repo> --package <pkg> --version <ver>`
- `DELETE /api/v1/upgrades/quarantine/{id}` or `faberctl upgrades unquarantine <id>`
- `POST /api/v1/upgrades/trigger` or `faberctl upgrades trigger --package <pkg>`

When the cap holds work back, Faber logs the automation, open PR count, cap, and number of deferred upgrades once per scan. Proba shows the counts in a plain notice, including in read-only mode. The REST response includes a `concurrencyHolds` array when the latest scan for a visible trigger held upgrades back. Each entry includes the tenant namespace, automation name, trigger name, repository, open PR count, cap, number held, and scan time.

Mutating upgrade endpoints enforce controller RBAC, record immutable audit log events, refuse UI mutations under `--ui-read-only`, and honor `--ui-enabled=false`.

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
