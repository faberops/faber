<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg" />
    <img alt="Faber" src="assets/logo-light.svg" width="240" />
  </picture>
</p>

<p align="center">
  <strong>Faber by FaberOps: Self-maintaining GitOps operator for Kubernetes and bounded Go agent SDK</strong><br />
  Bounded LLM remediation, checkpointed human-in-the-loop approvals, and zero-egress validation sandboxes.
</p>

---

Faber (`faberops.dev/v1alpha1`) is a single statically compiled Go Kubernetes operator (~64Mi memory request) and reusable Go agent SDK (`pkg/engine`). It watches Flux v2 and Argo CD GitOps clusters, investigates failures or drift with bounded LLM loops, validates proposed manifest edits offline inside zero-secret, zero-egress sandboxes, enforces hard diff policy gates and optional human approvals, and opens Pull or Merge Requests on GitHub, GitLab, Forgejo, and Gitea.

## Documentation

| Section | Guide | Topics |
| --- | --- | --- |
| **Getting Started** | [Tier 0 Quickstart](docs/getting-started/quickstart-tier0.md) | 2-minute zero-Git setup with `spec.default: true` `ModelProfile`, `cert-and-secret-watch` preset, RBAC pre-flight |
| **Getting Started** | [Tier 1 Quickstart](docs/getting-started/quickstart-tier1.md) | 1-command Tier 1 GitOps PRs with `agentSandbox.enabled=true`, universal runtime default, gVisor hardening |
| **Getting Started** | [Upgrading](docs/getting-started/upgrading.md) | Two-step zero-downtime upgrades (CRDs and chart first, pinned image digests second) |
| **Concepts** | [Architecture](docs/concepts/architecture.md) | Split control/execution planes, 7 CRDs, namespace defaults, multi-tenancy, three-layer context, `pkg/engine` |
| **Concepts** | [Threat Model](docs/concepts/threat-model.md) | Zero-egress sandbox isolation, RBAC and Secret boundaries, hard diff gates, supply-chain signing |
| **Guides** | [Git Forges](docs/guides/forges.md) | GitHub App Verified GraphQL commits, GitHub `tokenSecretRef` quickstart, GitLab REST v4, Forgejo and Gitea REST v1 |
| **Guides** | [GitOps Engines & Storm Guards](docs/guides/gitops-engines.md) | Flux v2 and Argo CD packs, 3-layer watch storm guard, validator profiles, offline evals |
| **Guides** | [HITL Approvals](docs/guides/hitl-approvals.md) | `WaitingApproval` zstd checkpoints, pre-pause sandbox teardown, GUI/API/CLI sign-off, verified `decidedBy` |
| **Guides** | [SQLite & PostgreSQL HA](docs/guides/ha-postgres.md) | SQLite WAL vs multi-replica PostgreSQL HA, advisory locks, `SKIP LOCKED`, `LISTEN`/`NOTIFY` SSE, leader election |
| **Guides** | [AuthN, RBAC & Multi-Tenancy](docs/guides/authn-rbac.md) | `--auth-mode=none|oidc|k8s`, `--watch-namespace`, `rbac.namespaced=true`, `whoami`, JSONL audit export |
| **Guides** | [Observability](docs/guides/observability.md) | Prometheus `/metrics`, `PrometheusRule` alerts, OTel tracing, bundled Grafana dashboard (sidecar and Operator) |
| **Reference** | [CRD API Reference](docs/reference/api.md) | Auto-generated OpenAPI schema, printer columns, and CEL validation reference for all 7 CRDs |
| **Reference** | [`faberctl` CLI Reference](docs/reference/cli.md) | Auto-generated command, subcommand, and flag reference for `faberctl` |
| **Reference** | [Helm Values Reference](docs/reference/helm-values.md) | Complete values reference for `oci://ghcr.io/faberops/charts/faber` |

## Onboarding Ladder: 2-Minute Tier 0 to 1-Command Tier 1

### Stage 1: 2-Minute Tier 0 Audit (Any Cluster, No Git Forge or Sandbox Required)

