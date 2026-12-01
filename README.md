<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg" />
    <img alt="Faber" src="assets/logo-light.svg" width="240" />
  </picture>
</p>

<p align="center">
  <strong>Faber by FaberOps: Self-maintaining GitOps operator for Kubernetes</strong><br />
  Bounded AI diagnostics, zero-egress validation sandboxes, and reviewable Pull Requests in one Go binary.
</p>

---

Faber (`faberops.dev/v1alpha1`) is a single statically compiled Go Kubernetes operator (~64Mi memory request) with an embedded observability UI and reusable Apache-2.0 Go SDKs (`pkg/engine` and `pkg/trigger`). It watches your cluster and GitOps state, diagnoses failures within hard token and cost caps, tests manifest fixes offline in isolated sandboxes, and opens reviewable Pull or Merge Requests on GitHub, GitLab, Forgejo, and Gitea.

Start with read-only audits in two minutes, then turn on sandboxed PRs, progressive trust, or deeper triggers only when you need them.

## Three-Layer Safety Model

1. **Read-only by default and zero-secret boundaries**: Default workload RBAC is strictly read-only, core `v1` `Secret` access is unconditionally blocked, and `$0` deterministic `preChecks` short-circuit healthy runs before waking an LLM. You can also run the Web UI read-only or headless (`ui.readOnly`, `ui.enabled`) and isolate webhooks onto a dedicated port (`webhook.separatePort`).
2. **Zero-egress validation sandboxes**: Untrusted code edits and manifest checks run inside ephemeral `kubernetes-sigs/agent-sandbox` pods with zero secrets, zero network egress, offline `kubeconform` schema validation, and optional gVisor kernel hardening.
3. **Hard diff gates, progressive trust, and a kill switch**: Operator-side path allowlists, file/line caps, secret scans, and optional second-model verification gate every change. Start in `Observe` (Shadow Mode) with a 7-day scorecard, graduate through `HITL` approval to `AITL` or `Auto`, enforce change freezes and post-check auto-rollback, and halt everything instantly with `faberctl pause --all`.

## Quickstart: 2-Minute Tier 0 to 1-Command Tier 1

### Stage 1: 2-Minute Tier 0 Read-Only Audit (No Git Forge or Sandbox Required)

Try Faber safely on any Kubernetes cluster with zero write permissions. See the full [Tier 0 Quickstart](docs/getting-started/quickstart-tier0.md).

1. Install the Cosign-signed OCI Helm chart (single-replica SQLite mode):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.7.1 \
  --namespace faber \
  --create-namespace
```

2. Create an LLM API key Secret, a namespace-default `ModelProfile`, and a built-in preset policy:

```bash
kubectl -n faber create secret generic faber-llm --from-literal=apiKey="$OPENAI_API_KEY"
```

```yaml
apiVersion: faberops.dev/v1alpha1
kind: ModelProfile
metadata:
  name: default-model
  namespace: faber
spec:
  default: true
  endpoint:
    baseUrl: https://api.openai.com/v1
    protocol: openai
    apiKeySecretRef:
      name: faber-llm
      key: apiKey
  primary: gpt-5-mini
---
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: cert-and-secret-watch
  namespace: faber
spec:
  preset: cert-and-secret-watch
```

3. Open the embedded UI (`kubectl -n faber port-forward svc/faber 8080:8080`) or trigger a dry run with `faberctl`.

### Stage 2: 1-Command Tier 1 Sandboxed PRs (EKS, GKE, AKS, kind, or gVisor)

Upgrade to sandboxed manifest edits and Pull/Merge Requests when you are ready. See the full [Tier 1 Quickstart](docs/getting-started/quickstart-tier1.md) and [Git Forges](docs/guides/forges.md).

1. Enable the bundled `kubernetes-sigs/agent-sandbox` subchart and Faber's `SandboxTemplate` in one command (`sandbox.runtimeClassName` defaults to `""` for universal compatibility, add `--set sandbox.runtimeClassName=gvisor` on clusters with gVisor):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.7.1 \
  --namespace faber \
  --set agentSandbox.enabled=true \
  --set sandbox.enabled=true
```

2. Scaffold your `GitOpsRepository` and starter policies with `faberctl init`:

```bash
go install github.com/faberops/faber/cmd/faberctl@latest

faberctl init \
  --repo my-org/cluster-gitops \
  --forge github \
  --model-provider openai \
  --out-dir ./faber-gitops
```

