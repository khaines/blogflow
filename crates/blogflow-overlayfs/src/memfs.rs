//! In-memory layer: the Go `fstest.MapFS` / `embed.FS` equivalent
//! (`BTreeMap<String, Vec<u8>>`).

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use crate::error::{ErrorKind, FsError};
use crate::fs::{DirEntry, FileInfo, Fs, FsFile};
use crate::path::valid_path;

type Files = Arc<Mutex<BTreeMap<String, Vec<u8>>>>;

/// An in-memory filesystem: path → file contents. A path is a directory
/// when it is `"."` or when some other key starts with `"<name>/"`.
///
/// Mirrors `fstest.MapFS` semantics used by the Go tests: the root always
/// lists (even when empty), a non-root directory that no key falls under
/// reports `NotExist`, and listing does NOT hide `.git` (the overlay
/// filters VCS metadata from listings, and only disk-backed open handles
/// hide it — matching Go's `hideGitInDir` for disk layers only).
#[derive(Default)]
pub struct MemFs {
    files: Files,
}

impl MemFs {
    /// Builds a filesystem from an existing map.
    pub fn new(files: BTreeMap<String, Vec<u8>>) -> Self {
        Self {
            files: Arc::new(Mutex::new(files)),
        }
    }

    /// Inserts or replaces a file (Go tests mutate `MapFS` after
    /// construction).
    pub fn insert(&self, name: &str, data: Vec<u8>) {
        self.files
            .lock()
            .expect("memfs poisoned")
            .insert(name.to_string(), data);
    }

    fn get(&self, name: &str) -> Option<Vec<u8>> {
        self.files
            .lock()
            .expect("memfs poisoned")
            .get(name)
            .cloned()
    }

    fn is_dir(&self, name: &str) -> bool {
        if name == "." {
            return true;
        }
        let files = self.files.lock().expect("memfs poisoned");
        let prefix = format!("{name}/");
        files.keys().any(|k| k.starts_with(&prefix))
    }
}

fn base_name(name: &str) -> String {
    match name.rsplit_once('/') {
        Some((_, base)) => base.to_string(),
        None => name.to_string(),
    }
}

/// Collects sorted directory entries for `dir` ("" means root) out of a
/// snapshot of the file map.
fn collect_entries(files: &BTreeMap<String, Vec<u8>>, dir: &str) -> Result<Vec<DirEntry>, FsError> {
    if dir != "." && !files.keys().any(|k| k.starts_with(&format!("{dir}/"))) {
        return Err(FsError::path_error("readdir", dir, ErrorKind::NotExist));
    }
    let mut entries: BTreeMap<String, bool> = BTreeMap::new();
    for key in files.keys() {
        let rest = if dir == "." {
            key.as_str()
        } else {
            match key.strip_prefix(&format!("{dir}/")) {
                Some(rest) => rest,
                None => continue,
            }
        };
        let mut parts = rest.splitn(2, '/');
        let child = parts.next().unwrap_or("");
        let deeper = parts.next().is_some();
        let is_dir = *entries.get(child).unwrap_or(&false) || deeper;
        entries.insert(child.to_string(), is_dir);
    }
    Ok(entries
        .into_iter()
        .map(|(n, is_dir)| DirEntry::new(n, is_dir))
        .collect())
}

impl Fs for MemFs {
    fn open(&self, name: &str) -> Result<Arc<dyn FsFile>, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("open", name, ErrorKind::Invalid));
        }
        if let Some(data) = self.get(name) {
            return Ok(Arc::new(MemFile {
                name: name.to_string(),
                data,
            }));
        }
        if self.is_dir(name) {
            return Ok(Arc::new(MemDir {
                name: name.to_string(),
                files: Arc::clone(&self.files),
                dir: name.to_string(),
            }));
        }
        Err(FsError::path_error("open", name, ErrorKind::NotExist))
    }

    fn stat(&self, name: &str) -> Result<FileInfo, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("stat", name, ErrorKind::Invalid));
        }
        if let Some(data) = self.get(name) {
            return Ok(FileInfo::new(base_name(name), data.len() as u64, false));
        }
        if self.is_dir(name) {
            return Ok(FileInfo::new(base_name(name), 0, true));
        }
        Err(FsError::path_error("stat", name, ErrorKind::NotExist))
    }

    fn read_dir(&self, name: &str) -> Result<Vec<DirEntry>, FsError> {
        if !valid_path(name) {
            return Err(FsError::path_error("readdir", name, ErrorKind::Invalid));
        }
        let files = self.files.lock().expect("memfs poisoned");
        collect_entries(&files, name)
    }
}

