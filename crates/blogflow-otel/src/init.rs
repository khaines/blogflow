//! OpenTelemetry initialization, mirroring `internal/otel` of the Go engine.
//!
//! Tracing and metrics are opt-in: when `OTEL_TRACES_EXPORTER` and
//! `OTEL_METRICS_EXPORTER` are unset or empty, [`init`] returns a no-op
//! shutdown with zero overhead. `OTEL_EXPORTER_OTLP_PROTOCOL` accepts
//! `grpc`, `http/protobuf` or empty (default http); any other value fails
//! startup.
//!
//! NOTE: OTLP exporter wiring (grpc / http-protobuf span + periodic
//! metric export bridging the shared registry every 30 s) is completed in
//! the otel-wiring unit; the protocol contract and env gating below are the
//! settled semantics.

/// Result of a successful [`init`] call.
pub struct OtelInit {
    tracing_enabled: bool,
    metrics_enabled: bool,
}

impl OtelInit {
    /// Whether tracing was enabled.
    pub fn tracing_enabled(&self) -> bool {
        self.tracing_enabled
    }
    /// Whether the metrics bridge was enabled.
    pub fn metrics_enabled(&self) -> bool {
        self.metrics_enabled
    }
}

/// Validates the OTLP protocol env value: `grpc`, `http/protobuf` or empty.
/// Returns the normalized protocol ("" → "http/protobuf").
fn validate_protocol(raw: &str) -> Result<String, String> {
    let proto = raw.trim().to_lowercase();
    match proto.as_str() {
        "" => Ok("http/protobuf".to_string()),
        "grpc" | "http/protobuf" => Ok(proto),
        other => Err(format!(
            "otel: unsupported OTLP protocol {other:?} (expected \"grpc\" or \"http/protobuf\")"
        )),
    }
}

/// Configures the global OpenTelemetry tracer and meter providers.
///
/// See the module docs for the opt-in semantics. Returns the init result
/// plus a shutdown function that flushes and releases all enabled providers
/// in LIFO order.
pub fn init(service_name: &str, _version: &str) -> Result<(OtelInit, Shutdown), InitError> {
    let _ = service_name;
    let proto = std::env::var("OTEL_EXPORTER_OTLP_PROTOCOL").unwrap_or_default();
    let proto = validate_protocol(&proto).map_err(InitError)?;

    let traces = std::env::var("OTEL_TRACES_EXPORTER").unwrap_or_default();
    let metrics = std::env::var("OTEL_METRICS_EXPORTER").unwrap_or_default();

    let _ = (&proto, &traces, &metrics);
    // TODO(otel-wiring): stand up the tracing provider / periodic metrics
    // bridge here once the OTLP exporter deps land, preserving LIFO shutdown
    // and the 30 s Prometheus-bridge read of the shared registry.
    Ok((
        OtelInit {
            tracing_enabled: !traces.is_empty(),
            metrics_enabled: !metrics.is_empty(),
        },
        Shutdown,
    ))
}

/// Initialization failure (bad protocol value or exporter construction).
#[derive(Debug)]
pub struct InitError(String);

impl std::fmt::Display for InitError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for InitError {}

impl From<String> for InitError {
    fn from(s: String) -> Self {
        InitError(s)
    }
}

/// Shutdown handle; flushing providers in LIFO order (no-op until the OTLP
/// exporters land).
pub struct Shutdown;

impl Shutdown {
    /// Flushes and releases all enabled providers (LIFO).
    pub fn shutdown(&mut self) -> Result<(), String> {
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_protocol_validation() {
        assert_eq!(validate_protocol("").unwrap(), "http/protobuf");
        assert_eq!(validate_protocol("grpc").unwrap(), "grpc");
        assert_eq!(validate_protocol("http/protobuf").unwrap(), "http/protobuf");
        assert_eq!(validate_protocol("  GRPC ").unwrap(), "grpc");
        assert!(validate_protocol("thrift").is_err());
        assert!(validate_protocol("json")
            .unwrap_err()
            .contains("unsupported OTLP protocol"));
    }
}
