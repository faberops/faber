# Tier 0 quickstart: read-only pilot

Run a Pod readiness check without a model, Git credentials, or Connectors.

- Use Kubernetes 1.28 or newer, such as k3s, Talos, kind, or a managed cluster. Check your current `kubectl` context before installing.
- Faber and Proba run on Linux AMD64 and ARM64. The chart requests 64 MiB of memory for the controller and 16 MiB for Proba, with limits of 256 MiB and 64 MiB respectively.
- The default SQLite store needs a 2 GiB ReadWriteOnce volume. Make sure a StorageClass can provision it. The default NetworkPolicy allows Kubernetes API traffic on TCP ports 443 and 6443.
- Install `kubectl`, Helm 3.12 or newer, and `curl`. You need permission to install CRDs and RBAC.

## 1. Install Faber

```bash
helm install faber oci://ghcr.io/faberops/charts/faber --version 2.5.0 -n faber --create-namespace
```

The default chart does not grant writes to your workloads. Its Secret permissions are scoped to the release namespace. To check for cluster-wide Secret access, run this as a user allowed to impersonate the ServiceAccount:

```bash
kubectl auth can-i get secrets --all-namespaces --as=system:serviceaccount:faber:faber
```

Expect `no` with the default RBAC. Tier 0 does not start a validation sandbox. If you enable one in Tier 1, gVisor is optional. [Tier 1](quickstart-tier1.md) proposes Git changes through pull requests for Flux or Argo CD rather than writing to your workloads.

## 2. Install faberctl

```bash
curl -fsSL https://faberops.dev/install.sh | sh
```

The installer puts `faberctl` in `~/.local/bin`. Make sure that directory is on your PATH. For a manual download, use [GitHub Releases](https://github.com/faberops/faber/releases/latest).

## 3. Run the pilot

Check a test Pod. The pilot waits for Faber and opens and closes its own connection. It creates test resources without changing your workloads or Git.

```bash
faberctl pilot
```

On a fresh install, expect:

```text
Checked Pod readiness: faber/pilot-ready
Result: Ready (pre-check passed)
No model was used.
Run cost: $0.00
7-day scorecard: 1 shadow run, 100.0% pre-check skip rate, $0.0000 model spend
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

Pilot cleanup only removes labeled pilot resources. Helm uninstall does not remove CRDs installed by Helm or existing data volumes.

For a full removal, run the following **only if this was the only Faber installation and the `faber` namespace was dedicated to it**. Deleting these CRDs deletes Faber resources in every namespace. Deleting the PVC can permanently remove run history.

```bash
kubectl -n faber delete pvc faber-data --ignore-not-found
kubectl delete crd \
  automationruns.faberops.dev automations.faberops.dev connectors.faberops.dev \
  playbooks.faberops.dev repositories.faberops.dev targetclusters.faberops.dev \
  trustpolicies.faberops.dev --ignore-not-found
kubectl delete namespace faber --ignore-not-found
```

## Optional: add a model

Follow the [model setup guide](../guides/five-minute-demo.md#step-3-connect-an-llm-or-run-offline-with-a-mock-llm) to try a read-only incident brief. The offline mock returns a fixed brief. A hosted model can require credentials and incur costs.

To inspect and apply the resources yourself, see [manual setup](manual-setup.md).
