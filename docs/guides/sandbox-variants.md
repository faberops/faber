# Specialized Zero-Egress Sandbox Variants

Faber keeps its default Tier 1 sandbox image lean so day-one manifest validation stays fast and light. When your playbooks also validate security posture, policy-as-code, deprecated Kubernetes APIs, or OpenTofu infrastructure code, you can enable specialized zero-egress sandbox variants per `Playbook` or `Repository` without bloating the base image.

## Sandbox Images Compared

Every sandbox image runs `sandboxd` (`kubernetes-sigs/agent-sandbox`) as non-root UID/GID `65532` on a read-only root filesystem with `automountServiceAccountToken: false`, `networkPolicy.egress: []`, and zero secrets mounted. All variants inherit `sandbox.runtimeClassName` (set to `gvisor` on clusters with gVisor) and `sandbox.warmPoolReplicas` (default `0` for zero idle RAM).

| Variant (`spec.requires.validator.variant`) | Image | Default `SandboxTemplate` | Bundled Offline Tools | Best For |
| --- | --- | --- | --- | --- |
| `base` (default) | `ghcr.io/faberops/faber-sandbox` | `faber-validator` | Offline `kubeconform` (K8s `v1.34.12` + 8 GitOps CRD schemas), `helm`, `kustomize`, `flate`, `yq`, `git` | Flux, Argo CD, Helm, and Kustomize manifest fixes |
| `security` | `ghcr.io/faberops/faber-sandbox-security` | `faber-validator-security` | Offline `trivy` (`config` misconfiguration scanner), `kyverno` CLI, `pluto`, offline `kubeconform`, `yq`, `git` | Misconfiguration hardening, Kyverno policy checks, deprecated API upgrades |
| `iac` | `ghcr.io/faberops/faber-sandbox-iac` | `faber-validator-iac` | OpenTofu (`tofu`), `tflint`, `git` | Terraform and OpenTofu formatting, syntax validation, and linting |
| `gitops` | `ghcr.io/faberops/faber-sandbox-gitops` | `faber-validator-gitops` | `flate`, offline `kubeconform` (K8s `v1.34.12` + 8 GitOps CRD schemas), `pluto`, `yq`, `rg`, `fd`, `git` | GitOps PR review diffs, Flux and Helm rendering, deprecated API detection, and fast repo search |

In `faber-sandbox-security`, the container environment sets `HOME=/tmp`, `TRIVY_CACHE_DIR=/tmp/trivy-cache`, `TRIVY_SKIP_CHECK_UPDATE=true`, `TRIVY_SKIP_VERSION_CHECK=true`, and `TRIVY_DISABLE_TELEMETRY=true` so `trivy config` runs cleanly with a read-only root filesystem and zero internet access.

In `faber-sandbox-iac`, `tofu` and `tflint` run completely offline inside `/workspace`. Commands that require downloading remote provider binaries (`tofu init` against a public registry) will fail as expected because egress is blocked. Use local formatting, static checks, or pre-vendored module layouts.

In `faber-sandbox-gitops`, the container runs as non-root UID/GID `65532` with `HOME=/tmp`, `XDG_CACHE_HOME=/tmp/cache`, `XDG_CONFIG_HOME=/tmp/config`, `XDG_DATA_HOME=/tmp/data`, read-only root filesystem support, and `egress: []`. It combines `flate`, offline `kubeconform`, `pluto`, `yq`, `rg`, and `fd` for deterministic GitOps manifest rendering and PR change reviews without network access or secrets. When a `Playbook` enables `spec.evidence.fetchReleaseNotes`, the controller fetches allowlisted upstream release notes on the control plane and mounts them read-only at `/workspace/.faber-context/release-notes.md` before the sandbox starts.

## Enabling Variants in Helm

All variants are opt-in and disabled by default. Variant `SandboxTemplate` and zero-replica `SandboxWarmPool` resources render only when both `sandbox.enabled=true` and `sandbox.variants.<name>.enabled=true` are set.

Enable the security variant alongside the base sandbox:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.4.4 \
  --namespace faber \
  --set sandbox.enabled=true \
  --set sandbox.variants.security.enabled=true
```

Enable both security and IaC variants with gVisor kernel hardening:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.4.4 \
  --namespace faber \
  --set sandbox.enabled=true \
  --set sandbox.runtimeClassName=gvisor \
  --set sandbox.variants.security.enabled=true \
  --set sandbox.variants.iac.enabled=true
```

