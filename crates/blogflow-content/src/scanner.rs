//! Content scanning and indexing (port of `internal/content/scanner.go`):
//! walks the content FS, parses front matter, renders markdown, builds
//! the `Index` with slug/tag/year maps. Best-effort mode collects errors
//! instead of failing; nothing is fatal.

use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;

use blogflow_overlayfs::{DirEntry, Fs};

use crate::frontmatter::{parse_front_matter, reading_time_minutes, FrontMatter};
use crate::renderer::Renderer;

/// A fully processed blog post (or static page).
#[derive(Debug, Clone)]
pub struct Post {
    /// Parsed front matter.
    pub front_matter: FrontMatter,
    /// URL slug.
    pub slug: String,
    /// Rendered HTML body (raw HTML; sanitized at render time).
    pub content: String,
    /// Truncated plain-text summary.
    pub summary: String,
    /// Reading time in minutes.
    pub reading_time: i64,
    /// Original `.md` file path relative to the content root.
    pub path: String,
}

impl Post {
    /// Convenience: the front-matter date (zero → `None`).
    pub fn date(&self) -> Option<chrono::DateTime<chrono::Utc>> {
        self.front_matter.date
    }
    /// Convenience: the front-matter weight.
    pub fn weight(&self) -> i64 {
        self.front_matter.weight
    }
    /// The canonical plain-text body (tags stripped, entities
    /// unescaped) — single source of truth for search tokenization.
    pub fn plain_text(&self) -> String {
        strip_html(&self.content)
    }
}

/// The in-memory content index.
#[derive(Debug, Default, Clone)]
pub struct Index {
    /// Posts sorted by date descending (stable).
    pub posts: Vec<Post>,
    /// O(1) slug lookup.
    pub by_slug: HashMap<String, Post>,
    /// Posts by tag.
    pub by_tag: BTreeMap<String, Vec<Post>>,
    /// Posts by year.
    pub by_year: BTreeMap<i64, Vec<Post>>,
    /// Static pages, sorted by weight asc then lowercased title.
    pub pages: Vec<Post>,
    /// O(1) page slug lookup.
    pub page_by_slug: HashMap<String, Post>,
    /// Errors collected in best-effort mode.
    scan_errors: Vec<String>,
}

impl Index {
    /// Builds an index from a post slice without scanning (used by tests
    /// and the search crate); secondary maps are left empty.
    pub fn from_posts(posts: Vec<Post>) -> Index {
        let mut by_slug = HashMap::new();
        for p in &posts {
            by_slug.insert(p.slug.clone(), p.clone());
        }
        Index {
            posts,
            by_slug,
            by_tag: BTreeMap::new(),
            by_year: BTreeMap::new(),
            pages: Vec::new(),
            page_by_slug: HashMap::new(),
            scan_errors: Vec::new(),
        }
    }

    /// Errors collected during a best-effort scan (empty when none).
    pub fn errors(&self) -> &[String] {
        &self.scan_errors
    }
}

/// Scanner walks a content filesystem and builds an [`Index`].
pub struct Scanner {
    renderer: Renderer,
    posts_dir: String,
    pages_dir: String,
    summary_len: usize,
}

/// Scan options.
#[derive(Debug, Clone, Default)]
pub struct ScanOptions {
    /// Collect errors instead of failing the scan.
    pub best_effort: bool,
}

impl Scanner {
    /// Creates a content scanner. Empty dirs fall back to the Go
    /// defaults (`posts`/`pages`); a non-positive summary length falls
    /// back to 200.
    pub fn new(renderer: Renderer, posts_dir: &str, pages_dir: &str, summary_len: i64) -> Scanner {
        Scanner {
            renderer,
            posts_dir: if posts_dir.is_empty() {
                "posts".into()
            } else {
                posts_dir.into()
            },
            pages_dir: if pages_dir.is_empty() {
                "pages".into()
            } else {
                pages_dir.into()
            },
            summary_len: if summary_len <= 0 {
                200
            } else {
                summary_len as usize
            },
        }
    }

