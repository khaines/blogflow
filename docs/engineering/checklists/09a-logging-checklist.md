# 09a — Logging Checklist

> **Priority**: Standard
> **Applies to**: any `*.go` file with `slog` calls.
> **Grounded in**: `cmd/blogflow/main.go` (handler setup), `internal/otel/slog.go` (trace
> correlation), `internal/gitops/webhook.go`, `internal/config/loader.go`

## How to apply

BlogFlow logs with `log/slog` to stderr using a text handler: level `Info` normally, `Debug`
with `-dev`. A `TraceHandler` wrapper adds `trace_id` and `span_id` to any record carrying an
active span. Log records are for operators reading `kubectl logs`; they are not an audit trail
and never carry secrets or personal data.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| LOG-01 | `log/slog` only | No `log.Print*`, `fmt.Print*`, `println`; the package logger is a field (`logger *slog.Logger`), defaulted with `slog.Default()` when nil | Diff |
| LOG-02 | Key/value pairs, constant keys | Attributes are literal key + value pairs (`"error", err`, `"dest", path`); keys are lowercase `snake_case` and stable across call sites | `internal/gitops/*.go` |
| LOG-03 | Correct level | `Error` = operator action needed (reload failed, clone failed); `Warn` = degraded but serving; `Info` = state change (strategy started, content reloaded); `Debug` = per-event detail (already up to date, branch skipped) | `internal/gitops/webhook.go`, `pull.go` |
| LOG-04 | Messages are constant strings | The varying part is an attribute, never interpolated into the message, so logs stay groupable | Diff |
| LOG-05 | The `error` key holds the error | Errors are logged as `"error", err` (not `err.Error()`), preserving structure; the error must already be redacted where credentials may appear | `redactError` before logging in `pull.go` |
| LOG-06 | No secrets, no personal data | No token, secret, key material, full repo URL with userinfo, visitor IP beyond a security decision, or request body | `SanitizeURL` usage, `AuthConfig.LogValue` |
| LOG-07 | No PII in the message or attributes | Post contents, front matter, and author email are never logged | Diff |
| LOG-08 | Context is carried where a span exists | Functions holding a `ctx` with a span log through `logger.*Context(ctx, ...)` so `trace_id` is attached | `internal/otel/slog.go`, `internal/server` middleware |
| LOG-09 | Request IDs are attached for request-scoped logs | Logs emitted while handling a request include `request_id`; the id also comes back in `X-Request-Id` | `internal/server/requestid.go` |
| LOG-10 | Hot paths do not log per event at `Info` | Per-request or per-tick detail is `Debug`, so production volume stays sane | `poll.tick`, `overlayfs` hot path |
| LOG-11 | Repetitive warnings are emitted once | A condition that recurs on every pull/tick is guarded with `sync.Once` | `Puller.embeddedCredsWarn`, `scrubWarn`, `persistedCredsWarn` |
| LOG-12 | Flooding is bounded | Rejection paths stop logging once the failure budget is exhausted; log volume cannot be driven by an unauthenticated caller | `reject` closure in `internal/gitops/webhook.go` |
| LOG-13 | Startup and shutdown are logged | Strategy name, port, version, and shutdown progress are `Info`; a failure to start a strategy is `Warn` with the reason | `cmd/blogflow/main.go` |

## Severity guidance

| Situation | Severity |
|---|---|
| Secret or credential in a log attribute | Critical (see 05 SEC-14) |
| Unbounded log volume driven by untrusted input | High |
| Error logged without context (no dest, no ip, no strategy) | Medium |
| Interpolated message where an attribute belongs | Low |

## Related

- [09-telemetry-observability-checklist.md](./09-telemetry-observability-checklist.md)
- [09c-distributed-tracing-checklist.md](./09c-distributed-tracing-checklist.md)
- [05-security-checklist.md](./05-security-checklist.md)