## Core Building Blocks (9 CRDs and Built-In Presets)

Faber separates reusable profiles from per-job policies across 9 namespaced CRDs (see the [CRD API Reference](docs/reference/api.md)):

- **`ModelProfile`** (`mprofile`), **`ToolProfile`** (`tprofile`), **`NotificationProfile`** (`fnp`), and **`ActionProfile`** (`fap`): Shared per-namespace defaults (`spec.default: true`) for LLM endpoints, read-only tools and Code Mode, outbound alerts, and trust/action rules (including `OwnerACLConfig` approver quorums).
- **`PolicyTemplate`** (`fpt`): Reusable organizational policy templates that can extend built-in presets.
- **`TargetCluster`** (`ftc`, `tcluster`): Remote Kubernetes clusters registered via kubeconfig or bearer token Secret for scoped multi-cluster read-only inspection.
- **`GitOpsRepository`** (`grepo`): Target repository, Git forge credentials, repository standards, and hard diff guardrails.
- **`MaintenancePolicy`** (`mp`): Triggers, `$0` pre-checks, budgets, optional `spec.preset` or `spec.templateRef`, and post-run routes.
- **`RemediationRun`** (`rr`): Immutable run record kept strictly under 64 KiB in etcd.

Faber includes an Embedded Core catalog with 5 starter recipes (`cert-and-secret-watch`, `flux-failure-fixer`, `argocd-sync-fixer`, `ops-hygiene`, and `renovate-cochange-fixer`) plus starter inputs, tools, and outputs, and supports external Cosign-signed OCI catalogs (`oci://ghcr.io/faberops/catalog:v1` or private registries). Browse them in the Web GUI (`/catalog`) or manage them with `faberctl catalog search`, `inspect`, `install`, `diff`, and `upgrade` (see [FaberOps Catalogs](docs/guides/catalogs.md)).

## Documentation

Browse the full [Documentation Index](docs/README.md) or jump straight to a guide:

| Section | Guide | Topics |
| --- | --- | --- |
| **Getting Started** | [Tier 0 Quickstart](docs/getting-started/quickstart-tier0.md) | 2-minute read-only setup, namespace defaults, RBAC pre-flight |
| **Getting Started** | [Tier 1 Quickstart](docs/getting-started/quickstart-tier1.md) | 1-command sandboxed PRs, `agentSandbox.enabled=true`, gVisor hardening |
| **Getting Started** | [Upgrading](docs/getting-started/upgrading.md) | Two-step zero-downtime upgrades |
| **Concepts** | [Architecture](docs/concepts/architecture.md) | Split control/execution planes, 9 CRDs, three-layer context, Go SDKs |
| **Concepts** | [Threat Model](docs/concepts/threat-model.md) | Sandbox isolation, Secret/RBAC boundaries, diff gates, signing |
| **Guides** | [FaberOps Catalogs](docs/guides/catalogs.md) | 3-tier OCI catalogs, `faberctl catalog`, Flux + Cosign verify, Web GUI `/catalog`, RBAC delta |
| **Guides** | [Triggers & Pre-Checks](docs/guides/triggers-and-prechecks.md) | `LogQuery`, `PodLog` signature packs, `MetricQuery`, `HTTPPoll`, `pkg/trigger`, `$0` `preChecks` |
| **Guides** | [Active Learning & Correlation](docs/guides/active-learning-and-correlation.md) | Closed-loop `.faber/rules.md` learning PRs, `faberctl learning`, cross-service `spec.correlation` |
| **Guides** | [Sandbox Variants](docs/guides/sandbox-variants.md) | Base `faber-sandbox` vs zero-egress `faber-sandbox-security` and `faber-sandbox-iac` |
| **Guides** | [Actions & Trust Gradient](docs/guides/actions-and-trust.md) | `ActionProfile`, `Observe`/`HITL`/`AITL`/`Auto`, 7-day scorecard, freezes, opt-in `K8sAction`, rollback, kill switch, dedicated webhook port, read-only UI |
| **Guides** | [Code Mode & Go SDKs](docs/guides/codemode-and-sdk.md) | Starlark `run_script` and `batch()`, read-only `oci` and `httpFetch` tools, embedding `pkg/engine` and `pkg/trigger` |
| **Guides** | [Git Forges](docs/guides/forges.md) | GitHub App, GitHub PAT, GitLab, Forgejo, and Gitea setup |
| **Guides** | [GitOps Engines & Storm Guards](docs/guides/gitops-engines.md) | Flux v2 and Argo CD packs, 3-layer storm guard, validators, offline evals |
| **Guides** | [HITL Approvals](docs/guides/hitl-approvals.md) | `WaitingApproval` checkpoints, pre-pause sandbox teardown, verified sign-off |
| **Guides** | [SQLite & PostgreSQL HA](docs/guides/ha-postgres.md) | SQLite WAL vs multi-replica PostgreSQL HA and leader election |
| **Guides** | [AuthN, RBAC & Multi-Tenancy](docs/guides/authn-rbac.md) | `--auth-mode=none|oidc|k8s`, `--watch-namespace`, `rbac.namespaced=true`, audit export |
| **Guides** | [Ownership ACLs & Quorums](docs/guides/acls-and-ownership.md) | `OwnerACLConfig`, trusted proxy headers, `requireDistinctApprover`, `minApprovals`, `ValidatingAdmissionPolicy`, `authz.denied` |
| **Guides** | [Multi-Cluster & Federated Fleet](docs/guides/multicluster-and-fleet.md) | `TargetCluster` CRD, remote K8s tool scopes, outbound-only Fleet Hub/Spoke sync with `FABER_FLEET_TOKEN` |
| **Guides** | [Observability](docs/guides/observability.md) | Prometheus `/metrics`, `PrometheusRule`, OTel tracing, Grafana dashboard |
| **Reference** | [CRD API](docs/reference/api.md), [`faberctl` CLI](docs/reference/cli.md), [Helm Values](docs/reference/helm-values.md) | Complete auto-generated CRD and CLI docs plus 100% Helm chart values parity |

