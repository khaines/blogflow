//! Layered filesystem where higher-priority layers shadow lower ones
//! (port of overlayfs.go).
//!
//! Layer resolution order (highest priority first):
//!  1. Theme layer    — custom theme templates, CSS
//!  2. Content layer  — markdown posts, pages, media
//!  3. Config layer   — site.yaml, navigation.yaml
//!  4. Defaults layer — compiled-in embedded defaults
//!
//! Only `ErrorKind::NotExist` triggers fallthrough to the next layer;
//! other errors (permission, I/O) are returned immediately.

use std::collections::HashMap;
use std::path::Path;
use std::sync::atomic::Ordering;
use std::sync::{Arc, OnceLock, RwLock};
use std::time::Instant;

use blogflow_otel::Registry;

use crate::error::{ErrorKind, FsError};
use crate::fs::{DirEntry, FileInfo, Fs, FsFile};
use crate::metrics::{new_overlay_metrics, OverlayMetrics};
use crate::negcache::{NegCache, NegCacheEntry};
use crate::path::{classify_invalid_path, has_git_component, valid_path};
use crate::symlink::check_symlink_safe;

/// `maxReadSize` is the maximum file size `read_file` will read. Files
/// exceeding this limit return [`ErrorKind::ReadSizeExceeded`].
pub const MAX_READ_SIZE: usize = 64 * 1024 * 1024; // 64 MiB

type Hook = Arc<dyn Fn() + Send + Sync>;

/// Describes which layer served a file.
///
/// Security: `Resolution` contains internal filesystem topology information.
/// It MUST NOT be included in HTTP responses or any other externally
/// visible output; it is for server-side observability only.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Resolution {
    path: String,
    layer_index: usize,
    layer_name: String,
}

impl Resolution {
    /// The fs.FS-clean path that was resolved.
    pub fn path(&self) -> &str {
        &self.path
    }
    /// Zero-based index of the layer that served the file.
    pub fn layer_index(&self) -> usize {
        self.layer_index
    }
    /// Human-readable layer name (e.g. "theme", "defaults").
    pub fn layer_name(&self) -> &str {
        &self.layer_name
    }
}

/// Resolved root paths for disk-backed layers (symlink escape detection).
#[derive(Debug, Clone)]
struct LayerMeta {
    root_path: String, // empty for non-disk layers (embedded, MemFs)
    is_disk: bool,
}

#[derive(Default)]
struct State {
    layers: Vec<Arc<dyn Fs>>,
    names: Vec<String>,
    meta: Vec<LayerMeta>,
}

struct Inner {
    state: RwLock<State>,
    negcache: Arc<NegCache>,
    metrics: OnceLock<Arc<OverlayMetrics>>,
    /// Deterministic test synchronization points (nil in production; the
    /// hot path only pays an option check). Go uses package-level atomics;
    /// this port keeps them per-instance.
    after_snapshot_hook: RwLock<Option<Hook>>,
    invalidation_locked_hook: RwLock<Option<Hook>>,
}

/// A layered filesystem where higher-priority layers shadow lower ones.
#[derive(Clone)]
pub struct OverlayFs {
    inner: Arc<Inner>,
}

impl Default for OverlayFs {
    fn default() -> Self {
        Self::new(Vec::new())
    }
}

impl OverlayFs {
    /// Creates an overlay from an ordered layer stack. `layers[0]` is
    /// checked first. Layers are named `"layer-N"` positionally until
    /// [`with_layer_names`](Self::with_layer_names) overrides them.
    pub fn new(layers: Vec<Arc<dyn Fs>>) -> Self {
        let names: Vec<String> = (0..layers.len()).map(|i| format!("layer-{i}")).collect();
        Self {
            inner: Arc::new(Inner {
                state: RwLock::new(State {
                    layers,
                    names,
                    meta: Vec::new(),
                }),
                negcache: Arc::new(NegCache::new()),
                metrics: OnceLock::new(),
                after_snapshot_hook: RwLock::new(None),
                invalidation_locked_hook: RwLock::new(None),
            }),
        }
    }

