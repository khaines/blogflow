# 01 — Architecture Checklist

> **Priority**: Standard (see `checklist-map.md` — never blocks on its own)
> **Applies to**: new component directories, `docs/engineering/adr/*`, any PR that changes
> package boundaries or the content/sync pipeline.
> **Grounded in**: `docs/engineering/design/README.md`, `internal/gitops/sync.go`,
> `internal/overlayfs/overlayfs.go`, `cmd/blogflow/main.go`

## How to apply

Walk the items against the changed packages and their neighbours. Architecture findings are
recommendations unless they break an invariant another package depends on. A broken invariant
(e.g. a sync strategy calling into a template engine) escalates to **High**.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| ARCH-01 | The change fits the existing package map | Code lands in `internal/{config,content,theme,overlayfs,gitops,server,search,otel,envfile}` or `cmd/blogflow`; no new top-level package without an ADR or design doc | Import graph of the diff; `ls internal/` |
| ARCH-02 | Layer discipline is preserved | `overlayfs` depends on `io/fs` only, not on `content`/`theme`; `theme` and `content` consume an `fs.FS` and never open disk paths directly | Gateway calls in `internal/theme/theme.go`, `internal/content/scanner.go` |
| ARCH-03 | Sync strategies stay behind one interface | Any new sync mechanism implements `gitops.Strategy` (`Start`/`Stop`/`Name`) and is constructed only in `gitops.NewStrategy` | `internal/gitops/sync.go` |
| ARCH-04 | Reload is a single funnel | Content-affecting changes reach the engine through `ContentReloader` (config → theme → rescan → snapshot publish → cache flush), not through ad-hoc callbacks | `cmd/blogflow/reload.go` |
| ARCH-05 | Configuration is additive, not implicit | New behaviour is reachable from `config.Config` with a YAML key and (where it is a deployment knob) a `BLOGFLOW_*` env override | `internal/config/config.go`, `internal/config/loader.go` |
| ARCH-06 | Zero-external-file operation is preserved | A bare binary with no `content/`, `theme/`, `site.yaml` or git remote still serves the embedded defaults | `defaults/`, `internal/overlayfs.NewFromEmbed` |
| ARCH-07 | Boundaries are named in the PR | The PR (or design doc) states what this component owns and what it delegates; adjacent packages named explicitly | PR body, `docs/engineering/design/<component>.md` §2.2 |
| ARCH-08 | A design doc exists or is deliberately deferred | New components and security-relevant behaviour changes have a design doc under `docs/engineering/design/`; otherwise the PR says why not | `docs/engineering/design/README.md` issue mapping |
| ARCH-09 | Distroless constraints are designed in | No shell-outs, no external `git` binary, no CGO-only dependencies, no runtime downloads | `Dockerfile`, `go.mod` |
| ARCH-10 | Failure modes degrade instead of crashing | Startup continues with embedded defaults when content clone, theme load, or a sync strategy fails (a warning is logged) | `cmd/blogflow/bootstrap.go`, `cmd/blogflow/main.go` sync start block |
| ARCH-11 | Concurrency ownership is declared | Shared mutable state has one owner and documented locking; hot-reloaded state is published atomically (snapshot or `atomic.Pointer`) rather than mutated in place | `internal/server/handlers/deps` snapshot, `atomic.Pointer` in `internal/overlayfs` |
| ARCH-12 | The change does not fork the config model | One `config.Config` shape serves startup, reload and handlers; no parallel structs loaded from the same file | `internal/config/reload.go`, `handlers.Deps.SetConfig` |

## Severity guidance

| Situation | Severity |
|---|---|
| Layer inversion that lets untrusted content reach a trusted package | High |
| Second source of truth for config or content state | High |
| New component with no design doc and security-relevant behaviour | Medium |
| Package placement or naming that differs from the map with no stated reason | Low |

## Related

- Design conventions and template: [`../design/README.md`](../design/README.md), [`../design/000-template.md`](../design/000-template.md)
- Component spec example: [`../design/overlay-filesystem.md`](../design/overlay-filesystem.md)