## Operator CLI (`faberctl`)

`faberctl` handles onboarding, run inspection, approvals, scorecards, and emergency pause. See the full [`faberctl` CLI Reference](docs/reference/cli.md).

```bash
faberctl init --tier0-only --out-dir ./faber-gitops
faberctl pack list
faberctl overview
faberctl runs list --phase WaitingApproval --limit 20
faberctl scorecard --days 7
faberctl pause --all --reason "maintenance window"
```

## Security, Verification, and Contributing

- **Supply-chain and sandbox security**: Tier 1 edits validate via offline `kubeconform` schemas inside zero-secret, zero-egress sandboxes. Multi-arch images (`ghcr.io/faberops/faber-controller`, `ghcr.io/faberops/faber-sandbox`) and `oci://ghcr.io/faberops/charts/faber` carry SBOM/SLSA provenance and keyless Cosign signatures. See [SECURITY.md](SECURITY.md) and [Threat Model](docs/concepts/threat-model.md).
- **Offline evals**: Run `make eval` to replay Flux and Argo CD golden fixtures offline through the real engine, governors, CEL router, and diff gates.
- **Development**: See [CONTRIBUTING.md](CONTRIBUTING.md) and [examples/packs/README.md](examples/packs/README.md).

## License and Commercial Licensing

Faber is dual-licensed to balance open-source sustainability with permissive SDK adoption:

- **Operator, Controller, Web GUI, CLI, and Helm Chart** (`cmd/`, `api/`, `charts/`, `internal/operator/`, `internal/ui/`, `internal/cli/`, `internal/eval/`, `internal/docgen/`): Dual-licensed under [GNU AGPL v3.0 or later](LICENSE) (`AGPL-3.0-or-later`) OR a [FaberOps Commercial License](COMMERCIAL-LICENSE.md).
- **Public Go SDKs** (`pkg/engine`, `pkg/trigger`, and their transitive internal packages `internal/engine`, `internal/observability`, `internal/store`): Licensed under the [Apache License 2.0](pkg/engine/LICENSE) (`Apache-2.0`), enforced mechanically by `TestApacheSDKLicenseBoundary` and `TestTriggerStdlibOnlyBoundary`.

For enterprise licensing (AGPL-3.0 exemption, white-label and attribution-off defaults, and support SLAs), see [COMMERCIAL-LICENSE.md](COMMERCIAL-LICENSE.md) or email [sales@faberops.dev](mailto:sales@faberops.dev).
