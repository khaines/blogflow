//! Immutable in-memory inverted index (port of `internal/search/index.go`).
//!
//! Admission is document-granular and deterministic: posts are considered in
//! the scanner's post order (date descending) and admission stops before a
//! document that would exceed max_docs, max_tokens, or max_index_bytes. A
//! document is never partially indexed. Field weights: title 3.0, tag 2.0,
//! body 1.0; TF capped at 255.

use std::collections::{BTreeMap, BTreeSet};

use blogflow_config::SearchConfig;
use blogflow_content::Index as ContentIndex;

use crate::tokenizer::tokenize;

/// Which part of a post a posting came from.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Field {
    Title,
    Tag,
    Body,
}

impl Field {
    /// The scoring weight for the field.
    pub fn weight(self) -> f64 {
        match self {
            Field::Title => 3.0,
            Field::Tag => 2.0,
            Field::Body => 1.0,
        }
    }
}

/// One (document, field) contribution for a term.
#[derive(Debug, Clone, Copy)]
pub struct Posting {
    /// Document ID.
    pub doc_id: u32,
    /// min(rawCount, 255).
    pub tf: u8,
    /// Which field the posting came from.
    pub field: Field,
}

/// Retained metadata for one indexed post.
#[derive(Debug, Clone)]
pub struct SearchDoc {
    /// Document ID.
    pub id: u32,
    /// Post slug.
    pub slug: String,
    /// Post title.
    pub title: String,
    /// Post tags.
    pub tags: Vec<String>,
    /// Post date.
    pub date: chrono::DateTime<chrono::Utc>,
}

/// Names the cap that stopped admission when an index is published truncated.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TruncationReason {
    None,
    MaxDocs,
    MaxTokens,
    MaxBytes,
}

impl TruncationReason {
    /// The Prometheus label value.
    pub fn as_str(self) -> &'static str {
        match self {
            TruncationReason::None => "",
            TruncationReason::MaxDocs => "max_docs",
            TruncationReason::MaxTokens => "max_tokens",
            TruncationReason::MaxBytes => "max_index_bytes",
        }
    }
}

/// The fixed logical byte estimate charged per document.
const PER_DOC_OVERHEAD_BYTES: i64 = 16;
/// The logical byte estimate charged once per unique token.
const PER_TOKEN_OVERHEAD_BYTES: i64 = 48;

/// docBuild accumulates one candidate document's postings before admission.
struct DocBuild {
    title_tf: BTreeMap<String, u8>,
    tag_tf: BTreeMap<String, u8>,
    body_tf: BTreeMap<String, u8>,
    terms: BTreeSet<String>,
}

fn add_field(tf: &mut BTreeMap<String, u8>, terms: &mut BTreeSet<String>, tokens: Vec<String>) {
    for t in tokens {
        let e = tf.entry(t.clone()).or_insert(0);
        *e = e.saturating_add(1);
        terms.insert(t);
    }
}

fn build_doc(title: &str, tags: &[String], plain: &str) -> DocBuild {
    let mut d = DocBuild {
        title_tf: BTreeMap::new(),
        tag_tf: BTreeMap::new(),
        body_tf: BTreeMap::new(),
        terms: BTreeSet::new(),
    };
    add_field(&mut d.title_tf, &mut d.terms, tokenize(title));
    for tag in tags {
        add_field(&mut d.tag_tf, &mut d.terms, tokenize(tag));
    }
    add_field(&mut d.body_tf, &mut d.terms, tokenize(plain));
    d
}

/// An immutable inverted index over post title, tags, and body text.
pub struct SearchIndex {
    docs: Vec<SearchDoc>,
    postings: BTreeMap<String, Vec<Posting>>,
    doc_freq: BTreeMap<String, usize>,
    logical_bytes: i64,
    token_count: usize,
    truncated: bool,
    reason: TruncationReason,
    generation: u64,
    cfg: SearchConfig,
}

/// Builds a [`SearchIndex`] from the posts in `idx`. Never returns an error;
/// an empty corpus yields an empty, queryable index.
pub fn build(idx: Option<&ContentIndex>, cfg: &SearchConfig, generation: u64) -> SearchIndex {
    let _span = blogflow_otel::spans::start_span("search.IndexBuild", &[]);
    let mut si = SearchIndex {
        docs: Vec::new(),
        postings: BTreeMap::new(),
        doc_freq: BTreeMap::new(),
        logical_bytes: 0,
        token_count: 0,
        truncated: false,
        reason: TruncationReason::None,
        generation,
        cfg: cfg.clone(),
    };
    if let Some(idx) = idx {
        si.build_posts(&idx.posts);
    }
    si
}

