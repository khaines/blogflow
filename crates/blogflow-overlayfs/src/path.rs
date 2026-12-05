//! Path validation helpers ported from Go's `io/fs.ValidPath`, the
//! overlay's `classifyInvalidPath`, and `hasGitComponent`.

/// Reports whether `name` is a valid fs.FS path (Go `fs.ValidPath`).
///
/// Valid: `"."`, or a slash-separated sequence of non-empty elements that
/// are neither `"."` nor `".."`. Leading `/`, empty elements (including
/// trailing `/` or `//`), `"."` and `".."` elements are rejected.
pub(crate) fn valid_path(name: &str) -> bool {
    if name == "." {
        return true;
    }
    let mut rest = name;
    loop {
        let idx = rest.find('/').unwrap_or(rest.len());
        let elem = &rest[..idx];
        if elem.is_empty() || elem == "." || elem == ".." {
            return false;
        }
        if idx == rest.len() {
            return true;
        }
        rest = &rest[idx + 1..];
    }
}

/// Returns a reason label for a rejected path (Go `classifyInvalidPath`):
/// `"absolute"` for a leading `/`, `"traversal"` for a `".."` or `"../"`-
/// prefixed component per the Go byte-scan logic, `"invalid"` otherwise.
pub(crate) fn classify_invalid_path(name: &str) -> &'static str {
    let bytes = name.as_bytes();
    if !bytes.is_empty() && bytes[0] == b'/' {
        return "absolute";
    }
    for i in 0..bytes.len() {
        if bytes[i] == b'.' && (i == 0 || bytes[i - 1] == b'/') {
            let rest = &name[i..];
            let rb = rest.as_bytes();
            if rest == ".." || (rb.len() > 2 && rb[1] == b'.' && rb[2] == b'/') {
                return "traversal";
            }
        }
    }
    "invalid"
}

/// Reports whether any element of the slash-separated path is `.git`
/// (case-insensitive, mirroring `strings.EqualFold` on ASCII).
pub(crate) fn has_git_component(name: &str) -> bool {
    name.split('/')
        .any(|elem| elem.eq_ignore_ascii_case(".git"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_has_git_component() {
        // Ported from git_dir_test.go TestHasGitComponent.
        for (name, want) in [
            (".git", true),
            (".git/config", true),
            ("a/.GIT/HEAD", true),
            ("static/.gitkeep", false),
            ("posts/git.md", false),
            ("a/b/c", false),
        ] {
            assert_eq!(has_git_component(name), want, "has_git_component({name:?})");
        }
    }

    #[test]
    fn test_valid_path() {
        assert!(valid_path("."));
        assert!(valid_path("templates/post.html"));
        assert!(!valid_path(""));
        assert!(!valid_path("/etc/passwd"));
        assert!(!valid_path(".."));
        assert!(!valid_path("../etc/passwd"));
        assert!(!valid_path("a//b"));
        assert!(!valid_path("a/"));
        assert!(!valid_path("a/.."));
        assert!(!valid_path("./a"));
        // NUL bytes are valid UTF-8 elements — fs.ValidPath accepts them
        // (the layers reject on lookup), matching Go.
        assert!(valid_path("templates/post\0.html"));
    }

    #[test]
    fn test_classify_invalid_path() {
        assert_eq!(classify_invalid_path("/absolute"), "absolute");
        assert_eq!(classify_invalid_path("../etc/passwd"), "traversal");
        assert_eq!(classify_invalid_path(".."), "traversal");
        assert_eq!(classify_invalid_path("a/../b"), "traversal");
        assert_eq!(classify_invalid_path(""), "invalid");
        assert_eq!(classify_invalid_path("templates\\post.html"), "invalid");
        assert_eq!(classify_invalid_path("./x"), "invalid");
        assert_eq!(classify_invalid_path("a/..x"), "invalid");
        // A dot-dot component not at a component start is not traversal.
        assert_eq!(classify_invalid_path("a..b"), "invalid");
    }
}
