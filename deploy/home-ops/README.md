# faber home-ops Flux Deploy Handoff Package

Ready-to-handoff Flux manifests for deploying `faber` v0.1 and `kubernetes-sigs/agent-sandbox` v1.0.12 (chart `0.1.5`) onto `janpuc/home-ops`.

Do not apply these directly with `kubectl`. Hand this package to `kubernetes` in one consolidated deploy request once the prerequisites below are complete.

## Package Contents

- `agent-sandbox-system/`: Flux `Kustomization`, `Namespace`, `GitRepository` (`v1.0.12`), and `HelmRelease` (chart `0.1.5`, `controller.extensions: true`, `router.enabled: false`, `64Mi` memory request, pinned off `k8s-0` to `k8s-1` and `k8s-2`).
- `faber/`: Flux `Kustomization`, `Namespace`, `miroir-fast` `2Gi` PVC (`faber-data`), `kopiur` `SnapshotPolicy` and `SnapshotSchedule` (or swap to the shared `components/kopiur/backup` component), `ExternalSecret` for the `faber` 1Password item, `LiteLLMVirtualKey` (`keyAlias: faber`, `5` USD per `7d`), `faber-controller` `Deployment` (`64Mi` request, `256Mi` limit, pinned off `k8s-0`, non-root uid/gid `65532`) and `Service`, `ServiceMonitor` on `:9090`, and internal-only `envoy-internal` `HTTPRoute` for `faber.janpuc.com` with no Gatus HTTP conditions.
- Referenced shared manifests from this repository:
  - CRDs: `config/crd/bases/faber.home-operations.com_*.yaml`
  - Least-privilege RBAC: `config/rbac/rbac.yaml` (secrets and configmaps readable only in namespace `faber`, never cluster-wide)
  - NetworkPolicies and `SandboxTemplate`: `config/networkpolicy/` (`gvisor`, `automountServiceAccountToken: false`, explicit empty egress list blocking RFC1918 and tailnet `100.64.0.0/10`, ingress only from `faber-controller` on TCP `8080` and `9090`, `SandboxWarmPool` replicas `0`)
  - Pilot CRs: `config/samples/home-ops-repository.yaml` and `config/samples/ops-hygiene-policy.yaml`
  - Grafana dashboard: `deploy/dashboards/faber.json` (import or wrap in a `GrafanaDashboard` CR with label `dashboards: grafana`)

## Prerequisites Before Opening the Flux Deploy Request

1. **Create the dedicated `faber` GitHub App (Jan)**
   - Name: `faber` (never reuse `janpuc-agent` or `github-bot`).
   - Permissions: `contents: write`, `pull_requests: write`, `metadata: read`, no webhook.
   - Install only on `janpuc/home-ops` and exclude from `MainProtec` bypass rules.
   - Store `FABER_GITHUB_APP_ID`, `FABER_GITHUB_INSTALLATION_ID` and `FABER_GITHUB_PRIVATE_KEY` in a 1Password item named `faber` accessible by `onepassword-connect`.
   - Update `spec.github.appId` and `spec.github.installationId` in `config/samples/home-ops-repository.yaml` (or the `home-ops` copy) with the real numeric IDs.

2. **Build and publish multi-arch container images**
   - Controller image from root `Dockerfile` (`linux/amd64` and `linux/arm64`) pushed to `ghcr.io/janpuc/faber-controller:<tag>` and pinned in `deploy/home-ops/faber/deployment.yaml`.
   - Offline Tier 1 validator sandbox image from `sandbox-image/Dockerfile` (`linux/amd64` and `linux/arm64`) pushed to `ghcr.io/janpuc/faber-validator:<tag>` and pinned in `config/networkpolicy/sandbox-template.yaml`.

3. **Verify `agent-sandbox` chart source and values**
   - Confirm whether `home-ops` pulls chart `0.1.5` via `GitRepository` (`./helm` at tag `v1.0.12`) or an OCI mirror.
   - Confirm `controller.extensions: true` installs `v1beta1` `SandboxTemplate`, `SandboxClaim` and `SandboxWarmPool` CRDs cleanly on Talos v1.14.7 and Kubernetes v1.37.3.

4. **Confirm SQLite backup approach**
   - `faber` opens SQLite in WAL mode with `SetMaxOpenConns(1)` so `kopiur` snapshot backups stay non-blocking.
   - Either keep `pvc.yaml` plus `kopiur-backup.yaml` (`copyMethod: Snapshot`, `volumeSnapshotClassName: miroir`) or switch `faber/ks.yaml` to the shared `../../../../components/kopiur/backup` component with `APP=faber-data`, `KOPIUR_CAPACITY=2Gi`, `KOPIUR_STORAGECLASS=miroir-fast` and `KOPIUR_COPYMETHOD=Snapshot`.

## Post-Deploy Verification Checklist (v0.1 Pass Criteria)

1. Confirm `agent-sandbox` controller and `faber-controller` pods are scheduled only on `k8s-1` or `k8s-2` (never `k8s-0`) within their `64Mi` memory requests.
2. Confirm `https://faber.janpuc.com` serves the embedded Web GUI over `envoy-internal`, `/api/v1/health` returns `200 ok`, `/api/v1/events` streams SSE frames and Prometheus scrapes `:9090/metrics` via the `ServiceMonitor`.
3. Import `deploy/dashboards/faber.json` into Grafana and confirm all 10 `faber_*` metrics resolve.
4. Run the Tier 1 `gvisor` sandbox smoke test and verify zero secrets, zero Kubernetes ServiceAccount token and zero LAN or tailnet (`100.64.0.0/10`) egress from inside the sandbox.
5. Run a manual `ops-hygiene` `RemediationRun` (`dryRun: true` first, then live) and verify:
   - Total LiteLLM spend stays under `0.10` USD.
   - Hard diff gate blocks any test diff touching `talos/**`, `.github/workflows/**` or `flux/**`.
   - Generated PR carries GitHub-signed `Verified` commits under `MainProtec`, passes CI and `kritika` review, and re-running updates the same `agent/ops-hygiene/<key>` branch without opening a duplicate PR.
