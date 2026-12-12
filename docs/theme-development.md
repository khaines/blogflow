---
title: "Theme Development Guide"
slug: "theme-development"
date: 2026-03-23
tags: ["theme", "templates", "css"]
description: "How to create and customize BlogFlow themes."
---
# Theme Development Guide

> **Audience**: Theme developers and front-end engineers  
> **Prerequisite**: Familiarity with HTML, CSS, and Go `html/template` syntax  
> **Last Updated**: 2026-03-30

This guide covers how to build, customize, and override BlogFlow themes. Start
with the [directory structure](#1-theme-directory-structure) to understand the
layout, then work through templates, functions, and styling.

---

## 1. Theme Directory Structure

A BlogFlow theme is a directory containing templates, static assets, and an
optional manifest:

```
my-theme/
├── theme.yaml                # Theme metadata (optional)
├── templates/
│   ├── base.html             # Master layout — all pages extend this
│   ├── post.html             # Single blog post
│   ├── list.html             # Post listing / homepage
│   ├── page.html             # Static page (about, contact)
│   ├── 404.html              # Not found page
│   └── partials/
│       ├── header.html       # Site header / navigation
│       ├── footer.html       # Site footer
│       ├── post-meta.html    # Post date, tags, reading time
│       └── pagination.html   # Previous / next page controls
└── static/
    ├── css/
    │   └── main.css          # Primary stylesheet
    ├── images/
    │   └── favicon.svg       # Site icon
    └── js/                   # Client-side scripts (if any)
```

**Activate a custom theme**:

```bash
blogflow --content ./content --theme ./my-theme
```

Or in `site.yaml`:

```yaml
theme:
  name: "my-theme"
  path: "./my-theme"
```

---

## 2. Go html/template Syntax Basics

BlogFlow templates use Go's standard
[`html/template`](https://pkg.go.dev/html/template) package, which provides
automatic HTML escaping for XSS safety.

### Actions

```html
<!-- Output a value (auto-escaped) -->
{{ .Site.Title }}

<!-- Conditional -->
{{ if .Post }}
  <h1>{{ .Post.Title }}</h1>
{{ else }}
  <h1>{{ .Title }}</h1>
{{ end }}

<!-- Range over a slice -->
{{ range .Posts }}
  <article>
    <h2>{{ .Title }}</h2>
    <p>{{ .Summary }}</p>
  </article>
{{ end }}

<!-- Range with empty fallback -->
{{ range .Posts }}
  <article>{{ .Title }}</article>
{{ else }}
  <p>No posts yet.</p>
{{ end }}

<!-- Variable assignment -->
{{ $name := .Site.Author.Name }}
<span>{{ $name }}</span>

<!-- With (rebind dot) -->
{{ with .Post }}
  <h1>{{ .Title }}</h1>
{{ end }}
```

### Template Blocks

The base template defines named blocks that child templates override:

```html
<!-- base.html -->
<html>
<head>
  <title>{{ block "title" . }}{{ .Site.Title }}{{ end }}</title>
</head>
<body>
  {{ template "partials/header.html" . }}
  <main>{{ block "content" . }}{{ end }}</main>
  {{ template "partials/footer.html" . }}
</body>
</html>
```

```html
<!-- post.html — overrides blocks from base.html -->
{{ define "title" }}{{ .Post.Title }} — {{ .Site.Title }}{{ end }}

{{ define "content" }}
<article>
  <h1>{{ .Post.Title }}</h1>
  {{ template "post-meta" .Post }}
  <div class="post-content">{{ .Post.Content }}</div>
</article>
{{ end }}
```

### Including Partials

```html
{{ template "partials/header.html" . }}
{{ template "partials/footer.html" . }}
{{ template "post-meta" .Post }}
{{ template "pagination" . }}
```

The dot (`.`) passes the current data context to the partial.

---

## 3. Available Template Functions

BlogFlow registers these functions in addition to Go's built-in template
functions:

| Function      | Signature                            | Description                                |
|---------------|--------------------------------------|--------------------------------------------|
| `formatDate`  | `(t time.Time, layout string) string` | Format a time value using a Go time layout string. |
| `now`         | `() time.Time`                       | Returns the current time.                  |
| `lower`       | `(s string) string`                  | Convert string to lowercase.               |
| `upper`       | `(s string) string`                  | Convert string to uppercase.               |
| `truncate`    | `(s string, n int) string`           | Truncate to `n` runes at word boundary, appending `…`. |
| `readingTime` | `(content string) int`               | Estimated reading time in minutes (~200 wpm). |
| `urlize`      | `(s string) string`                  | Convert to URL-safe slug: lowercase, spaces→hyphens, strip special chars. |
| `add`         | `(a, b int) int`                     | Integer addition.                          |
| `sub`         | `(a, b int) int`                     | Integer subtraction.                       |
| `seq`         | `(start, end int) ([]int, error)`    | Generate an integer sequence. Max range: 10,000. |

### Usage Examples

```html
<!-- Format a post date -->
<time datetime="{{ formatDate .Date "2006-01-02" }}">
  {{ formatDate .Date "January 2, 2006" }}
</time>

<!-- Show reading time (readingTime always returns at least 1) -->
{{ $min := readingTime .Content }}
<span>{{ $min }} min read</span>

<!-- Generate a tag URL -->
<a href="/tags/{{ urlize .Tag }}">{{ .Tag }}</a>

<!-- Truncate a summary -->
<p>{{ truncate .Summary 120 }}</p>

<!-- Pagination arithmetic -->
<span>Page {{ .Pagination.CurrentPage }} of {{ .Pagination.TotalPages }}</span>

<!-- Previous / Next links using PrevPage and NextPage (int fields) -->
{{ if .Pagination.HasPrev }}<a href="?page={{ .Pagination.PrevPage }}">← Prev</a>{{ end }}
{{ if .Pagination.HasNext }}<a href="?page={{ .Pagination.NextPage }}">Next →</a>{{ end }}

<!-- Generate page number sequence -->
{{ range seq 1 .Pagination.TotalPages }}
  <a href="?page={{ . }}">{{ . }}</a>
{{ end }}

<!-- Copyright year -->
<footer>&copy; {{ formatDate now "2006" }} {{ .Site.Author.Name }}</footer>
```

---

## 4. Template Data Context

Every template receives a `PageData` struct as its root context (`.`):

### PageData

| Field        | Type              | Available In         | Description                          |
|--------------|-------------------|----------------------|--------------------------------------|
| `.Site`      | `SiteConfig`      | All templates        | Site metadata from configuration.     |
| `.Feed`      | `FeedConfig`      | All templates        | Feed settings (enabled, type, items). |
| `.Post`      | `*Post`           | `post.html`          | The current blog post.               |
| `.Page`      | `*Post`           | `page.html`          | The current static page.             |
| `.Posts`     | `[]*Post`         | `list.html`          | List of posts for current page.      |
| `.Tag`       | `string`          | `list.html` (tag)    | Current tag filter (empty on homepage). |
| `.Title`     | `string`          | All templates        | Page title override.                 |
| `.Pagination`| `*Pagination`     | `list.html`          | Pagination metadata.                 |
| `.Search`    | `*SearchData`     | All templates        | Search affordance state (always set); results on `search.html`. |

### Post (and Page)

Posts and pages share the same structure:

| Field          | Type            | Description                                |
|----------------|-----------------|--------------------------------------------|
| `.Title`       | `string`        | Title from front matter.                   |
| `.Slug`        | `string`        | URL segment.                               |
| `.Date`        | `time.Time`     | Publication date.                          |
| `.Updated`     | `time.Time`     | Last modified date (zero if unset).        |
| `.Draft`       | `bool`          | Draft status.                              |
| `.Tags`        | `[]string`      | Tag list.                                  |
| `.Categories`  | `[]string`      | Category list.                             |
| `.Author`      | `string`        | Author name (post-level or site default).  |
| `.Description` | `string`        | Summary for SEO / feeds.                   |
| `.Template`    | `string`        | Custom template name (if specified).       |
| `.Image`       | `string`        | Featured image URL.                        |
| `.Content`     | `template.HTML` | Rendered HTML from Markdown (safe to emit).|
| `.Summary`     | `string`        | Auto-generated plain-text summary (~200 chars). |
| `.ReadingTime` | `int`           | Estimated reading time in minutes.         |
| `.Path`        | `string`        | Original `.md` file path relative to content root. |

### SiteConfig

| Field              | Type     | Description                           |
|--------------------|----------|---------------------------------------|
| `.Site.Title`      | `string` | Site display name.                    |
| `.Site.Description`| `string` | Meta description.                     |
| `.Site.BaseURL`    | `string` | Canonical base URL.                   |
| `.Site.Language`   | `string` | BCP 47 language tag (e.g., `"en"`).   |
| `.Site.Author.Name`| `string` | Default author name.                  |
| `.Site.Author.Email`| `string`| Default author email.                 |

### FeedConfig

| Field          | Type   | Description                              |
|----------------|--------|------------------------------------------|
| `.Feed.Enabled`| `bool` | Whether feed generation is on.            |
| `.Feed.Type`   | `string`| `"atom"` or `"rss"`.                    |
| `.Feed.Items`  | `int`  | Maximum items in the feed.               |

### Pagination

| Field                       | Type   | Description                         |
|-----------------------------|--------|-------------------------------------|
| `.Pagination.CurrentPage`   | `int`  | Current page number (1-indexed).    |
| `.Pagination.TotalPages`    | `int`  | Total number of pages.              |
| `.Pagination.HasPrev`       | `bool` | Whether a previous page exists.     |
| `.Pagination.HasNext`       | `bool` | Whether a next page exists.         |
| `.Pagination.PrevPage`      | `int`  | Previous page number.               |
| `.Pagination.NextPage`      | `int`  | Next page number.                   |

### SearchData

`.Search` is set on **every** page so the header/nav can render or omit a
global search box based on `.Search.Enabled`. On `search.html` it also carries
the query, results, and pagination. Search is opt-in — enable it with
`search.enabled: true` in `site.yaml` (takes effect at startup; toggling
requires a restart).

| Field                 | Type                  | Description                                                        |
|-----------------------|-----------------------|-------------------------------------------------------------------|
| `.Search.Enabled`     | `bool`                | Whether the `/search` route is registered. Guard header UI with this. |
| `.Search.Executed`    | `bool`                | Whether a query was run (vs. the empty landing form).             |
| `.Search.Query`       | `string`              | The user's query, echoed (auto-escaped).                         |
| `.Search.Results`     | `[]SearchResult`      | Current page of hits.                                             |
| `.Search.Total`       | `int`                 | Total matching posts.                                            |
| `.Search.Page`        | `int`                 | Current page number.                                            |
| `.Search.TotalPages`  | `int`                 | Total result pages.                                             |
| `.Search.HasPrev` / `.HasNext` | `bool`       | Whether prev/next result pages exist.                           |
| `.Search.PrevURL` / `.NextURL` | `string`     | URLs for prev/next result pages.                                |
| `.Search.Error`       | `string`              | Accessible validation/unavailable message (empty when none).     |
| `.Search.Truncated`   | `bool`                | Whether the index was capped (results may be incomplete).        |

Each `SearchResult` exposes `.Title`, `.URL`, `.Slug`, `.Date` (`time.Time`),
`.Excerpt`, `.Tags`, and `.Score`. The relevance `.Score` is available for
custom themes (e.g. to sort or display), but the default theme intentionally
does **not** show numeric scores in the reader-visible result body.

---

## 5. Partial Templates

Partials live in `templates/partials/` and are included with the `template`
action. The template name is the `{{define "name"}}` identifier inside the
file — **not** the file path:

```html
{{ template "partials/header.html" . }}
```

### Default Partials

BlogFlow ships these partials in the embedded defaults:

| `{{define}}` Name          | File                         | Purpose                                              |
|----------------------------|------------------------------|------------------------------------------------------|
| `partials/header.html`     | `partials/header.html`       | Site header with navigation and title link.           |
| `partials/footer.html`     | `partials/footer.html`       | Site footer with copyright and attribution.           |
| `post-meta`                | `partials/post-meta.html`    | Post metadata: date, reading time, tag links.         |
| `pagination`               | `partials/pagination.html`   | Previous / next page navigation with aria labels.     |
| `search-result`            | `partials/search-result.html`| A single search hit (title, date, excerpt, tags).     |
| `search-pagination`        | `partials/search-pagination.html` | Search results prev/next navigation.             |

> **Naming convention**: The `{{define}}` name must match exactly what
> `{{template}}` uses. The default header and footer use full-path names
> (`partials/header.html`, `partials/footer.html`), while post-meta and
> pagination use short names. When overriding a partial, keep the same
> `{{define}}` name so existing `{{template}}` calls continue to resolve.

### Creating Custom Partials

Add new partials to your theme's `templates/partials/` directory:

```html
<!-- templates/partials/social-links.html -->
<nav class="social-links" aria-label="Social media">
  {{ with .Site.Author.Name }}
    <a href="https://github.com/{{ urlize . }}">GitHub</a>
  {{ end }}
</nav>
```

Then include it in any template:

```html
{{ template "social-links" . }}
```

---

## 6. Overriding Default Templates via Overlay FS

BlogFlow's overlay filesystem lets you selectively replace default templates
without forking the entire theme. Place files at the same relative path in your
theme directory to shadow the defaults.

### Resolution Order

The overlay FS checks layers in this order (highest priority first):

1. **Theme layer** — your custom `--theme` directory
2. **Content layer** — the `--content` directory
3. **Config layer** — configuration files
4. **Defaults layer** — embedded defaults (`embed.FS`)

### Override Examples

**Override just the header**:

```
my-theme/
└── templates/
    └── partials/
        └── header.html    # ← shadows defaults/templates/partials/header.html
```

All other templates (`base.html`, `post.html`, `footer.html`, etc.) continue
to use the embedded defaults.

**Override the base layout**:

```
my-theme/
└── templates/
    └── base.html          # ← shadows defaults/templates/base.html
```

**Override CSS only** (no template changes):

```
my-theme/
└── static/
    └── css/
        └── main.css       # ← shadows defaults/static/css/main.css
```

### How It Works

When BlogFlow resolves a template path like `templates/post.html`:

1. Check theme layer → if found, use it
2. Check content layer → if found, use it
3. Check config layer → if found, use it
4. Check defaults layer → use the embedded version

The overlay FS implements Go's `fs.FS`, `fs.ReadFileFS`, `fs.ReadDirFS`, and
`fs.StatFS` interfaces. `ReadDir` returns the **union** of directory entries
across all layers, with higher layers shadowing lower ones.

### Safety Features

- **Max file size**: 64 MB per file
- **Symlink escape detection**: disk-backed layers reject symlinks that escape
  the layer root
- **Negative cache**: absent paths are cached (up to 100,000 entries) to avoid
  repeated layer traversal
- **Hot reload**: layers can be invalidated and replaced at runtime (used by
  sync strategies)

---

## 7. CSS Architecture

### Custom Properties

The default theme uses CSS custom properties for consistent theming:

```css
:root {
  --color-bg: #ffffff;
  --color-text: #1a1a1a;
  --color-link: #0066cc;
  --color-link-hover: #004499;
  --color-border: #e0e0e0;
  --color-code-bg: #f5f5f5;
  --font-body: system-ui, -apple-system, sans-serif;
  --font-mono: "SFMono-Regular", Consolas, monospace;
  --max-width: 42rem;
}
```

Override these in your custom `main.css` to change the entire color scheme
without rewriting styles.

### Dark Mode

Implement dark mode with a `prefers-color-scheme` media query:

```css
@media (prefers-color-scheme: dark) {
  :root {
    --color-bg: #1a1a1a;
    --color-text: #e0e0e0;
    --color-link: #66b3ff;
    --color-link-hover: #99ccff;
    --color-border: #333333;
    --color-code-bg: #2d2d2d;
  }
}
```

### Responsive Design

The default theme is mobile-first with a fluid layout:

```css
body {
  max-width: var(--max-width);
  margin: 0 auto;
  padding: 1rem;
}

/* Wider viewports */
@media (min-width: 768px) {
  body {
    padding: 2rem;
  }
}
```

### Syntax Highlighting

Code blocks use CSS classes compatible with
[Chroma](https://github.com/alecthomas/chroma) syntax highlighter. The default
theme includes base Chroma styles. Customize by overriding the `.chroma` and
related classes:

```css
.chroma .kw { color: #007020; font-weight: bold; }  /* Keyword */
.chroma .s  { color: #4070a0; }                      /* String */
.chroma .c  { color: #60a0b0; font-style: italic; }  /* Comment */
```

---

## 8. Static Assets

### Serving Static Files

All files under `static/` in your theme (or the defaults) are served at the
`/static/` URL prefix:

| File Path                       | Served At                     |
|---------------------------------|-------------------------------|
| `static/css/main.css`           | `/static/css/main.css`        |
| `static/images/favicon.svg`     | `/static/images/favicon.svg`  |
| `static/js/app.js`              | `/static/js/app.js`           |

### Referencing in Templates

```html
<!-- CSS -->
<link rel="stylesheet" href="/static/css/main.css">

<!-- Favicon -->
<link rel="icon" href="/static/images/favicon.svg" type="image/svg+xml">

<!-- JavaScript -->
<script src="/static/js/app.js" defer></script>
```

### Adding Custom Assets

Place any static files in your theme's `static/` directory. They are served
through the overlay FS, so theme assets shadow default assets at the same path.

```
my-theme/
└── static/
    ├── css/
    │   ├── main.css          # Overrides default CSS
    │   └── syntax.css        # Additional stylesheet
    ├── images/
    │   └── logo.svg          # Custom logo
    └── js/
        └── theme-toggle.js   # Dark mode toggle
```

### Content-Security-Policy

BlogFlow sends a Content-Security-Policy on **every** response (HTML, feeds,
sitemaps, metrics, 404s) from `securityHeadersMiddleware` in
`internal/server/server.go`. The policy **body** is composed in
`internal/csp` so every response shape shares the same directives.

The policy for a normal theme-rendered page is:

```
default-src 'none'; script-src 'self'; style-src 'self';
img-src 'self' https: data:; font-src 'self' https:; connect-src 'none';
object-src 'none'; base-uri 'self'; form-action 'self';
frame-ancestors 'self'
```

`upgrade-insecure-requests` is appended when the site is served over TLS
(`server.tls_terminated: true` or an `https://` `site.base_url`). It is omitted
for plain-HTTP deployments, where browsers would otherwise rewrite same-origin
`http://` asset URLs to `https://` and every asset would fail to load.

Every response also carries `Cross-Origin-Opener-Policy: same-origin` and
`Cross-Origin-Resource-Policy: same-origin`.

#### What this means for your theme

- **No inline styles, no inline scripts.** `script-src` and `style-src` are
  `'self'`. Ship CSS and JS as files under `static/` and reference them with
  `<link>`/`<script src>` (see above). A custom theme that really needs inline
  `<style>` blocks can opt back in with
  `server.csp.style_src: ["'self'", "'unsafe-inline'"]`.
- **Mermaid pages get `'unsafe-inline'` automatically.** mermaid.js creates a
  `<style>` element inside the SVG it renders at runtime, and no CSP hash or
  nonce can cover a stylesheet that does not exist until the browser has parsed
  it. Responses whose HTML contains a Mermaid block
  (`class="language-mermaid"`, or the pre-converted `class="mermaid"`) are
  served with `style-src 'self' 'unsafe-inline'`; every other page keeps the
  strict policy.
- **There is no `<meta>` copy of the policy.** `base.html` no longer ships a
  `<meta http-equiv="Content-Security-Policy">`. A meta policy is enforced *in
  addition to* the header (the intersection), so a stale copy would silently
  re-block the inline styles Mermaid pages need, and it cannot express
  `frame-ancestors`, `upgrade-insecure-requests`, or the operator's host lists.
  The HTTP header is the single source of truth.

#### Allowing external images and fonts

These lists are configuration (not code), under `server.csp`:

```yaml
server:
  csp:
    img_src: ["'self'", "https:", "data:"]  # default: any https host, plus data:
    font_src: ["'self'", "https:"]          # default: any https host
    style_src: ["'self'"]                   # add "'unsafe-inline'" for inline-CSS themes
```

Each entry is a single CSP source expression — `'self'`, `data:`, `https:`,
`https://cdn.example.com`, `*.example.com`, and so on. The lists are read at
startup (like `tls_terminated` and `hsts_max_age`); restart to apply a change. To stop third-party
tracking beacons, narrow the lists, e.g. `img_src: ["'self'", "data:"]` and
`font_src: ["'self'"]`; a blog that hot-links images then needs those hosts
listed explicitly. Environment overrides (comma-separated):
`BLOGFLOW_SERVER_CSP_IMG_SRC`, `BLOGFLOW_SERVER_CSP_FONT_SRC`,
`BLOGFLOW_SERVER_CSP_STYLE_SRC`.

#### Static homepages

`site.homepage: "static:<path>"` serves operator-authored HTML with no theme
around it, so BlogFlow sends a **relaxed** policy instead of the strict one
(it no longer sends no policy at all):

```
default-src 'none'; script-src 'self' 'unsafe-inline';
style-src 'self' 'unsafe-inline' https:; img-src <img_src>; font-src <font_src>;
connect-src 'self' https:; object-src 'none'; base-uri 'self';
form-action 'self'; frame-ancestors 'self'
```

Inline script/style and CDN stylesheets stay allowed (a hand-written landing
page usually needs them), while plugins/objects, `<base>` rewriting,
cross-origin framing and off-site form targets remain blocked.

> ⚠️ `frame-ancestors` **cannot** be set via a `<meta>` tag — the browser spec
> forbids it. This directive is only effective in the HTTP header, which
> BlogFlow always sends.

---

## 9. Full-Text Search

BlogFlow ships an optional, server-rendered full-text search that requires **no
client-side JavaScript**. It is disabled by default.

### Enabling search

Add to `site.yaml`:

```yaml
search:
  enabled: true          # opt-in; evaluated at startup (restart to toggle)
  max_results: 20        # results per page
  min_query_length: 2    # minimum normalized query runes
  max_query_length: 128  # maximum normalized query runes
  max_query_terms: 32    # maximum unique normalized query terms
  excerpt_length: 200    # excerpt display runes
  max_docs: 10000        # index admission caps (memory safety)
  max_tokens: 2000000
  max_index_bytes: 67108864  # 64 MiB logical budget
```

When enabled, BlogFlow registers `GET /search?q=...&page=N` and the default
theme renders a global search box in the header. When disabled, the route is
not registered (requests 404) and no search affordance is emitted anywhere.
`enabled` is evaluated when the router is built — changing it requires a
restart; other tunables reload with content.

### Templates and override points

| File                                  | Purpose                                        |
|---------------------------------------|------------------------------------------------|
| `templates/search.html`               | The search page (form, results region, states).|
| `templates/partials/search-result.html` | One result item (`{{define "search-result"}}`). |
| `templates/partials/search-pagination.html` | Results prev/next nav (`{{define "search-pagination"}}`). |

Override any of these through the overlay filesystem exactly like other
templates (Section 6). If a custom theme omits a search partial, the embedded
default is used, so you can override just the page or just a partial.

Within `search.html`, the search-specific data lives under `.Search` (see the
**SearchData** table in Section 4). The `search-result` partial receives a
single `SearchResult` as its dot; the `search-pagination` partial receives the
`.Search` value.

### Accessibility contract

The default search UI is keyboard-navigable and screen-reader friendly: the
form uses `role="search"`, the query input has an associated label, the result
count is exposed via `role="status"`, the no-results state is explicit, and
pagination uses real `<a>` links inside a labelled `<nav>`. Preserve these
semantics when overriding the templates.
