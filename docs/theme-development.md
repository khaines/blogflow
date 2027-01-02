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
| `displayDate` | `(t time.Time) string`                | Format a date as visitors see it: the layout in `content.date_format` ([Date Format](content-authoring.md#date-format)). |
| `now`         | `() time.Time`                       | Returns the current time.                  |
| `lower`       | `(s string) string`                  | Convert string to lowercase.               |
| `upper`       | `(s string) string`                  | Convert string to uppercase.               |
| `truncate`    | `(s string, n int) string`           | Truncate to `n` runes at word boundary, appending `…`. |
| `readingTime` | `(content string) int`               | Estimated reading time in minutes (~200 wpm). |
| `urlize`      | `(s string) string`                  | Convert to URL-safe slug: lowercase, spaces→hyphens, strip special chars. |
| `postURL`     | `(slug string, base ...string) (string, error)` | Path of a post, with the slug encoded: `/posts/<slug>`. With `.Site.BaseURL` as the second argument (`$.Site.BaseURL` inside a `range`), the full URL. |
| `pageURL`     | `(slug string, base ...string) (string, error)` | Path of a page, with the slug encoded: `/pages/<slug>`. The second argument works as for `postURL`. |
| `tagURL`      | `(tag string) string`                | Path of a tag page, in lowercase and encoded: `/tags/<tag>`. BlogFlow drops tags that cannot have a working link ([Tags and Categories](content-authoring.md#tags-and-categories)), so a tag on a post whose `tagURL` you render opens; a tag that only a page carries has no tag page. |
| `add`         | `(a, b int) int`                     | Integer addition.                          |
| `sub`         | `(a, b int) int`                     | Integer subtraction.                       |
| `seq`         | `(start, end int) ([]int, error)`    | Generate an integer sequence. Max range: 10,000. |

### Usage Examples

```html
<!-- Show a post date as visitors see it (content.date_format) -->
<time datetime="{{ formatDate .Date "2006-01-02" }}">
  {{ displayDate .Date }}
</time>

<!-- Show reading time (readingTime always returns at least 1) -->
{{ $min := readingTime .Content }}
<span>{{ $min }} min read</span>

<!-- Generate a tag URL -->
<a href="{{ tagURL .Tag }}">{{ .Tag }}</a>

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

### Links to Posts, Pages and Tags

Use `postURL`, `pageURL` and `tagURL` for links to posts, pages and tags:

```html
<a href="{{ postURL .Slug }}">{{ .Title }}</a>
{{ range .Tags }}<a href="{{ tagURL . }}">{{ . }}</a>{{ end }}
<meta property="og:url" content="{{ postURL .Post.Slug .Site.BaseURL }}">
```

Pass the slug or tag as it is, without `urlize`, which changes it. Do not put `.Slug` or
a tag into a URL yourself: `/posts/{{ .Slug }}` can lead to a 404 when the slug holds a
character such as `?` or `#`, and `/tags/{{ . }}` also when the tag holds a `/`, because
templates do not encode these characters there. If your slugs and tags hold only letters,
digits and hyphens, your old links work and you do not need to change them.

**v0.5.0 and older do not have these functions.** They do not start when `base.html`
or a partial uses one, and they answer with an error 500 when another template does.
Change your theme only when no older version is running, and change it back before
you roll back: see "Before every rollback" in
[Repository URL rules](deployment-guide.md#repository-url-rules).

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
| `.Slug`        | `string`        | The slug, not encoded. For links, use the [link functions](#links-to-posts-pages-and-tags). |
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
| `.Search.Query`       | `string`              | The user's query without the spaces around it (auto-escaped). If it is too long, at most its first 64 characters, with `…` if it was cut. |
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

Add new partials to your theme's `templates/partials/` directory and wrap them
in a `{{define}}` block:

```html
<!-- templates/partials/social-links.html -->
{{ define "social-links" }}
<nav class="social-links" aria-label="Social media">
  {{ with .Site.Author.Name }}
    <a href="https://github.com/{{ urlize . }}">GitHub</a>
  {{ end }}
</nav>
{{ end }}
```

Then include it in any template:

```html
{{ template "social-links" . }}
```

Without a `{{define}}` block, the file is registered under its full path
(`templates/partials/social-links.html`), so a short-name include fails at
render time with `no such template "social-links"`.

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

### Template Errors

BlogFlow reads every `.html` file under `templates/` when it starts and after each
content reload, including files that no page uses. What an error does depends on where
it is:

| Error | What happens |
|---|---|
| A syntax error or an unknown function in `base.html` or a partial | BlogFlow does not start. At a reload, it logs `theme reload failed` and keeps the previous templates. |
| A syntax error or an unknown function in any other template | BlogFlow logs `page template failed to parse` with the file name in `template`. The pages that use this template return an error 500. The rest of the site works. |
| A `{{ template "name" }}` or a field that does not exist, in any template | Nothing is logged at the start or at a reload. The pages that use it return an error 500 when someone opens them, and BlogFlow logs `template render failed`. |

The health checks do not notice errors in templates. After you change a theme, look for
these messages in the log, and open a post, a page, the post list and
`/posts/does-not-exist` (it shows your `404.html`). If search is on, also search for a
word from one of your posts, because `/search` alone shows only the form. The links to
more pages, in the post list and in the search results, appear only when there is more
than one page, so check those too. BlogFlow also reads backup copies whose names end in
`.html`, such as `post-old.html`, so delete them. A syntax error in a backup copy in
`partials/` has the same effect as in any other partial. Anywhere else under
`templates/`, it is logged but does not change your site. A template file that BlogFlow
cannot read has the same effect as an error in `base.html`. This includes a link to a
file that does not exist, such as the lock file `.#post.html` that Emacs creates while
you edit. Only if a lower layer has a file with the same name does BlogFlow use that file
instead. A link under `templates/`, to a file or to a directory, has the same effect if
BlogFlow cannot follow it, or cannot read the directory that it leads to, even if a
lower layer has a file with the same name. Examples are a link that leads into `.git` or
out of the theme directory, even if the target does not exist or is back inside the
theme, and a loop, such as `templates/a -> ..`. If the name of a link does not end in
`.html`, BlogFlow ignores the link when its name starts with `..`, or when it leads to a
missing file or directory inside the theme. Use relative links that stay inside the
theme, such as `templates/partials/nav.html -> header.html` or
`templates/partials -> ../shared`. BlogFlow reads the files in a linked directory as if
the directory were there. In BlogFlow 0.6.0 and older, pages that need one of these
files can return an error 500. See
[Static asset rules](deployment-guide.md#static-asset-rules).

### Safety Features

- **Max file size**: 64 MB per file
- **Symlink escape detection**: disk-backed layers reject symlinks that escape
  the layer root
- **Lookup cache**: a lower layer's answer is remembered (up to 100,000 names) and skips
  the layers above, so an overriding file appears only after a content reload or a restart
- **Hot reload**: a content reload reads the templates again. With the `sidecar` strategy,
  BlogFlow also follows git-sync's links in `--content`, `--theme` and `--config` under the
  same rules: another full commit hash in the same place, or nothing
  ([What BlogFlow follows](deployment-guide.md#what-blogflow-follows)). Following the
  `--theme` and `--config` links needs a version after 0.6.0; 0.6.0 and older read those
  two paths only when they start. If you point a link in any of the three paths at another
  directory, restart BlogFlow after each switch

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

### Table Alignment

A Markdown table can align its columns (`|:--|:-:|--:|`). BlogFlow marks each aligned
cell with a class. If your theme has its own stylesheet, add these rules after your
other table rules. Without them, the columns lose their alignment:

```css
.post-content .cell-align-left,   .page-content .cell-align-left   { text-align: left; }
.post-content .cell-align-center, .page-content .cell-align-center { text-align: center; }
.post-content .cell-align-right,  .page-content .cell-align-right  { text-align: right; }
```

If your templates use another wrapper than `.post-content` and `.page-content`, use its
class instead. v0.5.0 ignores these rules, so you can add them before you upgrade.

The class names `cell-align-left`, `cell-align-center` and `cell-align-right` are part of the theme contract. BlogFlow puts them on `<th>` and `<td>` when a Markdown table sets a column's alignment. A theme with its own stylesheet must define them. We will not rename them without a `[CHANGE]` entry in the changelog.

---

## 8. Static Assets

### Serving Static Files

Files under `static/` in your theme (or the defaults) are served at the
`/static/` URL prefix:

| File Path                       | Served At                     |
|---------------------------------|-------------------------------|
| `static/css/main.css`           | `/static/css/main.css`        |
| `static/images/favicon.svg`     | `/static/images/favicon.svg`  |
| `static/js/app.js`              | `/static/js/app.js`           |

Directories are not served, so link to each file by its full URL and do not
name a file `index.html`. Files and directories whose names start with `.`,
links to them, and backup files such as `*.bak` return 404. See
[Static asset rules](deployment-guide.md#static-asset-rules).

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

A Content-Security-Policy (CSP) tells the browser what a page may load and run. The
browser blocks everything else and writes an error to its developer console. BlogFlow
logs nothing, so open your pages with the console visible when you test a theme.

BlogFlow sends the policy as an HTTP header. The only responses without it are the short
404s on the main port for `/metrics`, when it is not public, and for the health
endpoints, when `server.private_health` is on. A page that your theme renders gets:

```text
default-src 'none'; script-src 'self'; style-src 'self';
img-src 'self' https: data:; font-src 'self' https:; connect-src 'none';
object-src 'none'; base-uri 'self'; form-action 'self';
frame-ancestors 'self'
```

If `site.base_url` starts with `https://` or `server.tls_terminated` is on, BlogFlow adds
`upgrade-insecure-requests`. Browsers then load every `http://` file over `https://`. If
you open such a site over plain `http://`, for example by its IP address, it can lose its
styles and scripts.

#### What this means for your theme

| In your theme | Does it work? |
|---|---|
| CSS and JavaScript files under `static/` | Yes |
| `<style>` blocks and `style="..."` attributes | No. Move the CSS to a file under `static/css/`, or [allow inline styles](#allowing-inline-styles): one fixed `<style>` block with its hash, or all inline styles |
| A script that adds a `<style>` element or a `style` attribute | No, except a `<style>` element whose text is always the same and whose [hash is listed](#allowing-inline-styles). Otherwise let the script switch a class, or set a property such as `element.style.color`, which is allowed |
| Code inside `<script>`, `onclick="..."` and similar attributes, `javascript:` links | No. Move the code to a file under `static/js/` |
| A script from another host | No. Copy the file to `static/js/` |
| A script that loads data, for example with `fetch` | No |
| A stylesheet from another host, such as Google Fonts | Only if you [add the host](#allowing-other-hosts) to `style_src` |
| Images and fonts from another host | Yes, over `https://` |
| Fonts embedded as `data:` | Only if you add `data:` to `font_src` |
| `<iframe>`, `<video>`, `<audio>`, a web app manifest | No. Link to the content instead |
| A form that sends to another host | No |
| A script that opens another site's sign-in or payment window and waits for its answer | No |

Where the table gives no setting, there is none. v0.5.0 blocked the same things, except
inline styles and the last row, which it allowed.

A page that shows a Mermaid diagram from your Markdown also gets `'unsafe-inline'` in
`style-src`, because Mermaid adds its styles in the browser. Write the diagram as a
```` ```mermaid ```` code block in a post or page. A list that prints the `.Content` of such a
post gets the exception too. Mermaid markup that a template writes does not get it, and
neither does the search page: a diagram there shows black shapes. To draw it with its
styles, [allow every inline style](#allowing-inline-styles) on every page.

An HTML or SVG file under `/static/` gets the same policy as a theme page when you open it
directly, or when a `static:` homepage shows it in a frame. Its inline styles then do not
work. An SVG shown with `<img>` is not affected.

#### Allowing other hosts

| `site.yaml` | Environment variable | Default |
|---|---|---|
| `server.csp.img_src` | `BLOGFLOW_SERVER_CSP_IMG_SRC` | `'self'`, `https:`, `data:` |
| `server.csp.font_src` | `BLOGFLOW_SERVER_CSP_FONT_SRC` | `'self'`, `https:` |
| `server.csp.style_src` | `BLOGFLOW_SERVER_CSP_STYLE_SRC` | `'self'` |

By default, a page can load images and fonts from any `https://` host, and those hosts
see your readers' IP addresses. To limit that, allow only your own site and the hosts
that you use:

```bash
export BLOGFLOW_SERVER_CSP_IMG_SRC="'self',data:,https://images.example.com"
export BLOGFLOW_SERVER_CSP_FONT_SRC="'self'"
```

Prefer the variables. v0.5.0 and older ignore them, but do not start with `server.csp` in
`site.yaml`, so you must remove that key before a rollback. The same lists in `site.yaml`:

```yaml
server:
  csp:
    img_src: ["'self'", "data:", "https://images.example.com"]
    font_src: ["'self'"]
```

- A list replaces the default. Keep `'self'` in it, or your own files are blocked.
- `'self'`, `'none'` and `'unsafe-inline'` need their single quotes. Put double quotes
  around the value, as above, because YAML and shells otherwise remove them.
- To allow no images or no fonts at all, use only `'none'`. An empty list is an error.
- The schemes are `https:`, `http:`, `data:` and `blob:`, with the colon.
- A host can start with `*.`. `https://*.example.com` allows all subdomains, but not
  `example.com` itself. A host cannot contain `_`.
- A path that ends with `/` allows everything in that folder. Any other path allows one
  file. `*` does not work in a path.
- `style_src` also accepts the hash of an inline `<style>` block: `'sha256-…'`, `'sha384-…'` or
  `'sha512-…'`, with the single quotes, and not together with `'unsafe-inline'`. See
  [Allowing inline styles](#allowing-inline-styles). `img_src` and `font_src` do not accept a
  hash. Nonces are not supported.
- A list can have 32 sources of up to 256 bytes each. All lists together can have 1536
  bytes, because reverse proxies limit the size of response headers.

BlogFlow does not start with a value that breaks these rules, and the error says what to
change. It reads the lists only at startup, so restart it after a change. If a content
sync reloads a changed `site.yaml`, BlogFlow logs
`Content-Security-Policy change ignored until restart`. See
[Content-Security-Policy rules](deployment-guide.md#content-security-policy-rules) before
you restart or upgrade v0.5.0 or older.

#### Allowing inline styles

If you cannot move an inline `<style>` block to a file, and its text is the same each time,
allow that block alone with its hash:

1. If `style_src` contains `'unsafe-inline'`, remove it and restart BlogFlow, on a test
   machine if you can. Otherwise the browser blocks nothing and shows no hash.
2. In Chrome, open the console and load a page that has the block. Do not use a page with a
   Mermaid diagram or a `static:` homepage.
3. Chrome prints a message for each blocked inline style, and it starts with
   `Applying inline style`. Its hash stands after the words `a hash`, such as `'sha256-…'`.
   Copy the hash with its single quotes. If the message also says
   `hashes do not apply to event handlers, style attributes`, it is about a `style="..."`
   attribute, and a hash does not help.
4. Add each hash to `style_src`, next to `'self'` and the hosts that you already have, and
   restart BlogFlow:

   ```bash
   export BLOGFLOW_SERVER_CSP_STYLE_SRC="'self','sha256-…'"
   ```

5. Load the page again. The message for that block is gone.

When the block changes, replace its hash. Take the hash from the console, not from your
template: the served text can differ, for example because BlogFlow removes CSS comments.

A hash does not allow `style="..."` attributes. If a script changes the text of a block, the
hash no longer fits. Pages that show a Mermaid diagram from your Markdown, and a `static:`
homepage, allow all inline styles, so BlogFlow leaves the hashes out of their policy.

BlogFlow 0.6.0 does not start with a hash, so
[remove it before you go back](deployment-guide.md#content-security-policy-rules).

To allow every inline style on every page instead:

```bash
export BLOGFLOW_SERVER_CSP_STYLE_SRC="'self','unsafe-inline'"
```

This allows every inline style on every page, not only the ones in your theme. Inline
scripts stay blocked. BlogFlow does not start with `'unsafe-inline'` and a hash together.

#### Themes with a CSP `<meta>` tag

Older default themes had a `<meta http-equiv="Content-Security-Policy">` tag in
`base.html`. If your theme was copied from one, delete the tag. Browsers apply it in
addition to the header, so it cannot allow anything, but it can block a host that you add
to `server.csp`. A tag with `script-src 'none'` also stops Mermaid diagrams.

#### Static homepages

`site.homepage: "static:<path>"` shows your own HTML file without the theme. It gets a
more open policy:

```text
default-src 'self' https: data: blob:;
script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https: data: blob:;
style-src <style_src without hashes> 'unsafe-inline' https: data: blob:; img-src <img_src>;
font-src <font_src>; connect-src 'self' https: wss: data: blob:;
object-src 'none'; base-uri 'self'; form-action 'self' https: mailto:;
frame-ancestors 'self'
```

The page can use:

- scripts and styles written in the page itself
- your own files. An HTML or SVG file that the page shows in a frame keeps
  [the policy of a theme page](#what-this-means-for-your-theme)
- anything from `https://` addresses, and `wss://` connections
- content in `data:` and `blob:` addresses
- forms that send to your own site, to an `https://` address or to `mailto:`

Images and fonts are different: they follow `img_src` and `font_src`. A `blob:` image or a
`data:` font, for example, must be in the list. These lists apply to every page of your
site.

The browser blocks everything else. Examples are `http://` addresses on other sites, also
after a redirect from `https://`, scripts that use `eval`, a `<base>` tag that points to
another site, and `<object>` and `<embed>`, even with your own files. The standard build of Alpine.js uses `eval`, so use its CSP
build. To allow stylesheets, images or fonts from an `http://` address, add the address to
`style_src`, `img_src` or `font_src`. For everything else there is no setting. If the policy contains `upgrade-insecure-requests`, the
browser uses `https://` instead of `http://` for every file, and does not try `http://` if
that fails.

Two more things can stop working, and they do not show a policy error in the console:

- **Pop-ups.** A sign-in or payment pop-up works if the other site sends the answer from its
  own page. A pop-up loses its connection to this homepage when it shows anything on your
  blog other than this homepage, or when it moves between your blog and another site, in
  either direction. Many sign-in pop-ups do that at the end, when they return to your blog.
  To keep the connection, have your proxy remove the `Cross-Origin-Opener-Policy` header
  from this homepage and from every page of your blog that the pop-up shows.
- **Sandboxed frames.** An `<iframe>` with `sandbox`, but without `allow-same-origin`,
  cannot load images, scripts or styles from your own site.

Before you upgrade from v0.5.0 or older, which sent no policy for this page,
[test it with the new version](deployment-guide.md#content-security-policy-rules). Send its
forms and use its pop-ups too.

The third parties that you embed can see your readers' IP addresses and can set cookies,
and narrowing the lists does not change that. See
[what other hosts receive](deployment-guide.md#content-security-policy-rules). To make the
policy of this page stricter, put your own `<meta http-equiv="Content-Security-Policy">`
tag in the file: the browser applies both.

#### Using your files on another site

By default, browsers do not let a page on another origin load images, scripts or stylesheets
directly from yours. Another host name of your own, such as a CDN host, counts as another
origin. Use the site's own host name, or allow it for the files under `/static/`: set
`server.cross_origin_resource_policy` (`BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY`) and
restart BlogFlow.

```bash
export BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY=same-site
```

| Value | Which pages can load your `/static/` files |
|---|---|
| `same-origin` (default) | your site's own |
| `same-site` | also those on other host names of your domain, such as `www.example.com` loading from `cdn.example.com`. It does not work for an `http://` page that loads `https://` files, and in Chrome not for another port of an IP address |
| `cross-origin` | those of every website |

The setting changes the files under `/static/` only. Pages, the feed and search stay
`same-origin`. It lets a page show an image, or load a script or a stylesheet with a plain
`<script>` or `<link>` tag. Some uses also need an `Access-Control-Allow-Origin` header, which
BlogFlow does not send, so they stay blocked. Examples are reading a file with `fetch`, fonts,
`<script type="module">`, and tags with the `crossorigin` or `integrity` attribute. The setting
does not change which sites can show your pages or files in a frame.

This setting is not access control: anyone who can reach a file can open or download it. If
your blog is behind a login, keep `same-origin`. With `cross-origin`, a page on any website
can load these files in the browser of a visitor who is logged in, if the browser sends the
login cookie with the request. With `same-site`, the same is true for pages on other host
names of your domain.

After a change, restart BlogFlow. When no old version or old pod is running, purge your CDN.
Then check what visitors get:

```bash
curl -sI https://<your-site>/static/css/main.css | grep -i cross-origin-resource-policy
```

If it shows another value or nothing, a proxy or CDN may change the header, or your version may not know
the setting. A browser can keep showing a file that it was allowed to load until it asks for
it again.

Prefer the variable. BlogFlow 0.6.0 and older ignore it, but do not start with the key in
`site.yaml`. Before you go back, read the steps for your version in
[Content-Security-Policy rules](deployment-guide.md#content-security-policy-rules).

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
  max_query_terms: 32    # maximum unique query runs, counted before CJK bigram expansion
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
