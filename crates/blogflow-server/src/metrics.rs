//! HTTP metrics (port of `internal/server/metrics.go`):
//! `blogflow_http_requests_total` (raw status), `..._duration_seconds`
//! (status-class bucket), `..._requests_in_flight`. Histogram bucket
//! edges and label sets match the Go implementation exactly.

use blogflow_otel::{CounterVec, Gauge, HistogramVec, Registry};

/// Histogram buckets tuned for blog serving workloads (Go `blogBuckets`).
pub const BLOG_BUCKETS: [f64; 11] = [
    0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0,
];

/// The HTTP request metric families.
#[derive(Clone)]
pub struct HttpMetrics {
    requests_total: CounterVec,
    request_duration: HistogramVec,
    in_flight: Gauge,
}

/// Registers the `blogflow_http_*` families against `reg`.
pub fn register(reg: &Registry) -> HttpMetrics {
    let requests_total = reg.counter(
        "blogflow_http_requests_total",
        "Total number of HTTP requests.",
        &["method", "path", "status"],
    );
    let request_duration = reg.histogram(
        "blogflow_http_request_duration_seconds",
        "Duration of HTTP requests in seconds.",
        &BLOG_BUCKETS,
        &["method", "path", "status"],
    );
    let in_flight = reg.gauge_simple(
        "blogflow_http_requests_in_flight",
        "Number of HTTP requests currently being served.",
    );
    HttpMetrics {
        requests_total,
        request_duration,
        in_flight,
    }
}

impl HttpMetrics {
    /// Increments the in-flight gauge (call before the handler).
    pub fn inc_in_flight(&self) {
        self.in_flight.inc();
    }
    /// Decrements the in-flight gauge (call after the handler).
    pub fn dec_in_flight(&self) {
        self.in_flight.dec();
    }
    /// Records one completed request: raw status on the counter, the
    /// status-class bucket on the duration histogram.
    pub fn record(&self, method: &str, path: &str, status: u16, duration_secs: f64) {
        let method = method_label(method);
        let bucket = status_bucket_label(status);
        let status = status.to_string();
        self.requests_total
            .with_label_values(&[("method", method), ("path", path), ("status", &status)])
            .add(1.0);
        self.request_duration
            .with_label_values(&[("method", method), ("path", path), ("status", bucket)])
            .observe(duration_secs);
    }
}

/// Maps an HTTP method to a fixed, low-cardinality label value.
pub fn method_label(method: &str) -> &str {
    match method {
        "GET" | "HEAD" | "POST" | "PUT" | "PATCH" | "DELETE" | "OPTIONS" | "CONNECT" | "TRACE" => {
            method
        }
        _ => "OTHER",
    }
}

/// Maps an HTTP status code to its low-cardinality bucket string.
pub fn status_bucket_label(code: u16) -> &'static str {
    match code {
        200..=299 => "2xx",
        300..=399 => "3xx",
        400..=499 => "4xx",
        500..=599 => "5xx",
        _ => "other",
    }
}

/// Returns the request method for log lines: verbatim, truncated to 16
/// bytes with an ellipsis.
pub fn log_method(method: &str) -> String {
    if method.len() > 16 {
        format!("{}...", &method[..16])
    } else {
        method.to_string()
    }
}
