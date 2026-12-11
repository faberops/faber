# Proba Web Console

**Proba** (`ghcr.io/faberops/proba`) is the standalone web console for Faber. It ships as a separate container image and optional Kubernetes Deployment rather than being embedded in `faber-controller`, keeping the controller binary free of Node.js assets and isolating browser traffic from cluster credentials.

## Security Architecture

Proba follows a zero-secret, controller-only proxy model:

- **Zero cluster secrets**: The Proba Deployment mounts no Kubernetes ServiceAccount token (`automountServiceAccountToken: false`), reads zero Secrets, and holds zero Kubernetes RBAC permissions.
- **Unprivileged static nginx**: Built from `ui/Dockerfile` on `nginxinc/nginx-unprivileged` running as UID `101` on port `8080`, with a read-only root filesystem and all capabilities dropped.
- **Controller-only egress**: Proba serves static React, Vite, and local WOFF2 fonts (`Geist` and `JetBrains Mono`, zero external CDNs) and reverse-proxies only `/api/v1` and unbuffered `/api/v1/events` SSE streams to `FABER_API_UPSTREAM` (default `http://faber:8080`).
- **Enforced origin header**: Nginx injects `X-Faber-Origin: ui` on every proxied API request so `faber-controller` can enforce `--ui-read-only` (blocking mutating UI calls while allowing read-only inspection and `/api/v1/catalog/render`) or `--ui-enabled=false` (refusing all browser UI traffic with HTTP `403`).

The run event stream applies namespace access checks to both live events and replay. The `runId` filter cannot refer to a run outside the requested namespace. Manual upgrade requests and MCP tool calls enforce the same TrustPolicy owner ACL as REST invocations.

## Enabling Proba via Helm

Enable Proba in your Helm values:

```yaml
proba:
  enabled: true
  replicas: 1
```

Or install directly with Helm:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.5.0 \
  --namespace faber \
  --create-namespace \
  --set proba.enabled=true
```

To run Proba in strictly read-only mode so browser users can inspect runs, evidence, catalogs, and scorecards without approving or pausing from the browser, add:

```yaml
ui:
  readOnly: true
```

To run Faber completely headless with no web console pod and all `X-Faber-Origin: ui` requests denied at the controller:

```yaml
proba:
  enabled: false
ui:
  enabled: false
```

## Opening Proba Locally (`faberctl proba`)

Use `faberctl proba` (or its alias `faberctl ui`) to port-forward the `faber-proba` Service and open the console in your browser:

```bash
faberctl proba --namespace faber
```

To print the local URL without opening a browser tab:

```bash
faberctl proba --namespace faber --no-open --port 8080
```

## Views in Proba

Proba organizes operational state into compact, real-time views backed by `/api/v1` and live SSE events:

- **Runs**: Live run timeline, effective trust decision, SHA-256 `status.evidence` verdict digest, sandbox validation logs, extracted unified diffs, post-merge `status.verification`, and `WaitingApproval` approve or reject controls.
- **Automations**: Active `Automation` bindings, linked `Playbook`, effective trust level, model, and suspension state.
- **Scorecard**: Shadow Scorecard displaying verified precision, median time to brief vs the 15-minute human acknowledgement baseline, `$0` pre-check skip rate, model spend, cost per run, estimated savings against a `$4.00` per completed brief SaaS benchmark, and one-click **Export Markdown** and **Export JSON** buttons.
- **Catalog**: Catalog browser across all four categories (`Playbooks`, `Connectors`, `Signatures`, and `Validators`) with live category filters, maturity tiers, safety contracts, and source provenance.
- **Connectors**: Complete `Connector` (`fconn`) egress inventory showing resolved hosts, capabilities, and readiness.
- **Repositories**: Configured `Repository` (`frepo`) forge targets, validator images, and sync status.
- **TrustPolicies**: Security-owned `TrustPolicy` (`ftp`) ceilings, protected workloads, and active freeze status.
- **TargetClusters and Fleet**: Remote `TargetCluster` (`ftc`) connectivity and federated spoke cluster heartbeats when running in hub mode.
