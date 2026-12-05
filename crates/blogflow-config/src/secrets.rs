//! Raw-byte secret and YAML anchor/alias scans (port of
//! `scanForSecrets` / `scanForAnchorsAliases` in
//! `internal/config/loader.go`).

use regex::Regex;

use crate::config::SecretInYamlError;

/// `(pattern, description)` pairs scanned against raw YAML bytes before
/// parsing (Go `secretPatterns`).
fn secret_patterns() -> &'static [(Regex, &'static str)] {
    use std::sync::OnceLock;
    static PATTERNS: OnceLock<Vec<(Regex, &'static str)>> = OnceLock::new();
    PATTERNS.get_or_init(|| {
        let defs = [
            (
                r"ghp_[A-Za-z0-9]{36}",
                "GitHub personal access token (ghp_)",
            ),
            (r"gho_[A-Za-z0-9]", "GitHub OAuth token (gho_)"),
            (r"ghu_[A-Za-z0-9]", "GitHub user-to-server token (ghu_)"),
            (r"ghs_[A-Za-z0-9]", "GitHub server-to-server token (ghs_)"),
            (r"ghr_[A-Za-z0-9]", "GitHub refresh token (ghr_)"),
            (
                r"github_pat_[A-Za-z0-9]",
                "GitHub fine-grained PAT (github_pat_)",
            ),
            (r"glpat-[A-Za-z0-9]", "GitLab token (glpat-)"),
            (r"xoxb-[A-Za-z0-9]", "Slack bot token (xoxb-)"),
            (r"xoxp-[A-Za-z0-9]", "Slack user token (xoxp-)"),
            (r"sk-[A-Za-z0-9]{20,}", "API key (sk-)"),
            (r"-----BEGIN.*PRIVATE KEY-----", "private key"),
            (r"AKIA[0-9A-Z]{16}", "AWS access key"),
            (
                r"\$\{BLOGFLOW_\w+\}",
                "env var placeholder in YAML (use env vars directly)",
            ),
            (r"dsn://", "DSN connection string (dsn://)"),
            (r"postgres://", "PostgreSQL connection string (postgres://)"),
            (r"mysql://", "MySQL connection string (mysql://)"),
            (r"redis://", "Redis connection string (redis://)"),
            (
                r"(?im)^\s*\w*(password|secret|token|credential|apikey|api_key)\w*\s*:\s*\S",
                "sensitive YAML key with inline value",
            ),
        ];
        defs.iter()
            .map(|(p, d)| (Regex::new(p).expect("valid secret pattern"), *d))
            .collect()
    })
}

/// Rejects a YAML file containing a value matching a known secret pattern.
pub fn scan_for_secrets(data: &[u8]) -> Result<(), SecretInYamlError> {
    let text = String::from_utf8_lossy(data);
    for (re, desc) in secret_patterns() {
        if re.is_match(&text) {
            return Err(SecretInYamlError {
                field: "yaml content".to_string(),
                pattern: (*desc).to_string(),
            });
        }
    }
    Ok(())
}

fn is_word_char(c: u8) -> bool {
    c.is_ascii_alphanumeric() || c == b'_'
}

/// Rejects YAML containing bare anchor (`&`) or alias (`*`) tokens to
/// prevent billion-laughs attacks; characters inside quoted strings are
/// not flagged, nor are comments.
pub fn scan_for_anchors_aliases(data: &[u8]) -> Result<(), String> {
    for line in data.split(|b| *b == b'\n') {
        let stripped = trim_ascii(line);
        if stripped.is_empty() || stripped[0] == b'#' {
            continue;
        }
        let mut in_single = false;
        let mut in_double = false;
        for (i, &ch) in stripped.iter().enumerate() {
            match ch {
                b'\'' if !in_double => in_single = !in_single,
                b'"' if !in_single => in_double = !in_double,
                b'&' | b'*' if !in_single && !in_double => {
                    let prev_ok = i == 0
                        || stripped[i - 1] == b' '
                        || stripped[i - 1] == b'\t'
                        || stripped[i - 1] == b':';
                    let next_ok = i + 1 < stripped.len() && is_word_char(stripped[i + 1]);
                    if prev_ok && next_ok {
                        let kind = if ch == b'*' { "alias" } else { "anchor" };
                        return Err(format!(
                            "YAML {kind} detected in config file — anchors and aliases are not allowed"
                        ));
                    }
                }
                _ => {}
            }
        }
    }
    Ok(())
}

fn trim_ascii(line: &[u8]) -> &[u8] {
    let start = line
        .iter()
        .position(|b| !b.is_ascii_whitespace())
        .unwrap_or(line.len());
    let end = line
        .iter()
        .rposition(|b| !b.is_ascii_whitespace())
        .map_or(start, |e| e + 1);
    &line[start..end]
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_scan_for_secrets() {
        assert!(scan_for_secrets(b"site:\n  title: hello\n").is_ok());
        let err =
            scan_for_secrets(b"token: ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n").unwrap_err();
        assert!(err.to_string().contains("GitHub personal access token"));
        let err = scan_for_secrets(b"base_url: ${BLOGFLOW_SITE_BASE_URL}\n").unwrap_err();
        assert!(err.pattern.contains("env var placeholder"));
        let err = scan_for_secrets(b"webhook:\n  secret: abc\n").unwrap_err();
        assert!(err.pattern.contains("sensitive YAML key"));
    }

    #[test]
    fn test_scan_for_anchors_aliases() {
        assert!(scan_for_anchors_aliases(b"site:\n  title: a & b\n").is_ok());
        assert!(scan_for_anchors_aliases(b"x: &anchor val\n").is_err());
        assert!(scan_for_anchors_aliases(b"x: *alias\n").is_err());
        assert!(scan_for_anchors_aliases(b"# &comment\nx: &a v\n").is_err());
        assert!(scan_for_anchors_aliases(b"x: \"&a\"\n").is_ok());
    }
}
