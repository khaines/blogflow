# Configuration System — Design Document

> **Status**: Approved  
> **Author**: Cloud-Native Distributed Systems Architect  
> **Reviewers**: Cloud-Native Security SME, Cloud-Native Systems Engineer, Cloud-Native SRE  
> **Last Updated**: 2026-03-22  

---

## 1 · Overview

### 1.1 What This Component Is

The Configuration System (`internal/config`) is BlogFlow's centralized settings loader and validator. It reads site configuration from YAML files through the overlay filesystem's config and defaults layers, merges in environment variable overrides, validates the result, and exposes a typed, immutable `Config` struct to every other subsystem. It is the second component in the dependency chain — built on top of the overlay FS and consumed by the content pipeline, HTTP server, and git-sync strategies.

### 1.2 Functionality It Provides

- **YAML-based configuration** — loads `site.yaml` from the config layer with fallback to the embedded `defaults.yaml`
- **Environment variable overrides** — `BLOGFLOW_` prefixed env vars override a defined subset of YAML values at runtime; `internal/config/loader.go`'s `envMap` is the source of truth for supported keys.
- **Embedded zero-config defaults** — a compiled-in `defaults.yaml` ensures the binary is fully functional with no external files
- **Startup validation** — fails fast on invalid configuration with actionable error messages
- **Secret isolation** — enforces that sensitive values (webhook secrets, git tokens) come from environment variables or from the file that their `_FILE` variant names, never from YAML files
- **Config reloading** — reads the configuration once at startup and again as the first part of each content reload; it watches no directory of its own, so a change is read when a sync strategy reloads; the values that §2.4 to §2.6 call startup-scoped or restart-scoped are applied only at a restart
- **Typed access** — all settings are accessed through a strongly-typed Go struct with compile-time safety
- **Layer isolation** — reads exclusively from config + defaults layers, preventing theme or content repos from shadowing operator configuration

### 1.3 Why It Is Important

Every BlogFlow subsystem needs configuration — the HTTP server needs a port, the content pipeline needs directory paths, and the webhook handler needs rate limits and secrets. Without a centralized, validated configuration system, each subsystem would independently parse files and env vars, leading to inconsistent behavior, duplicated validation, and security blind spots. The configuration system provides a single source of truth that is validated once at startup and shared safely across goroutines.

### 1.4 Requirements Traceability

| Requirement | Version | Priority | Summary |
|-------------|---------|----------|---------|
| REQ-CFG-001 | v1 | P0 | Load configuration from YAML files through overlay FS (config + defaults layers only) |
| REQ-CFG-002 | v1 | P0 | Environment variable overrides with `BLOGFLOW_` prefix |
| REQ-CFG-003 | v1 | P0 | Embedded `defaults.yaml` provides zero-config operation |
| REQ-CFG-004 | v1 | P0 | Startup validation with fail-fast on invalid config |
| REQ-CFG-005 | v1 | P0 | Secret values only via env vars or their `_FILE` variant — reject secret patterns in YAML |
| REQ-CFG-006 | v1 | P1 | Config file hot-reload on file change |
| REQ-CFG-007 | v1 | P1 | Structured logging and metrics for config operations |
| REQ-CFG-008 | v1 | P0 | Strict YAML unmarshalling — reject unknown fields |
| REQ-CFG-009 | v1 | P1 | Config file size limit (1 MB) to prevent resource exhaustion |

---

## 2 · Logical Architecture

### 2.1 High-Level Architecture

```mermaid
graph TB
    subgraph "BlogFlow Engine"
        direction TB
        Server["HTTP Server<br/>(internal/server)"]
        Content["Content Pipeline<br/>(internal/content)"]
        GitOps["Git Ops<br/>(internal/gitops)"]
        Config["<strong>Config System</strong><br/>(internal/config)"]
        OFS["Overlay FS<br/>(internal/overlayfs)"]
    end

    subgraph "Config Sources (Precedence Order)"
        ENV["Environment Variables<br/>BLOGFLOW_*<br/><em>Highest priority</em>"]
        YAML["site.yaml<br/>/data/config/site.yaml<br/><em>User config</em>"]
        DEFAULTS["defaults.yaml<br/>embed.FS<br/><em>Lowest priority</em>"]
    end

    Server --> Config
    Content --> Config
    GitOps --> Config

    Config --> OFS
    OFS --> L3["/data/config/<br/>Config Layer"]
    OFS --> L4["embed.FS<br/>Defaults Layer"]
    ENV -.->|override| Config
    YAML -.->|via overlay FS| L3
    DEFAULTS -.->|compiled in| L4

    FSNotify["fsnotify watcher"] -.->|reload signal| Config
```

**Key constraint**: The config system constructs a **2-layer overlay** (config + defaults only). It does NOT use the full 4-layer overlay (theme → content → config → defaults) to prevent namespace shadowing. This is a deliberate namespace partition documented in the [Overlay Filesystem design](overlay-filesystem.md) §2.7 and §6.3.

### 2.2 Component Boundaries & Responsibilities

| Responsibility | Owned by This Component | Owned by |
|----------------|:-----------------------:|----------|
| YAML file loading and parsing | ✅ | — |
| Environment variable reading and mapping | ✅ | — |
| Config validation and error reporting | ✅ | — |
| Secret pattern detection in YAML files | ✅ | — |
| Config struct definition and typing | ✅ | — |
| Reload orchestration on file change | ✅ | — |
| Config file size enforcement | ✅ | — |
| Overlay FS layer construction | ❌ | `internal/overlayfs` |
| File system watching (fsnotify) | ❌ | `internal/gitops` |
| Secret storage and injection | ❌ | Runtime environment (K8s Secrets, env vars) |
| HTTP server startup with config values | ❌ | `internal/server` |
| Theme selection and loading | ❌ | `internal/theme` |
| Content directory scanning | ❌ | `internal/content` |

### 2.3 Data Flow

#### Happy Path — Startup Config Load

```mermaid
sequenceDiagram
    participant Main as cmd/blogflow
    participant Cfg as Config System
    participant OFS as OverlayFS (2-layer)
    participant CL as Config Layer (disk)
    participant DL as Defaults Layer (embed)
    participant Env as Environment

    Main->>Cfg: Load(ctx, configPath, defaultsFS)
    Cfg->>OFS: NewOverlayFS(configLayer, defaultsLayer)
    Cfg->>OFS: ReadFile(ctx, "site.yaml")
    OFS->>CL: Open("site.yaml")
    alt site.yaml exists on disk
        CL-->>OFS: fs.File (found)
        OFS-->>Cfg: []byte (YAML content)
    else site.yaml not on disk
        CL-->>OFS: fs.ErrNotExist
        OFS->>DL: Open("site.yaml")
        DL-->>OFS: fs.File (embedded defaults)
        OFS-->>Cfg: []byte (default YAML)
    end
    Cfg->>Cfg: CheckFileSize(≤ 1 MB)
    Cfg->>Cfg: CheckEncoding(UTF-8 only; a UTF-8 BOM is stripped)
    Cfg->>Cfg: RejectSecretPatterns(yaml content)
    Cfg->>Cfg: StrictUnmarshal(yaml → Config struct)
    Cfg->>Env: Read BLOGFLOW_* env vars
    Cfg->>Cfg: ApplyEnvOverrides(Config struct)
    Cfg->>Cfg: Validate(Config struct)
    Cfg-->>Main: *Config, nil
    Main->>Main: Pass Config to server, content, gitops
```

#### Merge Strategy

The config system uses a **two-phase unmarshal** to merge embedded defaults with user-supplied configuration:

1. **Phase 1 — Load defaults**: The defaults are the `Default()` literal in `internal/config/config.go`, which populates every field with sensible default values. Today the loader does not read `defaults/config/defaults.yaml`: the file is embedded for documentation, and a test decodes it and compares the three server timeouts with 5s, 10s and 120s, the values `Default()` is tested to hold so the two cannot drift silently. A second test checks that the file does not turn on `/metrics`: no ops port, and `metrics_public` not `true`.
2. **Phase 2 — Overlay user config**: If a disk `site.yaml` exists, it is unmarshalled **over the same `Config` struct**. Go's `yaml.v3` Decoder only overwrites fields present in the YAML document — fields absent from `site.yaml` retain their default values from Phase 1.

This means a partial `site.yaml` (e.g., containing only `site.title`) is valid: the title comes from disk, and all other fields use embedded defaults. The overlay FS determines *which file* to read (disk wins if present); the two-phase unmarshal determines *how fields are merged*.

> **Slice field semantics**: For slice fields (e.g., `allowed_events`), if the key is present in `site.yaml` it completely replaces the default — an explicit empty list `[]` clears the default, not inherits it. Operators who want defaults for slice fields must omit the key entirely. Validation: `AllowedEvents` must be non-empty when `Strategy` is `webhook`.

> **Note**: This is NOT the overlay FS merge — the overlay FS returns a single file. The field-level merge happens within the config loader by unmarshalling twice into the same struct.

#### Error Path — Validation Failure

```mermaid
sequenceDiagram
    participant Main as cmd/blogflow
    participant Cfg as Config System
    participant OFS as OverlayFS (2-layer)

    Main->>Cfg: Load(ctx, configPath, defaultsFS)
    Cfg->>OFS: ReadFile(ctx, "site.yaml")
    OFS-->>Cfg: []byte (YAML content)
    Cfg->>Cfg: StrictUnmarshal(yaml → Config struct)
    Cfg->>Cfg: Validate(Config struct)
    Note over Cfg: server.port = -1 (invalid)
    Cfg-->>Main: nil, ConfigValidationError{Field: "server.port", ...}
    Main->>Main: Log ERROR, exit(1)
```

#### Reload Path — a Content Reload Re-reads the Configuration

```mermaid
sequenceDiagram
    participant Watcher as Sync strategy (watch, poll, webhook, sidecar)
    participant Cfg as Config System
    participant OFS as OverlayFS (2-layer)
    participant Server as HTTP Server

    Watcher->>Cfg: Reload()
    Cfg->>OFS: ReadFile(ctx, "site.yaml")
    OFS-->>Cfg: []byte (updated YAML)
    Cfg->>Cfg: StrictUnmarshal + Validate
    alt validation passes
        Cfg->>Cfg: atomicSwap(oldConfig, newConfig)
        Cfg-->>Server: notify subscribers
        Note over Cfg: Metric: config_reload_total{status=success}
    else validation fails
        Note over Cfg: Keep old config active
        Note over Cfg: Log ERROR with validation details
        Note over Cfg: Metric: config_reload_total{status=failure}
    end
```

### 2.4 Data Model / Schema

#### Config Struct Definitions

The `validate:` tags are illustrative: the real structs have none, and `internal/config/loader.go` does the checks.

