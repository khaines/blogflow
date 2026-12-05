//! Regression: the parser must keep char-based cursor offsets when a
//! template contains multi-byte UTF-8 (em dashes, arrows) before an
//! action — byte/char mixing used to skew the cursor and panic.

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;

fn templates_dir() -> &'static Path {
    Path::new(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../defaults/templates"
    ))
}

fn collect_html(dir: &Path, out: &mut BTreeMap<String, String>) {
    for entry in fs::read_dir(dir).unwrap() {
        let entry = entry.unwrap();
        let path = entry.path();
        if path.is_dir() {
            collect_html(&path, out);
        } else if path.extension().is_some_and(|e| e == "html") {
            out.insert(
                path.file_name().unwrap().to_string_lossy().to_string(),
                fs::read_to_string(&path).unwrap(),
            );
        }
    }
}

#[test]
fn parser_handles_multibyte_utf8_before_actions() {
    // Direct case: em dash and arrow precede actions in 404.html.
    let src = "héllo — {{.Title}}{{if .X}}← {{.Y}}{{end}}";
    let pf = blogflow_theme::renderer::parse_file(src).expect("parse multibyte template");
    assert!(!pf.body.is_empty());

    // Every embedded default template must parse.
    let mut templates = BTreeMap::new();
    collect_html(templates_dir(), &mut templates);
    assert!(
        templates.contains_key("404.html"),
        "expected defaults present"
    );
    for (name, src) in &templates {
        blogflow_theme::renderer::parse_file(src)
            .unwrap_or_else(|e| panic!("template {name} failed to parse: {e}"));
    }
}
