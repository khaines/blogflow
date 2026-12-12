# 03a — Go Coding Standards Checklist

> **Priority**: High
> **Applies to**: every `*.go` file, including tests.
> **Grounded in**: `.golangci.yml`, `go.mod`, `internal/gitops/*.go`, `internal/config/loader.go`

## How to apply

The build, `gofumpt`, and `golangci-lint` catch the mechanical items; the reviewer's job is
the items a linter cannot express (contract shape, error semantics, concurrency ownership).
Where a linter already enforces an item, the item is still listed — a green lint run is
evidence for it, not a substitute.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| GO-01 | Builds and vets clean | `go build ./...` and `go vet ./...` pass; Go version in `go.mod` is the toolchain CI uses | `go.mod`, `ci.yml` |
| GO-02 | `gofumpt -extra` clean | `gofumpt -l .` prints nothing | `make fmt-check` if present, else `gofumpt -l .` |
| GO-03 | `golangci-lint run ./...` clean | No new findings from `errcheck`, `govet`, `staticcheck`, `gosec`, `revive`, `misspell`, `exhaustive` | `.golangci.yml` |
| GO-04 | `context.Context` is first and never stored | `ctx` is the first parameter where cancellation applies, is passed through, and is not kept in a struct | `internal/gitops/pull.go`, `poll.go` |
| GO-05 | Errors are wrapped with `%w` | Callers can use `errors.Is` / `errors.As`; sentinels are `errors.New` at package scope (`errUnparseableRepoURL`) | `internal/gitops/pull.go`, `redact.go` |
| GO-06 | Wrapping wrappers preserve the chain | A decorator error type implements `Unwrap()` so `errors.Is/As` still see the cause | `gitops.redactedError` |
| GO-07 | `switch` on an enum is exhaustive | `exhaustive` linter satisfied; `default` is only used where an unexpected value is genuinely acceptable (`default-signifies-exhaustive: true`) | `.golangci.yml`, `AuthMethod` switches |
| GO-08 | Goroutines have an owner and an exit | Every `go func`/`go method()` is stoppable: cancel func stored and called in `Stop`, or a `done` channel closed on exit | `internal/gitops/{poll,watch,sidecar}.go` |
| GO-09 | Mutex scope is minimal and documented | `mu` guards a named field set; no lock held across I/O or a callback | `overlayfs` sharding, `rateLimiter.allow` |
| GO-10 | `sync.Once` used for once-only warnings/cleanup | One-shot log warnings and cleanup are `sync.Once`, not boolean flags guarded by another lock | `Puller.embeddedCredsWarn`, `scrubWarn` |
| GO-11 | Interfaces are declared where consumed | No interface in the producer package for the producer's own use | `ContentReloader`, `IPResolver`, `PullExecutor` |
| GO-12 | Concrete types are returned from constructors | `NewX` returns `*X` (or an interface only when the implementation must vary) | `NewWebhookStrategy`, `NewClientIPResolver` |
| GO-13 | Standard library first | `slices`, `maps`, `strings.Cut*`, `errors.Is/As`, `net/netip` are preferred over hand-rolled helpers or new dependencies | `slices.Contains` in `webhook.go`, `netip` in `clientip.go` |
| GO-14 | Table-driven tests with `t.Run` and `-race` clean | New test cases are table entries with a descriptive `name`, and `go test -race` passes | `internal/gitops/webhook_test.go` |
| GO-15 | Read-only parameters typed as such | Slice/map parameters that are not mutated are not copied defensively; mutated ones are copied before mutation | `validateSparseDirs` returns a cleaned copy |
| GO-16 | `init()` limited to registration | `init()` registers Prometheus collectors or creates metric series; it does no I/O and no configuration reading | `internal/gitops/webhook_metrics.go` |
| GO-17 | Exported symbols are documented | `revive`'s `exported` rule satisfied; doc comments start with the symbol name | `gitops`, `overlayfs` packages |
| GO-18 | Package comment exists | Every package has a `package foo` doc comment stating its role | `revive` `package-comments` |
| GO-19 | No `interface{}` where `any` applies | `any` is used for empty-interface types | Diff |
| GO-20 | Logging via `log/slog`, never `log` | No `fmt.Print*`, `log.Print*`, or `println` in library code; `slog` attributes are key/value pairs | `internal/**` |

## Severity guidance

| Situation | Severity |
|---|---|
| Goroutine that cannot be stopped, or a lock held across I/O | High |
| Error swallowed on a data path | High |
| `errors.Is/As` broken by a custom wrapper | Medium |
| Non-idiomatic helper re-implementing stdlib behaviour | Low |

## Related

- [03-coding-conventions-checklist.md](./03-coding-conventions-checklist.md)
- [04-testing-checklist.md](./04-testing-checklist.md)
- [09a-logging-checklist.md](./09a-logging-checklist.md)
