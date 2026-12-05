//! blogflow-gitops: port of the Go `internal/gitops` package — content
//! sync strategies (watch, webhook, sidecar, poll), git clone/pull via
//! `git2` behind the [`PullExecutor`] seam, webhook HMAC verification,
//! IP allowlist, and the sliding-window rate limiter.

pub mod auth;
pub mod error;
pub mod poll;
pub mod pull;
pub mod ratelimiter;
pub mod redact;
pub mod sidecar;
pub mod sync;
pub mod watch;
pub mod webhook;

pub use auth::{load_auth_from_env, AuthConfig, AuthMethod};
pub use error::GitopsError;
pub use poll::{PollStrategy, PullExecutor};
pub use pull::{redact_error, split_http_credentials, GitPullExecutor, Puller, PullerOptions};
pub use ratelimiter::RateLimiter;
pub use redact::{redact_credentials, sanitize_url};
pub use sidecar::SidecarStrategy;
pub use sync::{new_strategy, ContentReloader, Strategy};
pub use watch::{is_watched_file, WatchStrategy};
pub use webhook::{
    ip_in_cidrs, sign_payload, verify_signature, IPResolver, WebhookResponse, WebhookStrategy,
};
