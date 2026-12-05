//! HTTP handlers connecting the content index, theme engine, and config
//! (port of `internal/server/handlers`). Handlers are pure functions of
//! their inputs so tests can call them without a listener.

use std::sync::{Arc, RwLock};

use blogflow_config::Config;
use blogflow_content::Index;
use blogflow_overlayfs::Fs;
use blogflow_search::SearchIndex;
use blogflow_theme::{page_data, Engine, Value};

/// The content+search snapshot for one reload generation.
pub struct SiteSnapshot {
    /// Monotonic generation number.
    pub generation: u64,
    /// The content index.
    pub content: Arc<Index>,
    /// The search index (nil when disabled or build failed).
    pub search: Option<Arc<SearchIndex>>,
}

/// A rendered HTTP response.
#[derive(Debug, Clone)]
pub struct Rendered {
    /// HTTP status code.
    pub status: u16,
    /// Response headers (excluding the security set added by middleware).
    pub headers: Vec<(String, String)>,
    /// Response body.
    pub body: Vec<u8>,
}

/// Shared dependencies for all handlers.
pub struct Deps {
    config: RwLock<Arc<Config>>,
    snap: RwLock<Arc<SiteSnapshot>>,
    gen: std::sync::atomic::AtomicU64,
    /// The theme engine.
    pub theme: Arc<Engine>,
    /// The layered filesystem (content → theme → defaults).
    pub overlay: Option<Arc<dyn Fs>>,
    search_enabled: std::sync::atomic::AtomicBool,
    static_html: RwLock<Option<Vec<u8>>>,
    content_views: Option<blogflow_otel::CounterVec>,
}

impl Deps {
    /// Creates a Deps with the given dependencies.
    pub fn new(
        cfg: Config,
        idx: Arc<Index>,
        theme_engine: Arc<Engine>,
        content_views: Option<blogflow_otel::CounterVec>,
    ) -> Deps {
        Deps {
            config: RwLock::new(Arc::new(cfg)),
            snap: RwLock::new(Arc::new(SiteSnapshot {
                generation: 0,
                content: idx,
                search: None,
            })),
            gen: std::sync::atomic::AtomicU64::new(0),
            theme: theme_engine,
            overlay: None,
            search_enabled: std::sync::atomic::AtomicBool::new(false),
            static_html: RwLock::new(None),
            content_views,
        }
    }

    /// Returns the current config. Safe for concurrent use.
    pub fn load_config(&self) -> Arc<Config> {
        self.config.read().expect("deps poisoned").clone()
    }

    /// Atomically replaces the config and clears the cached static
    /// homepage.
    pub fn set_config(&self, cfg: Config) {
        *self.config.write().expect("deps poisoned") = Arc::new(cfg);
        *self.static_html.write().expect("deps poisoned") = None;
    }

    /// Returns the next monotonic snapshot generation.
    pub fn next_generation(&self) -> u64 {
        self.gen.fetch_add(1, std::sync::atomic::Ordering::SeqCst) + 1
    }

    /// Records the router-build value of search.enabled.
    pub fn set_search_enabled(&self, v: bool) {
        self.search_enabled
            .store(v, std::sync::atomic::Ordering::SeqCst);
    }

    /// Reports whether the /search route is registered.
    pub fn search_enabled(&self) -> bool {
        self.search_enabled
            .load(std::sync::atomic::Ordering::SeqCst)
    }

    /// Returns the current content+search snapshot.
    pub fn load_snapshot(&self) -> Arc<SiteSnapshot> {
        self.snap.read().expect("deps poisoned").clone()
    }

    /// Returns the current content index.
    pub fn load_index(&self) -> Arc<Index> {
        self.load_snapshot().content.clone()
    }

    /// Returns the current search index, or `None`.
    pub fn load_search(&self) -> Option<Arc<SearchIndex>> {
        self.load_snapshot().search.clone()
    }

    /// Atomically publishes a new content+search generation and clears
    /// the cached static homepage.
    pub fn set_snapshot(&self, gen: u64, idx: Arc<Index>, si: Option<Arc<SearchIndex>>) {
        *self.snap.write().expect("deps poisoned") = Arc::new(SiteSnapshot {
            generation: gen,
            content: idx,
            search: si,
        });
        *self.static_html.write().expect("deps poisoned") = None;
    }