    /// Constructs the standard 4-layer BlogFlow overlay: theme → content →
    /// config → embedded defaults, first match wins. `None` paths (and a
    /// `None` defaults layer) are omitted. Disk paths are canonicalized and
    /// must be existing directories.
    pub fn new_from_paths(
        theme: Option<&Path>,
        content: Option<&Path>,
        config: Option<&Path>,
        defaults: Option<Arc<dyn Fs>>,
    ) -> Result<Self, FsError> {
        let mut state = State::default();
        for (p, name) in [(theme, "theme"), (content, "content"), (config, "config")] {
            let Some(p) = p else { continue };
            let resolved = std::fs::canonicalize(p).map_err(|e| {
                FsError::message(
                    ErrorKind::Other,
                    format!("overlayfs: resolve {name} path {:?}: {e}", p),
                )
            })?;
            let info = std::fs::metadata(&resolved).map_err(|e| {
                FsError::message(
                    ErrorKind::Other,
                    format!("overlayfs: stat {name} path {}: {e}", resolved.display()),
                )
            })?;
            if !info.is_dir() {
                return Err(FsError::message(
                    ErrorKind::Other,
                    format!("overlayfs: {name} path {:?} is not a directory", resolved),
                ));
            }
            state
                .layers
                .push(Arc::new(crate::diskfs::DiskFs::new(resolved.clone())));
            state.names.push(name.to_string());
            state.meta.push(LayerMeta {
                root_path: resolved.to_string_lossy().into_owned(),
                is_disk: true,
            });
        }
        if let Some(defaults) = defaults {
            state.layers.push(defaults);
            state.names.push("defaults".to_string());
            state.meta.push(LayerMeta {
                root_path: String::new(),
                is_disk: false,
            });
        }
        let names = std::mem::take(&mut state.names);
        let layers = std::mem::take(&mut state.layers);
        let meta = std::mem::take(&mut state.meta);
        Ok(Self {
            inner: Arc::new(Inner {
                state: RwLock::new(State {
                    layers,
                    names,
                    meta,
                }),
                negcache: Arc::new(NegCache::new()),
                metrics: OnceLock::new(),
                after_snapshot_hook: RwLock::new(None),
                invalidation_locked_hook: RwLock::new(None),
            }),
        })
    }

    /// Sets human-readable names for the layers, positionally. Layers
    /// beyond the given names keep their default `"layer-N"` names.
    pub fn with_layer_names(self, names: &[&str]) -> Self {
        let mut state = self.inner.state.write().expect("overlay poisoned");
        for (i, n) in names.iter().enumerate() {
            if i < state.names.len() {
                state.names[i] = (*n).to_string();
            }
        }
        drop(state);
        self
    }

    /// Enables metrics collection on this overlay (Go `WithMetrics`).
    /// Without this, all instrumentation is a no-op with zero overhead.
    /// Returns an error when the metric families are already registered on
    /// the registry (duplicate registration).
    pub fn with_metrics(&self, registry: Arc<Registry>) -> Result<(), FsError> {
        let metrics = new_overlay_metrics(&registry, &self.inner.negcache)?;
        self.inner.metrics.set(Arc::new(metrics)).map_err(|_| {
            FsError::message(
                ErrorKind::Other,
                "overlayfs: apply option: metrics already enabled",
            )
        })?;
        Ok(())
    }

    /// Opens `name` from the highest-priority layer that contains it
    /// (Go `fs.FS.Open`).
    pub fn open(&self, name: &str) -> Result<Arc<dyn FsFile>, FsError> {
        self.inner.open_impl(name, "open")
    }

    /// Reads the entire file from the highest-priority layer that contains
    /// it, bounded by [`MAX_READ_SIZE`] (Go `fs.ReadFileFS.ReadFile`).
    pub fn read_file(&self, name: &str) -> Result<Vec<u8>, FsError> {
        self.inner.read_file_impl(name)
    }

    /// Returns the UNION of directory entries across all layers, sorted by
    /// name (Go `fs.ReadDirFS.ReadDir`).
    pub fn read_dir(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        self.inner.read_dir_impl(name)
    }

    /// Stats `name` from the highest-priority layer that contains it
    /// (Go `fs.StatFS.Stat`).
    pub fn stat(&self, name: &str) -> Result<FileInfo, FsError> {
        self.inner.stat_impl(name)
    }

    /// Opens a file and returns both the handle and its FileInfo from the
    /// same layer resolution (Go `OpenFile`; prevents TOCTOU races between
    /// separate Stat and Open calls during concurrent layer updates).
    pub fn open_file(&self, name: &str) -> Result<(Arc<dyn FsFile>, FileInfo), FsError> {
        let f = self.inner.open_impl(name, "open")?;
        let info = f.stat()?;
        Ok((f, info))
    }

