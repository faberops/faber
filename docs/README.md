# Faber Documentation

Faber (`faberops.dev/v1beta1`, maintained by FaberOps) is an autonomous reliability, security, and operations operator for Kubernetes, infrastructure (Terraform and OpenTofu), and application code (language-agnostic BYO container validators across Java, C/C++, Rust, Go, Python, Node, and .NET), paired with the standalone Proba web console and Apache-2.0 Go SDKs (`pkg/engine` and `pkg/trigger`).

## Getting Started

- [5-Minute kind Demo](guides/five-minute-demo.md): Repeatable local `kind` setup running Faber and Proba in Shadow Mode with a synthetic incident and Shadow Scorecard v2.
- [Tier 0 Quickstart](getting-started/quickstart-tier0.md): 2-minute read-only cluster audit with no Git forge or sandbox required.
- [Tier 1 Quickstart](getting-started/quickstart-tier1.md): Sandboxed manifest, infrastructure, and application code Pull or Merge Requests.
- [Upgrading](getting-started/upgrading.md): Chart-first upgrades and clean v2.0.0 deployment.

## Concepts

- [Architecture](concepts/architecture.md): Split control and execution planes, 7 `v1beta1` CRDs, decoupled Proba console, Ownership resolver, Evidence Verdict Digest Gate, PostMergeVerifier, and public Go SDKs.
- [Threat Model](concepts/threat-model.md): Zero-egress sandbox isolation, RBAC and Secret boundaries, hard diff gates, verdict digests, and supply-chain signing.

## Guides

- [FaberOps Catalogs (Catalog v2)](guides/catalogs.md): 4 domain categories (`playbooks`, `connectors`, `signatures`, `validators`), machine-enforced safety contracts, 5 mandatory offline eval kinds, `faberctl catalog`, Flux `OCIRepository` + Cosign verification, and Proba Catalog view.
- [Operational Memory](guides/memory.md): Zero-extra-pod SQLite FTS5 and PostgreSQL `tsvector` memory, Gold/Silver/Bronze quarantine, PII and secret redaction, `/faber remember`, `faberctl memory`, and AST isolation from trust promotion.
- [Proba Web Console](guides/proba.md): Standalone `ghcr.io/faberops/proba` console, `faberctl proba`, zero cluster secrets, unprivileged nginx SSE proxy, and controller-only egress.
- [Triggers and Zero-Cost Pre-Checks](guides/triggers-and-prechecks.md): Normalized Alertmanager, Grafana, and PagerDuty envelopes, Cilium Hubble and Tetragon eBPF Connectors, log/metric/HTTP triggers, curated signature packs, `pkg/trigger` CloudEvents, and `$0` deterministic `preChecks`.
- [Actions, Trust Gradient, and Safety Controls](guides/actions-and-trust.md): Single trust formula, `TrustPolicy`, Evidence Verdict Digest Gate, `PostMergeVerifier`, Shadow Scorecard v2 with Markdown/JSON export, change freezes, opt-in `K8sAction`, rollback, and global kill switch.
- [Active Learning and Cross-Service Incident Correlation](guides/active-learning-and-correlation.md): Closed-loop `.faber/rules.md` learning from PR feedback and HITL rejections, `faberctl learning`, and short-window cross-service correlation.
- [Specialized Zero-Egress Sandbox Variants](guides/sandbox-variants.md): Base `faber-sandbox`, `faber-sandbox-security` (`trivy`, `kyverno`, `pluto`, `kubeconform`), `faber-sandbox-iac` (Terraform and OpenTofu with `tofu`, `tflint`), and BYO application validator containers.
- [Starlark Code Mode, Built-In Read-Only Tools, and Go SDKs](guides/codemode-and-sdk.md): Hermetic Starlark `run_script`, `batch([call(fn, args)])`, `help()`, read-only `oci` and `httpFetch` tools, and embedding `pkg/engine` and `pkg/trigger`.
- [Git Forges](guides/forges.md): GitHub App Verified GraphQL commits, GitHub `tokenSecretRef` quickstart, GitLab REST v4, Forgejo, and Gitea REST v1.
- [GitOps Engines & Storm Guards](guides/gitops-engines.md): Flux v2 and Argo CD packs, 3-layer watch storm guard, validator profiles, and offline evals.
- [Human-in-the-Loop Approvals](guides/hitl-approvals.md): `WaitingApproval` checkpoints, Slack interactive quorum approvals, pre-pause sandbox teardown, and verified `decidedBy`.
- [SQLite & PostgreSQL HA](guides/ha-postgres.md): Single-replica SQLite WAL vs multi-replica PostgreSQL HA with advisory locks, `SKIP LOCKED`, `LISTEN`/`NOTIFY` SSE, and leader election.
- [AuthN, RBAC & Multi-Tenancy](guides/authn-rbac.md): `--auth-mode=none|oidc|k8s`, `--watch-namespace`, `rbac.namespaced=true`, `whoami`, and JSONL audit export.
- [Ownership ACLs, Multi-Approval Quorums, and Verified Identity](guides/acls-and-ownership.md): Deterministic `$0` Ownership resolver, verified OIDC/Kubernetes/trusted-proxy identity, `OwnerACLConfig`, `requireDistinctApprover`, `minApprovals` quorums, opt-in `ValidatingAdmissionPolicy`, and `authz.denied` audit logs.
- [Multi-Cluster Inspection (`TargetCluster`) and Federated Fleet](guides/multicluster-and-fleet.md): `TargetCluster` CRD (`apiServer` or `kubeconfigSecretRef`), multi-cluster read-only K8s scopes, and outbound-only Federated Fleet Hub/Spoke sync with `FABER_FLEET_TOKEN`.
- [Observability](guides/observability.md): Prometheus `/metrics`, `PrometheusRule` alerts, OTel tracing, and bundled Grafana dashboard.

## Architecture Decision Records

- [ADR 0001: `faberops.dev/v1beta1` Seven-CRD Model and Runtime Contracts](adr/0001-v1beta1-seven-crd-model.md): Locked v2.0.0 design covering the 7 `v1beta1` CRDs, single trust formula, `status.evidence` and `status.verification`, Ownership resolver, slim FTS5 Gold/Silver/Bronze memory, and Catalog v2 categories.

## Reference

- [CRD API Reference](reference/api.md): Auto-generated OpenAPI schema, printer columns, and CEL validation rules for all 7 `v1beta1` CRDs.
- [`faberctl` CLI Reference](reference/cli.md): Auto-generated command, subcommand, and flag reference for `faberctl`.
- [Helm Chart Values Reference](reference/helm-values.md): Complete values reference for `oci://ghcr.io/faberops/charts/faber`.
