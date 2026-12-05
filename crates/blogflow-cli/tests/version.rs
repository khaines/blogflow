//! Behaviour test: `blogflow version` prints the injected version,
//! commit and date.

/// version subcommand prints injected version commit and date
#[test]
fn version_subcommand_prints_injected_version_commit_and_date() {
    let out = blogflow_cli::version::version_string();

    // The line carries all three injected fields in the documented shape.
    assert!(
        out.starts_with("blogflow version "),
        "unexpected version line: {out}"
    );
    assert!(out.contains("commit:"), "missing commit field: {out}");
    assert!(out.contains("built:"), "missing built field: {out}");
    assert!(out.ends_with(')'), "unexpected version line: {out}");

    // The injected values come from the build-time environment; when no
    // injection happened the documented defaults apply.
    assert_eq!(
        blogflow_cli::version::VERSION,
        std::env::var("BLOGFLOW_VERSION").unwrap_or_else(|_| "dev".into()),
        "VERSION must reflect the injected build value"
    );
    assert_eq!(
        blogflow_cli::version::COMMIT,
        std::env::var("BLOGFLOW_COMMIT").unwrap_or_else(|_| "unknown".into()),
        "COMMIT must reflect the injected build value"
    );
    assert_eq!(
        blogflow_cli::version::BUILD_DATE,
        std::env::var("BLOGFLOW_DATE").unwrap_or_else(|_| "unknown".into()),
        "BUILD_DATE must reflect the injected build value"
    );

    // With no injection at build time the line is exactly the default.
    if std::env::var("BLOGFLOW_VERSION").is_err() {
        assert_eq!(
            out,
            "blogflow version dev (commit: unknown, built: unknown)"
        );
    }
}
