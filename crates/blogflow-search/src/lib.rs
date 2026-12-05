//! blogflow-search: port of the Go `internal/search` package —
//! Unicode-aware tokenizer, immutable weighted TF-IDF inverted index,
//! paginated query execution with plain-text excerpts, and the
//! `blogflow_search_*` metric families.

pub mod index;
pub mod metrics;
pub mod search;
pub mod tokenizer;

pub use index::{build, Field, Posting, SearchDoc, SearchIndex, TruncationReason};
pub use metrics::{SearchMetrics, STATUS_ERROR, STATUS_INVALID, STATUS_OK};
pub use search::{SearchError, SearchOptions, SearchResponse, SearchResult};
pub use tokenizer::{
    count_query_terms, normalize, normalize_query, rune_len, tokenize, tokenize_normalized,
};