Run read-only cluster audits on any Kubernetes cluster with zero Git forge setup and no sandbox RuntimeClass. See the full [Tier 0 Quickstart](docs/getting-started/quickstart-tier0.md).

1. Install the Cosign-signed OCI Helm chart (single-replica SQLite mode):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.1 \
  --namespace faber \
  --create-namespace
```

2. Create an LLM API key Secret, a namespace-default `ModelProfile` (`spec.default: true`), and a built-in preset policy (`cert-and-secret-watch`):

```bash
kubectl -n faber create secret generic faber-llm --from-literal=apiKey="$OPENAI_API_KEY"
```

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
---
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: cert-and-secret-watch
  namespace: faber
spec:
  preset: cert-and-secret-watch
```

If a preset needs extra cluster read permissions (such as `external-secrets.io/externalsecrets` and `cert-manager.io/certificates`), Faber runs a live `SelfSubjectAccessReview` pre-flight check and reports `Reason: MissingRBAC` with the exact Helm `rbac.extraClusterRules` values to grant.

3. Open the embedded Web GUI (including the built-in Policy Catalog modal) locally:

```bash
kubectl -n faber port-forward svc/faber 8080:8080
# Open http://127.0.0.1:8080 (or configure httpRoute for https://faber.example.com)
```

### Stage 2: 1-Command Tier 1 Autonomous PRs (EKS, GKE, AKS, kind, or gVisor)

Upgrade to sandboxed manifest edits and Pull/Merge Requests when you are ready. See the full [Tier 1 Quickstart](docs/getting-started/quickstart-tier1.md).

1. Enable the bundled `kubernetes-sigs/agent-sandbox` subchart and Faber's `SandboxTemplate` in one Helm command (`sandbox.runtimeClassName` defaults to `""` for universal compatibility, add `--set sandbox.runtimeClassName=gvisor` in production clusters with gVisor):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.1 \
  --namespace faber \
  --set agentSandbox.enabled=true \
  --set sandbox.enabled=true
```

2. Scaffold your GitOps manifests with `faberctl init` (auto-detects Flux, Argo CD, cert-manager, ExternalSecrets, Prometheus MCP, and VictoriaLogs MCP when your kubeconfig is reachable, or pass `--offline`):

```bash
go install github.com/faberops/faber/cmd/faberctl@latest

faberctl init \
  --repo my-org/cluster-gitops \
  --forge github \
  --model-provider openai \
  --out-dir ./faber-gitops
```

3. Connect GitHub in 30 seconds using a fine-grained PAT (`spec.forge.tokenSecretRef`), or upgrade later to a dedicated GitHub App (`spec.github`) for Verified GraphQL commits. See [Git Forges](docs/guides/forges.md) for GitHub, GitLab, Forgejo, and Gitea examples.

```yaml
apiVersion: faberops.dev/v1alpha1
kind: GitOpsRepository
metadata:
  name: cluster-gitops
  namespace: faber
spec:
  defaultModelProfileRef:
    name: default-model
  forge:
    provider: github
    owner: my-org
    repo: cluster-gitops
    tokenSecretRef:
      name: faber-github-token
      key: token
  validation:
    sandboxTemplateRef:
      name: faber-validator
      namespace: faber
    validationProfiles:
      - kubeconform
```

For multi-replica PostgreSQL HA with Argo CD read-only RBAC and OIDC authentication:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 1.3.1 \
  --namespace faber \
  --set replicaCount=2 \
  --set store.driver=postgres \
  --set store.postgres.existingSecret=faber-postgres \
  --set rbac.argocdReadOnly=true \
  --set auth.mode=oidc \
  --set auth.oidc.issuerUrl=https://auth.example.com \
  --set auth.oidc.audience=faber
```

## Seven-CRD Model, Built-In Presets, and Reusable Profiles

Faber (`faberops.dev/v1alpha1`) separates reusable defaults from per-job policy declarations across 7 CRDs (see the generated [CRD API Reference](docs/reference/api.md)):

