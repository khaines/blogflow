//! Synthesized `go_*` and `process_open_fds` metric families.
//!
//! The Go binary exposed Go-runtime series via the prometheus client's
//! runtime collector; `examples/grafana/` queries `go_goroutines`,
//! `go_memstats_alloc_bytes`, `go_gc_duration_seconds` and
//! `process_open_fds`. The Rust engine synthesizes exactly those series
//! (plus the enumerated `go_threads` and `go_gc_duration_seconds_*` names)
//! with the same names, label sets and shapes, sourced from a small procfs
//! reader on Linux and zero values elsewhere. Families nothing reads
//! (`go_memstats` gc/sys/mallocs/stacks, `go_sched_*`,
//! `process_cpu_seconds_total`, `process_start_time_seconds`, `go_info`)
//! are intentionally not synthesized.

use crate::registry::{CustomSample, Labels, Registry};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;

/// Tracks the live tokio task count so `go_goroutines` reflects it.
#[derive(Default)]
pub struct TaskCounter {
    live: AtomicUsize,
}

impl TaskCounter {
    /// Creates a zeroed counter.
    pub fn new() -> Self {
        Self::default()
    }
    /// Records the start of a tracked long-lived task.
    pub fn track(&self) -> Guard<'_> {
        self.live.fetch_add(1, Ordering::Relaxed);
        Guard(&self.live)
    }
    /// Current live tracked-task count.
    pub fn get(&self) -> usize {
        self.live.load(Ordering::Relaxed)
    }
}

/// RAII guard returned by [`TaskCounter::track`].
pub struct Guard<'a>(&'a AtomicUsize);

impl Drop for Guard<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::Relaxed);
    }
}

/// Reads the process RSS in bytes from procfs (`/proc/self/statm`), or
/// `None` on platforms without procfs.
pub fn process_rss_bytes() -> Option<u64> {
    let statm = std::fs::read_to_string("/proc/self/statm").ok()?;
    let mut fields = statm.split_whitespace();
    let _size = fields.next()?; // total program size (pages)
    let resident = fields.next()?; // resident set size (pages)
    let pages: u64 = resident.parse().ok()?;
    Some(pages.saturating_mul(4096))
}

/// Reads the OS thread count from procfs (`/proc/self/status`), or `None`.
pub fn os_thread_count() -> Option<u64> {
    let status = std::fs::read_to_string("/proc/self/status").ok()?;
    for line in status.lines() {
        if let Some(rest) = line.strip_prefix("Threads:") {
            return rest.trim().parse().ok();
        }
    }
    None
}

/// Counts open file descriptors via procfs, or `None` elsewhere.
pub fn open_fd_count() -> Option<usize> {
    std::fs::read_dir("/proc/self/fd").map(|rd| rd.count()).ok()
}

/// The bucket edges used for the synthesized `go_gc_duration_seconds` `le`
/// labels — the same blog-tuned edges as the HTTP duration histogram.
pub const GC_BUCKET_EDGES: [f64; 11] = [
    0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0,
];

/// Formats a float the way the registry exposition does (re-exported so the
/// gc family's `le` labels match sample formatting exactly).
pub fn format_value(v: f64) -> String {
    crate::registry::format_f64_go_public(v)
}

/// Registers the synthesized runtime families on `reg`.
///
/// - `go_goroutines`: live tracked tokio task count.
/// - `go_threads`: OS thread count from procfs.
/// - `go_memstats_alloc_bytes`: process resident memory from procfs.
/// - `go_gc_duration_seconds`: summary-shaped family carrying a
///   `quantile="0.95"` sample plus `le` bucket labels on the shared
///   blog-tuned bucket edges (all zeros — synthesized).
/// - `go_gc_duration_seconds_count` / `go_gc_duration_seconds_sum`: zeros.
/// - `process_open_fds`: open file descriptors from procfs.
pub fn register(reg: &Registry, tasks: Arc<TaskCounter>) {
    reg.gauge_fn(
        "go_goroutines",
        "Number of goroutines that currently exist.",
        move || tasks.get() as f64,
    );

    reg.gauge_fn("go_threads", "Number of OS threads created.", || {
        os_thread_count().unwrap_or(0) as f64
    });

    reg.gauge_fn(
        "go_memstats_alloc_bytes",
        "Number of bytes allocated and still in use.",
        || process_rss_bytes().unwrap_or(0) as f64,
    );

    let bounds: Vec<String> = GC_BUCKET_EDGES.iter().map(|b| format_value(*b)).collect();
    reg.register_custom(
        "go_gc_duration_seconds",
        "A summary of the pause duration of garbage collection cycles.",
        "summary",
        move || {
            let mut out = Vec::with_capacity(bounds.len() + 1);
            let mut q = Labels::new();
            q.insert("quantile".to_string(), "0.95".to_string());
            out.push(CustomSample {
                name: None,
                labels: q,
                value: 0.0,
            });
            for le in &bounds {
                let mut l = Labels::new();
                l.insert("le".to_string(), le.clone());
                out.push(CustomSample {
                    name: Some("go_gc_duration_seconds_bucket".to_string()),
                    labels: l,
                    value: 0.0,
                });
            }
            out
        },
    );

    reg.gauge_fn(
        "go_gc_duration_seconds_count",
        "Count of garbage collections completed.",
        || 0.0,
    );
    reg.gauge_fn(
        "go_gc_duration_seconds_sum",
        "Sum of garbage collection pause durations.",
        || 0.0,
    );

    reg.gauge_fn(
        "process_open_fds",
        "Number of open file descriptors.",
        || open_fd_count().unwrap_or(0) as f64,
    );
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_register_emits_expected_families() {
        let reg = Registry::new();
        let tasks = Arc::new(TaskCounter::new());
        register(&reg, Arc::clone(&tasks));
        let out = reg.render();
        for name in [
            "go_goroutines",
            "go_threads",
            "go_memstats_alloc_bytes",
            "go_gc_duration_seconds",
            "go_gc_duration_seconds_count",
            "go_gc_duration_seconds_sum",
            "process_open_fds",
        ] {
            assert!(
                out.contains(&format!("# TYPE {} ", name)),
                "missing family {name} in:\n{out}"
            );
        }
        let g = tasks.track();
        let out = reg.render();
        assert!(
            out.contains("go_goroutines 1\n"),
            "goroutine count tracked:\n{out}"
        );
        assert!(
            out.contains("go_gc_duration_seconds{quantile=\"0.95\"} 0\n"),
            "{out}"
        );
        assert!(
            out.contains("go_gc_duration_seconds_bucket{le=\"1\"} 0\n"),
            "{out}"
        );
        drop(g);
    }
}
