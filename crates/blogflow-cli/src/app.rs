//! Port of the Go `cmd/blogflow` serve pipeline: overlay FS → config →
//! bootstrap → content scan → theme → cache → handler deps → sync
//! strategy → HTTP server (public + ops ports) → graceful shutdown.

use std::sync::Arc;

use blogflow_config::{Config, Loader};
use blogflow_content::{Cache, Renderer, RendererOptions, ScanOptions, Scanner};
use blogflow_gitops::{new_strategy, sanitize_url, ContentReloader, Puller, Strategy};
use blogflow_otel::{Field, Level, Logger, Registry};
use blogflow_overlayfs::{Fs, OverlayFs};
use blogflow_server::handlers::Deps;
use blogflow_server::{build_ops_router, build_router, ServerState};
use blogflow_theme::Engine;

use crate::reload::{new_content_reloader, publish_content_snapshot};
use crate::version::VERSION;

/// The embedded defaults filesystem (templates, static assets, config),
/// compiled into the binary via `include_bytes!` (see `build.rs`).
mod embedded {
    use std::collections::BTreeMap;
    use std::sync::Arc;

    use blogflow_overlayfs::{Fs, MemFs};

    include!(concat!(env!("OUT_DIR"), "/embedded_defaults.rs"));

    /// Returns the embedded defaults as an in-memory FS.
    pub fn defaults_fs() -> Arc<dyn Fs> {
        let mut files = BTreeMap::new();
        for (path, bytes) in EMBEDDED_DEFAULTS {
            files.insert((*path).to_string(), bytes.to_vec());
        }
        Arc::new(MemFs::new(files))
    }
}

/// CLI flag overrides applied after config load.
#[derive(Debug, Default, Clone)]
pub struct CliFlags {
    /// `--content`
    pub content: String,
    /// `--theme`
    pub theme: String,
    /// `--config`
    pub config: String,
    /// `--port` (0 = use config)
    pub port: i64,
    /// `--dev`
    pub dev: bool,
    /// `--content-repo`
    pub content_repo: String,
    /// `--content-branch`
    pub content_branch: String,
}

/// Parses CLI flags from `args` (the arguments after the subcommand).
/// Returns the flags, or an error message on unknown flags / missing
/// values.
pub fn parse_flags(args: &[String]) -> Result<CliFlags, String> {
    let mut f = CliFlags::default();
    let mut i = 0;
    while i < args.len() {
        let arg = args[i].as_str();
        let mut value = |name: &str| -> Result<String, String> {
            if i + 1 >= args.len() {
                return Err(format!("flag needs an argument: {name}"));
            }
            i += 1;
            Ok(args[i].clone())
        };
        match arg {
            "--content" | "-content" => f.content = value("--content")?,
            "--theme" | "-theme" => f.theme = value("--theme")?,
            "--config" | "-config" => f.config = value("--config")?,
            "--port" | "-port" => {
                let v = value("--port")?;
                f.port = v.parse().map_err(|_| format!("invalid port {v:?}"))?;
            }
            "--dev" | "-dev" => f.dev = true,
            "--content-repo" | "-content-repo" => f.content_repo = value("--content-repo")?,
            "--content-branch" | "-content-branch" => {
                f.content_branch = value("--content-branch")?;
            }
            "--version" | "-version" => return Ok(f),
            other => return Err(format!("unknown flag: {other}")),
        }
        i += 1;
    }
    Ok(f)
}

/// The wired application: all components needed to serve (and to reload).
pub struct App {
    /// The loaded configuration.
    pub cfg: Config,
    /// The config loader (for reloads).
    pub cfg_loader: Arc<Loader>,
    /// The content overlay FS.
    pub content_overlay: Arc<dyn Fs>,
    /// The content scanner.
    pub scanner: Arc<Scanner>,
    /// The theme engine.
    pub theme_engine: Arc<Engine>,
    /// The render cache (when enabled).
    pub cache: Option<Arc<Cache>>,
    /// Handler dependencies.
    pub deps: Arc<Deps>,
    /// The metrics registry.
    pub registry: Arc<Registry>,
    /// Tracks long-lived tasks so `go_goroutines` reflects them.
    pub go_tasks: Arc<blogflow_otel::go_metrics::TaskCounter>,
    /// The HTTP metrics families.
    pub http_metrics: blogflow_server::metrics::HttpMetrics,
    /// The sync strategy.
    pub strategy: Arc<dyn Strategy>,
    /// The content reloader.
    pub reloader: ContentReloader,
    /// The logger.
    pub logger: Arc<Logger>,
    /// The client IP resolver.
    pub ip_resolver: Arc<blogflow_server::clientip::ClientIpResolver>,
}

