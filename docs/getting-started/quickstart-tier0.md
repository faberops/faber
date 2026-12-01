# Tier 0 Quickstart (2 Minutes, Zero Git)

Deploy Faber in read-only Tier 0 mode in under two minutes with zero Git forge credentials and zero sandboxes. Tier 0 runs bounded investigation and triage against your cluster using a namespace-default `ModelProfile` and a built-in policy preset.

## Prerequisites

- A Kubernetes cluster (`>= 1.28`) with `kubectl` and `helm` (`>= 3.12`)
- An OpenAI-compatible or Anthropic-compatible LLM API key (or an in-cluster LiteLLM proxy)

## 1. Install Faber with Helm

Install the Cosign-signed OCI Helm chart into namespace `faber`. Pass optional read-only RBAC rules if you want `cert-and-secret-watch` to inspect `cert-manager` Certificates and ExternalSecrets:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.0.1 \
  --namespace faber \
  --create-namespace
```

Verify the controller is ready:

```bash
kubectl -n faber rollout status deploy/faber
```

## 2. Create Your LLM Secret and Default `ModelProfile`

Store your API key in a Kubernetes Secret in the `faber` namespace:

```bash
kubectl -n faber create secret generic faber-llm \
  --from-literal=apiKey="$OPENAI_API_KEY"
```

Create a `ModelProfile` with `spec.default: true`. At most one `ModelProfile` per namespace may set `spec.default: true`, and every `MaintenancePolicy` in that namespace automatically inherits it without repeating `spec.model.profileRef`:

```yaml
apiVersion: faberops.dev/v1alpha1
kind: ModelProfile
metadata:
  name: default-model
  namespace: faber
spec:
  default: true
  endpoint:
    baseUrl: https://api.openai.com/v1
    protocol: openai
    apiKeySecretRef:
      name: faber-llm
      key: apiKey
  primary: gpt-5-mini
  defaultLimits:
    maxSteps: 15
    maxCostUsd: "0.10"
    timeout: 3m
```

Apply the profile:

```bash
kubectl apply -f model-profile.yaml
```

## 3. Apply the Built-In `cert-and-secret-watch` Preset

Create a minimal `MaintenancePolicy` selecting the compiled-in `cert-and-secret-watch` Tier 0 preset. Because `default-model` has `spec.default: true`, you do not need `spec.model` or `spec.repositoryRef`:

```yaml
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: cert-and-secret-watch
  namespace: faber
spec:
  preset: cert-and-secret-watch
```

Apply the policy:

```bash
kubectl apply -f cert-and-secret-watch.yaml
```

Faber never reads Kubernetes `Secret` values. The preset inspects only `cert-manager.io` `Certificate` and `external-secrets.io` `ExternalSecret` status metadata.

## 4. Check `SelfSubjectAccessReview` RBAC Pre-Flight

On reconciliation, Faber automatically runs Kubernetes `SelfSubjectAccessReview` checks for every Kubernetes watch trigger and read-only tool scope required by the policy.

Check the policy status:

```bash
kubectl -n faber get maintenancepolicy cert-and-secret-watch -o yaml
```

If your cluster does not yet grant read-only access to `certificates` or `externalsecrets`, Faber sets the `Ready=False` status condition with `reason: MissingRBAC` and prints the exact Helm values snippet needed:

```yaml
rbac:
  extraClusterRules:
    - apiGroups:
        - external-secrets.io
      resources:
        - externalsecrets
      verbs:
        - get
        - list
    - apiGroups:
        - cert-manager.io
      resources:
        - certificates
      verbs:
        - get
        - list
```

Apply those values with `helm upgrade` and Faber automatically clears `MissingRBAC` and marks the policy `Ready=True`:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.0.1 \
  --namespace faber \
  -f rbac-values.yaml
```

You can also inspect required RBAC locally at any time with `faberctl pack inspect cert-and-secret-watch`.

## 5. Trigger a Dry Run and Open the Embedded Web GUI

Port-forward the embedded Web GUI and HTTP API (single binary, zero extra pods):

```bash
kubectl -n faber port-forward svc/faber 8080:8080
```

Open `http://127.0.0.1:8080` in your browser, or trigger a run from `faberctl`:

```bash
faberctl --server http://127.0.0.1:8080 runs trigger cert-and-secret-watch --dry-run
faberctl --server http://127.0.0.1:8080 runs list --limit 10
```

## Next Steps

- Graduate to automated, sandbox-validated GitOps Pull Requests in [Tier 1 Quickstart](quickstart-tier1.md).
- Explore all 5 built-in presets with `faberctl pack list` or the [CLI Reference](../reference/cli.md).
- Configure Prometheus metrics, alerts, and the bundled Grafana dashboard in [Observability](../guides/observability.md).
