//! Prometheus metrics for search (port of `internal/search/metrics.go`).
//! Histogram bucket edges and label sets match the Go implementation
//! exactly.

use std::sync::Arc;

use blogflow_otel::{Counter, CounterVec, Gauge, Histogram, HistogramVec, Registry};

use crate::index::SearchIndex;

/// Search latency buckets (p50 ≤ 10 ms / p95 ≤ 50 ms / p99 ≤ 150 ms target).
pub const SEARCH_BUCKETS: [f64; 11] = [
    0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0,
];

/// Result-count buckets.
pub const RESULT_COUNT_BUCKETS: [f64; 11] = [
    0.0, 1.0, 2.0, 5.0, 10.0, 20.0, 50.0, 100.0, 250.0, 500.0, 1000.0,
];

/// Rebuild-duration buckets.
pub const REBUILD_BUCKETS: [f64; 11] = [
    0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0,
];

/// Query outcome statuses used as metric labels.
pub const STATUS_OK: &str = "ok";
pub const STATUS_INVALID: &str = "invalid";
pub const STATUS_ERROR: &str = "error";

/// All Prometheus metric families for search, registered against a
/// caller-supplied [`Registry`].
pub struct SearchMetrics {
    queries_total: CounterVec,
    query_duration: HistogramVec,
    results_total: Histogram,
    zero_results_total: Counter,
    index_documents: Gauge,
    index_tokens: Gauge,
    index_rebuild_duration: HistogramVec,
    index_memory_bytes: Gauge,
    index_rebuild_peak_bytes: Gauge,
    index_truncated_total: CounterVec,
    snapshot_generation: Gauge,
}

/// Registers the search metric families against `reg`.
pub fn register(reg: &Registry) -> Arc<SearchMetrics> {
    let queries_total = reg.counter(
        "blogflow_search_queries_total",
        "Total search requests handled, by outcome status (ok, invalid, error).",
        &["status"],
    );
    let query_duration = reg.histogram(
        "blogflow_search_query_duration_seconds",
        "End-to-end search handler latency in seconds, by status.",
        &SEARCH_BUCKETS,
        &["status"],
    );
    let results_total = reg
        .histogram(
            "blogflow_search_results_total",
            "Distribution of result counts per successful query.",
            &RESULT_COUNT_BUCKETS,
            &[],
        )
        .with_label_values(&[]);
    let zero_results_total = reg.counter_simple(
        "blogflow_search_zero_results_total",
        "Count of valid queries returning zero results.",
    );
    let index_documents = reg.gauge_simple(
        "blogflow_search_index_documents",
        "Number of posts in the active search index.",
    );
    let index_tokens = reg.gauge_simple(
        "blogflow_search_index_tokens",
        "Number of indexed token occurrences in the active search index.",
    );
    let index_rebuild_duration = reg.histogram(
        "blogflow_search_index_rebuild_duration_seconds",
        "Search index rebuild duration during content scans, by status.",
        &REBUILD_BUCKETS,
        &["status"],
    );
    let index_memory_bytes = reg.gauge_simple(
        "blogflow_search_index_memory_bytes",
        "Active logical index byte estimate (distinct from actual heap).",
    );
    let index_rebuild_peak_bytes = reg.gauge_simple(
        "blogflow_search_index_rebuild_peak_bytes",
        "Peak logical bytes observed during the latest rebuild.",
    );
    let index_truncated_total = reg.counter(
        "blogflow_search_index_truncated_total",
        "Count of rebuilds that published a truncated index, by reason.",
        &["reason"],
    );
    let snapshot_generation = reg.gauge_simple(
        "blogflow_search_snapshot_generation",
        "Current published snapshot generation.",
    );
    Arc::new(SearchMetrics {
        queries_total,
        query_duration,
        results_total,
        zero_results_total,
        index_documents,
        index_tokens,
        index_rebuild_duration,
        index_memory_bytes,
        index_rebuild_peak_bytes,
        index_truncated_total,
        snapshot_generation,
    })
}

impl SearchMetrics {
    /// Records a completed search request's outcome and latency.
    pub fn record_query(&self, status: &str, d: std::time::Duration) {
        self.queries_total
            .with_label_values(&[("status", status)])
            .inc();
        self.query_duration
            .with_label_values(&[("status", status)])
            .observe(d.as_secs_f64());
    }

    /// Records the result-count distribution for a successful query and
    /// increments the zero-result counter when appropriate.
    pub fn record_results(&self, count: usize) {
        self.results_total.observe(count as f64);
        if count == 0 {
            self.zero_results_total.inc();
        }
    }

    /// Publishes gauges and the rebuild histogram for a successful index
    /// build. `peak_bytes` is the peak logical estimate while both the old
    /// and new generations were live.
    pub fn observe_rebuild(&self, si: &SearchIndex, d: std::time::Duration, peak_bytes: i64) {
        self.index_rebuild_duration
            .with_label_values(&[("status", STATUS_OK)])
            .observe(d.as_secs_f64());
        self.index_documents.set(si.doc_count() as f64);
        self.index_tokens.set(si.token_count() as f64);
        self.index_memory_bytes.set(si.logical_bytes() as f64);
        self.index_rebuild_peak_bytes.set(peak_bytes as f64);
        self.snapshot_generation.set(si.generation() as f64);
        if si.truncated() {
            self.index_truncated_total
                .with_label_values(&[("reason", si.truncation_reason().as_str())])
                .inc();
        }
    }

    /// Records a failed search index build for a generation, zeroing the
    /// active-index gauges so dashboards reflect that no search index is
    /// currently published.
    pub fn record_rebuild_failure(&self, gen: u64, d: std::time::Duration) {
        self.index_rebuild_duration
            .with_label_values(&[("status", STATUS_ERROR)])
            .observe(d.as_secs_f64());
        self.index_documents.set(0.0);
        self.index_tokens.set(0.0);
        self.index_memory_bytes.set(0.0);
        self.index_rebuild_peak_bytes.set(0.0);
        self.snapshot_generation.set(gen as f64);
    }
}
