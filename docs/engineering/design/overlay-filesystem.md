# Overlay Filesystem — Design Document

> **Status**: Approved  
> **Author**: Cloud-Native Distributed Systems Architect  
> **Reviewers**: Cloud-Native Security SME, Cloud-Native Systems Engineer, Cloud-Native SRE  
> **Last Updated**: 2026-03-22  

---

## 1 · Overview

### 1.1 What This Component Is

The Overlay Filesystem is BlogFlow's core file resolution abstraction. It implements Go's `io/fs.FS` interface as a layered stack where higher-priority layers shadow lower ones. Every file lookup — templates, content, static assets, configuration — flows through this single resolution mechanism, making it the foundational component on which the config system, theme engine, content pipeline, and HTTP server all depend.

### 1.2 Functionality It Provides

- **Layered file resolution** — opens the first matching file found by walking layers from highest to lowest priority
- **Union directory listing** — merges directory entries from all layers, with higher layers winning on name collisions
- **Standard `io/fs.FS` compatibility** — any Go code expecting `fs.FS`, `fs.ReadFileFS`, `fs.ReadDirFS`, or `fs.StatFS` works without modification
- **Progressive customization** — the binary ships with complete defaults; users override any file by placing it in an external directory
- **Hot-reload readiness** — changed files inside a directory layer are picked up without a restart (§2.4 says when). The content, theme and config layers can also follow git-sync's link to a new checkout (§5.4)
- **Zero-config operation** — with no external files, the embedded defaults layer provides a fully functional blog

### 1.3 Why It Is Important

BlogFlow's value proposition is "one binary, zero config, full override." The overlay FS is the mechanism that makes this possible. Without it, the engine would need separate code paths for "use the default template" vs. "use the user's template" in every component. The overlay collapses this into a single `fs.Open()` call — callers are unaware of which layer served the file. This keeps the content pipeline, theme engine, and config system simple, testable, and decoupled from deployment topology.

### 1.4 Requirements Traceability

| Requirement | Version | Priority | Summary |
|-------------|---------|----------|---------|
| REQ-OFS-001 | v1 | P0 | Implement `io/fs.FS` with layered resolution (first match wins) |
| REQ-OFS-002 | v1 | P0 | Union `ReadDir` merging entries from all layers |
| REQ-OFS-003 | v1 | P0 | Support `embed.FS` as the immutable defaults layer |
| REQ-OFS-004 | v1 | P0 | Path traversal prevention on all operations |
| REQ-OFS-005 | v1 | P1 | Negative cache for upper-layer misses |
| REQ-OFS-006 | v1 | P1 | Layer invalidation API for hot-reload |
| REQ-OFS-007 | v1 | P2 | Metrics for layer hit/miss observability |
| REQ-OFS-008 | v1 | P0 | The minimum Go version is the `go` directive in `go.mod`, and the `go` command enforces it at build time. There is no check at run time. Directory layers depend on `os.Root` |
| REQ-OFS-009 | v1 | P2 | Recommend git commit signing for theme repos; template function allowlist enforced |

---

## 2 · Logical Architecture

### 2.1 High-Level Architecture

```mermaid
graph TB
    subgraph "BlogFlow Engine"
        direction TB
        HTTP["HTTP Server<br/>(internal/server)"]
        Theme["Theme Engine<br/>(internal/theme)"]
        Content["Content Pipeline<br/>(internal/content)"]
        Config["Config System<br/>(internal/config)"]
        OFS["<strong>Overlay FS</strong><br/>(internal/overlayfs)"]
    end

    subgraph "Filesystem Layers"
        L1["/data/theme/<br/>Theme Layer"]
        L2["/data/content/<br/>Content Layer"]
        L3["/data/config/<br/>Config Layer"]
        L4["embed.FS<br/>Defaults Layer"]
    end

    HTTP --> Theme
    HTTP --> Content
    Theme --> OFS
    Content --> OFS
    Config --> OFS
    OFS --> L1
    OFS --> L2
    OFS --> L3
    OFS --> L4

    GitSync["git-sync sidecar<br/>or go-git pull"] -.->|updates| L1
    GitSync -.->|updates| L2
    FSNotify["fsnotify watcher"] -.->|invalidate| OFS
```

### 2.2 Component Boundaries & Responsibilities

| Responsibility | Owned by This Component | Owned by |
|----------------|:-----------------------:|----------|
| Layered file resolution (`Open`, `Stat`, `ReadFile`) | ✅ | — |
| Union directory listing (`ReadDir`) | ✅ | — |
| Path validation and traversal prevention | ✅ | — |
| Layer ordering and registration | ✅ | — |
| Negative cache for miss optimization | ✅ | — |
| Layer invalidation signaling | ✅ | — |
| Template parsing and rendering | ❌ | `internal/theme` |
| Markdown parsing and HTML generation | ❌ | `internal/content` |
| YAML config loading and validation | ❌ | `internal/config` |
| Git clone/pull operations | ❌ | `internal/gitops` |
| fsnotify watch setup | ❌ | `internal/gitops` |
| HTTP routing and response writing | ❌ | `internal/server` |

### 2.3 Data Flow

#### Happy Path — File Found in Theme Layer

```mermaid
sequenceDiagram
    participant Handler as HTTP Handler
    participant Theme as Theme Engine
    participant OFS as OverlayFS
    participant L1 as Theme Layer (disk)
    participant L2 as Content Layer (disk)
    participant L3 as Config Layer (disk)
    participant L4 as Defaults Layer (embed)

    Handler->>Theme: Render("post.html", data)
    Theme->>OFS: Open("templates/post.html")
    OFS->>OFS: ValidatePath("templates/post.html")
    OFS->>L1: Open("templates/post.html")
    L1-->>OFS: fs.File (found)
    OFS-->>Theme: fs.File
    Theme-->>Handler: rendered HTML
```

#### Fallback Path — File Not in Upper Layers

```mermaid
sequenceDiagram
    participant Handler as HTTP Handler
    participant Theme as Theme Engine
    participant OFS as OverlayFS
    participant L1 as Theme Layer (disk)
    participant L2 as Content Layer (disk)
    participant L3 as Config Layer (disk)
    participant L4 as Defaults Layer (embed)

    Handler->>Theme: Render("base.html", data)
    Theme->>OFS: Open("templates/base.html")
    OFS->>OFS: ValidatePath("templates/base.html")
    OFS->>L1: Open("templates/base.html")
    L1-->>OFS: fs.ErrNotExist
    OFS->>L2: Open("templates/base.html")
    L2-->>OFS: fs.ErrNotExist
    OFS->>L3: Open("templates/base.html")
    L3-->>OFS: fs.ErrNotExist
    OFS->>L4: Open("templates/base.html")
    L4-->>OFS: fs.File (found in defaults)
    OFS-->>Theme: fs.File
    Theme-->>Handler: rendered HTML
```

#### Error Path — File Not Found Anywhere

```mermaid
sequenceDiagram
    participant Caller
    participant OFS as OverlayFS
    participant L1 as Theme Layer
    participant L4 as Defaults Layer

    Caller->>OFS: Open("templates/nonexistent.html")
    OFS->>OFS: ValidatePath(...)
    OFS->>L1: Open(...)
    L1-->>OFS: fs.ErrNotExist
    Note over OFS: ... layers 2, 3 also miss ...
    OFS->>L4: Open(...)
    L4-->>OFS: fs.ErrNotExist
    OFS-->>Caller: fs.ErrNotExist
```

#### Union ReadDir Flow

```mermaid
sequenceDiagram
    participant Caller
    participant OFS as OverlayFS
    participant L1 as Theme Layer
    participant L2 as Content Layer
    participant L4 as Defaults Layer

    Caller->>OFS: ReadDir("templates/partials")
    OFS->>L1: ReadDir("templates/partials")
    L1-->>OFS: [header.html, footer.html]
    OFS->>L2: ReadDir("templates/partials")
    L2-->>OFS: fs.ErrNotExist (no partials dir)
    Note over OFS: ... layer 3 also misses ...
    OFS->>L4: ReadDir("templates/partials")
    L4-->>OFS: [header.html, sidebar.html, footer.html]
    OFS->>OFS: Merge: L1 wins for header.html, footer.html<br/>L4 contributes sidebar.html
    OFS-->>Caller: [footer.html, header.html, sidebar.html]
```

### 2.4 Data Model / Schema

The overlay FS has no persistent data model — it is a runtime abstraction over `io/fs.FS` implementations. Its internal state consists of:

```go
// OverlayFS implements fs.FS, fs.ReadFileFS, fs.ReadDirFS, and fs.StatFS
// with layered resolution. Layers are checked in order; first match wins.
type OverlayFS struct {
    layers []fs.FS // highest priority first

    // Optional negative cache: tracks paths confirmed absent from
    // upper layers to avoid repeated stat calls on hot paths.
    negCacheShards [16]negCacheShard

    mu sync.RWMutex // protects layers slice during hot-reload

    // maxNegCacheEntries bounds the negative cache size. When exceeded,
    // new entries are not cached (graceful degradation — extra stat calls,
    // no correctness impact). Default: 100,000.
    maxNegCacheEntries int
    negCacheCount      atomic.Int64 // current entry count
}

type negCacheEntry struct {
    // firstCandidateLayer is the index of the first layer that may
    // contain this path. Layers [0, firstCandidateLayer) are known
    // misses and skipped on subsequent lookups.
    firstCandidateLayer int
}
```

**Layer types used at runtime:**

| Layer | Priority | Backing `fs.FS` | Mutability |
|-------|:--------:|-----------------|------------|
| Theme | 1 (highest) | `diskLayer` for `/data/theme` | Mutable (git-sync or go-git) |
| Content | 2 | `diskLayer` for `/data/content` | Mutable (git-sync or go-git) |
| Config | 3 | `diskLayer` for `/data/config` | Mutable (manual or git-sync) |
| Defaults | 4 (lowest) | `embed.FS` | Immutable (compiled into binary) |

**Directory layers.** A directory layer is a small value, `diskLayer`, that holds three
paths: the layer directory with its links resolved, the path as the operator wrote it, and
that path cleaned of `//`, `.` and `..` if it leads to the same directory. It
does not hold an open directory. Each operation opens the resolved directory with
`os.OpenRoot`, does its work inside it and closes it. A file that was opened this way
stays readable afterwards. So if the resolved directory is replaced by another directory,
renamed or deleted, the next lookup in this layer sees the change, and there is nothing to
close at shutdown.

