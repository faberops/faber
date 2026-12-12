# Actions, Trust Gradient, and Safety Controls

Faber is built so platform and security teams never have to grant autonomous write access on day one. Every action is governed by one deterministic trust formula, a cryptographic evidence verdict gate, post-merge verification, Shadow Scorecard, change freezes, and an instant global kill switch.

## Single Trust Formula and `TrustPolicy` (`ftp`)

In `faberops.dev/v1beta1`, security teams own **`TrustPolicy`** (`ftp`) while playbook authors declare action ceilings on **`Playbook`** (`fpb`) and app teams request autonomy on **`Automation`** (`fauto`).

Effective trust for every action is computed by one formula:

```text
effectiveTrust = min(requested, playbookCeiling, trustPolicyCeiling, earnedLevel)
```

Key invariants:

- **Safe default**: When no `TrustPolicy` exists or trust is unspecified, the default ceiling is **`HITL`**.
- **Protected workloads and refusal list**: `TrustPolicy` can cap protected namespaces or workloads to `Observe` or `HITL` and unconditionally refuse forbidden kinds (`Secret`, `Role`, `ClusterRole`, `CustomResourceDefinition`, `PersistentVolumeClaim`).
- **Hard overrides**: An active change freeze, global kill switch (`faberctl pause --all`), or exhausted budget forces `Observe` (or blocks execution) regardless of requested or earned trust.

| Mode | What Faber Does | Best Used For |
| --- | --- | --- |
| `Observe` | Runs full investigation and records proposed actions in `status.shadowPlan` with zero writes | Shadow Mode onboarding and 7-day scorecard evaluation |
| `HITL` (default) | Pauses in `WaitingApproval` until approved via Slack interactive quorum, Proba, API, or `faberctl` | Day-1 PRs, production changes, and read-write `k8s_action` playbooks |
| `AITL` | Executes after blast-radius checks, evidence verdict gate, and second-model verifier pass | Proven low-risk fixes with verified post-merge history |
| `Auto` | Executes after blast-radius checks and evidence verdict gate pass | Strictly bounded, reversible, non-destructive maintenance |

