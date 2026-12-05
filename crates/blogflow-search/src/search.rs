//! Query execution (port of `internal/search/search.go`): weighted TF-IDF
//! ranking with quantized scores, pagination, and on-demand plain-text
//! excerpts centered on the first term match.

use std::collections::BTreeSet;

use unicode_normalization::UnicodeNormalization;

use crate::index::SearchIndex;
use crate::tokenizer::{is_token_rune, parse_query_terms};

/// The rounding granularity applied to scores before sorting.
const SCORE_QUANTUM: f64 = 1e6;

/// Typed errors returned by [`SearchIndex::search`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SearchError {
    /// The route is registered but this generation's search index is nil.
    IndexUnavailable,
    /// The query has more unique normalized terms than max_query_terms.
    QueryTooComplex,
}

impl std::fmt::Display for SearchError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            SearchError::IndexUnavailable => write!(f, "search index unavailable"),
            SearchError::QueryTooComplex => write!(f, "search query too complex"),
        }
    }
}

impl std::error::Error for SearchError {}

/// Controls pagination for a query.
#[derive(Debug, Clone, Default)]
pub struct SearchOptions {
    /// Per-page window; defaults to cfg.max_results when <= 0.
    pub limit: i64,
    /// (page-1) * limit.
    pub offset: i64,
}

/// A single ranked hit rendered by the search template.
#[derive(Debug, Clone)]
pub struct SearchResult {
    /// Post title.
    pub title: String,
    /// Post slug.
    pub slug: String,
    /// Post URL (`/posts/{slug}`).
    pub url: String,
    /// Post date.
    pub date: chrono::DateTime<chrono::Utc>,
    /// Plain-text excerpt.
    pub excerpt: String,
    /// Ordering metadata; not shown by the default result body.
    pub score: f64,
    /// Post tags.
    pub tags: Vec<String>,
}

/// The full result of a query for one page.
#[derive(Debug, Clone)]
pub struct SearchResponse {
    /// The raw query.
    pub query: String,
    /// The ranked page of results.
    pub results: Vec<SearchResult>,
    /// Total matching documents.
    pub total: usize,
    /// The 1-based page number.
    pub page: usize,
    /// Total pages.
    pub total_pages: usize,
    /// Wall time of the query.
    pub duration: std::time::Duration,
    /// Whether the index was published truncated.
    pub truncated: bool,
}

struct Scored {
    doc_id: u32,
    quantized: f64,
}

fn quantize(score: f64) -> f64 {
    (score * SCORE_QUANTUM).round() / SCORE_QUANTUM
}

fn total_pages(total: usize, limit: i64) -> usize {
    if limit <= 0 {
        return 1;
    }
    let pages = total.div_ceil(limit as usize);
    pages.max(1)
}

