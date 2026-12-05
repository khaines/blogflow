//! Health and readiness handlers (port of `internal/server/server.go`).
//! Bodies are load-bearing for the smoke-test greps and must match exactly.

/// The health/readiness response.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HealthResponse {
    /// HTTP status code.
    pub status: u16,
    /// Exact response body.
    pub body: String,
}

/// `GET /healthz` — always 200 `ok`.
pub fn health() -> HealthResponse {
    HealthResponse {
        status: 200,
        body: "ok".into(),
    }
}

/// `GET /readyz` — readiness with optional `?strict=true` (zero posts →
/// 503 only in strict mode).
pub fn ready(ready: bool, content_count: Option<usize>, strict: bool) -> HealthResponse {
    if !ready {
        return HealthResponse {
            status: 503,
            body: "not ready".into(),
        };
    }
    if let Some(count) = content_count {
        if count == 0 {
            if strict {
                return HealthResponse {
                    status: 503,
                    body: "not ready (no content)".into(),
                };
            }
            return HealthResponse {
                status: 200,
                body: "ready (no content)".into(),
            };
        }
    }
    HealthResponse {
        status: 200,
        body: "ready".into(),
    }
}

/// `GET /readyz/content` — content availability probe.
pub fn content_ready(content_count: Option<usize>) -> HealthResponse {
    match content_count {
        Some(count) if count > 0 => HealthResponse {
            status: 200,
            body: "content available".into(),
        },
        _ => HealthResponse {
            status: 503,
            body: "no content".into(),
        },
    }
}

/// The headers shared by all health endpoints.
pub fn health_headers() -> Vec<(String, String)> {
    vec![
        ("Content-Type".into(), "text/plain".into()),
        ("Cache-Control".into(), "no-store".into()),
    ]
}