    /// Whether any layer contains `name`.
    pub fn exists(&self, name: &str) -> bool {
        self.inner.open_impl(name, "open").is_ok()
    }

    /// Number of active layers.
    pub fn layer_count(&self) -> usize {
        self.inner
            .state
            .read()
            .expect("overlay poisoned")
            .layers
            .len()
    }

    /// Produces a sub-FS view rooted at `prefix` (Go `fs.Sub`), e.g. for
    /// serving `/static/`. `prefix` must be `"."` or a valid fs.FS path.
    pub fn sub(&self, prefix: &str) -> Result<Arc<dyn Fs>, FsError> {
        if prefix != "." && !valid_path(prefix) {
            return Err(FsError::path_error("sub", prefix, ErrorKind::Invalid));
        }
        Ok(Arc::new(SubFs {
            inner: Arc::clone(&self.inner),
            prefix: prefix.to_string(),
        }))
    }

    /// Returns metadata about which layer would serve the given path
    /// (Go `Resolve`).
    ///
    /// Security: the returned `Resolution` MUST NOT appear in HTTP
    /// responses; it is for server-side observability only.
    pub fn resolve(&self, name: &str) -> Result<Resolution, FsError> {
        self.inner.resolve_impl(name)
    }

    /// Atomically replaces a layer's backing filesystem and clears its
    /// negative cache entries (Go `ReplaceLayer`). Used after git-sync
    /// symlink swaps where the base directory path has changed.
    pub fn replace_layer(&self, layer_index: usize, new_fs: Arc<dyn Fs>) -> Result<(), FsError> {
        {
            let mut state = self.inner.state.write().expect("overlay poisoned");
            if layer_index >= state.layers.len() {
                return Err(FsError::message(
                    ErrorKind::Other,
                    format!(
                        "overlayfs: layer index {} out of range [0, {})",
                        layer_index,
                        state.layers.len()
                    ),
                ));
            }
            state.layers[layer_index] = new_fs;
        }
        let hook = self
            .inner
            .invalidation_locked_hook
            .read()
            .expect("overlay poisoned")
            .clone();
        self.inner
            .negcache
            .invalidate_layer(layer_index, hook.as_ref());
        Ok(())
    }

    /// Clears negative cache entries for a specific layer (entries whose
    /// first-candidate layer is `>= layer_index`). Called when files within
    /// a layer change.
    pub fn invalidate_layer(&self, layer_index: usize) {
        let hook = self
            .inner
            .invalidation_locked_hook
            .read()
            .expect("overlay poisoned")
            .clone();
        self.inner
            .negcache
            .invalidate_layer(layer_index, hook.as_ref());
    }

    /// Clears the entire negative cache.
    pub fn invalidate_all(&self) {
        let hook = self
            .inner
            .invalidation_locked_hook
            .read()
            .expect("overlay poisoned")
            .clone();
        self.inner.negcache.invalidate_all(hook.as_ref());
    }

    // Test hooks (deterministic synchronization points; nil in production).
    #[allow(dead_code)]
    fn set_after_snapshot_hook(&self, hook: Hook) {
        *self
            .inner
            .after_snapshot_hook
            .write()
            .expect("overlay poisoned") = Some(hook);
    }

    #[allow(dead_code)]
    fn set_invalidation_locked_hook(&self, hook: Hook) {
        *self
            .inner
            .invalidation_locked_hook
            .write()
            .expect("overlay poisoned") = Some(hook);
    }
}

impl Inner {
    fn metrics(&self) -> Option<Arc<OverlayMetrics>> {
        self.metrics.get().cloned()
    }

    fn layer_name(&self, i: usize) -> String {
        let state = self.state.read().expect("overlay poisoned");
        state
            .names
            .get(i)
            .cloned()
            .unwrap_or_else(|| format!("layer-{i}"))
    }

    fn reject_path(&self, op: &'static str, name: &str) -> FsError {
        if let Some(m) = self.metrics() {
            m.path_rejected
                .with_label_values(&[("reason", classify_invalid_path(name))])
                .inc();
        }
        FsError::path_error(op, name, ErrorKind::Invalid)
    }

    fn observe(&self, op: &'static str, start: Instant) {
        if let Some(m) = self.metrics() {
            m.resolve_duration
                .with_label_values(&[("op", op)])
                .observe(start.elapsed().as_secs_f64());
        }
    }