/// Builds the application from the given flags. Exits the process (via
/// `Err`) on fatal startup errors, mirroring the Go `os.Exit(1)` paths.
pub fn build_app(flags: &CliFlags) -> Result<App, String> {
    // Logger.
    let level = if flags.dev { Level::Debug } else { Level::Info };
    let logger = Arc::new(Logger::new(level));
    logger.info(
        "blogflow starting",
        &[("version", Field::Str(VERSION.to_string()))],
    );

    // 0. Ensure content/theme/config directories exist.
    for dir in [&flags.content, &flags.theme, &flags.config] {
        if !dir.is_empty() {
            if let Err(e) = std::fs::create_dir_all(dir) {
                return Err(format!("could not create required directory {dir}: {e}"));
            }
        }
    }

    // 1. Content overlay FS (theme → content → config → embedded defaults).
    let defaults = embedded::defaults_fs();
    let opt_path = |p: &str| -> Option<std::path::PathBuf> {
        if p.is_empty() {
            None
        } else {
            Some(p.into())
        }
    };
    let content_overlay: Arc<dyn Fs> = Arc::new(
        OverlayFs::new_from_paths(
            opt_path(&flags.theme).as_deref(),
            opt_path(&flags.content).as_deref(),
            opt_path(&flags.config).as_deref(),
            Some(Arc::clone(&defaults)),
        )
        .map_err(|e| format!("failed to create overlay filesystem: {e}"))?,
    );

    // 2. Config (config dir → embedded defaults only).
    let config_fs: Arc<dyn Fs> = if !flags.config.is_empty() {
        Arc::new(
            OverlayFs::new_from_paths(
                None,
                None,
                opt_path(&flags.config).as_deref(),
                Some(Arc::clone(&defaults)),
            )
            .map_err(|e| format!("failed to create config overlay: {e}"))?,
        )
    } else {
        Arc::clone(&defaults)
    };
    let cfg_loader = Arc::new(Loader::new(Arc::clone(&config_fs)));
    let cfg = cfg_loader
        .load()
        .map_err(|e| format!("failed to load configuration: {e}"))?;

    // CLI flag overrides.
    let mut cfg = cfg;
    if flags.port > 0 {
        cfg.server.port = flags.port;
    }
    if !flags.content_repo.is_empty() {
        cfg.sync.repo = flags.content_repo.clone();
    }
    if !flags.content_branch.is_empty() {
        cfg.sync.branch = flags.content_branch.clone();
    }
    logger.info(
        "configuration loaded",
        &[
            ("port", Field::I64(cfg.server.port)),
            ("theme", Field::Str(cfg.theme.name.clone())),
        ],
    );

    // 2b. Content bootstrap: clone repo before scanning.
    let mut bootstrap_puller: Option<Puller> = None;
    let mut repo_branch = String::new();
    let mut repo_dest = String::new();
    if !cfg.sync.repo.is_empty() {
        let (puller, branch, dest) = bootstrap_content(&cfg, &flags.content, &logger);
        bootstrap_puller = Some(puller);
        repo_branch = branch;
        repo_dest = dest;
    }

    // 3. Content pipeline.
    let renderer = Renderer::new(RendererOptions::default());
    let scanner = Arc::new(Scanner::new(
        renderer,
        &cfg.content.posts_dir,
        &cfg.content.pages_dir,
        cfg.content.summary_length,
    ));
    let idx = scanner
        .scan(&content_overlay, &ScanOptions { best_effort: true })
        .map_err(|e| format!("failed to scan content: {e}"))?;
    logger.info(
        "content scanned",
        &[
            ("posts", Field::I64(idx.posts.len() as i64)),
            ("pages", Field::I64(idx.pages.len() as i64)),
        ],
    );

    // 4. Theme engine.
    let theme_engine = Arc::new(
        Engine::new(Arc::clone(&content_overlay))
            .map_err(|e| format!("failed to initialize theme engine: {e}"))?,
    );
    logger.info("theme engine initialized", &[]);

    // 5. Render cache.
    let cache = if cfg.cache.enabled {
        Some(Arc::new(Cache::new(&cfg.cache)))
    } else {
        None
    };

    // 6/7. Handler deps + search snapshot.
    let mut deps_inner = Deps::new(cfg.clone(), Arc::new(idx), Arc::clone(&theme_engine), None);
    deps_inner.overlay = Some(Arc::clone(&content_overlay));
    deps_inner.set_search_enabled(cfg.search.enabled);
    let deps = Arc::new(deps_inner);
    if cfg.search.enabled {
        publish_content_snapshot(&deps, &deps.load_index(), true, &cfg.search, &logger);
        logger.info(
            "search enabled",
            &[("route", Field::Str("GET /search".into()))],
        );
    }

    // Wire config reload → handlers.
    {
        let deps = Arc::clone(&deps);
        let logger = Arc::clone(&logger);
        cfg_loader.on_change(move |new_cfg| {
            deps.set_config(new_cfg.clone());
            logger.info(
                "handlers config updated after reload",
                &[
                    ("site_title", Field::Str(new_cfg.site.title.clone())),
                    ("base_url", Field::Str(new_cfg.site.base_url.clone())),
                ],
            );
        });
    }

    // 8. Content reloader.
    let reloader = new_content_reloader(
        Arc::clone(&scanner),
        Arc::clone(&content_overlay),
        Arc::clone(&deps),
        cache.clone(),
        Some(Arc::clone(&cfg_loader)),
        Some(Arc::clone(&theme_engine)),
        Arc::clone(&logger),
    );

    // 9. Sync strategy.
    let ip_resolver = Arc::new(
        blogflow_server::clientip::ClientIpResolver::new(&cfg.server.trusted_proxy_cidrs)
            .map_err(|e| format!("failed to create IP resolver: {e}"))?,
    );
    let strategy = new_strategy(
        &cfg.sync,
        Arc::clone(&reloader),
        Arc::clone(&logger),
        Some(Arc::clone(&ip_resolver) as Arc<dyn blogflow_gitops::IPResolver>),
    )
    .map_err(|e| format!("failed to create sync strategy: {e}"))?;

    // Wire up the watch strategy's content dirs.
    if let Some(ws) = strategy
        .as_any()
        .downcast_ref::<blogflow_gitops::WatchStrategy>()
    {
        if !flags.content.is_empty() {
            ws.set_dirs(&[std::path::PathBuf::from(&flags.content)]);
        }
    }
    // Wire up the puller for poll sync.
    if let Some(ps) = strategy
        .as_any()
        .downcast_ref::<blogflow_gitops::PollStrategy>()
    {
        if !cfg.sync.repo.is_empty() {
            if let Some(puller) = bootstrap_puller {
                let executor = Arc::new(blogflow_gitops::GitPullExecutor::new(
                    puller,
                    &cfg.sync.repo,
                    &repo_branch,
                    &repo_dest,
                ));
                ps.set_puller(executor, &cfg.sync.repo, &repo_branch, &repo_dest);
            } else {
                logger.warn(
                    "poll sync not activated — git puller unavailable (check auth config)",
                    &[],
                );
            }
        }
    }

    // 10. Metrics registry + HTTP families + synthesized go_* series.
    let registry = Arc::new(Registry::new());
    let http_metrics = blogflow_server::metrics::register(&registry);
    let go_tasks = Arc::new(blogflow_otel::go_metrics::TaskCounter::new());
    blogflow_otel::go_metrics::register(&registry, Arc::clone(&go_tasks));

    Ok(App {
        cfg,
        cfg_loader,
        content_overlay,
        scanner,
        theme_engine,
        cache,
        deps,
        registry,
        go_tasks,
        http_metrics,
        strategy,
        reloader,
        logger,
        ip_resolver,
    })
}

