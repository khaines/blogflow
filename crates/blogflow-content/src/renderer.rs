//! Markdown rendering with Chroma-style syntax highlighting
//! (port of `internal/content/renderer.go`: goldmark +
//! goldmark-highlighting replaced by comrak + syntect).
//!
//! Fenced code blocks with a recognised language emit the same CSS class
//! names Chroma emitted (`<pre class="chroma"><code class="language-go"
//! data-lang="go">` with `kd`/`nf`/`s`/… token spans) so
//! `defaults/static/` CSS and the e2e `chroma` assertion pass unchanged.
//! Raw HTML in input is stripped unless `unsafe_html` is enabled, and
//! link/image destinations are sanitized to `#blocked` when they use a
//! disallowed scheme.

use comrak::adapters::{SyntaxHighlightMeta, SyntaxHighlighterAdapter};
use comrak::options::URLRewriter;
use comrak::{markdown_to_html_with_plugins, Options};
use syntect::highlighting::ThemeSet;
use syntect::parsing::{ParseState, ScopeStack, ScopeStackOp, SyntaxSet, SCOPE_REPO};
use syntect::util::LinesWithEndings;

/// Render input size cap (Go `maxRenderSize`): 10 MB.
pub const MAX_RENDER_SIZE: usize = 10 * 1024 * 1024;

/// Renderer options.
#[derive(Debug, Clone, Default)]
pub struct RendererOptions {
    /// Allow raw HTML in markdown input (stored-XSS risk; operator
    /// content only).
    pub unsafe_html: bool,
    /// Convert newlines in markdown to `<br>` tags.
    pub hard_wraps: bool,
}

/// Converts Markdown content to HTML.
pub struct Renderer {
    opts: RendererOptions,
}

impl Renderer {
    /// Creates a renderer with GFM extensions.
    pub fn new(opts: RendererOptions) -> Renderer {
        Renderer { opts }
    }

    /// Converts markdown bytes to HTML bytes.
    pub fn render(&self, src: &[u8]) -> Result<Vec<u8>, String> {
        if src.len() > MAX_RENDER_SIZE {
            return Err(format!(
                "content: input exceeds maximum size of {MAX_RENDER_SIZE} bytes"
            ));
        }
        let text = String::from_utf8_lossy(src).into_owned();
        let mut options = Options::default();
        options.extension.strikethrough = true;
        options.extension.table = true;
        options.extension.autolink = true;
        options.extension.tasklist = true;
        options.extension.footnotes = true;
        options.extension.header_id_prefix = None;
        options.render.hardbreaks = self.opts.hard_wraps;
        options.render.r#unsafe = self.opts.unsafe_html;

        // Sanitize link/image URLs: disallowed schemes → #blocked.
        let sanitizer = SchemeSanitizer;
        options.extension.link_url_rewriter = Some(std::sync::Arc::new(sanitizer));
        options.extension.image_url_rewriter = Some(std::sync::Arc::new(sanitizer));

        let highlighter = ChromaHighlighter;
        let mut plugins = comrak::options::Plugins::default();
        plugins.render.codefence_syntax_highlighter = Some(&highlighter);

        let html = markdown_to_html_with_plugins(&text, &options, &plugins);
        Ok(html.into_bytes())
    }

    /// Converts a markdown string to an HTML string.
    pub fn render_string(&self, src: &str) -> Result<String, String> {
        let data = self.render(src.as_bytes())?;
        Ok(String::from_utf8_lossy(&data).into_owned())
    }
}

/// Rewrites disallowed URL schemes to `#blocked` (Go `linkSanitizer`).
#[derive(Clone, Copy)]
struct SchemeSanitizer;

impl URLRewriter for SchemeSanitizer {
    fn to_html(&self, url: &str) -> String {
        if crate::sanitize::is_safe_url(url.as_bytes()) {
            url.to_string()
        } else {
            "#blocked".to_string()
        }
    }
}

// ---------------------------------------------------------------------------
// Chroma-style highlighting
// ---------------------------------------------------------------------------

/// Comrak codefence adapter emitting Chroma's HTML output shape.
struct ChromaHighlighter;

impl SyntaxHighlighterAdapter for ChromaHighlighter {
    fn write_highlighted(
        &self,
        output: &mut dyn std::fmt::Write,
        highlight: &SyntaxHighlightMeta<'_>,
    ) -> std::fmt::Result {
        let lang = highlight.lang;
        let code = highlight.code;
        let ss = syntect::parsing::SyntaxSet::load_defaults_newlines();
        let ts = ThemeSet::load_defaults();
        let theme = &ts.themes["InspiredGitHub"];
        match ss.find_syntax_by_token(lang) {
            Some(syntax) => {
                let mut parse_state = ParseState::new(&syntax);
                let mut stack = ScopeStack::new();
                let mut first = true;
                for line in LinesWithEndings::from(code) {
                    if !first {
                        write!(output, "\n")?;
                    }
                    first = false;
                    let trimmed = line.trim_end_matches(['\n', '\r']);
                    let ops = match parse_state.parse_line(trimmed, &ss) {
                        Ok(ops) => ops,
                        Err(_) => {
                            write_escaped(output, trimmed)?;
                            continue;
                        }
                    };
                    let mut byte_pos = 0usize;
                    for (idx, op) in &ops {
                        if *idx > byte_pos {
                            write_stack_token(output, &stack, &trimmed[byte_pos..*idx])?;
                            byte_pos = *idx;
                        }
                        match op {
                            ScopeStackOp::Push(s) => stack.push(*s),
                            ScopeStackOp::Pop(n) => {
                                for _ in 0..*n {
                                    stack.pop();
                                }
                            }
                            other => {
                                let _ = stack.apply(other);
                            }
                        }
                    }
                    write_stack_token(output, &stack, &trimmed[byte_pos..])?;
                }
            }
            None => write_escaped(output, code)?,
        }
        Ok(())
    }