- **`ModelProfile`** (`mprofile`, `mprof`): Reusable LLM endpoint, credentials Secret reference, primary/fallback/verifier models, and default governor limits per namespace (supports `spec.default: true`).
- **`ToolProfile`** (`tprofile`, `tprof`): Reusable Streamable HTTP MCP servers and scoped read-only Kubernetes inspection rules per namespace (supports `spec.default: true`).
- **`NotificationProfile`** (`fnp`): Reusable outbound notification targets (Webhook, Matrix, Slack, Discord, Apprise) layered from namespace defaults, `GitOpsRepository.spec.defaultNotificationProfileRefs`, `PolicyTemplate`, and `MaintenancePolicy`, merged cleanly by target name.
- **`PolicyTemplate`** (`fpt`): Reusable organizational policy template that can optionally extend a compiled-in `PolicyPreset` and is referenced from `MaintenancePolicy.spec.templateRef`.
- **`GitOpsRepository`** (`gitopsrepo`, `grepo`): Target Git repository, forge provider (`github`, `gitlab`, `forgejo`, `gitea`), Layer 1 curated standards, default profiles, and repository-wide hard guardrails.
- **`MaintenancePolicy`** (`mpolicy`, `mp`): One bounded maintenance job combining triggers, budgets, tools, diff policy, routes, and optional `spec.preset` or `spec.templateRef`.
- **`RemediationRun`** (`remrun`, `rr`): Immutable audit record for one execution with off-etcd compaction keeping `status` under 64 KiB.

Faber ships 5 curated versioned presets selectable via `spec.preset` (or extended inside a `PolicyTemplate`): `cert-and-secret-watch`, `flux-failure-fixer`, `argocd-sync-fixer`, `ops-hygiene`, and `renovate-cochange-fixer`. Any field explicitly set on `MaintenancePolicy.spec` (triggers, limits, tools, diffPolicy, routes, notifications, or systemPrompt) overrides the template or preset default. When `spec.policy.dedupeKey` is omitted, Faber derives `kind/namespace/name` for Kubernetes watch events or falls back to the policy name.

Inspect and render presets locally with `faberctl pack`:

```bash
faberctl pack list
faberctl pack inspect flux-failure-fixer
faberctl pack render flux-failure-fixer --repo cluster-gitops
faberctl pack render cert-and-secret-watch --schedule "0 8 * * *" --tz Europe/Warsaw
faberctl pack render argocd-sync-fixer --repo cluster-gitops --expanded
```

Define shared LLM credentials, tools, notification sinks, and organizational policy templates once per namespace and reference them from `GitOpsRepository` or `MaintenancePolicy`. See [config/samples/default-model-profile.yaml](config/samples/default-model-profile.yaml), [config/samples/observability-tool-profile.yaml](config/samples/observability-tool-profile.yaml), [config/samples/default-notification-profile.yaml](config/samples/default-notification-profile.yaml), and [config/samples/custom-policy-template.yaml](config/samples/custom-policy-template.yaml).

## Public `pkg/engine` Go SDK

Embed Faber's bounded ReAct runtime directly in any Go service with zero Kubernetes, GitOps, UI, or store coupling:

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/faberops/faber/pkg/engine"
)

