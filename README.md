# faber

Specialized self-maintaining GitOps operator for Kubernetes (`faber.home-operations.com/v1alpha1`).

## Architecture

`faber` separates the trusted control plane from untrusted command execution:

- **Trusted Go controller (`faber-controller`)**: single static binary (~64Mi request) owning `GitOpsRepository`, `MaintenancePolicy` and `RemediationRun` CRDs, Cron and Webhook/CloudEvents triggers with CEL filtering, OpenAI-compatible and Anthropic-compatible LLM loops with prefix caching and external budget governors, strict OpenAPI v3 JSON Schema enforcement, Streamable HTTP MCP and scoped read-only Kubernetes tools (unconditionally blocking Secrets), hard operator-side diff policy gates, GitHub App GraphQL `createCommitOnBranch` signed PR creation, SQLite WAL persistence, Prometheus `/metrics`, OpenTelemetry tracing and an embedded Web GUI.
- **Untrusted execution plane (`kubernetes-sigs/agent-sandbox` `v1beta1`)**: optional ephemeral `gvisor` sandboxes with zero secrets, zero Kubernetes ServiceAccount tokens and zero network egress (`egress: []`), reached directly over `sandboxd` (`:8080` REST + `:9090` gRPC) with `WarmPool` at 0 replicas.

## Development

```bash
# Build embedded Web GUI
make ui-build

# Build static binary
CGO_ENABLED=0 go build ./...

# Run race tests
go test -race ./...

# Regenerate deepcopy and CRD manifests
make generate manifests
```

## Container Images

- `ghcr.io/janpuc/faber-controller`: multi-arch controller + embedded Web GUI (`Dockerfile`)
- `ghcr.io/janpuc/faber-sandbox`: multi-arch offline validator sandbox bundling `sandboxd`, `git`, `flate`, `helm`, `kustomize`, `kubeconform` and `yq` (`sandbox-image/Dockerfile`)