    fn write_pre_tag(
        &self,
        output: &mut dyn std::fmt::Write,
        _highlight: &SyntaxHighlightMeta<'_>,
        _attributes: std::collections::BTreeMap<&str, std::borrow::Cow<'_, str>>,
    ) -> std::fmt::Result {
        write!(output, "<pre class=\"chroma\">")
    }

    fn write_code_tag(
        &self,
        output: &mut dyn std::fmt::Write,
        highlight: &SyntaxHighlightMeta<'_>,
        _attributes: std::collections::BTreeMap<&str, std::borrow::Cow<'_, str>>,
    ) -> std::fmt::Result {
        write!(
            output,
            "<code class=\"language-{}\" data-lang=\"{}\">",
            html_escape_attr(highlight.lang),
            html_escape_attr(highlight.lang)
        )
    }
}

fn write_escaped(output: &mut dyn std::fmt::Write, text: &str) -> std::fmt::Result {
    for line in text.split('\n') {
        write!(output, "{}", html_escape(line))?;
    }
    Ok(())
}

fn write_stack_token(
    output: &mut dyn std::fmt::Write,
    stack: &ScopeStack,
    text: &str,
) -> std::fmt::Result {
    let class = stack
        .as_slice()
        .last()
        .and_then(|scope| chroma_class(*scope));
    match class {
        Some(class) => write!(
            output,
            "<span class=\"{}\">{}</span>",
            class,
            html_escape(text)
        ),
        None => write!(output, "{}", html_escape(text)),
    }
}

fn write_token(output: &mut dyn std::fmt::Write, scope: syntect::parsing::Scope, text: &str) -> std::fmt::Result {
    let class = chroma_class(scope);
    match class {
        Some(class) => write!(
            output,
            "<span class=\"{}\">{}</span>",
            class,
            html_escape(text)
        ),
        None => write!(output, "{}", html_escape(text)),
    }
}

/// Maps a syntect scope to the Chroma/Pygments short CSS class the
/// equivalent Chroma token carried.
fn chroma_class(scope: syntect::parsing::Scope) -> Option<&'static str> {
    let s = SCOPE_REPO.lock().expect("scope repo poisoned").to_string(scope);
    if s.starts_with("comment") {
        Some("c1")
    } else if s.starts_with("keyword") || s.starts_with("storage") {
        Some(if s.starts_with("storage.type") { "kt" } else { "k" })
    } else if s.starts_with("string") {
        Some("s")
    } else if s.starts_with("constant.numeric") {
        Some("mi")
    } else if s.starts_with("constant") {
        Some("mb")
    } else if s.starts_with("entity.name.function") || s.starts_with("support.function") {
        Some("nf")
    } else if s.starts_with("entity.name.type")
        || s.starts_with("support.type")
        || s.starts_with("support.class")
    {
        Some("kt")
    } else if s.starts_with("entity.name.class") {
        Some("nc")
    } else if s.starts_with("variable") {
        Some("v")
    } else if s.starts_with("operator") {
        Some("o")
    } else if s.starts_with("punctuation") {
        Some("p")
    } else if s.starts_with("meta.preproc") || s.starts_with("preproc") {
        Some("pp")
    } else if s.starts_with("support") {
        Some("nb")
    } else {
        None
    }
}

fn html_escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            _ => out.push(c),
        }
    }
    out
}

fn html_escape_attr(s: &str) -> String {
    html_escape(s)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_render_basic() {
        let r = Renderer::new(RendererOptions::default());
        let out = r.render_string("# Hello\n\nSome **bold** text.\n").unwrap();
        assert!(out.contains("<h1"), "{out}");
        assert!(out.contains("<strong>bold</strong>"), "{out}");
    }

    #[test]
    fn test_render_strips_raw_html_by_default() {
        let r = Renderer::new(RendererOptions::default());
        let out = r.render_string("<script>alert(1)</script>\n").unwrap();
        assert!(!out.contains("<script>"), "{out}");
    }

    #[test]
    fn test_render_blocked_scheme() {
        let r = Renderer::new(RendererOptions::default());
        // javascript: is inert — comrak blanks dangerous URLs before the
        // rewriter ever sees them.
        let out = r.render_string("[x](javascript:alert(1))\n").unwrap();
        assert!(!out.contains("javascript:"), "{out}");
        // Disallowed-but-not-comrak-dangerous schemes hit our sanitizer.
        let out = r.render_string("[x](//evil.com)\n").unwrap();
        assert!(out.contains("#blocked"), "{out}");
        let out = r.render_string("[x](https://example.com)\n").unwrap();
        assert!(out.contains("https://example.com"), "{out}");
    }

    #[test]
    fn test_render_oversize() {
        let r = Renderer::new(RendererOptions::default());
        let big = vec![b'a'; MAX_RENDER_SIZE + 1];
        assert!(r.render(&big).is_err());
    }
}