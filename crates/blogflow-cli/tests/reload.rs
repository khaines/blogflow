//! Behaviour test: the reload path runs config → theme → content →
//! search → snapshot publish → cache flush and logs, not fails, on
//! config or theme errors.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_config::CacheConfig;
use blogflow_config::Loader;
use blogflow_content::{Cache, Renderer, RendererOptions, Scanner};
use blogflow_otel::{Level, Logger};
use blogflow_overlayfs::{Fs, MemFs};
use blogflow_server::handlers::Deps;
use blogflow_theme::Engine;

use blogflow_cli::reload::new_content_reloader;

fn theme_templates() -> [(&'static str, &'static str); 2] {
    [
        (
            "templates/base.html",
            "<html><body>{{block \"content\" .}}default{{end}}</body></html>",
        ),
        (
            "templates/post.html",
            "{{define \"content\"}}<h1>{{.Post.Title}}</h1>{{end}}",
        ),
    ]
}

fn content_files() -> [(&'static str, &'static str); 1] {
    [(
        "posts/hello.md",
        "---\ntitle: Hello\ndate: 2024-01-01\n---\nHello world\n",
    )]
}

fn build_fs() -> MemFs {
    let mut files = BTreeMap::new();
    for (path, body) in theme_templates() {
        files.insert(path.to_string(), body.as_bytes().to_vec());
    }
    for (path, body) in content_files() {
        files.insert(path.to_string(), body.as_bytes().to_vec());
    }
    files.insert(
        "site.yaml".to_string(),
        b"site:\n  title: Test Blog\n  base_url: http://localhost\n".to_vec(),
    );
    MemFs::new(files)
}

/// reload continues after config and theme failures
#[test]
fn reload_continues_after_config_and_theme_failures() {
    let fsys_mem = Arc::new(build_fs());
    let fsys = Arc::clone(&fsys_mem) as Arc<dyn Fs>;

    let cfg_loader = Arc::new(Loader::new(Arc::clone(&fsys)));
    cfg_loader.load().expect("initial config load");

    let renderer = Renderer::new(RendererOptions::default());
    let scanner = Arc::new(Scanner::new(renderer, "posts", "pages", 200));
    let theme_engine = Arc::new(Engine::new(Arc::clone(&fsys)).expect("theme engine"));

    let idx = scanner
        .scan(&fsys, &blogflow_content::ScanOptions { best_effort: true })
        .expect("initial scan");
    let deps = Arc::new(Deps::new(
        cfg_loader.get().as_ref().clone(),
        Arc::new(idx),
        Arc::clone(&theme_engine),
        None,
    ));

    // A render cache with one stale entry to prove the flush.
    let cache = Arc::new(Cache::new(&CacheConfig::default()));
    cache.set("posts/hello.md", b"<p>stale</p>");
    assert_eq!(cache.len(), 1);

    let logger = Arc::new(Logger::new(Level::Error));
    let reloader = new_content_reloader(
        Arc::clone(&scanner),
        Arc::clone(&fsys),
        Arc::clone(&deps),
        Some(Arc::clone(&cache)),
        Some(Arc::clone(&cfg_loader)),
        Some(Arc::clone(&theme_engine)),
        Arc::clone(&logger),
    );

    // 1. Happy path: config + theme + content all reload, cache flushed.
    reloader().expect("reload");
    assert_eq!(cache.len(), 0, "render cache must be flushed after reload");
    assert_eq!(deps.load_index().posts.len(), 1);
    assert!(deps.load_snapshot().generation >= 1);

    // 2. Config failure (unknown key) is logged, not fatal: content still
    //    reloads and is served.
    fsys_mem.insert(
        "site.yaml",
        b"site:\n  title: Test\n  bogus_key: 1\n".to_vec(),
    );
    reloader().expect("reload survives config failure");
    assert_eq!(deps.load_index().posts.len(), 1);

    // 3. Theme failure (unparseable template) is logged, not fatal.
    fsys_mem.insert("site.yaml", b"site:\n  title: Test Blog\n".to_vec());
    fsys_mem.insert("templates/base.html", b"<html>{{if .X}}unclosed".to_vec());
    reloader().expect("reload survives theme failure");
    assert_eq!(deps.load_index().posts.len(), 1);

    // 4. Restore a good theme; reload succeeds again.
    fsys_mem.insert(
        "templates/base.html",
        theme_templates()[0].1.as_bytes().to_vec(),
    );
    reloader().expect("reload after repair");
    assert_eq!(deps.load_index().posts.len(), 1);
}
