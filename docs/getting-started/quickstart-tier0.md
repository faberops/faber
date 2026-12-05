# Tier 0 quickstart: read-only pilot

Run a Pod readiness check without a model, Git credentials, or Connectors. Use a disposable Kubernetes cluster (1.28 or newer), with that cluster selected in your current context. You need `kubectl`, Helm 3.12 or newer, `curl`, and permission to install CRDs and RBAC.

## 1. Install Faber

```bash
helm install faber oci://ghcr.io/faberops/charts/faber --version 2.4.7 -n faber --create-namespace
```

## 2. Install faberctl

```bash
curl -fsSL https://faberops.dev/install.sh | sh
```

The installer puts `faberctl` in `~/.local/bin`. Make sure that directory is on your PATH. For a manual download, use [GitHub Releases](https://github.com/faberops/faber/releases/latest).

## 3. Run the pilot

Once the controller is running, check a test Pod. The pilot opens and closes its own connection to Faber. It creates its own test resources and does not change your workloads or Git.

```bash
faberctl pilot
```

On a fresh install, expect:

```text
Checked Pod readiness: faber/pilot-ready
Result: Ready (pre-check passed)
No model was used.
Run cost: $0.00
7-day scorecard: 1 shadow runs, 100.0% pre-check skip rate, $0.0000 model spend
Next: faberctl scorecard --days 7
```

## 4. Export the scorecard on day 7

```bash
faberctl scorecard --days 7 -o markdown > scorecard.md
```

A healthy pre-check is not an incident brief. Failed runs and skips do not count toward brief timing or estimated savings. The human acknowledgement baseline and SaaS benchmark are comparisons. Estimated savings are not measured savings.

## 5. Clean up

```bash
faberctl pilot clean && helm uninstall faber -n faber
```

Pilot cleanup only removes labeled pilot resources. It does not delete the namespace. Helm uninstall does not remove CRDs installed by Helm or existing data volumes.

## Optional: add a model

Follow the [model setup guide](../guides/five-minute-demo.md#step-3-connect-an-llm-or-run-offline-with-a-mock-llm) to try a read-only incident brief. The offline mock returns a fixed brief. A hosted model can require credentials and incur costs.

To inspect and apply the resources yourself, see [manual setup](manual-setup.md).
