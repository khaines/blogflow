# 09c — Distributed Tracing Checklist

> **Priority**: Standard
> **Applies to**: any `*.go` file that calls `otel.Tracer`, starts spans, or propagates
> `context.Context` across a boundary.
> **Grounded in**: `internal/otel/init.go`, `internal/otel/slog.go`,
> `internal/gitops/pull.go`, `internal/content/scanner.go`, `internal/theme/theme.go`,
> `internal/search/index.go`, `internal/config/reload.go`

## How to apply

Tracing is **opt-in**: with `OTEL_TRACES_EXPORTER` unset, `otel.Init` returns a no-op shutdown
and instrumentation costs nothing. That means adding spans is cheap and removing them is not
required — but a span that records untrusted strings as attributes is a security finding.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| TRC-01 | Tracer name is the module path | `otel.Tracer("github.com/khaines/blogflow/<pkg>")`, created at the call site, not a package global | `internal/gitops/pull.go`, `internal/content/scanner.go` |
| TRC-02 | Span names are low-cardinality and dotted | `pkg.operation` (`gitops.CloneOrPull`, `gitops.clone`, `gitops.pull`); no ids, paths or URLs in the name | Diff |
| TRC-03 | Spans are always ended | `defer span.End()` immediately after starting, including on error returns | Diff |
| TRC-04 | Errors recorded on the span | `span.RecordError(err)` and `span.SetStatus(codes.Error, ...)` on failure | `internal/gitops/pull.go` |
| TRC-05 | Attributes are safe and useful | Counts, booleans, sanitized URLs, branch names, layer names; never credentials, bodies, or user content | `SanitizeURL` used for `gitops.repo_url` |
| TRC-06 | Attribute keys are namespaced | Prefixed with the subsystem (`gitops.repo_url`, `gitops.changed`, `search.query_terms`) | Diff |
| TRC-07 | Context is threaded, not re-created | Child operations receive the caller's `ctx`; `context.Background()` inside a traced path is a fail | Diff |
| TRC-08 | No-op overhead is zero when disabled | Instrumentation does not add allocations guarded by nothing; the tracer is a no-op when tracing is off | `internal/otel/init.go` |
| TRC-09 | The long operations are covered | Clone/pull, content scan, theme reload, search index build, and config reload each produce a span | `gitops`, `content`, `theme`, `search`, `config` |
| TRC-10 | Logs correlate with the active span | Handlers wrap the logger with `blogotel.TraceHandler` so `trace_id`/`span_id` appear automatically | `internal/otel/slog.go`, `cmd/blogflow/main.go` |
| TRC-11 | Export failure cannot break serving | Shutdown and export errors are logged, never returned into a request or reload path | `otelShutdown` handling in `main.go` |
| TRC-12 | Sampling and exporter config are operator-owned | Std `OTEL_*` env vars; no hard-coded endpoint, sampler, or headers in code | `internal/otel/init.go` |

## Severity guidance

| Situation | Severity |
|---|---|
| Credential, token or untrusted body recorded as a span attribute | Critical (see 05 SEC-14) |
| Span not ended on an error path (context leak) | Medium |
| High-cardinality span name | Medium |
| Missing span on a new long-running operation | Low |

## Related

- [09-telemetry-observability-checklist.md](./09-telemetry-observability-checklist.md)
- [09a-logging-checklist.md](./09a-logging-checklist.md)
- `docs/deployment-guide.md` — OpenTelemetry operator configuration
