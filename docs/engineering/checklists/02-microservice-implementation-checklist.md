# 02 — Component / Microservice Implementation Checklist

> **Priority**: Standard
> **Applies to**: `*.go` in `cmd/` and `internal/`, new component directories.
> **Grounded in**: `internal/gitops/sync.go`, `internal/gitops/webhook.go`,
> `internal/server/server.go`, `cmd/blogflow/main.go`

## How to apply

BlogFlow is a single process, not a service mesh. “Microservice” here means **component
hygiene**: a package with one job, an explicit constructor, a lifecycle, and no hidden
global wiring. Apply the items to any package that owns state or a lifecycle.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| CMP-01 | Construction is explicit and validated | `NewX(...)` returns `(*X, error)` and rejects unusable input at construction (`nil` dependency, empty mandatory path, short secret) | `gitops.NewWebhookStrategy`, `gitops.NewPollStrategy`, `server.NewClientIPResolver` |
| CMP-02 | Mandatory dependencies are not optional | No `nil` fallback for a security-relevant dependency; a missing one is an error, not a heuristic | `gitops.NewWebhookStrategy` rejects a nil `IPResolver` |
| CMP-03 | Lifecycle is symmetric | `Start` returns promptly and runs work in a goroutine; `Stop` is idempotent (`sync.Once`) and waits for the goroutine to exit (honouring `ctx`) | `internal/gitops/{poll,watch,sidecar}.go` |
| CMP-04 | Post-construction wiring is documented | Setter-style wiring (`SetPuller`, `SetDir`, `SetDirs`, `SetIPResolver`) is marked "must be called before Start" and enforced by a `Start` error | `PollStrategy.Start` errors without a puller |
| CMP-05 | Interfaces are consumer-side and narrow | Interfaces are declared by the package that consumes them, with the smallest method set (`ContentReloader`, `PullExecutor`, `IPResolver`) | `internal/gitops/sync.go`, `internal/gitops/poll.go` |
| CMP-06 | Panics are reserved for programmer error | `panic` only for impossible wiring (nil handler in `RegisterRoutes`); every runtime failure returns an error | `internal/server/server.go` route registration |
| CMP-07 | Errors carry package context | Errors are wrapped with `fmt.Errorf("pkg: verb subject: %w", err)` so log lines are self-locating | `internal/gitops/pull.go`, `internal/config/loader.go` |
| CMP-08 | Errors crossing a credential boundary are redacted | Any error that can embed a URL, token or secret is wrapped by the redacting helper before return/log/span | `gitops.redactError`, `gitops.SanitizeURL` |
| CMP-09 | Timeouts and budgets are bounded | Outbound work (clone, fetch, body read) has an explicit bound: `MaxBytesReader`, clone depth, context deadline | `bootstrapContent` 2-minute context, webhook `MaxBodySize` |
| CMP-10 | Bounded memory structures | Caches, rate-limit maps and indexes have a hard capacity with LRU eviction, not unbounded growth | `gitops.rateLimiter` (`maxSize = 10000`), `overlayfs` negative cache |
| CMP-11 | No package-level mutable global state | State lives on a struct; the only package globals are registered Prometheus collectors and `otel` tracers | `internal/gitops/webhook_metrics.go` |
| CMP-12 | Side effects are injectable for tests | Clock, resolver, puller and reloader are seams (`now func() time.Time`, `PullExecutor`, `ContentReloader`) | `internal/gitops/ratelimiter_test.go`, `internal/gitops/poll_test.go` |
| CMP-13 | The package exposes only what callers need | Minimal exported surface; helpers stay unexported; deprecated helpers are marked and `//nolint:unused` with a reason | `gitops.remoteIP` |
| CMP-14 | Docs comments match the exported API | Every exported type and function has a doc comment that states the contract, not the implementation | `go doc ./internal/gitops` |

## Severity guidance

| Situation | Severity |
|---|---|
| Unbounded map/cache/slice reachable from request input | High |
| `Stop` that leaks a goroutine or ignores `ctx` | High |
| Credential-bearing error returned unwrapped | High (security review also applies) |
| Missing "must be called before Start" contract on a setter | Medium |
| Doc comment drift on an exported symbol | Low |

## Related

- [03-coding-conventions-checklist.md](./03-coding-conventions-checklist.md)
- [05-security-checklist.md](./05-security-checklist.md)
- [08-performance-checklist.md](./08-performance-checklist.md)
