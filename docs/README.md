# Faber Documentation

Faber (`faberops.dev/v1alpha1`, maintained by FaberOps) is a single-binary Kubernetes operator for bounded GitOps remediation and maintenance, paired with Apache-2.0 Go SDKs (`pkg/engine` and `pkg/trigger`).

## Getting Started

- [Tier 0 Quickstart](getting-started/quickstart-tier0.md): 2-minute read-only cluster audit with no Git forge or sandbox required.
- [Tier 1 Quickstart](getting-started/quickstart-tier1.md): 1-command sandboxed manifest edits and Pull/Merge Requests.
- [Upgrading](getting-started/upgrading.md): Two-step zero-downtime upgrades (CRDs and chart first, pinned image digests second).

## Concepts

- [Architecture](concepts/architecture.md): Split control and execution planes, 9 CRDs, namespace defaults, three-layer context, and public Go SDKs.
- [Threat Model](concepts/threat-model.md): Zero-egress sandbox isolation, RBAC and Secret boundaries, hard diff gates, and supply-chain signing.

## Guides

- [FaberOps Catalogs](guides/catalogs.md): 3-tier distribution (Embedded Core, Official `oci://ghcr.io/faberops/catalog`, Private OCI registries), `faberctl catalog` CLI, Flux `OCIRepository` + Cosign verification, Web GUI Catalog Browser (`/catalog`), RBAC transparency, and safe-by-default `Observe`/`HITL` RW packs.
- [Triggers and Zero-Cost Pre-Checks](guides/triggers-and-prechecks.md): `LogQuery`, `PodLog` and failure-signature packs, `MetricQuery`, `HTTPPoll`, `pkg/trigger` CloudEvents, and `$0` deterministic `preChecks`.
- [Active Learning and Cross-Service Incident Correlation](guides/active-learning-and-correlation.md): Closed-loop `.faber/rules.md` learning from PR feedback and HITL rejections, `faberctl learning`, and short-window cross-service `spec.correlation`.
- [Specialized Zero-Egress Sandbox Variants](guides/sandbox-variants.md): Base `faber-sandbox` vs opt-in `faber-sandbox-security` (`trivy`, `kyverno`, `pluto`, `kubeconform`) and `faber-sandbox-iac` (`tofu`, `tflint`) bound via `ToolProfile.spec.sandbox`.
- [Actions, Trust Gradient, and Safety Controls](guides/actions-and-trust.md): `ActionProfile`, `Observe`/`HITL`/`AITL`/`Auto` trust modes, Shadow Mode 7-day scorecard, change freezes, opt-in `K8sAction`, `postCheck` auto-rollback and demotion, global kill switch, dedicated webhook listener, and read-only Web UI.
- [Starlark Code Mode, Built-In Read-Only Tools, and Go SDKs](guides/codemode-and-sdk.md): Hermetic Starlark `run_script`, `batch([call(fn, args)])`, `help()`, read-only `oci` and `httpFetch` tools, and embedding `pkg/engine` and `pkg/trigger`.
- [Git Forges](guides/forges.md): GitHub App Verified GraphQL commits, GitHub `tokenSecretRef` quickstart, GitLab REST v4, Forgejo, and Gitea REST v1.
- [GitOps Engines & Storm Guards](guides/gitops-engines.md): Flux v2 and Argo CD packs, 3-layer watch storm guard, validator profiles, and offline evals.
- [Human-in-the-Loop Approvals](guides/hitl-approvals.md): `WaitingApproval` checkpoints, pre-pause sandbox teardown, GUI/API/CLI sign-off, and verified `decidedBy`.
- [SQLite & PostgreSQL HA](guides/ha-postgres.md): Single-replica SQLite WAL vs multi-replica PostgreSQL HA with advisory locks, `SKIP LOCKED`, `LISTEN`/`NOTIFY` SSE, and leader election.
- [AuthN, RBAC & Multi-Tenancy](guides/authn-rbac.md): `--auth-mode=none|oidc|k8s`, `--watch-namespace`, `rbac.namespaced=true`, `whoami`, and JSONL audit export.
- [Ownership ACLs, Multi-Approval Quorums, and Verified Identity](guides/acls-and-ownership.md): Verified OIDC, Kubernetes, and trusted proxy identity, `OwnerACLConfig` users/groups, `requireDistinctApprover`, `minApprovals` quorums, opt-in `ValidatingAdmissionPolicy`, and `authz.denied` audit logs.
- [Multi-Cluster Inspection (`TargetCluster`) and Federated Fleet](guides/multicluster-and-fleet.md): `TargetCluster` CRD (`kubeconfigSecretRef` or `endpoint`), multi-cluster read-only K8s scopes, and outbound-only Federated Fleet Hub/Spoke sync with `FABER_FLEET_TOKEN`.
- [Observability](guides/observability.md): Prometheus `/metrics`, `PrometheusRule` alerts, OTel tracing, and bundled Grafana dashboard.

## Architecture Decision Records

- [ADR 0001: `faberops.dev/v1beta1` Seven-CRD Model and Runtime Contracts](adr/0001-v1beta1-seven-crd-model.md): Locked v2.0.0 design covering the 7 `v1beta1` CRDs, single trust formula, `status.evidence` and `status.verification`, Ownership resolver, slim FTS5 Gold/Silver/Bronze memory, and Catalog v2 categories.

## Reference

- [CRD API Reference](reference/api.md): Auto-generated OpenAPI schema, printer columns, and CEL validation rules for all 9 CRDs.
- [`faberctl` CLI Reference](reference/cli.md): Auto-generated command, subcommand, and flag reference for `faberctl`.
- [Helm Chart Values Reference](reference/helm-values.md): Complete values reference for `oci://ghcr.io/faberops/charts/faber`.
