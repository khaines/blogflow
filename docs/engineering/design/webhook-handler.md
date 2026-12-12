# Webhook Handler & GitOps Puller — Design Document

> **Status**: In Review (documents behaviour that already ships)  
> **Issue**: [#330](https://github.com/khaines/blogflow/issues/330)  
> **Author**: BlogFlow maintainers  
> **Reviewers**: Cloud-Native Distributed Systems Architect, Cloud-Native Security SME, Cloud-Native Site Reliability Engineer  
> **Last Updated**: 2026-12-12  
> **Supersedes**: —  
> **Superseded by**: —

---

## 1 · Overview

### 1.1 What This Component Is

This document specifies BlogFlow's **content synchronisation path**: the HTTP webhook
strategy that turns a git provider's push notification into a content reload, and the GitOps
puller that clones and fetches the content repository. The webhook strategy lives in
`internal/gitops/webhook.go`; the puller lives in `internal/gitops/pull.go` with credential
handling in `internal/gitops/auth.go` and `internal/gitops/redact.go`. Client-IP resolution —
which both the webhook allowlist and the webhook rate limiter depend on — lives in
`internal/server/clientip.go`.

Both components sit on BlogFlow's outermost trust boundary: they are the only places where an
unauthenticated HTTP request and an external git remote, respectively, can change what the
site serves.

### 1.2 Functionality It Provides

- Receives GitHub-style push webhooks at a configurable path and triggers a content reload
  only when the delivery is authentic.
- Verifies authenticity with HMAC-SHA256 over the raw request body using a ≥ 32-byte shared
  secret supplied at runtime.
- Filters deliveries by event type (`allowed_events`) and branch (`branch_filter`) — strictly
  *after* authentication, so an unauthenticated caller cannot probe the configuration.
- Optionally restricts deliveries to source IPs / CIDRs (`allowed_ips`).
- Rate-limits per client IP with **separate budgets** for failed (unauthenticated) requests and
  for signature-verified deliveries.
- Exposes `blogflow_webhook_requests_total{outcome}` with a fixed outcome set so operators can
  see junk traffic even when it is not logged.
- Clones the content repository at startup (bootstrap) and, for the `poll` strategy, fetches it
  periodically with shallow depth and optional sparse checkout.
- Authenticates git with an SSH deploy key or a personal access token, never by putting
  credentials in the URL, and scrubs credentials that older versions persisted to
  `.git/config`.

### 1.3 Why It Is Important

BlogFlow is a git-driven blog engine: the content repository *is* the CMS. A single binary
serves a site whose content changes when a human pushes to git. That gives two hard
requirements this component must satisfy:

1. **Only the authentic sender may trigger a reload.** The webhook endpoint is publicly
   reachable by definition (a SaaS git provider must be able to call it), so its only
   authority is the shared secret. Signature verification therefore cannot be an
   afterthought — it must be the *first* content-dependent decision.
2. **Git credentials must not leak.** A blog operator hands BlogFlow a deploy key or a token
   with read access to a private repository. Those credentials end up in error messages,
   trace attributes, logs and on disk (`.git/config`) unless the code is deliberate about it.

The design prior to this document existed only as scattered implementation comments plus user
documentation. Security changes in this area (three hardening rounds shipped in #237, #252 and
#309) had no governing specification to check against, which is the gap issue #330 records.

### 1.4 Requirements Traceability

This document does not introduce new behaviour; it records behaviour that shipped. The
requirements below are derived from the issues that shaped it, and every one is traceable to
code and to a test.

| Requirement | Source | Priority | Summary |
|-------------|--------|----------|---------|
| SYNC-001 | #330 | P0 | A design document governs webhook authentication, rate-limit budgets and git credential handling |
| SYNC-002 | #237, #252 | P0 | HMAC-SHA256 signature verified with constant-time comparison **before** event/branch filtering |
| SYNC-003 | #252 | P0 | Client IP resolved only through a mandatory resolver; no blind `X-Forwarded-For` trust |
| SYNC-004 | #237 | P0 | `allowed_ips` supports CIDR ranges and compares bare IPs structurally, not by string |
| SYNC-005 | #309 | P0 | Separate per-IP budgets for failed and verified deliveries; bounded rate-limit state |
| SYNC-006 | #309 | P0 | URL-embedded git credentials are removed from the URL, scrubbed from `.git/config`, and redacted from errors, logs and spans |
| SYNC-007 | #309 | P1 | Rejections beyond the failures budget are not logged; every outcome is still counted in a metric |
| SYNC-008 | #237 | P1 | A branch mismatch answers `202 Accepted` with `X-Blogflow-Branch-Skipped`, never a success that implies a reload |
| SYNC-009 | this doc | P2 | Sync strategies are interchangeable behind one interface and selected by `sync.strategy` |

---

## 2 · Logical Architecture

### 2.1 High-Level Architecture

```mermaid
graph TB
    subgraph External["External — untrusted"]
        Github["GitHub push event"]
        Remote["Content git remote"]
    end

    subgraph Engine["BlogFlow process"]
        Mux["HTTP mux<br/>(internal/server)"]
        IPR["ClientIPResolver<br/>(internal/server/clientip.go)"]
        WH["WebhookStrategy<br/>(internal/gitops/webhook.go)"]
        RL["rateLimiter x2<br/>failures, verified"]
        Metrics["blogflow_webhook_requests_total<br/>(webhook_metrics.go)"]
        Factory["NewStrategy factory<br/>(internal/gitops/sync.go)"]
        Puller["Puller<br/>(internal/gitops/pull.go)"]
        Auth["AuthConfig<br/>(internal/gitops/auth.go)"]
        Redact["redact.go<br/>SanitizeURL, redactError"]
        Poll["PollStrategy"]
        Sidecar["SidecarStrategy"]
        Watch["WatchStrategy"]
        Reload["ContentReloader<br/>(cmd/blogflow/reload.go)"]
        Deps["handlers.Deps snapshot"]
        OFS[("Overlay FS<br/>content dir")]
    end

    Github -->|"POST + HMAC"| Mux
    Mux --> WH
    WH --> IPR
    WH --> RL
    WH --> Metrics
    WH -->|"reload"| Reload
    Factory --> WH
    Factory --> Poll
    Factory --> Sidecar
    Factory --> Watch
    Poll --> Puller
    Sidecar -->|"symlink swap"| Reload
    Watch -->|"fsnotify"| Reload
    Puller --> Auth
    Puller --> Redact
    Puller -->|"clone / fetch"| Remote
    Puller --> OFS
    Reload --> OFS
    Reload --> Deps
```

The factory (`gitops.NewStrategy`, `internal/gitops/sync.go`) is the only place a strategy is
constructed. It requires an `IPResolver` for `webhook` and refuses to build one without it.

### 2.2 Component Boundaries & Responsibilities

| Responsibility | Owned by This Component | Owned by |
|----------------|:-----------------------:|----------|
| HTTP entry point and method/path registration for the webhook | ✅ (`server.RegisterRoutes`, `internal/server/server.go`) | — |
| Signature verification, event/branch filtering, IP allowlist, rate limiting | ✅ (`internal/gitops/webhook.go`) | — |
| Client IP derivation from proxies | ❌ | `internal/server/clientip.go` |
| Cloning, fetching, sparse checkout, credential scrubbing | ✅ (`internal/gitops/pull.go`, `redact.go`) | — |
| Credential discovery from env / mounted secret files | ✅ (`internal/gitops/auth.go`) | — |
| Deciding that content changed | ✅ (`CloneOrPull` returns `changed`) | — |
| Re-scanning content, reloading config and theme, publishing snapshot, flushing cache | ❌ | `cmd/blogflow/reload.go` (`ContentReloader`) |
| Parsing markdown, front matter, rendering HTML | ❌ | `internal/content` |
| Serving pages from the overlay filesystem | ❌ | `internal/server`, `internal/overlayfs` |
| Detecting a git-sync sidecar's symlink swap | ✅ (`internal/gitops/sidecar.go`) | — |
| Periodically pulling when webhook delivery reaches only one replica | ✅ (`internal/gitops/poll.go`) | — |
| Local development file watching | ✅ (`internal/gitops/watch.go`) | — |

### 2.3 Data Flow

**Webhook delivery (primary path).** Note the exact sequence: the handler validates, then
calls the reloader. The reloader re-scans the content directory that is already on disk; the
webhook path itself performs **no git operation** (see §2.4 and §9 D-1).

```mermaid
sequenceDiagram
    autonumber
    participant GH as GitHub
    participant Mux as HTTP mux
    participant IPR as ClientIPResolver
    participant WH as WebhookStrategy
    participant RL as rateLimiter
    participant Reload as ContentReloader
    participant Deps as handlers.Deps snapshot

    GH->>Mux: POST /api/webhook (X-Hub-Signature-256, body)
    Mux->>WH: handler (POST only)
    WH->>IPR: ClientIP(r)
    IPR-->>WH: client IP

    alt allowed_ips configured and IP not permitted
        WH->>RL: failures.allow(ip)
        WH-->>GH: 403 forbidden source IP (or 429 if over budget)
    else signature header missing or malformed
        WH->>RL: failures.allow(ip)
        WH-->>GH: 401 (no body read)
    else body exceeds max_body_size
        WH-->>GH: 413
    else HMAC mismatch
        WH->>RL: failures.allow(ip)
        WH-->>GH: 401 invalid signature
    else event not in allowed_events
        WH-->>GH: 403 event type not allowed
    else branch_filter set and ref differs
        WH-->>GH: 202 + X-Blogflow-Branch-Skipped
    else verified budget exhausted
        WH-->>GH: 429
    else verified and would reload
        WH->>RL: verified.allow(ip)
        WH->>Reload: reloader()
        Reload->>Deps: publish new snapshot generation
        WH-->>GH: 200 ok
    end
```

Every one of those branches increments exactly one
`blogflow_webhook_requests_total{outcome}` series (`internal/gitops/webhook_metrics.go`), and
the set is fixed at twelve outcomes so cardinality cannot grow.

**Clone or pull.** `Puller.CloneOrPull` (`internal/gitops/pull.go`) decides between clone and
pull by looking for `destPath/.git`, then either way redacts every error before returning it.

```mermaid
sequenceDiagram
    autonumber
    participant Caller as bootstrap / PollStrategy
    participant P as Puller
    participant G as go-git
    participant D as disk (.git, worktree)
    participant T as OTel tracer

    Caller->>P: CloneOrPull(ctx, repoURL, branch, dest)
    P->>T: start span gitops.CloneOrPull
    P->>P: checkRepoURL (reject ambiguous URLs)
    P->>P: validateSparseDirs (relative, no ..)

    alt .git exists
        P->>T: start span gitops.pull
        P->>D: read HEAD
        P->>P: resolveRemote (split URL userinfo into BasicAuth)
        alt other auth configured
            P->>D: scrub .git/config remotes
        else no other auth
            P->>P: warn once about persisted credentials
        end
        P->>G: FetchContext(depth, NoTags, Force)
        alt fetch error other than already-up-to-date
            P->>D: RemoveAll(dest) and re-clone
        else fetched
            P->>D: hard reset worktree to origin/branch
            P->>D: clean non-sparse paths
            P->>P: changed = HEAD before != HEAD after
        end
    else no .git
        P->>T: start span gitops.clone
        P->>G: PlainCloneContext(depth, single branch, NoTags)
        opt sparse dirs configured
            P->>G: sparse checkout
        end
    end

    P-->>Caller: changed, redactError(err)
```

### 2.4 Data Model / Schema

**Configuration** (`internal/config/config.go`). The webhook secret has no YAML form; it is
supplied only by env var or mounted secret file.

| Field | Type | Default | Constraint | Where enforced |
|-------|------|---------|------------|----------------|
| `sync.strategy` | string | `watch` | one of `watch`, `webhook`, `sidecar`, `poll` | `gitops.NewStrategy` (unknown strategy is an error) |
| `sync.repo` | string | — | empty means "no git bootstrap" | `cmd/blogflow/main.go` |
| `sync.branch` | string | `main` | — | `bootstrapContent` |
| `sync.clone_depth` | int | 1 | `WithCloneDepth` clamps values `< 1` up to 1 | `internal/gitops/pull.go` |
| `sync.sparse_dirs` | []string | — | relative, no `..`, no absolute component | `validateSparseDirs` |
| `sync.poll_interval` | Go duration string (e.g. `5m`) | — | parsed with `time.ParseDuration`; `>= 30s` | `newPollFromConfig`, `gitops.NewPollStrategy` |
| `sync.webhook.path` | string | `/api/webhook` | must start with `/`; must not contain spaces | `NewWebhookStrategy`, `server.RegisterRoutes` |
| `sync.webhook.secret` | string | — | `>= 32` bytes; env/secret file only (`yaml:"-"`) | `NewWebhookStrategy`, `config/loader.go` |
| `sync.webhook.allowed_events` | []string | `["push"]` | non-empty for the webhook strategy; known values only | `config` validation |
| `sync.webhook.allowed_ips` | []string | — | each entry a valid IP or CIDR | `config.validateCIDROrIP` |
| `sync.webhook.branch_filter` | string | `main` | compared against `refs/heads/<filter>` | `buildHandler` |
| `sync.webhook.rate_limit` | int | `10` | 1–100 (requests per minute per IP, per budget) | `config` validation |
| `sync.webhook.max_body_size` | int64 | 0 → 1 MB | 0 or 1 B – 10 MB | `config` validation, `MaxBytesReader` |
| `server.trusted_proxy_cidrs` | []string | — | valid IPs or CIDRs | `config.validateCIDROrIP`, `NewClientIPResolver` |

**Runtime types.**

| Type | File | Purpose |
|------|------|---------|
| `WebhookStrategy` | `webhook.go` | Holds config, reloader, logger, prebuilt handler, IP resolver |
| `webhookLimits` | `webhook.go` | The two independent budgets: `failures`, `verified` |
| `rateLimiter` | `webhook.go` | Per-IP sliding window (1 minute), LRU-evicted, `maxSize` 10 000 clients |
| `IPResolver` | `webhook.go` | One-method interface satisfied by `server.ClientIPResolver` |
| `ClientIPResolver` | `internal/server/clientip.go` | Trusted `*net.IPNet` list; resolves the real client IP |
| `Puller` | `pull.go` | `transport.AuthMethod`, logger, `SparseDirs`, clone `depth`, once-guards for warnings |
| `AuthConfig` / `AuthMethod` | `auth.go` | `none` \| `ssh` \| `token`, with redacting `String()` and `LogValue()` |
| `redactedError` | `redact.go` | Wrapper whose `Error()` strips URL userinfo and whose `Unwrap()` preserves `errors.Is/As` |

### 2.5 API Surface

**HTTP endpoint** — registered in `server.RegisterRoutes` (`internal/server/server.go`) only
when `sync.strategy == "webhook"`:

| Aspect | Value |
|--------|-------|
| Method + path | `POST <sync.webhook.path>` (other methods fall through to the router's 405/normal handling) |
| Required header | `X-Hub-Signature-256: sha256=<64 hex>` |
| Optional headers | `X-GitHub-Event` (required when `allowed_events` is set) |
| Success body | `ok` with `200 OK` after a successful reload |
| Branch skip | `202 Accepted`, body `<ref> (no action)`, header `X-Blogflow-Branch-Skipped: <ref>` (ref truncated to 256 bytes) |
| Errors | `401` missing/malformed/invalid signature · `403` IP not allowed / event not allowed · `400` invalid payload, unreadable body · `413` body too large · `429` rate limit · `500` reload failed · `405` non-POST on direct handler use |

**Go surface.**

```go
// internal/gitops/sync.go
type ContentReloader func() error

type Strategy interface {
    Start(ctx context.Context) error
    Stop(ctx context.Context) error
    Name() string
}

func NewStrategy(cfg *config.SyncConfig, reloader ContentReloader,
    logger *slog.Logger, resolver ...IPResolver) (Strategy, error)

// internal/gitops/webhook.go
type IPResolver interface{ ClientIP(r *http.Request) string }

func NewWebhookStrategy(cfg config.WebhookConfig, reloader ContentReloader,
    logger *slog.Logger, resolver IPResolver) (*WebhookStrategy, error)
func (w *WebhookStrategy) Handler() http.HandlerFunc

// internal/gitops/pull.go
func NewPuller(authCfg *AuthConfig, logger *slog.Logger, opts ...PullerOption) (*Puller, error)
func (p *Puller) CloneOrPull(ctx context.Context, repoURL, branch, destPath string) (changed bool, err error)
func SanitizeURL(raw string) string

// internal/gitops/poll.go
type PullExecutor interface {
    CloneOrPull(ctx context.Context, repoURL, branch, destPath string) (changed bool, err error)
}
func (p *PollStrategy) SetPuller(puller PullExecutor, repoURL, branch, destPath string)
```

### 2.6 Dependencies

| Dependency | Type | Communication | Failure Behaviour |
|------------|------|---------------|-------------------|
| `go-git/v5` | Library | In-process | Clone/pull error returned after redaction; a fetch failure falls back to delete + re-clone; a clone failure at startup is non-fatal (embedded defaults served) |
| `github.com/prometheus/client_golang` | Library | In-process | Fixed-outcome counters registered at init |
| OpenTelemetry | Library | In-process (export optional) | Disabled by default; `otel.Init` returns a no-op shutdown, so instrumentation costs nothing |
| GitHub / git host | External | HTTPS or SSH | Bounded by the 2-minute bootstrap context; fetch failures logged and retried on the next poll tick |
| `internal/config` | Internal | Library call | Invalid config fails startup validation before the strategy is built |
| `internal/server` (`ClientIPResolver`) | Internal | Interface (`IPResolver`) | A nil resolver is a construction error, not a fallback |
| `fsnotify` | Library | In-process | Watcher creation failure disables the strategy with a warning; serving continues |

### 2.7 Content Integrity & Isolation

- **Untrusted input is authenticated before use.** The raw body is read under
  `http.MaxBytesReader` (1 MB default, 10 MB ceiling) and only compared as HMAC input. It is
  never executed, never evaluated as a path, and never rendered. The only payload field that
  is parsed is `ref` (`json.Unmarshal` into a struct with a single `Ref` field), and only when
  `branch_filter` is set, after signature verification.
- **Echoed data is truncated.** The skipped-branch response header and body echo `ref` but
  only the first 256 bytes (`maxEchoedRefLen`).
- **The filesystem boundary belongs to `overlayfs`, not to this component.** The puller writes
  only inside `destPath`, refuses sparse dirs that are absolute or contain `..`, and removes
  everything outside the sparse set except `.git` after a pull. Requests for content are then
  served through the overlay filesystem, which rejects symlink escapes and any `.git`
  component (`internal/overlayfs/overlayfs.go`).
- **Credentials are isolated from the URL, the logs and the span.** `splitHTTPCredentials`
  moves userinfo out of http(s) URLs into `BasicAuth` before go-git sees the URL;
  `redactCredentials`/`redactError` strip userinfo from any error string; sanitized URLs are
  used in log attributes and span attributes (`SanitizeURL`); an *ambiguous* URL — one whose
  credential contains an unescaped `/ ? # @ %` or space — is rejected outright rather than
  echoed (`ambiguousSchemeURL`, `errUnparseableRepoURL`).
- **Persisted credentials are removed when it is safe to remove them.** If another auth method
  is configured, `.git/config` remote URLs are rewritten without userinfo. If no other auth is
  configured, scrubbing is *skipped* because the persisted credential may be the only way to
  fetch; a warning is emitted once instead.

---

## 3 · Functional Test Scenarios

### 3.1 Happy-Path Scenarios

| # | Scenario | Precondition | Action | Expected Result |
|---|----------|--------------|--------|-----------------|
| 1 | Authentic push triggers reload | `allowed_events: [push]`, correct secret | POST with valid HMAC, `ref=refs/heads/main` | `200 ok`; reloader invoked once; `outcome="ok"` |
| 2 | Branch filter skips a non-matching ref | `branch_filter: main` | POST valid HMAC with `ref=refs/heads/dev` | `202`, `X-Blogflow-Branch-Skipped: refs/heads/dev`, no reload; `outcome="branch_skipped"` |
| 3 | Allowed IP permitted | `allowed_ips` contains the client CIDR | POST valid HMAC | `200 ok` |
| 4 | Startup bootstrap clones | `sync.repo` set, empty content dir | Process start | Repo cloned into the content dir before the first scan; info log; serving continues |
| 5 | Poll detects a change | `sync.strategy: poll`, remote advanced | Next tick | `CloneOrPull` returns `changed=true`; reloader invoked; `gitops.changed=true` on the span |
| 6 | Poll detects no change | Remote unchanged | Next tick | `changed=false`; debug log only; no reload |
| 7 | Sidecar symlink swap reloads | `sync.strategy: sidecar` | git-sync swaps the symlink in `/data/content` | Debounced (500 ms) single reload |
| 8 | SSH auth accepted | Key file at `BLOGFLOW_GIT_SSH_KEY`, mode `0600` | Clone a private repo | Clone succeeds; `AuthConfig` logs `method=ssh, ssh_key_path=...` only |

### 3.2 Edge Cases & Error Scenarios

| # | Scenario | Input / Condition | Expected Behaviour |
|---|----------|-------------------|--------------------|
| 1 | Missing signature | No `X-Hub-Signature-256` | `401 missing signature`; body never read; `outcome="missing_signature"` |
| 2 | Malformed signature | `X-Hub-Signature-256: sha256=zz` | `401 invalid signature` before body read; `outcome="invalid_signature"` |
| 3 | Wrong signature | Well-formed header, wrong key | `401`; one bounded body read; `outcome="invalid_signature"` |
| 4 | Oversized body | Body > `max_body_size` | `413 request body too large`; `outcome="body_too_large"` |
| 5 | Disallowed source IP | IP outside `allowed_ips` | `403`; no body read; `outcome="forbidden_ip"` |
| 6 | Event filtered | `X-GitHub-Event: ping` with `allowed_events: [push]` | `403`; `outcome="event_rejected"` |
| 7 | Malformed JSON with `branch_filter` | Non-JSON body, valid HMAC | `400 invalid payload`; `outcome="invalid_payload"` |
| 8 | Junk flood over the failures budget | N+1 bad-signature POSTs from one IP within a minute | First N logged `401`; the rest `429` **not logged**; `outcome="failure_budget_exceeded"` |
| 9 | Junk cannot starve a real delivery | Same IP sends junk then a valid signed push | Valid push still `200` (separate `verified` budget) |
| 10 | Verified budget exhausted | N+1 valid signed pushes from one IP within a minute | Last one `429`; `outcome="verified_budget_exceeded"` |
| 11 | Secret too short | 16-byte secret | `NewWebhookStrategy` errors; startup fails validation |
| 12 | Nil IP resolver | Factory called without a resolver | `NewStrategy` / `NewWebhookStrategy` error; no strategy built |
| 13 | Spoofed `X-Forwarded-For` from an untrusted peer | `RemoteAddr` not in `trusted_proxy_cidrs`, XFF set | XFF ignored; `RemoteAddr` used for allowlist and rate limit |
| 14 | Credential in an unencoded URL | `https://u:p@ss/SECRET@host/x` | `checkRepoURL` rejects with `errUnparseableRepoURL` (secret not echoed) |
| 15 | Fetch failure on a shallow clone | Corrupt or unshallowable shallow state | Logged, `dest` removed, re-cloned; `changed=true` |
| 16 | `.git/config` not writable | Read-only volume, other auth configured | Warning once; pull proceeds with resolved auth |
| 17 | Persisted credentials, no other auth | `.git/config` has userinfo, no token/key | Warning once; credentials **not** scrubbed |
| 18 | Reload failure | Scanner/renderer error during rescan | `500 reload failed`; `outcome="reload_failed"`; previous content still served |

### 3.3 Integration Test Boundaries

| Boundary | Real | Faked | Where |
|---|---|---|---|
| HTTP request/response | `httptest` request + recorder (real handler) | — | `internal/gitops/webhook_test.go` |
| HMAC computation | Real `crypto/hmac` + `sha256` | — | `webhook_test.go` |
| Client IP | Real `server.ClientIPResolver` | Stub resolver in webhook unit tests | `webhook_test.go`, `internal/server/clientip_test.go` |
| Reloader | — | `func() error` counter/hook | `webhook_test.go` |
| Rate-limit clock | — | `rl.now` field | `internal/gitops/ratelimiter_test.go` |
| Git transport | Local repository fixtures / `go-git` in-process | — | `internal/gitops/pull_test.go` |
| Content reload funnel | Real scanner/theme/deps | — | `cmd/blogflow/reload_test.go` |
| Container behaviour | Real image | — | `ci.yml` smoke test, `scripts/e2e-test.sh` |

### 3.4 Acceptance Criteria Mapping

| Acceptance Criterion | Test Scenario(s) | Coverage |
|---|---|---|
| Signature verified before any filtering | §3.2 #2, #3, #6 (with a signature that is checked first) | ✅ Covered by `webhook_test.go` |
| Constant-time comparison | §3.2 #3 | ✅ `hmac.Equal` in `verifySignature` |
| Separate failed vs verified budgets | §3.2 #8, #9, #10 | ✅ Covered by `ratelimiter_test.go`, `webhook_test.go` |
| Bounded rate-limit state | §3.2 #8 | ✅ LRU cap in `rateLimiter` |
| No blind XFF trust | §3.2 #13 | ✅ `clientip_test.go`, `webhook_ip_allowlist_test.go` |
| No credentials in URL, logs, errors, spans | §3.2 #14, §3.1 #8 | ✅ `redact_test.go` (519 lines of cases) |
| Credentials scrubbed only when safe | §3.2 #16, #17 | ✅ `pull_test.go` |
| Non-fatal startup clone failure | §3.2 #15 | ✅ `bootstrap_test.go` |
| Bounded body read | §3.2 #4 | ✅ `webhook_test.go` |

---

## 4 · Performance

### 4.1 Expected Load Profile

Webhook traffic is a git provider's push cadence, not reader traffic: a small blog sees a
handful of deliveries per day, a medium blog a few per hour, a high-traffic blog (many
authors, or CI-driven content) tens per hour. The endpoint must therefore be cheap when idle
and survive a junk flood without spending anything meaningful.

| Profile | Deliveries | Concurrency | Notes |
|---|---|---|---|
| Small blog | < 20/day | 1–2 | Usually one replica |
| Medium blog | ~50–200/day | 2–10 | Multiple replicas behind an ingress; only one receives a given delivery |
| High-traffic / CI-driven | ~1–5/min | 10–50 | Junk traffic likely; per-IP budgets matter |

### 4.2 Latency Targets

| Percentile | Target | Measurement Point |
|---|---|---|
| p50 | ≤ 5 ms | Authenticated delivery → `200 ok` (excluding the reload work, which runs inline) |
| p95 | ≤ 50 ms | Same, with a small content tree |
| p99 | ≤ 2 s | Same, when the reload rescan is included for a few hundred posts |

The webhook handler runs the reload **inline**; the git provider's timeout is the practical
budget. This is acceptable at BlogFlow's content scale (hundreds of posts, single-digit MB) and
is recorded as a design decision in §9 D-2.

### 4.3 Throughput Targets

- Rejection paths: bounded only by CPU for the HMAC of an already-bounded body (≤ 1 MB
  default). Cheap-shape rejections (missing/malformed header) cost no body read at all.
- Successful deliveries: limited by reload cost and by `rate_limit` (default 10/min/IP).
- Git fetch: bounded by clone depth (default 1) and the poll interval floor of 30 s.

### 4.4 Scaling Strategy

Horizontal. Every replica runs the same binary and the same strategies; a webhook delivery
reaches one replica, so other replicas converge through the `poll` strategy or a git-sync
sidecar. The rate-limit state is **per process**, which is a deliberate simplification: the
budget is a junk-traffic brake, not a distributed quota (see §9 D-3).

### 4.5 Resource Budgets

| Resource | Budget per Replica | Notes |
|----------|-------------------|-------|
| CPU | < 100 m steady state | Burst on reload/HMAC |
| Memory | ≤ 64 MiB (container limit), < 25 MB image | Rate-limit map ≤ 10 000 entries; body ≤ 1 MB default, 10 MB max |
| Storage | Ephemeral; content checkout on a writable volume | `.git` is required for pulls; remove it to force re-clone |

### 4.6 Performance Test Plan

- Reload/index cost is measured by `internal/content/scanner_bench_test.go` and the search
  rebuild metrics (`blogflow_search_index_rebuild_peak_bytes`).
- Rejection cost is structurally bounded and asserted by unit tests (no body read before the
  shape check) rather than benchmarked.
- Load testing of a live webhook endpoint is an operator activity; the design does not ship a
  load generator.

---

## 5 · Security

### 5.1 Authentication & Authorization

**Authentication** is HMAC-SHA256 over the raw body (`verifySignature` in
`internal/gitops/webhook.go`) compared with `hmac.Equal` — constant time, no string
comparison. The secret must be at least 32 bytes and can only arrive from
`BLOGFLOW_WEBHOOK_SECRET` or its `_FILE` variant (a mounted secret); the config field carries
the tag `yaml:"-"`, so it can never be set from `site.yaml`.

**Authorization** is config-driven and applied in a strict order that is itself a security
property:

1. IP allowlist (`allowed_ips`, CIDR-aware) — before any body read.
2. Signature header shape — before any body read.
3. Body read under `MaxBytesReader`.
4. HMAC verification.
5. Event allowlist (`allowed_events`) — after verification only.
6. Branch filter (`branch_filter`) — after verification only.
7. Verified rate-limit budget — last, so only deliveries that will actually reload consume it.

The ordering is documented in code so a future refactor cannot silently flip steps 4 and 5:
unauthenticated callers must learn nothing from the response about which events or branches are
configured.

### 5.2 Data Classification & Encryption

| Data Element | Classification | Encrypted at Rest | Encrypted in Transit |
|-------------|----------------|:-----------------:|:--------------------:|
| Webhook secret | Restricted | Operator's responsibility (K8s `Secret`, mounted file) | TLS terminated at the ingress (`server.tls_terminated`) |
| Git SSH key / PAT | Restricted | Operator's responsibility (Secret, `0600` file) | SSH or HTTPS |
| Webhook payload body | Public (git metadata) | — | TLS |
| Client IP | Internal | — | TLS |
| Content (markdown) | Public (public blogs) or Restricted (private repo) | Volume-level | TLS/SSH for transport |

### 5.3 Input Validation & Sanitization

| Input | Validation | Rejection |
|---|---|---|
| Signature header | `sha256=` + exactly 64 hex | `401 invalid signature` |
| Body | `MaxBytesReader` at `max_body_size` (default 1 MB) | `413` |
| Event header | must be present and in `allowed_events` when that list is set | `403` |
| Payload `ref` | only parsed when `branch_filter` is set; compared to `refs/heads/<filter>` | `202` skip, `400` on invalid JSON |
| Client IP | must parse as an IP; XFF hops normalised (ports, brackets, zones removed); non-IP hops stop the walk | falls back to `RemoteAddr` |
| `allowed_ips` entries | each must be a valid IP or CIDR (config validation) | startup error |
| `repoURL` | ambiguous "scheme://" URLs with unparseable/unlocatable userinfo are refused | `errUnparseableRepoURL` |
| `sparse_dirs` | relative, no `..` component | error before any disk operation |

### 5.4 Content Integrity

- The webhook body never influences **which** files are read: the reloader re-scans the
  configured content directory through the overlay filesystem, whose path cleanliness,
  symlink-escape and `.git`-component guards are specified in
  [`overlay-filesystem.md`](./overlay-filesystem.md).
- The only thing an authenticated push can do is ask for a re-read of content that is already
  on disk. It cannot write, delete, or add a path.
- The puller writes only inside the checkout it was given; a hard reset (not a merge) is used
  so local modification of a content file cannot survive a sync.
- Credentials never enter `.git/config` from a fresh clone (userinfo is stripped pre-clone),
  and pre-existing persisted credentials are removed when an alternative auth exists.

---

## 6 · Threat Model

### 6.1 Trust Boundaries

```mermaid
graph LR
    subgraph Untrusted["Untrusted — external"]
        GH["GitHub delivery<br/>(headers + body)"]
        REMOTE["Git remote<br/>(repo content)"]
        PROXYHDR["X-Forwarded-For<br/>X-Real-IP"]
    end
    subgraph Boundary["Boundary — HTTP layer"]
        TLS["Ingress / TLS"]
        MUX["HTTP mux"]
        IPR["ClientIPResolver<br/>(trusted_proxy_cidrs)"]
    end
    subgraph Trusted["Trusted — process"]
        WH["WebhookStrategy<br/>HMAC + budgets"]
        PULL["Puller<br/>credentials redacted"]
        RELOAD["ContentReloader"]
        DEPSS["handlers.Deps"]
    end
    subgraph ContentBoundary["Boundary — content"]
        OFS[("Overlay FS<br/>symlink + .git guards")]
    end

    GH -->|"TLS"| TLS --> MUX --> WH
    PROXYHDR -->|"only if RemoteAddr trusted"| IPR --> WH
    REMOTE -->|"SSH / HTTPS"| PULL --> OFS
    WH -->|"authenticated only"| RELOAD --> OFS
    RELOAD --> DEPSS
```

### 6.2 Threat Actors & Attack Surfaces

| Threat Actor | Attack Surface | Motivation |
|-------------|----------------|------------|
| Opportunistic scanner | Public webhook path | Find an unauthenticated endpoint that does work (DoS, cost) |
| Forgery attacker | Webhook path | Trigger reloads to cause log flooding or CPU burn |
| Attacker behind a shared proxy | Forwarded headers | Bypass `allowed_ips`, or exhaust a rival's rate budget |
| Compromised or malicious content repo | Git clone / pull | Inject content, exfiltrate credentials via a crafted remote, plant a symlink |
| Credential thief | Logs, traces, error messages, `.git/config`, image layers | Reuse a deploy key or token |
| Insider / misconfiguration | `site.yaml`, env vars | Disable a control (empty `allowed_events`, short secret) |

### 6.3 STRIDE Analysis

| Threat Category | Applicable? | Threat Description | Mitigation |
|----------------|:-----------:|--------------------|------------|
| **S**poofing | ✅ | Forged push notification | HMAC-SHA256 with constant-time compare; ≥ 32-byte secret; secret never in YAML; spoofed client IP blocked by trusted-proxy gating |
| **T**ampering | ✅ | Malicious content pushed to the repo; local worktree edited on the volume | Content is served through overlay FS guards; pulls hard-reset rather than merge; writes confined to the checkout |
| **R**epudiation | ✅ | No record of who triggered a reload | Structured log with `ip`, `dest`, `strategy`; `blogflow_webhook_requests_total` per outcome; spans for clone/pull. Provider-side delivery logs remain the authoritative record |
| **I**nformation Disclosure | ✅ | Secret, token or key echoed in a log, error, span or metric; `.git/config` readable on a shared volume; `.git` served as static content | `LogValue` redaction, `SanitizeURL`, `redactError`, `ambiguousSchemeURL` refusal, `.git`-component block in the overlay FS, metric outcomes from a fixed set |
| **D**enial of Service | ✅ | Junk POST flood; oversized body; unbounded per-IP map; reload storm | Separate failures/verified budgets; no logging beyond the failures budget; `MaxBytesReader`; LRU-bounded limiter (10 000 clients); shape check before body read; `rate_limit` capped at 100/min |
| **E**levation of Privilege | ✅ | A webhook or a repo convinces the engine to read/write outside the content root, or to use attacker-controlled credentials | Overlay FS path/symlink/`.git` guards; sparse dir validation; credentials only from env/secret file; explicit auth precedence over URL-embedded credentials |

### 6.4 Mitigations & Residual Risks

| Threat | Mitigation | Residual risk (accepted) |
|---|---|---|
| Forged delivery | HMAC-SHA256 | Secret strength is the operator's; a 32-byte random secret is assumed |
| Replay of a captured delivery | HMAC covers the body; a replay only re-runs a reload of unchanged content | No nonce/timestamp check — a replay causes a redundant rescan, not a content change |
| Shared-proxy budget starvation | Separate failed/verified budgets | A caller who *holds the secret* can still exhaust the verified budget for its IP |
| Distributed rate limiting | — | Budgets are per replica; N replicas multiply the effective budget by N |
| Credential exposure via a crafted remote URL | `splitHTTPCredentials`, refusal of ambiguous URLs, `redactError` | Credentials still transit process memory and the operator's secret store |
| Persisted credentials when no alternative auth exists | Warned once, not scrubbed | The credential stays in `.git/config`; the operator is told how to fix it (`BLOGFLOW_GIT_TOKEN`) |
| Malicious content | Overlay FS guards, hard reset | Content is trusted within the checkout; a malicious `site.yaml` in the repo is still authoritative config |
| Reload DoS | Rate limiting | An authenticated sender can reload up to `rate_limit` times per minute (default 10) |

---

## 7 · Observability

### 7.1 Logging Strategy

`log/slog` text handler to stderr, `Info` by default and `Debug` with `-dev`, wrapped by
`blogotel.TraceHandler` so records carrying a span include `trace_id`/`span_id`
(`cmd/blogflow/main.go`, `internal/otel/slog.go`).

| Log Level | When Used | Example (from code) |
|-----------|-----------|---------------------|
| ERROR | Failures needing operator action | `content reload failed` (`error`), `poll pull failed` (`error`), `clone/pull failed — continuing with defaults` |
| WARN | Degraded but serving | `source IP not in allowed_ips`, `invalid signature`, `rate limited verified delivery`, `removed credentials persisted in .git/config remote URL` (once), `sync strategy disabled — content will not auto-reload` |
| INFO | State changes | `webhook strategy active` (`path`), `content reloaded via webhook`, `cloning repository` (sanitized URL), `pull complete — content updated` |
| DEBUG | Per-event detail | `already up to date`, `ignoring push to non-matching branch` (`ref`, `filter`), `poll tick: no changes` |

Rules that the code enforces and a reviewer should preserve: every rejection within the
failures budget logs `ip`; rejections beyond it log **nothing** (the metric is the signal);
`error` attributes always hold the `error` value, and any error that can contain a URL has
already passed through `redactError`.

### 7.2 Metrics & Dashboards

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `blogflow_webhook_requests_total` | Counter | `outcome` (12 fixed values) | One increment per delivery, on every path |
| `blogflow_http_requests_total` | Counter | `method`, `status` | Includes the webhook path; non-standard methods map to `OTHER` |
| `blogflow_http_requests_in_flight` | Gauge | — | Concurrency |

`outcome` values: `ok`, `forbidden_ip`, `missing_signature`, `invalid_signature`,
`body_too_large`, `body_read_error`, `failure_budget_exceeded`, `verified_budget_exceeded`,
`event_rejected`, `invalid_payload`, `branch_skipped`, `reload_failed`. All twelve series are
created at startup so `rate()` works before the first delivery.

### 7.3 Distributed Tracing

| Span | Attributes |
|------|------------|
| `gitops.CloneOrPull` | `gitops.repo_url` (sanitized), `gitops.branch`, `gitops.operation` (`clone`/`pull`), `gitops.changed` |
| `gitops.clone` | `gitops.repo_url` (sanitized) |
| `gitops.pull` | `gitops.changed`; errors recorded with `span.RecordError` + `codes.Error` |

The webhook handler itself does not start a span; it relies on the HTTP middleware's span and
the reloader's own spans (`content`, `theme`, `config`, `search`). Trace export is opt-in
(`OTEL_TRACES_EXPORTER`), and `otel.Init` returns a no-op shutdown when unset.

### 7.4 Alerting Rules & Escalation

| Alert Name | Condition | Severity | Response |
|------------|-----------|----------|----------|
| WebhookJunkTraffic | `rate(blogflow_webhook_requests_total{outcome=~".*signature.*\|failure_budget_exceeded"}[5m]) > 0.2` | High | Check the ingress/WAF rule, verify the provider's secret has not rotated |
| WebhookReloadFailures | `rate(blogflow_webhook_requests_total{outcome="reload_failed"}[10m]) > 0` | Critical | Content is stale; check the scanner/renderer logs for the failing post |
| WebhookBudgetExhausted | `rate(blogflow_webhook_requests_total{outcome="verified_budget_exceeded"}[10m]) > 0` | High | A legitimate sender is being throttled; raise `rate_limit` or fix the sender's retry loop |
| NoDeliveries | `absent(blogflow_webhook_requests_total{outcome="ok"})` for 24 h on a site with a repo configured | Medium | Verify the provider webhook configuration and the ingress path |

Escalation follows the deployment's normal on-call path; BlogFlow itself has no paging.

---

## 8 · Rollout & Risk

### 8.1 Rollout Strategy

Ships with the binary; there is no separate service to roll out. Operational controls are the
`sync.*` configuration keys, so a change of strategy is a config change plus a restart — not a
code change:

| Change | How |
|---|---|
| Enable webhook sync | `sync.strategy: webhook`, `BLOGFLOW_WEBHOOK_SECRET` set, provider webhook pointed at `sync.webhook.path` |
| Restrict sources | `sync.webhook.allowed_ips` (CIDR-aware) plus an ingress/WAF rule |
| Add convergence for multi-replica | `sync.strategy: sidecar` (git-sync) or `poll` with `sync.poll_interval ≥ 30s` |
| Tighten the budget | Lower `sync.webhook.rate_limit` (1–100) |

Config validation is strict (`KnownFields(true)`): an unknown key or an out-of-range value
fails startup rather than being silently ignored, so a typo cannot quietly disable a control.

### 8.2 Rollback Plan

- Revert the deployment to the previous image digest; the content checkout on the volume is
  forward-compatible (a plain git checkout).
- If a config change tightened a budget or the allowlist and legitimate deliveries are being
  rejected, revert that key and restart. Watch `blogflow_webhook_requests_total` — the offending
  outcome returns to zero within one rate window (60 s).
- If credential handling must be reverted, note that reverting *reintroduces* the risk of
  credentials in `.git/config`; the supported direction is forward (set
  `BLOGFLOW_GIT_TOKEN`/`BLOGFLOW_GIT_SSH_KEY` so the scrub can run).

### 8.3 Risk Register

| Risk | Likelihood | Impact | Mitigation |
|------|:----------:|:------:|------------|
| Operator sets a weak or reused secret | Medium | High | ≥ 32-byte minimum enforced at construction and in config validation; docs say "random" |
| Webhook path discovered and flooded | High | Low | Rejections are cheap, bounded, and unlogged past the budget; the metric makes it visible |
| Only one replica receives a delivery | High | Medium | Poll or sidecar strategies documented for multi-replica deployments |
| Reload runs inline and exceeds the provider timeout | Low | Medium | Content scale is small; `rate_limit` bounds frequency; provider retries re-deliver |
| Credentials persisted in `.git/config` on a shared volume | Medium | High | Scrubbed when alternative auth exists; warned once otherwise; `.git` never served |
| Ambiguous URL credential leaks through an error | Low | Critical | Refused before go-git sees it; all errors pass through `redactError` |
| Rate-limit map memory growth | Low | Medium | LRU cap 10 000 clients, one-minute sliding window |
| Misconfigured trust boundary (trusted_proxy_cidrs wider than the real proxy range) | Medium | High | Documented as "list the proxies, not the world"; spoofing still requires HMAC for a reload, but the allowlist and budgets lose meaning |

### 8.4 Dependencies & Sequencing

1. Content repository and a credential (deploy key or PAT) must exist before enabling a git
   strategy.
2. A webhook secret must exist in the secret store **before** startup, because validation
   fails without it.
3. The ingress must forward the original client IP and be listed in `server.trusted_proxy_cidrs`
   for `allowed_ips` and per-IP budgeting to mean anything.

### 8.5 Launch Checklist

- [ ] `BLOGFLOW_WEBHOOK_SECRET` is a random value of ≥ 32 bytes, stored in a Kubernetes
      `Secret` or mounted file (never in `site.yaml`, never in an image)
- [ ] Git credential is a read-only deploy key or a read-scoped PAT
- [ ] `sync.webhook.allowed_events` is non-empty and minimal (`["push"]` unless there is a
      reason otherwise)
- [ ] `sync.webhook.allowed_ips` or an ingress rule restricts delivery sources where the
      provider's ranges are known
- [ ] `server.trusted_proxy_cidrs` lists the actual proxies, and nothing wider
- [ ] A dashboard/alert covers `blogflow_webhook_requests_total` by `outcome`
- [ ] Multi-replica deployments have `poll` or `sidecar` configured for convergence
- [ ] The rollback path (previous image digest) is known and tested

---

## 9 · Open Questions & Decisions

| # | Question / Decision | Status | Resolution |
|---|---------------------|--------|------------|
| D-1 | The webhook handler does not pull the repository; it re-scans the content directory that is already on disk | ✅ Resolved (documented) | `ContentReloader` in `cmd/blogflow/reload.go` reloads config, theme and content from the overlay FS; the puller is wired only into bootstrap (`cmd/blogflow/bootstrap.go`) and `PollStrategy` (`main.go`). Deployments that need push-driven updates of the checkout use a git-sync sidecar (the `sidecar` strategy detects the symlink swap) or `poll`. Describing the flow as "push → pull → re-index" would be inaccurate for the current code |
| D-2 | Reload runs inline in the webhook request rather than in a queue | ✅ Resolved | At BlogFlow's content scale the rescan is milliseconds to low seconds; an inline reload keeps the response meaningful (`500 reload failed` is real). A queue would add a component for no measured need |
| D-3 | Rate limiting is per process, not global | ✅ Resolved | The budget exists to stop junk floods, not to enforce a fair-share quota. Per-replica state needs no shared store, and the deployment's `rate_limit` should be divided by the replica count if a strict global cap is wanted |
| D-4 | Replay of a captured delivery re-triggers a reload | ✅ Resolved (accepted) | A replay is harmless: it can only re-read content that is already on disk, and the verified budget bounds it. A timestamp/nonce check would need per-provider semantics for no security gain |
| Q-1 | Should the webhook path also trigger a `CloneOrPull` when `sync.repo` is set? | 🟡 Open | Today `sync.repo` is only used at bootstrap and by `poll`. Making webhook pull would collapse three strategies into one mental model but changes failure semantics (a webhook could then fail on a network error) — worth its own issue |
| Q-2 | Should the verified budget be a distributed quota when many replicas share a proxy? | 🟡 Open | Would require shared state (Redis, or a sidecar). Not justified by current traffic |
| Q-3 | Should `allowed_ips` be enforced for the sidecar/poll strategies too? | 🟡 Open | They have no HTTP surface, so there is nothing to allowlist; relevant only if a pull endpoint is ever added |

**Relationship to open pull requests.** Several open PRs touch this area (#366 webhook
hardening, #367 URL validation, #368 overlay `OpenRoot`, #369 trace trust, #370 caching). This
document describes code as merged on `main` at the time of writing. Behaviour proposed or
changed by an unmerged PR is *not* described here as current; when such a PR merges, this
document must be updated in the same change or immediately after.

---

## 10 · References

- **Source issue**: [#330](https://github.com/khaines/blogflow/issues/330)
- **Prior hardening work**: #237 (CIDR allowlist, mandatory IP resolver), #252 (verify before
  filter, IPv6-robust matching, fail-closed IP resolution), #309 (separate budgets, credential
  redaction and scrubbing, `.git` block, XFF join, metric labels)
- **Implementation**
  - `internal/gitops/webhook.go` — handler, HMAC, allowlist, budgets, limiter
  - `internal/gitops/webhook_metrics.go` — outcome set and counter
  - `internal/gitops/sync.go` — `Strategy` interface and factory
  - `internal/gitops/pull.go` — clone/pull, sparse dirs, URL sanitisation
  - `internal/gitops/auth.go` — auth discovery and validation
  - `internal/gitops/redact.go` — credential redaction and `.git/config` scrubbing
  - `internal/gitops/poll.go`, `sidecar.go`, `watch.go` — the other sync strategies
  - `internal/server/clientip.go` — trusted-proxy client IP resolution
  - `internal/server/server.go` — route registration
  - `cmd/blogflow/main.go`, `bootstrap.go`, `reload.go` — wiring
- **Tests**: `internal/gitops/webhook_test.go`, `webhook_ip_allowlist_test.go`,
  `webhook_metrics_test.go`, `ratelimiter_test.go`, `redact_test.go`, `pull_test.go`,
  `poll_test.go`, `sync_test.go`, `internal/server/clientip_test.go`, `cmd/blogflow/*_test.go`
- **Related design docs**: [`overlay-filesystem.md`](./overlay-filesystem.md),
  [`configuration-system.md`](./configuration-system.md)
- **Engineering checklists**: [`../checklists/05-security-checklist.md`](../checklists/05-security-checklist.md),
  [`../checklists/09b-metrics-checklist.md`](../checklists/09b-metrics-checklist.md),
  [`../checklists/09a-logging-checklist.md`](../checklists/09a-logging-checklist.md)
- **Operator docs**: [`../../content-deploy-setup.md`](../../content-deploy-setup.md),
  [`../../deployment-guide.md`](../../deployment-guide.md)
- **Container hardening**: [`../container-security.md`](../container-security.md)
