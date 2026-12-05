//! Poll sync strategy (port of `internal/gitops/poll.go`): periodically
//! pulls from a git remote through the injected [`PullExecutor`] and
//! reloads content when changes are detected.

use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use blogflow_otel::Logger;

use crate::error::GitopsError;
use crate::sync::{ContentReloader, Strategy};

/// Minimum production poll interval (Go: 30s).
pub const MIN_POLL_INTERVAL: Duration = Duration::from_secs(30);

/// Abstracts the git pull operation for testing (Go `PullExecutor`).
pub trait PullExecutor: Send + Sync {
    /// Clones or pulls; returns whether content changed.
    fn clone_or_pull(
        &self,
        repo_url: &str,
        branch: &str,
        dest_path: &str,
    ) -> Result<bool, GitopsError>;
}

struct PollInner {
    puller: Mutex<Option<Arc<dyn PullExecutor>>>,
    repo_url: Mutex<String>,
    branch: Mutex<String>,
    dest_path: Mutex<String>,
    reloader: ContentReloader,
    logger: Arc<Logger>,
    interval: Duration,
    started: Mutex<bool>,
    stop_tx: OnceLock<std::sync::mpsc::Sender<()>>,
    done: Mutex<Option<std::thread::JoinHandle<()>>>,
}

fn tick(inner: &PollInner) {
    inner.logger.debug("poll tick: pulling content", &[]);
    let puller = inner.puller.lock().unwrap().clone();
    let Some(puller) = puller else { return };
    let (repo, branch, dest) = (
        inner.repo_url.lock().unwrap().clone(),
        inner.branch.lock().unwrap().clone(),
        inner.dest_path.lock().unwrap().clone(),
    );
    let changed = match puller.clone_or_pull(&repo, &branch, &dest) {
        Ok(c) => c,
        Err(e) => {
            inner.logger.error(
                "poll pull failed",
                &[("error", blogflow_otel::Field::Str(e.to_string()))],
            );
            return;
        }
    };
    if !changed {
        inner.logger.debug("poll tick: no changes", &[]);
        return;
    }
    inner
        .logger
        .info("poll tick: content changed, reloading", &[]);
    if let Err(e) = (inner.reloader)() {
        inner.logger.error(
            "poll content reload failed",
            &[("error", blogflow_otel::Field::Str(e.to_string()))],
        );
    }
}

fn loop_body(inner: Arc<PollInner>, stop: std::sync::mpsc::Receiver<()>) {
    loop {
        let start = std::time::Instant::now();
        // Wait for the interval or a stop signal; tick when the interval
        // elapses.
        let recv = stop.recv_timeout(inner.interval);
        match recv {
            Err(std::sync::mpsc::RecvTimeoutError::Timeout) => tick(&inner),
            _ => return,
        }
        let _ = start;
    }
}

/// Periodically pulls from a git remote and reloads content on change.
pub struct PollStrategy {
    inner: Arc<PollInner>,
}

impl PollStrategy {
    /// Upcast hook (see [`crate::sync::Strategy::as_any`]).
    pub fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    /// Creates a poll-based sync strategy.
    pub fn new(
        interval: Duration,
        reloader: ContentReloader,
        logger: Arc<Logger>,
    ) -> Result<PollStrategy, GitopsError> {
        if interval < MIN_POLL_INTERVAL {
            return Err(GitopsError::msg(format!(
                "gitops: poll interval must be >= 30s, got {:?}",
                interval
            )));
        }
        Ok(Self::construct(interval, reloader, logger))
    }

    /// Creates a poll strategy with no minimum interval guard (test seam,
    /// Go `NewPollStrategyForTest`).
    pub fn new_for_test(
        interval: Duration,
        reloader: ContentReloader,
        logger: Arc<Logger>,
    ) -> PollStrategy {
        PollStrategy::construct(interval, reloader, logger)
    }

    fn construct(
        interval: Duration,
        reloader: ContentReloader,
        logger: Arc<Logger>,
    ) -> PollStrategy {
        PollStrategy {
            inner: Arc::new(PollInner {
                puller: Mutex::new(None),
                repo_url: Mutex::new(String::new()),
                branch: Mutex::new(String::new()),
                dest_path: Mutex::new(String::new()),
                reloader,
                logger,
                interval,
                started: Mutex::new(false),
                stop_tx: OnceLock::new(),
                done: Mutex::new(None),
            }),
        }
    }

    /// Configures the git puller and repo details. Must be called before
    /// `start`.
    pub fn set_puller(
        &self,
        puller: Arc<dyn PullExecutor>,
        repo_url: &str,
        branch: &str,
        dest_path: &str,
    ) {
        *self.inner.puller.lock().unwrap() = Some(puller);
        *self.inner.repo_url.lock().unwrap() = repo_url.to_string();
        *self.inner.branch.lock().unwrap() = branch.to_string();
        *self.inner.dest_path.lock().unwrap() = dest_path.to_string();
    }
}

impl Strategy for PollStrategy {
    fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    fn start(&self) -> Result<(), GitopsError> {
        let mut started = self.inner.started.lock().unwrap();
        if *started {
            return Err(GitopsError::msg("gitops: poll strategy already started"));
        }
        if self.inner.puller.lock().unwrap().is_none() {
            return Err(GitopsError::msg(
                "gitops: poll strategy has no puller configured — call SetPuller before Start",
            ));
        }
        let (tx, rx) = std::sync::mpsc::channel::<()>();
        let _ = self.inner.stop_tx.set(tx);
        *started = true;
        drop(started);
        self.inner.logger.info(
            "poll strategy started",
            &[("interval", blogflow_otel::Field::Dur(self.inner.interval))],
        );
        let inner = Arc::clone(&self.inner);
        let handle = std::thread::spawn(move || loop_body(inner, rx));
        *self.inner.done.lock().unwrap() = Some(handle);
        Ok(())
    }

    fn stop(&self) -> Result<(), GitopsError> {
        if let Some(tx) = self.inner.stop_tx.get() {
            let _ = tx.send(());
        }
        self.inner.logger.info("poll strategy stopped", &[]);
        if let Some(handle) = self.inner.done.lock().unwrap().take() {
            let _ = handle.join();
        }
        Ok(())
    }

    fn name(&self) -> &'static str {
        "poll"
    }
}
