---
title: "Content Authoring Guide"
slug: "content-authoring"
date: 2026-03-23
tags: ["content", "markdown", "front-matter"]
description: "How to write blog content for BlogFlow: markdown, front matter, media."
---
# Content Authoring Guide

> **Audience**: Blog authors and content editors  
> **Prerequisite**: BlogFlow binary installed or running via Docker  
> **Last Updated**: 2026-03-30

This guide covers everything you need to write, organize, and publish content
with BlogFlow. Start at [Writing Posts](#1-writing-posts) if you just want to
publish your first article; read through to [Configuration Reference](#7-configuration-reference)
when you need full control.

---

## 1. Writing Posts

### Front Matter Schema

Every post starts with a YAML front matter block delimited by `---`. BlogFlow
parses front matter up to **64 KB**.
BlogFlow also refuses a block with too many keys: more than about 1,400 in one
mapping, or about 170 copies of one short key. Several large mappings count
together. Normal front matter stays far below this. BlogFlow also refuses a YAML
alias (`*name`), so write the value out in full, and a `%TAG` directive, so remove
it.

```yaml
---
title: "Deploying to Kubernetes"
slug: "deploying-to-kubernetes"
date: 2026-03-20
updated: 2026-03-25
tags: ["kubernetes", "devops"]
categories: ["infrastructure"]
author: "Jane Doe"
description: "Step-by-step guide for deploying BlogFlow on K8s."
draft: false
template: "tutorial.html"
image: "https://example.com/hero.png"
reading_time: 8
---
```

| Field          | Type       | Required | Default              | Description                                       |
|----------------|------------|----------|----------------------|---------------------------------------------------|
| `title`        | `string`   | **Yes**  | —                    | Post title displayed in listings and feeds.        |
| `date`         | `time`     | **Yes**  | —                    | Publication date (`YYYY-MM-DD` or RFC 3339).       |
| `slug`         | `string`   | No       | filename stem        | URL path segment. Must be a plain filename—no `/`, `\`, or `..`. |
| `updated`      | `time`     | No       | —                    | Last-modified date for feeds and SEO.              |
| `draft`        | `bool`     | No       | `false`              | When `true`, post is hidden from listings.         |
| `tags`         | `[]string` | No       | `[]`                 | Tags for grouping and filtering.                   |
| `categories`   | `[]string` | No       | `[]`                 | Broader groupings than tags.                       |
| `author`       | `string`   | No       | `site.author.name`   | Post-level author override.                        |
| `description`  | `string`   | No       | auto-generated       | Summary for feeds and `<meta>` tags.               |
| `template`     | `string`   | No       | `post.html`          | Custom template filename (plain name, no path).    |
| `image`        | `string`   | No       | —                    | Featured image: an `http`/`https` URL, or a path on your site. |
| `reading_time` | `int`      | No       | auto-computed        | Estimated minutes; auto-calculated at ~200 wpm if omitted. |

**Validation rules**:

- `slug` and `template` must be plain filenames—no `/`, `\`, `..`, or null bytes.
- Prefer lowercase letters, digits and hyphens in a `slug`. Other characters work too, except those above, and BlogFlow encodes them in its links where needed: a post with `slug: "a b"` is at `/posts/a%20b`, and a page with `slug: "c#"` is at `/pages/c%23`. A slug cannot be only dots. If your theme has its own templates, they need the [link functions](theme-development.md#links-to-posts-pages-and-tags) for slugs and tags with a character such as `?` or `#`.
- `image` must be an `http` or `https` URL, or a path on your site (`images/hero.png`, `/static/media/images/hero.png`) or a `#fragment`. A protocol-relative value (`//host/x.png`, `\\host/x.png`, `/<tab>/host/x.png`) and any other scheme, `mailto:` included, are refused.
- Duplicate slugs across posts are rejected at startup (fail-fast).

### Date Format

Dates in front matter accept:

- **Date only**: `2026-03-20` (interpreted as midnight UTC)
- **Full RFC 3339**: `2026-03-20T14:30:00Z`
- **With timezone**: `2026-03-20T14:30:00-07:00`

Display format is controlled by `content.date_format` in `site.yaml` (default:
`"January 2, 2006"`, following Go time layout conventions).

> **Note:** The default `post-meta.html` partial currently uses a hardcoded
> format (`January 2, 2006`). Custom themes should read this config value via a
> template function.

### Tags and Categories

```yaml
tags: ["go", "docker", "tutorial"]
categories: ["backend"]
```

- Tags appear in post metadata and generate `/tags/{tag}` listing pages. Capital letters make no difference: `Go` and `go` are one tag, listed at `/tags/go`, and each post shows the tag as you wrote it.
- Categories are a broader grouping mechanism. They are case-sensitive, so use lowercase consistently.

### Draft Posts

Set `draft: true` to exclude a post from all listings, feeds, and tag pages.
Draft posts are skipped during content scanning and never served.

```yaml
---
title: "Work in Progress"
date: 2026-03-25
draft: true
---
```

### Custom Templates

Override the default `post.html` template for a specific post:

```yaml
---
title: "Photo Gallery"
date: 2026-03-22
template: "gallery.html"
---
```

The template must exist in your theme's `templates/` directory or in the
default templates.

### Markdown Features

BlogFlow uses [Goldmark](https://github.com/yuin/goldmark) with the following
extensions enabled:

| Feature             | Syntax                          | Notes                        |
|---------------------|---------------------------------|------------------------------|
| GFM tables          | `\| col \| col \|`             | With column alignment        |
| Task lists          | `- [x] Done`                   | Checkbox syntax              |
| Strikethrough       | `~~deleted~~`                   | GFM extension                |
| Autolinks           | `https://example.com`           | Bare URLs become links       |
| Footnotes           | `[^1]` / `[^1]: Note text`     | Rendered at page bottom      |
| Smart quotes        | `"text"` → "text"              | Typographer extension        |
| Em/en dashes        | `---` / `--`                    | Typographer extension        |
| Auto heading IDs    | `## My Section` → `id="my-section"` | For anchor links        |
| Fenced code blocks  | ` ```go `                       | CSS classes for Chroma highlighting |

**HTML handling**: Raw HTML in Markdown is **stripped by default** for XSS
safety. Content is pre-sanitized through the Goldmark pipeline.

**Links and images**: Destinations may be `http`, `https` or `mailto` URLs, or
paths and `#fragments` on your own site. Anything else, including `tel:`,
`data:`, `javascript:` and `//host/…`, is blocked, even when encoded. A blocked
link or image points to `#blocked`; a blocked `<scheme:…>` autolink or bare
`ftp://` URL becomes plain text. The post is still published, and BlogFlow logs
`blocked link or image destinations` with the file's `path` and how many were
blocked. To find them, search the page source for `#blocked`; if you find fewer
than the log counted, the rest are usually autolinks. To fix one, write
`https://` in full. For a relative filename containing a colon (or `%3A`), start
it with `./`.

A post's `image` front matter value has its own rule: an `http` or `https` URL, or
a path on your own site. It is checked exactly as written, so `shot%3A1.png` is
fine here without `./`, while `//host/x.png`, `mailto:…` and `javascript:…` are
refused. A refused `image` skips the whole post (see [Size Limits and Skipped
Files](#size-limits-and-skipped-files)).

### File Naming Conventions

- Use **kebab-case** for filenames: `deploying-to-kubernetes.md`
- Extension must be `.md` (only Markdown files are processed)
- The filename stem becomes the default `slug` if none is specified
- Files with no front matter block at all are left out without a warning; a front matter block that is invalid is logged and counted as a skip (see below)

### Size Limits and Skipped Files

Two limits apply to every Markdown file. They measure different things, and both
are inclusive (a file exactly at the limit is published):

| Limit | Value | What it measures |
|-------|-------|------------------|
| Render cap | 10 MiB | the Markdown body alone, after the front matter block |
| File cap | 10 MiB + 64 KiB + 11 bytes | the whole file: front matter block (max 64 KiB) + delimiters + body |

A file over either limit is left out of the site. So is a post without a `date`,
a file whose front matter cannot be parsed (including a refused `image`), a file
whose body cannot be rendered, and a file whose name or `slug` cannot be used as
a URL. Every one of those is logged as `skipping file` with a `reason`:

| `reason` | Cause | Fix |
|----------|-------|-----|
| `size` | file over the file cap or body over the 10 MiB render cap, or the file grew past the cap while it was being read | shorten the post; split long ones |
| `read` | an I/O error, or a link that BlogFlow cannot follow | check the link and the content volume, then re-push |
| `parse` | front matter that is not valid YAML, is over 64 KiB, has [too many keys, a YAML alias or a `%TAG` directive](#front-matter-schema), is missing its closing `---`, gives a field a value of the wrong kind, or names a `slug`, `template` or `image` that is refused; or a post with no `date` | fix the front matter; add `date: YYYY-MM-DD`. The error in the log line says what is wrong and, in most cases, names the field or the line. It does not show the value. |
| `render` | the Markdown could not be rendered | simplify that post; the log line carries the error |
| `slug` | the front matter `slug` is a single dot, or there is no `slug` and the filename cannot be used as a URL (for example `my post.md` or `.md`) | set `slug` to a value such as `my-post`; if there is no `slug`, you can also rename the file |

The count per reason is published as
`blogflow_content_scan_skipped_files{reason}` on `/metrics`; the
[deployment guide's "Skipped content files"](deployment-guide.md#skipped-content-files)
has the alert; for memory see [Memory limit](deployment-guide.md#memory-limit).

Valid drafts and files with no front matter block are not counted. Two cases
still are: a **draft** whose front matter is refused is counted, because the file
is parsed before it is known to be a draft, and any `.md` file in the posts or
pages directory — draft or not, front matter or not — is counted if it is over
the file cap or cannot be read.

> These limits are per file. A site with many large posts also needs more memory;
> if you run the server, see [Memory limit](deployment-guide.md#memory-limit).

---

## 2. Writing Pages

### Posts vs Pages

| Aspect     | Posts                              | Pages                             |
|------------|------------------------------------|------------------------------------|
| URL        | `/posts/<slug>`                    | `/pages/<slug>`                    |
| Location   | `posts/` directory                 | `pages/` directory                 |
| `date`     | **Required**                       | Optional                           |
| Ordering   | Sorted by date (newest first)      | No automatic ordering              |
| Listings   | Appear on homepage and tag pages   | Standalone; not in listings         |
| Template   | `post.html`                        | `page.html`                        |
| Feed       | Included in RSS/Atom               | Excluded from feeds                |

### Pages Directory

Pages live in the `pages/` directory (configurable via `content.pages_dir`):

```
content/
└── pages/
    ├── about.md
    └── contact.md
```

### Example: About Page

```markdown
---
title: "About"
slug: "about"
description: "Learn more about this blog and its author."
---

## About This Blog

Welcome! This blog covers topics in distributed systems, Go programming,
and cloud-native architecture.

## Contact

Reach me at author@example.com or on [GitHub](https://github.com/example).
```

### Example: Contact Page

```markdown
---
title: "Contact"
slug: "contact"
description: "Get in touch."
---

## Get in Touch

- **Email**: hello@example.com
- **GitHub**: [github.com/example](https://github.com/example)
- **Twitter**: [@example](https://twitter.com/example)
```

---

## 3. Content Directory Structure

```
content/
├── posts/                    # Blog posts (configurable: content.posts_dir)
│   ├── hello-world.md
│   ├── getting-started.md
│   └── deploying-to-k8s.md
├── pages/                    # Static pages (configurable: content.pages_dir)
│   ├── about.md
│   └── contact.md
└── static/                   # Served at /static/ (images, CSS, JS)
    └── media/
        └── images/
            ├── hero.png
            └── diagram.svg
```

**Directory names** (`posts`, `pages`) are configurable in `site.yaml`; the
defaults above are conventional. `content.media_dir` has no effect yet (#418):
put images under `static/`.

**Content scanning**:

> ⚠️ **A bad file can go missing quietly.** A file that is too large, has invalid
> front matter, has no date (posts only) or has an unusable filename is skipped,
> and the rest of the site still publishes. A duplicate slug stops the whole
> scan: BlogFlow will not start, and a running site keeps its previous content.
> Run `blogflow --content ./content --dev` before pushing and look for
> `skipping file` and `blocked link or image destinations`.

- Only `.md` files are processed.
- Posts require both `title` and `date` in front matter.
- Pages require only `title`.
- Draft posts (`draft: true`) are excluded from all outputs.
- Files with no front matter block are left out silently; invalid front matter is logged as `skipping file` and counted.

**Content indexing**: Posts are indexed into several structures for fast lookups:

- **By date**: all posts sorted newest-first (drives homepage)
- **By slug**: O(1) lookup for individual post pages
- **By tag**: posts grouped per tag (drives `/tags/{tag}` pages)
- **By year**: posts grouped by publication year
- **Pages by slug**: O(1) lookup for static pages

---

## 4. Progressive Customization

BlogFlow follows a four-level progressive customization model. Start simple and
add complexity only when you need it.

### Level 0 — Just Markdown + Binary

The simplest setup. No configuration file needed.

```
my-blog/
└── content/
    └── posts/
        └── hello-world.md
```

```bash
blogflow --content ./content
```

BlogFlow uses embedded defaults for everything: templates, CSS, configuration.
The site title is "My Blog" and it runs on port 8080.

### Level 1 — Add site.yaml

Add a configuration file to customize site identity, server settings, and
content options.

```
my-blog/
├── site.yaml
└── content/
    ├── posts/
    │   └── hello-world.md
    └── pages/
        └── about.md
```

```yaml
# site.yaml
site:
  title: "My Tech Blog"
  description: "Thoughts on Go and cloud-native systems"
  base_url: "https://blog.example.com"
  author:
    name: "Jane Doe"
    email: "jane@example.com"
```

### Level 2 — Custom Theme Directory

Override default templates and CSS with your own theme.

```
my-blog/
├── site.yaml
├── content/
│   └── posts/
│       └── hello-world.md
└── theme/
    ├── theme.yaml
    ├── templates/
    │   ├── base.html
    │   └── partials/
    │       └── header.html
    └── static/
        └── css/
            └── main.css
```

```bash
blogflow --content ./content --theme ./theme
```

The overlay FS merges your theme with embedded defaults—override only the files
you want to change. Everything else falls through to the defaults.

### Level 3 — Separate Content and Theme Repos

For teams, keep content and theme in separate Git repositories. Use git-sync
sidecars or webhooks to deploy. With git-sync, BlogFlow follows new commits in the
content repository only. If `--theme` goes through a git-sync link, restart BlogFlow
after each commit in the theme repository. See
[Pattern 2](deployment-guide.md#pattern-2-kubernetes--git-sync-sidecar).

```
# Content repo (authors own this)
blog-content/
├── posts/
│   └── hello-world.md
├── pages/
│   └── about.md
└── static/
    └── media/
        └── images/

# Theme repo (designers own this)
blog-theme/
├── theme.yaml
├── templates/
│   └── ...
└── static/
    └── ...

# Deployment config
docker-compose.yml    # BlogFlow + git-sync sidecars
site.yaml             # Environment-specific config
```

This separation lets content authors and theme developers work independently
with different review cycles.

---

## 5. Git Workflow for Content

### Trunk-Based Development

BlogFlow content follows a trunk-based workflow:

1. **`main` is production** — merged content is live.
2. **Feature branches** for new posts or edits.
3. **Pull requests** for review before publishing.

```
main ─────●────────●────────●──── (live)
           \      /          \
            post/my-new-article   fix/typo-in-about
```

### Branch Naming Conventions

| Purpose         | Pattern                          | Example                          |
|-----------------|----------------------------------|----------------------------------|
| New post        | `post/<slug>`                    | `post/deploying-to-kubernetes`   |
| Edit post       | `edit/<slug>`                    | `edit/hello-world`               |
| New page        | `page/<slug>`                    | `page/contact`                   |
| Fix/typo        | `fix/<description>`              | `fix/typo-in-about`              |
| Theme change    | `theme/<description>`            | `theme/dark-mode`                |

### PR Review for Content

- Use PRs for all content changes, even single-post additions.
- Reviewers check for: front matter validity, broken image paths, tag
  consistency, and prose quality.
- Merge to `main` triggers content sync.

### How Content Syncs to the Blog

BlogFlow supports three sync strategies (configured via `sync.strategy`):

| Strategy    | How it works                                           | Best for              |
|-------------|-------------------------------------------------------|-----------------------|
| `watch`     | Filesystem watcher (fsnotify) detects local changes.   | Local development     |
| `webhook`   | GitHub webhook on push to `main` triggers a content reload. | Production (single-node) |
| `sidecar`   | Kubernetes git-sync sidecar pulls content on a loop.   | Production (Kubernetes) |

**Webhook sync**:

The webhook strategy accepts a GitHub `push` event at a configurable endpoint
(default `/api/webhook`), verifies the HMAC-SHA256 payload signature, and
triggers a content reload. It includes request body size limits, per-IP rate
limiting, and branch filtering so only pushes to the configured branch trigger
a reload. Configure it in `site.yaml` under `sync.webhook`.

### Cache Invalidation on Content Reload

When a sync strategy (watch, webhook, or sidecar) triggers a content reload,
BlogFlow re-scans the content directory and rebuilds the in-memory content index
(posts, pages, tags). The **render cache**, however, is managed separately from
the content index. Understanding how these two layers interact is important for
operators who need to reason about stale content.

#### How the Render Cache Works

BlogFlow maintains an in-memory render cache (`internal/content/cache.go`) that
stores rendered HTML fragments keyed by content path. Each entry has:

- **TTL** — entries expire after `cache.ttl` (default `1h`). Expired entries are
  lazily evicted on the next read or when the cache reaches capacity.
- **Max entries** — the cache holds at most `cache.max_entries` (default `1000`).
  When full, an expired entry is preferred for eviction; otherwise a random entry
  is removed.
- **Thread safety** — all reads and writes are protected by a read-write mutex.
  In-flight HTTP requests that already hold a cache reference will complete
  normally; they are not interrupted by a flush.

The cache exposes two invalidation methods:

| Method           | Effect                              |
|------------------|-------------------------------------|
| `Invalidate(key)`| Removes a single entry by key.      |
| `InvalidateAll()`| Drops every entry from the cache.   |

#### Current Behavior: Cache Is Flushed on Reload

When a sync strategy triggers a content reload, `InvalidateAll()` is called automatically
after the content index is rebuilt, so later requests get the new content. If a reload fails,
the previous content stays online, including posts that you deleted. To check that a deleted
post is offline, see
[Removing a post](deployment-guide.md#removing-a-post).

This means that after a content reload:

1. **Updated posts** are re-rendered on the next request with fresh content.
2. **New posts** are immediately available (cache miss → rendered on demand).
3. **Deleted posts** return 404 immediately because the cache entry is removed
   and the content index no longer contains the post.

#### TTL Expiry vs Reload-Triggered Flush

| Scenario                     | Cache behavior                                    |
|------------------------------|---------------------------------------------------|
| Post edited, reload triggers | Cache flushed → fresh render on next request       |
| New post added               | Cache miss → rendered and cached immediately       |
| Post deleted                 | Cache flushed → 404 on next request                |
| `cache.enabled` set to `false` | Every request re-renders (no caching)           |

#### In-Flight Requests During a Flush

When `InvalidateAll()` is called during a content reload:

- Requests that already retrieved a cache entry **before** the flush will
  complete normally with the (now-stale) data. The cache returns a defensive
  copy, so the caller's slice is unaffected by the flush.
- Requests arriving **after** the flush will see a cache miss and trigger a
  fresh render.
- There is no request queuing or blocking — the flush is instantaneous (swap the
  internal map under a write lock) and non-disruptive.

#### Operator Guidance

**Cache behavior after content changes:**

- Content changes delivered via watch, webhook, or sidecar trigger an automatic
  cache flush. No manual intervention is required.

**Additional cache management options:**

1. **Lower the TTL.** Set `cache.ttl` to a shorter duration (e.g., `"5m"`) if
   you want cache entries to expire sooner between reloads:
   ```yaml
   cache:
     ttl: "5m"
   ```
2. **Disable the cache entirely.** Set `cache.enabled: false` or
   `BLOGFLOW_CACHE_ENABLED=false`. Every request will re-render from the
   content index.
3. **Restart the process.** A full restart rebuilds the content index and starts
   with an empty cache.

**Forcing a manual cache flush:**

If you need to force a cache flush outside of the normal reload path, restart
the BlogFlow process:

```bash
# Docker
docker compose restart blogflow

# Kubernetes
kubectl rollout restart deployment/blogflow

# Systemd
sudo systemctl restart blogflow
```

---

## 6. Media and Images

### Where to Put Images

Place images in `static/media/` in your content directory:

```
content/
└── static/
    └── media/
        └── images/
            ├── hero.png
            ├── architecture-diagram.svg
            └── screenshot.jpg
```

### Referencing Images in Markdown

Files under `static/` are served under the `/static/` URL prefix. Use that
prefix when referencing images. Directories, and names that start with `.`,
return 404 ([Static asset rules](deployment-guide.md#static-asset-rules)):

```markdown
![Architecture diagram](/static/media/images/architecture-diagram.svg)

![Screenshot of the dashboard](/static/media/images/screenshot.jpg "Dashboard")
```

### Image Path Resolution

Images are resolved through the overlay filesystem. The resolution order
(highest priority first):

1. **Theme layer** — theme-provided images
2. **Content layer** — your `static/` directory (most common)
3. **Config layer** — configuration-level assets
4. **Defaults layer** — embedded default assets (e.g., `favicon.svg`)

A file at `content/static/media/images/hero.png` is served at
`/static/media/images/hero.png`. Files in a top-level `content/media/`
directory are not served: move them to `content/static/media/`. The
`content.media_dir` setting has no effect yet (#418).

---

## 7. Configuration Reference

### Configuration Priority

BlogFlow resolves configuration from three sources (highest priority first):

1. **Environment variables** (`BLOGFLOW_*` prefix)
2. **`site.yaml`** file
3. **Embedded defaults**

### Complete site.yaml Schema

```yaml
# ─── Site Identity ────────────────────────────────────────────
site:
  title: "My Blog"                   # string — site display name
  description: "A blog powered by BlogFlow"  # string — meta description
  base_url: "http://localhost:8080"  # string — canonical URL (http/https, non-empty host)
  language: "en"                     # string — BCP 47 language tag
  author:
    name: ""                         # string — default author name
    email: ""                        # string — default author email

# ─── Content Pipeline ────────────────────────────────────────
content:
  posts_dir: "posts"                 # string — relative path to posts directory
  pages_dir: "pages"                 # string — relative path to pages directory
  media_dir: "media"                 # string — not used yet; put images in static/media/ (#418)
  posts_per_page: 10                 # int    — posts per listing page (1–100)
  date_format: "January 2, 2006"    # string — Go time layout for display
  summary_length: 200               # int    — auto-summary character count (50–1000)

# ─── Theme ────────────────────────────────────────────────────
theme:
  name: "default"                    # string — theme name
  path: ""                           # string — path to custom theme (empty = embedded)

# ─── Server ───────────────────────────────────────────────────
server:
  port: 8080                         # int      — listen port (1–65535)
  read_timeout: "5s"                 # duration — HTTP read timeout (min 1s)
  write_timeout: "10s"               # duration — HTTP write timeout (min 1s)
  idle_timeout: "120s"               # duration — keep-alive idle timeout (min 1s)
  # csp:                             # Where pages may load files from. These are the defaults.
  #   img_src: ["'self'", "https:", "data:"]
  #   font_src: ["'self'", "https:"]
  #   style_src: ["'self'"]
                                     # Keep both pairs of quotes. To limit which hosts images
                                     # and fonts can come from, remove "https:" and add the
                                     # hosts that you use.
                                     # Restart BlogFlow after a change.
                                     # BlogFlow v0.5.0 and older do not start with this key.
                                     # Override: BLOGFLOW_SERVER_CSP_IMG_SRC, _FONT_SRC and
                                     # _STYLE_SRC (preferred, comma-separated)

# ─── Cache ────────────────────────────────────────────────────
cache:
  enabled: true                      # bool     — enable render cache
  ttl: "1h"                          # duration — cache entry lifetime (max 24h)
  max_entries: 1000                  # int      — max cached entries (0–100000)

# ─── Sync ─────────────────────────────────────────────────────
sync:
  strategy: "watch"                  # string — "watch", "webhook", or "sidecar"
  webhook:
    path: "/api/webhook"             # string — webhook endpoint path
    # secret: — NEVER set in YAML; use BLOGFLOW_WEBHOOK_SECRET, or the file that
    # BLOGFLOW_WEBHOOK_SECRET_FILE names (see the deployment guide's "Webhook secret")
    allowed_events:                  # []string — accepted GitHub event types
      - "push"
    branch_filter: "main"            # string — only sync pushes to this branch
    rate_limit: 10                   # int    — per client IP per minute (1–100): N rejected + N verified deliveries

# ─── Feed ─────────────────────────────────────────────────────
feed:
  enabled: true                      # bool   — generate feed
  type: "atom"                       # string — "atom" or "rss"
  items: 20                          # int    — max feed entries (1–100)
```

### Validation Rules

| Field                | Constraint                                    |
|----------------------|-----------------------------------------------|
| `server.port`        | 1–65535                                       |
| `server.*_timeout`   | Go duration, at least 1s; 0/negative rejected |
| `site.base_url`      | Valid HTTP/HTTPS URL with non-empty host       |
| `content.*_dir`      | Relative paths only; no `..` or absolute paths |
| `content.posts_per_page` | 1–100                                     |
| `content.summary_length` | 50–1000                                   |
| `cache.max_entries`  | 0–100,000                                     |
| `sync.strategy`      | `watch`, `webhook`, or `sidecar`              |
| `sync.webhook.secret`| ≥32 bytes (required when strategy is `webhook`) |
| `feed.type`          | `atom` or `rss` (when `feed.enabled` is `true`) |
| `feed.items`         | 1–100 (when `feed.enabled` is `true`)          |
| `server.csp.*`       | see [Allowing other hosts](theme-development.md#allowing-other-hosts) |

### Environment Variable Overrides

All environment variables use the `BLOGFLOW_` prefix:

| Environment Variable                | Config Path                  | Type     |
|-------------------------------------|------------------------------|----------|
| `BLOGFLOW_SITE_TITLE`              | `site.title`                 | string   |
| `BLOGFLOW_SITE_DESCRIPTION`        | `site.description`           | string   |
| `BLOGFLOW_SITE_BASE_URL`           | `site.base_url`              | string   |
| `BLOGFLOW_SERVER_PORT`             | `server.port`                | int      |
| `BLOGFLOW_SERVER_READ_TIMEOUT`     | `server.read_timeout`        | duration (at least 1s) |
| `BLOGFLOW_SERVER_WRITE_TIMEOUT`    | `server.write_timeout`       | duration (at least 1s) |
| `BLOGFLOW_SERVER_IDLE_TIMEOUT`     | `server.idle_timeout`        | duration (at least 1s) |
| `BLOGFLOW_SERVER_CSP_IMG_SRC`      | `server.csp.img_src`         | comma-separated sources |
| `BLOGFLOW_SERVER_CSP_FONT_SRC`     | `server.csp.font_src`        | comma-separated sources |
| `BLOGFLOW_SERVER_CSP_STYLE_SRC`    | `server.csp.style_src`       | comma-separated sources |
| `BLOGFLOW_CACHE_ENABLED`           | `cache.enabled`              | bool     |
| `BLOGFLOW_SYNC_STRATEGY`           | `sync.strategy`              | string   |
| `BLOGFLOW_SYNC_REPO`               | `sync.repo`                  | string   |
| `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO`| `sync.allow_insecure_repo`   | bool     |
| `BLOGFLOW_WEBHOOK_SECRET`          | `sync.webhook.secret`        | string   |
| `BLOGFLOW_WEBHOOK_SECRET_FILE`     | `sync.webhook.secret` (from a file; the file wins) | string |
| `BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT` | `sync.webhook.rate_limit`    | int      |
| `BLOGFLOW_FEED_TYPE`               | `feed.type`                  | string   |

### Secret Handling

BlogFlow enforces strict secret hygiene:

- **Webhook secret** (`sync.webhook.secret`): Must be set via
  `BLOGFLOW_WEBHOOK_SECRET`, or with `BLOGFLOW_WEBHOOK_SECRET_FILE` pointing at a
  mounted file ([Webhook secret](deployment-guide.md#webhook-secret)). Never
  place secrets in `site.yaml`.
- **Git tokens**: Use environment variables or mounted secrets (Kubernetes).
- **Repo transport**: `sync.repo` must be `https://`, `ssh://` or
  `user@host:path`. For local development only, `sync.allow_insecure_repo: true`
  also allows `http://`, `git://`, `file://` and local paths. `http://` and
  `git://` are still refused when a git token is configured or the URL contains
  a username or password. Local sources are allowed alongside a token, because
  nothing is sent over a network. See
  [Repository URL rules](deployment-guide.md#repository-url-rules).
- **YAML scanning**: BlogFlow scans YAML files for common secret patterns
  (tokens, keys, passwords) and rejects them before parsing.
- **YAML safety**: aliases (`*name`) are refused in `site.yaml`, and so are most
  anchors (`&name`), to prevent billion-laughs denial-of-service attacks.
- **Config file size**: Limited to 1 MB.
