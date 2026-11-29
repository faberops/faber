<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg" />
    <img alt="faber" src="assets/logo-light.svg" width="240" />
  </picture>
</p>

<p align="center">
  <strong>Self-maintaining GitOps operator for Kubernetes</strong><br />
  Bounded LLM remediation, checkpointed human-in-the-loop approvals, and isolated gVisor validation sandboxes.
</p>

---

`faber` (`faber.janpuc.com/v1alpha1`) is a single statically compiled Go operator (~64Mi request) that watches Flux and Argo CD GitOps clusters, investigates failures or hygiene drift using bounded LLM loops, validates proposed manifest edits offline inside zero-secret, zero-egress gVisor sandboxes, and opens Pull or Merge Requests on GitHub, GitLab, Forgejo and Gitea.

## Architecture

`faber` strictly separates the trusted control plane from untrusted command execution, and isolates its reusable agent engine (`internal/engine`) from GitOps domain controllers (`internal/gitops`).

```mermaid
flowchart LR
    Triggers["Triggers: Cron, Webhooks/CloudEvents, K8s Watches, GUI/API"] --> Controller
    subgraph Control["Trusted Control Plane (faber-controller)"]
        Controller["CR Reconcilers (GitOpsRepository, MaintenancePolicy, RemediationRun)"]
        Engine["Engine (LLM prefix cache, Governors, Strict JSON Schema, HTTP MCP, Read-only K8s tools)"]
        Gates["Hard Diff Policy Gates + Independent Verifier"]
        Store["Persistence (SQLite WAL PVC or PostgreSQL HA + LISTEN/NOTIFY)"]
        UI["Embedded Web GUI + JSON/SSE API + Prometheus /metrics"]
        Controller --> Engine
        Engine --> Gates
        Controller --> Store
        UI --> Store
    end
    subgraph Sandbox["Untrusted Execution Plane (gVisor agent-sandbox)"]
        SB["Ephemeral SandboxClaim (zero secrets, zero SA token, egress: [], offline kubeconform)"]
    end
    Engine -->|"sandboxd gRPC :9090 + HTTP :8080"| SB
    Gates -->|"Optional WaitingApproval checkpoint"| UI
    Gates -->|"GitHub / GitLab / Forgejo / Gitea PR or MR"| GitHub["Git Forge"]
```

## Quickstart with OCI Helm Chart

Install `faber` directly from the signed GHCR OCI chart:

```bash
helm install faber oci://ghcr.io/janpuc/charts/faber \
  --version 0.6.0 \
  --namespace faber \
  --create-namespace
```

For Argo CD clusters, enable least-privilege read-only Argo CD RBAC (`argoproj.io` `applications` and `applicationsets`) with `--set rbac.argocdReadOnly=true`.

To verify the OCI chart signature with Cosign before installing, see [SECURITY.md](SECURITY.md).

Access the embedded Web GUI and OpenAPI/SSE server locally:

```bash
kubectl -n faber port-forward svc/faber 8080:8080
# Open http://127.0.0.1:8080 (or configure httpRoute for https://faber.janpuc.com)
```

## Custom Resources

`faber` ships three declarative CRDs under `faber.janpuc.com/v1alpha1`:

| CRD | Responsibility |
| --- | --- |
| `GitOpsRepository` | Declares target repository, forge driver (`github`, `gitlab`, `forgejo`, `gitea`), default branch, credentials secret reference, validator profiles and pinned Layer 1 repository standards injected into the cached prompt prefix. |
| `MaintenancePolicy` | Declares triggers (Cron, Webhook/CloudEvents, Kubernetes watch with CEL filters), watch storm guards (`settleWindow`, `maxQueuedRuns`), LLM endpoints, hard execution budgets (`maxSteps`, tokens, USD cost, timeout), read-only K8s/MCP tools, Tier 1 sandbox `validationProfiles` and custom `validationCommands`, diff allowlists/denylists, optional independent verifier, and PR routing rules with optional `requireApproval`. |
| `RemediationRun` | Immutable audit record of one execution with phase transitions (`Pending`, `Settling`, `Running`, `Verifying`, `WaitingApproval`, `Succeeded`, `Failed`, `Skipped`, `Cancelled`), token and USD usage, approval metadata, and PR link. |