    /// Walks the FS and builds an index. Only `.md` files are processed;
    /// drafts and files without front matter are skipped silently;
    /// per-file errors are collected (best-effort) or skipped.
    pub fn scan(&self, content_fs: &Arc<dyn Fs>, opts: &ScanOptions) -> Result<Index, String> {
        let _span = blogflow_otel::spans::start_span(
            "content.Scan",
            &[("posts_dir", self.posts_dir.clone())],
        );
        let mut idx = Index::default();

        let (skipped_posts, post_err) = self.scan_dir(
            content_fs,
            &self.posts_dir,
            &mut idx,
            false,
            opts.best_effort,
        );
        let (skipped_pages, page_err) = self.scan_dir(
            content_fs,
            &self.pages_dir,
            &mut idx,
            true,
            opts.best_effort,
        );
        let _ = skipped_posts + skipped_pages;

        for e in [post_err, page_err] {
            match e {
                Some(e) if !opts.best_effort => return Err(format!("scanning: {e}")),
                Some(e) => idx.scan_errors.push(e),
                None => {}
            }
        }

        // Cross-namespace slug collisions.
        let mut conflicts: Vec<String> = Vec::new();
        for (slug, page) in &idx.page_by_slug {
            if let Some(post) = idx.by_slug.get(slug) {
                conflicts.push(format!(
                    "slug conflict: page {} and post {} share slug {slug:?}",
                    page.path, post.path
                ));
            }
        }
        conflicts.sort();
        for c in conflicts {
            if opts.best_effort {
                idx.scan_errors.push(c);
            } else {
                return Err(c);
            }
        }

        // Posts by date descending (stable).
        idx.posts.sort_by_key(|a| std::cmp::Reverse(a.date()));
        // Pages by weight ascending, then lowercased title.
        idx.pages.sort_by(|a, b| {
            a.weight().cmp(&b.weight()).then_with(|| {
                a.front_matter
                    .title
                    .to_lowercase()
                    .cmp(&b.front_matter.title.to_lowercase())
            })
        });

        // Rebuild secondary indexes from the sorted posts.
        idx.by_tag = BTreeMap::new();
        idx.by_year = BTreeMap::new();
        for post in &idx.posts {
            for tag in &post.front_matter.tags {
                let tag = tag.trim().to_lowercase();
                if !tag.is_empty() {
                    idx.by_tag.entry(tag).or_default().push(post.clone());
                }
            }
            if let Some(d) = post.date() {
                idx.by_year
                    .entry(d.format("%Y").to_string().parse().unwrap_or(0))
                    .or_default()
                    .push(post.clone());
            }
        }
        Ok(idx)
    }

    fn scan_dir(
        &self,
        content_fs: &Arc<dyn Fs>,
        dir: &str,
        idx: &mut Index,
        is_page: bool,
        best_effort: bool,
    ) -> (usize, Option<String>) {
        let mut skipped = 0;
        let paths = match walk(content_fs, dir) {
            Ok(p) => p,
            Err(e) if e.is_not_exist() => return (0, None),
            Err(e) => return (0, Some(format!("walk error at {dir}: {e}"))),
        };
        for path in paths {
            if !path.ends_with(".md") {
                continue;
            }
            let data = match read_file(content_fs, &path) {
                Ok(d) => d,
                Err(_) => {
                    skipped += 1;
                    continue;
                }
            };
            let parsed = match parse_front_matter(&data) {
                Ok(p) => p,
                Err(_e) => {
                    skipped += 1;
                    continue;
                }
            };
            let Some(fm) = parsed.front_matter else {
                continue; // no front matter
            };
            if fm.draft {
                continue;
            }
            if !is_page && fm.date.is_none() {
                skipped += 1;
                continue;
            }
            let rendered = match self.renderer.render(&parsed.body) {
                Ok(r) => r,
                Err(_) => {
                    skipped += 1;
                    continue;
                }
            };
            let body_str = String::from_utf8_lossy(&rendered).into_owned();

            let mut slug = fm.slug.clone();
            if slug.is_empty() {
                slug = slug_from_path(&path);
                if slug.contains('/')
                    || slug.contains('\\')
                    || slug.contains("..")
                    || slug.contains('\0')
                    || slug.contains([' ', '\t'])
                {
                    skipped += 1;
                    continue;
                }
            }

            let summary = truncate_text(&strip_html(&body_str), self.summary_len);
            let reading = if fm.reading_time != 0 {
                fm.reading_time
            } else {
                reading_time_minutes(&String::from_utf8_lossy(&parsed.body))
            };

            let post = Post {
                front_matter: fm,
                slug: slug.clone(),
                content: body_str,
                summary,
                reading_time: reading,
                path: path.clone(),
            };

            if is_page {
                if idx.page_by_slug.contains_key(&slug) {
                    let existing = &idx.page_by_slug[&slug];
                    let dupe = format!(
                        "duplicate page slug {slug:?}: {} conflicts with {}",
                        path, existing.path
                    );
                    if best_effort {
                        idx.scan_errors.push(dupe);
                        skipped += 1;
                        continue;
                    }
                    return (skipped, Some(dupe));
                }
                idx.page_by_slug.insert(slug, post.clone());
                idx.pages.push(post);
            } else {
                if idx.by_slug.contains_key(&slug) {
                    let existing = &idx.by_slug[&slug];
                    let dupe = format!(
                        "duplicate post slug {slug:?}: {} conflicts with {}",
                        path, existing.path
                    );
                    if best_effort {
                        idx.scan_errors.push(dupe);
                        skipped += 1;
                        continue;
                    }
                    return (skipped, Some(dupe));
                }
                idx.by_slug.insert(slug, post.clone());
                idx.posts.push(post);
            }
        }
        (skipped, None)
    }
}