You can override the generated template name or pin an immutable digest for either variant in `values.yaml` (see the [Helm Chart Values Reference](../reference/helm-values.md#tier-1-sandbox-sandbox)):

```yaml
sandbox:
  enabled: true
  runtimeClassName: gvisor
  variants:
    security:
      enabled: true
      templateName: faber-validator-security
      image:
        repository: ghcr.io/faberops/faber-sandbox-security
        digest: ""
    iac:
      enabled: true
      templateName: faber-validator-iac
      image:
        repository: ghcr.io/faberops/faber-sandbox-iac
        digest: ""
    gitops:
      enabled: true
      templateName: faber-validator-gitops
      image:
        repository: ghcr.io/faberops/faber-sandbox-gitops
        digest: ""
```

## Selecting a Variant from a `Playbook` or `Repository`

Declare the required sandbox variant on a `Playbook` via `spec.requires.validator.variant`, or point a `Repository` directly to a template with `spec.validator.sandboxTemplateRef`.

### Security Scanner `Playbook` (`security`)

```yaml
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: pqc-tls-migrator
  namespace: faber
spec:
  requires:
    validator:
      required: true
      variant: security
      profiles:
        - kubeconform
```

### IaC Validator `Playbook` (`iac`)

```yaml
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: opentofu-drift-fixer
  namespace: faber
spec:
  requires:
    validator:
      required: true
      variant: iac
      profiles:
        - opentofu
```

### GitOps Diff Validator (`gitops`)

Select the `gitops` variant on a `Playbook` via `spec.requires.validator.variant: gitops` (or point `Repository.spec.validator.sandboxTemplateRef.name` to `faber-validator-gitops`):

```yaml
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: pr-change-reviewer
  namespace: faber
spec:
  requires:
    validator:
      required: true
      variant: gitops
  evidence:
    fetchReleaseNotes: true
    allowedHosts:
      - api.github.com
    maxBytes: 65536
    timeout: 10s
```

### Using a Custom `SandboxTemplate`

If you build your own zero-egress `SandboxTemplate` (for example with custom corporate schemas or internal CLI tools), point a `Repository` directly to it with `spec.validator.sandboxTemplateRef`:

```yaml
apiVersion: faberops.dev/v1beta1
kind: Repository
metadata:
  name: home-ops
  namespace: faber
spec:
  validator:
    mode: image
    sandboxTemplateRef:
      name: custom-org-validator
    commands:
      - "trivy config --severity HIGH,CRITICAL --exit-code 1 kubernetes/apps"
      - "pluto detect-files -d kubernetes/apps"
      - "kubeconform -strict -summary kubernetes/apps"
```

Cross-namespace `sandboxTemplateRef` references are denied by default unless `--allow-cross-namespace-refs=true` is set on the controller.

For IaC repositories using the `iac` variant, typical offline validation commands are:

```yaml
commands:
  - "tofu fmt -check -recursive"
  - "tflint --recursive"
```

## Template Resolution Precedence

When a `Repository` enables `spec.validator` or a `Playbook` sets `spec.requires.validator.required: true`, Faber selects the `SandboxTemplate` in this order (highest precedence first):

1. Explicit custom `Repository.spec.validator.sandboxTemplateRef` (any name other than the generic `faber-validator` default)
2. Default template name derived from `Playbook.spec.requires.validator.variant`:
   - `base` resolves to `faber-validator`
   - `security` resolves to `faber-validator-security`
   - `iac` resolves to `faber-validator-iac`
   - `gitops` resolves to `faber-validator-gitops`
3. Fallback `Repository.spec.validator.sandboxTemplateRef` (`faber-validator`)

If you rename a variant template via `sandbox.variants.security.templateName` in Helm, set `sandbox.variants.<name>.templateName` or `Repository.spec.validator.sandboxTemplateRef.name` to match that custom name.

## CNCF / NVIDIA OpenShell Sandbox Provider

For playbooks that need scoped outbound access to package or module registries (such as `npm`, `PyPI`, `cargo`, `OpenTofu` providers, or private OCI registries) without mounting raw credentials inside the sandbox, Faber includes `sandbox.OpenShellProvider` (`internal/engine/sandbox/openshell.go`) built on the official Apache-2.0 CNCF/NVIDIA OpenShell Go SDK (`github.com/ai-openshell/sdk-go`).

- **Default zero-egress parity**: When `EgressAllowlist` is empty, `BuildOpenShellPolicy` installs Landlock filesystem confinement scoped to `/workspace` and `/tmp` plus an explicit empty `NetworkPolicies` map (default-deny egress).
- **Scoped egress and credential brokerage**: Adding hostnames to `EgressAllowlist` (for example `registry.npmjs.org` or `registry.terraform.io`) and attaching OpenShell `Providers` lets the OpenShell supervisor proxy approved requests and inject credentials outside the sandbox boundary so untrusted code never sees raw tokens.
- **Identical `Tier1Session` contract**: `OpenShellProvider` returns the same `sandbox.Tier1Session` as `AgentSandboxProvider`, preserving read-only `/workspace/.faber-context/` enforcement, offline git history, operator-side diff extraction, symlink rejection, and `faber_sandbox_duration_seconds` metrics.

## Related Documentation

- [Tier 1 Quickstart](../getting-started/quickstart-tier1.md): Enabling `agent-sandbox` and running your first sandboxed PR
- [Threat Model](../concepts/threat-model.md): Sandbox isolation, zero-egress NetworkPolicy, and gVisor hardening
- [Helm Chart Values Reference](../reference/helm-values.md#tier-1-sandbox-sandbox): Complete `sandbox.*` and `sandbox.variants.*` reference
- [CRD API Reference](../reference/api.md#repository): Full `Repository.spec.validator` schema
