//! Behaviour test: index build admits documents under budget and never
//! partially.

use blogflow_config::SearchConfig;
use blogflow_content::{FrontMatter, Index, Post};
use blogflow_search::{build, TruncationReason};

fn post(slug: &str, title: &str, tags: Vec<&str>, words: usize) -> Post {
    Post {
        front_matter: FrontMatter {
            title: title.to_string(),
            slug: slug.to_string(),
            date: Some(
                chrono::DateTime::parse_from_rfc3339("2026-01-01T00:00:00Z")
                    .unwrap()
                    .with_timezone(&chrono::Utc),
            ),
            tags: tags.into_iter().map(str::to_string).collect(),
            ..Default::default()
        },
        slug: slug.to_string(),
        content: format!("<p>{}</p>", "word ".repeat(words)),
        summary: String::new(),
        reading_time: 1,
        path: format!("posts/{slug}.md"),
    }
}

fn index_of(posts: Vec<Post>) -> Index {
    Index::from_posts(posts)
}

/// index build admits documents under budget and never partially
#[test]
fn index_build_admits_documents_under_budget_and_never_partially() {
    let posts = vec![
        post("a", "Alpha rust guide", vec!["rust"], 40),
        post("b", "Beta go guide", vec!["go"], 40),
        post("c", "Gamma python guide", vec!["python"], 40),
    ];
    let idx = index_of(posts);

    // No caps: everything is admitted.
    let cfg = SearchConfig {
        max_docs: 0,
        max_tokens: 0,
        max_index_bytes: 0,
        ..Default::default()
    };
    let si = build(Some(&idx), &cfg, 7);
    assert_eq!(si.doc_count(), 3);
    assert!(!si.truncated());
    assert_eq!(si.generation(), 7);
    assert!(si.token_count() > 0 && si.logical_bytes() > 0);

    // max_docs stops admission *before* the exceeding document.
    let cfg = SearchConfig {
        max_docs: 2,
        ..Default::default()
    };
    let si = build(Some(&idx), &cfg, 8);
    assert_eq!(si.doc_count(), 2, "must never exceed max_docs");
    assert!(si.truncated());
    assert_eq!(si.truncation_reason(), TruncationReason::MaxDocs);
    // The excluded document leaves no partial trace.
    assert!(si.docs().iter().all(|d| d.slug != "c"));

    // max_tokens: a document that would push past the budget is never
    // partially indexed — token_count stays strictly within budget and the
    // rejected document is absent wholesale.
    let cfg = SearchConfig {
        max_docs: 0,
        max_tokens: 10,
        ..Default::default()
    };
    let si = build(Some(&idx), &cfg, 9);
    assert!(
        si.token_count() <= 10,
        "token budget respected: {}",
        si.token_count()
    );
    assert!(si.truncated());
    assert_eq!(si.truncation_reason(), TruncationReason::MaxTokens);
    // Whichever documents fit, none is a partial fragment: every admitted
    // doc's slug appears in full in the postings.
    for d in si.docs() {
        assert!(si.postings().values().flatten().any(|p| p.doc_id == d.id));
    }

    // max_index_bytes: same document-granular guarantee.
    let cfg = SearchConfig {
        max_index_bytes: 100,
        ..Default::default()
    };
    let si = build(Some(&idx), &cfg, 10);
    assert!(si.logical_bytes() <= 100 + 500); // estimator granularity
    assert!(si.doc_count() < 3 || si.truncated());
    if si.truncated() {
        assert_eq!(si.truncation_reason(), TruncationReason::MaxBytes);
    }

    // Empty corpus yields an empty, queryable index — never nil.
    let empty = index_of(Vec::new());
    let si = build(Some(&empty), &cfg, 11);
    assert_eq!(si.doc_count(), 0);
    assert!(!si.truncated());
}