Sample manifests live under `config/samples/`, and turnkey Flux, Argo CD, rightsizer and platform packs live under `examples/packs/`.

## Multi-Forge, Policy Packs & Validator Profiles

- **GitHub, GitLab, Forgejo and Gitea**: Configure `spec.forge` (`provider: github | gitlab | forgejo | gitea`, `baseUrl`, `owner`, `repo`, `tokenSecretRef`) on `GitOpsRepository` while keeping legacy `spec.github` (GitHub App with GraphQL `createCommitOnBranch` Verified commits) 100% backwards-compatible.
- **Starter policy packs (`examples/packs/`)**: Ready-to-apply manifests for Flux (`flux-failure-fixer`, `ops-hygiene`, `renovate-cochange-fixer`), Argo CD (`argocd-sync-fixer`, `rbac-argocd-readonly`), Prometheus p95 workload rightsizing (`resource-rightsizer` with `requireApproval: true` and GPU-pod guardrails), and read-only platform operations (`alert-triage`, `cert-and-secret-watch`). See [examples/packs/README.md](examples/packs/README.md).
- **Pluggable validator profiles**: Set `validationProfiles` (`kubeconform`, `helm-template`, `kustomize-build`, `kyverno`, `conftest`, `opentofu`) on `GitOpsRepository.spec.validation` or `MaintenancePolicy.spec.tools.sandbox` to expand deterministic offline validation commands merged cleanly with explicit `validationCommands`.

## Human-in-the-Loop (`WaitingApproval`)

Any `MaintenancePolicy` route can set `requireApproval: true` with an optional `approvalTimeout` (default `24h`):

1. `faber` runs investigation, Tier 1 sandbox edits, offline `kubeconform` validation, hard diff policy gates, and the independent verifier.
2. The ephemeral gVisor `SandboxClaim` is torn down immediately so paused runs hold zero sandbox RAM.
3. The verified unified diff and validation logs are stored as a zstd-compressed checkpoint and the run enters `WaitingApproval`.
4. Operators review the diff in the embedded Web GUI or call `POST /api/v1/runs/{id}/approve` or `/reject` (or annotate the `RemediationRun` CR).
5. On approval, `faber` resumes directly from the checkpoint with zero additional LLM or sandbox calls, re-runs hard diff gates as defense-in-depth, and opens a signed GitHub PR. On rejection or timeout expiry, `faber` records a Layer 3 lesson so future runs do not repeat the rejected change.

## Persistence: SQLite vs PostgreSQL HA

`faber` supports two persistence drivers behind a single `internal/store.Store` contract:

- **SQLite (default)**: Single replica (`strategy: Recreate`) backed by a `ReadWriteOnce` PVC using pure-Go `modernc.org/sqlite` in WAL mode. Ideal for single-cluster homelabs and low-RAM deployments.
- **PostgreSQL HA**: Multi-replica active/standby deployment (`strategy: RollingUpdate`) using `pgx/v5`, Kubernetes Lease leader election (`--leader-elect=true`), and PostgreSQL `LISTEN`/`NOTIFY` for cross-replica SSE fan-out.

```bash
helm upgrade --install faber oci://ghcr.io/janpuc/charts/faber \
  --version 0.6.0 \
  --namespace faber \
  --set replicaCount=2 \
  --set store.driver=postgres \
  --set store.postgres.existingSecret=faber-postgres \
  --set store.postgres.secretKey=dsn
```

Plaintext PostgreSQL DSNs are intentionally disallowed in `values.yaml` and enforced by `values.schema.json`.

## Production Hardening, Storm Guards, Notifications & Feedback

