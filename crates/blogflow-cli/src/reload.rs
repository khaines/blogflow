//! Port of `cmd/blogflow/reload.go` — the content reload pipeline.
//!
//! Runs config → theme → content → search → snapshot publish → cache
//! flush. Config and theme reload failures are logged but do not prevent
//! content from being served — partial reload is better than no reload.

use std::sync::Arc;

use blogflow_config::Loader;
use blogflow_content::{Cache, Index, ScanOptions, Scanner};
use blogflow_gitops::ContentReloader;
use blogflow_otel::{Field, Logger};
use blogflow_server::handlers::Deps;
use blogflow_theme::Engine;

/// Builds the content reloader closure. `deps` receives the new
/// content+search snapshot; `cache` (when enabled) is flushed after the
/// snapshot is published.
pub fn new_content_reloader(
    scanner: Arc<Scanner>,
    fsys: Arc<dyn blogflow_overlayfs::Fs>,
    deps: Arc<Deps>,
    cache: Option<Arc<Cache>>,
    cfg_loader: Option<Arc<Loader>>,
    theme_engine: Option<Arc<Engine>>,
    logger: Arc<Logger>,
) -> ContentReloader {
    Arc::new(move || {
        // 1. Config reload — may affect content scanning behaviour.
        if let Some(loader) = &cfg_loader {
            match loader.reload() {
                Ok(_) => logger.info("config reloaded", &[]),
                Err(e) => logger.error(
                    "config reload failed",
                    &[("error", Field::Str(e.to_string()))],
                ),
            }
        }

        // 2. Theme reload — re-parse templates from the overlay FS.
        if let Some(engine) = &theme_engine {
            match engine.reload() {
                Ok(()) => logger.info("theme reloaded", &[]),
                Err(e) => logger.error(
                    "theme reload failed",
                    &[("error", Field::Str(e.to_string()))],
                ),
            }
        }

        // 3. Content rescan.
        let new_idx = match scanner.scan(&fsys, &ScanOptions { best_effort: true }) {
            Ok(idx) => idx,
            Err(e) => return Err(format!("content reload: {e}")),
        };

        // 4. Rebuild search (when enabled at router build) and publish the
        // content+search snapshot atomically. search.enabled is
        // restart-scoped: route registration never changes at runtime.
        let mut search_cfg = blogflow_config::SearchConfig::default();
        if let Some(loader) = &cfg_loader {
            let cfg = loader.get();
            search_cfg = cfg.search.clone();
            if cfg.search.enabled != deps.search_enabled() {
                logger.warn(
                    "search.enabled change ignored until restart",
                    &[
                        ("router_enabled", Field::Bool(deps.search_enabled())),
                        ("config_enabled", Field::Bool(cfg.search.enabled)),
                    ],
                );
            }
        }
        publish_content_snapshot(&deps, &new_idx, deps.search_enabled(), &search_cfg, &logger);
        logger.info(
            "content reloaded",
            &[
                ("posts", Field::I64(new_idx.posts.len() as i64)),
                ("pages", Field::I64(new_idx.pages.len() as i64)),
            ],
        );

        // 5. Cache flush.
        if let Some(cache) = &cache {
            cache.invalidate_all();
            logger.info("render cache flushed after content reload", &[]);
        }
        Ok(())
    })
}

/// Builds the search index (when `build_search`) and publishes the
/// content+search snapshot atomically via `deps`. Content and search
/// always share one generation, so a query never mixes generations.
pub fn publish_content_snapshot(
    deps: &Deps,
    idx: &Index,
    build_search: bool,
    search_cfg: &blogflow_config::SearchConfig,
    logger: &Logger,
) {
    let gen = deps.next_generation();
    if !build_search {
        deps.set_snapshot(gen, Arc::new(idx.clone()), None);
        return;
    }

    let old_bytes = deps
        .load_search()
        .map(|prev| prev.logical_bytes())
        .unwrap_or(0);

    let start = std::time::Instant::now();
    let si = blogflow_search::build(Some(idx), search_cfg, gen);
    let dur = start.elapsed();

    // Publish first so search becomes queryable, then record metrics.
    let truncated = si.truncated();
    let reason = si.truncation_reason();
    let docs = si.doc_count();
    let tokens = si.token_count();
    deps.set_snapshot(gen, Arc::new(idx.clone()), Some(Arc::new(si)));

    if truncated {
        logger.warn(
            "search index truncated",
            &[
                ("reason", Field::Str(reason.as_str().to_string())),
                ("indexed_docs", Field::I64(docs as i64)),
            ],
        );
    }
    logger.info(
        "search index rebuilt",
        &[
            ("generation", Field::I64(gen as i64)),
            ("posts", Field::I64(docs as i64)),
            ("tokens", Field::I64(tokens as i64)),
            ("duration", Field::Dur(dur)),
            ("truncated", Field::Bool(truncated)),
        ],
    );
    let _ = old_bytes;
}
