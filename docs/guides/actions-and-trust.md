# Actions, Trust Gradient, and Safety Controls

Faber is designed so you never have to hand autonomous write access to an AI operator on day one. You can start in Shadow Mode, review proposed actions over a week, require human sign-off on every change, and later move low-risk policies to verifier-gated execution while keeping change freezes, post-action rollback, and an instant global kill switch in place.

## `ActionProfile` (`fap`, `aprof`)

`ActionProfile` is a namespaced CRD that defines where actions go, what trust level applies, when change freezes take effect, and how Faber verifies recovery afterward.

A single `ActionProfile` can configure any combination of output actions:

- **Pull Requests (`spec.openPR`)**: Open draft or ready PRs, post diagnostic comments on existing PRs (`commentOnPR`), push validated fixes onto existing PR branches (`pushToPR` with an explicit fail-closed `allowedAuthors` list such as `renovate[bot]`), or enable forge auto-merge (`autoMerge`) once CI and trust gates pass.
- **Issues (`spec.createIssue`)**: Open triage issues with optional labels, assignees, and title deduplication (`dedupeByTitle`).
- **Signed Webhooks (`spec.webhook`)**: Dispatch SSRF-guarded HTTP webhooks or CloudEvents signed with HMAC-SHA256 (`X-Faber-Signature-256`).
- **Scoped Kubernetes Actions (`spec.k8sAction`)**: Opt-in read-write Kubernetes actions such as `rollout-restart` or `scale`, gated by strict RBAC and blast-radius limits.

