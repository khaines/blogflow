# 04 — Testing Checklist

> **Priority**: High
> **Applies to**: every PR with functional code changes; `*_test.go`; integration tests.
> **Grounded in**: `.github/workflows/ci.yml`, `internal/gitops/*_test.go`,
> `internal/overlayfs/symlink_escape_test.go`, `internal/server/clientip_test.go`

## How to apply

The rule of thumb is **every behaviour the PR changes has a test that fails without the
change**. CI runs unit tests with `-race` and a coverage step; a green run with no new test is
not evidence that new behaviour works.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| TST-01 | New behaviour has a failing-first test | The PR adds or extends a `*_test.go` that exercises the new branch; deleting the production change makes it fail | Diff; test names referencing the behaviour |
| TST-02 | Bug fixes come with a regression test | The test reproduces the original bug (asserts the previously wrong result) and is named for the defect | `internal/server/clientip_test.go` (XFF join cases), `internal/gitops/webhook_ip_allowlist_test.go` |
| TST-03 | Security controls are tested by attack case | Each mitigation has a test that attempts the attack (wrong signature, oversized body, traversal, credential-in-URL) and asserts rejection | `internal/gitops/webhook_test.go`, `internal/overlayfs/symlink_escape_test.go`, `internal/gitops/redact_test.go` |
| TST-04 | Tests are deterministic | No sleeps for ordering, no real network, no dependence on wall-clock except injected clocks (`now func() time.Time`) | `internal/gitops/ratelimiter_test.go` |
| TST-05 | Timeout-bounded | `go test -timeout` default is respected; no test relies on a goroutine finishing "eventually" without a deadline | `go test ./...` |
| TST-06 | Race clean | `go test -race ./...` passes; concurrency-touching code has at least one test that exercises the interleaving deterministically (hook or channel) | `negCacheAfterLayerSnapshotHook`, `-race` in `ci.yml` |
| TST-07 | Test doubles are real where it matters | An interface seam is used for the injected dependency (reloader, puller, IP resolver); the rest of the code runs for real | `gitops.PullExecutor` fakes in `poll_test.go` |
| TST-08 | Error paths asserted, not just logged | Tests assert status codes and error identity (`errors.Is`), not only that the log line appeared | `webhook_test.go` status assertions |
| TST-09 | Subtests are named | `t.Run("case", ...)` with a name describing the condition, so CI failures are readable | `webhook_test.go` tables |
| TST-10 | Coverage does not regress | The coverage step in CI passes; a new package or file arrives with tests rather than deferring them | `ci.yml` coverage step |
| TST-11 | Flaky and skippable tests are annotated | `t.Skip` carries a reason and an issue reference; platform-specific tests are guarded by build tags or `runtime.GOOS` checks, not silently skipped | `grep -rn "t.Skip"` |
| TST-12 | Test helpers do not weaken security | A test-only fallback (e.g. blind XFF trust) is unexported, test-only, and documented as unsafe in production | `gitops.remoteIP` deprecation comment |
| TST-13 | Benchmarks exist for hot paths that claim performance | A perf claim in the PR links to a benchmark or a benchmark-shaped test | `internal/content/scanner_bench_test.go` |

## Severity guidance

| Situation | Severity |
|---|---|
| Security mitigation with no attack-case test | High |
| Bug fix with no regression test | High |
| New endpoint/handler with no test at all | High |
| Missing edge-case subtest on otherwise-covered code | Medium |
| Test that only asserts “no panic” | Low |

## Related

- [04a-unit-testing-checklist.md](./04a-unit-testing-checklist.md)
- [04b-integration-testing-checklist.md](./04b-integration-testing-checklist.md)
- [05-security-checklist.md](./05-security-checklist.md)