func main() {
	llmClient, err := engine.NewLLMClient(engine.LLMClientConfig{
		Protocol: engine.ProtocolOpenAI,
		BaseURL:  "https://api.openai.com/v1",
		APIKey:   "sk-example-key",
	})
	if err != nil {
		panic(err)
	}

	outSchema, err := engine.NewStrictSchema([]byte(`{
		"type": "object",
		"required": ["summary", "healthy"],
		"properties": {
			"summary": {"type": "string"},
			"healthy": {"type": "boolean"}
		}
	}`))
	if err != nil {
		panic(err)
	}

	runner, err := engine.NewRunner(engine.RunnerConfig{
		LLM: llmClient,
		EventSink: engine.EventSinkFunc(func(_ context.Context, ev engine.Event) {
			fmt.Println("event:", ev.Type)
		}),
	})
	if err != nil {
		panic(err)
	}

	res, err := runner.Run(context.Background(), engine.RunRequest{
		Model:        "gpt-5-mini",
		SystemPrompt: "Diagnose the incident and return strict JSON.",
		UserMessage:  "Check payments deployment status.",
		OutputSchema: outSchema,
		Governor: engine.NewGovernor(engine.GovernorConfig{
			MaxSteps:    6,
			MaxCostUSD:  0.10,
			WallTimeout: 2 * time.Minute,
		}),
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(string(json.RawMessage(res.Output)))
}
```

Run the offline SDK examples and boundary tests with `go test -v ./pkg/engine/...`.

## Operator CLI (`faberctl`)

`faberctl` is a static Go CLI for onboarding (`init`, `pack`), fleet inspection, live SSE streaming, diff review, synchronous invocation, `WaitingApproval` sign-off, and audit log export. See the full generated [`faberctl` CLI Reference](docs/reference/cli.md).

Install a prebuilt binary from GitHub Releases or build from source:

```bash
go install github.com/faberops/faber/cmd/faberctl@latest
```

Configure `--server` (or `FABER_SERVER`, default `https://faber.example.com`) and optional `--token` (or `FABER_TOKEN`):

```bash
faberctl init --tier0-only --out-dir ./faber-gitops
faberctl pack list
faberctl pack render cert-and-secret-watch
faberctl version
faberctl overview
faberctl runs list --phase WaitingApproval --limit 20
faberctl runs diff <run-id>
faberctl runs watch <run-id>
faberctl runs trigger ops-hygiene --dry-run --input '{"target":"silences"}'
faberctl runs trigger alert-triage --sync --input-file alert.json
faberctl runs approve <run-id> --comment "verified diff"
faberctl runs reject <run-id> --comment "scope too wide"
faberctl runs cancel <run-id>
faberctl policies list --namespace faber
faberctl repos list --namespace faber
faberctl audit export --since 24h --format jsonl
```

## Security, Verification & Contributing

- **Supply-chain & sandbox security**: Tier 1 edits validate via offline `kubeconform` schemas inside zero-secret, zero-egress sandboxes (gVisor recommended in production). Multi-arch images (`ghcr.io/faberops/faber-controller`, `ghcr.io/faberops/faber-sandbox`) and `oci://ghcr.io/faberops/charts/faber` carry SBOM/SLSA provenance and keyless Cosign signatures. See [SECURITY.md](SECURITY.md) and [Threat Model](docs/concepts/threat-model.md).
- **Offline evals**: Run `make eval` to replay Flux and Argo CD golden fixtures offline through the real engine, governors, CEL router, and diff gates.
- **Development**: See [CONTRIBUTING.md](CONTRIBUTING.md) and [examples/packs/README.md](examples/packs/README.md).

## License and Commercial Licensing

Faber is dual-licensed to balance open-source sustainability with permissive SDK adoption:

- **Operator, Controller, Web GUI, CLI, and Helm Chart** (`cmd/`, `api/`, `charts/`, `internal/gitops/`, `internal/ui/`, `internal/cli/`, `internal/eval/`, `internal/docgen/`): Dual-licensed under [GNU AGPL v3.0 or later](LICENSE) (`AGPL-3.0-or-later`) OR a [FaberOps Commercial License](COMMERCIAL-LICENSE.md).
- **Public Go SDK** (`pkg/engine` and its transitive internal packages `internal/engine`, `internal/observability`, `internal/store`): Licensed under the [Apache License 2.0](pkg/engine/LICENSE) (`Apache-2.0`), enforced mechanically by `TestApacheSDKLicenseBoundary`.

For enterprise licensing (AGPL-3.0 exemption, white-label and attribution-off defaults, and support SLAs), see [COMMERCIAL-LICENSE.md](COMMERCIAL-LICENSE.md) or email [sales@faberops.dev](mailto:sales@faberops.dev).
