//! Behaviour test: request metrics record raw status and status class
//! bucket.

use blogflow_otel::Registry;
use blogflow_server::metrics;

/// request metrics record raw status and status class bucket
#[test]
fn request_metrics_record_raw_status_and_status_class_bucket() {
    let reg = Registry::new();
    let m = metrics::register(&reg);

    // A 404 records the raw status on the counter and the "4xx" bucket
    // on the duration histogram.
    m.record("GET", "/posts/{slug}", 404, 0.003);
    // A 200 records "2xx".
    m.record("GET", "/{$}", 200, 0.012);
    // An exotic method collapses to "OTHER"; a 1xx status to "other"
    // (5xx stays 5xx — the class is status/100, not a curated set).
    m.record("PROPFIND", "/static/x", 101, 0.5);

    let out = reg.render();

    // Counter carries the RAW status code.
    assert!(
        out.contains(
            "blogflow_http_requests_total{method=\"GET\",path=\"/posts/{slug}\",status=\"404\"} 1"
        ),
        "{out}"
    );
    assert!(
        out.contains("blogflow_http_requests_total{method=\"GET\",path=\"/{$}\",status=\"200\"} 1")
    );
    assert!(out.contains(
        "blogflow_http_requests_total{method=\"OTHER\",path=\"/static/x\",status=\"101\"} 1"
    ));

    // Duration histogram carries the status CLASS bucket, not the raw code.
    assert!(
        out.contains("blogflow_http_request_duration_seconds_count{method=\"GET\",path=\"/posts/{slug}\",status=\"4xx\"} 1"),
        "{out}"
    );
    assert!(out.contains("blogflow_http_request_duration_seconds_count{method=\"GET\",path=\"/{$}\",status=\"2xx\"} 1"));
    assert!(out.contains("blogflow_http_request_duration_seconds_count{method=\"OTHER\",path=\"/static/x\",status=\"other\"} 1"));

    // The documented bucket edges are present on the duration family.
    for le in [
        "0.0005", "0.001", "0.0025", "0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1",
    ] {
        assert!(
            out.contains(&format!("blogflow_http_request_duration_seconds_bucket{{le=\"{le}\"")) ||
            out.contains(&format!("blogflow_http_request_duration_seconds_bucket{{method=\"GET\",path=\"/posts/{{slug}}\",status=\"4xx\",le=\"{le}\"")),
            "missing bucket edge {le}"
        );
    }

    // In-flight gauge exists and is served.
    assert!(out.contains("blogflow_http_requests_in_flight"));
}
