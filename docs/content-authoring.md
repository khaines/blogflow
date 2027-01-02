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

The setting `content.date_format` sets the format of the dates visitors see on post pages,
list pages (home `/`, `/page/{page}`, `/posts` and tag pages `/tags/{tag}`) and search
results in the built-in templates. The value is a Go time layout, not a pattern such as
`YYYY-MM-DD`: a layout is written with Go's reference time. The default is `January 2, 2006`;
`2 January 2006` and `2006-01-02` are other valid layouts. A reload applies a changed value;
no restart is needed.

A value that has no date layout, such as `YYYY-MM-DD` or `%Y-%m-%d`, is never printed as it
stands: the built-in templates print the default layout, and BlogFlow logs one WARN at the
start and at each reload while such a value stands, naming `content.date_format`
(`content.date_format has no date layout, so the default layout is used`).

The `datetime` attribute of the `<time>` element, the feeds and the sitemap keep their fixed
machine-readable formats — `2006-01-02` for the attribute and the sitemap's lastmod, RFC 3339
for the Atom feed and RFC 1123 with a numeric time zone for RSS — because readers and search
engines parse them; `content.date_format` does not change them.

To write the layout in the partials instead of the setting, copy `post-meta.html` and
`search-result.html` from [`defaults/templates/partials/`](../defaults/templates/partials/) to
`templates/partials/` in your [theme](theme-development.md). In both files, replace
`{{displayDate .Date}}` by the same date written with `.Date.Format` in your layout, for
example `{{.Date.Format "2 January 2006"}}`. A copy that keeps `{{displayDate .Date}}` follows
`content.date_format`; a copy that formats `.Date` itself keeps its own layout whatever the
setting says.