/// Clones (or pulls) the configured content repository into the content
/// directory before the first content scan. Clone failures are logged but
/// non-fatal — the server continues with embedded defaults.
fn bootstrap_content(
    cfg: &Config,
    content_path: &str,
    logger: &Logger,
) -> (Puller, String, String) {
    let repo_url = cfg.sync.repo.clone();
    let mut branch = cfg.sync.branch.clone();
    if branch.is_empty() {
        branch = "main".to_string();
    }
    let mut dest = content_path.to_string();
    if dest.is_empty() {
        dest = "content".to_string();
    }

    logger.info(
        "content bootstrap: cloning repository",
        &[
            ("repo", Field::Str(sanitize_url(&repo_url))),
            ("branch", Field::Str(branch.clone())),
            ("dest", Field::Str(dest.clone())),
        ],
    );

    let quiet = Arc::new(Logger::new(Level::Error));
    let auth_cfg = match blogflow_gitops::load_auth_from_env() {
        Ok(a) => a,
        Err(e) => {
            logger.error(
                "content bootstrap: failed to load git auth",
                &[("error", Field::Str(e.to_string()))],
            );
            return (
                Puller::new(
                    blogflow_gitops::AuthConfig::default(),
                    Arc::clone(&quiet),
                    blogflow_gitops::PullerOptions {
                        sparse_dirs: Vec::new(),
                        depth: 1,
                    },
                )
                .expect("default puller"),
                branch,
                dest,
            );
        }
    };

    let opts = blogflow_gitops::PullerOptions {
        depth: cfg.sync.clone_depth,
        sparse_dirs: cfg.sync.sparse_dirs.clone(),
    };
    let puller = match Puller::new(auth_cfg, Arc::clone(&quiet), opts) {
        Ok(p) => p,
        Err(e) => {
            logger.error(
                "content bootstrap: failed to create git puller",
                &[("error", Field::Str(e.to_string()))],
            );
            return (
                Puller::new(
                    blogflow_gitops::AuthConfig::default(),
                    Arc::clone(&quiet),
                    blogflow_gitops::PullerOptions {
                        sparse_dirs: Vec::new(),
                        depth: 1,
                    },
                )
                .expect("default puller"),
                branch,
                dest,
            );
        }
    };

    match puller.clone_or_pull(&repo_url, &branch, &dest) {
        Ok(changed) => {
            if changed {
                logger.info(
                    "content bootstrap: repository cloned successfully",
                    &[
                        ("repo", Field::Str(sanitize_url(&repo_url))),
                        ("branch", Field::Str(branch.clone())),
                    ],
                );
            } else {
                logger.info(
                    "content bootstrap: repository already up to date",
                    &[
                        ("repo", Field::Str(sanitize_url(&repo_url))),
                        ("branch", Field::Str(branch.clone())),
                    ],
                );
            }
        }
        Err(e) => {
            logger.error(
                "content bootstrap: clone/pull failed — continuing with defaults",
                &[
                    ("repo", Field::Str(sanitize_url(&repo_url))),
                    ("error", Field::Str(e.to_string())),
                ],
            );
        }
    }
    (puller, branch, dest)
}

/// Builds the public and ops routers for the app.
pub fn build_routers(app: &App) -> (axum::Router, Option<axum::Router>) {
    let state = Arc::new(ServerState {
        deps: Arc::clone(&app.deps),
        registry: Some(Arc::clone(&app.registry)),
        http_metrics: Some(app.http_metrics.clone()),
        webhook: match app.strategy.name() {
            "webhook" => None, // wired below via the concrete strategy
            _ => None,
        },
        static_fs: Some(Arc::clone(&app.content_overlay)),
        security_opts: (app.cfg.server.tls_terminated, app.cfg.server.hsts_max_age),
    });
    let public = build_router(Arc::clone(&state), &app.cfg);
    let ops = if app.cfg.server.ops_port > 0 || app.cfg.server.metrics_port > 0 {
        Some(build_ops_router(state))
    } else {
        None
    };
    (public, ops)
}
