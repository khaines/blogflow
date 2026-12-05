//! Webhook sync strategy (port of `internal/gitops/webhook.go`):
//! HMAC-SHA256 signature verification, IP allowlist, body cap, event and
//! branch filters, and separate per-IP rate budgets for unauthenticated
//! rejections vs verified deliveries.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_config::WebhookConfig;
use blogflow_otel::{CounterVec, Logger, Registry};
use hmac::{Hmac, Mac};
use sha2::Sha256;

use crate::error::GitopsError;
use crate::ratelimiter::RateLimiter;
use crate::sync::{ContentReloader, Strategy};

/// Default webhook payload cap (Go `defaultMaxPayloadSize`): 1 MB.
pub const DEFAULT_MAX_PAYLOAD_SIZE: i64 = 1 << 20;

/// Extracts the client IP from an HTTP request. Implemented by the server
/// crate's trusted-proxy resolver; mandatory for the webhook strategy.
pub trait IPResolver: Send + Sync {
    /// Returns the client IP for a request with the given remote address
    /// and (lower-cased-name) header map.
    fn client_ip(&self, remote_addr: &str, headers: &BTreeMap<String, String>) -> String;
}

/// The webhook response (status, body, extra headers).
#[derive(Debug, Clone)]
pub struct WebhookResponse {
    /// HTTP status code.
    pub status: u16,
    /// Response body text.
    pub body: String,
    /// Extra response headers (e.g. `X-Blogflow-Branch-Skipped`).
    pub headers: Vec<(String, String)>,
}

/// Webhook outcomes (Go `webhook_metrics.go`).
pub const OUTCOMES: [&str; 12] = [
    "ok",
    "forbidden_ip",
    "missing_signature",
    "invalid_signature",
    "body_too_large",
    "body_read_error",
    "failure_budget_exceeded",
    "verified_budget_exceeded",
    "event_rejected",
    "invalid_payload",
    "branch_skipped",
    "reload_failed",
];

/// Listens for HTTP webhook callbacks to trigger content reload.
pub struct WebhookStrategy {
    config: WebhookConfig,
    reloader: ContentReloader,
    logger: Arc<Logger>,
    ip_resolver: Arc<dyn IPResolver>,
    webhook_requests_total: CounterVec,
    failures: Option<RateLimiter>,
    verified: Option<RateLimiter>,
}

impl WebhookStrategy {
    /// Upcast hook (see [`crate::sync::Strategy::as_any`]).
    pub fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    /// Creates a webhook strategy. Path must be non-empty and start with
    /// "/". Secret must be at least 32 bytes and is env-only. The IP
    /// resolver is mandatory — no fallback to blind X-Forwarded-For trust.
    pub fn new(
        config: WebhookConfig,
        reloader: ContentReloader,
        logger: Arc<Logger>,
        ip_resolver: Arc<dyn IPResolver>,
    ) -> Result<WebhookStrategy, GitopsError> {
        Self::new_with_registry(config, reloader, logger, ip_resolver, None)
    }

    /// Creates a webhook strategy whose outcome counter is registered
    /// against `reg` (the server passes its shared metrics registry).
    pub fn new_with_registry(
        config: WebhookConfig,
        reloader: ContentReloader,
        logger: Arc<Logger>,
        ip_resolver: Arc<dyn IPResolver>,
        reg: Option<&Registry>,
    ) -> Result<WebhookStrategy, GitopsError> {
        if config.path.is_empty() || !config.path.starts_with('/') {
            return Err(GitopsError::msg(format!(
                "gitops: webhook path must be non-empty and start with '/' (got {:?})",
                config.path
            )));
        }
        if config.secret.is_empty() {
            return Err(GitopsError::msg("gitops: webhook secret must not be empty"));
        }
        if config.secret.len() < 32 {
            return Err(GitopsError::msg(format!(
                "gitops: webhook.secret must be at least 32 bytes (got {} bytes)",
                config.secret.len()
            )));
        }

        let webhook_requests_total = match reg {
            Some(reg) => {
                let vec = reg.counter(
                    "blogflow_webhook_requests_total",
                    "Webhook requests by outcome.",
                    &["outcome"],
                );
                // Pre-create every outcome so the series exist from startup.
                for outcome in OUTCOMES {
                    vec.with_label_values(&[("outcome", outcome)]).add(0.0);
                }
                vec
            }
            None => {
                let scratch = Registry::new();

                scratch.counter(
                    "blogflow_webhook_requests_total",
                    "Webhook requests by outcome.",
                    &["outcome"],
                )
            }
        };

        let rate_limit = config.rate_limit;
        Ok(WebhookStrategy {
            config,
            reloader,
            logger,
            ip_resolver,
            webhook_requests_total,
            failures: RateLimiter::new(rate_limit),
            verified: RateLimiter::new(rate_limit),
        })
    }

