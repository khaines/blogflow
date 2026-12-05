//! Behaviour tests: best-effort scanning and index ordering.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_content::{Renderer, RendererOptions, ScanOptions, Scanner};
use blogflow_overlayfs::{Fs, MemFs};

fn renderer() -> Renderer {
    Renderer::new(RendererOptions::default())
}

fn memfs(files: Vec<(&str, &str)>) -> Arc<dyn Fs> {
    let mut map = BTreeMap::new();
    for (name, body) in files {
        map.insert(name.to_string(), body.as_bytes().to_vec());
    }
    Arc::new(MemFs::new(map))
}

/// scan collects parse errors and slug conflicts without failing
#[test]
fn scan_collects_parse_errors_and_slug_conflicts_without_failing() {
    let fs = memfs(vec![
        (
            "posts/good.md",
            "---\ntitle: \"Good\"\ndate: 2026-01-01\n---\n\nBody\n",
        ),
        // Front-matter with a disallowed slug: parse error, collected.
        (
            "posts/bad-slug.md",
            "---\nslug: \"a/b\"\ndate: 2026-01-02\n---\n\nBody\n",
        ),
        // Two posts sharing an explicit slug: conflict, collected.
        (
            "posts/dupe-a.md",
            "---\nslug: \"same\"\ndate: 2026-01-03\n---\n\nA\n",
        ),
        (
            "posts/dupe-b.md",
            "---\nslug: \"same\"\ndate: 2026-01-04\n---\n\nB\n",
        ),
        // A page whose slug collides with the surviving post slug.
        (
            "pages/collide.md",
            "---\ntitle: \"Collide\"\nslug: \"same\"\n---\n\nP\n",
        ),
    ]);

    let scanner = Scanner::new(renderer(), "posts", "pages", 200);
    let idx = scanner
        .scan(&fs, &ScanOptions { best_effort: true })
        .expect("best-effort scan must not fail");

    // The good post and the first dupe survived; the rest were skipped
    // with errors collected, never fatal.
    assert_eq!(
        idx.posts.len(),
        2,
        "{:?}",
        idx.posts.iter().map(|p| &p.slug).collect::<Vec<_>>()
    );
    assert!(idx.by_slug.contains_key("good"));
    assert!(idx.by_slug.contains_key("same"));

    let errs = idx.errors();
    assert!(!errs.is_empty(), "errors must be collected");
    assert!(
        errs.iter().any(|e| e.contains("slug")),
        "slug conflict collected: {errs:?}"
    );

    // Strict mode fails loudly instead.
    let strict = scanner.scan(&fs, &ScanOptions { best_effort: false });
    assert!(strict.is_err(), "strict mode must surface the conflict");
}

/// posts sort by date descending and pages by weight then title
#[test]
fn posts_sort_by_date_descending_and_pages_by_weight_then_title() {
    let fs = memfs(vec![
        (
            "posts/old.md",
            "---\ntitle: \"Old\"\ndate: 2025-01-01\n---\n\nOld\n",
        ),
        (
            "posts/new.md",
            "---\ntitle: \"New\"\ndate: 2026-06-01\n---\n\nNew\n",
        ),
        (
            "posts/mid.md",
            "---\ntitle: \"Mid\"\ndate: 2025-06-01\n---\n\nMid\n",
        ),
        // Pages: weight asc, then lowercased title.
        ("pages/b.md", "---\ntitle: \"Beta\"\nweight: 2\n---\n\nB\n"),
        ("pages/a.md", "---\ntitle: \"alpha\"\nweight: 1\n---\n\nA\n"),
        ("pages/c.md", "---\ntitle: \"Alpha\"\nweight: 1\n---\n\nC\n"),
    ]);

    let scanner = Scanner::new(renderer(), "posts", "pages", 200);
    let idx = scanner
        .scan(&fs, &ScanOptions { best_effort: true })
        .expect("scan");

    let dates: Vec<String> = idx
        .posts
        .iter()
        .map(|p| p.front_matter.date.unwrap().format("%Y-%m-%d").to_string())
        .collect();
    assert_eq!(
        dates,
        vec!["2026-06-01", "2025-06-01", "2025-01-01"],
        "{dates:?}"
    );

    let titles: Vec<String> = idx
        .pages
        .iter()
        .map(|p| p.front_matter.title.clone())
        .collect();
    // weight 1 before weight 2; among weight 1, "Alpha" (case-insensitive)
    // ties are broken by lowercased title — both sort before "Beta".
    assert_eq!(titles, vec!["alpha", "Alpha", "Beta"], "{titles:?}");
}
