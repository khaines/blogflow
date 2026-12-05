//! The `io/fs`-equivalent trait surface: [`Fs`], [`FsFile`], [`DirEntry`],
//! [`FileInfo`].

use std::sync::Arc;

use crate::error::{ErrorKind, FsError};

/// One directory entry (Go `fs.DirEntry`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DirEntry {
    name: String,
    is_dir: bool,
}

impl DirEntry {
    /// Builds an entry.
    pub fn new(name: impl Into<String>, is_dir: bool) -> Self {
        Self {
            name: name.into(),
            is_dir,
        }
    }

    /// The entry's base name.
    pub fn name(&self) -> &str {
        &self.name
    }

    /// Whether the entry is a directory.
    pub fn is_dir(&self) -> bool {
        self.is_dir
    }
}

/// File metadata (the subset of Go `fs.FileInfo` this port exposes).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FileInfo {
    name: String,
    size: u64,
    is_dir: bool,
}

impl FileInfo {
    /// Builds file info.
    pub fn new(name: impl Into<String>, size: u64, is_dir: bool) -> Self {
        Self {
            name: name.into(),
            size,
            is_dir,
        }
    }

    /// The base name.
    pub fn name(&self) -> &str {
        &self.name
    }

    /// The size in bytes.
    pub fn size(&self) -> u64 {
        self.size
    }

    /// Whether this is a directory.
    pub fn is_dir(&self) -> bool {
        self.is_dir
    }
}

/// An open file handle (Go `fs.File`).
pub trait FsFile: Send + Sync + std::fmt::Debug {
    /// Metadata for the open file (Go `fs.File.Stat`).
    fn stat(&self) -> Result<FileInfo, FsError>;

    /// Reads the entire file (Go `io.ReadAll` on the handle).
    fn read_all(&self) -> Result<Vec<u8>, FsError>;

    /// Lists the directory this handle refers to. Implementations that are
    /// not directories return an error.
    fn read_dir(&self) -> Result<Vec<DirEntry>, FsError>;
}

/// A filesystem (Go `fs.FS` + `fs.StatFS` + `fs.ReadFileFS` + `fs.ReadDirFS`).
///
/// Layer implementations (`MemFs`, `DiskFs`, `SubFs`, `OverlayFs`) satisfy
/// this trait. `stat` and `read_dir` have default open-based implementations
/// matching Go's fallback when a layer does not implement `StatFS` /
/// `ReadDirFS`.
pub trait Fs: Send + Sync {
    /// Opens `name` (fs.FS-clean path: `"."` or slash-separated valid
    /// elements). Returns [`ErrorKind::Invalid`] for invalid paths and
    /// [`ErrorKind::NotExist`] when the layer lacks the path.
    fn open(&self, name: &str) -> Result<Arc<dyn FsFile>, FsError>;

    /// Stats `name`. Default: open and stat (Go's non-`StatFS` fallback).
    fn stat(&self, name: &str) -> Result<FileInfo, FsError> {
        let f = self.open(name)?;
        f.stat()
    }

    /// Lists directory `name` (fs.ReadDir semantics: sorted by name).
    /// Default: open and list through the handle.
    fn read_dir(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        let f = self.open(name)?;
        let info = f.stat()?;
        if !info.is_dir() {
            return Err(FsError::path_error("readdir", name, ErrorKind::Invalid));
        }
        f.read_dir()
    }
}
