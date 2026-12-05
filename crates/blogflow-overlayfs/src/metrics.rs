//! Prometheus metrics for the overlay filesystem (port of metrics.go).
//! When no registry is injected on the `OverlayFs`, all instrumentation is
//! a no-op with zero overhead (mirrors Go's `WithMetrics` being optional).

use std::sync::Arc;

use blogflow_otel::{Counter, CounterVec, HistogramVec, Registry};

use crate::error::{ErrorKind, FsError};
use crate::negcache::NegCache;

/// Resolve-duration histogram buckets (Go metrics.go).
pub(crate) const RESOLVE_BUCKETS: [f64; 9] = [
    0.00001, 0.00005, 0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1,
];

/// All Prometheus metrics for the overlay filesystem.
pub(crate) struct OverlayMetrics {
    pub(crate) resolve_duration: HistogramVec,
    pub(crate) layer_hit_total: CounterVec,
    pub(crate) miss_total: Counter,
    pub(crate) neg_cache_hit: Counter,
    // blogflow_overlay_negcache_size is a gauge_fn registered against the
    // NegCache; no handle is kept.
    pub(crate) path_rejected: CounterVec,
}

/// Registers the metric families against `reg`. Returns an error when the
/// families are already registered on that registry (Go returns the
/// `prometheus.Register` error; the hand-rolled registry has no
/// unregister, so the duplicate is detected up front via the exposition
/// output and nothing is registered in that case).
pub(crate) fn new_overlay_metrics(
    reg: &Registry,
    negcache: &Arc<NegCache>,
) -> Result<OverlayMetrics, FsError> {
    const MARKER: &str = "# HELP blogflow_overlay_miss_total ";
    if reg.render().contains(MARKER) {
        return Err(FsError::message(
            ErrorKind::Other,
            "overlayfs: register metric: metric already registered: blogflow_overlay_miss_total",
        ));
    }

    let resolve_duration = reg.histogram(
        "blogflow_overlay_resolve_duration_seconds",
        "Time to resolve a file through the layer stack.",
        &RESOLVE_BUCKETS,
        &["op"],
    );
    let layer_hit_total = reg.counter(
        "blogflow_overlay_layer_hit_total",
        "Number of times each layer served a file.",
        &["layer"],
    );
    let miss_total = reg.counter_simple(
        "blogflow_overlay_miss_total",
        "Files not found in any layer.",
    );
    let neg_cache_hit = reg.counter_simple(
        "blogflow_overlay_negcache_hit_total",
        "Negative cache hits (avoided layer checks).",
    );
    let negcache_for_gauge = Arc::clone(negcache);
    reg.gauge_fn(
        "blogflow_overlay_negcache_size",
        "Current number of entries in the negative cache.",
        move || negcache_for_gauge.len() as f64,
    );
    let path_rejected = reg.counter(
        "blogflow_overlay_path_rejected_total",
        "Path validation rejections.",
        &["reason"],
    );

    Ok(OverlayMetrics {
        resolve_duration,
        layer_hit_total,
        miss_total,
        neg_cache_hit,
        path_rejected,
    })
}
