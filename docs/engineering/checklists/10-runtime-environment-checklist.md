# 10 — Runtime Environment Checklist

> **Priority**: Standard
> **Applies to**: `Dockerfile*`, `docker-compose*`, `deploy/**` (Helm, Bicep),
> `.github/workflows/*` (secret/permission surface), and any change to ports, probes,
> volumes or startup.
> **Grounded in**: `Dockerfile`, `deploy/helm/blogflow/templates/deployment.yaml`,
> `deploy/azure/modules/*.bicep`, `internal/server/server.go`,
> `cmd/blogflow/healthcheck.go`, `docs/container-security.md`

## How to apply

BlogFlow ships as a single distroless binary at < 25 MB, running non-root (UID 65532) with a
read-only root filesystem. Any PR that changes how it is packaged, started, probed or exposed
must keep those properties true, and must keep the zero-configuration default working.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| RUN-01 | Image stays distroless and non-root | `gcr.io/distroless/static-debian12:nonroot`, `USER nonroot:nonroot`, no shell, no package manager | `Dockerfile` |
| RUN-02 | Images are pinned by digest | Builder and runtime images pinned by `@sha256:`; bumping a digest states why | `Dockerfile`, `deploy/` |
| RUN-03 | Static build | `CGO_ENABLED=0`, `-trimpath`, `-ldflags="-s -w"`; no runtime CGO dependency | `Dockerfile` |
| RUN-04 | Image size budget respected | CI's size check passes (hard limit 50 MB, warning above 20 MB); the documented target of under 25 MB is not regressed by the change | `ci.yml` "Check image size" |
| RUN-05 | Container runs with a read-only root FS | The Helm/Azure manifest sets `readOnlyRootFilesystem: true` and gives writable `emptyDir` volumes only where the app needs to write (`/data/**`) | `deploy/helm/blogflow/templates/deployment.yaml` |
| RUN-06 | Capabilities are dropped | `drop: [ALL]`, `allowPrivilegeEscalation: false`, `runAsNonRoot: true` | Helm deployment securityContext |
| RUN-07 | Probes point at the right place | Liveness/readiness use the built-in `healthcheck` subcommand or HTTP probes against the port that actually serves them; when `server.private_health` is set, probes target the ops port | `cmd/blogflow/healthcheck.go`, `server.EffectiveOpsPort` |
| RUN-08 | Ports are declared and documented | New listener or port change is reflected in `EXPOSE`, compose, Helm `service`, probes, and docs | `Dockerfile`, `docker-compose.yml`, `deploy/**` |
| RUN-09 | No secrets in manifests or images | Secrets come from `Secret`/env at runtime; Helm uses an existing-secret reference; nothing baked into layers | `deploy/helm/blogflow/templates/secret.yaml`, `Dockerfile` |
| RUN-10 | Resource requests/limits are set | CPU/memory requests and limits defined and consistent with the workload (scan + index on reload) | Helm `values.yaml`, Bicep module |
| RUN-11 | Graceful shutdown honoured | Default termination grace period covers SIGTERM → in-flight drain; `Stop(ctx)` deadlines are within it | `cmd/blogflow/main.go` shutdown block |
| RUN-12 | Writable paths are explicit | Only content/theme/config/data mounts are writable, and each is documented with its purpose | Helm volumes, `docker-compose.yml` |
| RUN-13 | Zero-config start still works | `docker run <image>` with no mounts serves embedded defaults | `ci.yml` smoke test |
| RUN-14 | Manifests are validated in CI | `helm lint`, `helm template` render, and `kubeconform` pass | `ci.yml` `helm-lint`, `k8s-lint` |
| RUN-15 | Workflow runtimes are least-privilege | Job `permissions` minimal; secrets referenced explicitly; no `pull_request_target` with checkout of untrusted code | `.github/workflows/*` |

## Severity guidance

| Situation | Severity |
|---|---|
| Root user, capability added, or writable root FS reintroduced | High |
| Secret in an image layer or a manifest | Critical |
| Probe pointed at a disabled endpoint (crash-loop on deploy) | High |
| Unpinned image digest | Medium |
| Missing resource limits | Medium |

## Related

- [`docs/engineering/container-security.md`](../container-security.md)
- [13-infrastructure-as-code-checklist.md](./13-infrastructure-as-code-checklist.md)
- [04b-integration-testing-checklist.md](./04b-integration-testing-checklist.md)