    /// Processes one webhook request. `body` is the already-read request
    /// body (the server enforces the wire-level cap); the handler still
    /// applies the documented size check so direct users get the same
    /// pipeline.
    pub fn handle(
        &self,
        method: &str,
        headers: &BTreeMap<String, String>,
        remote_addr: &str,
        body: &[u8],
    ) -> WebhookResponse {
        // POST only.
        if method != "POST" {
            return WebhookResponse {
                status: 405,
                body: "method not allowed\n".into(),
                headers: Vec::new(),
            };
        }

        let ip = self.ip_resolver.client_ip(remote_addr, headers);
        let failures = self.webhook_requests_total.clone();

        // reject: charge the failures budget; beyond it, 429 without
        // logging so junk traffic cannot flood the logs.
        let reject = |outcome: &str,
                      status: u16,
                      msg: &str,
                      webhook_requests_total: &CounterVec,
                      failures: &Option<RateLimiter>,
                      logger: &Logger,
                      ip: &str|
         -> WebhookResponse {
            if let Some(rl) = failures {
                if !rl.allow(ip) {
                    webhook_requests_total
                        .with_label_values(&[("outcome", "failure_budget_exceeded")])
                        .add(1.0);
                    return WebhookResponse {
                        status: 429,
                        body: "rate limit exceeded\n".into(),
                        headers: Vec::new(),
                    };
                }
            }
            webhook_requests_total
                .with_label_values(&[("outcome", outcome)])
                .add(1.0);
            logger.warn(msg, &[("ip", blogflow_otel::Field::Str(ip.to_string()))]);
            WebhookResponse {
                status,
                body: format!("{msg}\n"),
                headers: Vec::new(),
            }
        };

        // IP allowlist before anything else.
        if !self.config.allowed_ips.is_empty() && !ip_in_cidrs(&ip, &self.config.allowed_ips) {
            return reject(
                "forbidden_ip",
                403,
                "source IP not in allowed_ips",
                &failures,
                &self.failures,
                &self.logger,
                &ip,
            );
        }

        // Signature header shape before reading the body.
        let sig_header = header(headers, "x-hub-signature-256").unwrap_or_default();
        if sig_header.is_empty() {
            return reject(
                "missing_signature",
                401,
                "missing signature",
                &failures,
                &self.failures,
                &self.logger,
                &ip,
            );
        }
        if !signature_well_formed(&sig_header) {
            return reject(
                "invalid_signature",
                401,
                "invalid signature",
                &failures,
                &self.failures,
                &self.logger,
                &ip,
            );
        }

        // Body size cap.
        let limit = if self.config.max_body_size <= 0 {
            DEFAULT_MAX_PAYLOAD_SIZE
        } else {
            self.config.max_body_size
        };
        if body.len() as i64 > limit {
            return reject(
                "body_too_large",
                413,
                "request body too large",
                &failures,
                &self.failures,
                &self.logger,
                &ip,
            );
        }

        // HMAC-SHA256 before any event/branch filtering.
        if !verify_signature(self.config.secret.as_bytes(), body, &sig_header) {
            return reject(
                "invalid_signature",
                401,
                "invalid signature",
                &failures,
                &self.failures,
                &self.logger,
                &ip,
            );
        }

        // Allowed events filtering (after signature verification).
        if !self.config.allowed_events.is_empty() {
            let event = match header(headers, "x-github-event") {
                None => {
                    self.webhook_requests_total
                        .with_label_values(&[("outcome", "event_rejected")])
                        .add(1.0);
                    self.logger
                        .warn("missing event header with active event filter", &[]);
                    return WebhookResponse {
                        status: 403,
                        body: "missing event header\n".into(),
                        headers: Vec::new(),
                    };
                }
                Some(e) => e,
            };
            if !self.config.allowed_events.contains(&event) {
                self.webhook_requests_total
                    .with_label_values(&[("outcome", "event_rejected")])
                    .add(1.0);
                self.logger.warn(
                    "event type not allowed",
                    &[("event", blogflow_otel::Field::Str(event))],
                );
                return WebhookResponse {
                    status: 403,
                    body: "event type not allowed\n".into(),
                    headers: Vec::new(),
                };
            }
        }

        // Branch filter (after signature verification).
        if !self.config.branch_filter.is_empty() {
            let payload: serde_json::Value = match serde_json::from_slice(body) {
                Ok(v) => v,
                Err(_) => {
                    self.webhook_requests_total
                        .with_label_values(&[("outcome", "invalid_payload")])
                        .add(1.0);
                    self.logger.warn("invalid JSON payload", &[]);
                    return WebhookResponse {
                        status: 400,
                        body: "invalid payload\n".into(),
                        headers: Vec::new(),
                    };
                }
            };
            let r = payload.get("ref").and_then(|v| v.as_str()).unwrap_or("");
            let expected_ref = format!("refs/heads/{}", self.config.branch_filter);
            if r != expected_ref {
                self.webhook_requests_total
                    .with_label_values(&[("outcome", "branch_skipped")])
                    .add(1.0);
                let mut echoed = r.to_string();
                if echoed.len() > 256 {
                    echoed.truncate(256);
                }
                return WebhookResponse {
                    status: 202,
                    body: format!("{echoed} (no action)"),
                    headers: vec![("X-Blogflow-Branch-Skipped".to_string(), echoed)],
                };
            }
        }

        // Verified budget: only deliveries that would reload.
        if let Some(rl) = &self.verified {
            if !rl.allow(&ip) {
                self.webhook_requests_total
                    .with_label_values(&[("outcome", "verified_budget_exceeded")])
                    .add(1.0);
                self.logger.warn(
                    "rate limited verified delivery",
                    &[("ip", blogflow_otel::Field::Str(ip))],
                );
                return WebhookResponse {
                    status: 429,
                    body: "rate limit exceeded\n".into(),
                    headers: Vec::new(),
                };
            }
        }

        // Trigger content reload.
        if let Err(e) = (self.reloader)() {
            self.webhook_requests_total
                .with_label_values(&[("outcome", "reload_failed")])
                .add(1.0);
            self.logger.error(
                "content reload failed",
                &[("error", blogflow_otel::Field::Str(e))],
            );
            return WebhookResponse {
                status: 500,
                body: "reload failed\n".into(),
                headers: Vec::new(),
            };
        }

        self.webhook_requests_total
            .with_label_values(&[("outcome", "ok")])
            .add(1.0);
        self.logger.info("content reloaded via webhook", &[]);
        WebhookResponse {
            status: 200,
            body: "ok".into(),
            headers: Vec::new(),
        }
    }
}

