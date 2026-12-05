//! Unicode-aware search tokenizer (port of `internal/search/tokenizer.go`).
//!
//! Canonical v1 normalization: Unicode NFC followed by lower-casing.
//! Tokens are maximal runs of letters and digits; everything else is a
//! delimiter. No regular expressions (ReDoS-safe).

use unicode_general_category::get_general_category;
use unicode_normalization::UnicodeNormalization;

/// Applies the canonical search normalization: NFC then lower-case.
pub fn normalize(s: &str) -> String {
    s.nfc().collect::<String>().to_lowercase()
}

/// Reports whether `c` is part of a token (letter or digit).
pub fn is_token_rune(c: char) -> bool {
    matches!(
        get_general_category(c),
        unicode_general_category::GeneralCategory::UppercaseLetter
            | unicode_general_category::GeneralCategory::LowercaseLetter
            | unicode_general_category::GeneralCategory::TitlecaseLetter
            | unicode_general_category::GeneralCategory::ModifierLetter
            | unicode_general_category::GeneralCategory::OtherLetter
            | unicode_general_category::GeneralCategory::DecimalNumber
    )
}

fn tokenize_into(dst: &mut Vec<String>, normalized: &str) {
    let mut start: Option<usize> = None;
    for (i, c) in normalized.char_indices() {
        if is_token_rune(c) {
            if start.is_none() {
                start = Some(i);
            }
            continue;
        }
        if let Some(s) = start.take() {
            dst.push(normalized[s..i].to_string());
        }
    }
    if let Some(s) = start {
        dst.push(normalized[s..].to_string());
    }
}

/// Splits an already-normalized string into tokens.
pub fn tokenize_normalized(normalized: &str) -> Vec<String> {
    let mut out = Vec::new();
    tokenize_into(&mut out, normalized);
    out
}

/// Normalizes then tokenizes a raw string.
pub fn tokenize(s: &str) -> Vec<String> {
    tokenize_normalized(&normalize(s))
}

/// Normalizes, tokenizes, de-duplicates, and lexicographically sorts the
/// query's terms so score accumulation is deterministic.
pub fn parse_query_terms(q: &str) -> Vec<String> {
    let raw = tokenize(q);
    if raw.is_empty() {
        return Vec::new();
    }
    let mut terms: Vec<String> = raw;
    terms.sort();
    terms.dedup();
    terms
}

/// Trims surrounding whitespace and applies the canonical normalization.
pub fn normalize_query(raw: &str) -> String {
    normalize(raw.trim())
}

/// Returns the number of runes in `s`.
pub fn rune_len(s: &str) -> usize {
    s.chars().count()
}

/// Returns the number of unique normalized terms in a raw query.
pub fn count_query_terms(q: &str) -> usize {
    parse_query_terms(q).len()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_tokenize() {
        assert_eq!(tokenize("Hello, World!"), vec!["hello", "world"]);
        assert_eq!(tokenize("go 1.22"), vec!["go", "1", "22"]);
        assert!(tokenize("  …  ").is_empty());
    }

    #[test]
    fn test_parse_query_terms_dedups_and_sorts() {
        assert_eq!(parse_query_terms("go go rust"), vec!["go", "rust"]);
        assert!(parse_query_terms("   ").is_empty());
    }

    #[test]
    fn test_normalize_query() {
        assert_eq!(normalize_query("  CAFÉ "), "café");
        assert_eq!(rune_len("héllo"), 5);
        assert_eq!(count_query_terms("Go RUST go"), 2);
    }
}
