# Operational Memory

Faber includes slim, built-in operational memory designed to help investigations remember recurring cluster quirks, past verified fixes, and operator instructions without deploying a vector database or extra sidecar pods.

## Zero Extra Pods (SQLite FTS5 and PostgreSQL `tsvector`)

Operational memory lives directly inside Faber's existing backing store (`internal/store`):

- **SQLite**: Uses built-in `FTS5` virtual tables (`memory_entries_fts`, migration `0006_v200_memory.sql`) inside the single controller pod.
- **PostgreSQL HA**: Uses native `tsvector` full-text search indexes (`0005_v200_memory.sql`) shared across controller replicas.
- **Tenant Partitioning**: Every memory entry is scoped to its owning `Automation` `tenant_namespace`. Searches and recalls never cross namespace boundaries.
- **No Embeddings Required**: v2.0.0 uses deterministic full-text matching and explicit reinforcement counts instead of vector embeddings, keeping memory predictable, fast, and inspectable.

## Enabling Operational Memory

Operational memory is off by default (`memory.enabled=false`). Enable it in Helm values with one flag:

```yaml
memory:
  enabled: true
```

Or on the command line:

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.5.0 \
  --namespace faber \
  --set memory.enabled=true
```

## Gold, Silver, and Bronze Quarantine

Untrusted model notes must never poison future runs unchecked. Every memory entry carries a trust tier:

| Tier | Source | Turn-1 Recall Eligibility |
| --- | --- | --- |
| **Gold** | Human operator via `@faberops-bot remember` PR comment or `POST /api/v1/memory/{id}/promote` | Included in turn-1 `RecallBrief` immediately |
| **Silver** | Derived from a verified run outcome (`status.verification.state == "Verified"`) | Included in turn-1 `RecallBrief` |
| **Bronze** | Unverified run observation or single-run lesson | Quarantined until reinforced by a second distinct run (`memory_reinforcements`) |

Key safeguards:

- **Idempotent reinforcement**: The `memory_reinforcements(memory_id, run_id)` table ensures one run cannot reinforce its own Bronze entry twice.
- **Bounded prompt injection**: Turn-1 `RecallBrief` is fenced, capped at `3072` bytes and `8` entries, and injected only into dynamic user turns so the static system and tool prompt prefix stays cache-hot.
- **On-demand lookup**: During multi-step runs, the agent can query older entries explicitly through the read-only `memory_search` engine tool.

## Pre-Persistence PII and Secret Redaction

Before any memory entry reaches SQLite or PostgreSQL, `internal/operator/memory` runs deterministic redaction stripping bearer tokens, API keys (`sk-`, `ghp_`, `glpat-`, `xox`), AWS access keys, PEM private keys, inline URL credentials, and common PII patterns.

## Strict Isolation from Trust Promotion

Operational memory is strictly advisory context for investigations. It can **never** influence autonomy decisions or trust promotion:

- `internal/operator/trust` evaluates promotion exclusively from `AutomationRun.status.verification` outcomes.
- An AST boundary test (`internal/operator/memory/boundary_test.go`) fails CI if `internal/operator/trust` ever imports `internal/operator/memory` or `internal/store`.

## Capturing and Managing Memory

### PR Review Capture (`@faberops-bot remember`)

Comment on any Faber pull request with `@faberops-bot remember:` followed by a durable rule or operational fact. The PR feedback syncer captures it as a **Gold** memory entry and also feeds active learning for `.faber/rules.md` (the legacy `/faber remember:` form is also accepted):

```text
@faberops-bot remember: Always keep payments-api replicas at 3 or higher during business hours.
```

### CLI Commands (`faberctl memory`)

Inspect, search, and delete memory entries from the command line:

```bash
# List memory entries (optionally filter by namespace or tier)
faberctl memory list --namespace faber
faberctl memory list --tier gold

# Full-text search across operational memory
faberctl memory search "oomkill checkout" --namespace faber

# Delete an entry and any derived descendants cleanly
faberctl memory forget <memory-id>
```

### REST API Endpoints

- `GET /api/v1/memory`: List or search memory entries (`?namespace=`, `?tier=`, `?q=`, `?limit=`).
- `POST /api/v1/memory/{id}/promote`: Promote a Bronze or Silver entry to Gold (requires operator write permission).
- `DELETE /api/v1/memory/{id}`: Delete an entry and cascade through derived descendants using a recursive CTE.
