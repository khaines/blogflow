//! Sidecar sync strategy (port of `internal/gitops/sidecar.go`): watches
//! for git-sync sidecar symlink swaps (Create/Remove/Rename events on the
//! shared volume) and triggers a content reload.

use std::path::PathBuf;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use blogflow_otel::Logger;
use notify::Watcher as _;

use crate::error::GitopsError;
use crate::sync::{ContentReloader, Strategy};

/// Default watched directory (Go `defaultSidecarDir`).
pub const DEFAULT_SIDECAR_DIR: &str = "/data/content";

/// Watches for git-sync sidecar symlink swaps.
pub struct SidecarStrategy {
    reloader: ContentReloader,
    logger: Arc<Logger>,
    dir: Mutex<PathBuf>,
    debounce: Mutex<Duration>,
    started: Mutex<bool>,
    stop_tx: OnceLock<std::sync::mpsc::Sender<()>>,
    done: Mutex<Option<std::thread::JoinHandle<()>>>,
    watcher: Mutex<Option<notify::RecommendedWatcher>>,
}

impl SidecarStrategy {
    /// Upcast hook (see [`crate::sync::Strategy::as_any`]).
    pub fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    /// Creates a new sidecar-based sync strategy. The watched directory
    /// defaults to `/data/content`; call `set_dir` to override.
    pub fn new(reloader: ContentReloader, logger: Arc<Logger>) -> SidecarStrategy {
        SidecarStrategy {
            reloader,
            logger,
            dir: Mutex::new(PathBuf::from(DEFAULT_SIDECAR_DIR)),
            debounce: Mutex::new(Duration::from_millis(500)),
            started: Mutex::new(false),
            stop_tx: OnceLock::new(),
            done: Mutex::new(None),
            watcher: Mutex::new(None),
        }
    }

    /// Configures the directory to watch. Must be called before `start`.
    pub fn set_dir(&self, dir: PathBuf) {
        *self.dir.lock().unwrap() = dir;
    }

    /// Overrides the debounce window (test seam).
    pub fn set_debounce(&self, d: Duration) {
        *self.debounce.lock().unwrap() = d;
    }

    fn loop_body(
        reloader: ContentReloader,
        logger: Arc<Logger>,
        debounce: Duration,
        events: std::sync::mpsc::Receiver<notify::Result<notify::Event>>,
        stop: std::sync::mpsc::Receiver<()>,
    ) {
        let mut deadline: Option<Instant> = None;
        loop {
            let wait = match deadline {
                None => Duration::from_secs(3600),
                Some(d) => d.saturating_duration_since(Instant::now()),
            };
            if wait.is_zero() {
                logger.info("symlink swap detected, reloading content", &[]);
                if let Err(e) = (reloader)() {
                    logger.error(
                        "content reload failed",
                        &[("error", blogflow_otel::Field::Str(e))],
                    );
                }
                deadline = None;
                continue;
            }
            match events.recv_timeout(wait) {
                Ok(Ok(event)) => {
                    // Only symlink-swap-like events count.
                    let is_swap = event.kind.is_create()
                        || event.kind.is_remove()
                        || matches!(
                            event.kind,
                            notify::EventKind::Modify(notify::event::ModifyKind::Name(_))
                        );
                    if !is_swap {
                        continue;
                    }
                    logger.debug("symlink event detected", &[]);
                    deadline = Some(Instant::now() + debounce);
                }
                Ok(Err(_)) => {
                    logger.error("sidecar watcher error", &[]);
                }
                Err(std::sync::mpsc::RecvTimeoutError::Timeout) => {
                    if deadline.is_some_and(|d| Instant::now() >= d) {
                        logger.info("symlink swap detected, reloading content", &[]);
                        if let Err(e) = (reloader)() {
                            logger.error(
                                "content reload failed",
                                &[("error", blogflow_otel::Field::Str(e))],
                            );
                        }
                        deadline = None;
                    }
                }
                Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => return,
            }
            let _ = stop.try_recv();
        }
    }
}

impl Strategy for SidecarStrategy {
    fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    fn start(&self) -> Result<(), GitopsError> {
        let mut started = self.started.lock().unwrap();
        if *started {
            return Ok(());
        }
        let dir = self.dir.lock().unwrap().clone();
        if dir.as_os_str().is_empty() {
            return Err(GitopsError::msg(
                "gitops: sidecar strategy has no directory configured — call SetDir before Start",
            ));
        }
        let (tx, rx) = std::sync::mpsc::channel();
        let mut watcher = notify::recommended_watcher(tx)
            .map_err(|e| GitopsError::msg(format!("gitops: create sidecar watcher: {e}")))?;
        watcher
            .watch(&dir, notify::RecursiveMode::NonRecursive)
            .map_err(|e| GitopsError::msg(format!("gitops: sidecar watch {:?}: {e}", dir)))?;
        *self.watcher.lock().unwrap() = Some(watcher);
        *started = true;
        drop(started);
        self.logger.info(
            "sidecar strategy started",
            &[("dir", blogflow_otel::Field::Str(dir.display().to_string()))],
        );

        let (stop_tx, stop_rx) = std::sync::mpsc::channel::<()>();
        let _ = self.stop_tx.set(stop_tx);
        let reloader = self.reloader.clone();
        let logger = self.logger.clone();
        let debounce = *self.debounce.lock().unwrap();
        let handle = std::thread::spawn(move || {
            SidecarStrategy::loop_body(reloader, logger, debounce, rx, stop_rx)
        });
        *self.done.lock().unwrap() = Some(handle);
        Ok(())
    }

    fn stop(&self) -> Result<(), GitopsError> {
        if let Some(tx) = self.stop_tx.get() {
            let _ = tx.send(());
        }
        *self.watcher.lock().unwrap() = None;
        if let Some(handle) = self.done.lock().unwrap().take() {
            let _ = handle.join();
        }
        self.logger.info("sidecar strategy stopped", &[]);
        Ok(())
    }

    fn name(&self) -> &'static str {
        "sidecar"
    }
}
