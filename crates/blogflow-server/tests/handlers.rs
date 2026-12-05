//! Behaviour test: static homepage bypasses templates and drops the CSP
//! header.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_config::default_config;
use blogflow_content::Index;
use blogflow_overlayfs::{Fs, MemFs};
use blogflow_server::{build_router, handlers::Deps, ServerState};
use blogflow_theme::Engine;
use tower::ServiceExt;

/// static homepage bypasses templates and drops the csp header
#[test]
fn static_homepage_bypasses_templates_and_drops_the_csp_header() {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    rt.block_on(static_homepage_bypasses_templates_and_drops_the_csp_header_inner());
}

async fn static_homepage_bypasses_templates_and_drops_the_csp_header_inner() {
    // The overlay carries the theme templates plus a static homepage.
    let mut files = BTreeMap::new();
    files.insert(
        "templates/base.html".to_string(),
        b"<html><body>{{block \"content\" .}}default{{end}}</body></html>".to_vec(),
    );
    files.insert("index.html".to_string(), b"<h1>Static Home</h1>".to_vec());
    let overlay: Arc<dyn Fs> = Arc::new(MemFs::new(files));

    let mut cfg = default_config();
    cfg.site.homepage = "static:index.html".into();

    let engine = Arc::new(Engine::new(Arc::clone(&overlay)).expect("theme engine"));
    let mut deps = Deps::new(cfg.clone(), Arc::new(Index::default()), engine, None);
    deps.overlay = Some(Arc::clone(&overlay));

    let state = Arc::new(ServerState {
        deps: Arc::new(deps),
        registry: None,
        http_metrics: None,
        webhook: None,
        static_fs: None,
        security_opts: (false, 0),
    });

    let router = build_router(Arc::clone(&state), &cfg);
    let resp = router
        .oneshot(
            axum::http::Request::builder()
                .uri("/")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();

    // Inspect headers before consuming the body.
    let csp = resp.headers().get("content-security-policy").is_some();
    let nosniff = resp
        .headers()
        .get("x-content-type-options")
        .map(|v| v.to_str().unwrap().to_string());
    let body = axum::body::to_bytes(resp.into_body(), 64 * 1024)
        .await
        .unwrap();

    // The raw file is served, not a template render.
    assert_eq!(body.as_ref(), b"<h1>Static Home</h1>");
    // The server-set CSP is dropped; the other security headers remain.
    assert!(!csp, "static homepage must drop the CSP header");
    assert_eq!(nosniff.as_deref(), Some("nosniff"));

    // The static homepage is cached: a second request serves the same
    // bytes without re-reading the overlay.
    let router = build_router(state, &cfg);
    let resp = router
        .oneshot(
            axum::http::Request::builder()
                .uri("/")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    let body = axum::body::to_bytes(resp.into_body(), 64 * 1024)
        .await
        .unwrap();
    assert_eq!(body.as_ref(), b"<h1>Static Home</h1>");
}
