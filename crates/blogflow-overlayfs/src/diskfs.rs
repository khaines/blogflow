//! Disk-backed layer: the Go `os.DirFS` equivalent.
//!
//! Directory handles returned by [`DiskFs::open`] hide `.git` entries from
//! listings, mirroring Go's `hideGitInDir` wrapper (callers such as
//! `http.FileServerFS` list directories through the handle `Open` returns).

use std::fs;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use crate::error::{ErrorKind, FsError};
use crate::fs::{DirEntry, FileInfo, Fs, FsFile};
use crate::path::valid_path;

/// A filesystem rooted at a directory on disk.
#[derive(Clone)]
pub struct DiskFs {
    root: PathBuf,
}

impl DiskFs {
    /// Creates a layer rooted at `root`.
    pub fn new(root: impl Into<PathBuf>) -> Self {
        Self { root: root.into() }
    }

    /// The layer root.
    pub fn root(&self) -> &Path {
        &self.root
    }

    fn join(&self, name: &str) -> PathBuf {
        if name == "." {
            self.root.clone()
        } else {
            self.root.join(name)
        }
    }

    fn io_error(op: &'static str, name: &str, err: &std::io::Error) -> FsError {
        let kind = match err.kind() {
            std::io::ErrorKind::NotFound => ErrorKind::NotExist,
            std::io::ErrorKind::PermissionDenied => ErrorKind::Permission,
            _ => ErrorKind::Other,
        };
        FsError::message(
            kind,
            format!("overlayfs: {op} {name}: {err}"),
        )
    }
}

impl Fs for DiskFs {
    fn open(&self, name: &str) -> Result<Arc<dyn FsFile>, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("open", name, ErrorKind::Invalid));
        }
        let path = self.join(name);
        // os.DirFS open follows symlinks; classify by the resolved type.
        let meta = match fs::metadata(&path) {
            Ok(m) => m,
            Err(e) => return Err(Self::io_error("open", name, &e)),
        };
        if meta.is_dir() {
            Ok(Arc::new(DiskDir {
                name: base_name(name),
                path,
            }))
        } else {
            Ok(Arc::new(DiskFile {
                name: base_name(name),
                path,
            }))
        }
    }

    fn stat(&self, name: &str) -> Result<FileInfo, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("stat", name, ErrorKind::Invalid));
        }
        let path = self.join(name);
        // os.DirFS Stat follows symlinks.
        let meta = fs::metadata(&path).map_err(|e| Self::io_error("stat", name, &e))?;
        Ok(FileInfo::new(
            base_name(name),
            meta.len(),
            meta.is_dir(),
        ))
    }

    fn read_dir(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("readdir", name, ErrorKind::Invalid));
        }
        let path = self.join(name);
        let entries =
            fs::read_dir(&path).map_err(|e| Self::io_error("readdir", name, &e))?;
        let mut out: Vec<DirEntry> = Vec::new();
        for entry in entries {
            let entry = entry.map_err(|e| Self::io_error("readdir", name, &e))?;
            // fs.ReadDir semantics: is_dir from the entry's file type
            // (symlinks are not dirs), and the result is sorted by name.
            let is_dir = entry.file_type().map(|t| t.is_dir()).unwrap_or(false);
            out.push(DirEntry::new(entry.file_name().to_string_lossy().into_owned(), is_dir));
        }
        out.sort_by(|a, b| a.name().cmp(b.name()));
        Ok(out)
    }
}

fn base_name(name: &str) -> String {
    match name.rsplit_once('/') {
        Some((_, base)) => base.to_string(),
        None => name.to_string(),
    }
}

#[derive(Debug)]
struct DiskFile {
    name: String,
    path: PathBuf,
}

impl FsFile for DiskFile {
    fn stat(&self) -> Result<FileInfo, FsError> {
        let meta = fs::metadata(&self.path).map_err(|e| {
            FsError::message(ErrorKind::Other, format!("overlayfs: stat {}: {e}", self.path.display()))
        })?;
        Ok(FileInfo::new(
            self.name.clone(),
            meta.len(),
            meta.is_dir(),
        ))
    }
    fn read_all(&self) -> Result<Vec<u8>, FsError> {
        fs::read(&self.path).map_err(|e| {
            FsError::message(
                if e.kind() == std::io::ErrorKind::NotFound {
                    ErrorKind::NotExist
                } else {
                    ErrorKind::Other
                },
                format!("overlayfs: read {}: {e}", self.path.display()),
            )
        })
    }
    fn read_dir(&self) -> Result<Vec<DirEntry>, FsError> {
        Err(FsError::path_error("readdir", &self.name, ErrorKind::Invalid))
    }
}

