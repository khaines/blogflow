//! Observability infrastructure for BlogFlow.
//!
//! This crate mirrors the observability surface of the Go engine's
//! `internal/otel` package plus the hand-rolled Prometheus registry that
//! replaces `prometheus/client_golang`:
//!
//! - [`registry`]: a hand-rolled Prometheus-style metrics registry with a
//!   text-exposition encoder reproducing the names, bucket edges, label sets
//!   and HELP/TYPE lines of the Go implementation.
//! - [`log`]: a `slog.NewTextHandler`-style `key=value` text logger on
//!   stderr, with optional `trace_id`/`span_id` injection when OTel tracing
//!   is active.
//! - [`go_metrics`]: the synthesized `go_*` / `process_open_fds` series that
//!   `examples/grafana/` dashboards query.
//! - [`init`]: OTel initialization (opt-in via `OTEL_*` env vars).

pub mod go_metrics;
pub mod init;
pub mod log;
pub mod registry;
pub mod spans;

pub use log::{Field, Level, Logger};
pub use registry::{
    Counter, CounterVec, Gauge, GaugeFn, Histogram, HistogramVec, Labels, Registry,
};