Not every request looks in every layer. When a lower layer answers a name, the negative
cache remembers it, and later lookups of that name skip the layers above. So a file that is
added to a higher layer, also by replacing its directory, stays hidden behind the lower
layer's file until a content reload, a relink or a restart. The entries have no expiry. This
is a decision (#420): a lookup of a built-in file with three directories above it takes
about 27 file system calls without the cache and none with it. That matters on a network
volume, such as a ReadWriteMany claim for a theme that several replicas share. On a local
disk the difference is about 13 µs. v0.5.0 behaves the same, and there even a content reload
does not clear the entries. Other files under `/static/` follow a change at the next
request. Posts, pages, the feed, the search and the templates change after a reload or a
restart, and a CDN can keep its copy until it is purged.

Before an operation uses the directory, it checks that the resolved path still leads to it
without a link. If that path, or a parent of it, has become a link, the layer serves no name
that is looked up in it, and lower layers do not answer instead. The exception is a link that
leaves the path without a target. The layer directory is then missing, and lower layers
answer, as they do after it is deleted. A name that a lower layer has already answered keeps
that answer until a content reload or a relink. The rules for links, `.git` and the reserved
namespace belong to this value, so a layer cannot be separated from them.

The configured path may go through a link from the start. The layer then uses the directory
that the link led to when the layer was made. Two things give it another directory: a restart,
and a relink with `RelinkLayer`. BlogFlow relinks the content, theme and config layers, and
only with the `sidecar` strategy. §5.4 says which directories a relink accepts.

### 2.5 API Surface

#### Public Go Interfaces

```go
package overlayfs

import (
    "embed"
    "io/fs"
)

// OverlayFS is a layered filesystem where higher-priority layers
// shadow lower ones. It implements fs.FS, fs.StatFS, fs.ReadFileFS,
// and fs.ReadDirFS.
type OverlayFS struct { /* ... */ }

// NewOverlayFS creates a new overlay with the given layers.
// Layers are in priority order: layers[0] is checked first.
// Nil layers are silently skipped.
func NewOverlayFS(layers ...fs.FS) *OverlayFS

// NewFromPaths constructs the standard 4-layer BlogFlow overlay.
// Empty path strings cause that layer to be omitted.
// The defaults embed.FS is always included as the lowest layer.
func NewFromPaths(themePath, contentPath, configPath string, defaults embed.FS) (*OverlayFS, error)

// Open implements fs.FS. Returns the file from the highest-priority
// layer that contains it, or fs.ErrNotExist if no layer has it.
func (o *OverlayFS) Open(name string) (fs.File, error)

// ReadFile implements fs.ReadFileFS. Reads the entire file from the
// highest-priority layer that contains it.
func (o *OverlayFS) ReadFile(name string) ([]byte, error)

// ReadDir implements fs.ReadDirFS. Returns the UNION of directory
// entries across all layers. For duplicate names, the entry from the
// highest-priority layer wins. Entries are sorted by name.
func (o *OverlayFS) ReadDir(name string) ([]fs.DirEntry, error)

// Stat implements fs.StatFS. Returns file info from the highest-priority
// layer that contains the path.
func (o *OverlayFS) Stat(name string) (fs.FileInfo, error)

// InvalidateLayer clears negative cache entries for a specific layer.
// Called when files within a layer change (e.g., file edit, new file).
func (o *OverlayFS) InvalidateLayer(layerIndex int)

// InvalidateAll clears the entire negative cache.
func (o *OverlayFS) InvalidateAll()

// ReplaceLayer atomically replaces the fs.FS of a layer that is not a
// directory layer, and clears the negative cache entries that the change can
// make wrong. For a directory layer it returns an error and changes nothing:
// the new fs.FS would not have the layer's rules for links, .git and the
// reserved namespace. RelinkLayer is the way to change a directory layer.
func (o *OverlayFS) ReplaceLayer(layerIndex int, newFS fs.FS) error

// RelinkLayer points the named directory layer at the directory that its
// configured path leads to now. dir is the directory that the layer uses after
// the call, and changed reports whether it is a new one.
//
// Nothing changes if the path still leads to the same directory, or if the
// first directory contains no full commit hash that is absent from the
// configured path. Otherwise, another directory is accepted only if it differs
// from the first one in exactly one path element: the last such hash, replaced
// by another full commit hash. The first directory is the one that the path led
// to when the layer was made, however many relinks came after it.
//
// The new layer has the same rules for links, .git and the reserved namespace.
// The negative cache entries that the change can make wrong are cleared in the
// same step.
//
// On an error the layer keeps its directory, and the other results have no
// meaning. The error does not name the target. An unknown name and a layer that
// is not a directory layer are errors.
func (o *OverlayFS) RelinkLayer(name string) (dir string, changed bool, err error)

// LayerCount returns the number of active layers.
func (o *OverlayFS) LayerCount() int

// LayerDir returns the directory that the named directory layer serves, and ""
// for an unknown name or a layer that is not a directory layer. A switch of the
// link changes it only at a relink.
func (o *OverlayFS) LayerDir(name string) string

// resolveInfo is internal — exposed only via tracing span attributes
// and debug logging. Must NOT appear in HTTP responses or
// client-visible error messages.
func (o *OverlayFS) resolveInfo(name string) (*Resolution, error)

// OpenFile opens a file and returns both the handle and its FileInfo
// from the same layer resolution. Prevents TOCTOU races between
// separate Stat() and Open() calls during concurrent layer updates.
func (o *OverlayFS) OpenFile(name string) (fs.File, fs.FileInfo, error)

// Resolution describes which layer served a file.
type Resolution struct {
    Path       string // validated path
    LayerIndex int    // 0-based index of the layer that served it
    LayerName  string // human-readable name ("theme", "content", "config", "defaults")
}
```

#### ContextOverlayFS — Public API Surface

`ContextOverlayFS` is the public wrapper that BlogFlow consumers (theme engine, content pipeline, config system) import. It delegates to the internal `OverlayFS` while adding context propagation, tracing spans, and security log enrichment.

```go
package overlayfs

import (
    "context"
    "io/fs"
)

// ContextOverlayFS wraps OverlayFS with context.Context support for
// cancellation, tracing, and security log correlation. This is the
// public API surface — consumers should use this type, not OverlayFS directly.
type ContextOverlayFS struct {
    inner *OverlayFS
}

// NewContextOverlayFS creates a context-aware overlay wrapping the given OverlayFS.
func NewContextOverlayFS(inner *OverlayFS) *ContextOverlayFS

// Open opens a file with context support. Checks ctx.Done() before each
// layer attempt. Creates an OTel span "overlayfs.open" with attributes
// fs.path, fs.layer, fs.layer_index, fs.cached. Extracts request_id and
// remote_addr from context for WARN-level security logs.
func (c *ContextOverlayFS) Open(ctx context.Context, name string) (fs.File, error)

// ReadFile reads a file with context support.
func (c *ContextOverlayFS) ReadFile(ctx context.Context, name string) ([]byte, error)

// ReadDir lists a directory with context support. Creates span "overlayfs.readdir".
func (c *ContextOverlayFS) ReadDir(ctx context.Context, name string) ([]fs.DirEntry, error)

// Stat returns file info with context support.
func (c *ContextOverlayFS) Stat(ctx context.Context, name string) (fs.FileInfo, error)

// OpenFile opens a file and returns both handle and FileInfo atomically
// from a single layer resolution, with context support.
func (c *ContextOverlayFS) OpenFile(ctx context.Context, name string) (fs.File, fs.FileInfo, error)

// InvalidateLayer delegates to the inner OverlayFS.
func (c *ContextOverlayFS) InvalidateLayer(layerIndex int)

// InvalidateAll delegates to the inner OverlayFS.
func (c *ContextOverlayFS) InvalidateAll()

// ReplaceLayer delegates to the inner OverlayFS.
func (c *ContextOverlayFS) ReplaceLayer(layerIndex int, newFS fs.FS) error
```

**Context keys read:**
| Key | Type | Source | Used For |
|-----|------|--------|----------|
| `request_id` | `string` | HTTP middleware | Log correlation, tracing |
| `remote_addr` | `string` | HTTP middleware | Security WARN logs (path traversal attribution) |
| `user_agent` | `string` | HTTP middleware | Security analysis |

**Important**: `ContextOverlayFS` does NOT implement `io/fs.FS` (its methods require `context.Context`). For stdlib consumers that need `fs.FS` (e.g., `html/template.ParseFS`), use the inner `OverlayFS` directly — but only in controlled paths where context is not needed.

All public methods enforce the following before touching any layer:

```go
// validatePath rejects paths that could escape the overlay boundary.
// Returns a cleaned path or an error.
func validatePath(name string) (string, error) {
    if !fs.ValidPath(name) {
        return "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
    }
    // fs.ValidPath already rejects: empty, absolute, "..", trailing slash,
    // backslash, null bytes. We get this for free from the Go stdlib.
    return name, nil
}
```

#### Error Fallthrough Policy

Only `fs.ErrNotExist` triggers fallthrough to the next layer. All other errors — including `EACCES` (permission denied), `EIO` (I/O error), and `ETIMEDOUT` — are returned immediately to the caller. This prevents silent degradation where infrastructure failures cause the overlay to serve stale defaults.

Error classification:
| Error | Behavior | Rationale |
|-------|----------|-----------|
| `fs.ErrInvalid`: a link inside the layer leads out of it, a path needs more than 40 links or 255 elements, or the layer's resolved path now leads to a directory through a link (§2.4) | Return error immediately | A refusal. A link inside the layer that leads out is refused without looking at its target, so the answer is the same whether or not the target exists |
| `fs.ErrPermission` without an errno: a `.git` or reserved element, or a refused type or path | Return error immediately | A refusal. A lower layer must not answer for it |
| The tree changed during each of four attempts | Return error immediately | A fault, not a refusal and not a miss. Nothing is cached |
| `fs.ErrNotExist` | Fall through to next layer | File genuinely absent — expected overlay behavior |
| `fs.ErrPermission` (EACCES) | Return error immediately | Permission misconfiguration — must surface to operator |
| I/O errors (EIO, ETIMEDOUT) | Return error immediately | Infrastructure failure — must not be masked |
| Any other OS error | Return error immediately | Unknown failure — fail safe, don't degrade silently |

### 2.6 Dependencies

| Dependency | Type | Communication | Failure Behaviour |
|------------|------|---------------|-------------------|
| `io/fs` (stdlib) | Library | In-process | N/A (interface definitions) |
| `embed` (stdlib) | Library | In-process | N/A (compile-time, always available) |
| `os` (stdlib) | Library | Filesystem I/O | Return `fs.ErrNotExist` or wrapped OS error |
| `sync` (stdlib) | Library | In-process | N/A (concurrency primitives) |
| `internal/gitops` | Internal | Layer invalidation and relink callbacks | If the watcher fails, the negative cache may serve stale misses until explicit invalidation or process restart. Risk bounded by watcher reliability and maxNegCacheEntries limit. If a relink fails, the layer keeps its directory and `internal/gitops` tries again (§5.4). |
| `fsnotify` | Library | In-process (via `internal/gitops`) | Retry watch; degrade to polling or serve stale |

### 2.7 Content Integrity & Isolation

**How a directory layer opens a path:** The layer walks the path one element at a time. It keeps only the layer directory and the directory it is in open, so the number of descriptors does not grow with the depth. For each element it refuses a denied name, looks at the entry without following it, and then opens it inside the directory it is in. While it holds the opened object, it looks at the entry again. The entry must be that same object, not a link to it, and a file must still have the type that was checked. Otherwise the tree changed, and it starts again, up to four times in total. The type of the file and the caller's path rule are checked before the file is opened. `Open`, `ReadFile`, `Stat`, `ReadDir` and `Resolve` all use this walk. The layer follows links itself. For a `..` in a link, it goes back to the layer directory and walks down to the parent again, under the same rules and within the same attempt. One attempt follows at most 40 links and walks at most 255 path elements, and elements that are walked again count again. A path that needs more is refused. If a followed link leads to a missing entry, the layer looks a second time before it answers "not found", because a Kubernetes mount can switch at that moment. `os.Root` adds a second barrier: it refuses to leave the directory that it was opened on, also when a link is swapped in during the walk. The Go version that this needs is set in `go.mod` (REQ-OFS-008).

**Overlay boundary confinement:**
- The overlay calls `fs.ValidPath()` before any layer access. It rejects absolute paths and `..`.
- A relative link is followed while it stays inside the layer. A link that climbs above the layer directory is refused, even if it comes back into it.
- An absolute link is followed only if its target starts with the path of its own layer: as configured, with links resolved, or as configured but without `//`, `.` and `..` if that still leads to the same directory. The rest of the target is walked from the layer root under the same rules. Any other absolute link is refused.
- `NewFromPaths` resolves links in each base path once, when the layer is made. The content, theme and config paths are resolved again when git-sync's link is followed (§5.4).
- BlogFlow must be able to read and enter the layer directory and every directory on the way to a file. Listing a directory also reads the metadata of each entry, so a directory that can be read but not entered fails as a whole.
- A layer that is not a directory layer (`embed.FS`, or any `fs.FS` passed to `NewOverlayFS`) is served as given. The overlay refuses `.git` and reserved names in the requested path, but it cannot check links there.

**Untrusted content handling:**
- Layers 1–3 contain user-provided files from git repositories. The overlay FS itself does not interpret file contents — it only resolves and returns `fs.File` handles.
- Downstream consumers apply appropriate parsing:
  - Templates: parsed by `html/template` (auto-escaping for XSS prevention)
  - Markdown: parsed by goldmark with raw HTML disabled by default
  - Static assets: served with `Content-Type` derived from file extension, `X-Content-Type-Options: nosniff` header
  - YAML config: parsed with strict unmarshalling into typed Go structs — unknown fields rejected

**Layer 4 (embed.FS) trust:**
- The embedded defaults layer is compiled into the binary and is immutable at runtime. It is fully trusted — its contents are reviewed as part of the source code review process.

**Config isolation**: The configuration system does NOT use the full 4-layer overlay for loading site.yaml. Instead, it reads only from the config layer and defaults layer. This prevents content or theme repos from shadowing operator configuration — a deliberate namespace partition.

**Template engine mandate**: All user-facing HTML output MUST use `html/template`, never `text/template`. Non-HTML outputs (RSS XML, sitemap XML, Atom feeds) use `encoding/xml` or `text/template` with explicit output escaping — these outputs contain no user-controlled template content.

**Template function allowlist**: Custom template functions registered for use in themes are restricted to a safe set. The following types are PROHIBITED as return values from template functions: `template.HTML`, `template.JS`, `template.URL`, `template.CSS`, `template.HTMLAttr`, `template.Srcset`. The allowlist is enforced in `internal/theme/funcmap.go` and includes: string formatting (`printf`, `lower`, `upper`, `truncate`, `urlize`), date formatting (`formatDate`, `now`), content helpers (`readingTime`, `wordCount`, `summary`), collection helpers (`first`, `last`, `sort`, `where`, `len`, `index`), and comparison helpers (`eq`, `ne`, `lt`, `gt`). Any function that could bypass `html/template` auto-escaping is excluded. The complete, authoritative list is maintained in code with security review required for additions.

**File type awareness**: The overlay FS does not enforce file type restrictions — it
serves any syntactically valid path, except `.git` and the reserved `.blogflow-`
namespace, which it refuses on both the requested and the resolved path
(§5.3). The template loader reads `.html` files and the content pipeline reads
`.md` files by convention. The overlay does not restrict extensions; the `/static/`
mount refuses backup names (below).

**Static mount guarantee**: `/static/` returns bytes only from a regular file. No
element of the requested name may begin with `.`, and no element of the path it
resolves to inside its layer may either. The one exception is a single Kubernetes
atomic-writer directory — `os.MkdirTemp(dir, "..2006_01_02_15_04_05.")`, matched
by `^\.\.\d{4}(_\d{2}){5}\.\d+$` — whose removal gives back exactly the requested
name. `..data` is never exempt: the kubelet always makes it a symlink, so it never
appears in a fully resolved path, and a real directory with that name stays
refused. The requested name may not end in `~`, `.sql`, `.bak`, `.dump`, `.old`,
`.orig`, `.swp` or `.swo`, optionally followed by `.gz`, in any letter case. This
list is best effort. `GET /.well-known/security.txt` serves the file `security.txt`
of the same mount, under the same rules. A name that is absent or refused by these
rules gets the same 404: same status, same body, no `Last-Modified` or `ETag`. The
limits below say where that stops: a link to a missing target inside its layer falls
through to the next layer.

The rules live in one place each, and the placement is the security property:

- `internal/overlayfs.PublicSub` holds the resolved-path rule. The walk that finds the
  file decides it, before the file is opened, so the path that is checked is the path that
  is served. There is no second lookup that could pick a different layer, and a refusal
  does not fall through to a lower layer.
- `internal/server.safeStaticFS` holds the requested-name rule (no exemption,
  not even for `.well-known`), the backup-name rule, the regular-file rule and the HTTP
  mapping, and `RegisterRoutes` always applies it.

Limits of the guarantee: net/http still sends a 301 for any path ending in
`/index.html`, whether or not the file exists, and for a trailing slash on a
public file. A public file the server may not read is 403, and a real I/O fault is 500.
Any public name below a public directory that the server may not read and enter is 403,
whether or not it exists. A path through a link into such a directory is 404. A backup
name is 404 before the open, whatever is there.

A link that leads out of its layer, into `.git` or into the reserved namespace is refused
at that element, before anything behind it is looked at. The answer is 404 whether or not
the target exists, and a lower layer does not answer instead. A link to any other missing
target inside the layer falls through to the next layer. So where a higher layer has a link
to another hidden path, over something that a lower layer answers with 200 or 403, the
response can show whether the target exists: 404 if it does, the lower layer's answer if it
does not. It does not return any of the target's bytes. The fall-through is kept because a
ConfigMap theme with linked directories relies on it. All this applies when the higher layer
is looked at. A name that a lower layer has already answered skips it until a content reload
(§2.4).

The rules also hold while the tree changes, because the layer looks at each name again after
the open, and the name must lead directly to the opened object. If the tree changes during
all four attempts, the answer is 500.
Someone who can write to the volume can still publish a file by giving it a public name,
for example with a hard link or by renaming `.git`. Apart from the backup names, the rules
do not restrict file types, and they do not stop a link to a public name elsewhere in
the layer. What remains open is listed in §6.4.

**Links to hidden files outside `/static/`.** `/static/` and a `static:` homepage refuse a path that resolves through a hidden element. Templates, posts, pages and `site.yaml` do not. They still refuse a link that leaves its layer or leads into `.git` or the reserved namespace. This is a decision (#419). Whoever can write to the volume can already give a file there a public name. Whoever can only commit, or wrote the theme, can already publish every file of that repository. For them, a link adds the files that are on the volume but not in the repository. `/static/` already follows a link to such a file if no element of its path is hidden (scenario 34). This decision adds the hidden ones, including a Kubernetes Secret that is mounted inside the directory. So private files do not belong in these directories, and the guide says so. The same rule for every read was rejected: a theme whose `templates` is a link through a git-sync checkout would not start, and with `posts_dir: current/posts` every post would be left out, because git-sync keeps its checkouts in a hidden directory.

---

## 3 · Functional Test Scenarios

### 3.1 Happy-Path Scenarios

| # | Scenario | Precondition | Action | Expected Result |
|---|----------|--------------|--------|-----------------|
| 1 | Open file from highest-priority layer | `templates/post.html` exists in theme layer | `Open("templates/post.html")` | Returns file from theme layer |
| 2 | Open file from defaults (fallback) | `templates/base.html` only exists in embed.FS | `Open("templates/base.html")` | Returns file from defaults layer |
| 3 | Open file from middle layer | `site.yaml` exists in config layer but not theme or content | `Open("site.yaml")` | Returns file from config layer |
| 4 | ReadFile returns correct content | File content differs between layers | `ReadFile("templates/post.html")` | Returns bytes from highest-priority layer |
| 5 | ReadDir merges entries | Theme has `[a.html, b.html]`, defaults has `[b.html, c.html]` | `ReadDir("templates")` | Returns `[a.html, b.html, c.html]` where `b.html` is from theme |
| 6 | ReadDir returns sorted entries | Multiple layers contribute entries | `ReadDir("templates/partials")` | Entries are sorted lexicographically by name |
| 7 | Stat returns info from highest layer | File exists in two layers with different sizes | `Stat("static/style.css")` | Returns `FileInfo` from highest-priority layer |
| 8 | NewFromPaths with all layers | All four path arguments are valid directories | `NewFromPaths(theme, content, config, defaults)` | `OverlayFS` with 4 layers, `LayerCount() == 4` |
| 9 | NewFromPaths with empty paths | Theme and content paths are empty strings | `NewFromPaths("", "", configPath, defaults)` | `OverlayFS` with 2 layers (config + defaults) |
| 10 | ResolveInfo identifies layer | File exists in content layer | `resolveInfo("posts/hello.md")` | `Resolution{LayerIndex: 1, LayerName: "content"}` (tested via internal package tests or through ContextOverlayFS tracing span attributes) |
| 11 | ReadDir root directory | All layers have files at root | `ReadDir(".")` | ReadDir(".") returns union of all root-level entries from all 4 layers |

### 3.2 Edge Cases & Error Scenarios

| # | Scenario | Input / Condition | Expected Behaviour |
|---|----------|-------------------|--------------------|
| 1 | File not found in any layer | Path does not exist anywhere | Return `fs.ErrNotExist` |
| 2 | Path traversal with `..` | `Open("../etc/passwd")` | Return `fs.ErrInvalid`, log WARN |
| 3 | Absolute path | `Open("/etc/passwd")` | Return `fs.ErrInvalid`, log WARN |
| 4 | Path with null byte | `Open("templates/post\x00.html")` | Return `fs.ErrInvalid` |
| 5 | Path with backslash | `Open("templates\\post.html")` | Return `fs.ErrInvalid` (rejected by `fs.ValidPath`) |
| 6 | Empty path | `Open("")` | Return `fs.ErrInvalid` |
| 7 | Dot path (root) | `Open(".")` | Return root directory file handle |
| 8 | ReadDir on nonexistent directory | No layer has the directory | Return `fs.ErrNotExist` |
| 9 | ReadDir when some layers lack directory | Theme has dir, content does not, defaults has dir | Merge theme + defaults entries, skip missing layers |
| 10 | Nil layer in constructor | `NewOverlayFS(themeFS, nil, defaultsFS)` | Nil layer silently skipped, 2 active layers |
| 11 | Zero layers | `NewOverlayFS()` | All operations return `fs.ErrNotExist` |
| 12 | Concurrent reads | Multiple goroutines call `Open` simultaneously | Thread-safe, no data races |
| 13 | Concurrent read + invalidation | `Open` during `InvalidateLayer` | No panic, consistent result (before or after invalidation) |
| 14 | Layer with permission error | OS returns `EACCES` on a disk layer | Return wrapped OS error immediately. Do NOT fall through — only `fs.ErrNotExist` triggers fallthrough. Log WARN with layer name and error details. |
| 15 | Symlink escape attempt | Symlink in `/data/content/` points to `/etc/` | `fs.ErrInvalid` from `Open`, `ReadFile`, `Stat`, `ReadDir` and `Resolve`, whether or not the target exists. No lower layer is consulted |
| 16 | Very deep nested path | `Open("a/b/c/d/e/f/g/h/file.txt")` | Normal resolution. A directory layer refuses a path that needs more than 255 elements, counted as in §2.7, with `fs.ErrInvalid` |
| 17 | File replaced during read | File is overwritten between `Open` and `Read` | OS-level behavior — file handle sees content at open time (POSIX semantics) |
| 18 | Symlink in user layer pointing outside root | Content layer has symlink → /etc/passwd | `fs.ErrInvalid` from `Open`, `ReadFile`, `Stat`, `ReadDir` and `Resolve`, whether or not the target exists. No lower layer is consulted |
| 35 | Absolute link inside its layer | `static/x.css -> /data/content/static/y.css`, with the layer path as configured or resolved | The file |
| 36 | Link that leaves the layer and comes back | `static/x.css -> ../../content/static/y.css` | `fs.ErrInvalid`; 404 over `/static/` |
| 37 | Entry swapped during a read | A file or directory is replaced by a link into `.git` while a path is being walked | Before the second look at that name (§2.7): the walk starts again and checks the new state. After it: the walk goes on with the file or directory that it holds (§6.4, point 3). In both cases, nothing from `.git` is served through the link |
| 38 | Layer directory replaced at the same path | `mv content old`, then a new `content` | The next lookup in that layer reads the new directory. A name that a lower layer has already answered stays with that layer until a content reload |
| 19 | Stat then Open during concurrent layer swap | Stat resolves layer 2, swap occurs, Open resolves layer 4 | OpenFile() returns consistent handle+info from same layer |
| 20 | Direct request for VCS metadata | `Open(".git/config")` | Refused by name before any layer lookup: `fs.ErrPermission`, whether or not the path exists. Over `/static/` the mount maps every refusal to 404 (scenario 29), so the existence of the path is not observable |
| 21 | Symlink into VCS metadata | Content repo commits `static/x -> ../.git/config` | Resolved path contains `.git`: return `fs.ErrPermission` from `Open`/`ReadFile`/`Stat`. Over `/static/` this is a 404, and the value of refusing the resolved path is that a public-named link cannot publish what the name rule protects. |
| 22 | Symlinked directory into VCS metadata | Content repo commits `static/gitdir -> ../.git`; `ReadDir("static/gitdir")` | Return `fs.ErrPermission`; nothing listed. Over `/static/` this is a 404, and the value of refusing the resolved path is that a public-named link cannot publish what the name rule protects. |
| 23 | `.git` in a directory listing | `ReadDir(".")` on a layer that is a git clone, or `ReadDir` on the directory handle `Open(".")` returns | `.git` entry omitted from the result. The `/static/` mount never lists a directory (scenario 29), so this contract is only reachable through `ReadDir` |
| 24 | Case variant of `.git` | `Open(".GIT/config")` | Treated as `.git` (case-insensitive name match) — `fs.ErrPermission` from `Open`/`ReadFile`/`Stat`/`ReadDir` on every filesystem. Over `/static/` this is a 404 |
| 25 | Direct request inside the reserved namespace | `Open(".blogflow-old-abc123/posts/removed.md")` | Refused by name before any layer lookup: `fs.ErrPermission` from `Open`/`ReadFile`/`Stat`/`ReadDir`/`Resolve`, exactly like `.git`, whatever the layer and whether or not the path exists. Over `/static/` this is a 404 |
| 26 | Reserved namespace in a listing | `ReadDir(".")` on a content layer holding `.blogflow-old-*` / `.blogflow-reclone-*`, or the directory handle `Open(".")` returns | Entries with the `.blogflow-` prefix are omitted from the result |
| 27 | Symlink into the reserved namespace | Content repo commits `static/x -> ../.blogflow-old-abc123/posts/removed.md`, or a symlinked directory `static/old -> ../.blogflow-old-abc123` | Resolved path contains a `.blogflow-` component: `fs.ErrPermission` from `Open`/`ReadFile`/`Stat`, and `ReadDir` of the symlinked directory. Over `/static/` this is a 404, and the value of refusing the resolved path is that a public-named link cannot publish what the name rule protects. |
| 28 | Case variant of the reserved prefix | `Open(".BLOGFLOW-OLD-abc/posts/x.md")` | Treated as reserved (case-insensitive name match) — `fs.ErrPermission` on every filesystem. Over `/static/` this is a 404 |
| 29 | Directory request under the static mount | `GET /static/`, `/static/css` or `/static/css/` | 404: no listing. `safeStaticFS` refuses the directory by the opened handle's mode, so nothing is listed and no layer is named |
| 30 | Dot-prefixed request name under the static mount | `GET /static/.env`, `/static/.git/config`, `/static/.well-known/security.txt` | 404. The requested-name rule has no exception, so a dot-prefixed element is refused before any layer lookup |
| 31 | Link whose target resolves through a dot-prefixed element | Content repo commits `static/media/brand.svg -> ../../.env`; `GET /static/media/brand.svg` | 404. `PublicSub` refuses the resolved path, and `safeStaticFS` turns the refusal into the same 404 a missing file gets — same body, no `Last-Modified`, no `ETag`. If the target did not exist, the link would fall through to the next layer instead: 200 or 403 from below, or 404 if nothing is there. See the limits |
| 32 | Kubernetes atomic-writer mount | A ConfigMap or Secret mounted at the theme root, at `static/` or at `static/css/`; `GET /static/css/main.css` | The file. Exactly one `..<timestamp>` element may be dropped from the resolved path if that gives back the requested name; `..data` is never exempt, and a real directory named `..data` stays refused |
| 33 | Static homepage that is or goes through a hidden link | `site.homepage: "static:docs/index.html"`, `docs/index.html -> ../.env` | The post list, one WARN `static homepage refused` per content reload, and nothing cached; a homepage file the server may not read is not reported as refused, because the errno tells the two apart |
| 34 | Link to a public name elsewhere in the layer | Content repo commits `static/media -> ../media`; `GET /static/media/images/hero.png` | The file. The rule is about names and hidden elements, not about a subtree; the backup rule judges the requested name only, so a link `data.txt -> backup.sql` is served (#416) |
| 39 | A git-sync link (content, theme or config) switched to another checkout | `current` goes from `.worktrees/<commit A>` to `.worktrees/<commit B>`, then `RelinkLayer("content")` | The next lookup reads checkout B, also for a name that was missing in A. Links that lead out, `.git` and the reserved namespace are refused as before |
| 40 | Content, theme or config link switched to a target that is not accepted | The link names a directory outside the rule in §5.4, a file, or nothing | `RelinkLayer` returns an error that does not name the target. The layer keeps its directory |
| 41 | Lookup during a relink | A lookup took the layer before the relink, and the old checkout is deleted before it opens the directory | A lower layer may answer this one lookup. The next lookup reads the new checkout. A file that was already open stays readable |
| 42 | Backup name | `GET /static/backup.sql`, `/static/DUMP.SQL.GZ`, `/static/app.bak~` | The 404 of a missing file; no lower layer answers |
| 43 | security.txt | `static/security.txt`; `GET /.well-known/security.txt` | The file, as `text/plain; charset=utf-8`; a link to a hidden file is 404 |
| 44 | Linked directory under `templates/` | `templates/partials -> ../shared`, or `-> ..data/partials` in a ConfigMap mount | Its files are loaded and merged with the same directory of the other layers. A link that is refused or loops stops the start, and at a reload the previous templates stay. A link whose target is missing hides nothing of a lower layer. A link whose name starts with `..` is ignored unless the name ends in `.html`: Kubernetes replaces such links while a mount changes |
| 45 | Theme or config link switched to another checkout | The link under `--theme` or `--config` goes from `.worktrees/<commit A>` to `.worktrees/<commit B>`, then the composite relinker relinks the theme layer, the config layer and the content layer | The next lookup reads the new checkout for the switched layer, also for a name that was missing in A, and the negative cache entries the change can make wrong are cleared. Links that lead out, `.git` and the reserved namespace are refused as before |
| 46 | One link of the three is not accepted | The theme and config layers relinked, then `RelinkLayer("content")` returns an error | No reload runs. The theme and config layers keep their new directories; the content layer keeps its old one. Pages, the feed and the search keep the previous content while `/static/` can come from the new checkout. The next check that accepts all three relinks the rest and reloads once |

### 3.3 Integration Test Boundaries

| Integration Point | Real in Tests | Mocked in Unit Tests | Notes |
|-------------------|:------------:|:-------------------:|-------|
| `embed.FS` (defaults layer) | ✅ | — | Use `testing/fstest.MapFS` as a stand-in |
| Directory layer (`diskLayer`) | ✅ in integration | ✅ via `fstest.MapFS` in unit | Integration tests use `t.TempDir()` |
| `internal/gitops` invalidation | ❌ | ✅ | Test the `InvalidateLayer` API directly |
| `internal/theme` template loading | ❌ | ✅ | Theme engine tested separately with mock `fs.FS` |
| `internal/content` content scanning | ❌ | ✅ | Content pipeline tested separately with mock `fs.FS` |

### 3.4 Acceptance Criteria Mapping

| Acceptance Criterion | Test Scenario(s) | Coverage |
|----------------------|-------------------|----------|
| Files resolve from highest-priority layer | §3.1 #1, #2, #3, #4 | ✅ Covered |
| ReadDir returns union of all layers | §3.1 #5, #6 | ✅ Covered |
| Path traversal is blocked | §3.2 #2, #3, #4, #5, #6, #15 | ✅ Covered |
| Works with zero external files (defaults only) | §3.1 #9 | ✅ Covered |
| Thread-safe under concurrent access | §3.2 #12, #13 | ✅ Covered |
| Nil/empty layers handled gracefully | §3.1 #9, §3.2 #10, #11 | ✅ Covered |
| Layer invalidation clears caches | §3.2 #13, §4.6 | ✅ Covered |
| Standard `fs.FS` interface compliance | All §3.1 scenarios | ✅ Covered |

---

## 4 · Performance

### 4.1 Expected Load Profile

The overlay FS sits on the hot path for every HTTP request that requires file resolution. BlogFlow reads posts, pages and templates at the start and at each reload and keeps them in memory, so a request for a post or page looks up no file. A request under `/static/` does.

| Blog Tier | Daily Visitors | Overlay Reads/sec (steady) | Overlay Reads/sec (peak) |
|-----------|:--------------:|:--------------------------:|:------------------------:|
| Small | ~100 | < 1 | ~10 (after content update) |
| Medium | ~5,000 | ~5 | ~50 (full reload) |
| High-traffic | ~50,000+ | ~20 | ~200 (full reload) |

The peak scenario is a full reload triggered by a content or theme update. During a reload, every template + content file is read once through the overlay. For a blog with 500 posts and 20 templates, this is ~520 file reads in a burst.

### 4.2 Latency Targets

| Percentile | Target | Measurement Point |
|------------|--------|-------------------|
| p50 | ≤ 50 µs | `OverlayFS.Open()` to file handle returned |
| p95 | ≤ 200 µs | `OverlayFS.Open()` including disk I/O on miss |
| p99 | ≤ 1 ms | `OverlayFS.Open()` worst case (4 layers, cold cache) |

These are per-file-operation latencies. For posts and pages, request latency is governed by template execution, not the overlay FS.

On a directory layer, the p50 target was met up to depth 2 and missed at depth 5 and through
a Kubernetes mount, as measured on macOS (§4.6). It was not measured on Linux.

**NFS caveat**: Targets assume local-disk PVC (SSD/NVMe). For NFS-backed volumes (EFS, GCP Filestore), cold stat() calls take 10–50ms; p99 target is 50–200ms per layer. Negative cache warm-up after the start and after each reload is critical. Recommend local-disk StorageClass for production.

### 4.3 Throughput Targets

- **Sustained**: 1,000 file operations/sec on a single core (dominated by OS filesystem cache)
- **Burst**: 5,000 file operations/sec during a reload
- **Bottleneck**: disk I/O on cache-cold reads; mitigated by OS page cache and negative caching

### 4.4 Scaling Strategy

The overlay FS scales **vertically** within the BlogFlow process. It is a stateless, in-memory abstraction over filesystem calls — no horizontal scaling needed.

- **Scaling bottleneck**: lookups in upper layers that don't contain the requested file. With 4 layers, worst case is one failed lookup in each layer. In a directory layer, a lookup takes several system calls.
- **Mitigation**: when a lower layer answers a name, the negative cache remembers that layer, and later lookups skip the layers above it. A name that no layer has is not cached: each lookup goes through every layer again.
- **OS page cache**: After the first read, file contents live in the OS page cache. Subsequent reads are memory-speed.

### 4.5 Resource Budgets

| Resource | Budget per Replica | Notes |
|----------|-------------------|-------|
| CPU | Negligible (< 1% of request CPU) | Dominated by template rendering downstream |
| Memory | ~2 MB for negative cache | Bounded by maxNegCacheEntries (default 100K, configurable). At capacity, the least recently used entry of a shard is evicted. The cost is an extra lookup, not a wrong answer. |
| File descriptors | At most 3 for each lookup in progress, at any depth (measured at depths 5, 60 and 200) | One more for each file that a caller keeps open |
| Storage | 0 (stateless) | Reads from existing volumes, no writes |

### 4.6 Performance Test Plan

**Benchmark suite** (`overlayfs_bench_test.go`):

| Benchmark | Description | Pass Threshold |
|-----------|-------------|---------------|
| `BenchmarkOpen_TopLayer` | Open a file that exists in layer 1 | ≤ 50 µs/op |
| `BenchmarkOpen_BottomLayer` | Open a file that falls through to layer 4 | ≤ 200 µs/op |
| `BenchmarkOpen_NotExist` | Open a file that doesn't exist anywhere | ≤ 200 µs/op |
| `BenchmarkOpen_NegCacheHit` | Open a file with a warm negative cache | ≤ 10 µs/op |
| `BenchmarkReadDir_Union` | ReadDir with entries in 3 of 4 layers | ≤ 500 µs/op |
| `BenchmarkOpen_Parallel` | 8 goroutines calling Open concurrently | No race detector warnings |

CI does not run or compare these benchmarks, because shared runners vary too much for a
timing limit. Run them with
`go test -run '^$' -bench . -benchmem -count=5 ./internal/overlayfs/`. The benchmarks in the
table above use layers in memory. On a directory layer an open costs a few system calls for
each path element. The table below is a one-off measurement; its benchmarks are not in the
repository.

All three columns were measured in one session, interleaved, five runs each, so a change in
the machine's load hits all three the same way. They were measured on macOS (darwin/amd64,
APFS) with the walk of §2.7; they were not measured on Linux, which is the production
platform. `d115c3c` is the last commit that served directory layers through `os.DirFS`. The
fixture has `a.css` at depth 1, `static/a.css` at depth 2,
`static/css/vendor/fonts/a.woff2` at depth 5, a Kubernetes atomic-writer mount, a
relative link, a directory with 50 entries and 2,000 posts.

| Benchmark | v0.5.0 | `d115c3c` (`os.DirFS`) | Walk (§2.7) |
|---|---|---|---|
| Open, depth 1 | 19.7 µs | 17.2 µs | 29.8 µs |
| Open, depth 2 | 19.1 µs | 20.3 µs | 42.4 µs |
| Open, depth 5 | 23.4 µs | 24.5 µs | 80.9 µs |
| Open, Kubernetes mount | 29.7 µs | 34.7 µs | 64.8 µs |
| Open, relative link | 22.6 µs | 22.4 µs | 34.9 µs |
| Stat, depth 5 | 14.7 µs | 14.4 µs | 67.2 µs |
| ReadDir, 50 entries | 48.0 µs | 56.6 µs | 178.0 µs |
| Read 2,000 posts, without listing | 55.6 ms | 50.7 ms | 98.4 ms |
| Read 2,000 posts, with listing | 62.3 ms | 51.8 ms | 109.2 ms |

---

## 5 · Security

### 5.1 Authentication & Authorization

The overlay FS does not handle authentication or authorization directly. It is an internal component invoked by other BlogFlow subsystems. Access control is enforced at two levels:

- **HTTP layer**: The HTTP server controls which URLs are routable. Static assets are served from an explicit `/static/` prefix, and `static/security.txt` also at `/.well-known/security.txt`; templates are never directly accessible via HTTP.
- **Filesystem layer**: Each directory layer is confined to its base directory by the walk in §2.7 and by `os.Root`. The overlay FS validates all paths with `fs.ValidPath()` first.

There is no per-file ACL. All files visible through the overlay are considered readable by the BlogFlow process. This is appropriate because the process runs as UID 65532 (nonroot) with read-only access to content volumes.

### 5.2 Data Classification & Encryption

| Data Element | Classification | Encrypted at Rest | Encrypted in Transit |
|-------------|----------------|:-----------------:|:--------------------:|
| Templates (`.html`) | Internal | N/A (filesystem) | ✅ (HTTPS to client) |
| Content (`.md`) | Public (after rendering) | N/A (filesystem) | ✅ (HTTPS to client) |
| Configuration (`.yaml`) | Internal | N/A (filesystem) | N/A (not transmitted) |
| Static assets (CSS/JS/images) | Public | N/A (filesystem) | ✅ (HTTPS to client) |
| Embedded defaults | Public | N/A (compiled in) | ✅ (HTTPS to client) |

No data handled by the overlay FS is classified as confidential or restricted. Configuration files must never contain secrets — the copilot instructions and security SME spec are explicit that secrets are injected via environment variables, not config files.

### 5.3 Input Validation & Sanitization

**Path validation** (enforced on every public method):

| Check | Implementation | Threat Mitigated |
|-------|---------------|-----------------|
| `fs.ValidPath(name)` | Go stdlib — rejects empty, absolute, `..`, backslash, null bytes, trailing slash | Path traversal, null byte injection |
| Walk and `os.Root` confinement | Each path element is checked and opened inside the directory that holds it (§2.7) | Directory escape, also by a link swapped in during a read |
| `filepath.EvalSymlinks` on base paths | Links in the base path are resolved when the layer is made, and again at a relink, which accepts only another checkout (§5.4) | A base path that is itself a link, and a link that is switched to another place |
| Non-interpretation of file content | Overlay returns raw bytes; parsing is the caller's responsibility | Injection via file content |
| VCS metadata exclusion | Any requested path with a `.git` element (case-insensitive) is refused by name before layer lookup; on directory layers, a link that leads to or through a `.git` element is also refused. Both return `fs.ErrPermission` from `Open`/`ReadFile`/`Stat`/`ReadDir`; `.git` is omitted from merged listings and from directory handles returned by `Open` on every layer | Publishing `.git/config` (which can hold the remote URL and credentials) through a committed symlink |
| Reserved namespace exclusion | Any requested path with an element starting with `.blogflow-` (case-insensitive) is refused by name before layer lookup, through the same predicate and at the same sites as `.git` (`Open`, `ReadFile`, `Stat`, `ReadDir`, `Resolve`); on directory layers a link that leads to or through it is refused too. Reserved names are omitted from merged listings and from directory handles. `ReservedPrefix` is exported by this package so the owner of the namespace cannot drift from it | Publishing a parked checkout's files — content deleted upstream for a takedown or an erasure — through a latent route that serves the content root, or through a committed symlink |

**Size limits**: The overlay FS does not enforce file size limits. Downstream consumers (template parser, markdown parser, config loader) enforce their own limits. The content pipeline rejects a markdown file whose body exceeds 10 MiB, or whose file exceeds 10 MiB + 64 KiB + 11 bytes (the front matter block plus its delimiters); the config loader rejects YAML files > 1 MB. The scanner opens the file and reads the size from the returned handle, per the TOCTOU mitigation rule in §5.4, and refuses an oversized file before reading any of its content.

**Unicode normalization**: Path inputs are not Unicode-normalized. The overlay assumes that callers pass paths in NFC form. macOS filesystems treat normalization differently, so use Linux in production. The link rules in §2.7 are the same on both.

### 5.4 Content Integrity

**Path traversal prevention:**
- `fs.ValidPath()` is the first check in every public method. It rejects any path containing `..`, any absolute path, any path with backslash or null bytes. This is a Go stdlib function with well-tested behavior.
- The walk and `os.Root` are the second layer of defense. If a path got past `fs.ValidPath()`, a directory layer would still refuse to open, stat or list anything outside its directory.

**Symlink handling:**
- `NewFromPaths` calls `filepath.EvalSymlinks` on each base path. If `/data/content` is a link to `/data/content-abc123`, the layer uses the resolved directory.
- Links inside a layer are followed under the rules in §2.7. A link from `/data/content/evil` to `/etc/passwd` is refused.
- Content and theme layers are git clones, so the layer root contains `.git/`. Staying inside the root is not enough: a committed symlink such as `static/x -> ../.git/config` stays inside the root yet would publish the repository config. Every disk layer therefore refuses any path that is, or resolves to, something under `.git` (`fs.ErrPermission`, not `fs.ErrInvalid`, so callers can tell a policy refusal from an invalid path). This is git-specific policy in a generic abstraction; it is placed here because the overlay is the one choke point every consumer (`http.FileServerFS`, template loader, content scanner) goes through.

**Reserved namespace (`.blogflow-`).** The same argument applies to the directories the engine keeps inside a content volume. A gitops re-clone stages the new checkout in `<content>/.blogflow-reclone-<rand>` and parks the previous one in `<content>/.blogflow-old-<rand>`; they must live inside the content directory because that directory is the volume mount point and its parent is a read-only root filesystem. The parked directory is a complete previous checkout: it can hold files the repository no longer contains, including content removed for a takedown or an erasure, plus contributor names and emails in its `.git`. "Leading dot" is not a control, so the namespace is enforced here, by the same predicate and at the same sites as `.git`, with the same case-insensitive matching. Refusal is `fs.ErrPermission` (not `fs.ErrNotExist`) so a policy refusal is distinguishable from an absent path, exactly as for `.git`. Content repos must not commit `.blogflow-*` paths: they are never published. A committed path is not engine scaffolding either — git cannot track an empty directory or a `.git` path component, and the swap record lives in a real `.git` — so gitops leaves it in place and logs one warning instead of removing it.

**TOCTOU mitigation**: Callers should prefer `Open()`-then-`Stat()` on the returned file handle (atomic, single layer resolution) over `Stat()`-then-`Open()` (two-phase, may resolve from different layers during concurrent invalidation). The API provides `OpenFile(name string) (fs.File, fs.FileInfo, error)` as a convenience that returns both atomically.

**Git-sync link switch:**
- git-sync publishes a commit by switching a link, for example `/data/content/current` from `.worktrees/<old commit>` to `.worktrees/<new commit>`. With the `sidecar` strategy and `--content` at such a link, BlogFlow checks each of the three paths once a second and follows a switch without a restart.
- **What is followed.** The new directory may differ from the directory at startup in exactly one path element, where one full commit hash replaces another. The replaced hash is the last one in the startup directory that is not written in the path you passed with `--content`, `--theme` or `--config`. If there is none, no switch is followed until a restart; BlogFlow logs a warning at startup when the path in `--content` goes through a link that leads to no checkout. With the `sidecar` strategy and no `--content`, it follows no link, and logs a warning at startup for a `--theme` or `--config` path that goes through a checkout. A directory behind the link, such as `/data/content/current/docs`, and a template or config directory inside such a link, is followed too. Every switch is compared with the directory at startup, so a series of switches cannot lead anywhere else. Every other target is refused.
- **What is trusted.** The directory at startup is accepted as it is and is not checked against this rule (§6.4, item 13). A restart therefore accepts whatever the link names at that moment.
- **What a switch replaces.** The whole layer changes in one step and keeps its rules (§2.7). Names that a lower layer answered before are looked up again. Then BlogFlow reloads the configuration, the templates and the content, in that order.
- **When a switch cannot be followed.** BlogFlow relinks the theme and config layers before the content layer, and reloads only when every relink in that pass succeeded. If one fails, the layers that were relinked before it already serve their new directories; the others keep theirs, and no reload runs. Pages, the feed and the search keep the previous content, including posts that the new commit removed, while `/static/` can already come from the new checkout. If git-sync has deleted a directory, lower layers answer for `/static/`, or the answer is 404. BlogFlow keeps trying: the next check that accepts every link relinks the rest and reloads. If every link was followed but the reload fails, pages, the feed and the search also keep the previous content, while `/static/` comes from the new checkouts. BlogFlow tries the reload again.
- **What is not atomic.** Until BlogFlow has seen a switch, `/static/` comes from the previous checkout, or from lower layers if that checkout is deleted. The layers are relinked one after another, so a request between two relinks can read one layer's new checkout with another's previous one; with separate git-sync links for the three paths, one check and one reload can publish a new config with posts and pages from the previous content checkout. If the link switches between two relinks of the same check, the check can succeed with some layers on one checkout and the rest on the next; the next check relinks the remaining layers and reloads again. It fails as a relink failure only if the target is refused or missing when a step resolves. If the link switches again during a reload, the published content can be mixed or incomplete until the next check reloads it. A lookup that is running during a relink can still get its answer from the previous checkout or from a lower layer. That answer is not remembered.
- `InvalidateLayer` does not change which directory a layer uses, and `ReplaceLayer` refuses a directory layer.

---

## 6 · Threat Model

### 6.1 Trust Boundaries

```mermaid
graph LR
    subgraph "Fully Trusted"
        Embed["embed.FS<br/>(compiled defaults)"]
    end
    subgraph "Semi-Trusted — User-Controlled"
        ThemeDir["/data/theme/<br/>(git-synced theme repo)"]
        ContentDir["/data/content/<br/>(git-synced content repo)"]
        ConfigDir["/data/config/<br/>(user config)"]
    end
    subgraph "Overlay Boundary"
        OFS["OverlayFS<br/>Path validation · Layer confinement"]
    end
    subgraph "Consumers — Internal"
        TP["Template Parser<br/>(html/template)"]
        MP["Markdown Parser<br/>(goldmark)"]
        CL["Config Loader<br/>(yaml.v3)"]
        SA["Static Asset Server<br/>(http.FileServer)"]
    end

    Embed -->|immutable| OFS
    ThemeDir -->|mutable, user files| OFS
    ContentDir -->|mutable, user files| OFS
    ConfigDir -->|mutable, user files| OFS
    OFS -->|validated fs.File| TP
    OFS -->|validated fs.File| MP
    OFS -->|validated fs.File| CL
    OFS -->|validated fs.File| SA
```

### 6.2 Threat Actors & Attack Surfaces

| Threat Actor | Attack Surface | Motivation |
|-------------|----------------|------------|
| Malicious content author | Content layer files (markdown, front matter) | Inject XSS via markdown, overwrite templates, escalate access |
| Compromised theme repo | Theme layer files (templates, CSS, JS) | Inject malicious JavaScript via template control, deface site, bypass CSP headers, exfiltrate visitor data. Note: html/template auto-escaping does NOT protect here — the attacker controls the template itself. |
| Compromised git-sync sidecar | The files in its checkout, and the link that names the checkout | Publish content of its choice, or point the content layer at another directory that BlogFlow can read |
| Path traversal attacker | Any `Open`/`ReadFile`/`Stat` call with crafted path | Read files outside overlay boundary (e.g., `/etc/passwd`, env vars) |
| Denial-of-service | Thousands of requests for nonexistent paths | Exhaust filesystem I/O with stat storms |
| User-authored symlink in content/theme git repo | Content/theme layer files (symlinks) | Escape overlay root to read credentials, secrets, or system files; or point *within* the root at `.git/config` to publish the remote URL and any credentials in it |
| Operator routing misconfiguration | HTTP server serves non-public file types from overlay | Expose `.env`, editor swap files and directory listings from a content layer by direct URL. `/static/` refuses those and backup names now (§2.7, scenarios 29–33 and 42), but a public-named `.pem` or `.key` is still served: the backup list is best effort (#416) |

### 6.3 STRIDE Analysis

| Threat Category | Applicable? | Threat Description | Mitigation |
|----------------|:-----------:|--------------------|------------|
| **S**poofing | ❌ | Overlay FS has no identity/auth — not applicable | N/A |
| **T**ampering | ✅ | Attacker modifies files in a disk layer to alter rendered output (e.g., inject `<script>` in a template) | Templates from user-controlled layers (theme, content) are treated as semi-trusted input. `html/template` auto-escaping protects data values injected INTO templates but does NOT protect against a malicious template itself. Actual mitigations: (a) operator controls which theme repo is mounted, (b) git commit signing recommended for theme repos (REQ-OFS-009), (c) template function allowlist — only safe functions registered (no functions returning `template.HTML`, `template.JS`, or `template.URL` types), (d) monitoring for unexpected template changes. |
| **R**epudiation | ✅ | Attacker modifies content and denies responsibility | Git history provides audit trail. Overlay FS logs layer resolution at DEBUG level. |
| **I**nformation Disclosure | ✅ | Path traversal escapes overlay root to read sensitive files (`/etc/passwd`, secrets mount); in-root symlink to `.git/config` publishes the git remote URL | `fs.ValidPath()` + the walk and `os.Root` confinement (§2.7) + `filepath.EvalSymlinks` on the base paths at construction. When BlogFlow follows git-sync's link, it resolves the path again and checks the target before it uses it (§5.4). VCS metadata exclusion (§5.3) refuses any path that leads to or through `.git`. Templates never served raw — only rendered output. |
| **D**enial of Service | ✅ | Flood of requests for nonexistent paths causes a storm of lookups across all 4 layers | The limits in §2.7 bound the cost of one lookup. A name that no layer has is not cached, so each request for it goes through every layer. Posts and pages are rendered at the scan and kept in memory: a request for one, or for one that does not exist, looks up no file, but it still runs the page template. Requests under `/static/` do look up files, and so does `/` while the file of a `static:` homepage is missing or refused. BlogFlow limits the request rate only for the webhook; a proxy must do it for pages and `/static/`. |
| **E**levation of Privilege | ✅ | Attacker places a file in a higher-priority layer to shadow a safe default (e.g., override `base.html` to remove CSP headers) | Layer priority is explicit and documented. **Namespace partitioning**: the config loader reads ONLY from the config and defaults layers (bypassing theme and content layers). This prevents content repo authors from shadowing operator config. Template and content resolution uses all layers. Operators control which directories are mounted. Monitoring alerts on unexpected theme/config changes. |

### 6.4 Mitigations & Residual Risks

| Threat | Mitigation | Residual Risk |
|--------|-----------|---------------|
| Path traversal | `fs.ValidPath()` + the walk + `os.Root` | **Low**: relies on the Go standard library and on the walk's tests |
| Template injection | `html/template` auto-escaping; raw HTML disabled in goldmark | **Medium** — Attacker who controls theme templates can inject arbitrary HTML/JS. Mitigated by operator mount control and recommended commit signing, but no technical enforcement in the overlay FS itself. |
| Layer shadowing (EoP) | Documented layer priority; operator controls mounts | **Medium** — if attacker gains write to theme volume, they can shadow defaults. Mitigated by read-only mounts where possible and monitoring. |
| DoS via stat storm | Limits on one lookup (§2.7); requests for posts and pages look up no file; rate limiting in a proxy | **Low**: one request costs a bounded number of system calls, but BlogFlow does not limit how many requests arrive |
| Symlink escape | The walk refuses the link; `os.Root` refuses to leave the directory it holds (§2.7) | **Low**: an operator can still mount a directory that itself holds private files |
| In-root symlink to `.git` | VCS metadata exclusion on every directory layer (§5.3), checked at every element before it is opened | **Low**: the rule is about names. A hard link to a `.git` file, or a renamed `.git`, is not recognized. Both need write access to the volume |
| In-root symlink to a hidden file under `/static/` | `PublicSub` refuses a resolved path with a dot-prefixed element, except one Kubernetes atomic-writer timestamp directory (§2.7) | **Low** — a dotfile, a `.git` file, an editor swap file and a listing are unreachable, but a *public-named* file that is not on the backup list is still served: `static/server.pem`, `static/id_rsa` and `static/site.zip` are one URL away from disclosure. A link to another public name in the layer is published on purpose (scenario 34) |
| In-root symlink to a hidden file in `templates/`, posts, pages or `site.yaml` | Followed, by decision (§2.7) | **Low**: someone who can add a link can publish a hidden file that is on the volume but not in the repository. Keep private files out of the mounted directories. |
| Tree changes during a read | After each open, the name must still lead directly to the opened object; four attempts, then an error | **Low**: see "What remains open" below |
| git-sync compromise | While BlogFlow runs, the content, theme and config layers follow git-sync's link only from one checkout to another in the same place (§5.4). Pod security and RBAC limit what else git-sync can reach | **Accepted**: git-sync decides what the site publishes. It can write any file into its checkout, and it can choose the first target of the link (item 13 below) |

**What remains open:**

1. **Hard links, copies and bind mounts.** A secret that has a permitted name is served. This needs write access to the volume; a git commit cannot create a hard link.
2. **A renamed `.git`.** The rule is about names. If `.git` is renamed, or a repository is stored under another name, its files are ordinary files.
3. **Not a snapshot.** Each element is checked at its own moment. A directory that is moved during an operation can still be read by that operation. A takedown applies to operations that start after it.
4. **Two files with one number.** Identity is device and inode number. The layer looks at the name again while it holds the opened object, so a number that was freed and used again cannot mislead it. Some network and FUSE file systems give one number to two files that exist at the same time. There, a link that is swapped in during a read can pass the check.
5. **Unstable inode numbers.** On a network file system that changes them between calls, reads fail with "file changed while it was being opened". Nothing is exposed.
6. **Other spellings of `.git`.** Some file systems accept them, such as HFS+ ignored characters or NTFS short names. The rule ignores case only.
7. **Pipes exchanged for a directory.** A local writer who does this between two steps can block one request. Git cannot create pipes.
8. **The layer path itself.** Someone who can write to a parent of the layer directory can defeat the root check with two swaps in one operation.
9. **Constant renaming.** A file that is replaced without pause can answer 500 until that stops.
10. **Unconfined layers.** A plain `os.DirFS` passed to `NewOverlayFS` gets the requested-name rule only. BlogFlow does not do this.
11. **Public names that are not on the backup list** are served (#416). So is a listed name
    in another spelling that the file system accepts, as in item 6, for example `backup.ſql`
    on a disk that ignores case.
12. **A directory that is replaced during a read.** A name in it can look missing for a moment, and a lower layer then answers. If one does, that answer stays until the next content reload.
13. **The first target of the link.** When BlogFlow starts, the content, theme and config layers accept the directory that the configured path leads to. Someone who can write to the volume can point the link at another directory and wait for a restart. Mount only what BlogFlow needs into its container.

---

## 7 · Observability

### 7.1 Logging Strategy

| Log Level | When Used | Example |
|-----------|-----------|---------|
| ERROR | Layer construction failure (base path does not exist or is inaccessible) | `"failed to initialize theme layer" path="/data/theme" error="no such directory"` |
| WARN | Path traversal attempt blocked | `"path validation rejected" path="../etc/passwd" error="invalid path" remote_addr="10.0.0.5"` |
| WARN | Layer access error (permission denied) | `"layer access error" layer="theme" path="templates/post.html" error="permission denied"` |
| INFO | Layer initialized successfully | `"overlay layer initialized" layer="theme" path="/data/theme"` |
| INFO | Layer invalidated (hot-reload) | `"layer cache invalidated" layer="content" trigger="fsnotify"` |
| DEBUG | File resolution path (which layer served the file) | `"file resolved" path="templates/post.html" layer="theme" layer_index=0 duration_us=42` |
| DEBUG | Negative cache hit | `"negative cache hit" path="templates/post.html" skip_layers=2` |

DEBUG-level logs are sampled at 1% in production (configurable via `BLOGFLOW_OVERLAY_DEBUG_SAMPLE_RATE`). Full DEBUG output in development mode. Prefer span attributes (§7.3) for per-file resolution data in production.

All log entries include `component="overlayfs"` for filtering. Path traversal warnings include the request context (`request_id`, `remote_addr`) when available.

The overlay does not log a relink. The `sidecar` strategy in `internal/gitops` logs a switch after its content is published, and each reason why it could not follow or publish one. These lines name the watched content directory (`dir`), for a relink the flag whose link could not be followed (`flag`), and the reason. The line at startup and the line for a published switch also name the commit hash. They never name a refused target.

### 7.2 Metrics & Dashboards

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `blogflow_overlay_resolve_duration_seconds` | Histogram | `op` (`open`, `stat`, `readfile`, `readdir`) | Time to resolve a file through the layer stack |
| `blogflow_overlay_layer_hit_total` | Counter | `layer` (`theme`, `content`, `config`, `defaults`) | Number of times each layer served a file |
| `blogflow_overlay_miss_total` | Counter | — | Files not found in any layer |
| `blogflow_overlay_negcache_hit_total` | Counter | — | Negative cache hits (avoided layer checks) |
| `blogflow_overlay_negcache_size` | Gauge | — | Current number of entries in the negative cache |
| `blogflow_overlay_path_rejected_total` | Counter | `reason` (`traversal`, `absolute`, `invalid`) | Path validation rejections (security signal) |
| `blogflow_overlay_invalidation_total` | Counter | `layer` | Layer cache invalidation events |
| `blogflow_overlay_layer_error_total` | Counter | `layer`, `error_type` (`permission_denied`, `io_error`, `timeout`) | Non-ErrNotExist errors per layer |
| `blogflow_overlay_readdir_entries_total` | Histogram | `layer` | Entries contributed per layer in ReadDir union merge |
| `blogflow_overlay_layer_configured` | Gauge | `layer` | Set to 1 for each layer that was configured at startup (non-empty path) |

**Dashboard: Overlay FS Health**
- Layer hit distribution (stacked bar by layer) — shows how many files come from customization vs. defaults
- Resolve latency heatmap (p50/p95/p99)
- Path rejection rate (security anomaly detection)
- Negative cache hit ratio (efficiency indicator)

Failed relinks and the reloads of the `sidecar` strategy are counted by `internal/gitops` in `blogflow_sync_reload_total`. The [deployment guide](../../deployment-guide.md) explains its outcomes.

### 7.3 Distributed Tracing

The `ContextOverlayFS` wrapper (not the raw `OverlayFS`) creates child spans. The wrapper extracts trace context from `context.Context` and injects `request_id`, `remote_addr` into WARN-level log entries for security correlation.

| Span Name | Attributes | Notes |
|-----------|------------|-------|
| `overlayfs.open` | `fs.path`, `fs.layer`, `fs.layer_index`, `fs.cached` | Created on every file resolution |
| `overlayfs.readdir` | `fs.path`, `fs.entry_count`, `fs.layers_checked` | Created on directory union merge |

Spans are only created if an active trace context exists in the calling goroutine (via `context.Context`). The overlay FS never creates root spans — it always participates in a trace started by the HTTP handler.

### 7.4 Alerting Rules & Escalation

| Alert Name | Condition | Severity | Response |
|------------|-----------|----------|----------|
| `OverlayHighRejectRate` | `blogflow_overlay_path_rejected_total` rate > 10/min for 5 min | 🟠 High | Investigate potential path traversal attack; review HTTP access logs |
| `OverlayLayerUnavailable` | Layer initialization failure logged at ERROR level | 🔴 Critical | Check volume mounts; verify git-sync sidecar is running; check PVC status |
| `OverlayHighLatency` | `blogflow_overlay_resolve_duration_seconds` p99 > 5 ms for 10 min | 🟡 Warning | Check disk I/O; verify OS page cache is warm; check for inode exhaustion. **NFS note**: For NFS-backed volumes (EFS, GCP Filestore), adjust threshold to > 250 ms — cold stat() calls on NFS take 10–50ms per layer (see §4.2 NFS caveat). |
| `OverlayDefaultsOnly` | `blogflow_overlay_layer_configured{layer="theme"} == 1 AND blogflow_overlay_layer_hit_total{layer="theme"}` rate = 0 for 30 min | 🟡 Warning | Theme layer may be missing or empty; verify volume mount. Only fires when a theme layer is explicitly configured. Zero-config deployments (no theme path) do not trigger this alert. |
| `OverlayNegCacheHighWatermark` | `blogflow_overlay_negcache_size` > 75K entries for 5 min | 🟡 Warning | Investigate path diversity; consider increasing limit or adding HTTP rate limiting |
| `OverlayContentLayerUnavailable` | `blogflow_overlay_layer_configured{layer="content"} == 1 AND blogflow_overlay_layer_hit_total{layer="content"}` rate = 0 for 10 min AND `blogflow_overlay_resolve_duration_seconds_count` rate > 0 | 🔴 Critical | Content layer missing while requests are being served — blog posts not serving; check git-sync, PVC status. Only fires when content layer is configured AND traffic is present. |
| `OverlayLayerIOErrors` | `blogflow_overlay_layer_error_total` rate > 0 for 5 min | 🟠 High | Infrastructure errors on a layer; check disk, NFS, permissions |
| `OverlayInvalidationRateAnomaly` | rate(blogflow_overlay_invalidation_total[5m]) > 1/sec sustained for 5 min | 🟡 Warning | Investigate fsnotify watcher or git-sync poll configuration; possible watcher runaway loop |

---

## 8 · Rollout & Risk

### 8.1 Rollout Strategy

The overlay FS is a foundational library component — it is not deployed independently. It ships as part of the BlogFlow binary. Rollout strategy:

1. **Phase 1 — Library implementation**: Implement `OverlayFS` with full test coverage. Merge to `main` via PR.
2. **Phase 2 — Integration**: Wire overlay FS into config loader, theme engine, and content pipeline. Each integration is a separate PR. Pre-condition: embed.FS defaults directory must contain at minimum one template and one config default before Phase 2 integration PRs are merged.
3. **Phase 3 — Default theme**: Populate `defaults/` with the embedded default theme and config. Verify the binary works with zero external files.
4. **Phase 4 — Hot-reload**: The content, theme and config layers follow a git-sync link switch (§5.4). A file that is added in place to a theme or config directory needs a content reload or a restart, by decision (§2.4, #420).

Since this is a library, there is no canary or blue-green deployment. Quality is ensured by test coverage, benchmarks, and integration testing in the CI pipeline.

### 8.2 Rollback Plan

- **Pre-integration (Phase 1)**: Revert the merge commit. No downstream impact.
- **Post-integration (Phase 2+)**: If the overlay FS introduces a regression, deploy the previous release and follow the rollback steps in the [deployment guide](../../deployment-guide.md). Do not point a consumer at a plain `os.DirFS` instead: it has none of the rules for links, `.git` and the reserved namespace (§6.4).
- **Rollback time**: Phase 1 (library only): ~30 min (revert PR + CI build). Phase 2+ (integrated): 2–4 hours (revert integration PRs across config/theme/content). Each integration is a separate PR, enabling surgical rollback.

### 8.3 Risk Register

| Risk | Likelihood | Impact | Mitigation |
|------|:----------:|:------:|------------|
| Performance regression from stat storms (a failed lookup in each of 4 layers) | Medium | Medium | Negative cache for names that a lower layer answers; requests for posts and pages look up no file; benchmarks run by hand (§4.6) |
| Symlink handling differences across OS (Linux vs. macOS vs. Windows) | Low | Medium | One walk on every platform (§2.7); CI tests on Linux, the production OS; macOS tested in dev |
| Race condition during hot-reload (read during layer swap) | Low | High | `sync.RWMutex` protects layer slice; negative cache cleared atomically on invalidation |
| Negative cache goes stale (file added to upper layer but cache says "not there") | Medium | Low | A content reload or a relink clears the cache. A file added in place to a theme or config volume outside the content directory starts no reload, so it needs one, or a restart (§2.4); with the `sidecar` strategy a switch of a followed link in `--theme` or `--config` is a relink and clears the cache; cache bounded by maxNegCacheEntries (default 100K) |
| `embed.FS` path prefix mismatch (e.g., `defaults/templates/` vs. `templates/`) | Low | High | Impact: High — all template rendering fails; blog is completely inoperable until binary is redeployed with corrected prefix. No graceful degradation possible. The `fs.Sub()` call is a critical correctness requirement covered by unit tests. |
| ReadDir union merge is O(N×M) for N layers × M entries | Low | Low | Typical blogs have < 50 templates and < 1000 content files; merge is fast |
| Disk full on content PVC | Medium | High | PVC capacity alert at 80%; alert on failed syncs in git-sync's own metrics (`git_sync_count_total{status="error"}`) |
| Inode exhaustion on ext4 PVC | Low | High | Monitor node_filesystem_files_free; document inode density requirements in deployment guide |
| NFS latency spike (EFS/Filestore) | Medium | Medium | Recommend local-disk PVC for production; add NFS caveat to §4.2 latency targets; negative cache critical for NFS environments |

### 8.4 Dependencies & Sequencing

```mermaid
graph LR
    OFS["Overlay FS<br/>(this component)"] --> Config["Config System<br/>(reads site.yaml via overlay)"]
    OFS --> Theme["Theme Engine<br/>(reads templates via overlay)"]
    OFS --> Content["Content Pipeline<br/>(reads .md files via overlay)"]
    Config --> Content
    Theme --> Server["HTTP Server"]
    Content --> Server

    style OFS fill:#f9f,stroke:#333,stroke-width:2px
```

**Deployment order:**
1. **Overlay FS** ← must be implemented first (this document)
2. **Config system** — depends on overlay FS for reading `site.yaml` and `defaults.yaml`
3. **Theme engine** — depends on overlay FS for template resolution
4. **Content pipeline** — depends on overlay FS for `.md` file discovery + config for rendering settings
5. **HTTP server** — depends on all of the above

### 8.5 Launch Checklist

- [ ] All acceptance criteria from §3.4 are met
- [ ] Unit tests pass with `go test -race ./internal/overlayfs/...`
- [ ] Benchmarks pass thresholds defined in §4.6
- [ ] `go vet` and `staticcheck` report no issues
- [ ] Integration test: binary starts with only `embed.FS` defaults (zero external files)
- [ ] Integration test: binary starts with all 4 layers populated
- [ ] Integration test: `ReadDir` returns union of entries from multiple layers
- [ ] Path traversal tests pass (§3.2 #2–#6, #15)
- [ ] Negative cache invalidation verified under concurrent access
- [ ] Security review completed (§5 and §6 reviewed by Security SME)
- [ ] Observability: metrics registered, log format verified, span attributes documented
- [ ] Documentation: GoDoc comments on all exported types and functions
- [ ] No TODO or FIXME comments left in production code

**Operational Readiness:**
- [ ] Runbook created for overlay FS failure scenarios (layer unavailable, permission errors, cache overflow)
- [ ] Alert rules deployed and smoke-tested in staging
- [ ] Dashboard deployed and functional in staging
- [ ] Graceful degradation tested: all disk layers unavailable, only embed.FS serves
- [ ] All open questions §9 Q1–Q6 resolved
- [ ] Volume mount health verified in K8s integration test
- [ ] Hot-reload tested under concurrent read load (race detector enabled)
- [ ] Negative cache size monitored; stays within configured bounds under load

---

## 9 · Open Questions & Decisions

| # | Question | Status | Resolution |
|---|----------|--------|------------|
| 1 | Should `ReadDir` return a merged view or only entries from the highest layer that has the directory? | ✅ Resolved | Merged (union) view — required for template partial discovery and content listing. Higher layer wins on name collisions. |
| 2 | Should the negative cache have a TTL or only invalidate on explicit signal? | ✅ Resolved | Explicit invalidation only (no TTL) (#420). Cache is bounded by maxNegCacheEntries (default 100K). §2.6 dependency note updated: if watcher fails, cache may serve stale misses until process restart — bounded risk. |
| 3 | Should the overlay FS accept `context.Context` for cancellation and tracing? | ✅ Resolved | The core OverlayFS stays context-free (stdlib fs.FS compliant). A ContextOverlayFS wrapper accepts context.Context, checks ctx.Done() before each layer call, creates OTel spans, and extracts request_id/remote_addr for security logging. The wrapper is the public API surface for BlogFlow consumers; the raw OverlayFS is internal. |
| 4 | Where should the overlay FS package live: `internal/theme/overlayfs` or `internal/overlayfs`? | ✅ Resolved | internal/overlayfs (top-level internal package). Used by theme, content, and config — nesting under theme would create a false ownership signal. |
| 5 | Should `NewFromPaths` validate that base directories exist at construction time, or defer to first access? | ✅ Resolved | Validate at construction. Fail fast with a clear error message if a configured path does not exist. Omitted (empty string) paths are fine. |
| 6 | Should `embed.FS` path prefix stripping use `fs.Sub()` or a custom wrapper? | ✅ Resolved | Use `fs.Sub()` from Go stdlib. It handles prefix stripping correctly and returns a valid `fs.FS`. |
| 7 | Should `/static/` restrict file types? | ✅ Resolved | A best-effort list of backup names is refused (§2.7). An allowlist was rejected because it breaks sites that publish other types, such as `.webp`, `.pdf` or `.woff`. (#416) |

---

## 10 · References

- **Requirements**: REQ-OFS-001 through REQ-OFS-009 (defined in §1.4)
- **ADRs**: See `docs/engineering/adr/` for BlogFlow ADRs
- **Architecture context**: [Cloud-Native Distributed Systems Architect agent spec](../../persona/agents/cloud-native-distributed-systems-architect-agent.md)
- **Security review**: [Cloud-Native Security SME agent spec](../../persona/agents/cloud-native-security-sme-agent.md)
- **Go stdlib references**:
  - [`io/fs` package](https://pkg.go.dev/io/fs) — `FS`, `ReadFileFS`, `ReadDirFS`, `StatFS`, `ValidPath`
  - [`embed` package](https://pkg.go.dev/embed) — `embed.FS`
  - [`os.Root`](https://pkg.go.dev/os#Root) — operations confined to a directory
  - [`fs.Sub`](https://pkg.go.dev/io/fs#Sub) — subtree of an `fs.FS`
  - [`testing/fstest`](https://pkg.go.dev/testing/fstest) — `MapFS` for testing
- **Related design docs**: Config System (planned), Theme Engine (planned), Content Pipeline (planned)
- **Project instructions**: [Copilot Instructions](../../../.github/copilot-instructions.md)
