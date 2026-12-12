# 04a — Unit Testing Checklist

> **Priority**: High
> **Applies to**: `*_test.go` files.
> **Grounded in**: `internal/gitops/webhook_test.go`, `internal/gitops/ratelimiter_test.go`,
> `internal/server/clientip_test.go`, `internal/overlayfs/symlink_escape_test.go`

## How to apply

Unit tests in BlogFlow are **stdlib only** (`testing`, `net/http/httptest`, `testing/fstest`)
— there is no assertion library and no mocking framework. Tests live in the same package or
in `<pkg>_test`, drive real code through a seam, and assert on observable output.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| UT-01 | Stdlib testing only | No testify, gomock, or new test dependency in `go.mod`; assertions are `if got != want { t.Errorf(...) }` | `go.mod`, diff |
| UT-02 | Table-driven with named cases | A slice of structs with a `name` field plus `t.Run(tt.name, ...)`; the failure message includes the input | `webhook_test.go`, `clientip_test.go` |
| UT-03 | Package choice is deliberate | `package foo` for internal access (helpers, unexported seams), `package foo_test` for contract-level tests; not mixed in one file | File headers |
| UT-04 | HTTP is exercised with `httptest` | `httptest.NewRecorder` / `httptest.NewRequest`; no listener bound in unit tests | `webhook_test.go` |
| UT-05 | Filesystems are in-memory | `testing/fstest.MapFS` or `t.TempDir()`; no fixture files committed for unit tests | `internal/overlayfs/*_test.go` |
| UT-06 | Time is injected | Rate limiting and TTL tests set `rl.now` instead of sleeping | `ratelimiter_test.go` |
| UT-07 | Each rejection reason has a case | Every rejection outcome (missing/malformed/wrong signature, oversized body, disallowed IP, filtered event, wrong branch) is asserted with its status code and metric outcome | `internal/gitops/webhook_test.go`, `webhook_metrics_test.go` |
| UT-08 | Constant-time and ordering guarantees are asserted | The signature-before-filtering guarantee is covered by a test proving an unauthenticated caller learns nothing about allowed events/branches | `internal/gitops/webhook_test.go` |
| UT-09 | Boundary values are covered | Limits are tested at limit-1, limit, limit+1 (`max_body_size`, `max_front_matter_size`, rate-limit window) | `internal/content/frontmatter_test.go` |
| UT-10 | Secrets are absent from test output | Tests that assert redaction check the *absence* of the secret string, including in `%#v`, `String()`, `LogValue()` and error text | `internal/gitops/redact_test.go`, `internal/config/webhook_log_redaction_test.go` |
| UT-11 | Helpers are `t.Helper()` | Shared assertions call `t.Helper()` so failures point at the caller | Test files |
| UT-12 | No cross-test state | No shared package-level mutable fixture; `t.Setenv`/`t.Cleanup` used for env and temp resources | Diff |
| UT-13 | Fuzz/property tests where parsing is involved | A `FuzzXxx` seed corpus exists for parsers that take untrusted bytes (URL parsing, front matter, signature header) or the PR explains why not | `grep -rn "func Fuzz"` |

## Severity guidance

| Situation | Severity |
|---|---|
| Rejection path with no status-code assertion | Medium |
| Test that would pass with the security check removed | High |
| Missing boundary case on a configurable limit | Medium |
| Assertion message without the input value | Low |

## Related

- [04-testing-checklist.md](./04-testing-checklist.md)
- [04b-integration-testing-checklist.md](./04b-integration-testing-checklist.md)
