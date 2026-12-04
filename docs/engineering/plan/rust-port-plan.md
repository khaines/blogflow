# Rust Port — Execution Plan

> **Status**: Draft — settled, ready for execution
> **Author**: Program Manager (BlogFlow)
> **Reviewers**: Cloud-Native Distributed Systems Architect (technical reviewer)
> **Last Updated**: 2026-12-04
> **Supersedes**: —
> **Superseded by**: —

> **Template opt-out**: this document deliberately opts out of the
> `docs/engineering/design/000-template.md` §1–§10 component template. The
> template governs **component design documents**; this document is a
> **porting workflow** — an execution plan for migrating the existing engine —
> not the design of a new component, so the §1–§10 sections do not apply.
>
> **Issue-mapping omission**: this plan omits the `Issue: #NNN` header line.
> The issue-mapping requirement in [`docs/engineering/design/README.md`](../design/README.md)
> ("Each design document maps to a GitHub issue… recorded in the document
> header (`Issue: #NNN`)") is scoped to design documents under
> `docs/engineering/design/`. This plan lives under `docs/engineering/plan/`,
> is not a design doc, and no issue number exists for it; the omission is
> intentional, not an oversight.

---

## 1 · Purpose and Scope

### 1.1 Purpose

Port the BlogFlow engine from Go to Rust at **full functional parity** with
the existing runtime, delivered as a long-lived `experimental/rust-port`
branch built up through thirteen handoff units. The Go implementation stays in
the tree and green for the entire port; deletion is the final unit.

### 1.2 In Scope

- All nine `internal/` packages: `internal/config`, `internal/content`,
  `internal/theme`, `internal/overlayfs`, `internal/server` (including
  `internal/server/handlers`), `internal/gitops`, `internal/envfile`,
  `internal/search`, `internal/otel`.
- The `cmd/blogflow` CLI, including its `healthcheck` subcommand.
- Metrics, OpenTelemetry wiring, and log request-ID behavior.
- A mirrored Go test suite expressed as Rust tests plus the byte-for-byte
  parity harness.
- `defaults/templates/*.html` stays **unmodified** as the first parity
  corpus; user-supplied themes render through the same engine.

### 1.3 Out of Scope (deferred until after the Rust branch runs)

| Item | Path | Disposition |
|------|------|-------------|
| Helm chart | `deploy/helm/` | Revisited after the Rust branch runs |
| Kubernetes manifests | `examples/k8s/` | Revisited after the Rust branch runs |
| Dockerfile base image | `Dockerfile` (distroless pin) | Revisited after the Rust branch runs |
| CI workflows | `.github/workflows/` | Revisited after the Rust branch runs |
| Docs site | docs site | Revisited after the Rust branch runs |

### 1.4 Package Inventory Authority

The package inventory for the dependency map is taken from the repository
tree (`internal/` on disk), **not** from `CLAUDE.md`'s "Repository Structure"
section, which lists only five `internal/` packages and omits `overlayfs`,
`envfile`, `search`, and `otel`.

---

## 2 · Settled Decisions (A1–A7) — Authoritative, Not Re-Opened

The following decisions are **settled**. They are recorded here so each
session executing a unit has them in hand. None may be re-opened, and none is
restated as open; any unit that believes it has hit a genuine conflict stops
and escalates to the Program Manager instead of amending a decision.

| ID | Settled decision |
|----|------------------|
| A1 | One cargo workspace at the repo root with **eleven crates**: `crates/config`, `crates/content`, `crates/theme`, `crates/overlayfs`, `crates/server` (including `server/handlers`), `crates/gitops`, `crates/envfile`, `crates/search`, `crates/otel`, the `blogflow` CLI crate for `cmd/blogflow` (including the `healthcheck` subcommand), and the `parity` harness crate. The list extends the original seven-package plan because `cmd/blogflow` imports `internal/search` and `internal/otel` directly, and those packages own non-`go_*` metric families (`blogflow_search_*`, OTel exporter wiring) inside the byte-for-byte `/metrics` diff surface. |
| A2 | The unit breakdown is **thirteen units**: one unit per crate plus `rust-workspace-skeleton` and `parity-harness`, ending with the final Go-deletion unit. The runtime template-engine risk and the libgit2 feature-parity risk are handled as risk-register entries plus risk-probe steps inside the relevant units' definitions-of-done — not as extra units. |
| A3 | The parity harness is a **Rust integration-test crate that is a cargo workspace member**, invoked as `cargo test -p parity` from the workspace root. It builds `./bin/blogflow` from the untouched Go tree via `make build`, runs the Rust `cmd/blogflow` equivalent, and diffs rendered pages plus `/metrics`, `/healthz`, `/readyz`, `/feed.xml`. No shell script, cargo alias, `just` entry point, or Makefile hook is added. `parity/testdata/{content,theme,config}` and `parity/golden/` live at the repo root under `parity/`, with harness code inside that same `parity/` crate directory. |
| A4 | Per-unit branch naming is pinned as `rust-port/<unit-slug>` with the kebab-case slugs enumerated in the unit table; every unit merges into the long-lived `experimental/rust-port` branch. No PRs to `main`. |
| A5 | `rust-toolchain.toml` at the workspace root is a named deliverable of the `rust-workspace-skeleton` unit. The MSRV/edition contract is "pinned to current stable at skeleton-unit execution time, MSRV stated in the workspace `Cargo.toml`" — not a hard-coded version string invented from memory. The inability to assert an exact `rust-version` from repo evidence is recorded as a risk (R3). |
| A6 | The plan's header block mirrors `docs/engineering/design/001-full-text-search.md` (Status / Author / Reviewers, with the Cloud-Native Distributed Systems Architect as technical reviewer) but omits the `Issue: #NNN` line, per the issue-mapping scope note at the top of this document. |
| A7 | Units remain **owner-less and schedule-free**: each names only its reviewer persona, its per-unit branch, and the merge into `experimental/rust-port` — no human owners, no start dates, no target completion dates. |

---

## 3 · Target Rust Stack

### 3.1 Workspace layout

A single cargo workspace at the repository root, with **one crate per
`internal/` package** plus the CLI and parity crates (the eleven members of
A1):

```
Cargo.toml                      # workspace root; MSRV stated here
rust-toolchain.toml             # pinned to current stable at skeleton-unit execution time
crates/
  config/                       # internal/config
  content/                      # internal/content
  theme/                        # internal/theme
  overlayfs/                    # internal/overlayfs
  server/                       # internal/server, including server/handlers
  gitops/                       # internal/gitops
  envfile/                      # internal/envfile
  search/                       # internal/search
  otel/                         # internal/otel
  blogflow/                     # cmd/blogflow, including the healthcheck subcommand
parity/                         # parity harness crate (workspace member)
  src/
  testdata/{content,theme,config}/
  golden/
```

The crate list **extends the original seven-package plan**: `cmd/blogflow`
imports `internal/search` and `internal/otel` directly (`internal/search` in
`cmd/blogflow/reload.go`, `internal/otel` in `cmd/blogflow/main.go`), and
those packages own non-`go_*` metric families — `blogflow_search_*` and the
OTel exporter wiring — that sit inside the byte-for-byte `/metrics` diff
surface. They must therefore be first-class crates, not folded into `server`.

### 3.2 Toolchain contract

- `rust-toolchain.toml` at the workspace root is a **named deliverable** of
  the `rust-workspace-skeleton` unit.
- The toolchain is pinned to **current stable at skeleton-unit execution
  time**; the MSRV is stated in the workspace `Cargo.toml` (`rust-version`).
  No hard-coded version string is asserted in this plan, because the exact
  `rust-version` cannot be derived from repo evidence (see risk R3).

### 3.3 Component choices

| Go component | Rust choice | Notes |
|--------------|-------------|-------|
| `net/http` + `chi` routes/middleware | **tokio + axum** | Route registration order and middleware chain mirrored in `crates/server` |
| goldmark Markdown pipeline | **comrak** | GFM features exercised by the content corpus must map 1:1 |
| YAML front matter parsing | **gray_matter** | Byte-parity of parsed front-matter fields against Go's parser |
| `html/template` rendering | **Runtime Go-template-syntax engine in the theme crate** | See §3.4 amendment |
| 404/error page output | **Askama** (compile-time-shaped output only) | Restricted to fixed, compile-time-shaped output such as the 404/error page |
| Chroma syntax highlighting | **syntect** | Must emit the same CSS classes Chroma emits, so `defaults/static/` CSS is unchanged |
| `slog` / `tracing` | **tracing + tracing-opentelemetry + tracing-subscriber** | Log request-ID behavior preserved |
| go-git (poll / sidecar git ops) | **git2** (libgit2 bindings) | Feature parity is risk R2; probe step in the `crates-gitops` DoD |
| Prometheus client | `prometheus` crate | `/metrics` exposition parity governed by §6 and risks R1 |

### 3.4 Amendment: runtime Go-template-syntax engine, not Askama

The theme rendering path is a **runtime engine that parses Go
`html/template` syntax from the overlay FS**, not Askama. Askama is
restricted to compile-time-shaped output such as a 404/error page. The
runtime engine must reproduce:

- `html/template`-compatible auto-escaping (HTML, attribute, and URL contexts
  as exercised by the existing templates).
- `{{define}}` / `{{block}}` / `{{template}}` semantics.
- The exact FuncMap surface of `internal/theme/theme.go`:
  `formatDate`, `now`, `lower`, `upper`, `truncate`, `readingTime`,
  `urlize`, `add`, `sub`, `seq`. (This is the authoritative list — **not**
  the `markdownify` / `safeHTML` / `dict` / `slice` / `title` list found in
  the front-end engineer persona file.)
- Per-request parse of user theme directories from the overlay FS.
- Execution always starting at `templates/base.html`, matching
  `Clone.ExecuteTemplate(&buf, "templates/base.html", data)` in
  `internal/theme/theme.go`.

### 3.5 First parity corpus

`defaults/templates/*.html` (`base.html`, `post.html`, `list.html`,
`page.html`, `search.html`, `404.html`, plus `partials/`) stays
**unmodified** and is the first parity corpus for the Rust theme engine.

---

## 4 · Execution Ground Rules

1. **Go stays in the tree alongside the cargo workspace throughout every
   unit.** `internal/*` and `cmd/blogflow` remain untouched; Go deletion is
   deferred to the final unit, after the Rust branch runs.
2. **`make test` (`go test -v -count=1 -race ./...`) stays green as the
   parity oracle** at every unit boundary. A red Go suite invalidates the
   unit in flight.
3. **Parity is byte-for-byte against Go golden output.** Any deviation is
   listed explicitly in the plan and reviewed, never silently excluded. Go
   runtime metric names carry `go_*` prefixes, so `/metrics` diffs are
   restricted to the non-runtime (all other) metric families.
4. **Each unit runs in its own git worktree and branch** named
   `rust-port/<unit-slug>`, is reviewed by its named reviewer persona, and is
   then **merged into the long-lived `experimental/rust-port` branch**. No
   PRs to `main`.
5. **Every non-`go_*` metric family must match byte-for-byte** against
   captured Go golden output, including HELP/TYPE lines, sample ordering,
   label escaping, `r.Pattern` label values (as read in
   `internal/server/metrics.go`), and the twelve pre-registered zero-value
   `blogflow_webhook_requests_total{outcome}` series (`ok`,
   `forbidden_ip`, `missing_signature`, `invalid_signature`, `body_too_large`,
   `body_read_error`, `failure_budget_exceeded`,
   `verified_budget_exceeded`, `event_rejected`, `invalid_payload`,
   `branch_skipped`, `reload_failed`) so the series exist from startup.
6. **No new persona files and no new `.github/agents/` or `.claude/agents/`
   wrappers.** Unit reviewers are existing roster personas; the Program
   Manager records the merge into `experimental/rust-port`.
7. **No shell script, cargo alias, `just` entry point, or Makefile hook** is
   added for the parity harness — it is a cargo workspace member invoked as
   `cargo test -p parity`.

---

## 5 · Dependency Map

Crate dependencies derived from the Go import graph (non-test imports):

```mermaid
graph TD
    subgraph leaf ["Leaves"]
        ENVFILE[crates/envfile]
        OVERLAYFS[crates/overlayfs]
        OTEL[crates/otel]
    end
    subgraph core ["Core"]
        CONFIG[crates/config]
        CONTENT[crates/content]
        SEARCH[crates/search]
        THEME[crates/theme]
        GITOPS[crates/gitops]
    end
    subgraph app ["Application"]
        SERVER[crates/server incl. handlers]
        CLI[blogflow CLI crate]
        PARITY[parity harness crate]
    end

    ENVFILE --> CONFIG
    CONFIG --> CONTENT
    CONTENT --> SEARCH
    CONTENT --> THEME
    OVERLAYFS --> THEME
    CONFIG --> GITOPS
    ENVFILE --> GITOPS
    CONFIG --> SERVER
    CONTENT --> SERVER
    SEARCH --> SERVER
    THEME --> SERVER
    OTEL --> CLI
    SERVER --> CLI
    SEARCH --> CLI
    GITOPS --> CLI
    CONFIG --> CLI
    CONTENT --> CLI
    OVERLAYFS --> CLI
    THEME --> CLI
    CLI --> PARITY
    SERVER --> PARITY
```

| Crate | Depends on (crates) | Go source of truth |
|-------|--------------------|--------------------|
| `crates/envfile` | — | `internal/envfile/` |
| `crates/config` | envfile | `internal/config/` |
| `crates/overlayfs` | — | `internal/overlayfs/` |
| `crates/content` | config | `internal/content/` |
| `crates/search` | config, content | `internal/search/` |
| `crates/otel` | — | `internal/otel/` |
| `crates/theme` | content, overlayfs | `internal/theme/` |
| `crates/gitops` | config, envfile | `internal/gitops/` |
| `crates/server` | config, content, search, theme (handlers folded in) | `internal/server/`, `internal/server/handlers/` |
| `blogflow` (CLI) | config, content, theme, overlayfs, gitops, server, search, otel | `cmd/blogflow/` |
| `parity` | server (golden capture/diff surfaces) | all of the above, via black-box diffing |

---

## 6 · Parity Harness Design

The parity harness is a **Rust integration-test crate that is a cargo
workspace member** at `parity/`, driven as:

```sh
cargo test -p parity
```

- It builds `./bin/blogflow` from the **untouched Go tree** via `make build`.
- It runs the Rust `cmd/blogflow` equivalent binary.
- It diffs **rendered pages** plus the operational surfaces **`/metrics`,
  `/healthz`, `/readyz`, `/feed.xml`** against captured goldens in
  `parity/golden/`.
- Fixtures live at repo-root paths under `parity/`:
  `parity/testdata/content/`, `parity/testdata/theme/`,
  `parity/testdata/config/`, and `parity/golden/` — with the harness code
  itself inside that same `parity/` crate directory.
- **No shell script, cargo alias, `just` entry point, or Makefile hook is
  added.** The single invocation is `cargo test -p parity` from the workspace
  root.
- `/metrics` diffs are restricted to non-`go_*` metric families (Go runtime
  metrics carry `go_*` prefixes and vary run-to-run). Every other family
  must match **byte-for-byte**, including HELP/TYPE lines, sample ordering,
  label escaping, `r.Pattern` label values, and the twelve pre-registered
  zero-value `blogflow_webhook_requests_total{outcome}` series.
- The first parity corpus is the unmodified `defaults/templates/*.html`
  theme plus the sample content; deviations are listed explicitly and
  reviewed — never pre-declared as exclusions.

---

## 7 · Unit Breakdown

Thirteen handoff units. Each is a **handoff point for a fresh session**: the
handoff prompt for the next session names the unit, its branch, and its
reviewer. Units are owner-less and schedule-free — no human owners, no start
dates, no target completion dates (A7). Every unit merges into the
long-lived `experimental/rust-port` branch; no PRs to `main` (A4).

| # | Unit | Branch | Crate(s) | Reviewer persona | Depends on |
|---|------|--------|----------|------------------|------------|
| 1 | rust-workspace-skeleton | `rust-port/rust-workspace-skeleton` | workspace root, `rust-toolchain.toml` | Cloud-Native Distributed Systems Architect | — |
| 2 | crate-envfile | `rust-port/crate-envfile` | `crates/envfile` | Cloud-Native Systems Engineer | 1 |
| 3 | crate-config | `rust-port/crate-config` | `crates/config` | Cloud-Native Systems Engineer | 1, 2 |
| 4 | crate-overlayfs | `rust-port/crate-overlayfs` | `crates/overlayfs` | Cloud-Native Systems Engineer | 1 |
| 5 | crate-content | `rust-port/crate-content` | `crates/content` | Cloud-Native Systems Engineer | 1, 3 |
| 6 | crate-search | `rust-port/crate-search` | `crates/search` | Cloud-Native Systems Engineer | 1, 3, 5 |
| 7 | crate-otel | `rust-port/crate-otel` | `crates/otel` | Cloud-Native Systems Engineer | 1 |
| 8 | crate-theme | `rust-port/crate-theme` | `crates/theme` | Cloud-Native Systems Engineer | 1, 4, 5 |
| 9 | crate-gitops | `rust-port/crate-gitops` | `crates/gitops` | Cloud-Native Security SME (webhook/HMAC paths) | 1, 2, 3 |
| 10 | crate-server | `rust-port/crate-server` | `crates/server` (incl. handlers) | Cloud-Native Systems Engineer | 1, 3, 5, 6, 8 |
| 11 | cli-blogflow | `rust-port/cli-blogflow` | `blogflow` CLI crate | Cloud-Native Systems Engineer | 1–10 |
| 12 | parity-harness | `rust-port/parity-harness` | `parity` crate | Cloud-Native Distributed Systems Architect | 1–11 |
| 13 | go-deletion | `rust-port/go-deletion` | Go source removal | Cloud-Native Systems Engineer | 1–12 |

The runtime template-engine risk and the libgit2 feature-parity risk are
**not** extra units (A2); they are risk-register entries (R2, R4) with
risk-probe steps embedded in the definitions-of-done of `crate-theme` and
`crate-gitops` respectively.

### Port execution flow

```mermaid
graph LR
    S[rust-workspace-skeleton] --> C[crates envfile→config→overlayfs→content→search→otel→theme→gitops→server]
    C --> CLI[cli-blogflow]
    CLI --> P[parity-harness: cargo test -p parity]
    P --> D[go-deletion]
    C -. each unit: worktree on rust-port/unit-slug.
    C -. persona review.
    C -. merge into experimental/rust-port.
```

---

## 8 · Per-Unit Definitions-of-Done

Every unit's DoD records its exact branch and the merge into
`experimental/rust-port`. No unit DoD names a human owner or a date.

### 8.1 rust-workspace-skeleton — branch `rust-port/rust-workspace-skeleton`

- Cargo workspace at the repo root with the eleven members of A1 declared in
  the workspace `Cargo.toml`.
- **`rust-toolchain.toml` at the workspace root** — named deliverable —
  pinned to current stable at execution time; MSRV (`rust-version`) stated in
  the workspace `Cargo.toml` per the §3.2 contract.
- Placeholder crate roots so `cargo build` succeeds with zero members
  carrying implementation.
- Reviewer: **Cloud-Native Distributed Systems Architect**; the Program
  Manager records the merge into `experimental/rust-port`.
- Merged into `experimental/rust-port` from branch
  `rust-port/rust-workspace-skeleton`. Go tree untouched; `make test` green.

### 8.2 crate-envfile — branch `rust-port/crate-envfile`

- `crates/envfile` mirrors `internal/envfile/envfile.go` behavior, with the
  Go package's tests mirrored as Rust unit tests.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-envfile`.
- Go tree untouched; `make test` green.

### 8.3 crate-config — branch `rust-port/crate-config`

- `crates/config` mirrors `internal/config/` (YAML loading + embedded
  defaults), including its envfile integration.
- Mirrored Go test suite for every `internal/config/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-config`.
- Go tree untouched; `make test` green.

### 8.4 crate-overlayfs — branch `rust-port/crate-overlayfs`

- `crates/overlayfs` mirrors `internal/overlayfs/`: overlay precedence,
  symlink-escape guards, max-read-size limits, negcache LRU, and overlay
  metrics.
- Mirrored Go test suite for every `internal/overlayfs/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-overlayfs`.
- Go tree untouched; `make test` green.

### 8.5 crate-content — branch `rust-port/crate-content`

- `crates/content` mirrors `internal/content/`: scanning, front-matter
  parsing, Markdown rendering, indexing, caching — with comrak + gray_matter
  wired per §3.3.
- Mirrored Go test suite for every `internal/content/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-content`.
- Go tree untouched; `make test` green.

### 8.6 crate-search — branch `rust-port/crate-search`

- `crates/search` mirrors `internal/search/`: tokenizer, index, excerpt
  generation, Unicode-aware matching, and the `blogflow_search_*` metric
  families (all ten `Name:` values in `internal/search/metrics.go`).
- Mirrored Go test suite for every `internal/search/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-search`.
- Go tree untouched; `make test` green.

### 8.7 crate-otel — branch `rust-port/crate-otel`

- `crates/otel` mirrors `internal/otel/`: OTel exporter wiring and slog→
  tracing bridge semantics, including the request-ID propagation the CLI
  relies on.
- Mirrored Go test suite for every `internal/otel/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-otel`.
- Go tree untouched; `make test` green.

### 8.8 crate-theme — branch `rust-port/crate-theme`

- `crates/theme` implements the **runtime Go-template-syntax engine** per
  §3.4: `html/template`-compatible auto-escaping,
  `{{define}}`/`{{block}}`/`{{template}}` semantics, per-request parse of
  user theme dirs from the overlay FS, execution always starting at
  `templates/base.html`, and the exact FuncMap surface `formatDate`, `now`,
  `lower`, `upper`, `truncate`, `readingTime`, `urlize`, `add`, `sub`, `seq`
  from `internal/theme/theme.go`.
- **Risk probe (R4)**: before sign-off, a probe step renders the
  unmodified `defaults/templates/*.html` corpus through the engine and
  byte-diffs against Go-rendered output for the sample content; any
  divergence is logged for the deviation list, not silently fixed elsewhere.
- Mirrored Go test suite for every `internal/theme/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-theme`.
- Go tree untouched; `make test` green.

### 8.9 crate-gitops — branch `rust-port/crate-gitops`

- `crates/gitops` mirrors `internal/gitops/`: auth, poll, pull, sidecar,
  sync, watcher, rate limiter, secret redaction, webhook IP allowlist, and
  the webhook metrics with all twelve pre-registered zero-value
  `blogflow_webhook_requests_total{outcome}` series.
- **Risk probe (R2)**: a feature-parity probe enumerates the go-git
  operations used by `internal/gitops/` and verifies each has a `git2`
  (libgit2) equivalent or an explicit, reviewed deviation entry; SSH/PAT/App
  auth paths are probed against the same operations the Go code exercises.
- Mirrored Go test suite for every `internal/gitops/*_test.go`.
- Reviewer: **Cloud-Native Security SME** for the webhook/HMAC paths (HMAC-
  SHA256 validation with constant-time comparison, IP allowlist, rate
  limiting, redaction); merge recorded by the Program Manager into
  `experimental/rust-port` from `rust-port/crate-gitops`.
- Go tree untouched; `make test` green.

### 8.10 crate-server — branch `rust-port/crate-server`

- `crates/server` mirrors `internal/server/` **including
  `internal/server/handlers/`** on tokio + axum: route registration order
  (`GET /metrics`, `GET /healthz`, `GET /readyz`, `GET /readyz/content` on
  the ops mux; `GET /feed.xml`; conditional `GET /search`), middleware chain
  (request-ID, client-IP handling, CSP), template cache behavior, and the
  `httpRequests*` metric families.
- Mirrored Go test suite for every `internal/server/*_test.go` and
  `internal/server/handlers/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/crate-server`.
- Go tree untouched; `make test` green.

### 8.11 cli-blogflow — branch `rust-port/cli-blogflow`

- The `blogflow` CLI crate mirrors `cmd/blogflow/`: bootstrap, reload (with
  search index rebuild), version, and the `healthcheck` subcommand.
- Mirrored Go test suite for every `cmd/blogflow/*_test.go`.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/cli-blogflow`.
- Go tree untouched; `make test` green.

### 8.12 parity-harness — branch `rust-port/parity-harness`

- `parity/` crate is a workspace member invoked as `cargo test -p parity`
  from the workspace root; no shell script, cargo alias, `just` entry point,
  or Makefile hook exists.
- Harness builds `./bin/blogflow` from the untouched Go tree via
  `make build`, runs the Rust CLI equivalent, and diffs rendered pages plus
  `/metrics`, `/healthz`, `/readyz`, `/feed.xml` against `parity/golden/`.
- Fixtures at repo-root `parity/testdata/{content,theme,config}` and
  `parity/golden/`; first corpus is the unmodified `defaults/templates/*.html`
  theme.
- **Probe step — "capture and pin `/metrics` from the Go build"**: before
  sign-off, capture `/metrics` from the Go `make build` binary, pin it under
  `parity/golden/`, and confirm the Rust output matches **byte-for-byte**
  for every non-`go_*` family — including HELP/TYPE lines, sample ordering,
  label escaping, `r.Pattern` label values, and the twelve pre-registered
  zero-value `blogflow_webhook_requests_total{outcome}` series. Any
  divergence caused by `promhttp.Handler()` exposition behavior (risk R1) is
  recorded in the deviation list and reviewed — no further exclusions are
  pre-declared.
- Reviewer: **Cloud-Native Distributed Systems Architect**; merge recorded
  by the Program Manager into `experimental/rust-port` from
  `rust-port/parity-harness`.
- Go tree untouched; `make test` green.

### 8.13 go-deletion — branch `rust-port/go-deletion`

- Prerequisite gate: the full Rust branch must have **run** — `cargo test -p
  parity` green against the running `experimental/rust-port` state — before
  any Go source is deleted.
- Deletes `internal/*`, `cmd/blogflow`, and Go build glue from the Rust
  branch only; the out-of-scope items of §1.3 (Helm chart, K8s manifests,
  Dockerfile base image, CI workflows, docs site) are revisited after the
  Rust branch runs, not in this unit.
- Reviewer: **Cloud-Native Systems Engineer**; merge recorded by the Program
  Manager into `experimental/rust-port` from `rust-port/go-deletion`.
- This is the **only** unit in which Go leaves the tree; on every prior
  branch, `internal/*` and `cmd/blogflow` remain untouched and `make test`
  stays green as the parity oracle.

---

## 9 · Risk Register

| ID | Risk | Likelihood | Impact | Mitigation / probe |
|----|------|------------|--------|--------------------|
| R1 | `promhttp.Handler()` exposition behavior — ordering, label escaping, and `r.Pattern` label values — is unverified and may not have a byte-identical Rust equivalent, breaking the byte-for-byte `/metrics` diff | Medium | High — blocks `parity-harness` sign-off | Deviation risk explicitly recorded (not pre-declared as an exclusion); "capture and pin `/metrics` from the Go build" probe in the `parity-harness` DoD (§8.12); divergences go to the reviewed deviation list |
| R2 | `git2` (libgit2) feature parity for go-git operations used by `internal/gitops/` (auth modes, poll, pull, sidecar sync) may be incomplete or behave differently | Medium | High — blocks `crate-gitops` sign-off | Feature-parity probe enumerated in the `crate-gitops` DoD (§8.9); explicit reviewed deviation entries for any gap |
| R3 | The exact Rust `rust-version` cannot be asserted from repo evidence; only the contract "current stable at skeleton-unit execution time" is available | High | Low — a documentation/precision gap | `rust-toolchain.toml` and workspace `Cargo.toml` MSRV pinned at `rust-workspace-skeleton` execution time (§3.2, A5); no version string invented in this plan |
| R4 | Runtime Go-template-syntax engine fidelity — `html/template` auto-escaping, `{{block}}`/`{{define}}`/`{{template}}` semantics, per-request parse, and the ten-function FuncMap — is the largest single build | Medium | High — blocks `crate-theme` sign-off | Risk probe rendering the unmodified `defaults/templates/*.html` corpus with byte-diff in the `crate-theme` DoD (§8.8) |
| R5 | Markdown/highlighting fidelity — comrak vs goldmark output and syntect vs Chroma CSS classes — may diverge at byte level on the content corpus | Medium | Medium — feeds the deviation list | Byte-diff of rendered pages in the parity harness; deviations listed explicitly and reviewed (§6) |

---

## 10 · Decision Log

| # | Decision | Status | Notes |
|---|----------|--------|-------|
| A1 | Eleven-crate cargo workspace; plan extends the seven-package list because `cmd/blogflow` imports `internal/search` and `internal/otel` directly and they own non-`go_*` metric families in the `/metrics` diff surface | **Settled — do not re-open** | §2, §3.1 |
| A2 | Thirteen units: one per crate plus `rust-workspace-skeleton` and `parity-harness`, ending with Go deletion; template-engine and libgit2 risks are register entries + DoD probes, not units | **Settled — do not re-open** | §2, §7, §9 |
| A3 | Parity harness is a Rust integration-test workspace member driven as `cargo test -p parity`; no shell script, cargo alias, `just` entry point, or Makefile hook; fixtures and goldens under repo-root `parity/` | **Settled — do not re-open** | §2, §6 |
| A4 | Branch naming `rust-port/<unit-slug>` with kebab-case slugs; merge into long-lived `experimental/rust-port`; no PRs to `main` | **Settled — do not re-open** | §2, §7 |
| A5 | `rust-toolchain.toml` is a `rust-workspace-skeleton` deliverable; MSRV contract is current stable at execution time, stated in workspace `Cargo.toml`; no hard-coded version string | **Settled — do not re-open** | §2, §3.2; precision gap tracked as R3 |
| A6 | Header block mirrors `001-full-text-search.md` minus the `Issue: #NNN` line; §1–§10 template opt-out because this is a porting workflow, not a component design | **Settled — do not re-open** | Header note |
| A7 | Units are owner-less and schedule-free: reviewer persona, branch, and merge target only | **Settled — do not re-open** | §2, §7, §8 |
| — | `/metrics` parity: byte-for-byte against captured Go golden output for every non-`go_*` family, including HELP/TYPE lines, sample ordering, label escaping, `r.Pattern` label values, and the twelve pre-registered zero-value `blogflow_webhook_requests_total{outcome}` series; **no deviations are pre-declared** — the unverified `promhttp.Handler()` exposition-ordering / label-escaping / `r.Pattern` behavior is tracked as deviation risk R1 until the `parity-harness` capture-and-pin probe measures it | Tracked | §4 rule 5, §6, §8.12, R1 |
| — | Template rendering path amended to a runtime Go-template-syntax engine in `crates/theme`; Askama restricted to compile-time-shaped output such as the 404/error page | Settled | §3.4, spec-level amendment |

No decision above is restated as open. Escalation path for a unit that
believes it must conflict with A1–A7: stop and raise it to the Program
Manager; do not amend the plan unilaterally.