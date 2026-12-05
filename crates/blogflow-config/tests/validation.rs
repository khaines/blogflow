//! Config validation range tests (port of the Go
//! `internal/config` validation suite).

use blogflow_config::{default_config, validate};

/// out of range webhook secret and poll interval are rejected
/// Validation rejects a webhook secret shorter than 32 bytes and a poll
/// interval under 30 seconds (and the other documented ranges).
#[test]
fn out_of_range_webhook_secret_and_poll_interval_are_rejected() {
    // Webhook strategy with a too-short secret.
    let mut cfg = default_config();
    cfg.sync.strategy = "webhook".into();
    cfg.sync.webhook.secret = "too-short".into(); // < 32 bytes
    let err = validate(&cfg).unwrap_err();
    assert!(
        err.errors.iter().any(|e| e.field == "sync.webhook.secret"),
        "{err}"
    );

    // A 32-byte secret is accepted.
    cfg.sync.webhook.secret = "a".repeat(32);
    assert!(validate(&cfg).is_ok());

    // Poll strategy with an interval under 30s.
    let mut cfg = default_config();
    cfg.sync.strategy = "poll".into();
    cfg.sync.poll_interval = "10s".into();
    let err = validate(&cfg).unwrap_err();
    assert!(
        err.errors
            .iter()
            .any(|e| e.field == "sync.poll_interval" && e.message.contains(">= 30s")),
        "{err}"
    );

    // Poll strategy without any interval.
    let mut cfg = default_config();
    cfg.sync.strategy = "poll".into();
    let err = validate(&cfg).unwrap_err();
    assert!(
        err.errors.iter().any(|e| e.field == "sync.poll_interval"),
        "{err}"
    );

    // 30s poll interval is accepted.
    let mut cfg = default_config();
    cfg.sync.strategy = "poll".into();
    cfg.sync.poll_interval = "30s".into();
    assert!(validate(&cfg).is_ok());

    // A few other documented ranges still hold.
    let mut cfg = default_config();
    cfg.server.port = 0;
    cfg.content.posts_per_page = 0;
    cfg.cache.ttl = std::time::Duration::from_secs(25 * 3600);
    cfg.search.max_index_bytes = 1024;
    let err = validate(&cfg).unwrap_err();
    for f in [
        "server.port",
        "content.posts_per_page",
        "cache.ttl",
        "search.max_index_bytes",
    ] {
        assert!(
            err.errors.iter().any(|e| e.field == f),
            "missing {f}: {err}"
        );
    }
}