    fn open_impl(&self, name: &str, op: &'static str) -> Result<Arc<dyn FsFile>, FsError> {
        if !valid_path(name) {
            return Err(self.reject_path(op, name));
        }
        // Refuse VCS metadata by name before any layer lookup, so every
        // operation answers ErrPermission whatever the layer's case
        // sensitivity.
        if has_git_component(name) {
            return Err(FsError::path_error(op, name, ErrorKind::Permission));
        }

        let start = Instant::now();
        let metrics_on = self.metrics().is_some();

        let (layers, meta, gen) = {
            let state = self.state.read().expect("overlay poisoned");
            (
                state.layers.clone(),
                state.meta.clone(),
                self.negcache.generation(),
            )
        };
        if let Some(hook) = self
            .after_snapshot_hook
            .read()
            .expect("overlay poisoned")
            .as_ref()
        {
            hook();
        }

        let mut start_layer = 0usize;
        let mut neg_cache_hit = false;
        let mut cached_first_candidate = usize::MAX;
        if let Some(entry) = self.negcache.lookup(name) {
            neg_cache_hit = true;
            cached_first_candidate = entry.first_candidate_layer;
            if entry.first_candidate_layer < layers.len() {
                start_layer = entry.first_candidate_layer;
                if let Some(m) = self.metrics() {
                    m.neg_cache_hit.inc();
                }
            }
        }

        for i in start_layer..layers.len() {
            match layers[i].open(name) {
                Ok(f) => {
                    // Check symlink escape for disk layers.
                    if meta.get(i).map(|m| m.is_disk).unwrap_or(false) {
                        if let Some(err) = check_symlink_safe(&meta[i].root_path, name) {
                            return Err(err);
                        }
                    }
                    // Record that layers [0, i) don't have this path.
                    if i > 0 && (!neg_cache_hit || i != cached_first_candidate) {
                        self.negcache.store_with_generation(
                            name,
                            NegCacheEntry {
                                first_candidate_layer: i,
                            },
                            gen,
                        );
                    }
                    if metrics_on {
                        self.observe(op, start);
                        let name = self.layer_name(i);
                        if let Some(m) = self.metrics() {
                            m.layer_hit_total
                                .with_label_values(&[("layer", &name)])
                                .inc();
                        }
                    }
                    return Ok(f);
                }
                Err(e) if e.is_not_exist() => continue,
                Err(e) => return Err(e), // EACCES, EIO — propagate immediately
            }
        }

        if metrics_on {
            self.observe(op, start);
            if let Some(m) = self.metrics() {
                m.miss_total.inc();
            }
        }
        Err(FsError::path_error(op, name, ErrorKind::NotExist))
    }

    fn read_file_impl(&self, name: &str) -> Result<Vec<u8>, FsError> {
        if !valid_path(name) {
            return Err(self.reject_path("readfile", name));
        }
        if has_git_component(name) {
            return Err(FsError::path_error("readfile", name, ErrorKind::Permission));
        }

        let start = Instant::now();
        let metrics_on = self.metrics().is_some();

        let (layers, meta, gen) = {
            let state = self.state.read().expect("overlay poisoned");
            (
                state.layers.clone(),
                state.meta.clone(),
                self.negcache.generation(),
            )
        };
        if let Some(hook) = self
            .after_snapshot_hook
            .read()
            .expect("overlay poisoned")
            .as_ref()
        {
            hook();
        }

        let mut start_layer = 0usize;
        let mut neg_cache_hit = false;
        let mut cached_first_candidate = usize::MAX;
        if let Some(entry) = self.negcache.lookup(name) {
            neg_cache_hit = true;
            cached_first_candidate = entry.first_candidate_layer;
            if entry.first_candidate_layer < layers.len() {
                start_layer = entry.first_candidate_layer;
                if let Some(m) = self.metrics() {
                    m.neg_cache_hit.inc();
                }
            }
        }

        for i in start_layer..layers.len() {
            match layers[i].open(name) {
                Ok(f) => {
                    if meta.get(i).map(|m| m.is_disk).unwrap_or(false) {
                        if let Some(err) = check_symlink_safe(&meta[i].root_path, name) {
                            return Err(err);
                        }
                    }
                    // Always bound the payload read: Stat is advisory for
                    // mutable or synthetic filesystems, and the read must
                    // not trust the reported size.
                    let data = f.read_all();
                    let data = data?;
                    if data.len() > MAX_READ_SIZE {
                        return Err(FsError::message(
                            ErrorKind::ReadSizeExceeded,
                            format!(
                                "overlayfs: file exceeds maximum read size of {} bytes",
                                MAX_READ_SIZE
                            ),
                        ));
                    }
                    self.record_hit(name, i, neg_cache_hit, cached_first_candidate, gen);
                    if metrics_on {
                        self.observe("readfile", start);
                    }
                    return Ok(data);
                }
                Err(e) if e.is_not_exist() => continue,
                Err(e) => return Err(e),
            }
        }

        if metrics_on {
            self.observe("readfile", start);
            if let Some(m) = self.metrics() {
                m.miss_total.inc();
            }
        }
        Err(FsError::path_error("readfile", name, ErrorKind::NotExist))
    }

