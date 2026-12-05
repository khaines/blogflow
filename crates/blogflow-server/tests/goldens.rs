//! Behaviour tests: the /feed.xml, /sitemap.xml and /metrics golden
//! fixtures. Goldens live in `tests/goldens/` and are regenerated with
//! `UPDATE_GOLDENS=1 cargo test -p blogflow-server`.

use std::sync::Arc;

use blogflow_config::default_config;
use blogflow_content::{FrontMatter, Index, Post};
use blogflow_otel::{go_metrics, Registry};
use blogflow_server::{feed, metrics};

fn golden_dir() -> std::path::PathBuf {
    std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/goldens")
}

/// Compares `actual` against the named golden, updating it when
/// UPDATE_GOLDENS=1 is set.
fn assert_golden(name: &str, actual: &str) {
    let path = golden_dir().join(name);
    if std::env::var("UPDATE_GOLDENS").is_ok() {
        std::fs::create_dir_all(golden_dir()).ok();
        std::fs::write(&path, actual).expect("write golden");
        return;
    }
    let expected = std::fs::read_to_string(&path).unwrap_or_else(|_| {
        panic!("golden {name} missing — run UPDATE_GOLDENS=1 cargo test -p blogflow-server")
    });
    assert_eq!(actual, expected, "golden {name} mismatch");
}

fn post(slug: &str, title: &str, summary: &str, day: u32) -> Post {
    Post {
        front_matter: FrontMatter {
            title: title.to_string(),
            slug: slug.to_string(),
            date: Some(
                chrono::DateTime::parse_from_rfc3339(&format!("2026-03-{day:02}T00:00:00Z"))
                    .unwrap()
                    .with_timezone(&chrono::Utc),
            ),
            tags: vec!["go".to_string()],
            ..Default::default()
        },
        slug: slug.to_string(),
        content: format!("<p>{summary}</p>"),
        summary: summary.to_string(),
        reading_time: 1,
        path: format!("posts/{slug}.md"),
    }
}

fn test_index() -> Index {
    // Posts in scanner order (date descending).
    Index::from_posts(vec![
        post("second-post", "Second Post", "The second post.", 22),
        post("first-post", "First Post", "The first post.", 21),
    ])
}

/// feed xml matches the golden fixture
#[test]
fn feed_xml_matches_the_golden_fixture() {
    let mut cfg = default_config();
    cfg.site.base_url = "https://example.com".into();
    cfg.site.title = "BlogFlow".into();
    cfg.site.author.name = "BlogFlow Author".into();
    cfg.feed.enabled = true;
    cfg.feed.type_ = "atom".into();
    cfg.feed.items = 20;

    let idx = test_index();
    let (content_type, body) = feed::build_feed(&cfg, &idx.posts);
    assert_eq!(content_type, "application/atom+xml; charset=utf-8");
    let last_mod = idx.posts.first().and_then(|p| p.front_matter.date);
    let rendered = feed::write_xml_cached(&content_type, &body, last_mod.as_ref(), None, None);
    assert_eq!(rendered.status, 200);
    assert_golden("feed.xml", &String::from_utf8_lossy(&rendered.body));
}

/// sitemap xml matches the golden fixture
#[test]
fn sitemap_xml_matches_the_golden_fixture() {
    let mut cfg = default_config();
    cfg.site.base_url = "https://example.com".into();

    let idx = test_index();
    let (content_type, body, _last_mod) = feed::build_sitemap(&cfg, &idx);
    assert_eq!(content_type, "application/xml; charset=utf-8");
    let rendered = feed::write_xml_cached(&content_type, &body, None, None, None);
    assert_eq!(rendered.status, 200);
    assert_golden("sitemap.xml", &String::from_utf8_lossy(&rendered.body));
}

/// metrics exposition keeps metric names buckets and labels and includes synthesized go series
#[test]
fn metrics_exposition_keeps_metric_names_buckets_and_labels_and_includes_synthesized_go_series() {
    let reg = Registry::new();
    // Synthesized go_* series (the Grafana dashboard's Go panels).
    go_metrics::register(&reg, Arc::new(go_metrics::TaskCounter::new()));
    // HTTP request families.
    let http = metrics::register(&reg);
    http.record("GET", "/{$}", 200, 0.001);

    let out = reg.render();

    // Drop volatile lines (runtime-dependent values and timing sums) so
    // the golden covers names, bucket edges and label sets only.
    let volatile = [
        "go_goroutines",
        "go_threads",
        "go_memstats_alloc_bytes",
        "process_open_fds",
    ];
    let stable: String = out
        .lines()
        .filter(|line| {
            !volatile.iter().any(|v| line.starts_with(v))
                && !line.ends_with("_sum")
                && !line.contains("_sum{")
        })
        .map(|mut l| {
            // Histogram bucket/sum counts of the recorded request are
            // timing-sensitive in the sum only; counts are stable.
            let _ = &mut l;
            l.to_string()
        })
        .collect::<Vec<_>>()
        .join("\n");

    // The synthesized go series and the untouched HTTP families are all
    // present with their documented shapes.
    assert!(
        stable.contains("go_gc_duration_seconds{quantile=\"0.95\"}"),
        "{stable}"
    );
    assert!(stable
        .contains("blogflow_http_requests_total{method=\"GET\",path=\"/{$}\",status=\"200\"} 1"));
    assert!(stable.contains("blogflow_http_request_duration_seconds_bucket{le=\"0.0005\""));
    assert!(stable.contains("blogflow_http_requests_in_flight"));

    assert_golden("metrics.txt", &format!("{stable}\n"));
}