A theme that copies the new `post-meta.html` or `search-result.html` does not start on
BlogFlow v0.6.0 and older: the template fails to load (the error says `function "displayDate"
not defined`). Remove such a copy from your theme before you roll back to one of those
versions. A copy that writes the date with `.Date.Format` also calls `tagURL`, which BlogFlow
v0.5.0 and older do not have: see
[Links to Posts, Pages and Tags](theme-development.md#links-to-posts-pages-and-tags).

### Tags and Categories

```yaml
tags: ["go", "docker", "tutorial"]
categories: ["backend"]
```

- Tags appear in post metadata and generate `/tags/{tag}` listing pages. Capital letters make no difference: `Go` and `go` are one tag, listed at `/tags/go`, and each post shows the tag as you wrote it.
- A tag must be able to have a working link. BlogFlow trims whitespace at either end of a tag first (a tag written `go` followed by a tab is listed as `go`), then drops a tag that is empty or only spaces, is `.` or `..`, is exactly `/`, or holds a control or other non-printing character inside it (a tab, an escape, a zero-width space): it then appears in neither the post's tags nor a tag page, and the post is still published with its other tags. Tags a real site uses are fine — ` go ` (listed as `go`), `.net`, `ci/cd`, or CJK characters. To stop the warning, remove the tag or change it to one that can have a link: the scan logs one `tags without a working link refused` line for each published post or page that holds one, with the file in `path` and the number in `refused_tags`.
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
defaults above are conventional. Put images under `static/`.

**Content scanning**:

> ⚠️ **A bad file can go missing quietly.** A file that is too large, has invalid
> front matter, has no date (posts only) or has an unusable filename is skipped,
> and the rest of the site still publishes. A duplicate slug stops the whole
> scan: BlogFlow will not start, and a running site keeps its previous content.
> Run `blogflow --content ./content --dev` before pushing and look for
> `skipping file`, `skipping linked directory` and `blocked link or image
> destinations`.

- Only `.md` files are processed.
- Posts require both `title` and `date` in front matter.
- Pages require only `title`.
- Draft posts (`draft: true`) are excluded from all outputs.
- Files with no front matter block are left out silently; invalid front matter is logged as `skipping file` and counted.
- A directory that is a link, below the posts directory and the pages directory
  (default `posts` and `pages`, set by `content.posts_dir` and
  `content.pages_dir`), is not read: its files are left out of the site, and
  BlogFlow logs one `skipping linked directory` line per scan while the link
  points at a directory. Two names are not logged this way: a directory whose
  name starts with `..` is left out without a log line (Kubernetes creates such
  names for ConfigMap and Secret mounts), and a link whose name ends in `.md`
  is handled as a file, like any `.md` path (so a link that leads to a
  directory is a `skipping file`). A linked directory is not counted in
  `blogflow_content_scan_skipped_files`. The fix is a copy of the directory,
  which works in v0.5.0 and 0.6.0 too. Under `static/`, links are followed
  under a different rule: see [Static asset
  rules](deployment-guide.md#static-asset-rules).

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
sidecars or webhooks to deploy. With the `sidecar` strategy, BlogFlow follows git-sync
links in `--content`, `--theme` and `--config` under the same rules: a switch to another
checkout is followed, and anything else is refused
([What BlogFlow follows](deployment-guide.md#what-blogflow-follows)). Following a link in
`--theme` needs a version after 0.6.0; 0.6.0 and older read that path only when they
start, so restart BlogFlow after each commit in the theme repository. See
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

### Content Reload

When a sync strategy triggers a reload, BlogFlow reads `site.yaml`, the theme
templates and the content again. It converts the Markdown of all posts and pages
at that time and keeps the result in memory, so a request for a post or page
does not read its file. If BlogFlow cannot read the content, the previous
content stays online, including posts that you deleted. A site that you start
with `--content` keeps its previous content online when the content directory
is missing at the start of a reload, or disappears during it. To publish an
empty site, keep the directory and remove its posts and pages: a directory
that exists is served even when it holds no posts or pages. A start without
`--content` is not affected. To check that a deleted
post is offline, see [Removing a post](deployment-guide.md#removing-a-post).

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
prefix when referencing images. Directories, names that start with `.`, and backup files
such as `*.bak` or `*.sql` return 404
([Static asset rules](deployment-guide.md#static-asset-rules)):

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
directory are not served: move them to `content/static/media/`.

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
  posts_per_page: 10                 # int    — posts per listing page (1–100)
  date_format: "January 2, 2006"    # string — Go time layout for the dates visitors see (see Date Format)
  summary_length: 200               # int    — auto-summary character count (50–1000)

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
  # cross_origin_resource_policy: "same-origin"  # or same-site, cross-origin: which pages
                                     # may load /static/ files. Restart after a change.
                                     # BlogFlow 0.6.0 and older do not start with this key.
                                     # Override: BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY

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
| `content.posts_dir`, `content.pages_dir` | Relative paths only; no `..` or absolute paths |
| `content.posts_per_page` | 1–100                                     |
| `content.summary_length` | 50–1000                                   |
| `sync.strategy`      | `watch`, `webhook`, or `sidecar`              |
| `sync.webhook.secret`| ≥32 bytes (required when strategy is `webhook`) |
| `feed.type`          | `atom` or `rss` (when `feed.enabled` is `true`) |
| `feed.items`         | 1–100 (when `feed.enabled` is `true`)          |
| `server.cross_origin_resource_policy` | `same-origin`, `same-site` or `cross-origin` |
| `server.csp.*`       | see [Allowing other hosts](theme-development.md#allowing-other-hosts) |

### Settings without effect

BlogFlow accepts these settings with any value and does nothing with them. It
names them in the log line `settings without effect ignored`.

| Setting | What to do |
|---|---|
| `cache` in `site.yaml`, `BLOGFLOW_CACHE_ENABLED` | Remove it. |
| `content.media_dir` | Remove it. Put images in `static/media/`. |
| `theme.name` | Remove it. |
| `theme.path` | Remove it. To use your own theme, start BlogFlow with `--theme <directory>`. |

BlogFlow 0.6.0 and older check the values and do not start with one that they
refuse, such as an absolute `theme.path`. Remove the settings before you go back
to such a version.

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
| `BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY` | `server.cross_origin_resource_policy` | `same-origin`, `same-site` or `cross-origin` |
| `BLOGFLOW_SERVER_CSP_IMG_SRC`      | `server.csp.img_src`         | comma-separated sources |
| `BLOGFLOW_SERVER_CSP_FONT_SRC`     | `server.csp.font_src`        | comma-separated sources |
| `BLOGFLOW_SERVER_CSP_STYLE_SRC`    | `server.csp.style_src`       | comma-separated sources |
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
- **YAML safety**: an alias (`*name`) is refused in `site.yaml`; anchors
  (`&name`) are allowed, and plain text such as `Q &A` or `feature/*` inside a
  value is accepted. `site.yaml` must be UTF-8 and hold one YAML document: a
  second document after the first is refused unless it is empty (`---` alone,
  or `~`); a file that holds only comments uses the defaults. The rule and the
  error texts are in
  [configuration system design](engineering/design/configuration-system.md).
- **Config file size**: Limited to 1 MB.