```go
package config

import "time"

// Config is the root configuration struct. It is immutable after construction —
// consumers receive a pointer and must not modify fields.
type Config struct {
    Site    SiteConfig    `yaml:"site"    validate:"required"`
    Content ContentConfig `yaml:"content" validate:"required"`
    Theme   ThemeConfig   `yaml:"theme"   validate:"required"`
    Server  ServerConfig  `yaml:"server"  validate:"required"`
    Cache   retired       `yaml:"cache"`
    Sync    SyncConfig    `yaml:"sync"    validate:"required"`
    Feed    FeedConfig    `yaml:"feed"    validate:"required"`
}

type SiteConfig struct {
    Title       string       `yaml:"title"       validate:"required,min=1,max=200"`
    Description string       `yaml:"description" validate:"max=500"`
    BaseURL     string       `yaml:"base_url"    validate:"required,url"`
    Language    string       `yaml:"language"    validate:"required,bcp47_language_tag"`
    Author      AuthorConfig `yaml:"author"      validate:"required"`
}

type AuthorConfig struct {
    Name  string `yaml:"name"  validate:"required,min=1,max=100"`
    Email string `yaml:"email" validate:"required,email"`
}

type ContentConfig struct {
    PostsDir      string `yaml:"posts_dir"       validate:"required,relpath"`  // restart-scoped
    PagesDir      string `yaml:"pages_dir"       validate:"required,relpath"`  // restart-scoped
    MediaDir      retired `yaml:"media_dir"`
    PostsPerPage  int    `yaml:"posts_per_page"  validate:"required,min=1,max=100"`
    DateFormat    string `yaml:"date_format"     validate:"required"`
    SummaryLength int    `yaml:"summary_length"  validate:"required,min=50,max=1000"`  // restart-scoped
}

type ThemeConfig struct {
    Name retired `yaml:"name"`
    Path retired `yaml:"path"`
}

type ServerConfig struct {
    Port              int           `yaml:"port"               validate:"required,min=1,max=65535"`  // restart-scoped
    OpsPort           int           `yaml:"ops_port"           validate:"omitempty,min=0,max=65535"`   // restart-scoped; 0 = no separate ops listener: health and readiness stay on the main port, and /metrics is not served unless metrics_public is true; 1-65535 = separate ops listener
    OpsHost           string        `yaml:"ops_host"           validate:"omitempty,ip"`                    // restart-scoped; IP address that the ops listener binds, an IPv6 zone is allowed with a link-local address, "" = every address; needs an ops port
    MetricsPort       int           `yaml:"metrics_port"       validate:"omitempty,min=0,max=65535"`   // DEPRECATED alias for ops_port (backward compatibility)
    PrivateHealth     bool          `yaml:"private_health"     validate:"omitempty"`                   // restart-scoped; serve health/readiness only on the ops port
    MetricsPublic     bool          `yaml:"metrics_public"     validate:"omitempty"`                   // restart-scoped; serve /metrics on the public port (default false; use ops_port)
    ReadTimeout       time.Duration `yaml:"read_timeout"       validate:"required,min=1s"`
    WriteTimeout      time.Duration `yaml:"write_timeout"      validate:"required,min=1s"`
    IdleTimeout       time.Duration `yaml:"idle_timeout"       validate:"required,min=1s"`
    TLSTerminated     bool          `yaml:"tls_terminated"     validate:"omitempty"`                   // restart-scoped; true when behind a TLS-terminating LB/proxy
    HSTSMaxAge        int           `yaml:"hsts_max_age"       validate:"omitempty,min=0,max=63072000"` // restart-scoped; sent only with tls_terminated; 0 sends max-age=0, which tells browsers to forget HSTS; max 63072000 = 2 years
    TrustedProxyCIDRs []string      `yaml:"trusted_proxy_cidrs" validate:"omitempty,dive,ip_or_cidr"`  // restart-scoped; site.yaml only, no environment variable. The reverse proxies whose request headers are believed: the client IP (X-Forwarded-For / X-Real-IP), the request ID (X-Request-Id) and the trace context (traceparent, tracestate, baggage). Rules in deployment-guide.md "Client IP resolution"
    CSP               CSPConfig     `yaml:"csp"`                                                      // startup-scoped; the three Content-Security-Policy source lists
    CrossOriginResourcePolicy string `yaml:"cross_origin_resource_policy" validate:"oneof=same-origin same-site cross-origin"` // restart-scoped; Cross-Origin-Resource-Policy of /static/ (default same-origin)
}

type CSPConfig struct {
    ImgSrc   []string `yaml:"img_src"`   // default ["'self'", "https:", "data:"]
    FontSrc  []string `yaml:"font_src"`  // default ["'self'", "https:"]
    StyleSrc []string `yaml:"style_src"` // default ["'self'"]
}

type SyncConfig struct {
    Strategy string        `yaml:"strategy" validate:"required,oneof=watch webhook sidecar poll"`
    // Repo is the content repository. Accepted: https://, ssh:// and the
    // scheme-less user@host:path. Everything else is refused at startup unless
    // AllowInsecureRepo is set, and credentials are never sent unencrypted.
    Repo        string   `yaml:"repo"`
    Branch      string   `yaml:"branch"`
    CloneDepth  int      `yaml:"clone_depth"`  // restart-scoped
    PollInterval string  `yaml:"poll_interval"`  // restart-scoped
    SparseDirs  []string `yaml:"sparse_dirs"`  // restart-scoped
    // AllowInsecureRepo permits http://, git://, file:// and local paths for
    // local development only. It does not permit a credential on http:// or
    // git://.
    AllowInsecureRepo bool          `yaml:"allow_insecure_repo"`
    Webhook           WebhookConfig `yaml:"webhook"`
}

type WebhookConfig struct {
    Path          string   `yaml:"path"           validate:"required_if=Strategy webhook,startswith=/"`
    Secret        string   `yaml:"-"` // NEVER from YAML — env var or its _FILE variant
    AllowedEvents []string `yaml:"allowed_events" validate:"required_if=Strategy webhook,dive,oneof=push ping"`
    BranchFilter  string   `yaml:"branch_filter"  validate:"required_if=Strategy webhook,max=250"`
    AllowedIPs    []string `yaml:"allowed_ips"` // empty = no filtering; non-empty = only listed IPs pass
    RateLimit     int      `yaml:"rate_limit"     validate:"required_if=Strategy webhook,min=1,max=100"` // per client IP per minute; two separate budgets: rejected requests and verified deliveries
    MaxBodySize   int64    `yaml:"max_body_size"` // max POST body in bytes; 0 = default
}

// **Implementation note**: `required_if=Strategy webhook` cannot be resolved via struct tags alone because `Strategy` lives in the parent `SyncConfig`, not `WebhookConfig`. Implementation must use a custom cross-struct validator registered with `validate.RegisterStructValidation` (or equivalent), applying webhook-field requirements only when `SyncConfig.Strategy == "webhook"`. The struct tags shown above document the *intent*; the enforcement mechanism is a cross-struct validator.

type FeedConfig struct {
    Enabled bool   `yaml:"enabled"`
    Type    string `yaml:"type"  validate:"oneof=atom rss"`
    Items   int    `yaml:"items" validate:"min=1,max=100"`
}
```