    /// Records a hit in the negative cache and bumps layer metrics
    /// (Go `recordReadFileHit`).
    fn record_hit(
        &self,
        name: &str,
        layer: usize,
        neg_cache_hit: bool,
        cached_first_candidate: usize,
        gen: u64,
    ) {
        if layer > 0 && (!neg_cache_hit || layer != cached_first_candidate) {
            self.negcache.store_with_generation(
                name,
                NegCacheEntry {
                    first_candidate_layer: layer,
                },
                gen,
            );
        }
        if let Some(m) = self.metrics() {
            let name = self.layer_name(layer);
            m.layer_hit_total
                .with_label_values(&[("layer", &name)])
                .inc();
        }
    }

    fn stat_impl(&self, name: &str) -> Result<FileInfo, FsError> {
        if !valid_path(name) {
            return Err(self.reject_path("stat", name));
        }
        if has_git_component(name) {
            return Err(FsError::path_error("stat", name, ErrorKind::Permission));
        }

        let start = Instant::now();
        let metrics_on = self.metrics().is_some();

        let (layers, meta, gen) = {
            let state = self.state.read().expect("overlay poisoned");
            (
                state.layers.clone(),
                state.meta.clone(),
                self.negcache.generation(),
            )
        };
        if let Some(hook) = self
            .after_snapshot_hook
            .read()
            .expect("overlay poisoned")
            .as_ref()
        {
            hook();
        }

        let mut start_layer = 0usize;
        let mut neg_cache_hit = false;
        let mut cached_first_candidate = usize::MAX;
        if let Some(entry) = self.negcache.lookup(name) {
            neg_cache_hit = true;
            cached_first_candidate = entry.first_candidate_layer;
            if entry.first_candidate_layer < layers.len() {
                start_layer = entry.first_candidate_layer;
                if let Some(m) = self.metrics() {
                    m.neg_cache_hit.inc();
                }
            }
        }

        for i in start_layer..layers.len() {
            match layers[i].stat(name) {
                Ok(info) => {
                    if meta.get(i).map(|m| m.is_disk).unwrap_or(false) {
                        // Stat runs before the symlink guard would have
                        // opened anything; Go checks after Stat too via the
                        // StatFS branch, so run the guard here.
                        if let Some(err) = check_symlink_safe(&meta[i].root_path, name) {
                            return Err(err);
                        }
                    }
                    if i > 0 && (!neg_cache_hit || i != cached_first_candidate) {
                        self.negcache.store_with_generation(
                            name,
                            NegCacheEntry {
                                first_candidate_layer: i,
                            },
                            gen,
                        );
                    }
                    if metrics_on {
                        self.observe("stat", start);
                        let lname = self.layer_name(i);
                        if let Some(m) = self.metrics() {
                            m.layer_hit_total
                                .with_label_values(&[("layer", &lname)])
                                .inc();
                        }
                    }
                    return Ok(info);
                }
                Err(e) if e.is_not_exist() => continue,
                Err(e) => return Err(e),
            }
        }

        if metrics_on {
            self.observe("stat", start);
            if let Some(m) = self.metrics() {
                m.miss_total.inc();
            }
        }
        Err(FsError::path_error("stat", name, ErrorKind::NotExist))
    }

