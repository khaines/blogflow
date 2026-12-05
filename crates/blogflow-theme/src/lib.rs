//! blogflow-theme: port of the Go `internal/theme` package.
//!
//! Loads Go-`html/template`-syntax templates from the overlay FS through
//! a hand-rolled renderer (`{{define}}`/`{{block}}`/`{{template}}`/
//! `{{if}}`/`{{range}}`, pipelines, variables, method calls) — no
//! Askama, no Tera. Base template and partials are shared; page templates
//! are cloned+parsed per request so their defines don't collide.
//! Execution always starts at `templates/base.html`.

pub mod funcmap;
pub mod gofmt;
pub mod renderer;
mod theme;
pub mod value;

pub use theme::{page_data, Engine, ThemeError};
pub use value::Value;
