# faber Starter Policy Packs

Ready-to-apply `faberops.dev/v1beta1` `Playbook` and `Automation` packs for Flux v2, Argo CD, Prometheus workload rightsizing and read-only platform operations.

For the 5 core packs (`cert-and-secret-watch`, `flux-failure-fixer`, `argocd-sync-fixer`, `ops-hygiene`, and `renovate-cochange-fixer`), you can also use built-in versioned presets (`spec.preset`) directly or render minimal manifests with `faberctl pack render <name> --repo <repo>` (pass `--expanded` for standalone YAML).

Every standalone pack file ships with `spec.suspended: true` by default so you can adjust `spec.repositoryRef.name`, model endpoint URLs and `diffPolicy.allowPaths` before enabling automatic triggers.

## Pack Catalog

| Pack | File | Tier | Trigger | Highlights |
| --- | --- | --- | --- | --- |
| `flux` | [flux-failure-fixer.yaml](flux/flux-failure-fixer.yaml) | Tier 1 | K8s watch (`Kustomization`, `HelmRelease`) | Excludes transient Flux cascade reasons (`DependencyNotReady`, `Progressing`, `ProgressingWithRetry`, `WaitingForRevision`), `maxQueuedRuns: 5`, `settleWindow: 2m`, `kubeconform` profile |
| `flux` | [ops-hygiene.yaml](flux/ops-hygiene.yaml) | Tier 1 | Cron + CloudEvent | Weekly expired silence cleanup and hygiene PRs with `kubeconform` profile |
| `flux` | [renovate-cochange-fixer.yaml](flux/renovate-cochange-fixer.yaml) | Tier 1 | CloudEvent | Draft co-change PRs for failing Renovate dependency updates |
| `argocd` | [argocd-sync-fixer.yaml](argocd/argocd-sync-fixer.yaml) | Tier 1 | K8s watch (`argoproj.io/v1alpha1` `Application`) | Matches `Degraded`, `Failed`/`Error` syncs and `ComparisonError` while excluding `Progressing` and `Running`, `kubeconform` + `kustomize-build` profiles |
| `argocd` | [rbac-argocd-readonly.yaml](argocd/rbac-argocd-readonly.yaml) | RBAC | N/A | Least-privilege read-only `ClusterRole` and `ClusterRoleBinding` for `argoproj.io` `applications` and `applicationsets` |
| `rightsizer` | [resource-rightsizer.yaml](rightsizer/resource-rightsizer.yaml) | Tier 1 | Cron + CloudEvent | 7-day Prometheus p95 memory working-set and CPU rightsizing with `requireApproval: true`, `draft: true` and GPU-pod guardrails |
| `platform` | [alert-triage.yaml](platform/alert-triage.yaml) | Tier 0 | Alertmanager webhook | Strictly read-only alert investigation emitting `Notify` routes |
| `platform` | [cert-and-secret-watch.yaml](platform/cert-and-secret-watch.yaml) | Tier 0 | Daily cron | Read-only audit of unhealthy `ExternalSecret` objects and expiring `Certificate` objects (never reads core Kubernetes `Secret` values) |

## Applying Packs on a Flux Cluster

1. Create a `Repository` in namespace `faber` (for example `cluster-gitops`) pointing to your GitHub, GitLab, Forgejo or Gitea repository.
2. Apply the Flux and platform packs:

```bash
kubectl apply -f examples/packs/flux/
kubectl apply -f examples/packs/platform/
```

3. Update `spec.repositoryRef.name`, model endpoint and MCP URLs to match your cluster, then set `spec.suspended: false` on the policies you want active.

## Applying Packs on an Argo CD Cluster

1. Enable least-privilege read-only Argo CD RBAC in the Helm chart:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.0 \
  --namespace faber \
  --set rbac.argocdReadOnly=true
```

Or apply the standalone RBAC manifest directly:

```bash
kubectl apply -f examples/packs/argocd/rbac-argocd-readonly.yaml
```

2. Apply the Argo CD and optional rightsizer packs:

```bash
kubectl apply -f examples/packs/argocd/argocd-sync-fixer.yaml
kubectl apply -f examples/packs/rightsizer/resource-rightsizer.yaml
```

3. Review `spec.diffPolicy.allowPaths` (`apps/**`, `kubernetes/apps/**`) and `spec.tools.sandbox.validationProfiles` (`kubeconform`, `kustomize-build`), then unsuspend when ready.

## Watch Storm Guards & Validator Profiles

- **Three-layer watch storm guard**: All watch-triggered packs pair transient-reason CEL filtering with `settleWindow: 2m` (re-checking live cluster state before running any LLM or sandbox) and `maxQueuedRuns: 5` (dropping bursts with `faber_triggers_dropped_total{reason="queue_full"}`).
- **Validator profiles**: Packs use `spec.tools.sandbox.validationProfiles` (`kubeconform`, `helm-template`, `kustomize-build`, `kyverno`, `conftest`, `opentofu`) for deterministic offline validation, which merges cleanly with any explicit `validationCommands`.