    /// Atomically replaces the content index with a generation that has
    /// no search index.
    pub fn set_index(&self, idx: Arc<Index>) {
        let gen = self.next_generation();
        self.set_snapshot(gen, idx, None);
    }

    /// Returns the number of posts in the current index.
    pub fn post_count(&self) -> usize {
        self.load_snapshot().content.posts.len()
    }

    /// Increments the content views counter (Go `RecordContentView`).
    fn record_content_view(&self, content_type: &str, slug: &str) {
        if let Some(vec) = &self.content_views {
            vec.with_label_values(&[("type", content_type), ("slug", slug)])
                .add(1.0);
        }
    }

    /// Renders a template with the page data map.
    fn render(&self, name: &str, data: Value, status: u16) -> Result<Rendered, String> {
        let html = self.theme.render(name, &data).map_err(|e| e.to_string())?;
        Ok(Rendered {
            status,
            headers: vec![("Content-Type".into(), "text/html; charset=utf-8".into())],
            body: html.into_bytes(),
        })
    }

    /// Builds the top-level page data map from the parts.
    fn page_data(
        &self,
        post: Option<&blogflow_content::Post>,
        page: Option<&blogflow_content::Post>,
        posts: &[blogflow_content::Post],
        tag: &str,
        title: &str,
        pagination: Option<Value>,
    ) -> Value {
        let cfg = self.load_config();
        let post_val = post.map(post_value).unwrap_or(Value::Null);
        let page_val = page.map(post_value).unwrap_or(Value::Null);
        let posts_val = Value::Seq(posts.iter().map(post_value).collect());
        page_data([
            ("Site", site_value(&cfg.site)),
            ("Feed", feed_value(&cfg.feed)),
            ("Post", post_val),
            ("Page", page_val),
            ("Posts", posts_val),
            ("Tag", Value::str(tag)),
            ("Title", Value::str(title)),
            ("Pagination", pagination.unwrap_or(Value::Null)),
            ("Search", search_value(self.search_enabled())),
        ])
    }

    /// `GET /` — respects site.homepage configuration.
    pub fn home(&self) -> Result<Rendered, String> {
        let cfg = self.load_config();
        let hp = cfg.site.homepage.as_str();
        if hp.is_empty() || hp == "post_list" {
            return self.list(None);
        }
        // static:<path> — serve raw HTML from the overlay FS.
        if let Some(path) = hp.strip_prefix("static:") {
            if let Some(cached) = self.static_html.read().expect("deps poisoned").clone() {
                let mut headers = vec![("Content-Type".into(), "text/html; charset=utf-8".into())];
                // Static homepage pages manage their own CSP; remove the
                // server-set CSP so it does not block inline content. The
                // middleware drops it via this marker header.
                headers.push(("X-Blogflow-No-Csp".into(), "true".into()));
                return Ok(Rendered {
                    status: 200,
                    headers,
                    body: cached,
                });
            }
            let Some(overlay) = &self.overlay else {
                return self.list(None);
            };
            let data = overlay.open(path).and_then(|f| f.read_all());
            let Ok(data) = data else {
                return self.list(None);
            };
            *self.static_html.write().expect("deps poisoned") = Some(data.clone());
            let mut headers = vec![("Content-Type".into(), "text/html; charset=utf-8".into())];
            headers.push(("X-Blogflow-No-Csp".into(), "true".into()));
            return Ok(Rendered {
                status: 200,
                headers,
                body: data,
            });
        }
        // page:<slug>
        let slug = hp.strip_prefix("page:").unwrap_or(hp);
        let idx = self.load_index();
        let Some(page) = idx.page_by_slug.get(slug) else {
            return self.list(None);
        };
        self.record_content_view("home", slug);
        let data = self.page_data(None, Some(page), &[], "", &page.front_matter.title, None);
        self.render("templates/page.html", data, 200)
    }

    /// `GET /posts` — paginated post list.
    pub fn posts_list(&self, page: i64) -> Result<Rendered, String> {
        self.record_content_view("posts_list", "");
        let cfg = self.load_config();
        let idx = self.load_index();
        let (paged, pag) = paginate(&idx.posts, page.max(1), cfg.content.posts_per_page);
        let pag = with_page_urls(pag, |p| {
            if p <= 1 {
                "/posts".into()
            } else {
                format!("/posts?page={p}")
            }
        });
        let data = self.page_data(None, None, &paged, "", "Posts", Some(pag));
        self.render("templates/list.html", data, 200)
    }

