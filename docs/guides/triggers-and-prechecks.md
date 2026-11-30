# Triggers and Zero-Cost Pre-Checks

Faber can start a `MaintenancePolicy` run from more than Cron schedules, Kubernetes watches, and Alertmanager webhooks. You can trigger directly from log backends, live pod logs, PromQL thresholds, HTTP feeds, or your own application code using the `pkg/trigger` Go SDK.

To keep LLM spend at zero when systems are healthy, attach deterministic `spec.preChecks` to a policy. Faber runs those checks first. If every check passes, the run ends immediately at `$0.00` without calling the model.

## Trigger Types Overview

| Trigger | Spec Field | Use Case |
| --- | --- | --- |
| Log backend query | `spec.triggers[].logQuery` | Poll VictoriaLogs, Loki, or an HTTP log API for matching error lines |
| Direct pod log scan | `spec.triggers[].podLog` | Scan bounded container logs directly through the Kubernetes API |
| Metric threshold | `spec.triggers[].metricQuery` | Poll Prometheus or VictoriaMetrics with PromQL, CEL, and `forDuration` |
| HTTP feed poll | `spec.triggers[].httpPoll` | Watch JSON feeds or release APIs with ETag `304` and persistent cursors |
| App CloudEvents SDK | `spec.triggers[].webhook` (`cloudEvent: true`) | Push `dev.faberops.app.incident` events from Go services via `pkg/trigger` |

For Kubernetes watch triggers and watch storm guards, see [GitOps Engines & Storm Guards](gitops-engines.md). For full field schemas and limits, see the [CRD API Reference](../reference/api.md#maintenancepolicy).

## Built-In Failure-Signature Packs

Both `logQuery` and `podLog` support `signaturePack`, which expands into curated Go RE2 patterns (and backend query fragments for `logQuery`) so you do not have to hand-write regexes for common incidents:

| Pack Name | Failure Mode Detected |
| --- | --- |
| `db-pool-exhausted` | `SQLSTATE 08006` or `53300`, connection pool exhaustion, `too many clients`, HikariPool or `pgxpool` acquire timeouts |
| `tls-cert-expired-in-memory` | `x509: certificate has expired`, `tls: bad certificate`, `SSL_ERROR_EXPIRED_CERT` |
| `redis-readonly-failover` | Redis `READONLY` replica write errors, `CLUSTERDOWN`, `MASTERDOWN` |
| `soft-oom-heap` | Node.js heap exhaustion, Java `OutOfMemoryError`, Python `MemoryError`, GC overhead limit errors before kernel OOMKill |
| `dns-wedged` | `no such host`, port 53 `i/o timeout`, `Temporary failure in name resolution`, `EAI_AGAIN` |

## LogQuery Trigger (VictoriaLogs, Loki, HTTP)

`logQuery` polls an external log API on `interval` (default `1m`) over a rolling `window` (default `5m`) and starts a run once at least `minMatches` (default `1`) matching lines appear.

Supported `backend` values are `victorialogs`, `loki`, and `http`. You can supply a raw `query` (LogsQL, LogQL, or an HTTP query string), a `signaturePack`, or both combined. Use `authSecretRef` to send credentials from a same-namespace Secret.

```yaml
triggers:
  - name: checkout-db-errors
    logQuery:
      backend: victorialogs
      url: http://victoria-logs.monitoring.svc.cluster.local:9428
      query: '_stream:{namespace="apps",app="checkout"}'
      signaturePack: db-pool-exhausted
      window: 5m
      interval: 1m
      minMatches: 3
```

## PodLog Trigger (Bounded Direct Pod Logs)

If you do not run a centralized log store, `podLog` reads pod logs straight from the Kubernetes API using bounded requests.

Key safeguards:

- `maxPods` defaults to `20` in the CRD schema (hard-capped at `50` pods per poll).
- Each pod log read is capped at `512 KiB` per poll over `window` (default `5m`).
- Patterns use Go RE2 syntax (linear time, immune to catastrophic backtracking). You can combine `signaturePack` with extra `patterns`.

```yaml
triggers:
  - name: api-pool-errors
    podLog:
      namespaces:
        - apps
      labelSelector:
        matchLabels:
          app: checkout
      container: api
      signaturePack: db-pool-exhausted
      window: 5m
      minMatches: 2
      maxPods: 10
```

## MetricQuery Trigger (Prometheus / VictoriaMetrics)

`metricQuery` runs an instant PromQL query against any Prometheus-compatible `/api/v1/query` endpoint on `interval` (default `1m`) and evaluates a CEL boolean `condition`.

Available CEL variables inside `condition`:

- `value` (`double`): numeric value of the first returned series (or `0` when empty).
- `series` (`list`): returned vector entries (`metric` labels map and numeric `value`).
- `count` (`int`): number of returned series.

Set `forDuration` so transient single-sample spikes do not wake the agent. The condition must hold continuously for `forDuration` before Faber creates a `RemediationRun`.

```yaml
triggers:
  - name: checkout-5xx-burn
    metricQuery:
      url: http://prometheus-operated.monitoring.svc.cluster.local:9090
      query: 'sum(rate(http_requests_total{namespace="apps",app="checkout",code=~"5.."}[5m]))'
      condition: 'count > 0 && value > 0.5'
      forDuration: 3m
      interval: 1m
```

## HTTPPoll Trigger (ETag and Persistent Cursors)

`httpPoll` checks an HTTP or JSON endpoint on `interval` (default `5m`) and triggers only when unseen matching items appear.

- **ETag / `304 Not Modified`**: `useETag` defaults to `true`. Faber persists the last `ETag` and sends `If-None-Match` on every poll so unchanged feeds cost almost zero bandwidth and never retrigger.
- **Persistent cursors**: Set `cursorKey` (a JSON field name or path) to persist the latest seen item identifier in Faber's backing store (SQLite or PostgreSQL). Restarts do not replay old items.
- **CEL filtering**: Optional `filter` evaluates each item with `item`, `event`, and `payload` variables.

```yaml
triggers:
  - name: upstream-advisories
    httpPoll:
      url: https://api.github.com/repos/my-org/my-app/releases
      interval: 15m
      useETag: true
      cursorKey: id
      filter: 'has(item.prerelease) && !item.prerelease'
```

## Application CloudEvents with `pkg/trigger`

Applications can push structured incidents directly into a Faber webhook trigger (`cloudEvent: true`) using the Apache-2.0, stdlib-only Go SDK at `github.com/faberops/faber/pkg/trigger`.

It emits CloudEvents v1.0 payloads with default type `dev.faberops.app.incident`, signs requests with HMAC-SHA256 in `X-Faber-Signature-256` (or sends a Bearer token), sets `X-Faber-Policy` when configured, and retries automatically on HTTP `429`, `5xx`, or network failures.

Policy trigger configuration:

```yaml
triggers:
  - name: app-incidents
    webhook:
      path: /app-incidents
      cloudEvent: true
      authSecretRef:
        name: faber-webhook-hmac
        key: secret
      match: 'event.type == "dev.faberops.app.incident" && event.data.severity == "critical"'
```

Go emitter example:

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/faberops/faber/pkg/trigger"
)

