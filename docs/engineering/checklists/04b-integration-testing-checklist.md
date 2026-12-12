# 04b — Integration Testing Checklist

> **Priority**: High
> **Applies to**: changes to startup/wiring (`cmd/blogflow/`), git operations, container
> behaviour, and anything that only fails when the real binary runs.
> **Grounded in**: `scripts/e2e-test.sh`, `docker-compose.yml`, `.github/workflows/ci.yml`
> (`docker` smoke test and `e2e` jobs), `cmd/blogflow/bootstrap.go`

## Current integration surfaces

BlogFlow has **no `test/integration/**` directory and no `*_integration_test.go` files**.
Integration coverage today runs as two CI jobs against the real container:

| Surface | Where | What it proves |
|---|---|---|
| Container smoke test | `ci.yml` `docker` job (`make smoke-test`) | The image starts, binds, and serves `/healthz`, `/`, `/feed.xml`, `/metrics`, and a 404 |
| End-to-end suite | `ci.yml` `e2e` job (`make e2e`, `scripts/e2e-test.sh`) | Every public endpoint over Docker Compose, including status and body assertions |
| In-process wiring tests | `cmd/blogflow/*_test.go` | Reload funnel ordering, bootstrap failure tolerance |

A PR that changes integration behaviour should extend one of these rather than adding a new
mechanism.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| IT-01 | The right surface is extended | Startup/wiring changes extend `scripts/e2e-test.sh` or the smoke test; package logic stays in unit tests | Diff |
| IT-02 | The real binary is exercised | Tests run the built image or the built binary, not a handler assembled by hand | `scripts/e2e-test.sh` `BASE_URL` |
| IT-03 | Endpoint contract asserted | New or changed routes get status **and** body/content-type assertions, not status alone | `check_status` / `check_body` in `scripts/e2e-test.sh` |
| IT-04 | Failure is diagnosable | On failure the job prints container logs before exiting non-zero | `docker logs "$CONTAINER"` in the smoke job |
| IT-05 | Teardown is guaranteed | Compose stack is torn down via `trap ... EXIT`, leaving no orphaned containers or volumes | `scripts/e2e-test.sh` cleanup trap |
| IT-06 | Health/readiness still green | `/healthz`, `/readyz`, `/readyz/content` behave as before (or the change is documented) | `ci.yml` docker job, `internal/server/server.go` |
| IT-07 | Cold start without external files still works | The image with no mounted content/theme/config serves embedded defaults | `internal/overlayfs.NewFromEmbed`, `defaults/` |
| IT-08 | Degraded start is covered | Missing/unreachable content repo, bad git auth, or unavailable sync strategy logs a warning and serves defaults instead of exiting | `cmd/blogflow/bootstrap.go`, sync start block in `main.go` |
| IT-09 | Git paths are exercised end-to-end at least once | A change to clone/pull, sparse checkout, or credential handling has a test that runs a real fetch against a local repo or fixture | `internal/gitops/pull_test.go` with local repos |
| IT-10 | Container constraints respected | Test workloads still work as non-root, read-only root FS, on the distroless image | `Dockerfile`, `docker-compose.yml` |
| IT-11 | CI time budget respected | New e2e steps add bounded waits (`--connect-timeout`, `--max-time`), no unbounded `sleep` | `scripts/e2e-test.sh` |
| IT-12 | Timeouts and retries bounded | Waits for container readiness are bounded loops with a non-zero exit on timeout | `ci.yml` smoke job loop |

## Severity guidance

| Situation | Severity |
|---|---|
| Startup path changed with no smoke/e2e coverage | High |
| Credential or clone-path change with no real-fetch test | High |
| New endpoint with only a unit test | Medium |
| Unbounded wait in an integration script | Medium |

## Related

- [04-testing-checklist.md](./04-testing-checklist.md)
- [10-runtime-environment-checklist.md](./10-runtime-environment-checklist.md)
- [13-infrastructure-as-code-checklist.md](./13-infrastructure-as-code-checklist.md)
