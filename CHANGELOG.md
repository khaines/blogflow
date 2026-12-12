# Changelog

## main / unreleased

### Security

* [ENHANCEMENT] Webhook: read the webhook secret from a file instead of an environment variable. `BLOGFLOW_WEBHOOK_SECRET_FILE` names a file (the existing `_FILE` convention from `internal/envfile`) and wins over `BLOGFLOW_WEBHOOK_SECRET`, so the secret no longer has to be readable via `/proc/<pid>/environ`. The Helm chart and `examples/k8s/webhook/deployment.yaml` now point at the `0400` secret file they already mounted instead of injecting the value as an env var, and startup logs which source is in use (with a warning when the plain env var is used). The secret is re-read on every delivery that presents a signature (never for unsigned junk), so a rotated Secret file takes effect on the next push without a restart; if the configured file cannot be read, deliveries fail closed with `503` and are counted as `secret_unavailable`, which GitHub retries. #327
* [ENHANCEMENT] Webhook: replay protection for `X-GitHub-Delivery`. Delivery ids from signature-verified requests are remembered for 10 minutes (bounded LRU, 2048 entries); a repeat is answered `200 OK` without triggering a reload and counted as `blogflow_webhook_requests_total{outcome="replayed_delivery"}`. Unauthenticated callers cannot poison the cache, because ids are only recorded after the HMAC check passes. #320
* [ENHANCEMENT] Webhook: log a startup warning when `sync.webhook.allowed_ips` is set while `server.trusted_proxy_cidrs` is empty — behind an ingress every caller then appears to come from the proxy address, so the allowlist either blocks GitHub or admits everyone and per-IP rate limits are shared by all callers. #320
* [BUGFIX] Webhook: the handler no longer uses a copy of its configuration taken at startup. `allowed_ips`, `allowed_events`, `branch_filter` and `max_body_size` are read from the loaded configuration on every delivery, and the secret is re-read from its env var or file, so rotating the secret or tightening the allowlist takes effect without a restart (`rate_limit` and the route `path` remain startup-scoped). #317
* [BUGFIX] Webhook: reloads triggered by deliveries are serialised, so two overlapping reloads can no longer publish out of order. #317
* [BUGFIX] handlers: `Deps.SetSnapshot` now ignores a generation older than the live one (compare-and-swap in a loop), so a slow reload that started first and finishes last cannot overwrite newer content, and logs the dropped generation. #317
* [CHANGE] Webhook: the `X-Blogflow-Branch-Skipped` response header was removed and branch-mismatch responses no longer echo the payload `ref` in the body (now `branch skipped (no action)`, still `202 Accepted`). The value was already post-HMAC and harmless; it is no longer reflected at all. #320
* [BUGFIX] Go: require Go 1.27.5 (`go 1.27.5` in go.mod) and `golang.org/x/net` v0.64.0. Clears the reachable standard-library and x/net vulnerabilities flagged by `govulncheck` (GO-2026-7037, GO-2026-7038 and friends, GO-2026-7051, GO-2026-7052). The builder image is re-pinned to `golang:1.27.5-bookworm` by digest. #358

## 0.5.1 / 2026-10-31

Security and maintenance release. Everyone running v0.5.0 should upgrade: it was built before the fixes below, including 13 reachable Go standard-library vulnerabilities and gRPC CVE-2026-84445.

### Security

* [BUGFIX] Go: require Go 1.27.3 (`go 1.27.3` in go.mod). Go 1.27.1 left 13 reachable standard-library vulnerabilities flagged by `govulncheck`, including HTTP/2 and HTTP/1 server crash, desync and memory/CPU exhaustion bugs in `net/http` (GO-2026-6603, -6605, -6609 to -6613, -6617), two `html/template` escaping bugs (GO-2026-6599, -6600), a `net/textproto` memory-limit bypass (GO-2026-6608), `crypto/tls` ECH validation (GO-2026-6607) and `crypto/x509` distrust of compromised intermediates (GO-2026-6809). CI, Publish and Release now read the Go version from go.mod, and the builder image is pinned to `golang:1.27.3-bookworm` by digest. #341
* [BUGFIX] Server: map the HTTP method metric label to a fixed set (non-standard methods become `OTHER`) and truncate methods in logs, so arbitrary request methods can no longer create unbounded Prometheus series. #309
* [BUGFIX] gitops: credentials embedded in the repo URL are passed to go-git as auth instead of in the URL, scrubbed from existing `.git/config` remotes, and redacted from errors, logs and trace spans (unparseable URLs are redacted entirely). #309
* [BUGFIX] overlayfs: never serve paths containing a `.git` component, so a content-repo symlink cannot publish `.git/config`. #309
* [BUGFIX] Server: client-IP resolution joins every `X-Forwarded-For` header line before walking right to left and only accepts values that parse as IP addresses, closing allowlist and rate-limit bypasses behind trusted proxies. #309
* [ENHANCEMENT] Webhook: separate per-client-IP budgets for failed (unauthenticated) and signature-verified deliveries, so junk requests behind a shared proxy can no longer rate-limit real deliveries; adds the `blogflow_webhook_requests_total{outcome}` metric. #309