impl SearchIndex {
    fn build_posts(&mut self, posts: &[blogflow_content::Post]) {
        for post in posts {
            let cand = build_doc(
                &post.front_matter.title,
                &post.front_matter.tags,
                &post.plain_text(),
            );
            let posting_count = cand.title_tf.len() + cand.tag_tf.len() + cand.body_tf.len();
            let delta = self.candidate_bytes(post, &cand);

            // Document-granular cap checks; a non-positive cap means unlimited.
            if self.cfg.max_docs > 0 && self.docs.len() as i64 >= self.cfg.max_docs {
                self.mark_truncated(TruncationReason::MaxDocs);
                return;
            }
            if self.cfg.max_tokens > 0
                && self.token_count as i64 + posting_count as i64 > self.cfg.max_tokens
            {
                self.mark_truncated(TruncationReason::MaxTokens);
                return;
            }
            if self.cfg.max_index_bytes > 0 && self.logical_bytes + delta > self.cfg.max_index_bytes
            {
                self.mark_truncated(TruncationReason::MaxBytes);
                return;
            }
            self.admit(post, cand, delta);
        }
    }

    fn candidate_bytes(&self, post: &blogflow_content::Post, cand: &DocBuild) -> i64 {
        let mut b =
            post.slug.len() as i64 + post.front_matter.title.len() as i64 + PER_DOC_OVERHEAD_BYTES;
        for tag in &post.front_matter.tags {
            b += tag.len() as i64;
        }
        let posting_count = cand.title_tf.len() + cand.tag_tf.len() + cand.body_tf.len();
        b += posting_count as i64 * 8;
        for term in &cand.terms {
            if !self.postings.contains_key(term) {
                b += term.len() as i64 + PER_TOKEN_OVERHEAD_BYTES;
            }
        }
        b
    }

    fn admit(&mut self, post: &blogflow_content::Post, cand: DocBuild, delta: i64) {
        let id = self.docs.len() as u32;
        self.docs.push(SearchDoc {
            id,
            slug: post.slug.clone(),
            title: post.front_matter.title.clone(),
            tags: post.front_matter.tags.clone(),
            date: post.front_matter.date.unwrap_or_default(),
        });
        self.add_postings(id, cand.title_tf, Field::Title);
        self.add_postings(id, cand.tag_tf, Field::Tag);
        self.add_postings(id, cand.body_tf, Field::Body);
        for term in cand.terms {
            *self.doc_freq.entry(term).or_insert(0) += 1;
        }
        self.logical_bytes += delta;
    }

    fn add_postings(&mut self, id: u32, tf: BTreeMap<String, u8>, field: Field) {
        // BTreeMap iteration is already sorted → deterministic construction.
        for (t, count) in tf {
            self.postings.entry(t).or_default().push(Posting {
                doc_id: id,
                tf: count,
                field,
            });
            self.token_count += 1;
        }
    }

    fn mark_truncated(&mut self, reason: TruncationReason) {
        self.truncated = true;
        if self.reason == TruncationReason::None {
            self.reason = reason;
        }
    }

    /// The content generation this index was built from.
    pub fn generation(&self) -> u64 {
        self.generation
    }
    /// The number of admitted documents.
    pub fn doc_count(&self) -> usize {
        self.docs.len()
    }
    /// The number of indexed posting entries.
    pub fn token_count(&self) -> usize {
        self.token_count
    }
    /// The conservative logical byte estimate of the active index.
    pub fn logical_bytes(&self) -> i64 {
        self.logical_bytes
    }
    /// Whether admission stopped early due to a cap.
    pub fn truncated(&self) -> bool {
        self.truncated
    }
    /// The first cap that triggered truncation (or `None` when complete).
    pub fn truncation_reason(&self) -> TruncationReason {
        self.reason
    }
    /// The admitted documents (read-only view for ranking/results).
    pub fn docs(&self) -> &[SearchDoc] {
        &self.docs
    }
    /// The postings map (read-only view for ranking).
    pub fn postings(&self) -> &BTreeMap<String, Vec<Posting>> {
        &self.postings
    }
    /// The document-frequency map (read-only view for ranking).
    pub fn doc_freq(&self) -> &BTreeMap<String, usize> {
        &self.doc_freq
    }
    /// The search configuration this index was built with.
    pub fn cfg(&self) -> &SearchConfig {
        &self.cfg
    }
}
