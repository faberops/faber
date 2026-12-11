# Manual setup: read-only pilot

Use this route if you want to inspect or apply each resource yourself. For the shorter route, use the [Tier 0 quickstart](quickstart-tier0.md). The Pod check uses no model, Git credential, or Connector.

## Prerequisites

- A test Kubernetes cluster (1.28 or newer), such as a local `kind` cluster. Your active Kubernetes context must point to it and allow installation of cluster-scoped CRDs and RBAC.
- `kubectl`, Helm 3.12 or newer, `curl`, and `jq`.
- Access to public chart and image registries. No registry login is required for the public images.

## Install Faber

```bash
FABER_CONTEXT=$(kubectl config current-context)
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.5.0 \
  --kube-context "$FABER_CONTEXT" \
  --namespace faber --create-namespace \
  --set proba.enabled=false --wait --timeout 180s
kubectl --context "$FABER_CONTEXT" -n faber rollout status deploy/faber --timeout=90s
```

This path uses the controller API directly. To install Proba as well, omit `--set proba.enabled=false`.

## Install faberctl

Follow the [quickstart install step](quickstart-tier0.md#2-install-faberctl). You can also download the binary from [GitHub Releases](https://github.com/faberops/faber/releases/latest).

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
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    runAsGroup: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: ready
      image: busybox:1.37.0
      command: ["sleep", "3600"]
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      resources:
        requests:
          cpu: 5m
          memory: 8Mi
        limits:
          memory: 16Mi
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

## Check configured credentials

Run `faberctl doctor` to see cached Connector and Repository readiness without contacting their providers. A resource can be ready locally even if the provider would reject its credential.

Run `faberctl doctor --live` to check supported credentials against provider metadata. Enable `auth.mode=oidc` or `auth.mode=k8s` and supply a token the controller accepts. Live checks run in the controller, use no model inference, and do not send test messages. They support OpenAI-compatible and Anthropic model endpoints, Matrix, Grafana, and the supported Git forges. Doctor marks resources without a safe credential check as skipped.

The controller watches Secret changes in its release namespace using the existing namespaced Role. Connector and Repository Secret references must be in the same namespace as the resource. If a Secret is missing or outside the watch scope, the controller retries the local check with backoff. For Secrets outside the release namespace, those retries still require permission to read the referenced Secret. Reconciliation never contacts providers to check credentials.

## Clean up

For a disposable local cluster, delete the cluster when finished. To uninstall the chart and remove the smoke test definitions and Pod, run:

```bash
kubectl --context "$FABER_CONTEXT" -n faber delete pod/pilot-ready automation/pilot-pod-readiness playbook/pilot-pod-readiness
helm uninstall faber --kube-context "$FABER_CONTEXT" --namespace faber
```

Helm uninstall does not remove CRDs installed by Helm, existing data volumes, or run records.
