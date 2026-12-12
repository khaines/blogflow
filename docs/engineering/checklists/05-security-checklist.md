# 05 — Security Checklist

> **Priority**: **Critical** — a failing item here blocks merge.
> **Applies to**: `**/auth/**`, `**/security/**`, `**/webhook/**`, `**/gitops/**`,
> `**/user/**`, `**/account/**`, `Dockerfile*`, `.github/workflows/*`, `deploy/**`,
> and any change that touches untrusted input, credentials, or the filesystem boundary.
> **Grounded in**: `internal/gitops/webhook.go`, `internal/gitops/auth.go`,
> `internal/gitops/pull.go`, `internal/gitops/redact.go`, `internal/server/clientip.go`,
> `internal/overlayfs/overlayfs.go`, `internal/content/sanitize.go`,
> `internal/config/loader.go`, `.github/workflows/ci.yml`

## How to apply

Apply the baseline scan (A) to every PR. Apply the full set when the file patterns above
match. Every **Fail** is a finding; failures in sections **A–C** are at least *High*, and in
**B** (credentials) or **A** (authentication bypass) they are *Critical*.

Governing specs: [`../design/webhook-handler.md`](../design/webhook-handler.md) (webhook and
gitops puller), [`../container-security.md`](../container-security.md).

---

## A · Authentication, authorization and untrusted input

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| SEC-01 | Webhook authenticity is proven before anything is trusted | HMAC-SHA256 over the raw body with constant-time comparison (`hmac.Equal`); the shared secret is the only authority | `gitops.verifySignature` |
| SEC-02 | Signature is verified **before** any content-dependent branch | Event allowlist and branch filter run after signature verification, so an unauthenticated caller learns nothing from the response | Ordering in `WebhookStrategy.buildHandler` |
| SEC-03 | Cheap rejection happens before expensive work | Signature *shape* (`sha256=` + 64 hex) is rejected before the body is read; the body is only read under `MaxBytesReader` | `signatureWellFormed` called before `io.ReadAll` |
| SEC-04 | Secret strength is enforced at construction | Empty or `< 32` byte secrets are refused; the secret is never read from YAML (`yaml:"-"`), only from env or a mounted secret file (`*_FILE`) | `gitops.NewWebhookStrategy`, `config.WebhookConfig`, `config/loader.go` secret handling |
| SEC-05 | Client IP cannot be spoofed | Forwarded headers are trusted only when `RemoteAddr` is inside `server.trusted_proxy_cidrs`; XFF is joined across all header lines and walked right-to-left; non-IP hops stop the walk; fallbacks are `RemoteAddr` | `server.ClientIPResolver.ClientIP` |
| SEC-06 | No blind X-Forwarded-For fallback | A webhook strategy cannot be constructed without an `IPResolver`; a nil resolver is an error, not a heuristic | `gitops.NewWebhookStrategy`, `gitops.NewStrategy` |
| SEC-07 | Allowlisting is CIDR-aware and normalised | `allowed_ips` entries accept CIDR or bare IP; bare IPs compare via `net.IP.Equal` (not string equality) so IPv6 forms match | `gitops.ipInCIDRs`, `config.validateCIDROrIP` |
| SEC-08 | Rate limiting has separate budgets for failed and verified traffic | Unauthenticated junk cannot exhaust the budget a legitimate signed delivery needs; the verified budget is charged last, only for deliveries that will reload | `gitops.webhookLimits` (`failures`, `verified`) |
| SEC-09 | Rate-limit state is bounded | Per-IP buckets live in a sliding window with LRU eviction and a hard client cap; no map grows with unique source IPs | `gitops.rateLimiter`, `defaultMaxClients` |
| SEC-10 | Junk traffic cannot flood the logs | Rejections beyond the failures budget return 429 without logging; every outcome is still counted in `blogflow_webhook_requests_total` | `reject` closure in `webhook.go`, `webhook_metrics.go` |
| SEC-11 | Request bodies and payload echoes are bounded | Body read under an explicit byte limit (default 1 MB, max 10 MB); any value echoed back (e.g. skipped branch ref) is truncated | `defaultMaxPayloadSize`, `maxEchoedRefLen` |
| SEC-12 | Only the intended method is routed | The webhook route is registered for `POST` only, and the handler rejects other methods if called directly | `server.RegisterRoutes`, method guard in `buildHandler` |
| SEC-13 | Invalid input is rejected, not repaired | Malformed JSON, unknown event, wrong branch, and bad signature each produce a distinct status and outcome label, with no partial processing | `buildHandler` branches, `webhookOutcomes` |

---