Set `spec.default: true` on at most one `ActionProfile` per namespace to supply defaults automatically, or reference specific profiles via `MaintenancePolicy.spec.actionProfileRefs` and `spec.routes[].actionProfileRef`. See [`config/samples/default-action-profile.yaml`](../../config/samples/default-action-profile.yaml) for a full example and the [CRD API Reference](../reference/api.md#actionprofile) for every field.

## The Trust Gradient

Every action runs under one of four progressive trust modes:

| Mode | What Faber Does | Best Used For |
| --- | --- | --- |
| `Observe` | Runs full diagnosis and records what it *would* do in `status.shadowPlan`, with zero mutations | Onboarding new policies, evaluating prompt quality and cost safely |
| `HITL` (default) | Pauses in `WaitingApproval` until a human approves or rejects via Web UI, API, or `faberctl` | Day-1 PRs, production changes, and any new `K8sAction` policy |
| `AITL` | Executes after deterministic blast-radius checks and an independent second-model verifier both approve | Proven low-risk fixes with a clean approval streak |
| `Auto` | Executes after deterministic blast-radius checks pass without waiting on a human or verifier | Strictly bounded, reversible, non-destructive maintenance |

Effective trust mode precedence is deterministic:

1. `MaintenancePolicy.spec.shadowMode: true` always forces `Observe`.
2. Route-level `spec.routes[].trustMode`.
3. Policy-level `spec.trustMode`.
4. Profile-level `ActionProfile.spec.trustMode`.
5. Unspecified defaults to `HITL` (including all read-write `K8sAction` policies).

Faber tracks `status.trustStreak` on `ActionProfile` as consecutive approved, regression-free runs succeed (recommending graduation from `HITL` to `AITL` after 5 clean runs by default).

For full approval checkpoint details, see [Human-in-the-Loop Approvals](hitl-approvals.md).

## Shadow Mode and the 7-Day Scorecard

Enable Shadow Mode on a policy (`spec.shadowMode: true`) or set `trustMode: Observe` on its `ActionProfile` to run real triggers and diagnostics without touching Git or cluster workloads. Each run records its proposed action plan under `RemediationRun.status.shadowPlan`.

Inspect the rolling 7-day summary of observed runs, proposed actions, and total LLM cost before turning on mutations:

```bash
faberctl scorecard --days 7
faberctl scorecard --days 14 --namespace apps
```

The same aggregation is exposed at `GET /api/v1/scorecard?days=7` and in the embedded Web UI.

## Change Freezes

Declare recurring freeze windows on `ActionProfile.spec.changeFreeze.windows` to downgrade or block autonomous actions during weekends, deploys, or overnight off-hours:

```yaml
spec:
  trustMode: AITL
  changeFreeze:
    windows:
      - name: weekend-freeze
        daysOfWeek: [Sat, Sun]
        startHour: 0
        endHour: 23
        timezone: Europe/Warsaw
        mode: downgrade_to_hitl
      - name: overnight-quiet-hours
        daysOfWeek: [Mon, Tue, Wed, Thu, Fri]
        startHour: 22
        endHour: 6
        timezone: Europe/Warsaw
        mode: observe_only
```

Overnight windows (where `startHour > endHour`) automatically evaluate against the previous weekday after midnight. Supported `mode` values are:

- `downgrade_to_hitl` (default): downgrades `AITL` and `Auto` runs to `HITL` approval.
- `observe_only`: forces non-mutating `Observe` mode and captures `status.shadowPlan`.
- `block`: denies action execution during the window.

## Opt-In Read-Write `K8sAction`

Default Faber workload RBAC is strictly read-only. You never need cluster write permissions for Tier 0 triage or Tier 1 GitOps PR remediation.

If you explicitly want a policy to perform bounded live cluster actions (`rollout-restart`, `scale`, `delete-pod`, `cordon`, or `annotate`), you must opt in at two layers:

1. **Helm RBAC (`rbac.writeRules`)**: Grant only the narrow verbs and resources required (or use `rbac.extraNamespaceRules` for single-namespace writes in cluster mode). Before every mutation, Faber runs a `SelfSubjectAccessReview` pre-flight check.
2. **`ActionProfile.spec.k8sAction`**: Explicitly allowlist `allowedOperations`, `allowedNamespaces`, `allowedKinds`, `maxTargets` (default `1`, hard cap `10`), `cooldown`, and `minReplicas`/`maxReplicas`.

Hard guardrails enforced in both CRD CEL validation and runtime code:

- **Forbidden sensitive kinds**: `Secret`, `Role`, `ClusterRole`, `CustomResourceDefinition`, and `PersistentVolumeClaim` are unconditionally rejected.
- **No `Auto` for destructive operations**: CRD validation rejects `trustMode: Auto` whenever `delete-pod` or `cordon` is enabled in `allowedOperations`. Use `Observe`, `HITL`, or `AITL` instead.
- **Pre-mutation snapshot**: Before mutating any workload, Faber captures a `RollbackSnapshot` (previous replica count, annotations, or node schedulable state) so failed post-checks can revert automatically.

Example Helm values snippet granting narrow write permissions only for `Deployment` scale and restart:

```yaml
rbac:
  writeRules:
    - apiGroups: ["apps"]
      resources: ["deployments", "deployments/scale"]
      verbs: ["patch", "update"]
```

## Post-Action Verification (`postCheck`), Rollback, and Demotion

Attach `ActionProfile.spec.postCheck` to verify recovery after a write action finishes. Faber waits `delay`, then polls `kubernetes`, `http`, or `prometheus` recovery predicates (`passWhen` CEL expressions) until they pass or `timeout` (default `3m`) expires.

```yaml
spec:
  trustMode: AITL
  postCheck:
    enabled: true
    delay: 1m
    timeout: 3m
    onFailure: rollback_and_demote
    kubernetes:
      apiVersion: apps/v1
      kind: Deployment
      namespace: apps
      labelSelector:
        matchLabels:
          app: checkout
      passWhen: 'items.all(d, d.status.availableReplicas == d.spec.replicas)'
```

When verification fails or times out, `onFailure` controls the response:

- `rollback_and_demote` (default): Executes automatic rollback (restoring the captured `RollbackSnapshot` for reversible `K8sAction` changes) and automatically demotes an `AITL` `ActionProfile` back to `HITL`, recording `status.demotedAt` so a human reviews subsequent runs.
- `rollback`: Executes automatic rollback without changing the profile's trust mode.
- `alert`: Leaves the change intact and records the failed post-check for alerting.

## Global Kill Switch

To halt all remediation activity across every policy and namespace immediately, activate the persisted global kill switch:

```bash
faberctl pause --all --reason "incident bridge active"
```

When maintenance or triage finishes, resume operations:

```bash
faberctl resume --all --reason "cluster healthy"
```

The kill switch persists in Faber's backing store (SQLite or PostgreSQL) across restarts, is also exposed at `GET` and `POST /api/v1/system/pause`, and records `system.paused` and `system.resumed` entries in the audit log with the verified actor and origin.

## Dedicated Webhook Listener and Read-Only UI

Faber lets you shrink and split its HTTP attack surface with two independent controls:

### Dedicated Ingest-Only Webhook Listener

By default, `/webhooks/*` is served on the main HTTP port (`8080`). To expose webhook ingestion to external alert routers or CI runners without exposing the Web UI or `/api/v1/*` management API, enable a separate ingest-only listener:

- **Controller flag**: `--webhook-bind-address=:8082` (or env `FABER_WEBHOOK_BIND_ADDRESS`). Serves only `POST /webhooks/*` and `GET /healthz`.
- **Helm values**:

```yaml
webhook:
  separatePort: true
  port: 8082
  ingressFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: monitoring
  httpRoute:
    enabled: true
    hostnames:
      - hooks.faber.example.com
```

Enabling `webhook.separatePort=true` renders a dedicated `<fullname>-webhooks` `Service`, an optional Gateway API `HTTPRoute` matching `/webhooks`, and a scoped `NetworkPolicy` ingress rule on `webhook.port`.

### Hubble-Style Read-Only or Headless Web UI

Faber's embedded Web UI is built for observability first. You can lock it down or disable it completely without affecting CRDs, `faberctl`, or automation APIs:

- **Read-only Web UI** (`--ui-read-only=true`, env `FABER_UI_READ_ONLY`, Helm `ui.readOnly=true`): Keeps live run traces, diffs, scorecards, and metrics visible in the browser while hiding mutating UI controls and rejecting any browser-originated mutating request (`X-Faber-Origin: ui`) with HTTP `403`. `faberctl` and direct API callers remain authorized per `--auth-mode`.
- **Headless mode** (`--ui-enabled=false`, env `FABER_UI_ENABLED`, Helm `ui.enabled=false`): Stops serving the embedded SPA completely (returning HTTP `404` on `/`) while keeping `/api/v1/*`, `/v1/invoke/*`, `/mcp`, `/webhooks/*`, and `/metrics` active.

See the [Helm Values Reference](../reference/helm-values.md) for all `ui.*`, `webhook.*`, and `rbac.*` keys.
