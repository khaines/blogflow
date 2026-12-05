//! Behaviour tests: readiness semantics and the private-health port
//! split.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_config::{default_config, Config};
use blogflow_content::Index;
use blogflow_overlayfs::{Fs, MemFs};
use blogflow_server::health;
use blogflow_server::{build_ops_router, build_router, ServerState};
use blogflow_theme::Engine;
use tower::ServiceExt;

fn theme_fs() -> Arc<dyn Fs> {
    let mut files = BTreeMap::new();
    files.insert(
        "templates/base.html".to_string(),
        b"<html><body>{{block \"content\" .}}default{{end}}</body></html>".to_vec(),
    );
    Arc::new(MemFs::new(files))
}

fn state(cfg: Config) -> Arc<ServerState> {
    let engine = Arc::new(Engine::new(theme_fs()).expect("theme engine"));
    let deps = Arc::new(blogflow_server::handlers::Deps::new(
        cfg.clone(),
        Arc::new(Index::default()),
        engine,
        None,
    ));
    Arc::new(ServerState {
        deps,
        registry: None,
        http_metrics: None,
        webhook: None,
        static_fs: None,
        security_opts: (false, 0),
    })
}

/// strict readiness returns 503 with no content while plain readiness returns 200
#[test]
fn strict_readiness_returns_503_with_no_content_while_plain_readiness_returns_200() {
    // Not ready at all.
    let r = health::ready(false, None, false);
    assert_eq!((r.status, r.body.as_str()), (503, "not ready"));

    // Ready with content.
    let r = health::ready(true, Some(3), false);
    assert_eq!((r.status, r.body.as_str()), (200, "ready"));
    let r = health::ready(true, Some(3), true);
    assert_eq!((r.status, r.body.as_str()), (200, "ready"));

    // Ready but zero content: plain 200, strict 503.
    let r = health::ready(true, Some(0), false);
    assert_eq!((r.status, r.body.as_str()), (200, "ready (no content)"));
    let r = health::ready(true, Some(0), true);
    assert_eq!((r.status, r.body.as_str()), (503, "not ready (no content)"));

    // No checker installed: readiness falls back to basic ready/not-ready.
    let r = health::ready(true, None, true);
    assert_eq!((r.status, r.body.as_str()), (200, "ready"));

    // /readyz/content probe.
    assert_eq!(
        health::content_ready(Some(1)),
        health::HealthResponse {
            status: 200,
            body: "content available".into()
        }
    );
    assert_eq!(
        health::content_ready(Some(0)),
        health::HealthResponse {
            status: 503,
            body: "no content".into()
        }
    );
    assert_eq!(health::health().body, "ok");
}

/// health endpoints are not served on the public port when private health is enabled
#[test]
fn health_endpoints_are_not_served_on_the_public_port_when_private_health_is_enabled() {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    rt.block_on(async {
        health_endpoints_are_not_served_on_the_public_port_when_private_health_is_enabled_inner()
            .await
    });
}

async fn health_endpoints_are_not_served_on_the_public_port_when_private_health_is_enabled_inner() {
    // Private health enabled: the public router 404s the health paths
    // (cheap guard, no middleware), while the ops router serves them.
    let mut cfg = default_config();
    cfg.server.private_health = true;
    let public = build_router(state(cfg.clone()), &cfg);

    let resp = public
        .clone()
        .oneshot(
            axum::http::Request::builder()
                .uri("/healthz")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), 404);

    let resp = public
        .oneshot(
            axum::http::Request::builder()
                .uri("/readyz?strict=true")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), 404);

    // The ops router still serves the exact health bodies.
    let ops = build_ops_router(state(cfg));
    let resp = ops
        .oneshot(
            axum::http::Request::builder()
                .uri("/healthz")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), 200);
    let body = axum::body::to_bytes(resp.into_body(), 1024).await.unwrap();
    assert_eq!(body, "ok");

    // Without private health the public router serves them.
    let mut cfg = default_config();
    cfg.server.private_health = false;
    let public = build_router(state(cfg), &default_config_shim());
    let resp = public
        .oneshot(
            axum::http::Request::builder()
                .uri("/readyz")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), 200);
}

fn default_config_shim() -> Config {
    default_config()
}
