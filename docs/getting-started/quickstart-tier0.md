# Tier 0 quickstart: read-only pilot

Start with a deterministic Pod check. It uses no model, Git credential, or Connector. Once you see a successful check and a populated scorecard, you can optionally add a model for read-only incident briefs.

## Prerequisites

- A test Kubernetes cluster (1.28 or newer), such as a local `kind` cluster. Your active Kubernetes context must point to it and allow installation of cluster-scoped CRDs and RBAC.
- `kubectl`, Helm 3.12 or newer, `curl`, and `jq`.
- Access to public chart and image registries. No registry login is required for the public images.
- A Faber build that supports pre-checks without a model Connector. The chart pin below follows the release metadata. If the Automation reports `no llm Connector bound`, the published build is older than that support and the smoke test below cannot run yet.

## Install Faber

```bash
FABER_CONTEXT=$(kubectl config current-context)
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.4.5 \
  --kube-context "$FABER_CONTEXT" \
  --namespace faber --create-namespace \
  --set proba.enabled=false --wait --timeout 180s
kubectl --context "$FABER_CONTEXT" -n faber rollout status deploy/faber --timeout=90s
```

This path uses the controller API directly. To install Proba as well, omit `--set proba.enabled=false`.

## Install faberctl

The public release ships `faberctl` binaries for Linux and macOS on x86-64 and ARM64. Run this in the original terminal to install the binary in your home directory.

```bash
(
  set -e
  case "$(uname -s)" in
    Linux) OS=linux ;;
    Darwin) OS=darwin ;;
    *) printf 'Unsupported operating system\n' >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64) ARCH=amd64 ;;
    arm64|aarch64) ARCH=arm64 ;;
    *) printf 'Unsupported architecture\n' >&2; exit 1 ;;
  esac
  mkdir -p "$HOME/.local/bin"
  curl -fsSL "https://github.com/faberops/faber/releases/latest/download/faberctl-$OS-$ARCH" \
    -o "$HOME/.local/bin/faberctl"
  chmod +x "$HOME/.local/bin/faberctl"
)
export PATH="$HOME/.local/bin:$PATH"
```

`faberctl` reads the controller API address from `FABER_SERVER` or accepts `--server`. See the [CLI reference](../reference/cli.md).

## Apply the Pod smoke test

Apply a labeled test Pod, a Playbook that checks its `Ready` condition, and an Automation in `Observe` mode. The controller reads the Pod and records a run. It does not modify workloads or Git.

```bash
kubectl --context "$FABER_CONTEXT" -n faber apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: pilot-ready
  labels:
    app: faber-pilot-smoke
spec:
  automountServiceAccountToken: false
  containers:
    - name: ready
      image: busybox:1.37.0
      command: ["sleep", "3600"]
---
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: pilot-pod-readiness
spec:
  version: "1.0.0"
  prompt: Report why the pilot Pod is not ready.
  preChecks:
    - name: pilot-pod-ready
      kubernetes:
        apiVersion: v1
        kind: Pod
        namespace: faber
        labelSelector:
          matchLabels:
            app: faber-pilot-smoke
        passWhen: 'count > 0 && items.all(p, has(p.status.conditions) && p.status.conditions.exists(c, c.type == "Ready" && c.status == "True"))'
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: pilot-pod-readiness
spec:
  playbookRef:
    name: pilot-pod-readiness
  trust: Observe
EOF
kubectl --context "$FABER_CONTEXT" -n faber wait --for=condition=Ready pod/pilot-ready --timeout=90s
kubectl --context "$FABER_CONTEXT" -n faber wait --for=condition=Ready automation/pilot-pod-readiness --timeout=90s
```

## Run the check and fetch the scorecard

The check is deterministic, so you can compare your own output with the expected result before you trigger it.

Expected run status:

```json
{
  "phase": "Succeeded",
  "reason": "PreCheckHealthy",
  "action": "noop",
  "costUsd": "0.0000"
}
```

Expected scorecard on an otherwise unused install: 1 Shadow Run, `100.0% (1/1 triggers skipped at $0)`, `$0.0000` model spend, `n/a` for median time to brief and `$0.00` estimated savings. A healthy check is not an incident brief. Failed runs and skips do not contribute brief timing or estimated savings. The human acknowledgement baseline and the SaaS benchmark are comparisons, not measured savings.

### 1. Open the controller API

Keep this port-forward open in a separate terminal. Set `FABER_CONTEXT` there to the same test context if needed.

```bash
kubectl --context "$FABER_CONTEXT" -n faber port-forward svc/faber 8080:8080
```

### 2. Trigger the check and read the result

In the original terminal, trigger the Automation and inspect the resulting run.

```bash
export FABER_SERVER=http://127.0.0.1:8080
RUN=$(curl -fsS -X POST "$FABER_SERVER/api/v1/policies/pilot-pod-readiness/runs" \
  -H 'Content-Type: application/json' -d '{"namespace":"faber"}' | jq -er .name)
kubectl --context "$FABER_CONTEXT" -n faber wait --for=condition=Ready "automationrun/$RUN" --timeout=90s
kubectl --context "$FABER_CONTEXT" -n faber get "automationrun/$RUN" -o json \
  | jq '.status | {phase, reason: (.conditions[] | select(.type == "Ready") | .reason), action: .output.action, costUsd: .usage.costUsd}'
curl -fsS "$FABER_SERVER/api/v1/scorecard?days=7&format=markdown"
```

## Export the report with faberctl

Use the same port-forward as above.

```bash
faberctl --server "$FABER_SERVER" scorecard --days 7 -o markdown
```

## Optional: add a model and a signal

For a keyless synthetic incident, follow the [offline mock model and broken Pod example](../guides/five-minute-demo.md#step-3-connect-an-llm-or-run-offline-with-a-mock-llm). The mock returns a fixed brief to exercise the run pipeline. It does not diagnose your workload. For the mock in namespace `faber`, install the chart with `--set 'networkPolicy.llmNamespaces={ai,faber}'` to allow controller egress to it.

For a seven-day evaluation with real signals, configure your own model endpoint and [one trigger or alert source](../guides/triggers-and-prechecks.md). Keep the Automation at `Observe` and review output for your own workload before drawing conclusions. A hosted model can require its own credentials and incur costs. Export the same scorecard after seven days to review the resulting runs.

## Clean up

For a disposable local cluster, delete the cluster when finished. To uninstall the chart and remove the smoke test definitions and Pod, run:

```bash
kubectl --context "$FABER_CONTEXT" -n faber delete pod/pilot-ready automation/pilot-pod-readiness playbook/pilot-pod-readiness
helm uninstall faber --kube-context "$FABER_CONTEXT" --namespace faber
```

Helm uninstall does not remove CRDs installed by Helm, existing data volumes, or run records.