### Changes

* [CHANGE] Metrics: `blogflow_http_requests_total` and the request-duration histogram now report non-standard HTTP methods as `method="OTHER"`. #309
* [CHANGE] Go: move to Go 1.27 (Go 1.27 in CI and the `golang:1.27-bookworm` build image), since raised to Go 1.27.3 by #341. #297 #308
* [ENHANCEMENT] CI: add a `govulncheck` job to pull-request CI, required before the Docker build. #341

### Dependencies

* [BUGFIX] Deps: bump `google.golang.org/grpc` to v1.84.0 to fix CVE-2026-84445 (HIGH, gRPC-Go DoS via malformed RPC requests), which failed the Publish workflow's Trivy image scan. #332
* [CHANGE] Deps: bump `github.com/go-git/go-git/v5` to 5.19.3, the OpenTelemetry group, the golang-x group, `prometheus/client_golang`, `prometheus/client_model`, `yuin/goldmark` to 1.8.6, and the distroless runtime image digest. #289 #290 #292 #293 #294 #296 #299 #302 #303 #304 #333 #334 #335 #336 #337
* [CHANGE] CI: bump `github/codeql-action` to 4.39.1 and pin `golangci-lint` to v2.14.0. #291 #295 #306 #307 #331 #340

## 0.5.0 / 2026-07-30

### BlogFlow

* [FEATURE] search: optional server-rendered full-text search (no JavaScript). Enable with `search.enabled: true`; adds `GET /search?q=&page=` with a Unicode-normalized tokenizer, a bounded in-memory inverted index (`max_docs`/`max_tokens`/`max_index_bytes` caps), deterministic weighted TF-IDF ranking, plain-text excerpts, accessible default-theme templates (`search.html` + `search-result`/`search-pagination` partials, conditional header search box), and `blogflow_search_*` metrics. Content and search publish atomically in one snapshot generation. #280
* [BUGFIX] overlayfs: guard negative-cache stores with an invalidation generation so concurrent layer invalidations cannot resurrect stale upper-layer misses. #272
* [ENHANCEMENT] overlayfs: shard the negative-cache LRU to reduce hot-path contention under parallel cache hits. #271
* [CHANGE] overlayfs: negative cache now uses true LRU eviction of the least-recently-used entry at capacity (previously admission-capped — stopped caching new misses once full). #245
* [BUGFIX] overlayfs: reject files exceeding the 64 MiB read limit before fully reading them (the `fs.ReadFileFS` fast-path previously read the whole file before the size check — latent OOM on the content trust boundary); covers template loading. #234

### Security

