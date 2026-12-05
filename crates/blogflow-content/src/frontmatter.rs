//! Front matter parsing (port of `internal/content/frontmatter.go`).
//!
//! YAML front matter delimited by `---` at the start of the file. Only
//! `.md` files reach this code; files without front matter are skipped
//! silently by the scanner.

use chrono::{DateTime, NaiveDate, TimeZone, Utc};
use serde::Deserialize;

/// Front matter size cap (Go `maxFrontMatterSize`).
pub const MAX_FRONT_MATTER_SIZE: usize = 64 * 1024; // 64 KB

/// Metadata from a markdown file's YAML front matter.
#[derive(Debug, Clone, Default, Deserialize)]
pub struct FrontMatter {
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub slug: String,
    #[serde(default, deserialize_with = "flex_date")]
    pub date: Option<DateTime<Utc>>,
    #[serde(default, deserialize_with = "flex_date")]
    pub updated: Option<DateTime<Utc>>,
    #[serde(default)]
    pub draft: bool,
    #[serde(default)]
    pub tags: Vec<String>,
    #[serde(default)]
    pub categories: Vec<String>,
    #[serde(default)]
    pub author: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub template: String,
    #[serde(default)]
    pub image: String,
    #[serde(default)]
    pub reading_time: i64,
    #[serde(default)]
    pub weight: i64,
}

/// A parsed markdown file: front matter (when present) plus body.
pub struct ParsedFile {
    /// Parsed front matter, or `None` when the file has no front matter.
    pub front_matter: Option<FrontMatter>,
    /// The markdown body.
    pub body: Vec<u8>,
}

/// Parsing failure (missing closing delimiter, oversize block, unsafe
/// scheme, bad slug/template, invalid YAML).
#[derive(Debug)]
pub struct FrontMatterError {
    /// Human-readable cause (Go `front matter: ...`).
    pub message: String,
}

impl std::fmt::Display for FrontMatterError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.message)
    }
}

impl std::error::Error for FrontMatterError {}

fn err(msg: impl Into<String>) -> FrontMatterError {
    FrontMatterError {
        message: msg.into(),
    }
}

/// Parses front matter from a file's bytes. Returns the parsed front
/// matter (or `None` when absent) and the body.
pub fn parse_front_matter(data: &[u8]) -> Result<ParsedFile, FrontMatterError> {
    if !data.starts_with(b"---") {
        return Ok(ParsedFile {
            front_matter: None,
            body: data.to_vec(),
        });
    }
    // Require --- followed by newline or EOF (reject ----, ---text, …).
    if data.len() > 3 && data[3] != b'\n' && data[3] != b'\r' {
        return Ok(ParsedFile {
            front_matter: None,
            body: data.to_vec(),
        });
    }
    let mut rest = &data[3..];
    if rest.first() == Some(&b'\n') {
        rest = &rest[1..];
    } else if rest.starts_with(b"\r\n") {
        rest = &rest[2..];
    }

    let end =
        find_closing_delimiter(rest).ok_or_else(|| err("front matter: missing closing ---"))?;
    let fm_data = &rest[..end];
    if fm_data.len() > MAX_FRONT_MATTER_SIZE {
        return Err(err(format!(
            "front matter: exceeds maximum size of {MAX_FRONT_MATTER_SIZE} bytes"
        )));
    }

    let mut body = &rest[end + 4..]; // skip \n---
    if body.first() == Some(&b'\n') {
        body = &body[1..];
    } else if body.starts_with(b"\r\n") {
        body = &body[2..];
    }

    let text = String::from_utf8_lossy(fm_data).into_owned();
    let mut fm: FrontMatter =
        serde_yaml::from_str(&text).map_err(|e| err(format!("front matter: {e}")))?;

    if !fm.image.is_empty() && !crate::sanitize::is_safe_url(fm.image.as_bytes()) {
        return Err(err("front matter: image URL uses disallowed scheme"));
    }
    if !fm.template.is_empty()
        && (fm.template.contains('/')
            || fm.template.contains('\\')
            || fm.template.contains("..")
            || fm.template.contains('\0'))
    {
        return Err(err(format!(
            "front matter: template must be a plain filename, got {:?}",
            fm.template
        )));
    }
    if !fm.slug.is_empty()
        && (fm.slug.contains('/')
            || fm.slug.contains('\\')
            || fm.slug.contains("..")
            || fm.slug.contains('\0'))
    {
        return Err(err(format!(
            "front matter: slug must be a plain path segment, got {:?}",
            fm.slug
        )));
    }
    fm.normalize();
    Ok(ParsedFile {
        front_matter: Some(fm),
        body: body.to_vec(),
    })
}

impl FrontMatter {
    fn normalize(&mut self) {
        // Go's yaml.v3 decodes `date: 2026-03-22` as a timestamp; the
        // flex_date deserializer already handles both shapes.
    }
}

/// Finds the first standalone `\n---` line (followed by `\n`, `\r\n` or
/// EOF). Returns the index of the `\n` that starts the delimiter.
fn find_closing_delimiter(data: &[u8]) -> Option<usize> {
    let mut offset = 0;
    loop {
        let idx = find_subslice(&data[offset..], b"\n---")? + offset;
        let after = idx + 4;
        if after >= data.len()
            || data[after] == b'\n'
            || (data[after] == b'\r' && after + 1 < data.len() && data[after + 1] == b'\n')
        {
            return Some(idx);
        }
        offset = idx + 1;
    }
}

fn find_subslice(hay: &[u8], needle: &[u8]) -> Option<usize> {
    hay.windows(needle.len()).position(|w| w == needle)
}

/// Accepts RFC 3339 timestamps and date-only (`2026-03-22`) values.
fn flex_date<'de, D>(d: D) -> Result<Option<DateTime<Utc>>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let s: Option<String> = Option::deserialize(d)?;
    let Some(s) = s else { return Ok(None) };
    let s = s.trim().to_string();
    if let Ok(t) = DateTime::parse_from_rfc3339(&s) {
        return Ok(Some(t.with_timezone(&Utc)));
    }
    if let Ok(date) = NaiveDate::parse_from_str(&s, "%Y-%m-%d") {
        let dt = date
            .and_hms_opt(0, 0, 0)
            .ok_or_else(|| serde::de::Error::custom("invalid date"))?;
        return Ok(Some(Utc.from_utc_datetime(&dt)));
    }
    Err(serde::de::Error::custom(format!(
        "cannot parse {s:?} as date (want RFC3339 or YYYY-MM-DD)"
    )))
}

/// Estimates reading time from word count (~200 words per minute).
pub fn reading_time_minutes(text: &str) -> i64 {
    let words = text.split_whitespace().count() as i64;
    (words / 200).max(1)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_parse_front_matter() {
        let data = b"---\ntitle: \"Hello\"\ndate: 2026-03-22\ntags: [go]\n---\n\nBody here\n";
        let p = parse_front_matter(data).unwrap();
        let fm = p.front_matter.unwrap();
        assert_eq!(fm.title, "Hello");
        assert_eq!(
            fm.date.unwrap().format("%Y-%m-%d").to_string(),
            "2026-03-22"
        );
        assert_eq!(p.body, b"\nBody here\n");

        // No front matter.
        let p = parse_front_matter(b"# Just markdown\n").unwrap();
        assert!(p.front_matter.is_none());

        // Missing closing delimiter is an error.
        assert!(parse_front_matter(b"---\ntitle: x\n").is_err());

        // Bad slug rejected.
        assert!(parse_front_matter(b"---\nslug: \"a/b\"\n---\nx\n").is_err());
    }
}
