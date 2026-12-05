//! Credential redaction helpers (port of `internal/gitops/redact.go`).

/// Removes URL userinfo (`scheme://user:pass@`) from arbitrary text.
pub fn redact_credentials(s: &str) -> String {
    // Matches ([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^/\r\n"\\]|\\.)*@
    let mut out = String::with_capacity(s.len());
    let bytes: Vec<char> = s.chars().collect();
    let mut i = 0;
    while i < bytes.len() {
        // Try to start a scheme match at i.
        if bytes[i].is_ascii_alphabetic() {
            if let Some((scheme_len, at)) = match_userinfo(&bytes, i) {
                out.push_str(&bytes[i..i + scheme_len].iter().collect::<String>());
                out.push_str("[REDACTED]@");
                i = at + 1;
                continue;
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    out
}

/// Returns (scheme_prefix_len_including_://, index_of_at) when a userinfo
/// section starts at `start`.
fn match_userinfo(bytes: &[char], start: usize) -> Option<(usize, usize)> {
    let n = bytes.len();
    let mut j = start;
    // scheme
    while j < n && (bytes[j].is_ascii_alphanumeric() || matches!(bytes[j], '+' | '-' | '.')) {
        j += 1;
    }
    if j == start || j + 3 > n || bytes[j..j + 3] != [':', '/', '/'] {
        return None;
    }
    let scheme_prefix_len = j + 3 - start;
    j += 3;
    // scan until unescaped '@' or a terminator
    while j < n {
        match bytes[j] {
            '@' => return Some((scheme_prefix_len, j)),
            '/' | '\n' | '\r' | '"' | '\\' => return None,
            _ => j += 1,
        }
    }
    None
}

/// Strips embedded credentials from a URL for safe logging.
pub fn sanitize_url(raw: &str) -> String {
    redact_credentials(raw)
}