/// A directory handle whose `read_dir` omits `.git` (Go `gitHidingDir`).
#[derive(Debug)]
struct DiskDir {
    name: String,
    path: PathBuf,
}

impl FsFile for DiskDir {
    fn stat(&self) -> Result<FileInfo, FsError> {
        let meta = fs::metadata(&self.path).map_err(|e| {
            FsError::message(
                ErrorKind::Other,
                format!("overlayfs: stat {}: {e}", self.path.display()),
            )
        })?;
        Ok(FileInfo::new(
            self.name.clone(),
            meta.len(),
            meta.is_dir(),
        ))
    }
    fn read_all(&self) -> Result<Vec<u8>, FsError> {
        Err(FsError::path_error("read", &self.name, ErrorKind::Invalid))
    }
    fn read_dir(&self) -> Result<Vec<DirEntry>, FsError> {
        let entries = fs::read_dir(&self.path).map_err(|e| {
            FsError::message(
                ErrorKind::Other,
                format!("overlayfs: readdir {}: {e}", self.path.display()),
            )
        })?;
        let mut out: Vec<DirEntry> = Vec::new();
        for entry in entries {
            let entry = entry.map_err(|e| {
                FsError::message(
                    ErrorKind::Other,
                    format!("overlayfs: readdir {}: {e}", self.path.display()),
                )
            })?;
            let name = entry.file_name().to_string_lossy().into_owned();
            if name.eq_ignore_ascii_case(".git") {
                continue; // never advertise VCS metadata through handles
            }
            let is_dir = entry.file_type().map(|t| t.is_dir()).unwrap_or(false);
            out.push(DirEntry::new(name, is_dir));
        }
        out.sort_by(|a, b| a.name().cmp(b.name()));
        Ok(out)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicU64, Ordering};

    static COUNTER: AtomicU64 = AtomicU64::new(0);

    fn temp_dir(tag: &str) -> PathBuf {
        let n = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "blogflow-overlayfs-test-{tag}-{}-{n}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn test_diskfs_open_stat_read() {
        let dir = temp_dir("basic");
        fs::write(dir.join("a.txt"), b"hello").unwrap();
        fs::create_dir(dir.join("sub")).unwrap();

        let disk = DiskFs::new(dir.clone());
        let f = disk.open("a.txt").unwrap();
        assert_eq!(f.read_all().unwrap(), b"hello");
        assert!(!f.stat().unwrap().is_dir());
        assert!(disk.stat("sub").unwrap().is_dir());
        assert!(disk.open("missing").unwrap_err().is_not_exist());
        assert!(disk.open("/abs").unwrap_err().is_invalid());

        fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn test_diskfs_read_dir_sorted() {
        let dir = temp_dir("sorted");
        fs::create_dir_all(dir.join("dir")).unwrap();
        fs::write(dir.join("dir").join("z.txt"), b"z").unwrap();
        fs::write(dir.join("dir").join("a.txt"), b"a").unwrap();

        let disk = DiskFs::new(dir.clone());
        let entries = disk.read_dir("dir").unwrap();
        let names: Vec<&str> = entries.iter().map(|e| e.name()).collect();
        assert_eq!(names, ["a.txt", "z.txt"]);

        fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn test_diskfs_open_dir_handle_hides_git() {
        let dir = temp_dir("githide");
        fs::create_dir(dir.join(".git")).unwrap();
        fs::write(dir.join("ok.css"), b"body{}").unwrap();

        let disk = DiskFs::new(dir.clone());
        let f = disk.open(".").unwrap();
        let entries = f.read_dir().unwrap();
        let names: Vec<&str> = entries.iter().map(|e| e.name()).collect();
        assert_eq!(names, ["ok.css"]);
        // The raw read_dir does not hide .git (only handles do, matching Go).
        let raw = disk.read_dir(".").unwrap();
        assert!(raw.iter().any(|e| e.name() == ".git"));

        fs::remove_dir_all(&dir).unwrap();
    }
}