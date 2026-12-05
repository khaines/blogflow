//! Theme renderer tests (port of the Go `internal/theme` suite).

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_overlayfs::{Fs, MemFs};
use blogflow_theme::{Engine, Value};

fn theme_fs(files: &[(&str, &str)]) -> Arc<dyn Fs> {
    let mut map = BTreeMap::new();
    for (name, src) in files {
        map.insert((*name).to_string(), src.as_bytes().to_vec());
    }
    Arc::new(MemFs::new(map))
}

fn base() -> &'static str {
    r##"<html>
<head><title>{{block "title" .}}Default Title{{end}}</title></head>
<body>
{{template "partials/header.html" .}}
<main>{{block "content" .}}{{end}}</main>
{{template "partials/footer.html" .}}
</body>
</html>
"##
}

fn partials() -> [(&'static str, &'static str); 2] {
    [
        (
            "templates/partials/header.html",
            r##"{{define "partials/header.html"}}<header>{{ .Site.Title }}</header>{{end}}"##,
        ),
        (
            "templates/partials/footer.html",
            r##"{{define "partials/footer.html"}}<footer>&copy; {{ .Year }}</footer>{{end}}"##,
        ),
    ]
}

fn page() -> &'static str {
    r##"{{define "title"}}{{ .Page.Title }}{{end}}
{{define "content"}}
<h1>{{ .Page.Title }}</h1>
{{if .Page.Tags}}<ul>{{range .Page.Tags}}<li>{{ . }}</li>{{end}}</ul>{{else}}<p>no tags</p>{{end}}
{{with .Page.Excerpt}}<em>{{ . }}</em>{{end}}
{{ formatDate .Date "2006-01-02" }}
{{ upper .Page.Slug }}
{{end}}"##
}

fn data() -> Value {
    use chrono::{TimeZone, Utc};
    Value::map([
        ("Site", Value::map([("Title", Value::str("BlogFlow"))])),
        ("Year", Value::str("2026")),
        (
            "Page",
            Value::map([
                ("Title", Value::str("Hello & <World>")),
                ("Slug", Value::str("hello-world")),
                (
                    "Tags",
                    Value::Seq(vec![Value::str("go"), Value::str("rust")]),
                ),
                ("Excerpt", Value::str("an excerpt")),
            ]),
        ),
        (
            "Date",
            Value::Time(Utc.with_ymd_and_hms(2026, 3, 22, 0, 0, 0).unwrap()),
        ),
    ])
}

/// renders define, template, if and range blocks
/// The hand-rolled renderer expands `{{define}}`/`{{template}}`/`{{if}}`
/// and `{{range}}` blocks in an unmodified Go-template file.
#[test]
fn renders_define_template_if_and_range_blocks() {
    let mut files: Vec<(&str, &str)> = vec![("templates/base.html", base())];
    files.extend(partials());
    files.push(("templates/post.html", page()));
    let engine = Engine::new(theme_fs(&files)).unwrap();

    let out = engine.render("templates/post.html", &data()).unwrap();

    // {{block}} picks up the page's {{define "title"}} override.
    assert!(
        out.contains("<title>Hello &amp; &lt;World&gt;</title>"),
        "{out}"
    );
    // {{template "partials/header.html" .}} splices the partial define.
    assert!(out.contains("<header>BlogFlow</header>"), "{out}");
    assert!(out.contains("<footer>&copy; 2026</footer>"), "{out}");
    // {{if}} with a truthy tags slice takes the range branch.
    assert!(out.contains("<li>go</li>"), "{out}");
    assert!(out.contains("<li>rust</li>"), "{out}");
    // {{with}} renders the excerpt; html/template escaping applies.
    assert!(out.contains("<em>an excerpt</em>"), "{out}");
    assert!(out.contains("2026-03-22"), "{out}");
    assert!(out.contains("HELLO-WORLD"), "{out}");
    // The else branch must NOT appear when the range branch was taken.
    assert!(!out.contains("no tags"), "{out}");

    // The falsy branch: no tags renders {{else}}.
    let mut d = data();
    if let Value::Map(m) = &mut d {
        if let Some(Value::Map(page)) = m.get_mut("Page") {
            page.insert("Tags".to_string(), Value::Seq(vec![]));
        }
    }
    let out = engine.render("templates/post.html", &d).unwrap();
    assert!(out.contains("<p>no tags</p>"), "{out}");
}

/// urlize transliterates and slugifies special characters
/// `urlize` reproduces the transliteration pipeline for accented and
/// special characters.
#[test]
fn urlize_transliterates_and_slugifies_special_characters() {
    let mut files: Vec<(&str, &str)> = vec![("templates/base.html", base())];
    files.extend(partials());
    files.push((
        "templates/post.html",
        r##"{{define "content"}}{{ urlize .Title }}{{end}}"##,
    ));
    let engine = Engine::new(theme_fs(&files)).unwrap();

    let cases = [
        ("Hello World", "hello-world"),
        ("Hello, World!", "hello-world"),
        ("café", "cafe"),
        ("Ärger über Öl", "arger-uber-ol"),
        ("Straße", "strasse"),
        ("Ærodynamik", "aerodynamik"),
        ("Œuvre", "oeuvre"),
        ("Ørsted", "orsted"),
        ("Łódź", "lodz"),
        ("Þór", "thor"),
        ("Norðurland", "nordurland"),
        ("İstanbul", "istanbul"),
        ("你好世界", "你好世界"),
        ("Привет Мир", "привет-мир"),
    ];
    for (input, want) in cases {
        let d = Value::map([
            ("Site", Value::map([("Title", Value::str("BlogFlow"))])),
            ("Year", Value::str("2026")),
            ("Title", Value::str(input)),
        ]);
        let out = engine.render("templates/post.html", &d).unwrap();
        assert!(
            out.contains(want),
            "urlize({input:?}) = {out:?}, want {want:?}"
        );
    }
}

/// per request template parsing keeps page defines isolated from the shared set
/// Page-level `{{define}}` blocks cannot collide with the shared
/// base/partials template set across requests.
#[test]
fn per_request_template_parsing_keeps_page_defines_isolated_from_the_shared_set() {
    let mut files: Vec<(&str, &str)> = vec![("templates/base.html", base())];
    files.extend(partials());
    files.push((
        "templates/post.html",
        r##"{{define "content"}}POST:{{ .Page.Title }}{{end}}"##,
    ));
    files.push((
        "templates/page.html",
        r##"{{define "content"}}PAGE:{{ .Page.Title }}{{end}}"##,
    ));
    let engine = Engine::new(theme_fs(&files)).unwrap();

    // Render the post page, then the page page, then the post again: each
    // render clones+parses its page template, so "content" always refers
    // to the page being rendered.
    let post = engine.render("templates/post.html", &data()).unwrap();
    assert!(post.contains("POST:Hello &amp; &lt;World&gt;"), "{post}");

    let mut page_data = data();
    if let Value::Map(m) = &mut page_data {
        if let Some(Value::Map(page)) = m.get_mut("Page") {
            page.insert("Title".to_string(), Value::str("About"));
        }
    }
    let page = engine.render("templates/page.html", &page_data).unwrap();
    assert!(page.contains("PAGE:About"), "{page}");
    assert!(!page.contains("POST:"), "{page}");

    // The shared set is untouched: the post still renders identically.
    let post2 = engine.render("templates/post.html", &data()).unwrap();
    assert_eq!(post, post2);

    // A page template that does not exist must error.
    let unknown = engine.render("templates/missing.html", &data());
    assert!(unknown.is_err(), "unknown page template must error");
}
