//! blogflow-content: port of the Go `internal/content` package.
//!
//! Front-matter parsing, markdown rendering (comrak + syntect emitting
//! Chroma-style CSS classes), best-effort scanning with collected errors,
//! and the TTL-bounded render cache.

pub mod cache;
pub mod frontmatter;
pub mod renderer;
pub mod sanitize;
pub mod scanner;

pub use cache::{Cache, CacheEntry};
pub use frontmatter::{parse_front_matter, reading_time_minutes, FrontMatter};
pub use renderer::{Renderer, RendererOptions, MAX_RENDER_SIZE};
pub use scanner::{Index, Post, ScanOptions, Scanner};