/// Walks the FS under `dir` returning file paths (Go `fs.WalkDir`).
pub fn walk(fsys: &Arc<dyn Fs>, dir: &str) -> Result<Vec<String>, blogflow_overlayfs::FsError> {
    let mut out = Vec::new();
    walk_into(fsys, dir, &mut out)?;
    out.sort();
    Ok(out)
}

fn walk_into(
    fsys: &Arc<dyn Fs>,
    dir: &str,
    out: &mut Vec<String>,
) -> Result<(), blogflow_overlayfs::FsError> {
    let entries: Vec<DirEntry> = fsys.read_dir(dir)?;
    let mut sorted = entries;
    sorted.sort_by(|a, b| a.name().cmp(b.name()));
    for entry in sorted {
        let path = if dir == "." {
            entry.name().to_string()
        } else {
            format!("{dir}/{}", entry.name())
        };
        if entry.is_dir() {
            walk_into(fsys, &path, out)?;
        } else {
            out.push(path);
        }
    }
    Ok(())
}

fn read_file(fsys: &Arc<dyn Fs>, name: &str) -> Result<Vec<u8>, blogflow_overlayfs::FsError> {
    let handle = fsys.open(name)?;
    handle.read_all()
}

/// Generates a slug from a file path (strip directory and extension).
pub fn slug_from_path(p: &str) -> String {
    let base = p.rsplit('/').next().unwrap_or(p);
    base.rsplit_once('.')
        .filter(|(stem, _)| !stem.is_empty())
        .map(|(stem, _)| stem.to_string())
        .unwrap_or_else(|| base.to_string())
}

/// Removes HTML tags with the simple state-machine extractor, then
/// unescapes entities (Go `stripHTML`).
pub fn strip_html(s: &str) -> String {
    let mut b = String::new();
    let mut in_tag = false;
    for r in s.chars() {
        if r == '<' {
            in_tag = true;
            continue;
        }
        if r == '>' {
            in_tag = false;
            continue;
        }
        if !in_tag {
            b.push(r);
        }
    }
    unescape_html(&b)
}

/// Unescapes the five HTML entities goldmark emits (Go `html.UnescapeString`
/// restricted to the numeric/named set the pipeline produces).
fn unescape_html(s: &str) -> String {
    s.replace("&amp;", "&")
        .replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&#34;", "\"")
        .replace("&#39;", "'")
}

/// Shortens text to n runes at a word boundary (Go `truncateText`).
pub fn truncate_text(s: &str, n: usize) -> String {
    let s = s.split_whitespace().collect::<Vec<_>>().join(" ");
    let runes: Vec<char> = s.chars().collect();
    if runes.len() <= n {
        return s;
    }
    let truncated: String = runes[..n].iter().collect();
    match truncated.rfind(' ') {
        Some(idx) if idx > 0 => format!("{}…", &truncated[..idx]),
        _ => format!("{truncated}…"),
    }
}