- **Three-layer Kubernetes watch storm guard**: Prevents cascade storms (such as Flux `DependencyNotReady` waves) from burning tokens or creating runaway sandboxes: (1) post-settle live object CEL re-check re-fetches the watched resource after `settleWindow` and marks recovered or deleted runs `Skipped` (`Reason=ConditionCleared`) with zero LLM or sandbox calls, (2) per-policy `spec.policy.maxQueuedRuns` (default `10`) caps queued and active runs across K8s watch and webhook triggers and increments `faber_triggers_dropped_total{policy,reason}`, and (3) Flux and Argo CD starter policies exclude transient cascade and progressing states at the CEL match layer.
- **Circuit breakers & retention**: Enforce a rolling 24h USD spend ceiling (`--global-max-cost-usd-24h`) and per-policy consecutive-failure brakes (`spec.policy.maxConsecutiveFailures`, `circuitOpenCooldown`), ship `PrometheusRule` alerts (`deploy/home-ops/faber/alerts.yaml` and `prometheusRule.enabled` in Helm), prune expired terminal runs and artifacts (`--retention-days`, default `90`), and run periodic SQLite WAL compaction (`PRAGMA wal_checkpoint(TRUNCATE)`).
- **Notification sinks**: Dispatch structured alerts with deep links (`--public-url`, default `https://faber.janpuc.com`) to Matrix, generic HMAC/Bearer webhooks, Slack, Discord and Apprise sinks for `Notify` routes, `WaitingApproval` pauses, circuit-breaker trips and failures.
- **PR review feedback & stale PR cleanup**: Opt-in `spec.policy.respondToPRFeedback` ingests `CHANGES_REQUESTED` reviews and inline comments on open `agent/*` PRs into bounded follow-up runs, and `spec.policy.closeStalePRs` closes open `agent/*` PRs automatically when a later non-dry run confirms `noop` with zero diff.
- **Offline eval & model benchmarks (`cmd/faber-eval`)**: Replay recorded YAML/JSON incident fixtures offline through the real engine runner, governors, context assembler, CEL router and hard diff gates via `make eval` (or `go run ./cmd/faber-eval --fixtures test/eval/fixtures --json`), with optional `--live-endpoint` and `--model` flags for live A/B benchmarking against LiteLLM.

## Operator CLI (`faberctl`)

`faberctl` is a zero-dependency static Go CLI for inspecting fleet status, streaming live SSE runs, reviewing diffs, triggering policies and acting on `WaitingApproval` checkpoints from the terminal.

Install a prebuilt static binary from GitHub Releases (Linux and macOS, `amd64` and `arm64`, with `SHA256SUMS`), or build from source:

```bash
go install github.com/janpuc/faber/cmd/faberctl@v0.6.0
```

Configure the target server with `--server` (or `FABER_SERVER`, defaulting to `https://faber.janpuc.com`), optional Bearer auth with `--token` (or `FABER_TOKEN`), `--timeout` (default `30s`) and `--json` for machine-readable output:

```bash
faberctl version
faberctl overview
faberctl runs list --policy ops-hygiene --phase WaitingApproval --limit 20
faberctl runs get <run-id>
faberctl runs diff <run-id>
faberctl runs watch <run-id>
faberctl runs trigger ops-hygiene --dry-run --input '{"target":"silences"}'
faberctl runs trigger alert-triage --sync --input-file alert.json
faberctl runs approve <run-id> --actor jan --comment "verified diff"
faberctl runs reject <run-id> --actor jan --comment "scope too wide"
faberctl runs cancel <run-id>
faberctl policies list --namespace faber
faberctl repos list --namespace faber
```

## Security Invariants

- **Zero-secret, zero-egress gVisor sandboxes**: Tier 1 pods run under `runtimeClassName: gvisor`, `automountServiceAccountToken: false`, non-root uid 1000, explicit `egress: []` NetworkPolicy, and offline `kubeconform` schemas.
- **Least-privilege operator RBAC**: `Secret` and `ConfigMap` reads are scoped strictly to the `faber` namespace (controller-runtime cache bypassed via `DisableFor`), and LLM Kubernetes read tools unconditionally reject any `Secret` request.
- **Hard operator-side diff gates**: Path allowlists, denylists, file/line caps, secret pattern scanning, protected workload guards, and passing sandbox validation run inside the trusted controller before any commit or PR.
- **Signed commits, images and charts**: Commits use GitHub GraphQL `createCommitOnBranch` (`Verified`). Multi-arch images (`ghcr.io/janpuc/faber-controller`, `ghcr.io/janpuc/faber-sandbox`) and the OCI Helm chart (`oci://ghcr.io/janpuc/charts/faber`) ship with SBOM/SLSA provenance attestations and keyless Cosign signatures.

See [SECURITY.md](SECURITY.md) for Cosign verification commands and vulnerability disclosure, and [CONTRIBUTING.md](CONTRIBUTING.md) for local development instructions.
