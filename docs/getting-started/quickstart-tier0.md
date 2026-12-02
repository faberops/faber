# Tier 0 Quickstart (2 Minutes, Zero Git)

Deploy Faber in read-only Tier 0 mode in under two minutes with zero Git forge credentials and zero sandboxes. Tier 0 runs bounded investigation and triage against your cluster using `faberops.dev/v1beta1` resources: a namespace-default LLM `Connector`, a `Playbook` plus `Automation` bound in `Observe` trust, and an optional `TrustPolicy` ceiling.

Tier 0 never writes to Kubernetes workloads or Git repositories. It produces structured briefs, evidence, and Shadow Scorecard metrics without sandbox patch generation.

## Prerequisites

- A Kubernetes cluster (`>= 1.28`) with `kubectl` and `helm` (`>= 3.12`)
- An OpenAI-compatible or Anthropic-compatible LLM API key (or an in-cluster LiteLLM proxy)
- `faberctl` installed locally (`go install github.com/faberops/faber/cmd/faberctl@latest`)

## 1. Install Faber with Helm

Install the Cosign-signed OCI Helm chart into namespace `faber`. Optionally enable the standalone Proba web console (`proba.enabled=true`):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.0.2 \
  --namespace faber \
  --create-namespace \
  --set proba.enabled=true
```

Verify the controller is ready:

```bash
kubectl -n faber rollout status deploy/faber
```

## 2. Scaffold Tier 0 Manifests with `faberctl init --tier0-only`

Generate a clean `faberops.dev/v1beta1` Tier 0 bundle with zero Git forge or sandbox manifests. Pass `--offline` if you want to skip live cluster discovery:

```bash
faberctl init \
  --tier0-only \
  --namespace faber \
  --model-provider openai \
  --out-dir ./faber-tier0
```

`faberctl init --tier0-only` writes three files into `./faber-tier0`:

- `connector-llm.yaml`: a namespace-default `Connector` (`spec.type: llm`, `spec.default: true`) referencing the `faber-llm` Secret
- `cert-and-secret-watch.yaml`: the read-only `Playbook` and `Automation` (`spec.trust: Observe`) that audits `cert-manager` Certificates and ExternalSecrets without reading Kubernetes `Secret` payloads
- `kustomization.yaml`: a Kustomize entrypoint listing both manifests

Create your LLM API key Secret in namespace `faber`:

```bash
kubectl -n faber create secret generic faber-llm \
  --from-literal=apiKey="$OPENAI_API_KEY"
```

Review the generated `Connector`, `Playbook`, and `Automation` manifests:

```yaml
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: faber
spec:
  type: llm
  url: https://api.openai.com/v1
  default: true
  capabilities:
    - read
  secretRef:
    name: faber-llm
    key: apiKey
  config:
    protocol: openai
    defaultModel: gpt-5-mini
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: cert-and-secret-watch
  namespace: faber
spec:
  playbookRef:
    name: cert-and-secret-watch
  trust: Observe
  overrides:
    modelConnectorRef:
      name: default-llm
```

Apply the generated bundle:

```bash
kubectl apply -k ./faber-tier0
```

## 3. Optional: Pin a Namespace `TrustPolicy` Ceiling

When no `TrustPolicy` exists, Faber defaults to a `HITL` ceiling and respects each `Automation`'s `spec.trust: Observe`. During a read-only pilot, you can also apply a namespace-wide `TrustPolicy` with `defaultCeiling: Observe` so no `Automation` in `faber` can escalate past observation:

```yaml
apiVersion: faberops.dev/v1beta1
kind: TrustPolicy
metadata:
  name: pilot-observe-only
  namespace: faber
spec:
  defaultCeiling: Observe
```

Apply the policy:

```bash
kubectl apply -f trustpolicy-pilot.yaml
```

## 4. Grant Read-Only RBAC for `cert-and-secret-watch`

On reconciliation, Faber runs Kubernetes `SelfSubjectAccessReview` checks for every read scope required by the `Playbook`. If your cluster has not yet granted read-only access to `cert-manager` or `external-secrets.io` resources, `faberctl doctor` and the `Automation` status report `MissingRBAC`. Grant those read-only scopes in `values-rbac.yaml`:

```yaml
rbac:
  extraClusterRules:
    - apiGroups: ["external-secrets.io"]
      resources: ["externalsecrets", "clustersecretstores"]
      verbs: ["get", "list"]
    - apiGroups: ["cert-manager.io"]
      resources: ["certificates", "certificaterequests", "clusterissuers"]
      verbs: ["get", "list"]
    - apiGroups: [""]
      resources: ["events"]
      verbs: ["get", "list"]
```

Apply those values with `helm upgrade`:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.0.2 \
  --namespace faber \
  --set proba.enabled=true \
  -f values-rbac.yaml
```

You can also inspect required RBAC locally at any time with `faberctl pack inspect cert-and-secret-watch`.

## 5. Run Pre-Flight Checks, Stream Events, and Review the Scorecard

`faberctl` talks to the controller HTTP API using `--server` or `FABER_SERVER` (plus `FABER_TOKEN` if authentication is enabled). Port-forward the controller API in one terminal:

```bash
kubectl -n faber port-forward svc/faber 8080:8080
```

In another terminal, point `faberctl` at the local API and run `doctor`, `observe`, and `scorecard`:

```bash
export FABER_SERVER=http://127.0.0.1:8080

# Verify API reachability, CRD health, and controller RBAC
faberctl doctor --namespace faber

# Stream live AutomationRun events (observe streams events and does not change trust mode)
faberctl observe --namespace faber

# Inspect the 7-day Shadow Scorecard
faberctl scorecard --days 7 --namespace faber
```

To trigger a dry run on demand or open the Proba web console:

```bash
faberctl runs trigger cert-and-secret-watch --dry-run
faberctl proba --namespace faber
```

## Next Steps

- Understand the single trust formula, `TrustPolicy` ceilings, and Shadow Scorecard v2 in [Actions, Trust Gradient, and Safety Controls](../guides/actions-and-trust.md).
- Inspect runs, evidence digests, and scorecards in the browser with the [Proba Web Console](../guides/proba.md).
- Graduate to automated, sandbox-validated GitOps Pull Requests in [Tier 1 Quickstart](quickstart-tier1.md).
- Explore all built-in playbooks and CLI flags in the [CLI Reference](../reference/cli.md) and [CRD API Reference](../reference/api.md).
