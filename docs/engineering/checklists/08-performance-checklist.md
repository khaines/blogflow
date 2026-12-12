# 08 — Performance Checklist

> **Priority**: Standard
> **Applies to**: hot-path code (`internal/theme`, `internal/content`, `internal/overlayfs`,
> `internal/search`, `internal/server`), anything on the request path, and any PR claiming a
> performance win.
> **Grounded in**: `internal/content/cache.go`, `internal/content/scanner_bench_test.go`,
> `internal/overlayfs/overlayfs.go`, `internal/search/index.go`, `internal/config/config.go`

## How to apply

BlogFlow's performance story is **bounded work per request**: render once, cache, keep the
overlay hot, and cap every structure. A PR that adds unbounded work to a request path is a
finding even if it is fast in the benchmark. Numbers must come from a benchmark, not a guess.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| PERF-01 | No work added per request that could be per reload | Parsing, indexing, and template compilation happen on reload/startup, not per HTTP request | `cmd/blogflow/reload.go`, `internal/theme/theme.go` |
| PERF-02 | Render results are cached when caching is enabled | Cache key covers everything that affects output (post + config generation); invalidation on reload is complete | `internal/content/cache.go`, `Cache.InvalidateAll` in `reload.go` |
| PERF-03 | Cache growth is bounded | `max_entries` and `ttl` honoured; eviction exists; no map keyed by unbounded user input | `config.CacheConfig`, `internal/content/cache.go` |
| PERF-04 | Indexing is budgeted | Search index respects `max_docs`, `max_tokens`, `max_index_bytes` and reports truncation rather than growing | `config.SearchConfig`, `internal/search/index.go` |
| PERF-05 | Algorithms are not accidentally quadratic | No nested loops over posts, files, or index terms in a request path; no repeated `strings` concatenation in a loop | Diff, `internal/search` |
| PERF-06 | Allocations on the request path are justified | A change that adds a copy of a rendered page or body without need is a finding; `-benchmem` numbers cited when claimed | Benchmarks, `Makefile` |
| PERF-07 | Filesystem hot path stays cheap | Overlay resolution uses the negative cache and layer ordering; no `ReadDir` of large trees per request | `overlayfs.Open`/`ReadFile`, `negCache` |
| PERF-08 | Concurrency contention is bounded | Locks are sharded or scoped where a PR adds shared state on a hot path; lock held across I/O is a fail | `overlayfs` shards, `rateLimiter` |
| PERF-09 | Benchmarks back performance claims | A perf claim cites `go test -bench` output for the touched function, with before/after numbers in the PR | `internal/content/scanner_bench_test.go` |
| PERF-10 | Webhook/reload work is off the request goroutine's critical path | The webhook handler returns without doing the rescan inline where it would exceed the sender's timeout, or the rescan cost is stated | `webhook.go` reloader call, `cmd/blogflow/reload.go` |
| PERF-11 | Startup cost is bounded | Clone has a deadline; scanning is O(files); no unbounded preloading at boot | `bootstrapContent` 2-minute context, `scanner.Scan` |
| PERF-12 | Resource limits in the deployment match the change | Container memory/CPU requests and limits still make sense; the image-size check in CI still passes | `deploy/**`, `Dockerfile`, `ci.yml` size check |

## Severity guidance

| Situation | Severity |
|---|---|
| Unbounded loop or allocation reachable from a request | High |
| Cache/index cap removed or bypassed | High |
| Per-request work that belongs in the reload path | Medium |
| Optimisation with no measurement | Low |

## Related

- [02-microservice-implementation-checklist.md](./02-microservice-implementation-checklist.md)
- [09b-metrics-checklist.md](./09b-metrics-checklist.md)
- [10-runtime-environment-checklist.md](./10-runtime-environment-checklist.md)