impl Strategy for WebhookStrategy {
    fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    fn start(&self) -> Result<(), GitopsError> {
        self.logger.info(
            "webhook strategy active",
            &[("path", blogflow_otel::Field::Str(self.config.path.clone()))],
        );
        Ok(())
    }
    fn stop(&self) -> Result<(), GitopsError> {
        self.logger.info("webhook strategy stopped", &[]);
        Ok(())
    }
    fn name(&self) -> &'static str {
        "webhook"
    }
}

/// Case-insensitive header lookup.
fn header(headers: &BTreeMap<String, String>, name: &str) -> Option<String> {
    headers.get(name).cloned()
}

/// Checks if an IP matches any entry in the allowed list (bare IP exact
/// match or CIDR range match).
pub fn ip_in_cidrs(ip: &str, allowed: &[String]) -> bool {
    let target: std::net::IpAddr = match ip.parse() {
        Ok(t) => t,
        Err(_) => return false,
    };
    for entry in allowed {
        let entry = entry.trim();
        if let Some((net, prefix)) = entry.split_once('/') {
            let Ok(prefix_len): Result<u32, _> = prefix.parse() else {
                continue;
            };
            if cidr_contains(net, prefix_len, target) {
                return true;
            }
            continue;
        }
        if let Ok(entry_ip) = entry.parse::<std::net::IpAddr>() {
            if entry_ip == target {
                return true;
            }
        }
    }
    false
}

/// CIDR containment check for a bare network address and prefix length.
fn cidr_contains(net_str: &str, prefix_len: u32, target: std::net::IpAddr) -> bool {
    match (net_str.parse::<std::net::Ipv4Addr>(), target) {
        (Ok(net), std::net::IpAddr::V4(addr)) => {
            if prefix_len > 32 {
                return false;
            }
            let mask = if prefix_len == 0 {
                0
            } else {
                u32::MAX << (32 - prefix_len)
            };
            u32::from(net) & mask == u32::from(addr) & mask
        }
        (Ok(net), std::net::IpAddr::V6(_)) => {
            let _ = net;
            false
        }
        _ => {
            let Ok(net) = net_str.parse::<std::net::Ipv6Addr>() else {
                return false;
            };
            let std::net::IpAddr::V6(addr) = target else {
                return false;
            };
            if prefix_len > 128 {
                return false;
            }
            let mask: u128 = if prefix_len == 0 {
                0
            } else {
                u128::MAX << (128 - prefix_len)
            };
            u128::from(net) & mask == u128::from(addr) & mask
        }
    }
}

/// Reports whether `sig_header` has the shape of a GitHub HMAC-SHA256
/// signature ("sha256=" followed by 64 hex digits).
pub fn signature_well_formed(sig_header: &str) -> bool {
    let Some(sig) = sig_header.strip_prefix("sha256=") else {
        return false;
    };
    if sig.len() != 64 {
        return false;
    }
    hex::decode(sig).is_ok()
}

/// Validates an HMAC-SHA256 signature with constant-time comparison.
pub fn verify_signature(secret: &[u8], payload: &[u8], sig_header: &str) -> bool {
    let Some(sig) = sig_header.strip_prefix("sha256=") else {
        return false;
    };
    let Ok(decoded) = hex::decode(sig) else {
        return false;
    };
    let mut mac = Hmac::<Sha256>::new_from_slice(secret).expect("HMAC accepts any key length");
    mac.update(payload);
    mac.verify_slice(&decoded).is_ok()
}

/// Computes the GitHub-style signature header for a payload (test helper).
pub fn sign_payload(secret: &[u8], payload: &[u8]) -> String {
    let mut mac = Hmac::<Sha256>::new_from_slice(secret).expect("HMAC accepts any key length");
    mac.update(payload);
    format!("sha256={}", hex::encode(mac.finalize().into_bytes()))
}
