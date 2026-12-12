# 09b — Metrics Checklist

> **Priority**: Standard
> **Applies to**: any `*.go` file with Prometheus instrumentation.
> **Grounded in**: `internal/server/metrics.go`, `internal/gitops/webhook_metrics.go`,
> `internal/overlayfs/metrics.go`, `internal/search/metrics.go`,
> `internal/server/handlers/content_metrics.go`, `examples/grafana/`

## How to apply

Metrics are Prometheus counters, gauges and histograms registered at package init and exposed
on `/metrics` (main mux, or the ops port when `server.ops_port` / `private_health` is used).
The naming convention is `blogflow_<subsystem>_<thing>_<unit>`, and every label must come from
a fixed set.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| MET-01 | Naming follows the convention | `blogflow_` prefix, subsystem, base unit in the name (`_seconds`, `_bytes`, `_total` for counters) | `blogflow_http_requests_total`, `blogflow_search_index_memory_bytes` |
| MET-02 | Type matches semantics | Monotonic events use `Counter`; current levels use `Gauge`; latencies and sizes use `Histogram` | Diff |
| MET-03 | Label sets are bounded enumerations | Every label value comes from a constant set; arbitrary methods map to `OTHER`, unknown outcomes are dropped or bucketed | `internal/server/metrics.go` method mapping, `webhookOutcomes` |
| MET-04 | No high-cardinality labels | No IP, URL, slug, path, user, repo URL or error string as a label | Diff |
| MET-05 | Series exist from startup | Known label combinations are pre-initialised in `init()` so `rate()` and dashboard panels work before the first event | `webhook_metrics.go` `init()` |
| MET-06 | Errors are labelled, not message-texted | An error counter takes an `outcome`/`error_type` from a fixed set, never `err.Error()` | `outcomeReloadFailed` |
| MET-07 | Histograms have deliberate buckets | Default buckets are reviewed for the measured range, or an explicit bucket set is provided | `internal/server/metrics.go` request duration |
| MET-08 | Double registration is impossible | Collectors are package-level `prometheus.MustRegister`d once; no dialect-specific registration in tests | Package `init()`s |
| MET-09 | Metrics measure the user-visible truth | Success is counted only after the reload/response actually succeeded, not on intent | `outcomeOK` after `w.reloader()` succeeds |
| MET-10 | New metrics are documented | Added to `docs/deployment-guide.md` or the Grafana examples so operators know what to expect | `docs/deployment-guide.md`, `examples/grafana/` |
| MET-11 | Alerting implications considered | A new failure counter that warrants an alert has a stated threshold or is explicitly noted as dashboard-only | `docs/`, runbook notes |
| MET-12 | OTel and Prometheus do not duplicate each other | Where an OTel bridge is enabled, a metric is not emitted twice under two names | `internal/otel/`, `internal/overlayfs/metrics.go` |

## Severity guidance

| Situation | Severity |
|---|---|
| Unbounded label value (request path, IP, slug) | High |
| Counter that counts intent rather than outcome | Medium |
| Missing unit or inconsistent prefix | Low |
| Metric added with no documentation | Low |

## Related

- [09-telemetry-observability-checklist.md](./09-telemetry-observability-checklist.md)
- [09a-logging-checklist.md](./09a-logging-checklist.md)
- [07-privacy-checklist.md](./07-privacy-checklist.md) — no personal data in labels
