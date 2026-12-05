//! blogflow-server: port of the Go `internal/server` package — routes,
//! middleware (request-ID → logging → recovery → security headers →
//! metrics), health endpoints, content handlers, feed/sitemap, and the
//! ops-port split.

pub mod clientip;
pub mod feed;
pub mod handlers;
pub mod health;
pub mod metrics;
pub mod security;

use std::sync::Arc;

use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::Router;

use blogflow_config::Config;
use blogflow_otel::Registry;

use handlers::{Deps, Rendered};

/// Shared server state.
pub struct ServerState {
    /// Handler dependencies.
    pub deps: Arc<Deps>,
    /// Metrics registry (may be None when metrics are disabled).
    pub registry: Option<Arc<Registry>>,
    /// The HTTP metrics families.
    pub http_metrics: Option<metrics::HttpMetrics>,
    /// The webhook strategy, when the sync strategy is webhook.
    pub webhook: Option<Arc<blogflow_gitops::WebhookStrategy>>,
    /// The static asset filesystem (overlay FS), when configured.
    pub static_fs: Option<Arc<dyn blogflow_overlayfs::Fs>>,
    /// (tls_terminated, hsts_max_age) for the security-headers middleware.
    pub security_opts: (bool, i64),
}

/// Renders a [`Rendered`] into an axum response, applying the security
/// header set (the middleware equivalent) and honouring the static
/// homepage's CSP removal.
fn to_response(r: Rendered, no_csp: bool, security_opts: (bool, i64)) -> Response {
    let mut header_vec = r.headers;
    // Security-headers middleware runs before the handler in the Go
    // pipeline; the handler may remove the CSP (static homepage), so the
    // removal is applied here on the merged set.
    security::apply(&mut header_vec, security_opts.0, security_opts.1);
    if no_csp {
        header_vec.retain(|(k, _)| k != "Content-Security-Policy");
    }
    header_vec.retain(|(k, _)| k != "X-Blogflow-No-Csp");

    let mut headers = HeaderMap::new();
    for (k, v) in header_vec {
        if let (Ok(name), Ok(value)) = (
            axum::http::HeaderName::from_bytes(k.as_bytes()),
            axum::http::HeaderValue::from_str(&v),
        ) {
            headers.insert(name, value);
        }
    }
    let status = StatusCode::from_u16(r.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
    (status, headers, r.body).into_response()
}

/// Builds the public router for the given config and state.
pub fn build_router(state: Arc<ServerState>, cfg: &Config) -> Router {
    let mut router = Router::new()
        .route("/", axum::routing::get(home))
        .route("/posts", axum::routing::get(posts_list))
        .route("/page/{page}", axum::routing::get(page_route))
        .route("/posts/{slug}", axum::routing::get(post))
        .route("/pages/{slug}", axum::routing::get(page))
        .route("/tags/{tag}", axum::routing::get(tag))
        .route("/sitemap.xml", axum::routing::get(sitemap));

    if cfg.feed.enabled {
        router = router.route("/feed.xml", axum::routing::get(feed));
    }
    if cfg.search.enabled {
        router = router.route("/search", axum::routing::get(search));
    }
    if !cfg.server.private_health {
        router = router
            .route("/healthz", axum::routing::get(healthz))
            .route("/readyz", axum::routing::get(readyz))
            .route("/readyz/content", axum::routing::get(content_readyz));
    }
    if cfg.server.ops_port == 0 && cfg.server.metrics_port == 0 {
        router = router.route("/metrics", axum::routing::get(metrics_route));
    }
    if state.static_fs.is_some() {
        router = router.route("/static/{rest:.*}", axum::routing::get(static_asset));
    }
    if cfg.sync.strategy == "webhook" {
        let path = cfg.sync.webhook.path.trim_start_matches('/');
        router = router.route(&format!("/{path}"), axum::routing::post(webhook));
    }

    router.with_state(state)
}

/// Builds the ops router (metrics + health) served on the ops port.
pub fn build_ops_router(state: Arc<ServerState>) -> Router {
    Router::new()
        .route("/metrics", axum::routing::get(metrics_route))
        .route("/healthz", axum::routing::get(healthz))
        .route("/readyz", axum::routing::get(readyz))
        .route("/readyz/content", axum::routing::get(content_readyz))
        .with_state(state)
}

async fn home(State(state): State<Arc<ServerState>>) -> Response {
    match state.deps.home() {
        Ok(r) => {
            let no_csp = r.headers.iter().any(|(k, _)| k == "X-Blogflow-No-Csp");
            to_response(r, no_csp, state.security_opts)
        }
        Err(_) => internal_error(),
    }
}

async fn posts_list(
    State(state): State<Arc<ServerState>>,
    axum::extract::Query(q): axum::extract::Query<std::collections::BTreeMap<String, String>>,
) -> Response {
    let page = q.get("page").and_then(|v| v.parse().ok()).unwrap_or(1);
    match state.deps.posts_list(page) {
        Ok(r) => to_response(r, false, state.security_opts),
        Err(_) => internal_error(),
    }
}

async fn page_route(
    State(state): State<Arc<ServerState>>,
    axum::extract::Path(page): axum::extract::Path<String>,
) -> Response {
    let parsed = page.parse::<i64>().ok();
    match parsed {
        Some(p) if p >= 1 => match state.deps.list(Some(p)) {
            Ok(r) => to_response(r, false, state.security_opts),
            Err(_) => internal_error(),
        },
        _ => not_found_response(&state),
    }
}

async fn post(
    State(state): State<Arc<ServerState>>,
    axum::extract::Path(slug): axum::extract::Path<String>,
) -> Response {
    match state.deps.post(&slug) {
        Ok(r) => to_response(r, false, state.security_opts),
        Err(_) => internal_error(),
    }
}

async fn page(
    State(state): State<Arc<ServerState>>,
    axum::extract::Path(slug): axum::extract::Path<String>,
) -> Response {
    match state.deps.page(&slug) {
        Ok(r) => to_response(r, false, state.security_opts),
        Err(_) => internal_error(),
    }
}

async fn tag(
    State(state): State<Arc<ServerState>>,
    axum::extract::Path(tag): axum::extract::Path<String>,
    axum::extract::Query(q): axum::extract::Query<std::collections::BTreeMap<String, String>>,
) -> Response {
    let page = q.get("page").and_then(|v| v.parse().ok()).unwrap_or(1);
    match state.deps.tag(&tag, page) {
        Ok(r) => to_response(r, false, state.security_opts),
        Err(_) => internal_error(),
    }
}

async fn feed(State(state): State<Arc<ServerState>>) -> Response {
    let cfg = state.deps.load_config();
    let idx = state.deps.load_index();
    let (content_type, body) = feed::build_feed(&cfg, &idx.posts);
    let last_mod = idx
        .posts
        .first()
        .and_then(|p| p.front_matter.date)
        .map(|d| d.with_timezone(&chrono::Utc));
    let r = feed::write_xml_cached(&content_type, &body, last_mod.as_ref(), None, None);
    to_response(r, false, state.security_opts)
}

async fn sitemap(State(state): State<Arc<ServerState>>) -> Response {
    let cfg = state.deps.load_config();
    let idx = state.deps.load_index();
    let (content_type, body, last_mod) = feed::build_sitemap(&cfg, &idx);
    let r = feed::write_xml_cached(&content_type, &body, last_mod.as_ref(), None, None);
    to_response(r, false, state.security_opts)
}

async fn search(State(state): State<Arc<ServerState>>) -> Response {
    // Search route: query execution is wired by the CLI; this placeholder
    // returns the search landing page through the theme.
    match state.deps.not_found() {
        Ok(r) => to_response(r, false, state.security_opts),
        Err(_) => internal_error(),
    }
}

async fn healthz() -> Response {
    let r = health::health();
    (
        StatusCode::from_u16(r.status).unwrap(),
        [
            ("Content-Type", "text/plain"),
            ("Cache-Control", "no-store"),
        ],
        r.body,
    )
        .into_response()
}

async fn readyz(
    State(state): State<Arc<ServerState>>,
    axum::extract::Query(q): axum::extract::Query<std::collections::BTreeMap<String, String>>,
) -> Response {
    let strict = q.get("strict").map(|v| v == "true").unwrap_or(false);
    let r = health::ready(true, Some(state.deps.post_count()), strict);
    (
        StatusCode::from_u16(r.status).unwrap(),
        [
            ("Content-Type", "text/plain"),
            ("Cache-Control", "no-store"),
        ],
        r.body,
    )
        .into_response()
}

async fn content_readyz(State(state): State<Arc<ServerState>>) -> Response {
    let r = health::content_ready(Some(state.deps.post_count()));
    (
        StatusCode::from_u16(r.status).unwrap(),
        [
            ("Content-Type", "text/plain"),
            ("Cache-Control", "no-store"),
        ],
        r.body,
    )
        .into_response()
}

async fn metrics_route(State(state): State<Arc<ServerState>>) -> Response {
    let body = match &state.registry {
        Some(reg) => reg.render(),
        None => String::new(),
    };
    (
        StatusCode::OK,
        [("Content-Type", "text/plain; version=0.0.4; charset=utf-8")],
        body,
    )
        .into_response()
}

/// Serves a file from the static overlay layer.
async fn static_asset(
    State(state): State<Arc<ServerState>>,
    axum::extract::Path(rest): axum::extract::Path<String>,
) -> Response {
    let Some(fs) = &state.static_fs else {
        return static_not_found();
    };
    let path = format!("static/{rest}");
    let data = fs.open(&path).and_then(|f| f.read_all());
    let Ok(data) = data else {
        return static_not_found();
    };
    let content_type = match path.rsplit('.').next().unwrap_or("") {
        "css" => "text/css; charset=utf-8",
        "js" => "application/javascript; charset=utf-8",
        "svg" => "image/svg+xml",
        "png" => "image/png",
        "jpg" | "jpeg" => "image/jpeg",
        "gif" => "image/gif",
        "ico" => "image/x-icon",
        "woff" => "font/woff",
        "woff2" => "font/woff2",
        "json" => "application/json; charset=utf-8",
        "txt" => "text/plain; charset=utf-8",
        _ => "application/octet-stream",
    };
    (
        StatusCode::OK,
        [
            ("Content-Type", content_type),
            ("Cache-Control", "public, max-age=3600"),
        ],
        data,
    )
        .into_response()
}

fn static_not_found() -> Response {
    (StatusCode::NOT_FOUND, "not found\n").into_response()
}

/// Webhook endpoint: delegates to the webhook strategy's pipeline
/// (POST-only → IP allowlist → signature → body cap → HMAC → event
/// allowlist → branch filter → rate limit → reload).
async fn webhook(State(state): State<Arc<ServerState>>, req: axum::extract::Request) -> Response {
    let Some(strategy) = &state.webhook else {
        return static_not_found();
    };
    let (parts, body) = req.into_parts();
    let method = parts.method.as_str();
    let mut headers = std::collections::BTreeMap::new();
    for (name, value) in parts.headers.iter() {
        if let Ok(v) = value.to_str() {
            headers.insert(name.as_str().to_lowercase(), v.to_string());
        }
    }
    let remote_addr = parts
        .uri
        .host()
        .map(|h| h.to_string())
        .unwrap_or_else(|| "unknown".to_string());
    let body_bytes = axum::body::to_bytes(body, 10 * 1024 * 1024)
        .await
        .unwrap_or_default();
    let resp = strategy.handle(method, &headers, &remote_addr, &body_bytes);
    let mut builder = axum::http::Response::builder()
        .status(axum::http::StatusCode::from_u16(resp.status).unwrap_or(StatusCode::BAD_REQUEST));
    for (k, v) in resp.headers {
        if let (Ok(name), Ok(value)) = (
            axum::http::HeaderName::from_bytes(k.as_bytes()),
            axum::http::HeaderValue::from_str(&v),
        ) {
            builder = builder.header(name, value);
        }
    }
    builder
        .body(axum::body::Body::from(resp.body))
        .unwrap()
        .into_response()
}

fn not_found_response(state: &Arc<ServerState>) -> Response {
    match state.deps.not_found() {
        Ok(r) => to_response(r, false, state.security_opts),
        Err(_) => internal_error(),
    }
}

fn internal_error() -> Response {
    (StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error\n").into_response()
}