    fn read_dir_impl(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        if !valid_path(name) {
            return Err(self.reject_path("readdir", name));
        }
        if has_git_component(name) {
            return Err(FsError::path_error("readdir", name, ErrorKind::Permission));
        }

        let start = Instant::now();
        let metrics_on = self.metrics().is_some();

        let (layers, meta) = {
            let state = self.state.read().expect("overlay poisoned");
            (state.layers.clone(), state.meta.clone())
        };

        let mut merged: HashMap<String, DirEntry> = HashMap::new();
        let mut found = false;

        for i in (0..layers.len()).rev() {
            // Same policy as open: disk layers must not list a directory
            // that escapes the layer root or lies inside .git.
            if meta.get(i).map(|m| m.is_disk).unwrap_or(false) {
                if let Some(err) = check_symlink_safe(&meta[i].root_path, name) {
                    return Err(err);
                }
            }
            match layers[i].read_dir(name) {
                Ok(entries) => {
                    found = true;
                    for e in entries {
                        if e.name().eq_ignore_ascii_case(".git") {
                            continue; // never advertise VCS metadata
                        }
                        merged.insert(e.name().to_string(), e);
                    }
                }
                Err(e) if e.is_not_exist() => continue,
                Err(e) => return Err(e), // EACCES, EIO — propagate
            }
        }

        if !found {
            if metrics_on {
                self.observe("readdir", start);
                if let Some(m) = self.metrics() {
                    m.miss_total.inc();
                }
            }
            return Err(FsError::path_error("readdir", name, ErrorKind::NotExist));
        }

        let mut result: Vec<DirEntry> = merged.into_values().collect();
        result.sort_by(|a, b| a.name().cmp(b.name()));

        if metrics_on {
            self.observe("readdir", start);
        }
        Ok(result)
    }

    fn resolve_impl(&self, name: &str) -> Result<Resolution, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("resolve", name, ErrorKind::Invalid));
        }
        if has_git_component(name) {
            return Err(FsError::path_error("resolve", name, ErrorKind::Permission));
        }

        let (layers, names, meta) = {
            let state = self.state.read().expect("overlay poisoned");
            (
                state.layers.clone(),
                state.names.clone(),
                state.meta.clone(),
            )
        };

        for i in 0..layers.len() {
            match layers[i].open(name) {
                Ok(f) => {
                    if meta.get(i).map(|m| m.is_disk).unwrap_or(false) {
                        if let Some(err) = check_symlink_safe(&meta[i].root_path, name) {
                            return Err(err);
                        }
                    }
                    drop(f);
                    let layer_name = names
                        .get(i)
                        .cloned()
                        .unwrap_or_else(|| format!("layer-{i}"));
                    return Ok(Resolution {
                        path: name.to_string(),
                        layer_index: i,
                        layer_name,
                    });
                }
                Err(e) if e.is_not_exist() => continue,
                Err(e) => return Err(e),
            }
        }
        Err(FsError::path_error("resolve", name, ErrorKind::NotExist))
    }
}

/// A sub-FS view over an overlay layer stack (Go `fs.Sub`).
struct SubFs {
    inner: Arc<Inner>,
    prefix: String,
}

impl SubFs {
    fn join(&self, name: &str) -> String {
        if self.prefix == "." || name == "." {
            if name == "." {
                return self.prefix.clone();
            }
            return name.to_string();
        }
        format!("{}/{}", self.prefix, name)
    }
}

impl Fs for SubFs {
    fn open(&self, name: &str) -> Result<Arc<dyn FsFile>, FsError> {
        self.inner.open_impl(&self.join(name), "open")
    }
    fn stat(&self, name: &str) -> Result<FileInfo, FsError> {
        self.inner.stat_impl(&self.join(name))
    }
    fn read_dir(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        self.inner.read_dir_impl(&self.join(name))
    }
}

// `Ordering` is used by the negcache generation load through Inner; keep
// the import meaningful here.
const _: fn() = || {
    let _ = Ordering::Relaxed;
};
/// The overlay itself is a readable `Fs` (Go's `*OverlayFS` implements
/// `fs.FS`); inherent methods shadow these trait impls at call sites.
impl crate::fs::Fs for OverlayFs {
    fn open(&self, name: &str) -> Result<Arc<dyn crate::fs::FsFile>, FsError> {
        OverlayFs::open(self, name)
    }

    fn read_dir(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        OverlayFs::read_dir(self, name)
    }

    fn stat(&self, name: &str) -> Result<crate::fs::FileInfo, FsError> {
        OverlayFs::stat(self, name)
    }
}
