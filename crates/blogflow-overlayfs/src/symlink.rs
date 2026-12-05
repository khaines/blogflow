//! Symlink escape guard (Go `checkSymlinkSafe`): defense-in-depth for
//! platforms without openat2/RESOLVE_BENEATH. Verifies the opened path has
//! not escaped the layer root via symlink, and refuses any path that is, or
//! resolves to, something inside a `.git` directory.

use std::path::{Component, Path, PathBuf};

use crate::error::{ErrorKind, FsError};
use crate::path::has_git_component;

/// Returns `Some(err)` when `name` must not be served from the disk layer
/// rooted at `root`. `None` means safe (or a non-disk layer with an empty
/// root, or a path that does not exist in this layer — Go allows
/// fallthrough in that case).
pub(crate) fn check_symlink_safe(root: &str, name: &str) -> Option<FsError> {
    if root.is_empty() {
        return None; // non-disk layer, skip check
    }
    if has_git_component(name) {
        return Some(FsError::path_error("open", name, ErrorKind::Permission));
    }
    let full_path = Path::new(root).join(name);
    let resolved = match std::fs::canonicalize(&full_path) {
        Ok(r) => r,
        Err(e) => {
            // Path doesn't exist in this layer — not a symlink issue,
            // allow fallthrough to the next layer.
            if e.kind() == std::io::ErrorKind::NotFound {
                return None;
            }
            return Some(FsError::message(
                ErrorKind::Other,
                format!("overlayfs: resolve {}: {e}", full_path.display()),
            ));
        }
    };

    // Verify the resolved path is still under root.
    let resolved_str = resolved.to_string_lossy();
    if resolved_str != root
        && !resolved_str.starts_with(&format!("{root}{}", std::path::MAIN_SEPARATOR))
    {
        return Some(FsError::path_error("open", name, ErrorKind::Invalid));
    }

    // Refuse paths that resolve inside a .git directory.
    if let Some(rel) = lexical_rel(Path::new(root), &resolved) {
        if has_git_component(&rel) {
            return Some(FsError::path_error("open", name, ErrorKind::Permission));
        }
    }
    None
}

/// Lexical relative path from `root` to `target`, Go `filepath.Rel` style:
/// cancel the common component prefix and prefix the remainder with `..`
/// components. Returns `None` when either path is relative-vs-absolute
/// mismatched in a way Go would refuse (both inputs here are the same
/// flavor in practice).
fn lexical_rel(root: &Path, target: &Path) -> Option<String> {
    let root_abs = root.is_absolute();
    let target_abs = target.is_absolute();
    if root_abs != target_abs {
        return None;
    }
    let root_parts: Vec<Component> = root.components().collect();
    let target_parts: Vec<Component> = target.components().collect();
    let mut i = 0;
    while i < root_parts.len() && i < target_parts.len() && root_parts[i] == target_parts[i] {
        i += 1;
    }
    let mut out: Vec<String> = Vec::new();
    for _ in i..root_parts.len() {
        out.push("..".to_string());
    }
    for part in &target_parts[i..] {
        out.push(part.as_os_str().to_string_lossy().into_owned());
    }
    if out.is_empty() {
        return Some(".".to_string());
    }
    Some(out.join("/"))
}

/// The canonicalized root of a disk layer, or `None` when the path does not
/// exist (used by `OverlayFs::new_from_paths`).
#[allow(dead_code)]
pub(crate) fn resolve_root(path: &Path) -> std::io::Result<PathBuf> {
    std::fs::canonicalize(path)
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
            "blogflow-overlayfs-symlink-{tag}-{}-{n}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn test_check_symlink_safe_rejects_escape_from_overlay() {
        // Ported from symlink_escape_test.go
        // TestCheckSymlinkSafe_RejectsEscapeFromOverlay.
        let overlay_root = temp_dir("escape");
        fs::create_dir(overlay_root.join("theme")).unwrap();

        let abs_temp = std::fs::canonicalize(std::env::temp_dir()).unwrap();
        std::os::unix::fs::symlink(&abs_temp, overlay_root.join("theme/etc-passwd")).unwrap();

        let err = check_symlink_safe(
            &overlay_root.to_string_lossy(),
            "theme/etc-passwd",
        );
        assert!(err.is_some(), "expected symlink escape to be rejected");
        let err = err.unwrap();
        assert!(err.is_permission() || err.is_invalid());

        fs::remove_dir_all(&overlay_root).unwrap();
    }

    #[test]
    fn test_check_symlink_safe_allows_empty_root() {
        assert!(check_symlink_safe("", "foo.txt").is_none());
    }

    #[test]
    fn test_check_symlink_safe_handles_nonexistent_path() {
        let overlay_root = temp_dir("nonexistent");
        assert!(
            check_symlink_safe(&overlay_root.to_string_lossy(), "does-not-exist.txt").is_none()
        );
        fs::remove_dir_all(&overlay_root).unwrap();
    }

    #[test]
    fn test_check_symlink_safe_rejects_root_symlink_escape() {
        let overlay_root = temp_dir("rootsym");
        let abs_temp = std::fs::canonicalize(std::env::temp_dir()).unwrap();
        std::os::unix::fs::symlink(&abs_temp, overlay_root.join("escape")).unwrap();

        let err = check_symlink_safe(&overlay_root.to_string_lossy(), "escape");
        assert!(err.is_some(), "expected root symlink escape rejection");

        fs::remove_dir_all(&overlay_root).unwrap();
    }

    #[test]
    fn test_check_symlink_safe_rejects_nested_chain_escape() {
        let overlay_root = temp_dir("chain");
        fs::create_dir_all(overlay_root.join("chain")).unwrap();
        fs::create_dir_all(overlay_root.join("leaf")).unwrap();
        fs::write(overlay_root.join("leaf/file.txt"), b"safe").unwrap();

        // leaf -> linkTarget (safe, stays inside overlay)
        std::os::unix::fs::symlink(overlay_root.join("leaf"), overlay_root.join("chain/leaf"))
            .unwrap();

        // inside-overlay -> outside
        let abs_temp = std::fs::canonicalize(std::env::temp_dir()).unwrap();
        std::os::unix::fs::symlink(&abs_temp, overlay_root.join("leaf/escape")).unwrap();

        let err = check_symlink_safe(&overlay_root.to_string_lossy(), "chain/leaf/escape");
        assert!(
            err.is_some(),
            "expected nested chain escape to be rejected"
        );

        fs::remove_dir_all(&overlay_root).unwrap();
    }

    #[test]
    fn test_check_symlink_safe_allows_safe_symlink() {
        let overlay_root = temp_dir("safe");
        fs::write(overlay_root.join("target.txt"), b"safe content").unwrap();
        std::os::unix::fs::symlink("target.txt", overlay_root.join("link.txt")).unwrap();

        // Canonicalized root keeps the resolved path under root.
        let root = std::fs::canonicalize(&overlay_root).unwrap();
        assert!(check_symlink_safe(&root.to_string_lossy(), "link.txt").is_none());

        fs::remove_dir_all(&overlay_root).unwrap();
    }

    #[test]
    fn test_lexical_rel() {
        assert_eq!(
            lexical_rel(Path::new("/a/b"), Path::new("/a/b/c/d")),
            Some("c/d".to_string())
        );
        assert_eq!(
            lexical_rel(Path::new("/a/b"), Path::new("/a/b")),
            Some(".".to_string())
        );
        assert_eq!(
            lexical_rel(Path::new("/a/b"), Path::new("/a/c")),
            Some("../c".to_string())
        );
        assert_eq!(lexical_rel(Path::new("a"), Path::new("/a")), None);
    }
}