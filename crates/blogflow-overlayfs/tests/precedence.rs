//! Overlay precedence and path-rejection tests
//! (mirrors the Go `internal/overlayfs` precedence suite).

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_otel::Registry;
use blogflow_overlayfs::{ErrorKind, Fs, MemFs, OverlayFs};

fn layer(files: &[(&str, &[u8])]) -> Arc<dyn Fs> {
    let mut map = BTreeMap::new();
    for (name, data) in files {
        map.insert((*name).to_string(), data.to_vec());
    }
    Arc::new(MemFs::new(map))
}

/// theme layer wins over content, config and embedded defaults
/// The overlay chain resolves a path from the highest-precedence layer that
/// has it, and reports the winning layer.
#[test]
fn theme_layer_wins_over_content_config_and_embedded_defaults() {
    let theme = layer(&[("templates/base.html", b"theme".as_slice())]);
    let content = layer(&[
        ("templates/base.html", b"content".as_slice()),
        ("posts/hello.md", b"# Hello".as_slice()),
    ]);
    let config = layer(&[
        ("templates/base.html", b"config".as_slice()),
        ("config/site.yaml", b"site_title: X".as_slice()),
    ]);
    let defaults = layer(&[
        ("templates/base.html", b"defaults".as_slice()),
        ("static/css/main.css", b"body{}".as_slice()),
    ]);

    let overlay = OverlayFs::new(vec![theme, content, config, defaults])
        .with_layer_names(&["theme", "content", "config", "defaults"]);

    // Theme wins everywhere all four layers carry the path.
    let res = overlay.resolve("templates/base.html").unwrap();
    assert_eq!(res.layer_name(), "theme");
    assert_eq!(res.layer_index(), 0);
    assert_eq!(overlay.read_file("templates/base.html").unwrap(), b"theme");

    // Content layer wins over config and defaults where theme has no copy.
    let res = overlay.resolve("config/site.yaml").unwrap();
    assert_eq!(res.layer_name(), "config");
    assert_eq!(
        overlay.read_file("config/site.yaml").unwrap(),
        b"site_title: X"
    );

    // Defaults serve only what no higher layer has.
    let res = overlay.resolve("static/css/main.css").unwrap();
    assert_eq!(res.layer_name(), "defaults");

    // Content-only path resolves to content.
    let res = overlay.resolve("posts/hello.md").unwrap();
    assert_eq!(res.layer_name(), "content");

    // Missing everywhere is NotExist.
    let err = overlay.read_file("nope.txt").unwrap_err();
    assert_eq!(err.kind(), ErrorKind::NotExist);
}

/// traversal and absolute paths are rejected and counted
/// A path rejected by the overlay (traversal or absolute) is refused and
/// counted, never served.
#[test]
fn traversal_and_absolute_paths_are_rejected_and_counted() {
    let registry = Arc::new(Registry::new());
    let theme = layer(&[("secret.txt", b"nope".as_slice())]);
    let defaults = layer(&[("etc/passwd", b"root:x".as_slice())]);
    let overlay = OverlayFs::new(vec![theme, defaults]).with_layer_names(&["theme", "defaults"]);
    overlay.with_metrics(Arc::clone(&registry)).unwrap();

    // Traversal: refused even though a layer physically holds "etc/passwd".
    let err = overlay.read_file("../etc/passwd").unwrap_err();
    assert_eq!(err.kind(), ErrorKind::Invalid);
    let err = overlay.open("a/../../etc/passwd").unwrap_err();
    assert_eq!(err.kind(), ErrorKind::Invalid);

    // Absolute paths are refused.
    let err = overlay.read_file("/etc/passwd").unwrap_err();
    assert_eq!(err.kind(), ErrorKind::Invalid);
    let err = overlay.stat("/etc/passwd").unwrap_err();
    assert_eq!(err.kind(), ErrorKind::Invalid);

    let exposition = registry.render();
    assert!(
        exposition.contains("blogflow_overlay_path_rejected_total{reason=\"traversal\"} 2"),
        "traversal rejections must be counted, got:\n{exposition}"
    );
    assert!(
        exposition.contains("blogflow_overlay_path_rejected_total{reason=\"absolute\"} 2"),
        "absolute rejections must be counted, got:\n{exposition}"
    );
    // The traversal target is never served through the rejected path.
    assert!(
        !exposition.contains("blogflow_overlay_layer_hit_total{layer=\"defaults\"}"),
        "rejected traversals must never serve the target, got:\n{exposition}"
    );
}