* [BUGFIX] Go: bump the Go toolchain to 1.26.5, fixing 12 reachable Go standard-library vulnerabilities that `govulncheck` flagged on 1.26.1 — including three `html/template` XSS issues (GO-2026-4865/4980/4982), a `crypto/x509` name-constraint auth bypass (GO-2026-4866), and TLS 1.3 KeyUpdate / HTTP/2 infinite-loop DoS (GO-2026-4870, GO-2026-4918). #279
* [ENHANCEMENT] Webhook: the IP allowlist (`allowed_ips`) matches CIDR ranges (`net.ParseCIDR` / `net.IPNet.Contains`), and `NewWebhookStrategy` requires an explicit `IPResolver` so the built-in X-Forwarded-For fallback is no longer used in production. #237
* [ENHANCEMENT] Webhook: additional security hardening — the HMAC signature is verified before event/branch filtering, IPv6-robust bare-IP allowlist matching (`net.IP.Equal` instead of exact-string comparison), and fail-closed client-IP resolution. #252
* [CHANGE] Webhook: branch-mismatch response changed from `200 OK` ("accepted (no action)") to `202 Accepted` with an `X-Blogflow-Branch-Skipped` header. External consumers checking for a 200 status code on branch-skip responses must be updated. #237
* [ENHANCEMENT] Config: oversized `site.yaml` is now read with a bounded reader (`io.LimitReader`), rejecting files over the 1 MB limit before parsing to prevent memory exhaustion. #250
* [ENHANCEMENT] Server: add `server.private_health` (env `BLOGFLOW_SERVER_PRIVATE_HEALTH`) to serve `/healthz`, `/readyz` and `/readyz/content` on the internal metrics/ops port only, removing them from the public listener — a guard returns a cheap 404 for those paths before tracing/logging runs, so they cannot be reached or flooded from the internet while orchestrator probes (which hit the container port directly) keep working. The Azure Container Apps deployment enables it and repoints the liveness/readiness/startup probes to the internal ops port (8081). The built-in `healthcheck` subcommand auto-targets the ops port when `private_health` is enabled. #283
* [ENHANCEMENT] Server: `/readyz` and `/readyz/content` are now also served on the metrics port when `server.metrics_port` is configured (previously only `/healthz` was). Operators of existing dual-port deployments gain readiness endpoints on the metrics port. #283

### Configuration

* [CHANGE] Config: `server.metrics_port` (`BLOGFLOW_SERVER_METRICS_PORT`) is renamed to `server.ops_port` (`BLOGFLOW_SERVER_OPS_PORT`) to reflect its dual role (metrics + health/readiness when `private_health` is set). `metrics_port` remains a backward-compatible alias that logs a deprecation warning at startup and is **scheduled for removal in v1.0.0**; setting both `ops_port` and `metrics_port` to different values is a validation error. The internal ops-listener API was renamed to match (`Server.StartOps`/`Server.OpsServer`, `opsServer` field — `internal` package, no external impact). #284 #286
* [ENHANCEMENT] config: BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS env var now overrides sync.webhook.allowed_ips (comma-separated). #249
* [CHANGE] Webhook: the IP allowlist is now configured via `allowed_ips` (`[]string`, CIDR-aware). The earlier `ip_allowlist: true` boolean that shipped in the embedded default config (`defaults/config/defaults.yaml`) was removed; with strict config parsing (`KnownFields(true)`), a `site.yaml` that still sets `ip_allowlist` will fail to load and must be migrated to `allowed_ips`. #237

### Testing

* [ENHANCEMENT] Add test coverage for gap-analysis items #217–#235: CSP headers on non-HTML responses, symlink-escape detection, IP allowlist (bare IP + CIDR), webhook secret-length bounds, environment-override validation, and overlay-FS behaviors. #237

### Dependencies

* [BUGFIX] Deps: bump `google.golang.org/grpc` from `v1.81.1` to `v1.83.0` to resolve `GHSA-hrxh-6v49-42gf` and unblock the Publish Trivy gate. #287

## 0.4.1 / 2026-05-18

### BlogFlow

* [BUGFIX] cmd/blogflow: `defer` the sync-strategy context cancel function so the context is always released on early-exit paths (silences gosec G118). #207

### Dependencies

* [BUGFIX] Deps: Upgrade `go-git/v5` to v5.19.0 and `go-billy/v5` to v5.9.0 — addresses CVE-2026-44973 (go-billy path traversal), CVE-2026-45022 (go-git object parsing), and CVE-2026-44740 (go-billy symlink loops). #206
* [CHANGE] Deps: Bump `github.com/go-git/go-git/v5` from 5.18.0 to 5.19.0. #205
* [CHANGE] Deps: Bump the golang-x group with 2 updates. #204
* [CHANGE] Deps: Bump `github.com/fsnotify/fsnotify` from 1.9.0 to 1.10.1. #203
* [CHANGE] Deps: Bump `github.com/alecthomas/chroma/v2` from 2.23.1 to 2.24.1. #202
* [CHANGE] Deps: Bump `actions/setup-go` from 5 to 6. #201
* [CHANGE] Deps: Bump `azure/login` from 2 to 3. #200
* [CHANGE] Deps: Bump `docker/metadata-action` from 5 to 6. #199
* [CHANGE] Deps: Bump `aquasecurity/trivy-action` from 0.35.0 to 0.36.0. #198

## 0.4.0 / 2026-04-26

### BlogFlow