See [`config/samples/trustpolicy-default.yaml`](../../config/samples/trustpolicy-default.yaml) and the [CRD API Reference](../reference/api.md#trustpolicy).

## Evidence Verdict Digest Gate and Server-Side Dry-Run

Before Faber executes any mutating action (`open_pr`, `push_to_pr`, or `k8s_action`), it seals `AutomationRun.status.evidence` with a SHA-256 `verdictDigest` covering:

- Input digest, model identifier, and repository bundle digest
- Ephemeral `sandboxClaimName`, runtime class, and observed egress hosts (empty for zero-egress sandboxes)
- Validator command and exit code
- Server-side `dryRun=All` pass status for Kubernetes mutations
- Diff file/line counts and secret-scan pass status

`ValidateEvidenceForMutation` fails closed: any missing or mismatched `verdictDigest` blocks the write before reaching the forge or Kubernetes API.

## Independent Cross-Vendor AITL PR Gatekeeper

Both `HITL` and `AITL` always execute through a real pull request (never direct pushes to the default branch) inside one atomic `AutomationRun` with zero duplicate webhook re-reviews.

When an upgrade or fix pull request runs under earned `AITL` trust, Faber opens the pull request, waits up to four minutes for newly registered or pending CI checks (`GetPRChecks`) to settle, confirms the live head SHA on GitHub, GitLab, or Gitea, and invokes an independent cross-vendor verifier model with a fresh zero-chat-bias context containing only objective artifacts:

- Exact Git diff and rendered template (`flate`) diff summary
- Upstream changelog, deployed env key, and OCI image config diff summary
- SHA-256 sandbox verdict digest from `AutomationRun.status.evidence`
- Aggregate CI check status and check summaries
- Live cluster health summary and active operational memory rules

The verifier returns strict JSON (`decision`, `riskScore` 0 to 5, `destructiveChanges`, `rationale`). Deterministic Go hard-guards always override the model and fail closed to `HITL` (`WaitingApproval`, posting the model rationale and exact guard reason on the pull request) if any of the following hold:

1. Verifier model vendor equals the author model vendor or cannot be verified as distinct.
2. `riskScore` exceeds `maxRiskScoreForApprove` (defaults to `1`, preserving explicit `0`).
3. `destructiveChanges` is true or deterministic diff inspection detects CRD, PVC, StatefulSet `volumeClaimTemplates`, RBAC, Secret, or protected path mutations.
4. `AutomationRun.status.evidence` is missing, invalid, or has a SHA-256 verdict digest mismatch.
5. Pull request CI checks are not `passing` or the live PR head SHA drifted from the sandbox-verified head SHA.
6. A `TrustPolicy` change freeze is active or the global kill switch is engaged.

Only when the cross-vendor verifier returns `APPROVE` and all six Go hard-guards pass does Faber post the structured AITL audit comment, set `faber/review` to `success`, merge the pull request (or enable forge auto-merge when configured), emit an `aitl.gatekeeper` audit event, and transition into post-merge verification.

## Post-Merge Verification (`PostMergeVerifier`) and Closed-Loop Safety

A leader-elected `PostMergeVerifier` controller watches merged pull requests and completed `k8s_action` mutations across each action's verification window (`15m` default):

- Watches Flux `HelmRelease` and `Kustomization` readiness, pod readiness, zero new CrashLoop or OOM warning events, configured playbook `preChecks`, and Cilium Hubble flow health. For shared-chart fan-out upgrades, monitors every affected release listed in the run input.
- **Healthy rollout**: Marks `AutomationRun.status.verification.state` as `Verified`, records earned trust credit in `Automation.status.trust[]` via `internal/operator/trust`, and emits audit and Prometheus signals.
- **Playbook catalog verification**: `PlaybookReconciler` verifies cluster `Playbook` manifests against configured catalog packs, confirming `spec.fixturesDigest`, prompt, output schema, routes, and that action ceilings, blast radius, and read scopes stay within the catalog contract. Verified playbooks transition `status.verificationState` to `Verified` so `AITL` ceilings can apply, while unmatched or widened playbooks remain `Unverified` and capped at `HITL`.
- **Evidence-gated and operator-approved promotion**: `EvaluatePromotion` reads only verified `VerificationOutcome` records (never operational memory) to evaluate graduation eligibility from `HITL` to `AITL`. When `TrustPolicy.spec.promotion.autoPromote` is `false` (the default), an authorized operator can promote an Automation within its Playbook and `TrustPolicy` ceilings via `POST /api/v1/automations/{name}/trust/promote` or `faberctl trust promote <automation> [--action <name>] [--level AITL]`.
- **Closed-loop regression response**: On any rollout failure or revert, `PostMergeVerifier` automatically:
  1. Opens an idempotent revert pull request on a deterministic branch (`faber/revert/pr-<num>`) with failure logs and a quarantine notice, recording `status.verification.revertPrUrl`.
  2. Inserts `version_quarantines` rows for every upgraded package and version so future dependency scans skip the broken release, recording `status.verification.quarantinedVersions`.
  3. Records a redacted Bronze operational memory observation with the failing package, version, and logs without ever granting trust.
  4. Immediately demotes earned trust back to `HITL` via `EvaluateDemotion` and dispatches a high-signal notification through the Automation's notify Connectors.

## Shadow Scorecard and Executive Export

Run Automations in `Observe` trust (Shadow Mode) to collect evidence before enabling writes. The Shadow Scorecard reports:

- **Verified precision**: Post-merge verified outcomes divided by verified runs
- **Median time to brief**: Time to a successful run with structured output, excluding pre-check skips. The 900-second human acknowledgement baseline is a reference, not a measured time saving.
- **Deterministic `$0` pre-check skip rate**: Share of triggers that ended without a model call because the checks passed.
- **Model spend and estimated SaaS savings**: Spend includes all runs. The savings estimate compares only completed briefs and their spend against a `$4.00` benchmark per brief. Failed runs and skips do not contribute to the comparison.

Export a 7-day executive report from the CLI, REST API, or Proba **Scorecard** view:

```bash
# Compact terminal summary
faberctl scorecard --days 7

# Exportable 7-day executive Markdown report
faberctl scorecard --days 7 -o markdown > faber-scorecard-7d.md

# Machine-readable JSON
faberctl scorecard --days 7 -o json
```

REST API endpoints:

- `GET /api/v1/scorecard?days=7` (JSON)
- `GET /api/v1/scorecard?days=7&format=markdown` (Executive Markdown report)

## Slack Interactive Quorum Approvals

For `HITL` checkpoints, teams can approve or reject directly inside Slack in addition to Proba and `faberctl`. Faber verifies Slack HMAC-SHA256 signatures with a 5-minute replay window on both the admin and dedicated webhook ports (`--webhook-bind-address`), records verified actor votes atomically in the backing store (`RecordApprovalVote`), and enforces `TrustPolicy` `minApprovals` and `requireDistinctApprover` quorum rules.

### Slack and Matrix Acknowledgement Reactions

When a Slack Events API message or Matrix room event triggers a run, Faber acknowledges lifecycle transitions with native reactions on the triggering message instead of posting "working on it" replies. Messages are kept for findings and pull request links.

| Lifecycle event | Emoji | Slack `reactions.add` name | Matrix `m.reaction` key |
|---|---|---|---|
| Run started | 👀 | `eyes` | `👀` |
| Pull request opened | 🚀 | `rocket` | `🚀` |
| Finished with nothing to change | 👍 | `+1` | `👍` |
| Run failed (reason in normal output) | 😕 | `confused` | `😕` |

Slack uses distinct keys in the `slack` `Connector` secret so inbound verification credentials are never sent as outbound API tokens:

- **Inbound Events API signature verification**: reads `signingSecret` or `signing-secret` (or a custom key set in `spec.config.signingSecretKey`). Slack interactive approvals accept a Connector signing secret only for runs in that Connector's namespace. The operator-wide signing secret applies across namespaces.
- **Outbound reactions (`reactions.add`)**: reads `bot-token` or `botToken` (or a custom key set in `spec.config.botTokenKey`) and requires the `reactions:write` scope. A signing-only Slack connector without a bot token key skips outbound reactions.

Integrations that only expose incoming webhooks (such as Discord webhooks, Apprise, and generic webhooks) have no reaction API, so Faber skips reactions rather than posting an acknowledgement comment.

## PR Reviews (`review_pr`), PR Trigger Controls, and `@faberops-bot fix`

Faber supports structured pull request reviews and collaborator-triggered fix runs inside the same 7-CRD model and HITL-first `TrustPolicy` boundary.

### PR Trigger Controls (`spec.triggers[].webhook.pullRequest`)

Configure pull request trigger controls on a `Playbook` webhook trigger to coalesce noisy push bursts, bound token spend, and keep branch protection checks green at zero LLM cost:

- **Settle debounce (`settle`)**: Debounces rapid pushes and rebases on the same pull request (default `15m`). When another push lands before the settle deadline, Faber coalesces it into the pending run, updates the head commit SHA and input payload, and extends the settle deadline so only the latest commit is reviewed.
- **Per-PR run cap (`maxRunsPerPR`)**: Caps automatic runs per pull request. Omitting the field defaults to `3`. Setting `maxRunsPerPR: 0` explicitly allows unlimited runs. Authorized comment commands bypass this cap.
- **Collaborator-verified comment commands (`commentCommands`)**: Supports explicit on-demand triggers such as `@faberops-bot review` and `@faberops-bot fix`. Before creating a run, Faber checks the commenter's repository permission through the forge API and fails closed unless the user holds `write`, `maintain`, or `admin` access. External or read-only commenters are rejected with HTTP 403.
- **Zero-cost skipped commit status (`postSkippedStatus` and `commitStatusContext`)**: When a pull request is excluded at `$0` by webhook CEL `match` rules (over `pr.labels`, `pr.paths`, `pr.headRef`, `pr.baseRef`, `pr.isFork`, `pr.author`) or short-circuited by deterministic `preChecks`, Faber posts a `success` commit status with description `skipped` on the configured context (default `faber/review`) without invoking any LLM.

### Structured `review_pr` Action and HITL-First Gating

The `review_pr` action parses a structured verdict (`COMMENT`, `REQUEST_CHANGES`, or `APPROVE`), risk score (`0` to `5`), inline diff comments (`path`, `line`, `side`, `body`, optional `suggestion`), and optional cross-vendor AITL verifier results, then publishes both an inline pull request review and a commit status (`faber/review`).

Review events follow strict HITL-first gating:

- **Observe and HITL**: Always post non-blocking `COMMENT` reviews plus the commit status. Any requested `REQUEST_CHANGES` or `APPROVE` verdict is downgraded to `COMMENT` unless an explicit human approval is recorded under `HITL`.
- **AITL and Auto**: `REQUEST_CHANGES` requires `reviewPR.allowRequestChanges: true` and `TrustPolicy` authorization. `APPROVE` requires `reviewPR.allowApprove: true`, a risk score at or below `reviewPR.maxRiskScoreForApprove` (default `1`), a passing independent cross-vendor verifier under `AITL`, and a sealed `AutomationRun.status.evidence` verdict digest.
- **Hard destructive-diff ban**: Faber never posts `APPROVE` on diffs touching CustomResourceDefinitions, PersistentVolumeClaims, StatefulSet `volumeClaimTemplates`, Secrets, RBAC resources, NetworkPolicies, admission webhooks, NodePools, or protected infrastructure paths (`talos/`, `.github/workflows/`, `flux/`), regardless of `TrustPolicy` level.

### Default Answers on Pull Requests and `reviewPR.onNoFindings`

Every pull request review run leaves a visible answer on the pull request, including `noop` runs with no findings and failed runs:

- **Comment command ending `noop`**: Posts one `COMMENT` review saying `No findings at <short head SHA>` with the run's one-line reason, and sets the `commitStatusContext` (default `faber/review`) commit status to `success`.
- **Automatic pull request event ending `noop`**: Sets only the `success` commit status with the description `No findings` and posts no comment, so routine pull requests stay quiet.
- **Failed run**: Sets the commit status to `error` with the failure reason. A comment-command run also posts a short comment with the reason.
- **Run with findings**: Publishes the structured review and commit status as usual.
- **Same head SHA**: Repeated runs at the same head SHA do not post a second identical comment.

Set `reviewPR.onNoFindings` on the `Playbook` action to override the no-findings behaviour (`status`, `comment`, `approve`, or `none`). Leaving `onNoFindings` unset applies the defaults above. Setting `approve` submits an `APPROVE` review only when `allowApprove` is true, the risk score is at most `maxRiskScoreForApprove`, the diff is not destructive, and `TrustPolicy` allows it. Otherwise it falls back to `comment`.

When a Playbook routes to more than one `review_pr` action, set `Automation.spec.parameters.reviewAction` to the action name for terminal answers that cannot be attributed to a single routed action. Faber does not guess which commit status context or approval limits to use.

### Collaborator-Triggered Fixes (`@faberops-bot fix`)

When an authorized collaborator comments `@faberops-bot fix` on a pull request, Faber bypasses settle debounce and `maxRunsPerPR`, checks out the pull request head branch into an ephemeral zero-egress Tier 1 sandbox, validates the generated diff offline, and routes the fix through `push_to_pr` under `HITL` approval and `allowedAuthors` checks.

### Controller-Side Read-Only Release Notes (`spec.evidence`)

When `Playbook.spec.evidence.fetchReleaseNotes` is enabled, the controller performs a bounded, read-only HTTPS GET against `allowedHosts` (default `api.github.com`), refuses redirects to untrusted hosts, strips authentication headers on cross-origin redirects, parses JSON cleanly before bounding the rendered markdown to `maxBytes` (default `65536`), and mounts the result read-only at `/workspace/.faber-context/release-notes.md`. The Tier 1 gVisor sandbox remains strictly zero-egress (`egress: []`) and zero-secret, and `.faber-context/` is excluded from diff extraction so mounted evidence never leaks into proposed PR diffs.

## Field-Level Blast Radius (`blastRadius.fields`)

Playbook Git actions (`open_pr` and `push_to_pr`) can restrict not only which files and line counts a diff may touch, but also which fields of which Kubernetes objects may change:

```yaml
actions:
  - name: raise-cpu-limit
    kind: open_pr
    ceiling: HITL
    blastRadius:
      paths:
        - kubernetes/apps/**
      maxFiles: 1
      maxLines: 6
      fields:
        - kind: Deployment
          namespace: payments
          name: checkout-api
          allowedPaths:
            - spec.template.spec.containers[name=app].resources.limits.cpu
```

When `blastRadius.fields` is set, the operator parses the baseline and modified YAML documents before opening a pull request and denies the diff with `disallowed_field` if any changed object does not match a rule or if any modified field lies outside `allowedPaths` (including edits to other fields on the same object, edits to other objects in the same file, or added and removed objects). Omit `kind`, `namespace`, or `name` on a rule to match any value for that selector. Path expressions support dotted keys (including Kubernetes annotations such as `metadata.annotations.cert-manager.io/inject-ca-from`), named list selectors (`containers[name=app]`, `env[name=DB_POOL_MAX_SIZE]`), and wildcards (`containers[*]`). Playbooks that omit `blastRadius.fields` keep path, file, and line-count checks unchanged.

## Change Freezes and Opt-In `k8s_action`

Declare recurring freeze windows on `TrustPolicy.spec.changeFreeze.windows` (`downgrade_to_hitl`, `observe_only`, or `block`). Overnight windows (`startHour > endHour`) automatically evaluate against the previous weekday after midnight.

Default Faber workload RBAC is strictly read-only. To opt into bounded live cluster actions (`rollout-restart`, `scale`, `delete-pod`, `cordon`, `annotate`), grant narrow write rules in Helm `rbac.writeRules` (or enable opt-in per-automation `faber-actor-<automation>` Kubernetes actor impersonation) and declare `blastRadius` plus `rollback` on the `Playbook` action.

## Global Kill Switch

Halt all remediation activity across every namespace immediately with the persisted global kill switch:

```bash
faberctl pause --all --reason "database failover window"
faberctl resume --all --reason "failover complete"
```

When paused, every run drops to read-only or skips mutation until an operator explicitly runs `faberctl resume --all`.
