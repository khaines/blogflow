# 09 — Telemetry & Observability Checklist (Overview)

> **Priority**: Standard
> **Applies to**: `**/monitoring/**`, `**/telemetry/**`, `**/observability/**`, and any PR
> that adds a component, a background loop, or a failure mode nobody can currently see.
> **Grounded in**: `internal/server/metrics.go`, `internal/gitops/webhook_metrics.go`,
> `internal/otel/`, `internal/overlayfs/metrics.go`, `internal/search/metrics.go`,
> `cmd/blogflow/main.go`

## How to apply

Use this overview to decide whether the change needs logging (09a), metrics (09b), or
tracing (09c) work, then apply the specific checklist. Every background loop, every outbound
dependency, and every silent failure path needs at least one of the three.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| OBS-01 | New behaviour is observable | Each new code path that can fail or degrade emits a log line, a metric, or a span; a silent `return` on an error path is a finding | Diff |
| OBS-02 | The three signals are layered, not duplicated | Logs explain a single event; metrics count/aggregate; traces show the request shape. The same fact is not re-implemented in all three | `internal/gitops/webhook.go` (logs) vs `webhook_metrics.go` (counts) |
| OBS-03 | Health and readiness reflect reality | Startup-only failures that block serving surface in `/readyz`; content readiness stays accurate after a failed clone | `internal/server/server.go` `contentReadyHandler` |
| OBS-04 | Failure modes have a signal | Sync failure, reload failure, cache flush and clone failure each have a distinct, queryable signal | `outcomeReloadFailed`, poll/watch error logs |
| OBS-05 | Cardinality is bounded | Label values come from fixed enumerations; no free-form strings (URLs, slugs, IPs, paths) as labels | `webhookOutcomes`, method mapping in `internal/server/metrics.go` |
| OBS-06 | Metrics exist from startup | Counter series are pre-initialised for every known outcome so dashboards and `rate()` queries work before the first event | `init()` in `webhook_metrics.go` |
| OBS-07 | Trace context propagates | Span context is passed through `context.Context`; long operations (clone, pull, scan, search) start child spans | `gitops.CloneOrPull`, `content.NewScanner`, `search` |
| OBS-08 | Errors are recorded on spans | `span.RecordError` + `span.SetStatus(codes.Error, ...)` on failure paths, not just a returned error | `internal/gitops/pull.go` |
| OBS-09 | No secrets or personal data in telemetry | See `05` SEC-14 and `07` PRV-02/03: same rules apply to every signal | Diff |
| OBS-10 | Operators have a documented signal map | New metric, span or alert is added to the observability docs / Grafana examples | `docs/deployment-guide.md`, `examples/grafana/` |
| OBS-11 | Runbooks keep up | A new failure mode with an alert has a stated first response | `docs/engineering/notes/`, runbook links |
| OBS-12 | Telemetry is off the critical path | Export failures never fail a request or a reload; OTel is optional and degrades to no-op | `internal/otel/`, startup wiring |

## Severity guidance

| Situation | Severity |
|---|---|
| New background loop or dependency with no signal at all | High |
| Unbounded label value (URL, IP, slug) | High |
| Silent error swallow that hides a degradation | Medium |
| Metric added with no documentation | Low |

## Related

- [09a-logging-checklist.md](./09a-logging-checklist.md)
- [09b-metrics-checklist.md](./09b-metrics-checklist.md)
- [09c-distributed-tracing-checklist.md](./09c-distributed-tracing-checklist.md)
- [10-runtime-environment-checklist.md](./10-runtime-environment-checklist.md)