    /// `GET /{$}` and `GET /page/{page}` — paginated post list with
    /// path-based semantics.
    pub fn list(&self, path_page: Option<i64>) -> Result<Rendered, String> {
        let cfg = self.load_config();
        let idx = self.load_index();
        let per_page = cfg.content.posts_per_page;

        let (page, path_based) = match path_page {
            Some(p) if p >= 1 => (p, true),
            Some(_) => return self.not_found(),
            None => (1, false),
        };

        // /page/1 duplicates /; redirect for canonical URLs.
        if path_based && page == 1 {
            return Ok(Rendered {
                status: 301,
                headers: vec![("Location".into(), "/".into())],
                body: Vec::new(),
            });
        }
        if path_based && !valid_page(idx.posts.len(), page, per_page) {
            return self.not_found();
        }

        self.record_content_view("list", "");
        let (paged, pag) = paginate(&idx.posts, page, per_page);
        let pag = with_page_urls(pag, |p| {
            if p <= 1 {
                "/".into()
            } else {
                format!("/page/{p}")
            }
        });
        let data = self.page_data(None, None, &paged, "", "Posts", Some(pag));
        self.render("templates/list.html", data, 200)
    }

    /// `GET /posts/{slug}`.
    pub fn post(&self, slug: &str) -> Result<Rendered, String> {
        let idx = self.load_index();
        let Some(post) = idx.by_slug.get(slug) else {
            return self.not_found();
        };
        self.record_content_view("post", slug);
        let data = self.page_data(Some(post), None, &[], "", &post.front_matter.title, None);
        self.render("templates/post.html", data, 200)
    }

    /// `GET /pages/{slug}`.
    pub fn page(&self, slug: &str) -> Result<Rendered, String> {
        let idx = self.load_index();
        let Some(page) = idx.page_by_slug.get(slug) else {
            return self.not_found();
        };
        self.record_content_view("page", slug);
        let data = self.page_data(None, Some(page), &[], "", &page.front_matter.title, None);
        self.render("templates/page.html", data, 200)
    }

    /// `GET /tags/{tag}`.
    pub fn tag(&self, tag: &str, page: i64) -> Result<Rendered, String> {
        let idx = self.load_index();
        let Some(posts) = idx.by_tag.get(tag) else {
            return self.not_found();
        };
        if posts.is_empty() {
            return self.not_found();
        }
        self.record_content_view("tag", tag);
        let cfg = self.load_config();
        let (paged, pag) = paginate(posts, page.max(1), cfg.content.posts_per_page);
        let escaped = url_path_escape(tag);
        let pag = with_page_urls(pag, |p| {
            if p <= 1 {
                format!("/tags/{escaped}")
            } else {
                format!("/tags/{escaped}?page={p}")
            }
        });
        let data = self.page_data(
            None,
            None,
            &paged,
            tag,
            &format!("Posts tagged \"{tag}\""),
            Some(pag),
        );
        self.render("templates/list.html", data, 200)
    }

    /// The 404 page.
    pub fn not_found(&self) -> Result<Rendered, String> {
        let data = self.page_data(None, None, &[], "", "Page Not Found", None);
        self.render("templates/404.html", data, 404)
    }
}

/// Converts a post to its template Value.
fn post_value(post: &blogflow_content::Post) -> Value {
    let tags = Value::Seq(
        post.front_matter
            .tags
            .iter()
            .map(|t| Value::str(t.clone()))
            .collect(),
    );
    let date = post
        .front_matter
        .date
        .map(Value::Time)
        .unwrap_or(Value::Null);
    page_data([
        ("Title", Value::str(post.front_matter.title.clone())),
        ("Slug", Value::str(post.slug.clone())),
        ("Date", date),
        ("Content", Value::html(post.content.clone())),
        ("Summary", Value::str(post.summary.clone())),
        ("ReadingTime", Value::Int(post.reading_time)),
        ("Tags", tags),
        ("Image", Value::str(post.front_matter.image.clone())),
        (
            "Description",
            Value::str(post.front_matter.description.clone()),
        ),
        ("Path", Value::str(post.path.clone())),
    ])
}

