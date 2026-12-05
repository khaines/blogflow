//! Behaviour tests: webhook HMAC verification and the documented
//! rejection order.

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use blogflow_config::WebhookConfig;
use blogflow_gitops::{sign_payload, verify_signature, IPResolver, WebhookStrategy};
use blogflow_otel::Logger;

const SECRET: &str = "0123456789abcdef0123456789abcdef"; // 32 bytes

fn logger() -> Arc<Logger> {
    Arc::new(Logger::new(blogflow_otel::Level::Error))
}

/// Fixed resolver returning a constant client IP.
struct FixedIp(&'static str);
impl IPResolver for FixedIp {
    fn client_ip(&self, _remote_addr: &str, _headers: &BTreeMap<String, String>) -> String {
        self.0.to_string()
    }
}

/// Counts reload invocations.
#[derive(Default)]
struct Counter(Mutex<u64>);
impl Counter {
    fn reloader(self: &Arc<Self>) -> Arc<dyn Fn() -> Result<(), String> + Send + Sync> {
        let c = Arc::clone(self);
        Arc::new(move || {
            *c.0.lock().unwrap() += 1;
            Ok(())
        })
    }
    fn count(&self) -> u64 {
        *self.0.lock().unwrap()
    }
}

fn strategy(counter: &Arc<Counter>, mutate: impl FnOnce(&mut WebhookConfig)) -> WebhookStrategy {
    let mut cfg = WebhookConfig {
        secret: SECRET.to_string(),
        ..Default::default()
    };
    mutate(&mut cfg);
    WebhookStrategy::new(
        cfg,
        counter.reloader(),
        logger(),
        Arc::new(FixedIp("203.0.113.7")),
    )
    .expect("valid webhook strategy")
}

fn sig_headers(sig: &str) -> BTreeMap<String, String> {
    let mut h = BTreeMap::new();
    if !sig.is_empty() {
        h.insert("x-hub-signature-256".into(), sig.into());
    }
    h
}

/// signature verification accepts valid hmac and rejects malformed headers
#[test]
fn signature_verification_accepts_valid_hmac_and_rejects_malformed_headers() {
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |_| {});
    let payload = b"{\"ref\":\"refs/heads/main\"}";

    // The signer and the verifier agree on a valid HMAC.
    let sig = sign_payload(SECRET.as_bytes(), payload);
    assert!(verify_signature(SECRET.as_bytes(), payload, &sig));
    assert!(!verify_signature(SECRET.as_bytes(), b"tampered", &sig));
    assert!(!verify_signature(b"other-secret", payload, &sig));

    // Malformed headers are refused.
    assert!(!verify_signature(SECRET.as_bytes(), payload, ""));
    assert!(!verify_signature(SECRET.as_bytes(), payload, "md4=abcd"));
    assert!(!verify_signature(SECRET.as_bytes(), payload, "sha256=zz"));
    // 63 hex digits (one short) is malformed.
    assert!(!verify_signature(
        SECRET.as_bytes(),
        payload,
        &format!("sha256={}", "a".repeat(63))
    ));

    // A valid signature through the full pipeline reloads content. The
    // default config allows only the "push" event, so the header rides along.
    let mut h = sig_headers(&sig);
    h.insert("x-github-event".into(), "push".into());
    let resp = w.handle("POST", &h, "203.0.113.7:1234", payload);
    assert_eq!(resp.status, 200);
    assert_eq!(resp.body, "ok");
    assert_eq!(counter.count(), 1);
}

