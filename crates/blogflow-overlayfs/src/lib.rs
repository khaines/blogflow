//! blogflow-overlayfs: port of the Go `internal/overlayfs` package.
//!
//! Layered filesystem where higher-priority layers shadow lower ones:
//! theme → content → config → embedded defaults, first match wins. Path
//! validation (absolute/traversal/invalid rejection), a 64 MiB per-read
//! cap, symlink-escape guards, a 16-shard approximate-LRU negative cache
//! with generation invalidation, and the `blogflow_overlay_*` metric
//! families (a no-op when no registry is injected).

pub mod diskfs;
pub mod error;
pub mod fs;
mod memfs;
mod metrics;
mod negcache;
mod overlayfs;
mod path;
mod symlink;

pub use diskfs::DiskFs;
pub use error::{ErrorKind, FsError};
pub use fs::{DirEntry, FileInfo, Fs, FsFile};
pub use memfs::MemFs;
pub use overlayfs::{OverlayFs, Resolution, MAX_READ_SIZE};
