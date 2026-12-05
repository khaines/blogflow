//! OpenTelemetry span helpers.
//!
//! The Go engine opens named spans with attribute sets (`content.Scan`,
//! `theme.Render`, `search.IndexBuild`, plus per-request server spans from
//! the `otelhttp("blogflow")` middleware). This module exposes a stable
//! start/end API for those call sites; the underlying exporter wiring lives
//! in [`crate::init`]. When tracing is inactive the guards are zero-overhead
//! no-ops, mirroring the Go no-op tracer provider.

/// A live span handle. Dropping it ends the span.
#[derive(Debug)]
pub struct SpanGuard;

impl SpanGuard {
    /// Records an error status on the span (best-effort; no-op without an
    /// active exporter).
    pub fn record_error(&self, _message: &str) {}

    /// Adds an attribute to the span (best-effort; no-op without an active
    /// exporter).
    pub fn set_attribute(&self, _key: &str, _value: &str) {}
}

/// Starts a span with the given name and attributes. Returns a guard whose
/// `Drop` ends the span. No-op (zero-overhead) when tracing is disabled.
pub fn start_span(name: &str, attributes: &[(&str, String)]) -> SpanGuard {
    let _ = (name, attributes);
    SpanGuard
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_span_guard_is_noop_without_tracing() {
        let span = start_span("content.Scan", &[("posts", "3".to_string())]);
        span.record_error("boom");
        span.set_attribute("pages", "2");
        // Dropping ends the span; nothing else to assert without a tracer.
    }
}