/// webhook pipeline rejects in the documented order
#[test]
fn webhook_pipeline_rejects_in_the_documented_order() {
    // 1. POST only.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |_| {});
    let resp = w.handle("GET", &BTreeMap::new(), "203.0.113.7:1", b"");
    assert_eq!(resp.status, 405);

    // 2. IP allowlist rejects before the signature is even examined.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |c| c.allowed_ips = vec!["10.0.0.0/8".into()]);
    let payload = b"{\"ref\":\"refs/heads/main\"}";
    let sig = sign_payload(SECRET.as_bytes(), payload);
    let resp = w.handle("POST", &sig_headers(&sig), "203.0.113.7:1", payload);
    assert_eq!(resp.status, 403, "disallowed IP must be rejected first");
    assert_eq!(counter.count(), 0);

    // 3. Missing signature is rejected before the body is read (an
    //    oversized body without a signature still yields 401, not 413).
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |_| {});
    let big = vec![b'x'; 2 * 1024 * 1024];
    let resp = w.handle("POST", &BTreeMap::new(), "203.0.113.7:1", &big);
    assert_eq!(resp.status, 401);
    assert_eq!(resp.body.trim(), "missing signature");

    // 4. Body cap: well-formed signature but oversized body → 413.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |_| {});
    let sig = sign_payload(SECRET.as_bytes(), &big);
    let resp = w.handle("POST", &sig_headers(&sig), "203.0.113.7:1", &big);
    assert_eq!(resp.status, 413);

    // 5. HMAC verified before event/branch filtering: wrong secret → 401
    //    even when the event header would be allowed.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |c| {
        c.allowed_events = vec!["push".into()];
    });
    let bad_sig = sign_payload(b"wrong-secret-0123456789abcdef0123", payload);
    let mut h = sig_headers(&bad_sig);
    h.insert("x-github-event".into(), "push".into());
    let resp = w.handle("POST", &h, "203.0.113.7:1", payload);
    assert_eq!(resp.status, 401);

    // 6. Event allowlist (after signature): missing or foreign event → 403.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |c| {
        c.allowed_events = vec!["push".into()];
    });
    let sig = sign_payload(SECRET.as_bytes(), payload);
    let resp = w.handle("POST", &sig_headers(&sig), "203.0.113.7:1", payload);
    assert_eq!(resp.status, 403, "missing event header with active filter");
    let mut h = sig_headers(&sig);
    h.insert("x-github-event".into(), "ping".into());
    let resp = w.handle("POST", &h, "203.0.113.7:1", payload);
    assert_eq!(resp.status, 403);

    // 7. Branch filter: non-matching ref → 202 + skip header, no reload.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |c| {
        c.branch_filter = "main".into();
    });
    let other = b"{\"ref\":\"refs/heads/dev\"}";
    let sig = sign_payload(SECRET.as_bytes(), other);
    let mut h = sig_headers(&sig);
    h.insert("x-github-event".into(), "push".into());
    let resp = w.handle("POST", &h, "203.0.113.7:1", other);
    assert_eq!(resp.status, 202);
    assert!(resp
        .headers
        .iter()
        .any(|(k, v)| k == "X-Blogflow-Branch-Skipped" && v == "refs/heads/dev"));
    assert_eq!(counter.count(), 0, "skipped branch must not reload");

    // 8. Rate limit: the verified budget is separate from the failures
    //    budget; exhausting it yields 429 without reloading again.
    let counter = Arc::new(Counter::default());
    let w = strategy(&counter, |c| {
        c.branch_filter = "main".into();
        c.rate_limit = 1;
    });
    let payload = b"{\"ref\":\"refs/heads/main\"}";
    let sig = sign_payload(SECRET.as_bytes(), payload);
    let mut h = sig_headers(&sig);
    h.insert("x-github-event".into(), "push".into());
    let first = w.handle("POST", &h, "203.0.113.7:1", payload);
    assert_eq!(first.status, 200);
    let second = w.handle("POST", &h, "203.0.113.7:1", payload);
    assert_eq!(second.status, 429);
    assert_eq!(counter.count(), 1, "rate-limited delivery must not reload");

    // 9. Reload failure → 500.
    let w = WebhookStrategy::new(
        WebhookConfig {
            secret: SECRET.to_string(),
            ..Default::default()
        },
        Arc::new(|| Err("disk on fire".to_string())),
        logger(),
        Arc::new(FixedIp("203.0.113.7")),
    )
    .expect("strategy");
    let sig = sign_payload(SECRET.as_bytes(), payload);
    let mut h = sig_headers(&sig);
    h.insert("x-github-event".into(), "push".into());
    let resp = w.handle("POST", &h, "203.0.113.7:1", payload);
    assert_eq!(resp.status, 500);
}