* [FEATURE] Handlers: Content analytics — `blogflow_content_views_total{type, slug}` Prometheus counter for content popularity tracking. #186
* [FEATURE] Handlers: OTel span attributes (`content.type`, `content.slug`, `content.title`, `content.tags`) on all content-serving requests. #186

### Documentation

* [ENHANCEMENT] Docs: Content analytics section in deployment guide with PromQL examples and span attribute reference. #186

### Deploy

* [BUGFIX] Deploy: Stop app metrics going to Log Analytics via App Insights — removes OTel Collector sidecar, uses ACA managed OTel agent for traces only. #184
* [ENHANCEMENT] Deploy: Provision Azure Monitor workspace for future Prometheus metrics (Phase 2). #184
* [ENHANCEMENT] Deploy: Parameterize Log Analytics retention (`logRetentionDays`, default 30). #184
* [ENHANCEMENT] Deploy: Add custom domain and TLS certificate parameters to deploy workflow. #184
* [ENHANCEMENT] Deploy: Complete SETUP.md rewrite with Phase 1/2 architecture, rollback procedure, and verification steps. #184

### Dependencies

* [CHANGE] Deps: Bump github.com/yuin/goldmark from 1.7.17 to 1.8.2. #196
* [CHANGE] Deps: Bump the golang-x group with 2 updates. #195
* [CHANGE] Deps: Bump azure/setup-helm from 4 to 5. #194
* [CHANGE] Deps: Bump docker/setup-buildx-action from 3 to 4. #193
* [CHANGE] Deps: Bump docker/login-action from 3 to 4. #192
* [CHANGE] Deps: Bump docker/build-push-action from 6 to 7. #191
* [CHANGE] Deps: Bump actions/checkout from 4 to 6. #190
* [CHANGE] Deps: Bump distroless/static-debian12 base image digest. #189
* [BUGFIX] Deps: Resolve 6 open code scanning alerts and enable Dependabot. #188
* [BUGFIX] Deps: Bump grpc to v1.79.3 and circl to v1.6.3 (security). #160

## 0.3.0 / 2026-03-27

### BlogFlow

* [FEATURE] Server: OpenTelemetry core SDK with opt-in HTTP tracing via `OTEL_TRACES_EXPORTER` env var. #151
* [FEATURE] Server: OTel metrics bridge — dual-export existing Prometheus metrics via OTLP. #152
* [FEATURE] Server: Trace ID and span ID automatically injected into slog log records. #151
* [FEATURE] Content: OTel spans on content scanner with posts/pages/errors attributes. #154
* [FEATURE] GitOps: OTel spans on git clone/pull operations with sanitized repo URL. #154
* [FEATURE] Theme: OTel span on template rendering with template name attribute. #154
* [FEATURE] Config: OTel span on config reload with success/failure tracking. #154
* [FEATURE] OverlayFS: OTel spans on all ContextOverlayFS operations with layer Resolution attributes. #153
* [BUGFIX] Server: Theme and config now reload alongside content on sync events (was content-only). #156

### Documentation

* [ENHANCEMENT] Docs: OpenTelemetry observability guide with docker-compose/K8s examples and provider reference. #155
* [ENHANCEMENT] Docs: Health & Readiness Endpoints section with operator decision table and K8s probe examples. #150
* [ENHANCEMENT] Docs: Mermaid diagram style guide with 7 classDef color classes. #147
* [ENHANCEMENT] Docs: Applied consistent Mermaid theme to user-facing diagrams. #148

## 0.2.1 / 2026-03-26

### BlogFlow

* [FEATURE] Server: Separate metrics listener port (`server.metrics_port`) for network isolation. #146
* [BUGFIX] CI: Update `codeql-action` from v3 to v4 and make SARIF upload non-blocking. #138

### Helm Chart

* [ENHANCEMENT] Helm: Added `service.metricsPort` for dedicated Prometheus scrape target. #146

### Documentation

* [ENHANCEMENT] Docs: Rewritten README with comprehensive v0.2.0 feature coverage. #139
* [ENHANCEMENT] Docs: Added CONTRIBUTING.md with development workflow, testing, AI agents, RFL process. #140
* [ENHANCEMENT] Docs: GitHub Pages landing page at blogflow.io. #142 #143 #144
* [BUGFIX] Docs: Corrected changelog format attribution to Prometheus/Cortex ecosystem. #141

## 0.1.0 / 2026-03-23

### BlogFlow

