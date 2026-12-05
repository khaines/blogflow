//! Behaviour test: queries exceeding complexity limits are rejected.

use blogflow_config::SearchConfig;
use blogflow_content::{FrontMatter, Index, Post};
use blogflow_search::{build, SearchError, SearchOptions};

fn post(slug: &str, title: &str, body: &str) -> Post {
    Post {
        front_matter: FrontMatter {
            title: title.to_string(),
            slug: slug.to_string(),
            date: Some(
                chrono::DateTime::parse_from_rfc3339("2026-01-01T00:00:00Z")
                    .unwrap()
                    .with_timezone(&chrono::Utc),
            ),
            tags: vec!["go".to_string()],
            ..Default::default()
        },
        slug: slug.to_string(),
        content: format!("<p>{body}</p>"),
        summary: String::new(),
        reading_time: 1,
        path: format!("posts/{slug}.md"),
    }
}

fn index_of(posts: Vec<Post>) -> Index {
    Index::from_posts(posts)
}

#[test]
fn queries_exceeding_complexity_limits_are_rejected() {
    let idx = index_of(vec![
        post(
            "rust-guide",
            "Rust guide",
            "ownership and borrowing in rust",
        ),
        post("go-guide", "Go guide", "concurrency in go with channels"),
    ]);
    let cfg = SearchConfig {
        max_query_terms: 3,
        excerpt_length: 40,
        ..Default::default()
    };
    let si = build(Some(&idx), &cfg, 1);

    // A query within the term budget ranks and paginates.
    let resp = si
        .search(Some(&idx), "rust ownership", SearchOptions::default())
        .expect("valid query");
    assert_eq!(resp.total, 1);
    assert_eq!(resp.results[0].slug, "rust-guide");
    assert_eq!(resp.results[0].url, "/posts/rust-guide");
    // Excerpt is centered on the term match, plain text, no HTML.
    assert!(resp.results[0].excerpt.to_lowercase().contains("rust"));
    assert!(!resp.results[0].excerpt.contains('<'));

    // Duplicate terms collapse: "go go" scores like "go".
    let one = si
        .search(Some(&idx), "go", SearchOptions::default())
        .unwrap();
    let dup = si
        .search(Some(&idx), "go go go", SearchOptions::default())
        .unwrap();
    assert_eq!(one.total, dup.total);

    // More unique terms than max_query_terms → 400-class error.
    let err = si
        .search(
            Some(&idx),
            "rust go concurrency channels borrowing",
            SearchOptions::default(),
        )
        .expect_err("too many terms must be rejected");
    assert_eq!(err, SearchError::QueryTooComplex);

    // Unknown terms still return a valid empty response (not an error).
    let resp = si
        .search(Some(&idx), "nonexistentterm", SearchOptions::default())
        .unwrap();
    assert_eq!(resp.total, 0);
    assert!(resp.results.is_empty());
}
