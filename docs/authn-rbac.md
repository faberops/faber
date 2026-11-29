# Authentication, RBAC, and Immutable Audit Export

`faber` ships optional native authentication and authorization middleware (`internal/ui/auth.go`) alongside an immutable structured JSONL audit log (`internal/observability/audit.go`).

## Authentication Modes (`--auth-mode`)

Select the HTTP API authentication mode with `--auth-mode` (or `FABER_AUTH_MODE`, or Helm `auth.mode`):

| Mode | Behavior | Recommended Use |
| --- | --- | --- |
| `none` (default) | Built-in auth middleware disabled. | Clusters behind trusted upstream proxy authentication (such as Pomerium, Authelia, or Tailscale). |
| `oidc` | Validates `Authorization: Bearer <jwt>` (`RS256` and `ES256`) against OIDC Discovery / cached JWKS, verifying `iss`, `aud`, `exp`, and `nbf`. | Multi-user clusters using Dex, Keycloak, Authentik, Okta, or cloud OIDC providers. |
| `k8s` | Validates `Authorization: Bearer <token>` via Kubernetes `authentication.k8s.io/v1` `TokenReview` and authorizes mutations via `authorization.k8s.io/v1` `SubjectAccessReview`. | Clusters authenticating operators and automation directly with Kubernetes ServiceAccount or OIDC cluster tokens. |

### Unauthenticated Paths

When `--auth-mode` is `oidc` or `k8s`:
- Health probes (`/healthz`, `/readyz`, `/api/v1/health`), Prometheus `/metrics`, and the static SPA shell assets (`/`, `/index.html`, `/favicon.svg`, `/theme.js`, `/assets/*`) remain accessible so browsers and kubelet probes work cleanly.
- `/webhooks/*` remains governed by per-policy webhook HMAC or Bearer secrets.
- All `/api/*` (except `/api/v1/health`), `/v1/*`, `/mcp`, and `/openapi.json` routes require a valid `Authorization: Bearer` token and respond with HTTP `401` and `WWW-Authenticate: Bearer realm="faber"` on failure.

## OIDC Mode (`--auth-mode=oidc`)

Required flags (or environment variables):
- `--oidc-issuer-url` (`FABER_OIDC_ISSUER_URL`): Exact `iss` claim and discovery base URL (`/.well-known/openid-configuration`).
- `--oidc-audience` (`FABER_OIDC_AUDIENCE`): Required `aud` claim value.
- `--oidc-jwks-url` (`FABER_OIDC_JWKS_URL`, optional): Explicit JWKS endpoint overriding discovery.
- `--oidc-username-claim` (`FABER_OIDC_USERNAME_CLAIM`, default `email`): Claim used for the verified principal subject (falls back to `sub`).

JWKS keys are cached in memory for 15 minutes and refreshed automatically (rate-limited to prevent JWKS storms) on unknown `kid` rotation.

## Kubernetes Mode (`--auth-mode=k8s`)

1. **Authentication**: Every bearer token is verified through Kubernetes `TokenReview` (`authentication.k8s.io/v1`).
2. **Mutation Authorization**: Mutating endpoints (`trigger`, `cancel`, `approve`, `reject`, `/v1/invoke/{policy}`, and `/mcp`) perform a namespace-scoped Kubernetes `SubjectAccessReview` (`authorization.k8s.io/v1`) checking whether the authenticated user and groups hold the required verb on `faber.janpuc.com/v1alpha1` `remediationruns` in the target policy or run namespace. Unauthorized callers receive HTTP `403`.
3. **RBAC Prerequisite**: Ensure the `faber-controller` ClusterRole includes `create` on `authentication.k8s.io` `tokenreviews` and `authorization.k8s.io` `subjectaccessreviews` (configured automatically by the Helm chart when `auth.mode=k8s`).

## Caller Identity (`GET /api/v1/whoami`) and Verified Approvals

`GET /api/v1/whoami` returns the active auth mode and verified principal:

```json
{
  "authMode": "oidc",
  "authenticated": true,
  "subject": "jan@janpuc.com",
  "groups": ["platform-admins"]
}
```

- When `authenticated` is `true`, the embedded Web GUI quietly displays the authenticated subject badge in the top bar. When `authMode` is `none`, the top bar stays unchanged.
- On `POST /api/v1/runs/{id}/approve` and `/reject`, the server records the verified principal subject as `decidedBy`, ignoring any self-reported `actor` field in the request body.

## Multi-Tenant Isolation and Per-Namespace Quotas

- **Same-Namespace Isolation**: `repositoryRef`, `secretRef`, and `sandbox.templateRef` cannot cross namespaces by default. Set `--allow-cross-namespace-refs=true` only if you explicitly share a central `SandboxTemplate` across namespaces.
- **Per-Namespace Cost Quota**: Set `--namespace-max-cost-usd-24h` alongside `--global-max-cost-usd-24h` to bound rolling 24-hour LLM spend per tenant namespace.
- **Zero-Cert CRD CEL Validation**: `GitOpsRepository` and `MaintenancePolicy` ship `x-kubernetes-validations` rules enforced directly by `kube-apiserver` without admission webhook certificates:
  - `GitOpsRepository` requires `spec.github` or `spec.forge`.
  - `MaintenancePolicy` rejects any Kubernetes trigger watching core `v1` `Secret` resources.
  - `MaintenancePolicy` bounds `diffPolicy.maxChangedFiles <= 1000` and `diffPolicy.maxChangedLines <= 50000`.

## Immutable JSONL Audit Log and Export

Configure `--audit-log-path` (`FABER_AUDIT_LOG_PATH` or Helm `controller.auditLogPath`):
- `""` (default): in-memory ring buffer (4096 events) queryable over the API.
- `stdout`: writes JSONL audit lines to stdout plus the in-memory ring buffer.
- `/data/audit.jsonl`: appends to a `0600` append-only JSONL file (read back directly on query).

Recorded event types: `trigger.accepted`, `trigger.dropped`, `diff_gate.evaluated`, `verifier.completed`, `approval.requested`, `approval.decided`, `circuit_breaker.tripped`, `pr.synced`, and `pr.closed`.

Query or export audit events via HTTP or `faberctl`:

```bash
# HTTP JSONL stream (or pass Accept: application/x-ndjson)
curl -H "Authorization: Bearer $FABER_TOKEN" \
  "https://faber.janpuc.com/api/v1/audit?namespace=faber&since=24h&format=jsonl"

# Operator CLI export (table, jsonl, or --json)
faberctl audit export --since 24h --format jsonl > faber-audit.jsonl
faberctl audit export --policy flux-failure-fixer --type approval.decided --limit 50
```