* [FEATURE] OverlayFS: Overlay filesystem for layering user content over embedded defaults. #4
* [FEATURE] Config: YAML configuration system with environment variable overrides. #10
* [FEATURE] Config: Runtime configuration reloading with `Reload()` and `OnChange()`. #101
* [FEATURE] Content: Goldmark markdown renderer with front matter parser, GFM, and footnotes. #12
* [FEATURE] Content: Chroma syntax highlighting for fenced code blocks. #12 #67
* [FEATURE] Content: Content scanner with in-memory index. #15
* [FEATURE] Content: Rendered HTML cache with invalidation on content reload. #35 #94
* [FEATURE] Content: Atom/RSS feed and sitemap XML generators. #30
* [FEATURE] Theme: Theme engine with Go `html/template` rendering. #16
* [FEATURE] Theme: Embedded default assets (templates, static files). #11
* [FEATURE] Server: HTTP server with graceful shutdown. #17
* [FEATURE] Server: Wired component initialization in `cmd/blogflow/main.go`. #31
* [FEATURE] Server: HTTP caching headers for feeds and sitemap. #89
* [FEATURE] Server: Prometheus `/metrics` endpoint. #79
* [FEATURE] Server: Request-ID middleware with proxy-aware client IP detection. #86
* [FEATURE] Handlers: Content route handlers (posts, pages, index) with pagination. #29
* [FEATURE] Handlers: Tag-based browsing with paginated tag listings. #29
* [FEATURE] GitOps: Sync strategy selector (webhook, poll, sidecar). #39
* [FEATURE] GitOps: go-git clone and pull operations with authentication support. #50 #40
* [FEATURE] GitOps: fsnotify-based file watcher with recursive subdirectory support. #49
* [FEATURE] GitOps: HMAC-SHA256 webhook handler with configurable body-size limits. #58 #84
* [FEATURE] GitOps: Git-sync sidecar strategy for Kubernetes deployments. #87
* [FEATURE] Security: Content-Security-Policy headers.
* [FEATURE] Security: HSTS and Permissions-Policy headers. #77
* [FEATURE] Security: X-Content-Type-Options, X-Frame-Options, and Referrer-Policy headers.
* [FEATURE] CLI: Healthcheck subcommand for distroless containers. #76
* [FEATURE] CLI: Version injection via ldflags and `--version` flag.
* [ENHANCEMENT] Config: Structured logging in config loader and content scanner. #102
* [ENHANCEMENT] Content: Link/URL sanitization blocking dangerous URI schemes in Markdown.
* [ENHANCEMENT] Server: Panic recovery middleware with stack-trace logging.
* [ENHANCEMENT] Security: Rate limiting with LRU cache and TTL-based eviction. #100
* [ENHANCEMENT] Security: Proxy-aware client IP resolution. #86
* [ENHANCEMENT] Security: Webhook body-size limits via `MaxBytesReader`. #84
* [ENHANCEMENT] Docker: Distroless container image pinned by SHA256 digest. #74
* [ENHANCEMENT] Docker: Stripped binary debug symbols for smaller images. #98
* [ENHANCEMENT] Docker: Docker Compose for local development. #37
* [FEATURE] Docs: Comprehensive deployment guide. #93
* [FEATURE] Docs: Content authoring and theme development guides. #51
* [FEATURE] Docs: Container security guide. #38
* [FEATURE] Docs: Configuration system design document. #2
* [FEATURE] Docs: README with quick-start guide and sample content. #36

### Helm Chart

* [FEATURE] Helm: Production-ready chart with sidecar and webhook strategy support. #92
* [FEATURE] Helm: Kubernetes example manifests for sidecar and webhook modes. #91
* [ENHANCEMENT] Helm: K8s hardening — secret files, startupProbe, sizeLimit, PDB. #99

### CI/CD

* [FEATURE] CI: Lint, test, and build workflows.
* [FEATURE] CI: Docker image build with size-limit check.
* [FEATURE] CI: Container smoke test verifying all endpoints.
* [FEATURE] CI: Docker Compose end-to-end test suite.
* [FEATURE] CI: Trivy vulnerability scanning (medium+ severity gate). #80
* [FEATURE] CI: Publish workflow for container images on merge to main. #96
* [FEATURE] CI: Content deploy workflow (example). #59 #97
* [FEATURE] CI: Kubernetes manifest linting with kubeconform.
* [FEATURE] CI: Helm chart linting and test template.
