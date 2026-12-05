//! Behaviour test: highlighted code blocks emit chroma css classes.

use blogflow_content::{Renderer, RendererOptions};

#[test]
fn highlighted_code_blocks_emit_chroma_css_classes() {
    let r = Renderer::new(RendererOptions::default());
    let src = "```go\nfunc main() {\n\tx := 1 // note\n}\n```\n";
    let out = r.render_string(src).expect("render");

    // Chroma-style container and language markers.
    assert!(out.contains("<pre class=\"chroma\">"), "{out}");
    assert!(out.contains("language-go"), "{out}");
    assert!(out.contains("data-lang=\"go\""), "{out}");
    // Token spans carry the Pygments/Chroma short classes.
    assert!(out.contains("class=\"kt\""), "{out}"); // storage/type `func`
    assert!(out.contains("class=\"nf\""), "{out}"); // function name `main`
    assert!(out.contains("class=\"mi\""), "{out}"); // numeric literal
    assert!(out.contains("class=\"c1\""), "{out}"); // comment
                                                    // The e2e script greps for `chroma` case-insensitively.
    assert!(out.to_lowercase().contains("chroma"), "{out}");
}