fn site_value(site: &blogflow_config::SiteConfig) -> Value {
    page_data([
        ("Title", Value::str(site.title.clone())),
        ("Description", Value::str(site.description.clone())),
        ("BaseURL", Value::str(site.base_url.clone())),
        ("Language", Value::str(site.language.clone())),
        ("Homepage", Value::str(site.homepage.clone())),
        (
            "Author",
            page_data([
                ("Name", Value::str(site.author.name.clone())),
                ("Email", Value::str(site.author.email.clone())),
            ]),
        ),
        (
            "Social",
            page_data([("Twitter", Value::str(site.social.twitter.clone()))]),
        ),
    ])
}

fn feed_value(feed: &blogflow_config::FeedConfig) -> Value {
    page_data([
        ("Enabled", Value::Bool(feed.enabled)),
        ("Type", Value::str(feed.type_.clone())),
        ("Items", Value::Int(feed.items)),
    ])
}

fn search_value(enabled: bool) -> Value {
    page_data([
        ("Enabled", Value::Bool(enabled)),
        ("Executed", Value::Bool(false)),
        ("Query", Value::str("")),
        ("Results", Value::Seq(Vec::new())),
        ("Total", Value::Int(0)),
        ("Page", Value::Int(0)),
        ("TotalPages", Value::Int(0)),
        ("HasPrev", Value::Bool(false)),
        ("HasNext", Value::Bool(false)),
        ("PrevURL", Value::str("")),
        ("NextURL", Value::str("")),
        ("Error", Value::str("")),
        ("Truncated", Value::Bool(false)),
    ])
}

/// Pagination metadata.
#[derive(Debug, Clone)]
pub struct Pagination {
    /// Current page (1-based).
    pub current_page: i64,
    /// Total pages.
    pub total_pages: i64,
    /// Whether a previous page exists.
    pub has_prev: bool,
    /// Whether a next page exists.
    pub has_next: bool,
    /// Previous page number.
    pub prev_page: i64,
    /// Next page number.
    pub next_page: i64,
    /// Previous page URL.
    pub prev_url: String,
    /// Next page URL.
    pub next_url: String,
}

fn pagination_value(p: &Pagination) -> Value {
    page_data([
        ("CurrentPage", Value::Int(p.current_page)),
        ("TotalPages", Value::Int(p.total_pages)),
        ("HasPrev", Value::Bool(p.has_prev)),
        ("HasNext", Value::Bool(p.has_next)),
        ("PrevPage", Value::Int(p.prev_page)),
        ("NextPage", Value::Int(p.next_page)),
        ("PrevURL", Value::str(p.prev_url.clone())),
        ("NextURL", Value::str(p.next_url.clone())),
    ])
}

fn with_page_urls(mut p: Pagination, url: impl Fn(i64) -> String) -> Value {
    if p.has_prev {
        p.prev_url = url(p.prev_page);
    }
    if p.has_next {
        p.next_url = url(p.next_page);
    }
    pagination_value(&p)
}

/// Returns a page slice and pagination metadata (Go `paginate`).
pub fn paginate(
    posts: &[blogflow_content::Post],
    page: i64,
    per_page: i64,
) -> (Vec<blogflow_content::Post>, Pagination) {
    // per_page == 0 disables pagination.
    if per_page == 0 {
        return (
            posts.to_vec(),
            Pagination {
                current_page: 1,
                total_pages: 1,
                has_prev: false,
                has_next: false,
                prev_page: 0,
                next_page: 2,
                prev_url: String::new(),
                next_url: String::new(),
            },
        );
    }
    let per_page = if per_page < 0 { 10 } else { per_page };
    let total = posts.len() as i64;
    let total_pages = ((total + per_page - 1) / per_page).max(1);
    let page = page.clamp(1, total_pages);
    let start = ((page - 1) * per_page) as usize;
    let end = (start + per_page as usize).min(posts.len());
    (
        posts[start..end].to_vec(),
        Pagination {
            current_page: page,
            total_pages,
            has_prev: page > 1,
            has_next: page < total_pages,
            prev_page: page - 1,
            next_page: page + 1,
            prev_url: String::new(),
            next_url: String::new(),
        },
    )
}

fn valid_page(total_posts: usize, page: i64, per_page: i64) -> bool {
    if per_page <= 0 {
        return page == 1;
    }
    let total_pages = (((total_posts as i64) + per_page - 1) / per_page).max(1);
    page >= 1 && page <= total_pages
}

fn url_path_escape(s: &str) -> String {
    let mut out = String::new();
    for b in s.bytes() {
        if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~') {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}
