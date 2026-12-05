//! Strategy factory and shared types (port of `internal/gitops/sync.go`).

use std::sync::Arc;

use blogflow_config::SyncConfig;
use blogflow_otel::Logger;

use crate::error::GitopsError;
use crate::poll::PollStrategy;
use crate::sidecar::SidecarStrategy;
use crate::watch::WatchStrategy;
use crate::webhook::{IPResolver, WebhookStrategy};

/// Called when content changes are detected.
pub type ContentReloader = Arc<dyn Fn() -> Result<(), String> + Send + Sync>;

/// Content sync mechanism.
pub trait Strategy: Send + Sync {
    /// Upcast hook for concrete-type downcasting by callers that need
    /// strategy-specific wiring (watch dirs, poll puller).
    fn as_any(&self) -> &dyn std::any::Any;

    /// Begins watching/listening for content changes. Returns promptly;
    /// background work runs in a separate thread.
    fn start(&self) -> Result<(), GitopsError>;
    /// Gracefully shuts down the sync mechanism.
    fn stop(&self) -> Result<(), GitopsError>;
    /// The strategy name for logging.
    fn name(&self) -> &'static str;
}

/// Creates the appropriate sync strategy based on config. An IP resolver is
/// required when the strategy is "webhook" (mandatory for preventing blind
/// X-Forwarded-For trust); it may be omitted for the other strategies.
pub fn new_strategy(
    cfg: &SyncConfig,
    reloader: ContentReloader,
    logger: Arc<Logger>,
    resolver: Option<Arc<dyn IPResolver>>,
) -> Result<Arc<dyn Strategy>, GitopsError> {
    match cfg.strategy.as_str() {
        "watch" => Ok(Arc::new(WatchStrategy::new(reloader, logger))),
        "webhook" => {
            let Some(resolver) = resolver else {
                return Err(GitopsError::msg(
                    "gitops: webhook strategy requires an IP resolver (no trusted-proxy boundary)",
                ));
            };
            Ok(Arc::new(WebhookStrategy::new(
                cfg.webhook.clone(),
                reloader,
                logger,
                resolver,
            )?))
        }
        "sidecar" => Ok(Arc::new(SidecarStrategy::new(reloader, logger))),
        "poll" => {
            let interval = blogflow_config::parse_go_duration(&cfg.poll_interval)
                .map_err(|e| {
                    GitopsError::msg(format!(
                        "gitops: invalid poll_interval {:?}: {e}",
                        cfg.poll_interval
                    ))
                })?;
            Ok(Arc::new(PollStrategy::new(interval, reloader, logger)?))
        }
        other => Err(GitopsError::msg(format!(
            "gitops: unknown sync strategy {:?} (must be watch, webhook, sidecar, or poll)",
            other
        ))),
    }
}