## B · Secrets and credentials

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| SEC-14 | No secret in logs, errors, metrics or spans | Secrets are redacted by type (`LogValue` on `AuthConfig` and `WebhookConfig`), by helper (`SanitizeURL` strips userinfo), and by error wrapper (`redactError`) before leaving the package | `config.WebhookConfig.LogValue`, `gitops.AuthConfig.LogValue`, `gitops.redactedError` |
| SEC-15 | Credentials never travel inside a URL | Userinfo is split out of http(s) repo URLs into `BasicAuth` before go-git sees the URL; ambiguous URLs (unencoded `/`, `?`, `#`, `@`, space in the credential) are **rejected** rather than echoed | `gitops.splitHTTPCredentials`, `gitops.ambiguousSchemeURL`, `checkRepoURL` |
| SEC-16 | Persisted credentials are scrubbed from disk when possible | `.git/config` remotes carrying userinfo are rewritten without credentials whenever other auth is available; scrubbing failures are non-fatal and warned once | `gitops.scrubRemoteCredentials`, `hasPersistedCredentials`, `sync.Once` warnings in `pull.go` |
| SEC-17 | Key material has safe permissions | SSH keys must not be group/world-readable (0600/0400); failure to stat or validate is a hard error | `AuthConfig.Validate` |
| SEC-18 | Auth precedence is explicit | Configured auth (`BLOGFLOW_GIT_SSH_KEY` > `BLOGFLOW_GIT_TOKEN`) wins over URL-embedded credentials, and the override is warned once | `Puller.resolveRemote` |
| SEC-19 | Secrets come from env or mounted files only | No secret has a YAML key, a default value, or a flag; `secretEnvVars` marks it redacted in logs and secret files are supported | `config/loader.go` (`secretEnvVars`, `envfile.ReadEnvOrFile`) |
| SEC-20 | No secrets in the image or repo | Dockerfile and compose files contain no credentials; only build args needed for version metadata | `Dockerfile`, `docker-compose*.yml` |

---

## C · Filesystem and content integrity

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| SEC-21 | The overlay cannot escape its roots | Requests are `fs.FS`-clean paths; symlinks resolving outside a disk layer root are refused; `os.DirFS` semantics relied on rather than hand-rolled joins | `overlayfs.checkSymlinkSafe`, `NewFromPaths` |
| SEC-22 | `.git` is never served | Any path with a `.git` component is refused and hidden from directory listings, so a committed symlink cannot publish `.git/config` | `overlayfs.hasGitComponent`, `hideGitInDir` |
| SEC-23 | Untrusted URLs in rendered content are scheme-filtered | Only `http`, `https`, `mailto` survive; protocol-relative (`//host`), `javascript:` and `data:` are stripped to `#blocked`; autolinks are replaced with plain text | `content.linkSanitizer`, `isSafeURL` |
| SEC-24 | Untrusted sizes are bounded before allocation | Front matter (64 KB), config file (1 MB), template read (64 MiB), and webhook body (1 MB default) all have explicit caps enforced before full read | `content.maxFrontMatterSize`, `config` bounded reader, `overlayfs` read limit |
| SEC-25 | Git-managed paths stay inside the checkout | Sparse dirs are validated (relative, no `..`); post-pull cleanup removes everything outside the sparse set except `.git`; refresh is a hard reset, not a merge | `validateSparseDirs`, `cleanNonSparsePaths`, `wt.Reset(git.HardReset)` |
| SEC-26 | Redirects and off-site fetches are not introduced | Static/media serving uses the overlay FS, not arbitrary URLs; a new outbound fetch is called out and reviewed as SSRF risk | `server.RegisterRoutes` static handler |
| SEC-27 | Distroless and non-root are preserved | No shell, no package install, no `CGO`, runs as UID 65532, no added capabilities | `Dockerfile`, `container-security.md` |

---

## D · Delivery and supply chain

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| SEC-28 | Workflow permissions are least-privilege | Top-level `permissions` set (default `contents: read`); a job that needs more declares it locally and justifies it | `.github/workflows/ci.yml` |
| SEC-29 | Actions are pinned by commit SHA | Every `uses:` names a full 40-character SHA with the version in a trailing comment | All workflows |
| SEC-30 | Vulnerability scan is green | `govulncheck` passes and reachable findings are fixed or explicitly dispositioned | `ci.yml` `govulncheck` job |
| SEC-31 | Images are pinned by digest | Runtime and builder images are pinned by `@sha256:` in `Dockerfile` and `deploy/**` | `Dockerfile`, `deploy/` |
| SEC-32 | New dependencies are justified | A new module is referenced by the PR body with its purpose and licence; no dependency added for code the stdlib provides | `go.mod` diff |

---

## Severity guidance

| Situation | Severity |
|---|---|
| Signature/secret check removed, reordered after trust decisions, or bypassable | Critical |
| Credential or secret reaching a log, error, metric or span | Critical |
| Path traversal or `.git` exposure reachable from a request | Critical |
| Allowlist/rate-limit bypass via spoofed client IP | High |
| Unbounded body read or unbounded per-IP map | High |
| Secret length or key permission check weakened | High |
| New unpinned action or dependency with no justification | Medium |

## Related

- Governing spec: [`../design/webhook-handler.md`](../design/webhook-handler.md)
- Container hardening: [`../container-security.md`](../container-security.md)
- [07-privacy-checklist.md](./07-privacy-checklist.md), [09a-logging-checklist.md](./09a-logging-checklist.md), [10-runtime-environment-checklist.md](./10-runtime-environment-checklist.md)
