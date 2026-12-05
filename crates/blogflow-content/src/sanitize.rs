//! URL sanitization (port of `internal/content/sanitize.go`): only
//! http, https and mailto schemes survive in rendered links and images;
//! everything else becomes `#blocked`.

/// The only URL schemes permitted in rendered links and images.
pub fn is_safe_url(dest: &[u8]) -> bool {
    let s = String::from_utf8_lossy(dest).trim().to_string();
    if s.is_empty() || s.starts_with('#') {
        return true; // relative or fragment
    }
    if s.starts_with('/') && !s.starts_with("//") {
        return true; // root-relative only, not protocol-relative
    }
    if s.starts_with("//") {
        return false; // protocol-relative URL
    }
    match s.find(':') {
        None => true, // no scheme = relative URL
        Some(idx) => {
            let scheme = s[..idx].to_lowercase();
            matches!(scheme.as_str(), "http" | "https" | "mailto")
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_is_safe_url() {
        assert!(is_safe_url(b"https://example.com"));
        assert!(is_safe_url(b"http://example.com"));
        assert!(is_safe_url(b"mailto:a@b.c"));
        assert!(is_safe_url(b"/relative"));
        assert!(is_safe_url(b"#frag"));
        assert!(is_safe_url(b"plain"));
        assert!(!is_safe_url(b"javascript:alert(1)"));
        assert!(!is_safe_url(b"data:text/html,x"));
        assert!(!is_safe_url(b"//evil.com"));
    }
}
