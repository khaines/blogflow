//! blogflow-cli: port of `cmd/blogflow` — the `blogflow` binary.
//!
//! Subcommands `healthcheck` and `version` run before flag parsing; the
//! default mode serves the site. The reload pipeline runs
//! config → theme → content → search → snapshot publish → cache flush,
//! logging (not failing) on config or theme errors.

pub mod app;
pub mod healthcheck;
pub mod reload;
pub mod version;

pub use version::{version_string, BUILD_DATE, COMMIT, VERSION};