#[derive(Debug)]
struct MemFile {
    name: String,
    data: Vec<u8>,
}

impl FsFile for MemFile {
    fn stat(&self) -> Result<FileInfo, FsError> {
        Ok(FileInfo::new(
            self.name.clone(),
            self.data.len() as u64,
            false,
        ))
    }
    fn read_all(&self) -> Result<Vec<u8>, FsError> {
        Ok(self.data.clone())
    }
    fn read_dir(&self) -> Result<Vec<DirEntry>, FsError> {
        Err(FsError::path_error(
            "readdir",
            &self.name,
            ErrorKind::Invalid,
        ))
    }
}

#[derive(Debug)]
struct MemDir {
    name: String,
    files: Files,
    dir: String,
}

impl FsFile for MemDir {
    fn stat(&self) -> Result<FileInfo, FsError> {
        Ok(FileInfo::new(self.name.clone(), 0, true))
    }
    fn read_all(&self) -> Result<Vec<u8>, FsError> {
        Err(FsError::path_error("read", &self.name, ErrorKind::Invalid))
    }
    fn read_dir(&self) -> Result<Vec<DirEntry>, FsError> {
        let files = self.files.lock().expect("memfs poisoned");
        collect_entries(&files, &self.dir)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_memfs_open_and_fallback() {
        let fs = MemFs::new(BTreeMap::from([(
            "templates/post.html".to_string(),
            b"theme-post".to_vec(),
        )]));
        let f = fs.open("templates/post.html").unwrap();
        assert_eq!(f.read_all().unwrap(), b"theme-post");
        assert!(fs.open("missing.txt").unwrap_err().is_not_exist());
        assert!(fs.open("/etc/passwd").unwrap_err().is_invalid());
    }

    #[test]
    fn test_memfs_read_dir_sorted() {
        let fs = MemFs::new(BTreeMap::from([
            ("dir/zebra.html".to_string(), b"z".to_vec()),
            ("dir/alpha.html".to_string(), b"a".to_vec()),
            ("dir/sub/deep.html".to_string(), b"d".to_vec()),
        ]));
        let entries = fs.read_dir("dir").unwrap();
        let names: Vec<(&str, bool)> = entries.iter().map(|e| (e.name(), e.is_dir())).collect();
        assert_eq!(
            names,
            [("alpha.html", false), ("sub", true), ("zebra.html", false)]
        );
    }

    #[test]
    fn test_memfs_root_lists_even_when_empty() {
        let empty = MemFs::default();
        assert!(empty.read_dir(".").unwrap().is_empty());
        assert!(empty.read_dir("nope").unwrap_err().is_not_exist());
    }

    #[test]
    fn test_memfs_open_dir_and_stat() {
        let fs = MemFs::new(BTreeMap::from([("dir/a.txt".to_string(), b"a".to_vec())]));
        let info = fs.stat("dir").unwrap();
        assert!(info.is_dir());
        let f = fs.open("dir").unwrap();
        assert!(f.stat().unwrap().is_dir());
        let entries = f.read_dir().unwrap();
        assert_eq!(entries.len(), 1);
    }

    #[test]
    fn test_memfs_insert_after_construction() {
        let fs = MemFs::default();
        assert!(fs.open("x.txt").unwrap_err().is_not_exist());
        fs.insert("x.txt", b"hello".to_vec());
        let f = fs.open("x.txt").unwrap();
        assert_eq!(f.read_all().unwrap(), b"hello");
        assert!(!fs.stat("x.txt").unwrap().is_dir());
    }
}
