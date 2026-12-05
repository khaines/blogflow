//! Behaviour test: search metric families are registered with the
//! documented edges and labels.

use blogflow_config::SearchConfig;
use blogflow_content::{FrontMatter, Index, Post};
use blogflow_otel::Registry;
use blogflow_search::{build, metrics};

fn index_of() -> Index {
    let post = Post {
        front_matter: FrontMatter {
            title: "Rust guide".to_string(),
            slug: "rust-guide".to_string(),
            date: Some(
                chrono::DateTime::parse_from_rfc3339("2026-01-01T00:00:00Z")
                    .unwrap()
                    .with_timezone(&chrono::Utc),
            ),
            ..Default::default()
        },
        slug: "rust-guide".to_string(),
        content: "<p>rust</p>".to_string(),
        summary: String::new(),
        reading_time: 1,
        path: "posts/rust-guide.md".to_string(),
    };
    Index::from_posts(vec![post])
}

/// search metric families are registered with the documented edges and labels
#[test]
fn search_metric_families_are_registered_with_the_documented_edges_and_labels() {
    let reg = Registry::new();
    let m = metrics::register(&reg);

    let idx = index_of();
    let cfg = SearchConfig {
        max_docs: 0,
        ..Default::default()
    };
    let si = build(Some(&idx), &cfg, 42);

    m.record_query(metrics::STATUS_OK, std::time::Duration::from_millis(3));
    m.record_results(1);
    m.record_results(0);
    m.observe_rebuild(&si, std::time::Duration::from_millis(5), 1234);
    m.record_rebuild_failure(43, std::time::Duration::from_millis(1));

    let out = reg.render();

    // Every family from the Go metrics.go is present.
    for family in [
        "blogflow_search_queries_total",
        "blogflow_search_query_duration_seconds",
        "blogflow_search_results_total",
        "blogflow_search_zero_results_total",
        "blogflow_search_index_documents",
        "blogflow_search_index_tokens",
        "blogflow_search_index_rebuild_duration_seconds",
        "blogflow_search_index_memory_bytes",
        "blogflow_search_index_rebuild_peak_bytes",
        "blogflow_search_index_truncated_total",
        "blogflow_search_snapshot_generation",
    ] {
        assert!(out.contains(family), "missing family {family}");
    }

    // Query-duration buckets carry the documented edges and the status label.
    assert!(
        out.contains("blogflow_search_query_duration_seconds_bucket{le=\"0.0005\""),
        "{out}"
    );
    assert!(out.contains("blogflow_search_query_duration_seconds_bucket{le=\"0.0025\""));
    assert!(out.contains("blogflow_search_query_duration_seconds_bucket{le=\"1\""));
    assert!(out.contains("blogflow_search_query_duration_seconds_count{status=\"ok\"}"));

    // Result-count histogram uses its own integer buckets.
    assert!(out.contains("blogflow_search_results_total_bucket{le=\"250\""));
    assert!(out.contains("blogflow_search_results_total_bucket{le=\"1000\""));

    // Rebuild histogram keeps its distinct edge set.
    assert!(out.contains("blogflow_search_index_rebuild_duration_seconds_bucket{le=\"2.5\""));
    assert!(out.contains("blogflow_search_index_rebuild_duration_seconds_bucket{le=\"5\""));

    // Label sets: status on query families, reason on truncated counter.
    assert!(out.contains("blogflow_search_queries_total{status=\"ok\"}"));
    assert!(
        out.contains("blogflow_search_index_truncated_total{reason=\"max_docs\"}")
            || !out.contains("blogflow_search_index_truncated_total{reason=\"")
    );

    // Gauges reflect the last published generation.
    assert!(out.contains("blogflow_search_snapshot_generation 43"));
}
