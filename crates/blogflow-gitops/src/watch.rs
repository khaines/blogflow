//! Watch sync strategy (port of `internal/gitops/watch.go`): monitors
//! filesystem directories for changes with `notify`, debounces events
//! (500 ms default), and calls the content reloader.

use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use blogflow_otel::Logger;
use notify::Watcher as _;

use crate::error::GitopsError;
use crate::sync::{ContentReloader, Strategy};

/// File extensions that trigger a content reload (Go `watchedExtensions`).
pub const WATCHED_EXTENSIONS: [&str; 4] = [".md", ".html", ".css", ".yaml"];

/// Directory base names that are never watched.
pub const IGNORED_DIRS: [&str; 9] = [
    ".git",
    "node_modules",
    "vendor",
    "__pycache__",
    ".cache",
    ".idea",
    ".vscode",
    "dist",
    "_site",
];

/// Monitors filesystem directories for changes.
pub struct WatchStrategy {
    reloader: ContentReloader,
    logger: Arc<Logger>,
    dirs: Mutex<Vec<PathBuf>>,
    debounce: Mutex<Duration>,
    inner: Mutex<Inner>,
    stop_tx: OnceLock<std::sync::mpsc::Sender<()>>,
    done: Mutex<Option<std::thread::JoinHandle<()>>>,
}

struct Inner {
    watcher: Option<notify::RecommendedWatcher>,
    started: bool,
}

impl WatchStrategy {
    /// Upcast hook (see [`crate::sync::Strategy::as_any`]).
    pub fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    /// Creates a file watcher strategy.
    pub fn new(reloader: ContentReloader, logger: Arc<Logger>) -> WatchStrategy {
        WatchStrategy {
            reloader,
            logger,
            dirs: Mutex::new(Vec::new()),
            debounce: Mutex::new(Duration::from_millis(500)),
            inner: Mutex::new(Inner {
                watcher: None,
                started: false,
            }),
            stop_tx: OnceLock::new(),
            done: Mutex::new(None),
        }
    }

    /// Configures the directories to watch. Must be called before `start`
    /// when constructed without directories.
    pub fn set_dirs(&self, dirs: &[PathBuf]) {
        *self.dirs.lock().unwrap() = dirs.to_vec();
    }

    /// Overrides the debounce window (test seam; Go fixes 500 ms).
    pub fn set_debounce(&self, d: Duration) {
        *self.debounce.lock().unwrap() = d;
    }

    fn loop_body(
        self: &Arc<Self>,
        events: std::sync::mpsc::Receiver<notify::Result<notify::Event>>,
        stop: std::sync::mpsc::Receiver<()>,
    ) {
        let debounce = *self.debounce.lock().unwrap();
        let mut deadline: Option<Instant> = None;

        loop {
            let wait = match deadline {
                None => Duration::from_secs(3600),
                Some(d) => d.saturating_duration_since(Instant::now()),
            };
            let recv = if wait.is_zero() {
                // Deadline passed: reload.
                self.logger.info("content change detected, reloading", &[]);
                if let Err(e) = (self.reloader)() {
                    self.logger
                        .error("reload failed", &[("error", blogflow_otel::Field::Str(e))]);
                }
                deadline = None;
                continue;
            } else {
                // Combine the two receivers by polling the event channel
                // with the remaining wait.
                events.recv_timeout(wait)
            };

            match recv {
                Ok(Ok(event)) => {
                    // Watch newly created directories.
                    if event.kind.is_create() {
                        for p in &event.paths {
                            self.try_watch_dir(p);
                        }
                    }
                    let relevant = event
                        .paths
                        .iter()
                        .any(|p| is_watched_file(&p.to_string_lossy()));
                    if !relevant {
                        continue;
                    }
                    self.logger.debug("file event", &[]);
                    // Debounce: reset the deadline on every relevant event.
                    deadline = Some(Instant::now() + debounce);
                }
                Ok(Err(_)) => {
                    self.logger.error("watcher error", &[]);
                }
                Err(std::sync::mpsc::RecvTimeoutError::Timeout) => {
                    // Deadline elapsed (or spurious wakeup): reload.
                    if deadline.is_some_and(|d| Instant::now() >= d) {
                        self.logger.info("content change detected, reloading", &[]);
                        if let Err(e) = (self.reloader)() {
                            self.logger
                                .error("reload failed", &[("error", blogflow_otel::Field::Str(e))]);
                        }
                        deadline = None;
                    }
                }
                Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => return,
            }
            let _ = stop.try_recv();
        }
    }

