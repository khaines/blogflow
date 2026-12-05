//! Behaviour test: the webhook strategy requires an IP resolver.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_config::{SyncConfig, WebhookConfig};
use blogflow_gitops::{new_strategy, IPResolver};
use blogflow_otel::Logger;

struct FixedIp;
impl IPResolver for FixedIp {
    fn client_ip(&self, _remote_addr: &str, _headers: &BTreeMap<String, String>) -> String {
        "203.0.113.7".to_string()
    }
}

fn reloader() -> Arc<dyn Fn() -> Result<(), String> + Send + Sync> {
    Arc::new(|| Ok(()))
}

fn logger() -> Arc<Logger> {
    Arc::new(Logger::new(blogflow_otel::Level::Error))
}

/// webhook strategy requires an ip resolver
#[test]
fn webhook_strategy_requires_an_ip_resolver() {
    // Webhook without a resolver is refused — blind X-Forwarded-For trust
    // is a SSRF vector, so there is no fallback.
    let cfg = SyncConfig {
        strategy: "webhook".into(),
        webhook: WebhookConfig {
            secret: "0123456789abcdef0123456789abcdef".to_string(),
            ..Default::default()
        },
        ..Default::default()
    };
    let err = match new_strategy(&cfg, reloader(), logger(), None) {
        Ok(_) => panic!("webhook strategy must require an IP resolver"),
        Err(e) => e,
    };
    assert!(err.message.contains("requires an IP resolver"), "{err}");

    // With a resolver it constructs and reports its name.
    let s = new_strategy(&cfg, reloader(), logger(), Some(Arc::new(FixedIp)))
        .expect("webhook strategy with resolver");
    assert_eq!(s.name(), "webhook");

    // Unknown strategies are refused.
    let cfg = SyncConfig {
        strategy: "carrier-pigeon".into(),
        ..Default::default()
    };
    let err = match new_strategy(&cfg, reloader(), logger(), None) {
        Ok(_) => panic!("unknown strategy must be refused"),
        Err(e) => e,
    };
    assert!(err.message.contains("unknown sync strategy"), "{err}");

    // The other strategies do not need a resolver.
    for name in ["watch", "sidecar"] {
        let cfg = SyncConfig {
            strategy: name.into(),
            ..Default::default()
        };
        let s = new_strategy(&cfg, reloader(), logger(), None).expect("strategy without resolver");
        assert_eq!(s.name(), name);
    }

    // Poll without a resolver constructs too (interval is validated).
    let cfg = SyncConfig {
        strategy: "poll".into(),
        poll_interval: "5m".into(),
        ..Default::default()
    };
    let s = new_strategy(&cfg, reloader(), logger(), None).expect("poll strategy");
    assert_eq!(s.name(), "poll");

    // A sub-30s poll interval is refused.
    let cfg = SyncConfig {
        strategy: "poll".into(),
        poll_interval: "5s".into(),
        ..Default::default()
    };
    let err = match new_strategy(&cfg, reloader(), logger(), None) {
        Ok(_) => panic!("short poll interval must be refused"),
        Err(e) => e,
    };
    assert!(
        err.message.contains("poll interval must be >= 30s"),
        "{err}"
    );
}