func main() {
	client, err := trigger.NewClient(trigger.ClientConfig{
		EndpointURL: "http://faber-webhooks.faber.svc.cluster.local:8082/webhooks/app-incidents",
		Policy:      "checkout-incident-triage",
		Source:      "app://checkout-api",
		HMACSecret:  os.Getenv("FABER_WEBHOOK_SECRET"),
	})
	if err != nil {
		panic(err)
	}

	res, err := client.Emit(context.Background(), trigger.IncidentEvent{
		Subject:   "deployment/apps/checkout",
		DedupeKey: "checkout-db-pool",
		Severity:  trigger.SeverityCritical,
		Summary:   "Checkout database connection pool saturated for 2m",
		Component: "pgxpool",
		Error:     "SQLSTATE 53300: too many clients already",
		Metadata: map[string]any{
			"namespace": "apps",
			"active":    50,
			"max":       50,
		},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println("emitted event:", res.EventID, "status:", res.StatusCode)
}
```

When exposing webhook ingestion to external callers, consider isolating it on a dedicated port with `webhook.separatePort=true` (see [Actions, Trust Gradient, and Safety Controls](actions-and-trust.md#dedicated-webhook-listener-and-read-only-ui)).

## Deterministic `$0` Pre-Checks (`spec.preChecks`)

Before starting an LLM loop, Faber evaluates every entry in `MaintenancePolicy.spec.preChecks` (up to 16 checks) deterministically at zero token cost:

- **All checks pass**: The run short-circuits cleanly and records the verification summary at `$0.00` without waking the LLM.
- **Any check fails**: Faber passes the failed check summary and bounded evidence straight into the LLM run context so the model starts investigating with concrete facts instead of burning tool calls to rediscover them.

Three check types are supported, each using a CEL boolean `passWhen` expression that returns `true` when the system is healthy:

| Check Kind | Spec Field | CEL Variables | Guardrails |
| --- | --- | --- | --- |
| Kubernetes | `preChecks[].kubernetes` | `items` (list of objects), `count` (int) | Core `v1` `Secret` is unconditionally blocked by CRD CEL and runtime checks |
| HTTP | `preChecks[].http` | `statusCode` (int), `body` (string), `json` (decoded JSON), `headers` (map) | SSRF-guarded, bounded body size, optional `authSecretRef` |
| Prometheus | `preChecks[].prometheus` | `value` (double), `series` (list), `count` (int) | Instant PromQL query against `/api/v1/query`, optional `authSecretRef` |

Example combining Kubernetes and HTTP pre-checks:

```yaml
preChecks:
  - name: deployment-ready
    kubernetes:
      apiVersion: apps/v1
      kind: Deployment
      namespace: apps
      labelSelector:
        matchLabels:
          app: checkout
      passWhen: 'count > 0 && items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
  - name: healthz-ok
    http:
      url: http://checkout.apps.svc.cluster.local:8080/healthz
      method: GET
      passWhen: 'statusCode == 200 && json.status == "ok"'
```

For a complete policy manifest combining `podLog`, `preChecks`, and an `ActionProfile`, see [`config/samples/podlog-precheck-policy.yaml`](../../config/samples/podlog-precheck-policy.yaml).