    fn try_watch_dir(&self, path: &Path) {
        let Ok(meta) = std::fs::metadata(path) else {
            return;
        };
        if !meta.is_dir() {
            return;
        }
        let base = path.file_name().map(|b| b.to_string_lossy().to_string());
        if let Some(base) = base {
            if is_ignored_dir(&base) {
                return;
            }
        }
        let mut inner = self.inner.lock().unwrap();
        if let Some(watcher) = &mut inner.watcher {
            let _ = watcher.watch(path, notify::RecursiveMode::Recursive);
        }
    }
}

impl Strategy for WatchStrategy {
    fn as_any(&self) -> &dyn std::any::Any {
        self
    }

    fn start(&self) -> Result<(), GitopsError> {
        let mut inner = self.inner.lock().unwrap();
        if inner.started {
            return Ok(());
        }
        let dirs = self.dirs.lock().unwrap().clone();
        if dirs.is_empty() {
            return Err(GitopsError::msg(
                "gitops: watch strategy has no directories configured — call SetDirs before Start",
            ));
        }

        let (tx, rx) = std::sync::mpsc::channel();
        let mut watcher = notify::recommended_watcher(tx)
            .map_err(|e| GitopsError::msg(format!("gitops: create watcher: {e}")))?;
        for dir in &dirs {
            watcher
                .watch(dir, notify::RecursiveMode::Recursive)
                .map_err(|e| GitopsError::msg(format!("gitops: watch {:?}: {e}", dir.display())))?;
        }
        inner.watcher = Some(watcher);
        inner.started = true;
        drop(inner);

        let (stop_tx, stop_rx) = std::sync::mpsc::channel::<()>();
        let _ = self.stop_tx.set(stop_tx);
        let this: Arc<WatchStrategy> = Arc::new(WatchStrategy {
            reloader: self.reloader.clone(),
            logger: self.logger.clone(),
            dirs: Mutex::new(dirs),
            debounce: Mutex::new(*self.debounce.lock().unwrap()),
            inner: Mutex::new(Inner {
                watcher: None,
                started: true,
            }),
            stop_tx: OnceLock::new(),
            done: Mutex::new(None),
        });
        let handle = std::thread::spawn(move || this.loop_body(rx, stop_rx));
        *self.done.lock().unwrap() = Some(handle);
        Ok(())
    }

    fn stop(&self) -> Result<(), GitopsError> {
        if let Some(tx) = self.stop_tx.get() {
            let _ = tx.send(());
        }
        {
            let mut inner = self.inner.lock().unwrap();
            inner.watcher = None;
        }
        if let Some(handle) = self.done.lock().unwrap().take() {
            let _ = handle.join();
        }
        Ok(())
    }

    fn name(&self) -> &'static str {
        "watch"
    }
}

/// Returns true if the file should trigger a reload.
pub fn is_watched_file(name: &str) -> bool {
    if is_ignored_file(name) {
        return false;
    }
    let ext = Path::new(name)
        .extension()
        .map(|e| format!(".{}", e.to_string_lossy().to_lowercase()))
        .unwrap_or_default();
    WATCHED_EXTENSIONS.contains(&ext.as_str())
}

/// Returns true for temporary/swap files and .git paths.
pub fn is_ignored_file(name: &str) -> bool {
    let base = Path::new(name)
        .file_name()
        .map(|b| b.to_string_lossy().to_string())
        .unwrap_or_default();
    if base.ends_with('~') {
        return true;
    }
    let ext = Path::new(&base)
        .extension()
        .map(|e| e.to_string_lossy().to_string());
    if ext.as_deref() == Some("swp") || ext.as_deref() == Some("tmp") {
        return true;
    }
    contains_dot_git(name)
}

/// Returns true for directories that should not be watched.
pub fn is_ignored_dir(name: &str) -> bool {
    IGNORED_DIRS.contains(&name)
}

/// Checks if any path component is ".git".
pub fn contains_dot_git(path: &str) -> bool {
    path.split('/').any(|part| part == ".git")
}