fn collapse_whitespace(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// Returns a plain-text excerpt of up to `length` runes, centered on the
/// first query-term match.
pub fn make_excerpt(plain: &str, term_set: &BTreeSet<String>, length: i64) -> String {
    if length <= 0 {
        return String::new();
    }
    let length = length as usize;
    let display = collapse_whitespace(&plain.nfc().collect::<String>());
    if display.is_empty() {
        return String::new();
    }
    let runes: Vec<char> = display.chars().collect();
    let total = runes.len();

    let match_rune = first_match_rune_index(&runes, term_set);
    let mut start_rune = match_rune.map_or(0, |m| m.saturating_sub(length / 2));
    let mut end_rune = start_rune + length;
    if end_rune > total {
        end_rune = total;
        start_rune = end_rune.saturating_sub(length);
    }

    let mut b = String::new();
    if start_rune > 0 {
        b.push('…');
    }
    b.extend(runes[start_rune..end_rune].iter());
    if end_rune < total {
        b.push('…');
    }
    b
}

/// Returns the rune index at which the first token matching any query term
/// begins, or `None`.
fn first_match_rune_index(runes: &[char], term_set: &BTreeSet<String>) -> Option<usize> {
    if term_set.is_empty() {
        return None;
    }
    let token_at = |start: usize, end: usize| -> Option<usize> {
        let token: String = runes[start..end].iter().collect();
        term_set.contains(&token.to_lowercase()).then_some(start)
    };
    let mut start: Option<usize> = None;
    for (i, c) in runes.iter().enumerate() {
        if is_token_rune(*c) {
            if start.is_none() {
                start = Some(i);
            }
            continue;
        }
        if let Some(s) = start.take() {
            if let Some(hit) = token_at(s, i) {
                return Some(hit);
            }
        }
    }
    if let Some(s) = start {
        return token_at(s, runes.len());
    }
    None
}

impl SearchIndex {
    /// Executes a query against the index. `src` is the same-generation
    /// content index used only to re-derive excerpts for the current page.
    pub fn search(
        &self,
        src: Option<&blogflow_content::Index>,
        query: &str,
        opts: SearchOptions,
    ) -> Result<SearchResponse, SearchError> {
        let start = std::time::Instant::now();
        let mut limit = opts.limit;
        if limit <= 0 {
            limit = self.cfg().max_results;
        }
        if limit <= 0 {
            limit = 20;
        }
        let offset = opts.offset.max(0);

        let terms = parse_query_terms(query);
        if terms.len() as i64 > self.cfg().max_query_terms {
            return Err(SearchError::QueryTooComplex);
        }

        let ranked = self.rank(&terms);
        let total = ranked.len();
        let tp = total_pages(total, limit);
        let page = (offset as usize / limit as usize) + 1;

        let mut results = Vec::new();
        if (offset as usize) < total {
            let end = (offset as usize + limit as usize).min(total);
            let term_set: BTreeSet<String> = terms.into_iter().collect();
            for s in &ranked[offset as usize..end] {
                let doc = &self.docs()[s.doc_id as usize];
                let excerpt = src
                    .and_then(|src| src.by_slug.get(&doc.slug))
                    .map(|post| {
                        make_excerpt(&post.plain_text(), &term_set, self.cfg().excerpt_length)
                    })
                    .unwrap_or_default();
                results.push(SearchResult {
                    title: doc.title.clone(),
                    slug: doc.slug.clone(),
                    url: format!("/posts/{}", doc.slug),
                    date: doc.date,
                    excerpt,
                    score: s.quantized,
                    tags: doc.tags.clone(),
                });
            }
        }

        Ok(SearchResponse {
            query: query.to_string(),
            results,
            total,
            page,
            total_pages: tp,
            duration: start.elapsed(),
            truncated: self.truncated(),
        })
    }

    /// Scores all documents matching any query term, sorted by quantized
    /// score descending, then date descending, then slug ascending.
    fn rank(&self, terms: &[String]) -> Vec<Scored> {
        if terms.is_empty() {
            return Vec::new();
        }
        let n = self.docs().len();
        let mut scores: std::collections::BTreeMap<u32, f64> = std::collections::BTreeMap::new();

        for t in terms {
            let Some(postings) = self.postings().get(t) else {
                continue;
            };
            let df = *self.doc_freq().get(t).unwrap_or(&0);
            let idf = ((n + 1) as f64 / (df + 1) as f64 + 1.0).ln();
            for p in postings {
                *scores.entry(p.doc_id).or_insert(0.0) += idf * p.field.weight() * p.tf as f64;
            }
        }

        let mut ranked: Vec<Scored> = scores
            .into_iter()
            .map(|(doc_id, sc)| Scored {
                doc_id,
                quantized: quantize(sc),
            })
            .collect();
        ranked.sort_by(|a, b| {
            b.quantized
                .partial_cmp(&a.quantized)
                .unwrap_or(std::cmp::Ordering::Equal)
                .then_with(|| {
                    let da = self.docs()[a.doc_id as usize].date;
                    let db = self.docs()[b.doc_id as usize].date;
                    db.cmp(&da).then_with(|| {
                        self.docs()[a.doc_id as usize]
                            .slug
                            .cmp(&self.docs()[b.doc_id as usize].slug)
                    })
                })
        });
        ranked
    }
}
