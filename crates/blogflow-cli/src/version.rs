//! Version information, injected at build time via the
//! `BLOGFLOW_VERSION` / `BLOGFLOW_COMMIT` / `BLOGFLOW_DATE` environment
//! variables (see the `BUILD_ENV` variable in the Makefile).

/// The injected version string; `dev` when not injected.
pub const VERSION: &str = match option_env!("BLOGFLOW_VERSION") {
    Some(v) => v,
    None => "dev",
};

/// The injected commit; `unknown` when not injected.
pub const COMMIT: &str = match option_env!("BLOGFLOW_COMMIT") {
    Some(v) => v,
    None => "unknown",
};

/// The injected build date; `unknown` when not injected.
pub const BUILD_DATE: &str = match option_env!("BLOGFLOW_DATE") {
    Some(v) => v,
    None => "unknown",
};

/// The `blogflow version` output line.
pub fn version_string() -> String {
    format!("blogflow version {VERSION} (commit: {COMMIT}, built: {BUILD_DATE})")
}