`server.csp` holds three source lists for the Content-Security-Policy: images, fonts and stylesheets. They are read once at startup. A reload that would change the policy logs `Content-Security-Policy change ignored until restart`. An invalid list stops startup: see [Allowing other hosts](../../theme-development.md#allowing-other-hosts) for the rules and limits, and [embedded-default-assets.md](embedded-default-assets.md) §5.4 for the policy itself.


> **Server timeout bounds.** `server.read_timeout`, `server.write_timeout` and `server.idle_timeout` must be at least 1s. `config.MinServerTimeout` is the source of truth, and `config.Validate` applies it after `site.yaml` and the `BLOGFLOW_SERVER_*_TIMEOUT` overrides are merged. There is no upper bound and no rule between the fields: a very large value is accepted and in practice means no limit (§9, decision 7). The values are restart-scoped: `server.New` copies them into the public and ops listeners once, and a reload that changes one is logged and ignored (§7.1).

> **IdleTimeout**: `IdleTimeout` controls how long keepalive connections remain open. Set independently from `ReadTimeout`/`WriteTimeout` to prevent slow-loris-style resource exhaustion; it is restart-scoped like the other two and must be at least 1s. `0` does not disable it — `net/http` then falls back to `ReadTimeout` — so the validator refuses `0` rather than accepting a value that means something else. Default 120s is appropriate for most deployments.

> **Immutability convention**: The `Config` struct returned by `Get()` is treated as immutable by convention. Fields are exported for read access but consumers MUST NOT modify the returned struct. The `atomic.Pointer` swap ensures each `Get()` returns a consistent snapshot.

> **Logging redaction**: `Config`, `SyncConfig` and `WebhookConfig` implement `slog.LogValuer`. Logged as the value of a `slog` attribute, they show a webhook secret and a repository URL as `[REDACTED]`. `fmt`, `encoding/json`, and a value inside a slice, a map or another struct are not covered (`Config` masks its own `Sync`).

> **Path validation**: Directory path fields (`PostsDir`, `PagesDir`) use a custom `relpath` validator that rejects absolute paths (no leading `/`) and paths containing `..` components. The overlay FS provides ultimate containment, but schema-level validation provides defense in depth.

A retired key of `site.yaml` has the type `retired`: it is accepted with any value, and `Load` names it in the WARN `settings without effect ignored`, unless the value is null. A feature that is built later gets a new key with its own validation, because files in use still hold the retired one.

#### YAML Schema — `site.yaml`

```yaml
site:
  title: "My Blog"
  description: "A blog about things"
  base_url: "https://blog.example.com"
  language: "en"
  author:
    name: "Author Name"
    email: "author@example.com"

content:
  posts_dir: "posts"
  pages_dir: "pages"
  posts_per_page: 10
  date_format: "January 2, 2006"
  summary_length: 200

server:
  port: 8080
  read_timeout: "5s"
  write_timeout: "10s"
  idle_timeout: "120s"

sync:
  strategy: "watch"  # "webhook" | "sidecar" | "watch"
  repo: "https://github.com/org/content.git"  # https | ssh | user@host:path
  allow_insecure_repo: false                   # dev only: also allow http/git/file/local
  webhook:
    path: "/api/webhook"
    secret: "${BLOGFLOW_WEBHOOK_SECRET}"  # rejected — must use env var
    allowed_events: ["push"]
    branch_filter: "main"
    allowed_ips: []
    rate_limit: 10
    max_body_size: 0  # 0 = default (1 MB)

feed:
  enabled: true
  type: "atom"
  items: 20
```

> **Webhook conditional validation**: Webhook-specific fields (`RateLimit`, `AllowedEvents`, `BranchFilter`) are only validated when `sync.strategy` is `webhook`. Non-webhook deployments can set these to zero/empty without validation errors.

#### Embedded Defaults — `defaults/config/defaults.yaml`

The embedded defaults provide a fully functional configuration. Every field has a sensible value. This file is compiled into the binary via `embed.FS` and serves as the lowest-priority config source.

```yaml
site:
  title: "BlogFlow"
  description: "A blog powered by BlogFlow"
  base_url: "http://localhost:8080"
  language: "en"
  author:
    name: "BlogFlow Author"
    email: "author@example.com"

content:
  posts_dir: "posts"
  pages_dir: "pages"
  posts_per_page: 10
  date_format: "January 2, 2006"
  summary_length: 200

server:
  port: 8080
  read_timeout: "5s"
  write_timeout: "10s"
  idle_timeout: "120s"

sync:
  strategy: "watch"
  webhook:
    path: "/api/webhook"
    allowed_events: ["push"]
    branch_filter: "main"
    allowed_ips: []
    rate_limit: 10
    max_body_size: 0  # 0 = default (1 MB)

feed:
  enabled: true
  type: "atom"
  items: 20
```

### 2.5 API Surface

#### Public Go API

```go
package config

import (
    "context"
    "embed"
    "io/fs"
)

// Loader loads, validates, and manages configuration.
type Loader struct {
    overlay  *overlayfs.ContextOverlayFS // 2-layer: config + defaults
    current  atomic.Pointer[Config]
    subs     []func(*Config)             // reload subscribers
    mu       sync.RWMutex                // protects subs
    logger   *slog.Logger
    metrics  *configMetrics
}

// NewLoader creates a config loader with a 2-layer overlay FS
// (config directory + embedded defaults). If configPath is empty,
// only the embedded defaults layer is used. NewLoader eagerly loads
// embedded defaults so that Get() always returns a non-nil Config,
// even before Load() is called.
func NewLoader(configPath string, defaults embed.FS, logger *slog.Logger) (*Loader, error)

// Load reads site.yaml through the overlay FS, applies env var
// overrides, validates the result, and stores it atomically. Returns
// the validated Config or an error. This is called once at startup.
func (l *Loader) Load(ctx context.Context) (*Config, error)

// Reload re-reads site.yaml, validates, and atomically swaps the
// config if valid. If validation fails, the previous config remains
// active and an error is returned. Notifies all subscribers on success.
func (l *Loader) Reload(ctx context.Context) (*Config, error)

// Get returns the current immutable Config. Safe for concurrent use.
// Get() never returns nil. Before external config is loaded via Load(),
// it returns the embedded defaults populated by NewLoader.
func (l *Loader) Get() *Config

// OnChange registers a callback invoked after a successful reload.
// Callbacks receive the new Config. Used by the HTTP server and
// content pipeline to react to config changes.
// OnChange callbacks are invoked with panic recovery — a panicking
// callback is logged at ERROR and automatically deregistered.
// Callbacks have a 5-second timeout; slow callbacks are logged at WARN.
// Returns a cancel function to deregister the callback.
func (l *Loader) OnChange(fn func(*Config)) (cancel func())

// Validate checks a Config for structural and semantic correctness.
// Returns a ConfigError with all validation failures.
// Exported for use in tests and CLI validation commands.
func Validate(cfg *Config) error
```

#### Error Types

```go
// ConfigError aggregates one or more validation failures.
type ConfigError struct {
    Errors []FieldError
}

func (e *ConfigError) Error() string // "config validation failed: 3 errors"

// FieldError describes a single validation failure.
// When Field matches a secret-pattern path (e.g., sync.webhook.secret),
// Value is automatically set to [REDACTED] by the validation logic.
// The raw secret value is never stored in FieldError.
type FieldError struct {
    Field   string // e.g., "server.port"
    Value   any    // the invalid value (redacted for secret fields)
    Message string // e.g., "must be between 1 and 65535"
}

// SecretInYAMLError is returned when a YAML file contains a value
// matching known secret patterns.
type SecretInYAMLError struct {
    Field   string
    Pattern string // e.g., "looks like a GitHub token (ghp_...)"
}
```

#### Environment Variable Mapping

Environment variables use a `BLOGFLOW_` prefix with underscore-separated paths for a curated subset of fields. The supported config overrides are exactly the keys registered in `internal/config/loader.go`'s `envMap`:

| YAML Path | Environment Variable | Example |
|-----------|---------------------|---------|
| `site.title` | `BLOGFLOW_SITE_TITLE` | `BLOGFLOW_SITE_TITLE="My Blog"` |
| `site.description` | `BLOGFLOW_SITE_DESCRIPTION` | `BLOGFLOW_SITE_DESCRIPTION="Notes on Go"` |
| `site.base_url` | `BLOGFLOW_SITE_BASE_URL` | `BLOGFLOW_SITE_BASE_URL="https://blog.example.com"` |
| `site.homepage` | `BLOGFLOW_SITE_HOMEPAGE` | `BLOGFLOW_SITE_HOMEPAGE="/about"` |
| `server.port` | `BLOGFLOW_SERVER_PORT` | `BLOGFLOW_SERVER_PORT=9090` |
| `server.read_timeout` (restart-scoped) | `BLOGFLOW_SERVER_READ_TIMEOUT` | `BLOGFLOW_SERVER_READ_TIMEOUT=10s` |
| `server.write_timeout` (restart-scoped) | `BLOGFLOW_SERVER_WRITE_TIMEOUT` | `BLOGFLOW_SERVER_WRITE_TIMEOUT=10s` |
| `server.idle_timeout` (restart-scoped) | `BLOGFLOW_SERVER_IDLE_TIMEOUT` | `BLOGFLOW_SERVER_IDLE_TIMEOUT=120s` |
| `server.tls_terminated` | `BLOGFLOW_SERVER_TLS_TERMINATED` | `BLOGFLOW_SERVER_TLS_TERMINATED=true` |
| `server.hsts_max_age` | `BLOGFLOW_SERVER_HSTS_MAX_AGE` | `BLOGFLOW_SERVER_HSTS_MAX_AGE=31536000` |
| `server.csp.img_src` (startup-scoped) | `BLOGFLOW_SERVER_CSP_IMG_SRC` | `BLOGFLOW_SERVER_CSP_IMG_SRC="'self',data:"` |
| `server.csp.font_src` (startup-scoped) | `BLOGFLOW_SERVER_CSP_FONT_SRC` | `BLOGFLOW_SERVER_CSP_FONT_SRC="'self'"` |
| `server.csp.style_src` (startup-scoped) | `BLOGFLOW_SERVER_CSP_STYLE_SRC` | `BLOGFLOW_SERVER_CSP_STYLE_SRC="'self','unsafe-inline'"` |
| `server.cross_origin_resource_policy` (restart-scoped) | `BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY` | `BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY=same-site` |
| `server.ops_port` | `BLOGFLOW_SERVER_OPS_PORT` | `BLOGFLOW_SERVER_OPS_PORT=9091` |
| `server.ops_host` (restart-scoped) | `BLOGFLOW_SERVER_OPS_HOST` | `BLOGFLOW_SERVER_OPS_HOST=127.0.0.1` |
| `server.metrics_public` | `BLOGFLOW_SERVER_METRICS_PUBLIC` | `BLOGFLOW_SERVER_METRICS_PUBLIC=true` |
| `server.metrics_port` (deprecated alias) | `BLOGFLOW_SERVER_METRICS_PORT` | `BLOGFLOW_SERVER_METRICS_PORT=9091` |
| `sync.strategy` (startup-scoped) | `BLOGFLOW_SYNC_STRATEGY` | `BLOGFLOW_SYNC_STRATEGY=webhook` |
| `sync.repo` (restart-scoped) | `BLOGFLOW_SYNC_REPO` | `BLOGFLOW_SYNC_REPO="git@github.com:org/content.git"` |
| `sync.allow_insecure_repo` (restart-scoped) | `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO` | `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true` |
| `sync.branch` (restart-scoped) | `BLOGFLOW_SYNC_BRANCH` | `BLOGFLOW_SYNC_BRANCH=main` |
| `sync.webhook.rate_limit` (startup-scoped) | `BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT` | `BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT=20` |
| `sync.webhook.allowed_ips` (startup-scoped) | `BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS` | `BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS="203.0.113.10,198.51.100.0/24"` |
| `sync.poll_interval` (with `poll` and `webhook`; ignored with other strategies, and a startup WARN says so) | `BLOGFLOW_SYNC_POLL_INTERVAL` | `BLOGFLOW_SYNC_POLL_INTERVAL=5m` |
| `sync.sparse_dirs` | `BLOGFLOW_SYNC_SPARSE_DIRS` | `BLOGFLOW_SYNC_SPARSE_DIRS="posts,pages"` |
| `sync.clone_depth` | `BLOGFLOW_SYNC_CLONE_DEPTH` | `BLOGFLOW_SYNC_CLONE_DEPTH=10` |
| `feed.type` | `BLOGFLOW_FEED_TYPE` | `BLOGFLOW_FEED_TYPE=rss` |
| `content.posts_dir` (restart-scoped) | `BLOGFLOW_CONTENT_POSTS_DIR` | `BLOGFLOW_CONTENT_POSTS_DIR=posts` |
| `content.pages_dir` (restart-scoped) | `BLOGFLOW_CONTENT_PAGES_DIR` | `BLOGFLOW_CONTENT_PAGES_DIR=pages` |
| N/A (`yaml:"-"`) | `BLOGFLOW_WEBHOOK_SECRET`, or `BLOGFLOW_WEBHOOK_SECRET_FILE` | `BLOGFLOW_WEBHOOK_SECRET=whsec_abc123` |

Git authentication environment variables used directly by `internal/gitops` are outside the configuration override `envMap` and are not listed here.

An empty variable is in one of three classes. **Unset** (`site.yaml` or the default applies): every int, bool and duration, `sync.poll_interval` included, the webhook secret, and `sync.branch` and `sync.sparse_dirs`, whose empty values would silently widen what is published or change what is served: an empty `BLOGFLOW_SYNC_BRANCH` is checked out as `main`, an empty `BLOGFLOW_SYNC_SPARSE_DIRS` as the whole repository. **Refused:** a string or list that limits who can reach BlogFlow, or what browsers may load or embed, because treating it as unset would open what only the variable closes (the webhook allowlist only with `sync.strategy: webhook`; with any other strategy it is a value, with a WARN). **Value:** every other string or list. A new variable states its class in the table test (`internal/config/env_empty_test.go`).

### 2.6 Dependencies

| Dependency | Type | Communication | Failure Behaviour |
|------------|------|---------------|-------------------|
| `internal/overlayfs` | Internal | In-process (2-layer overlay for config + defaults) | If overlay fails, config load fails; startup aborts |
| `gopkg.in/yaml.v3` | Library | In-process | Return parse error with line/column |
| `embed` (stdlib) | Library | In-process (compiled-in `defaults.yaml`) | N/A (always available) |
| `os` (stdlib) | Library | Env var reads | N/A (env vars always readable) |
| `slog` (stdlib) | Library | In-process | N/A (logging) |
| `internal/gitops` | Internal | Callback (reload trigger) | If watcher unavailable, reload disabled; log WARN |
| `github.com/go-git/go-git/v5/plumbing/transport` | Library | In-process (`transport.NewEndpoint`) | If it cannot classify a value, the value is refused; no fallback parser |

> **Go version**: the `go` directive in `go.mod` sets the minimum (see REQ-OFS-008 in the overlay filesystem design).

> **Reloads do not overlap.** A reload runs to the end before the next one starts, in every
> strategy, so the site always shows the result of the reload that started last among those that
> succeeded: a scan that read older content cannot be published after a newer one. A reload that
> has to wait still runs; a webhook delivery that waits past `server.write_timeout` loses its
> answer, not its reload.

> **Startup-scoped webhook fields.** `sync.strategy` and everything under `sync.webhook` —
> `path`, `allowed_events`, `allowed_ips`, `branch_filter`, `rate_limit`, `max_body_size` and
> the secret — keep the value the process read at startup: the webhook handler is built from
> them once. A reload that changes one applies it nowhere, so BlogFlow logs one WARN per
> changed value, in the same shape as the server fields: `sync.strategy change ignored until
> restart`, or `sync.webhook.allowed_ips change ignored until restart` when both the running and
> the reloaded strategy are webhook. If the reloaded configuration names another strategy, only
> the `sync.strategy` line appears, and the old webhook settings stay in force. The `allowed_ips` and secret lines carry no values — neither entries nor
> counts, and no value, length or digest for the secret — because an entry can be one person's
> address. A different spelling of the same list (`10.0.0.1` and `10.0.0.1/32`, order, host
> bits, duplicates, spaces, `nil` against `[]`), another order of the same events or a repeat,
> and `max_body_size: 0` against the 1 MiB default are not changes. The WARN only appears when
> a reload actually happens, so its absence proves nothing: restart after every change.

> **Restart-scoped sync fields.** `sync.repo`, `sync.branch` and `sync.allow_insecure_repo` are validated through the ordinary reload path, and the handlers do pick up new values, but the sync path captures the target at startup: the bootstrap clone in `cmd/blogflow/bootstrap.go` and the strategy's pull target are fixed for the life of the process. A reload that changes `sync.repo` or `sync.branch` logs `sync.repo change ignored until restart` (or the `sync.branch` twin) once per distinct configured value, and only when a restart would actually apply the change — a value supplied by `--content-repo` or `--content-branch` still wins after a restart, so a differing file value is not reported. While the process is still pulling an unencrypted or local repository, every successful reload also logs the `insecure content repository` WARN, keyed on the running target and not on the reloaded opt-in, because the opt-in cannot take effect until a restart either. Dropping the opt-in while `site.yaml` still names an unencrypted repository makes the reload fail validation: the old configuration stays active and `config reload failed` is logged. `sync.poll_interval` is read at startup too: where the interval runs, a reload that changes it logs `sync.poll_interval change ignored until restart`. Treat all of these as restart-scoped, like `search.enabled` (`001-full-text-search.md`), and never document a restart as optional for them. Tracking: #379.

> **Listeners, HSTS and the git puller.** A reload that changes `server.port`, `server.ops_port`, `server.ops_host`, `sync.clone_depth` or `sync.sparse_dirs` logs `<setting> change ignored until restart`, and one that would change the `Strict-Transport-Security` header (from `server.tls_terminated` and `server.hsts_max_age`) logs `Strict-Transport-Security change ignored until restart`. A reload that changes `content.posts_dir`, `content.pages_dir` or `content.summary_length` logs the same kind of line (the content scanner is built at startup), and one that changes `feed.enabled` logs `feed.enabled change ignored until restart — the /feed.xml route is fixed at startup` (the page feed link follows the value the router was built with; `feed.type` and `feed.items` do change on a reload and log nothing). Not reported: `server.port` when `--port` is set, `server.hsts_max_age` without `server.tls_terminated`, `metrics_port` renamed to `ops_port` with the same number, the same `sparse_dirs` entries in another order or spelling, another spelling of the same `ops_host`, `::` in place of no value, `ops_host` when the ops port itself is added or removed (the `server.ops_port` line reports that), the two `sync` values when the process started without a repository, `content.posts_dir` or `content.pages_dir` when only the trailing slash differs (the comparison cleans both), and a reload that changes only `feed.type` or `feed.items`. A changed `server.cross_origin_resource_policy` logs the same kind of line.

> **Reload rate contract**: the active sync strategy decides when the configuration is read again, and the loader adds no interval of its own. The watch strategy waits for 500 ms without a further change; the poll and webhook strategies reload on their worker when a pull changed content or an earlier attempt failed. A delivery starts a webhook pull, at least 10 s after the start of the one before; with `sync.poll_interval`, either strategy also pulls when that time has passed since the end of its last pull ([guide](../../deployment-guide.md#webhook-with-poll_interval)). Without a puller, the webhook strategy reloads once per accepted delivery, bounded by `sync.webhook.rate_limit` per client address; the sidecar strategy has its own contract (`overlay-filesystem.md`). The loader serialises reloads, so two callers cannot parse and swap at once, but it does not merge them: each call that arrives is served in turn.

### 2.7 Content Integrity & Isolation

**Config layer isolation**: The config system constructs its own 2-layer overlay FS using only the config directory and embedded defaults. It deliberately excludes the theme and content layers. This prevents a compromised content or theme repository from injecting or overriding a `site.yaml` file that alters engine behavior. The isolation boundary is enforced in `NewLoader` — it calls `overlayfs.NewOverlayFS(configLayer, defaultsLayer)` directly, never `overlayfs.NewFromPaths` which constructs the full 4-layer stack.

**Strict unmarshalling**: YAML parsing uses `yaml.v3` with `KnownFields(true)`, which rejects any key not defined in the Config struct. This prevents typosquatting attacks (e.g., `servr.port` silently ignored) and blocks injection of unexpected fields.

**Secret pattern detection**: Before unmarshalling, the raw YAML bytes are scanned for patterns known to be secrets:
- GitHub tokens: `ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_`
- GitHub fine-grained PATs: `github_pat_`
- GitLab tokens: `glpat-`
- Slack tokens: `xoxb-`, `xoxp-`
- OpenAI / generic API keys: `sk-`
- Generic secrets: strings matching `-----BEGIN.*PRIVATE KEY-----`
- AWS keys: strings matching `AKIA[0-9A-Z]{16}`
- Connection strings: `dsn://`, `postgres://`, `mysql://`, `redis://`
- Keyword patterns: `password`, `secret`, `token`, `credential`, `apikey`, `api_key` appearing as YAML values
- Webhook secret placeholders: `${BLOGFLOW_WEBHOOK_SECRET}` (operator mistake — meant to use env var, accidentally put in YAML)

> **Note**: This list is intentionally non-exhaustive. It is supplemented by a recommended git pre-commit hook (e.g., gitleaks) for broader coverage.

If any pattern is detected, config loading fails with a `SecretInYAMLError` directing the operator to use environment variables instead.

**File size limit**: Config files larger than 1 MB are rejected before parsing. This prevents resource exhaustion from a maliciously large config file placed in the config volume.

---

## 3 · Functional Test Scenarios

### 3.1 Happy-Path Scenarios

| # | Scenario | Precondition | Action | Expected Result |
|---|----------|--------------|--------|-----------------|
| 1 | Load config from disk | `site.yaml` exists in config layer with valid content | `Load(ctx)` | Returns Config with values from `site.yaml` |
| 2 | Load embedded defaults | No `site.yaml` on disk | `Load(ctx)` | Returns Config with embedded default values |
| 3 | Disk config overrides defaults | `site.yaml` on disk has `server.port: 9090`, defaults has `8080` | `Load(ctx)` | `Config.Server.Port == 9090` |
| 4 | Env var overrides YAML | `site.yaml` has `port: 8080`, env has `BLOGFLOW_SERVER_PORT=3000` | `Load(ctx)` | `Config.Server.Port == 3000` |
| 5 | Env var overrides defaults | No `site.yaml` on disk, env has `BLOGFLOW_SITE_TITLE="Custom"` | `Load(ctx)` | `Config.Site.Title == "Custom"` |
| 6 | Secret loaded from env | `BLOGFLOW_WEBHOOK_SECRET=whsec_abc` | `Load(ctx)` | `Config.Sync.Webhook.Secret == "whsec_abc"` |
| 7 | Duration parsing | YAML has `read_timeout: "5s"` | `Load(ctx)` | `Config.Server.ReadTimeout == 5 * time.Second` |
| 8 | Bool parsing from env | `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true` | `Load(ctx)` | `Config.Sync.AllowInsecureRepo == true` |
| 9 | Config reload success | Valid `site.yaml` changes on disk | `Reload(ctx)` | Returns new Config; subscribers notified |
| 10 | Subscriber notification | Subscriber registered via `OnChange` | Successful `Reload(ctx)` | Subscriber callback invoked with new Config |
| 11 | Get returns current config | Config loaded successfully | `Get()` | Returns same Config pointer loaded earlier |
| 12 | Partial site.yaml | Disk `site.yaml` has only `site.title`, rest uses defaults | `Load(ctx)` | Title from disk, all other values from defaults |

### 3.2 Edge Cases & Error Scenarios

| # | Scenario | Input / Condition | Expected Behaviour |
|---|----------|-------------------|--------------------|
| 1 | Invalid YAML syntax | Malformed YAML (missing colon) | Return parse error with line number |
| 2 | Unknown YAML field | `site.yaml` contains `servr: ...` (typo) | Return an error that names the line and the section, not the key (in a file up to 64 KiB) (strict unmarshalling) |
| 3 | Invalid port number | `server.port: -1` | Return `FieldError{Field: "server.port", Message: "must be between 1 and 65535"}` |
| 4 | Port out of range | `server.port: 70000` | Return `FieldError{Field: "server.port"}` |
| 5 | Missing required field | `site.yaml` with no `site.title` and no default | Return `FieldError{Field: "site.title", Message: "required"}` |
| 6 | Invalid URL | `base_url: "not-a-url"` | Return `FieldError{Field: "site.base_url"}` |
| 7 | Invalid email | `author.email: "notanemail"` | Return `FieldError{Field: "site.author.email"}` |
| 8 | Secret in YAML (GitHub token) | `site.yaml` contains `ghp_abc123...` | Return `SecretInYAMLError`; config NOT loaded |
| 9 | Secret in YAML (private key) | `site.yaml` contains `-----BEGIN RSA PRIVATE KEY-----` | Return `SecretInYAMLError`; config NOT loaded |
| 10 | Secret placeholder in YAML | `webhook.secret: "${BLOGFLOW_WEBHOOK_SECRET}"` | Return `SecretInYAMLError` — meant for env var, not YAML |
| 11 | Config file too large | `site.yaml` is 2 MB | Return error: "config file exceeds 1 MB limit" |
| 12 | Config file is directory | Path resolves to a directory, not a file | Return error: "site.yaml is a directory" |
| 13 | Invalid duration string | `read_timeout: "five seconds"` | Return parse error for duration field |
| 14 | Negative duration | `read_timeout: "-1s"` | Return `FieldError{Field: "server.read_timeout"}` |
| 15 | Reload with invalid config | `site.yaml` changes to invalid content | `Reload` returns error; previous config remains active |
| 16 | Reload with missing file | `site.yaml` deleted from disk | Falls back to embedded defaults; reload succeeds |
| 17 | Invalid sync strategy | `strategy: "daemon"` | Return `FieldError{Field: "sync.strategy", Message: "must be one of: watch, webhook, sidecar, poll"}` |
| 18 | Env var with invalid type | `BLOGFLOW_SERVER_PORT=abc` | Return error: "cannot parse env var BLOGFLOW_SERVER_PORT as int" |
| 19 | Concurrent Get during Reload | Multiple goroutines call `Get()` while `Reload()` runs | No race; `Get()` returns either old or new config atomically |
| 20 | Empty config file | `site.yaml` exists but is 0 bytes | Falls through to embedded defaults (empty file yields zero-value struct, defaults fill in) |
| 21 | Invalid feed type | `feed.type: "json"` | Return `FieldError{Field: "feed.type", Message: "must be one of: atom, rss"}` |
| 22 | Webhook secret too short | `BLOGFLOW_WEBHOOK_SECRET=abc` (< 32 bytes) | Return `FieldError{Field: "sync.webhook.secret", Message: "must be ≥ 32 bytes (256 bits)"}` — startup fails |
| 23 | Logging Config does not expose secrets | Config loaded with webhook secret set | `slog.AnyValue(cfg)` output does not contain the literal webhook secret value |
| 24 | Webhook secret too short — FieldError.Value redacted | `BLOGFLOW_WEBHOOK_SECRET` set to `"short"` | `FieldError` with `Value="[REDACTED]"`, not the actual secret |
| 25 | Quoted glob in YAML not rejected | `branch_filter: "feature/*"` in `site.yaml` | Config loads successfully — quoted `*` is not treated as a YAML alias |
| 26 | Unencrypted repository URL | `sync.repo: "http://host/org/content.git"` | `FieldError{Field: "sync.repo", Value: "[REDACTED]"}`; startup exits 1. Accepted only with `sync.allow_insecure_repo: true` |
| 27 | Credential on an unencrypted repository URL | `sync.repo: "http://user:token@host/org/content.git"`, or `git://user:pw@…` | Refused with or without the opt-in, and never sent. The same check runs on `--content-repo` and before the bootstrap clone. A later fetch relies on those checks for the configured URL |
| 28 | Token over an unencrypted repository | `sync.repo: "http://host/…"` with `BLOGFLOW_GIT_TOKEN` or `BLOGFLOW_GIT_TOKEN_FILE` set | Refused with or without the opt-in; the message names the token variables, never the URL |
| 29 | Empty env var for an int, bool or duration field, or for `sync.branch` / `sync.sparse_dirs` | `BLOGFLOW_SERVER_READ_TIMEOUT=`, `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=`, `BLOGFLOW_SYNC_BRANCH=`, `BLOGFLOW_SYNC_SPARSE_DIRS=` | Treated as unset: the value from `site.yaml` or the default applies — for `sync.sparse_dirs`, the whole repository when `site.yaml` sets no list — and one WARN `empty env vars ignored` names the variables. The empty value would silently widen what is published or change what is served. A value of only spaces is still an error for the typed fields; a `BLOGFLOW_SYNC_SPARSE_DIRS` is refused when it names no directory (spaces, commas or dot forms such as `posts/..`) or holds an absolute or traversing entry (`/`, `../etc`), which used to load |
| 30 | Server timeout below the floor | `read_timeout: "200ms"` | `server.read_timeout: must be at least 1s (got 200ms)`; startup exits 1, or a reload keeps the running config |
| 31 | Server timeouts changed on reload | `site.yaml` changes `idle_timeout` | Reload succeeds and `Get()` returns the new value, but both listeners keep the startup value. One WARN per changed field: `server.idle_timeout change ignored until restart` |
| 32 | Empty env var for a CSP list | `BLOGFLOW_SERVER_CSP_IMG_SRC=` | Error `env var BLOGFLOW_SERVER_CSP_IMG_SRC is set but lists no sources`; startup exits 1 |
| 33 | Webhook path that the public listener answers with 404 | `sync.webhook.path: /metrics` (or `/metrics/`, `//metrics`, `/%6Detrics`), `/healthz`, `/readyz` or `/readyz/content`, with `sync.strategy: webhook` | `/metrics` is refused whatever `metrics_public` is: `sync.webhook.path: must not be /metrics, which is reserved for metrics; use another path, for example /api/webhook, and change the webhook URL at your Git provider too`. The three health paths are refused only with `server.private_health: true`: startup exits 1, and a reload keeps the running configuration. With `false` they load. `/metrics-hook`, `/metrics/hook` and `/api/metrics` load; so does `/metrics` with `sync.strategy: watch`. The same refusal applies to a path outside the allowed form (row 46), and the operator-facing rule and examples live in the [deployment guide](../../deployment-guide.md#private-health--isolate-probes-from-public-traffic), under the webhook-path paragraph |
| 34 | Request ID and trace headers from an unlisted peer | A peer outside server.trusted_proxy_cidrs sends X-Request-Id, traceparent, tracestate and baggage | None of the sent values reaches a handler. The response, the access log and the request header carry one new UUID v4. The span is a new root with no parent and no link, and the request context holds no baggage |
| 35 | Trusted proxies changed on reload | site.yaml changes server.trusted_proxy_cidrs | Reload succeeds and Get() returns the new list, but the process keeps trusting the startup list, including a proxy that was removed. One WARN: server.trusted_proxy_cidrs change ignored until restart. A different spelling of the same list (10.0.0.1 and 10.0.0.1/32, order, duplicates) does not warn |
| 36 | Webhook settings changed on reload | `site.yaml` changes `sync.strategy` or, with the webhook strategy running, any value under `sync.webhook` (path, allowed_events, allowed_ips, branch_filter, rate_limit, max_body_size) | Reload succeeds and Get() returns the new values, but the running webhook handler keeps the ones it was built from. One WARN per changed value, once until the value changes again, and again after a value returns to the running one and changes away again: `sync.strategy change ignored until restart`, `sync.webhook.allowed_ips change ignored until restart` with no fields, and the twins for the other keys with `running_webhook_…` and `config_webhook_…`. The webhook rows appear only while both the running and the reloaded strategy are webhook; a reloaded configuration that names another strategy gives only the sync.strategy line, and the old webhook settings stay in force. Another spelling of the same address list, another order of the same events, a repeated event and `max_body_size: 0` against 1048576 do not warn |
| 37 | Secret file rotated while running | `BLOGFLOW_WEBHOOK_SECRET_FILE` names a file whose contents were replaced | Reload succeeds and Get() returns the new secret, but the running handler keeps the old one: deliveries signed with the old secret are still `200` and deliveries signed with the new one are `401` until the process restarts. One WARN: `sync.webhook.secret change ignored until restart`, with no value, length or digest. A file that is missing, unreadable or shorter than 32 bytes after trimming fails the whole reload (`config reload failed`), the running configuration and secret stay, and no drift row fires |
| 38 | Webhook allowlist variable without an address | `sync.strategy: webhook` and `BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS=` (or only commas and spaces) | Refused: startup exits 1, and a reload keeps the running configuration |
| 39 | Costly or unsafe structure | A key that is a list or a mapping, an alias, or too many keys | Return an error, exit code 1; a reload keeps the running configuration |
| 40 | Port, HSTS, puller, content or feed setting changed on reload | `site.yaml` changes `server.port`, `server.ops_port`, `server.ops_host`, `server.cross_origin_resource_policy`, `server.tls_terminated`, `server.hsts_max_age`, `sync.clone_depth`, `sync.sparse_dirs`, `content.posts_dir`, `content.pages_dir`, `content.summary_length` or `feed.enabled` | Reload succeeds, the process keeps the startup value and logs a WARN as described in the note "Listeners, HSTS and the git puller" in [2.6 Dependencies](#26-dependencies) |
| 41 | Ops host variable without an address | `BLOGFLOW_SERVER_OPS_HOST=` (or only spaces) | Refused: startup exits 1, and a reload keeps the running configuration |
| 42 | A second YAML document | A `site.yaml` holds one YAML document; a file that holds only comments uses the defaults | Refused: the line the decoder reports for that document is named, and none is named when the decoder reports none. A document that is empty (`---` alone, or `~`) is accepted. A second document whose first token is a scanner error is refused by the first-document parse as `not valid YAML near line N`. Startup exits 1, and a reload keeps the running configuration. The error holds no value of the file. The messages and the empty exception are in §5.4 and in `TestLoad_SiteYAMLErrorsHoldNoValue`. |
| 43 | A document that is empty | A trailing `---` with nothing after it; `---` and `~` between documents | Not a second document: the settings of the first document load. A null document between the first and a real second does not excuse it: the real second is refused by the rule in row 42 |
| 44 | A file that holds only comments | `site.yaml` holds comments and whitespace only | The defaults apply, as they do for an empty file; the `config file loaded` line is logged |
| 45 | A file that is not UTF-8 | `site.yaml` saved as UTF-16, with or without a byte order mark, in either byte order; invalid UTF-8; a zero byte | Refused: `site.yaml is not UTF-8, or holds a zero byte: save the file as UTF-8, without a zero byte (a UTF-8 byte order mark is allowed); a UTF-16 file is not read`. A UTF-8 byte order mark is stripped first and still accepted, and the secret scan sees the bytes without it |
| 46 | Webhook path outside the allowed form | `sync.webhook.path: /hook{x}` (or `//hook`, `/hooks/../blog`, `/hook?a=1`, `/hook%zz`, `/healthz/{$}`, `/{1x}`, `/a/{x}/b`, `/hook+a`, `/wéb`), with `sync.strategy: webhook` | Refused: `sync.webhook.path: must be / or a path of segments of letters, digits, -, _, . and ~, optionally ending in one {name} or {name...} wildcard whose name starts with a letter or _, and may end in one trailing /; use another path, for example /api/webhook, and change the webhook URL at your Git provider too`. Startup exits 1, and a reload keeps the running configuration. The check runs after the reserved-path check, so a path that is both malformed and blocked (for example `//metrics`) keeps the reserved-path message. The operator-facing rule and the upgrade row live in the deployment guide; the guarantee is in §5.3 |

### 3.3 Integration Test Boundaries

| Integration Point | Real in Tests | Mocked in Unit Tests | Notes |
|-------------------|:------------:|:-------------------:|-------|
| `internal/overlayfs` | ✅ in integration | ✅ via `fstest.MapFS` in unit | Integration tests use real 2-layer overlay with `t.TempDir()` |
| `embed.FS` (defaults) | ✅ | — | Use `fstest.MapFS` as stand-in for unit tests |
| Environment variables | ✅ via `t.Setenv()` | ✅ via `t.Setenv()` | `t.Setenv` provides test isolation |
| `internal/gitops` (reload trigger) | ❌ | ✅ | Test `Reload()` directly; mock the watcher |
| `internal/server` (config consumer) | ❌ | ✅ | Server tested separately with provided Config |
| Filesystem (config layer) | ✅ in integration | ✅ via `fstest.MapFS` | Integration tests write real YAML files to `t.TempDir()` |

### 3.4 Acceptance Criteria Mapping

| Acceptance Criterion | Test Scenario(s) | Coverage |
|----------------------|-------------------|----------|
| Config loads from YAML through overlay FS | §3.1 #1, #2, #3 | ✅ Covered |
| Env vars override YAML values | §3.1 #4, #5, #8 | ✅ Covered |
| Embedded defaults provide zero-config operation | §3.1 #2 | ✅ Covered |
| Startup validation fails fast | §3.2 #1–#7, #13, #14, #17 | ✅ Covered |
| Secrets rejected in YAML files | §3.2 #8, #9, #10 | ✅ Covered |
| Config reloads on file change | §3.1 #9, #10, §3.2 #15, #16 | ✅ Covered |
| Strict YAML unmarshalling | §3.2 #2 | ✅ Covered |
| Config file size limit enforced | §3.2 #11 | ✅ Covered |
| Thread-safe concurrent access | §3.2 #19 | ✅ Covered |

---

## 4 · Performance

### 4.1 Expected Load Profile

Configuration loading is an infrequent, cold-path operation. It happens once at startup and again as the first part of each content reload. It is **not** on the hot path for HTTP request serving, except in one shape: a webhook install without a puller reloads, and so re-reads the configuration, on the request goroutine of an accepted delivery.

| Operation | Frequency | Duration Budget |
|-----------|-----------|----------------|
| Startup load | Once per process start | ≤ 50 ms |
| Reload (per content reload) | Per strategy, see the reload rate contract in §2.6 | ≤ 50 ms |
| `Get()` (hot path) | Every HTTP request (via subsystem) | ≤ 10 ns (atomic pointer load) |

### 4.2 Latency Targets

| Percentile | Target | Measurement Point |
|------------|--------|-------------------|
| p50 | ≤ 5 ms | `Load()` / `Reload()` — YAML parse + validate |
| p95 | ≤ 20 ms | `Load()` / `Reload()` — includes disk I/O |
| p99 | ≤ 50 ms | `Load()` / `Reload()` — worst case cold disk |

`Get()` is an atomic pointer load — effectively 0 latency, not benchmarked.

### 4.3 Throughput Targets

Config loading is not throughput-sensitive. The system loads config once at startup and reloads only when the active sync strategy does, which bounds it per strategy: a watched change waits for 500 ms of quiet, a poll at most once per interval, a webhook pull at least 10 s apart, and a webhook without a puller once per accepted delivery.

- **Sustained**: Not applicable (not a throughput-driven component)
- **Burst**: Bounded by the strategy: with a puller at most one per pull that changed content or follows a failed attempt, pull starts at least 10 s apart; without one, one per accepted delivery, within `rate_limit` per address; 500 ms of quiet for the watch strategy
- **`Get()` throughput**: Millions/sec — atomic pointer load, no contention

### 4.4 Scaling Strategy

The config system is a **singleton** within the BlogFlow process. It does not scale independently. Memory usage is constant (a single `Config` struct, ~2 KB). There is no scaling bottleneck because:

- `Get()` is a lock-free atomic pointer load — scales to any number of goroutines
- `Load()`/`Reload()` is single-threaded and infrequent
- YAML parsing is CPU-bound but completes in single-digit milliseconds for a <1 MB file

### 4.5 Resource Budgets

| Resource | Budget per Replica | Notes |
|----------|-------------------|-------|
| CPU | Negligible (< 0.1% of startup CPU) | Single YAML parse at startup |
| Memory | ~4 KB | Config struct + overlay FS references |
| Storage | 0 (reads from existing volumes) | No writes |

### 4.6 Performance Test Plan

**Benchmark suite** (`config_bench_test.go`):

| Benchmark | Description | Pass Threshold |
|-----------|-------------|---------------|
| `BenchmarkLoad_Defaults` | Load config from embedded defaults only | ≤ 5 ms/op |
| `BenchmarkLoad_DiskOverride` | Load config from disk YAML + defaults merge | ≤ 10 ms/op |
| `BenchmarkLoad_WithEnvOverrides` | Load with 10 env var overrides applied | ≤ 10 ms/op |
| `BenchmarkGet_Concurrent` | 8 goroutines calling `Get()` in parallel | ≤ 50 ns/op, no race |
| `BenchmarkReload` | Full reload cycle (read + parse + validate + swap) | ≤ 20 ms/op |
| `BenchmarkValidate` | Validate a fully populated Config struct | ≤ 1 ms/op |

Benchmarks run on every PR via `go test -bench=. -benchmem -count=5 ./internal/config/...`.

---

## 5 · Security

### 5.1 Authentication & Authorization

The config system does not handle authentication or authorization. It is an internal component that reads local files and environment variables. Access control is enforced at two levels:

- **Filesystem permissions**: The config volume (`/data/config/`) is mounted with read-only permissions for UID 65532 (nonroot). The BlogFlow process cannot modify its own config files.
- **Environment variable injection**: Secrets are injected by the container runtime (K8s Secrets, Docker secrets, systemd EnvironmentFile). The config system only reads them — it cannot modify or exfiltrate them.

### 5.2 Data Classification & Encryption

| Data Element | Classification | Encrypted at Rest | Encrypted in Transit |
|-------------|----------------|:-----------------:|:--------------------:|
| `site.yaml` (user config) | Internal | N/A (filesystem) | N/A (local read) |
| `defaults.yaml` (embedded) | Public | N/A (compiled in) | N/A (local read) |
| `BLOGFLOW_WEBHOOK_SECRET` / `BLOGFLOW_WEBHOOK_SECRET_FILE` | Confidential | ✅ (K8s Secret / KMS) | N/A (env var or mounted file, in-memory) |
| `BLOGFLOW_GIT_TOKEN` | Confidential | ✅ (K8s Secret / KMS) | N/A (env var, in-memory) |
| Config struct (in-memory) | Internal | N/A (runtime memory) | N/A (not transmitted) |

### 5.3 Input Validation & Sanitization

**YAML input validation** (defense-in-depth layers):

| Layer | Check | Implementation | Threat Mitigated |
|-------|-------|---------------|-----------------|
| 1 | File size limit | `len(bytes) ≤ 1 MB` before parsing | Resource exhaustion via large config |
| 2 | Encoding check | A UTF-8 byte order mark is stripped; the file is refused when it is not valid UTF-8 or holds a zero byte | A secret hidden from the byte scan by a UTF-16 file, which yaml.v3 would otherwise decode |
| 3 | Secret pattern scan | Regex scan of raw bytes before parsing | Accidental secret commit to config repo |
| 4 | Structure check on the parsed tree | `yamlsafe.Parse`: no alias, no `%TAG` directive, a budget on pairs of keys | Resource exhaustion while decoding |
| 5 | Strict unmarshalling | `yaml.Decoder.KnownFields(true)` | Typosquatting, unexpected field injection |
| 6 | Struct tag validation | `validate:"required,min=1,max=65535"` etc. | Out-of-range values, missing required fields |
| 7 | Semantic validation | Custom rules (e.g., `server.ops_port ≠ server.port`, `server.ops_host` needs an ops port, `search.max_query_length ≥ search.min_query_length`) | Logically inconsistent configurations |
| 8 | Repository transport and credential rule | `ValidateRepoURL` → `CheckRepoURLCredentials` over go-git's own `transport.NewEndpoint` | A git token or a URL credential sent over an unencrypted transport, a query or fragment in the URL, and a URL that would silently be read as a local path |

**Repository URL guarantee.** `sync.repo`, `BLOGFLOW_SYNC_REPO` and
`--content-repo` are governed by one decision (`CheckRepoURLCredentials`), used by
config validation, the `--content-repo` check and the bootstrap clone. The fetch
path uses it on the URL the checkout was cloned from (see the saved-origin rule
below); every shipped caller validates the configured URL before a fetch can run:

- **G1 — one source of truth.** The transport class comes from go-git's own
  endpoint parser, the one go-git uses to build the endpoint for clone and fetch.
  The hand-written rules on top of it only refuse more (surrounding whitespace,
  `?` and `#`, a missing host, and the two scp-style shapes in G5), so a go-git
  upgrade changes the classification in the same commit.
- **G2 — agreement with dispatch.** A value is accepted only when go-git will
  dispatch it over the transport the rule assumed: `https`, `ssh` or scheme-less
  `user@host:path` for the encrypted class, `http`/`git` for the plaintext class
  that needs the opt-in, `file` for the local class. Validation happens before a
  URL is handed to go-git; `internal/gitops` itself refuses only ambiguous
  `scheme://` values (`checkRepoURL`) and trusts its caller for the rest.
- **G3 — credentials.** This version sends no credential from the configuration,
  the environment or a checkout's `.git/config` over an unencrypted transport: a
  plaintext URL carrying a username or password, and any plaintext URL while a git
  token is configured, are refused with or without the opt-in, and so is a value
  with a query or fragment on every transport. The guarantee is per version, not
  per volume: v0.5.0 on the same content volume keeps fetching
  from the URL saved in `.git/config` with the configured token, which is why the
  saved-origin rule below rewrites that URL and why the upgrade and rollback steps
  cover both the volume and the deployment's settings.
- **G4 — no echo.** Inside `internal/config`, no message, `FieldError.Value`, log
  attribute or span attribute carries any part of the value; messages name only
  `http`, `https`, `ssh`, `git` and `file`, and errors from go-git's parser are
  replaced rather than wrapped. Callers outside the package do log a sanitized
  URL.
- **G5 — fail closed.** Every path that cannot classify a value refuses it, and a
  value with `?` or `#` (or `%3F`, `%23` in an http(s) path) is refused too. A
  value that differs from its trimmed form is refused before go-git is asked,
  because go-git would read it as a filesystem path. Two scheme-less shapes go-git
  accepts are refused as well, because the credential ends up in the wrong field:
  a user name containing `:` (`user:pw@host:path`, where go-git reads `user:pw` as
  the ssh login) and a path containing `@` (`token:x-oauth-basic@host`, where
  go-git reads the token as the ssh host). Both would be dialled and could appear
  in a dial error, so both are refused with the malformed message.

The decision is taken on the value as configured. Further down, the pull path
rewrites an http(s) URL that carries userinfo into the same URL without it and
passes the credential as auth instead; that rewrite never changes the class, and
the credential refusal has already happened by then, so the two layers cannot
disagree about a value that is accepted.

**Webhook path guarantee.** `sync.webhook.path` (site.yaml only) is governed by
one form rule (`webhookPathFormOK`), checked in `config.Validate` after the
reserved-path check. The allowed shape is `/` or `/` + segments of letters,
digits, `-`, `_`, `.` and `~` (a whole segment may not be `.` or `..`),
optionally ending in one `{name}` or `{name...}` wildcard whose name is a valid
ASCII Go identifier, and at most one trailing `/`. Two consequences follow from
the shape, and together they are the guarantee:

- **W1 — one string, three viewers.** An accepted value contains no `%` and no
  `?` and no empty or `.`/`..` segment, so `url.PathUnescape` and `path.Clean`
  are the identity on it (modulo one trailing `/`, which `webhookPathAsGuardSees`
  drops and the router keeps as a subtree). The validator, the public-path guard
  and the router's pattern parser therefore all see the same string; there is no
  decode step that could make one of them route a delivery somewhere another
  refuses or panics on.
- **W2 — accepted means registerable and deliverable.** Every accepted shape is
  a pattern the router parses without panicking (no unclean path, no malformed
  or non-final wildcard, no wildcard name the parser rejects), and a delivery to
  the configured path reaches the webhook handler (no query, no undecodable
  escape, no `{$}` that matches only a path the guard 404s). The registration
  test in `internal/server` registers every accepted form through the real
  `RegisterRoutes`; the refused forms are refused by `Validate`, so a refused
  value never reaches registration.

The operator-facing rule, its examples and the upgrade row live in the
deployment guide (row 46 above points there); this section holds the contract
and the guarantee, not the operator prose.

**Saved-origin rule.** A checkout's `.git/config` holds the URL it was cloned from,
and older versions fetch from that URL and not from the configured one. Before the
fetch, a pull therefore decides (one function, `planSavedRemote`):

- the configured URL is used for every fetch, except when the saved URL is an
  `https://` URL that carries the only credential available for the same
  repository;
- a saved `http://` or `git://` URL is replaced with the configured URL, in one
  `SetConfig` write, whenever the configured URL is not itself `http://` or
  `git://` — a local path counts as safe here, and no text may call it encrypted;
- the write happens before the fetch, so a failed fetch still leaves a safe origin;
- the result is read back. go-git writes the pre-rewrite URL when an `insteadOf`
  rule matches, so a write can silently do nothing; the read-back is what tells the
  two apart, and a failure is warned once, not fatal;
- a credential saved in an `http://` URL is removed where `.git/config` is
  writable; a saved `https://` credential is left in place unless other auth is
  configured, because it may be the only copy.

Off Windows, `C:/path` is an SSH remote on host `C` because that is how git reads
it; the classifier follows, so the value is accepted and the connection attempt
is what fails. No special case exists for it.

**Environment variable validation:**

| Check | Implementation | Threat Mitigated |
|-------|---------------|-----------------|
| Type conversion | `strconv.Atoi`, `time.ParseDuration`, `strconv.ParseBool` | Type confusion from string env vars |
| Same struct tag validation | Env-overridden fields pass through the same `Validate()` | Env vars bypassing YAML validation |
| Prefix enforcement | Only `BLOGFLOW_*` vars are read | Namespace collision with other process env vars |
| Webhook secret entropy | `BLOGFLOW_WEBHOOK_SECRET` must be ≥ 32 bytes (256 bits) | Trivially brute-forceable HMAC secret; startup fails with clear error if too short |

### 5.4 Content Integrity

**Config isolation from content/theme repos**: The most critical security property of the config system is that it reads ONLY from the config and defaults layers. A compromised content or theme repository cannot inject a `site.yaml` that changes the server port, disables webhook signature verification, or alters sync behavior. This is enforced architecturally — `NewLoader` constructs a 2-layer overlay, not a 4-layer overlay.

**YAML input rules**: `site.yaml` must be valid UTF-8 with no zero byte — a
UTF-8 byte order mark is allowed and is stripped once before the checks. One
document is read: a document after the first is refused, whatever it holds,
unless it is empty (`---` alone, or `~`); a file that holds only comments uses
the defaults. Anchors (`&name`) are allowed, and plain text such as `Q &A` or
`feature/*` inside a value is accepted. The 1 MB file size limit and a budget
on pairs of keys bound what is left to decode.

This block is the arm-keyed home of the alias and second-document refusal
texts. Each arm is keyed to a code arm and to a named row of
`TestLoad_SiteYAMLErrorsHoldNoValue` in `internal/config/yamlerrors_test.go`.
No other document quotes an arm's
condition; each states the guarantee and points here.

| Arm | Shape | Text printed | Line | Canary row |
|---|---|---|---|---|
| A1 | an alias in the first document whose anchor is already defined above it | `line N: YAML aliases (*name) are not allowed: write the value out in full` | the alias's line | `alias in a flow list`, `alias in a block merge` |
| A2 | an alias whose anchor is further down or absent | `a value starts with *, which YAML reads as a reference to an anchor that does not exist: put quotes around the value` | none | `unknown anchor` |
| B1 | a later document whose start line the decoder reports | `line N: a second document starts here and is not read: BlogFlow reads only the first document of site.yaml; remove everything after the first document` | the second document's line | `second document`, `third document after a null one`, `empty mapping second document` |
| B2 | a later document the decoder reports no line for, as after `...` | `a second document (a second --- line) follows the first and is not read: BlogFlow reads only the first document of site.yaml; remove everything after the first document` | none | `dots-separated second document` |
| B3 | a remainder the decoder cannot read, that the first-document parse does not reject | the B2 text | none | `second document with an undefined alias`, `second document the decoder cannot read` |
| S | a later document that the first-document parse itself rejects (a tab as its first token, for example) | the first-document parse's `not valid YAML near line N (the cause can be above or below it): …` | the parser's line | `second document with a tab as its first token` |

An alias in a later document never produces either of the two alias texts: the
file is refused by the later-document rule, or, when the first-document parse
rejects it, by the first-document parse. A forward reference — an
alias whose anchor is declared further down in the same document — takes arm
A2: the `yamlsafe.Parse` unmarshal raises `unknown anchor` before the tree
walk runs.

**No template execution in config**: Config values are never passed through `text/template` or `html/template`. The `${BLOGFLOW_WEBHOOK_SECRET}` syntax in YAML is **not** variable interpolation — it is detected as a secret pattern and rejected. Env var values are applied programmatically, not via string substitution.

---

## 6 · Threat Model

### 6.1 Trust Boundaries

```mermaid
graph LR
    subgraph "Fully Trusted"
        Embed["embed.FS<br/>(compiled defaults.yaml)"]
        EnvVars["Environment Variables<br/>(K8s Secrets / runtime)"]
    end
    subgraph "Semi-Trusted — Operator-Controlled"
        ConfigDir["/data/config/site.yaml<br/>(config volume)"]
    end
    subgraph "Untrusted — Excluded"
        ThemeDir["/data/theme/<br/>(NOT read by config)"]
        ContentDir["/data/content/<br/>(NOT read by config)"]
    end
    subgraph "Config Boundary"
        CfgSys["Config System<br/>Parse · Validate · Reject secrets"]
    end
    subgraph "Consumers — Internal"
        Server["HTTP Server"]
        Content["Content Pipeline"]
        GitOps["Git Ops"]
    end

    Embed -->|immutable defaults| CfgSys
    EnvVars -->|secret injection + overrides| CfgSys
    ConfigDir -->|user YAML| CfgSys
    ThemeDir -.->|BLOCKED| CfgSys
    ContentDir -.->|BLOCKED| CfgSys
    CfgSys -->|validated *Config| Server
    CfgSys -->|validated *Config| Content
    CfgSys -->|validated *Config| GitOps
```

### 6.2 Threat Actors & Attack Surfaces

| Threat Actor | Attack Surface | Motivation |
|-------------|----------------|------------|
| Compromised content repo | Config layer namespace (blocked by isolation) | Override server settings, disable security features |
| Compromised theme repo | Config layer namespace (blocked by isolation) | Change sync strategy |
| Malicious config author | `site.yaml` file content | Inject secrets into version-controlled file, misconfigure server |
| Environment variable injection | Process environment | Override config with malicious values (requires container access) |
| YAML bomb (DoS) | `site.yaml` file size and structure | Exhaust memory during YAML parsing |
| Config volume tampering | `/data/config/` mount | Replace config file with malicious content |

### 6.3 STRIDE Analysis

| Threat Category | Applicable? | Threat Description | Mitigation |
|----------------|:-----------:|--------------------|------------|
| **S**poofing | ❌ | Config system has no identity/auth — not applicable | N/A |
| **T**ampering | ✅ | Attacker modifies `site.yaml` to change server behavior (e.g., disable webhook signature verification, change port to expose an unmonitored port) | Config volume mounted read-only in production; git-backed config with PR review; validation rejects dangerous combinations; env var overrides for critical settings |
| **R**epudiation | ✅ | Config change goes unnoticed — operator denies responsibility | Config loaded from git-tracked file (audit trail); reload events logged with source and diff summary; metrics track reload count |
| **I**nformation Disclosure | ✅ | Secrets accidentally committed to `site.yaml` and pushed to git | Secret pattern detection rejects config at load time; `WebhookConfig.Secret` uses `yaml:"-"` tag (never read from YAML); secret fields excluded from config dump/log output; a parse error for `site.yaml` holds no value from the file |
| **D**enial of Service | ✅ | YAML bomb (alias expansion) or oversized config file exhausts memory/CPU | 1 MB file size limit enforced before parsing; aliases and `%TAG` directives refused; a budget on pairs of keys |
| **E**levation of Privilege | ✅ | Content repo places `site.yaml` in content directory to override operator config | Config reads ONLY from config + defaults layers (2-layer overlay); content and theme layers excluded; architectural enforcement in `NewLoader` |

### 6.4 Mitigations & Residual Risks

| Threat | Mitigation | Residual Risk |
|--------|-----------|---------------|
| Config tampering via volume | Read-only volume mount; git-backed config; PR review | **Low** — if K8s RBAC compromised, attacker can remount volume writable. Mitigated by cluster-level controls. |
| Secret in YAML | Pattern detection; `yaml:"-"` struct tag; load-time rejection | **Low** — patterns may miss novel secret formats. Mitigated by operator education and git pre-commit hooks. |
| YAML bomb | 1 MB size limit; aliases and `%TAG` directives refused; a budget on pairs of keys | **Low** — the parse itself runs before the checks on the tree. |
| Layer shadowing (EoP) | 2-layer overlay (config + defaults only) | **Negligible** — content and theme layers architecturally excluded from config loading path. |
| Env var injection | Requires container-level access (K8s RBAC) | **Accepted** — if attacker has container access, they have broader capabilities. Config validation still applies to env-overridden values. |
| Config reload with malicious file | Validation on reload; old config preserved on failure | **Low** — validated config only; invalid config never activates. |
| Credential or token over an unencrypted transport | Transport allowlist plus the credential rule, applied by config validation, the `--content-repo` check and the bootstrap clone; the bootstrap refusal stops the process. A fetch never sees an unvalidated configured URL, and it checks the saved origin instead | **Low** — the development opt-in is accepted, and it is warning-only: BlogFlow logs `insecure content repository` at startup and on each reload while it applies, and never permits a credential on the plaintext transport |
| Credentials persisted in a checkout's `.git/config` | A pull fetches the configured URL instead of the saved one (except when the saved `https://` URL holds the only credential for the same repository), replaces a saved `http://` or `git://` URL with the configured one before the fetch, removes a credential saved in an `http://` URL where the file is writable, and reads the result back | **Low** for this version. **Medium while an older version shares the volume:** v0.5.0 fetches the saved URL with the configured token, so a volume ever used with `http://` must be emptied before a rollback, and the guide says so |
| Redirect from an encrypted to an unencrypted endpoint | go-git's HTTP transport refuses any scheme change except http→https, and drops the credentials when a redirect leaves the origin | **Negligible** — the next request is never sent |
| A rewritten remote URL (`insteadOf`) hiding a plaintext target | go-git reads only the checkout's own `.git/config`, and the saved URL is read after `insteadOf` rewriting, so the check sees the URL go-git would fetch; an explicit fetch URL is not rewritten. A rule that matches the rewrite makes go-git write the original URL back, which the read-back detects: the pull logs the write-failure warning instead of the success line | **Low** — defeating the rewrite leaves the volume in the state that needs emptying before a rollback; it needs local write access to the checkout, which already implies control of the content |

---

## 7 · Observability

### 7.1 Logging Strategy

All log entries include `component="config"` for filtering. Secret values are **never** logged — BlogFlow logs the `WebhookConfig.Secret` field only in redacted form (see "Logging redaction" in section 2.4).

> **Secret redaction in env override logs**: WARN logs for env var overrides redact values for secret-pattern fields. The log shows the field path and `value=REDACTED`, never the actual value. Secret-only env vars (`BLOGFLOW_WEBHOOK_SECRET`, `BLOGFLOW_GIT_TOKEN`, `BLOGFLOW_GIT_SSH_KEY`) are logged as: `"env var applied" var="BLOGFLOW_WEBHOOK_SECRET" field="sync.webhook.secret" value=REDACTED`.

> **Changed-fields diff algorithm**: The changed-fields diff compares field paths (e.g., `server.port`, `feed.enabled`) without logging values. Only the field path and old≠new boolean are recorded, never the actual values. This prevents accidental secret leakage in structured logs.

| Log Level | When Used | Example |
|-----------|-----------|---------|
| WARN | Validation failure at startup or reload | `"config validation failed" error="config validation failed (1 errors): server.port: must be between 1 and 65535"` |
| ERROR | Secret detected in YAML file | `"secret pattern detected in config file" field="sync.webhook.secret" pattern="ghp_*" action="load rejected"` |
| ERROR | Config file exceeds size limit | `"config file exceeds size limit" path="site.yaml" size_bytes=2097152 limit_bytes=1048576` |
| WARN | Environment variable override applied | `"env var override applied" var="BLOGFLOW_SERVER_PORT" field="server.port" old_value=8080 new_value=9090` |
| WARN | Empty env vars ignored, at each load | `"empty env vars ignored" count=1 vars=[BLOGFLOW_SERVER_OPS_PORT] hint="..."` |
| WARN | Retired settings found, at each load | `"settings without effect ignored" count=1 settings=[theme.path] hint="..."` |
| INFO | Config loaded successfully at startup | `"config loaded" source="/data/config/site.yaml" duration_ms=4 fields_overridden=2` |
| INFO | Config loaded from embedded defaults | `"config loaded from embedded defaults" source="embed:defaults/config/defaults.yaml"` |
| INFO | Config reloaded successfully | `"config reloaded" source="/data/config/site.yaml" changed_fields=["site.title"]` |
| INFO | Server timeouts bound by the listeners, once per process | `"server timeouts effective" read_timeout=5s write_timeout=10s idle_timeout=2m0s minimum=1s` |
| WARN | A reload changed a timeout the running listeners cannot adopt | `"server.read_timeout change ignored until restart — server timeouts are fixed at startup" running_read_timeout=5s config_read_timeout=40s` |
| INFO | Reload failed, keeping previous config | `"config reload failed, keeping previous config" error="validation failed: 1 error"` |
| DEBUG | Env var scan results | `"env var scan complete" vars_found=3 vars_applied=3` |
| DEBUG | YAML parse timing | `"yaml parsed" duration_us=1200 file_size_bytes=4096` |

### 7.2 Metrics & Dashboards

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `blogflow_config_load_duration_seconds` | Histogram | `source` (`disk`, `embedded`) | Time to load, parse, and validate config |
| `blogflow_config_reload_total` | Counter | `status` (`success`, `failure`) | Config reload attempts and outcomes |
| `blogflow_config_validation_errors_total` | Counter | `field` | Validation errors by field name |
| `blogflow_config_env_overrides_total` | Counter | `field` | Number of env var overrides applied at load time |
| `blogflow_config_secret_rejected_total` | Counter | `pattern` | Secret patterns detected and rejected in YAML |
| `blogflow_config_file_size_bytes` | Gauge | `source` (`disk`, `embedded`) | Size of the loaded config file |

**Dashboard: Config System Health**
- Reload success/failure rate (time series)
- Config load duration histogram
- Env var override count (bar — shows operational drift from YAML baseline)
- Secret rejection events (security signal — should always be 0)
- Validation error breakdown by field

### 7.3 Distributed Tracing

The config system creates spans for load and reload operations. These are rarely on the hot path (startup and reload only) but provide useful diagnostic data.

| Span Name | Attributes | Notes |
|-----------|------------|-------|
| `config.load` | `config.source`, `config.file_size`, `config.env_overrides_count` | Created during `Load()` |
| `config.reload` | `config.source`, `config.status`, `config.changed_fields` | Created during `Reload()` |
| `config.validate` | `config.errors_count`, `config.duration_us` | Child span of load/reload |

Config spans are children of the startup trace (for `Load`) or the fsnotify event trace (for `Reload`). `Get()` does not create spans — it is an atomic pointer load.

### 7.4 Alerting Rules & Escalation

| Alert Name | Condition | Severity | Response |
|------------|-----------|----------|----------|
| `ConfigReloadFailure` | `blogflow_config_reload_total{status="failure"}` > 0 in 5 min | 🟠 High | Check config file validity; review recent git commits to config repo; validate YAML syntax |
| `ConfigSecretInYAML` | `blogflow_config_secret_rejected_total` > 0 | 🔴 Critical | Secret committed to config file — rotate the secret immediately; remove from git history; review config repo access |
| `ConfigLoadSlowStartup` | `blogflow_config_load_duration_seconds` p99 > 200ms | 🟡 Warning | Check disk I/O; verify config volume mount; check for NFS latency |
| `ConfigReloadRateAnomaly` | `rate(blogflow_config_reload_total[5m])` > 5/sec sustained for 5 min | 🟡 Warning | Investigate fsnotify watcher; possible config file write loop |

---

## 8 · Rollout & Risk

### 8.1 Rollout Strategy

The config system is a library component that ships as part of the BlogFlow binary. It is the second component in the dependency chain (after the overlay FS).

1. **Phase 1 — Embedded defaults**: Create `defaults/config/defaults.yaml` with sensible defaults. Implement the `Config` struct and `Validate()` function.
2. **Phase 2 — Loader**: Implement `NewLoader`, `Load()`, `Get()` with 2-layer overlay FS integration. Binary works with zero external config.
3. **Phase 3 — Env overrides**: Implement `BLOGFLOW_*` env var scanning and override logic. Secret-only variables supported.
4. **Phase 4 — Reload**: Implement `Reload()`, `OnChange()`, and integration with fsnotify watcher.
5. **Phase 5 — Integration**: Wire config into server, content pipeline, and gitops. Each integration is a separate PR.

### 8.2 Rollback Plan

- **Phase 1–3 (library only)**: Revert the merge commit. No downstream impact.
- **Phase 4–5 (integrated)**: If the config system introduces a regression, consumers can be reverted to hardcoded defaults. Each consumer integration is a separate PR, enabling surgical rollback.
- **Rollback time**: 30 min (revert PR + CI build). A build tag `blogflow_static_config` compiles consumers with hardcoded defaults as a fallback.

### 8.3 Risk Register

| Risk | Likelihood | Impact | Mitigation |
|------|:----------:|:------:|------------|
| Secret pattern regex has false positives (rejects valid config) | Low | Medium | Patterns target well-known formats (ghp_, AKIA, PEM headers); false positive = operator adds exception; startup log shows which pattern matched |
| YAML field mapping drift (struct tags don't match YAML keys) | Low | High | Integration tests with full YAML → struct → YAML round-trip; CI enforces test coverage |
| Env var naming collision with other tools | Low | Low | `BLOGFLOW_` prefix provides namespace isolation |
| Reload race with HTTP request processing | Medium | Medium | Atomic pointer swap via `atomic.Pointer[Config]`; `Get()` is lock-free; consumers see consistent config snapshot |
| Config file not found at expected path | Medium | Low | Falls back to embedded defaults; logged at INFO level; zero-config is a feature, not an error |
| `yaml.v3` parsing vulnerability | Low | High | Pin dependency version; dependabot alerts enabled; size limit prevents most payload-based exploits |

### 8.4 Dependencies & Sequencing

```mermaid
graph LR
    OFS["Overlay FS<br/>(must exist first)"] --> CFG["<strong>Config System</strong><br/>(this component)"]
    OFS --> Theme["Theme Engine"]
    CFG --> Content["Content Pipeline"]
    CFG --> Server["HTTP Server"]
    CFG --> GitOps["Git Ops"]

    style CFG fill:#f9f,stroke:#333,stroke-width:2px
```

**Deployment order:**
1. **Overlay FS** — must be implemented first (see [overlay-filesystem.md](overlay-filesystem.md))
2. **Config System** ← this component
3. **Theme engine** — takes its directory from `--theme`, not from config
4. **Content pipeline** — depends on config for directory paths, pagination
5. **Git ops** — depends on config for sync strategy, webhook settings
6. **HTTP server** — depends on config for port, timeouts + all of the above

### 8.5 Launch Checklist

- [ ] All acceptance criteria from §3.4 are met
- [ ] Unit tests pass with `go test -race ./internal/config/...`
- [ ] Benchmarks pass thresholds defined in §4.6
- [ ] `go vet` and `staticcheck` report no issues
- [ ] Integration test: binary starts with only embedded defaults (zero external config)
- [ ] Integration test: binary starts with disk `site.yaml` overriding defaults
- [ ] Integration test: env vars override both YAML and defaults
- [ ] Secret pattern detection tested for all known patterns (§2.7)
- [ ] Strict unmarshalling rejects unknown fields
- [ ] 1 MB file size limit enforced
- [ ] Reload preserves old config on validation failure
- [ ] Thread-safe: `Get()` under concurrent `Reload()` with race detector
- [ ] Security review completed (§5 and §6 reviewed by Security SME)
- [ ] Observability: metrics registered, log format verified
- [ ] Documentation: GoDoc comments on all exported types and functions
- [ ] No TODO or FIXME comments left in production code

> **Startup deadline**: `Load(ctx)` should be called with a 10-second context deadline. This prevents indefinite hangs on slow volumes (e.g., NFS). See overlay FS §4.2 for NFS latency considerations.

**Operational Readiness:**
- [ ] Runbook created for config failure scenarios (invalid YAML, secret in file, reload failure)

> **Note**: Runbook to be created during operational readiness at `docs/runbooks/config-system.md` with sections for: invalid YAML at startup, secret-in-YAML detection, reload loop, and volume unavailable.
- [ ] Alert rules deployed and smoke-tested in staging
- [ ] Dashboard deployed and functional in staging
- [ ] Graceful degradation tested: config volume missing, only embedded defaults serve
- [ ] All open questions §9 resolved

---

## 9 · Open Questions & Decisions

| # | Question | Status | Resolution |
|---|----------|--------|------------|
| 1 | Should config support multiple YAML files (e.g., `site.yaml` + `theme.yaml`) or a single file? | ✅ Resolved | Single file (`site.yaml`). Keeps the schema simple and avoids merge-order ambiguity. |
| 2 | Should env var overrides use flat naming (`BLOGFLOW_SERVER_PORT`) or nested (`BLOGFLOW_SERVER__PORT`)? | ✅ Resolved | Flat underscore naming: `BLOGFLOW_SERVER_PORT`. Double-underscore is error-prone and unusual. Flat works because the YAML schema has no ambiguous paths. |
| 3 | Should the config system support `.env` file loading? | ✅ Resolved | No. `.env` files are a development convenience handled by the shell or Docker Compose. The config system reads only `os.Getenv()`. Operators who want `.env` support use `direnv`, `dotenv`, or K8s `envFrom`. |
| 4 | Should `Reload()` diff the old and new config and only notify subscribers of changed sections? | ✅ Resolved | Yes — `Reload()` computes a changed-fields diff (field paths only, no values) and includes it in the INFO log and reload trace span. All subscribers still receive the full new Config (granular per-section notification deferred). See §7.1 for the diff algorithm. |
| 5 | Should the config system validate that `content.posts_dir` and related paths actually exist at startup? | ✅ Resolved | No. The config system validates the config schema. Directory existence is validated by the content pipeline when it initializes. Separation of concerns — config validates structure, consumers validate runtime preconditions. |
| 6 | Should `defaults.yaml` be a separate file in `embed.FS` or should defaults be defined as Go struct literal zero-values? | ✅ Resolved | Separate YAML file in `defaults/config/defaults.yaml`. This keeps defaults human-readable, inspectable, and consistent with the overlay FS architecture. Go struct zero-values are not meaningful defaults (e.g., `int` zero is not a valid port). |
| 7 | Should `server.*_timeout` have upper bounds or a `write_timeout ≥ read_timeout` rule? | ✅ Resolved | Not now. Only the 1s floor is enforced. The maxima this document used to list (60s, 300s, 600s) were never implemented and would refuse valid setups: some load balancers need a backend keep-alive above 600s, and large downloads to slow clients can need a write timeout above 300s. `net/http` does not require `write_timeout ≥ read_timeout`, but the write clock starts once the headers are read, so a handler that reads a slow body needs a write timeout that covers the body too. Upper bounds are tracked in #411. |
| 8 | Should a second YAML document in `site.yaml` be refused or logged? | ✅ Resolved | Refused: silent loss is the defect — a WARN would still apply the first document and lose the settings. A document that is empty (`---` alone, or `~`) is not a second document. #486 |
| 9 | Should `site.yaml` be read in any encoding, or UTF-8 only? | ✅ Resolved | UTF-8 only, with or without a byte order mark: the secret scan is a byte scan over text, and a UTF-16 file hides a token from it while yaml.v3 decodes the file. Refusing non-UTF-8 closes the blind spot. #487 |

---

## 10 · References

- **Requirements**: REQ-CFG-001 through REQ-CFG-009 (defined in §1.4)
- **ADRs**: See `docs/engineering/adr/` for BlogFlow ADRs
- **Depends on**: [Overlay Filesystem Design](overlay-filesystem.md) — config reads through the 2-layer overlay (config + defaults)
- **Architecture context**: [Copilot Instructions](../../../.github/copilot-instructions.md) — project overview and conventions
- **Go stdlib references**:
  - [`embed` package](https://pkg.go.dev/embed) — compiled-in `defaults.yaml`
  - [`os.Getenv`](https://pkg.go.dev/os#Getenv) — environment variable reads
  - [`sync/atomic`](https://pkg.go.dev/sync/atomic) — lock-free `Get()` via `atomic.Pointer`
  - [`log/slog`](https://pkg.go.dev/log/slog) — structured logging
- **External dependencies**:
  - [`gopkg.in/yaml.v3`](https://pkg.go.dev/gopkg.in/yaml.v3) — YAML parsing with strict mode
- **Related design docs**: [Overlay Filesystem](overlay-filesystem.md) (approved), Theme Engine (planned), Content Pipeline (planned)
- **Project instructions**: [Copilot Instructions](../../../.github/copilot-instructions.md)
