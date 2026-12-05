//! Build script: embeds the `defaults/` directory (templates, static,
//! config) into the binary, mirroring Go's `//go:embed defaults/*`.
//!
//! Generates `OUT_DIR/embedded_defaults.rs` containing a
//! `pub static EMBEDDED_DEFAULTS: &[(&str, &[u8])]` with every file under
//! `defaults/` (paths relative to the `defaults/` root, e.g.
//! `templates/base.html`).
//!
//! Also re-runs when the version-injection env changes, so
//! `option_env!` picks up fresh `BLOGFLOW_VERSION`/`COMMIT`/`DATE`
//! values without rebuilding (or cache-busting) the dependency tree.

use std::fs;
use std::path::Path;

fn main() {
    println!("cargo:rerun-if-changed=../../defaults");
    for var in ["BLOGFLOW_VERSION", "BLOGFLOW_COMMIT", "BLOGFLOW_DATE"] {
        println!("cargo:rerun-if-env-changed={var}");
    }

    let defaults_dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../defaults");
    let mut files: Vec<(String, String)> = Vec::new();
    let mut stack = vec![defaults_dir.clone()];
    while let Some(dir) = stack.pop() {
        let Ok(entries) = fs::read_dir(&dir) else {
            continue;
        };
        let mut entries: Vec<_> = entries.filter_map(|e| e.ok()).collect();
        entries.sort_by_key(|e| e.path());
        for entry in entries {
            let path = entry.path();
            if path.is_dir() {
                stack.push(path);
            } else if path.is_file() {
                let rel = path
                    .strip_prefix(&defaults_dir)
                    .expect("path under defaults")
                    .to_string_lossy()
                    .replace('\\', "/");
                files.push((rel, path.to_string_lossy().replace('\\', "/")));
            }
        }
    }
    files.sort();

    let mut out = String::new();
    out.push_str("/// Embedded defaults: (path, bytes) pairs.\n");
    out.push_str("pub static EMBEDDED_DEFAULTS: &[(&str, &[u8])] = &[\n");
    for (rel, abs) in &files {
        out.push_str(&format!("    ({rel:?}, include_bytes!({abs:?})),\n"));
    }
    out.push_str("];\n");

    let out_dir = std::env::var("OUT_DIR").expect("OUT_DIR");
    fs::write(Path::new(&out_dir).join("embedded_defaults.rs"), out)
        .expect("write embedded defaults");
}
