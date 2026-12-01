# FaberOps Catalogs (Recipes, Inputs, Tools, and Outputs)

Faber decouples operational automation packs from operator binary releases using versioned, OCI-distributed **FaberOps Catalogs**. You can browse, inspect, render, diff, upgrade, validate, test, and publish reusable packs across four composable categories (`recipes`, `inputs`, `tools`, and `outputs`) via `faberctl catalog`, the embedded Web GUI Catalog Browser (`/catalog`), or declarative GitOps workflows.

## Three-Tier Distribution Model

Faber loads catalog packs from three complementary tiers using one uniform `catalog.faberops.dev/v1alpha1` pack format:

1. **Embedded Core (`embedded://core`)**: Compiled directly into `faber` and `faberctl` for zero-network, day-1 offline onboarding. It ships the 5 flagship starter recipes (`cert-and-secret-watch`, `flux-failure-fixer`, `argocd-sync-fixer`, `ops-hygiene`, and `renovate-cochange-fixer`) plus starter packs across `inputs/` (`db-pool-logs`, `flux-v2-watch`, `argocd-watch`), `tools/` (`observability-victoria`, `k8s-flux-readonly`, `sandbox-kubeconform`), and `outputs/` (`gitops-draft-pr`, `k8s-safe-restart`, `notify-webhook`).
2. **Official Community Catalog (`oci://ghcr.io/faberops/catalog`)**: Maintained in the Apache-2.0 repository `github.com/faberops/catalog` and published as versioned, keyless Cosign-signed OCI v2 artifacts (for example `oci://ghcr.io/faberops/catalog:v1`) with an `application/vnd.faberops.catalog.v1` artifact type and machine-readable `index.json`.
3. **Private and Enterprise OCI Registries (`oci://registry.company.internal/faber-catalog`)**: Any organization can host an internal catalog repository in Git, validate packs in CI, and publish to a private OCI v2 registry with `faberctl catalog publish`. Both `faber` and `faberctl` authenticate to private registries using `FABER_CATALOG_TOKEN` (injected from `catalog.registryAuthExistingSecret` in Helm) and never forward your Faber API `FABER_TOKEN` to external registries.

By default, Faber serves only the Embedded Core catalog and makes zero outbound network calls until you configure `catalog.sources` (or pass `--source` to `faberctl catalog`).

## Pack Categories and Anatomy

Every catalog repository organizes packs into four directories matching the Faber pipeline:

| Category | Kubernetes CRs | Purpose |
| --- | --- | --- |
| `recipes/` | `PolicyTemplate`, `MaintenancePolicy` | End-to-end remediation and maintenance blueprints combining triggers, tools, prompts, schemas, and routes. |
| `inputs/` | `PolicyTemplate` (trigger and `preChecks` fragments) | Curated watch rules, `$0` deterministic `preChecks`, and log or metric failure signatures. |
| `tools/` | `ToolProfile` | Reusable MCP server endpoints, scoped read-only Kubernetes rules, and sandbox validator variants (`base`, `security`, `iac`). |
| `outputs/` | `ActionProfile`, `NotificationProfile` | Reusable PR workflows, bounded `K8sAction` profiles, and outbound webhook or alert sinks. |

Each pack folder contains:

```text
recipes/sample-health-watch/
  pack.yaml        # Metadata, tier, defaultTrustMode, parameters, requiredRBAC, requiredSecrets
  template.yaml    # Parameterized faberops.dev/v1alpha1 manifest(s) using {{ .param }}
  README.md        # Operator documentation, blast radius, and parameter reference
  evals/           # Offline eval fixtures executed by faberctl catalog test
```

## CLI Workflow (`faberctl catalog`)

