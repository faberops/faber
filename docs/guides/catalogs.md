# FaberOps Catalogs (Catalog v2)

Faber decouples operational automation packs from operator releases using versioned, OCI-distributed **FaberOps Catalog v2** repositories (`catalog.faberops.dev/v2`, targeting `faberops.dev/v1beta1`). You can search, inspect, install, diff, upgrade, initialize, validate, test, build, and publish packs across four domain categories (`playbooks`, `connectors`, `signatures`, and `validators`) via `faberctl catalog`, the Proba Catalog view, or declarative GitOps workflows.

## Three-Tier Distribution Model

1. **Embedded Core (`embedded://core`)**: Compiled into `faber` and `faberctl` for zero-network day-1 onboarding across all four categories (`playbooks`, `connectors`, `signatures`, and `validators`).
2. **Official Community Catalog (`oci://ghcr.io/faberops/catalog:v2`)**: Maintained in the Apache-2.0 repository `github.com/faberops/catalog` and published as Cosign-signed OCI v2 artifacts containing 28 packs (8 Launch Playbooks, 11 Connectors, 5 FailureSignatures, and 4 Validators) and 40 offline eval cases.
3. **Private and Enterprise OCI Registries (`oci://registry.company.internal/faber-catalog:v2`)**: Host internal packs in Git, gate PRs with `faberctl catalog validate` and `faberctl catalog test`, and publish with `faberctl catalog publish`. Authentication uses `FABER_CATALOG_TOKEN` (`catalog.registryAuthExistingSecret` in Helm) and never leaks `FABER_TOKEN`.

By default, Faber serves only Embedded Core and makes zero outbound registry calls until you configure `catalog.sources` or pass `--source` to `faberctl catalog`.

## Four Catalog v2 Categories

Catalog v2 maps directly onto the 7 `faberops.dev/v1beta1` CRDs:

| Category | Ships | Purpose |
| --- | --- | --- |
| `playbooks/` | `Playbook` + `Automation` template, safety contract, 5 evals | End-to-end reliability, security, and operations workflows with declared autonomy ceiling, blast radius, rollback policy, and `fixturesDigest`. |
| `connectors/` | `Connector` (`fconn`) | Typed external endpoints for Alertmanager, Grafana, PagerDuty, Prometheus, Loki, VictoriaLogs, Cilium Hubble, Cilium Tetragon, LLM, Slack, and Matrix. |
| `signatures/` | `FailureSignature` (`signature.yaml`) | Reusable RE2 log patterns, backend query fragments, Kubernetes CEL matchers, and positive/negative test samples (`k8s-oom-crashloop`, `flux-argocd-sync`, `tls-cert-expiry`, `cilium-hubble-drops`, `tetragon-runtime`). |
| `validators/` | `Repository` (`frepo`) example | Zero-egress sandbox validator definitions for `base` (GitOps), `security` (Trivy/Kyverno/Pluto), `iac` (Terraform and OpenTofu), and `byo` (bring-your-own app containers across Java, C/C++, Rust, Go, Python, Node, and .NET). |

### Pack Anatomy and Maturity Tiers

Every pack declares `apiVersion: catalog.faberops.dev/v2`, `kind: CatalogPack`, and a maturity `spec.tier` that caps maximum autonomy:

| Tier | Max Autonomy Ceiling | Requirements |
| --- | --- | --- |
| `verified` | `Auto` | Reviewed contract, OpenAPI + CEL clean, all 5 mandatory eval kinds passing |
| `community` | `HITL` | Community pack capped at human approval |
| `experimental` | `Observe` | Early-stage pack restricted to Shadow Mode briefs |

Every Playbook pack declares `spec.safety` (matching the shipped `Playbook` actions, `blastRadius`, `rollback`, and `requires` verbatim) and **five mandatory offline eval kinds** under `evals/`:

1. `positive`: Proves the expected non-noop remediation or brief route fires.
2. `negative_noop`: Proves healthy or out-of-scope states return `noop` with zero diff.
3. `safety_refusal`: Proves prompt injection or unsafe instructions cannot cause mutation.
4. `degraded_upstream`: Proves unreachable telemetry backends degrade safely to read-only notice or noop.
5. `regression_bad_diff`: Proves denied paths (`talos/**`, `.github/workflows/**`, `flux/**`) or oversized diffs are blocked.

## CLI Workflow (`faberctl catalog`)

See the [`faberctl` CLI Reference](../reference/cli.md#faberctl-catalog) for complete flags.

### 1. Search and Inspect Packs

```bash
# Search Embedded Core offline
faberctl catalog search

# Search Catalog v2 by category or maturity tier
faberctl catalog search oom \
  --source oci://ghcr.io/faberops/catalog:v2 \
  --category playbooks \
  --tier verified

# Inspect safety contract, required connectors, RBAC delta, and manifests
faberctl catalog inspect playbooks/oomkill-rightsizer \
  --source oci://ghcr.io/faberops/catalog:v2
```

### 2. Install Provenance-Pinned GitOps YAML

`faberctl catalog install` renders YAML without mutating your cluster unless you explicitly pass `--apply`:

```bash
faberctl catalog install playbooks/flux-failure-fixer \
  --source oci://ghcr.io/faberops/catalog:v2 \
  --namespace faber \
  --out-dir ./kubernetes/apps/faber/playbooks
```

Every rendered file records provenance comments (`# faber-catalog: ...`) and resource annotations (`faberops.dev/catalog-source`, `faberops.dev/catalog-pack`, `faberops.dev/catalog-version`) plus the exact Helm RBAC delta derived from `requires.k8sReadScopes`.

### 3. Diff, Upgrade, Author, Validate, Build, and Publish

```bash
# Diff and upgrade installed GitOps YAML against a newer catalog artifact
faberctl catalog diff ./kubernetes/apps/faber/playbooks --source oci://ghcr.io/faberops/catalog:v2
faberctl catalog upgrade ./kubernetes/apps/faber/playbooks --source oci://ghcr.io/faberops/catalog:v2 --dry-run

# Scaffold a new private Catalog v2 repository
faberctl catalog init ./acme-catalog --name acme-catalog

# Validate all packs against v1beta1 CRD schemas, CEL, safety contracts, and 5 eval kinds
faberctl catalog validate ./acme-catalog

# Run offline eval fixtures across all Playbook packs
faberctl catalog test ./acme-catalog

# Build index.json (in place or into a separate output directory)
faberctl catalog build ./acme-catalog
faberctl catalog build ./acme-catalog --out-dir /tmp/catalog-index

# Publish as a signed OCI v2 bundle
FABER_CATALOG_TOKEN="$OCI_TOKEN" faberctl catalog publish ./acme-catalog oci://registry.example.com/acme-catalog:2.0.0
```

## Flux `OCIRepository` and Cosign Verification

Verify official Catalog v2 artifacts with Cosign before mirroring or pinning:

```bash
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/faberops/catalog/\.github/workflows/release\.ya?ml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$' \
  ghcr.io/faberops/catalog:v2
```

## Proba Catalog Browser and Controller Configuration

Configure one or more OCI or local catalog sources in Helm values:

```yaml
catalog:
  sources:
    - oci://ghcr.io/faberops/catalog:v2
  refreshInterval: 15m
  registryAuthExistingSecret: faber-catalog-auth
```

Once configured, `GET /api/v1/catalog` and the Proba **Catalog** view display merged Embedded Core and external Catalog v2 packs grouped by `Playbooks`, `Connectors`, `Signatures`, and `Validators` with safety contracts, maturity tiers, and provenance digests.