`faberctl catalog` provides 10 subcommands covering both pack consumption and catalog authoring. See the [`faberctl` CLI Reference](../reference/cli.md#faberctl-catalog) for complete flag tables.

### 1. Search and Inspect Packs

Search the embedded catalog offline, or merge in one or more OCI or local sources with repeatable `--source` flags:

```bash
# Search the embedded core catalog with zero network calls
faberctl catalog search

# Search the official OCI catalog by category, tag, or operational tier
faberctl catalog search flux \
  --source oci://ghcr.io/faberops/catalog:v1 \
  --category recipes \
  --tier gitops-pr

# Inspect full metadata, parameters, required RBAC, required secrets, and template preview
faberctl catalog inspect recipes/flux-failure-fixer \
  --source oci://ghcr.io/faberops/catalog:v1
```

### 2. Install Parameterized GitOps YAML

`faberctl catalog install` renders parameterized YAML without mutating your cluster unless you explicitly opt into `--apply`. Undeclared parameter names are rejected immediately to catch typos early:

```bash
faberctl catalog install recipes/flux-failure-fixer \
  --source oci://ghcr.io/faberops/catalog:v1 \
  --namespace faber \
  --set repositoryRef=home-ops \
  --set modelProfile=default-model \
  --out-dir ./kubernetes/apps/faber/policies
```

Every rendered file is stamped with provenance comments and Kubernetes resource annotations so GitOps reviewers and future upgrades always know the exact source, pack version, digest, and parameters:

```yaml
# faber-catalog: oci://ghcr.io/faberops/catalog/recipes/flux-failure-fixer:1.0.0@sha256:9d4f...
# faber-catalog-params: {"modelProfile":"default-model","name":"flux-failure-fixer","namespace":"faber","repositoryRef":"home-ops"}
apiVersion: faberops.dev/v1alpha1
kind: PolicyTemplate
metadata:
  name: flux-failure-fixer
  namespace: faber
  annotations:
    faberops.dev/catalog-source: "oci://ghcr.io/faberops/catalog/recipes/flux-failure-fixer:1.0.0@sha256:9d4f..."
    faberops.dev/catalog-pack: "recipes/flux-failure-fixer"
    faberops.dev/catalog-version: "1.0.0"
```

See [config/samples/v170-catalog-installed-policy.yaml](../../config/samples/v170-catalog-installed-policy.yaml) for a complete runnable `PolicyTemplate` and `MaintenancePolicy` sample stamped with catalog provenance.

### 3. Diff and Upgrade Installed Packs

Compare your committed GitOps directory against a newer catalog release and upgrade files in place while preserving each file's recorded `# faber-catalog-params:` values:

```bash
# Inspect unified diffs and any new RBAC delta before changing files
faberctl catalog diff ./kubernetes/apps/faber/policies \
  --source oci://ghcr.io/faberops/catalog:v1

# Preview upgrades without modifying files
faberctl catalog upgrade ./kubernetes/apps/faber/policies \
  --source oci://ghcr.io/faberops/catalog:v1 \
  --dry-run

# Apply upgrades in place for review in a Git PR
faberctl catalog upgrade ./kubernetes/apps/faber/policies \
  --source oci://ghcr.io/faberops/catalog:v1
```

## Flux `OCIRepository` and Cosign Keyless Verification

Official FaberOps catalog artifacts published to `ghcr.io/faberops/catalog` are signed with Sigstore Cosign keyless OIDC identities from GitHub Actions.

### Verify Directly with Cosign

Verify an artifact digest before pinning or mirroring it into an internal registry:

```bash
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/faberops/catalog/\.github/workflows/release\.ya?ml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$' \
  ghcr.io/faberops/catalog:v1
```

### Verify Continuously with Flux `OCIRepository`

If you use Flux v2 to track catalog releases or sync signed OCI artifacts in-cluster, declare a Flux `OCIRepository` with Cosign verification enabled:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1beta2
kind: OCIRepository
metadata:
  name: faberops-catalog
  namespace: flux-system
spec:
  interval: 1h
  url: oci://ghcr.io/faberops/catalog
  ref:
    semver: ">=1.0.0 <2.0.0"
  verify:
    provider: cosign
    matchOIDCIdentity:
      - issuer: "^https://token\\.actions\\.githubusercontent\\.com$"
        subject: "^https://github\\.com/faberops/catalog/\\.github/workflows/release\\.ya?ml@refs/tags/v[0-9]+\\.[0-9]+\\.[0-9]+$"
```

## Web GUI Catalog Browser (`/catalog`) and Helm Configuration

Faber's embedded Web GUI includes a 4-tab **Catalog Browser** at `/catalog` organized by category (**Recipes**, **Inputs**, **Tools**, and **Outputs**). Operators can filter by query, tier, tag, or source, fill in typed parameter inputs, inspect the exact RBAC delta, and preview or copy provenance-pinned GitOps YAML.

The browser talks to three controller HTTP endpoints (all enforcing configured AuthN and read RBAC):

- `GET /api/v1/catalog`: Lists merged packs from the embedded catalog and configured external sources (filterable by `q`, `category`, `tag`, `tier`, and `source`), plus sync status per source.
- `GET /api/v1/catalog/{category}/{name}`: Returns full pack details, parameters, README, and required RBAC.
- `POST /api/v1/catalog/render`: Pure read-only preview endpoint that substitutes parameters and returns rendered GitOps YAML and its `rbacDelta` without writing to etcd or the database. Because it performs no cluster mutation, it stays available even when `ui.readOnly=true`.

### Configure External Catalog Sources in Helm

By default, `catalog.sources` is empty (`[]`) so the controller serves only Embedded Core packs. Add OCI or local sources via Helm values:

```bash
# Optional Secret for private OCI registries (token or user:password)
kubectl -n faber create secret generic faber-catalog-auth \
  --from-literal=token="$REGISTRY_PULL_TOKEN"

helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.7.0 \
  --namespace faber \
  --set 'catalog.sources={oci://ghcr.io/faberops/catalog:v1,oci://registry.company.internal/faber-catalog:v1}' \
  --set catalog.refreshInterval=15m \
  --set catalog.registryAuthExistingSecret=faber-catalog-auth \
  --set catalog.registryAuthSecretKey=token
```

These values map to the controller flags `--catalog-source` (repeatable) and `--catalog-refresh-interval` (default `15m`) plus the `FABER_CATALOG_TOKEN` environment variable. Plaintext tokens are disallowed in `values.yaml`. If `networkPolicy.enabled=true`, allow HTTPS (`443`) egress to your configured OCI registry host under `networkPolicy.extraEgress`.

Monitor catalog synchronization and loaded pack counts via Prometheus metrics `faber_catalog_sync_total` (`source`, `result`) and `faber_catalog_packs_loaded` (`category`). See [Observability](observability.md).

## RBAC Transparency and Safe-by-Default RW Trust Rules

Catalog packs never escalate cluster permissions silently and cannot ship unsafe autonomous write defaults:

1. **Explicit RBAC delta on every render**: `pack.yaml` declares exact `spec.requiredRBAC.read` and `spec.requiredRBAC.write` rules. `faberctl catalog inspect`, `install`, `diff`, `upgrade`, and the Web GUI `/catalog` preview display the full `RBACDelta` alongside a ready-to-paste Helm `rbac.extraRules` and `rbac.writeRules` snippet. Remember that Faber's default Helm install is strictly read-only (`rbac.writeRules: []`) and `v1` `Secret` access is unconditionally blocked in the runtime.
2. **Safe-by-default trust mode on `tier: rw` packs**: `faberctl catalog validate` fails any `tier: rw` pack unless `spec.defaultTrustMode` is `Observe` or `HITL` (never `AITL` or `Auto`) and verifies that every rendered `ActionProfile` or `MaintenancePolicy` inside the pack also defaults to `Observe` or `HITL`. Operators explicitly graduate trusted policies later after reviewing their 7-day Shadow Scorecard.
3. **Mandatory safety evals on `tier: rw` recipes**: Every `tier: rw` recipe must ship offline fixtures under `evals/` covering a healthy no-op case, a valid trigger case, and a negative do-not-act safety case.
4. **Offline CRD, CEL, RE2, and secret validation**: `faberctl catalog validate` checks every pack against all 9 compiled `faberops.dev/v1alpha1` OpenAPI schemas and CEL rules offline, validates every regex against Go RE2 syntax, rejects hardcoded secrets or plaintext tokens, and flags `Secret` resource references.

## Contributing or Hosting a Private Catalog

Use `faberctl catalog init`, `validate`, `test`, `build`, and `publish` to create a private corporate catalog or contribute a new pack to `github.com/faberops/catalog`.

### 1. Scaffold a New Catalog Repository

```bash
faberctl catalog init ./acme-faber-catalog --name acme-faber-catalog
cd ./acme-faber-catalog
```

`catalog init` creates the standard `inputs/`, `tools/`, `outputs/`, and `recipes/` layout, a working `recipes/sample-health-watch/` pack with an offline eval fixture, `index.json`, `README.md`, and `.github/workflows/validate.yaml`.

### 2. Author `pack.yaml` and `template.yaml`

Define parameters, operational tier, default trust mode, and exact RBAC rules in `pack.yaml`:

```yaml
apiVersion: catalog.faberops.dev/v1alpha1
kind: CatalogPack
metadata:
  name: sample-health-watch
  category: recipes
  version: 0.1.0
  title: Sample Workload Health Watch
  description: Read-only workload health watch checking Deployment readiness before waking the LLM.
  tags: [kubernetes, deployments, readonly]
  maintainers:
    - platform-team
spec:
  minFaberVersion: "v1.7.0"
  tier: readonly
  defaultTrustMode: Observe
  parameters:
    - name: namespace
      description: Namespace where the PolicyTemplate is installed
      default: faber
    - name: targetNamespace
      description: Namespace of the workload Deployment to watch
      required: true
      default: default
    - name: appLabel
      description: Value of the app label selector on target Deployments
      required: true
      default: sample-app
  requiredRBAC:
    read:
      - apiGroups: [""]
        resources: ["pods", "events"]
        verbs: ["get", "list"]
      - apiGroups: ["apps"]
        resources: ["deployments"]
        verbs: ["get", "list"]
  requiredSecrets: []
```

### 3. Validate, Test, Build, and Publish

Run full schema validation, offline evals, deterministic index generation, and OCI publishing:

```bash
# Validate every pack against all 9 CRDs, CEL rules, RE2 regexes, RW trust gates, and secret scans
faberctl catalog validate .

# Run all offline eval fixtures under evals/
faberctl catalog test .

# Generate a deterministic index.json manifest (pass --version <semver> to stamp a catalog release version)
faberctl catalog build . --name acme-faber-catalog

# Push the catalog bundle to your OCI v2 registry
export FABER_CATALOG_TOKEN="robot-user:$REGISTRY_TOKEN"
faberctl catalog publish . oci://registry.company.internal/faber-catalog:0.1.0
```

You can pass `--token` to `faberctl catalog publish` instead of `FABER_CATALOG_TOKEN`, and you can sign the published digest immediately afterward with `cosign sign registry.company.internal/faber-catalog@sha256:<digest>`.

To contribute a pack to the official community catalog, fork `github.com/faberops/catalog`, add your pack folder under the appropriate category with `pack.yaml`, `template.yaml`, `README.md`, and `evals/`, confirm `faberctl catalog validate .` and `faberctl catalog test .` both pass, and open a Pull Request.
