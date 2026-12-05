//! Theme engine: loads Go-template-syntax templates from the overlay FS
//! and renders blog pages (port of `internal/theme/theme.go`).
//!
//! Base template and partials form the shared set; page templates are
//! cloned+parsed per request so their `{{define}}` blocks cannot collide
//! across requests. Execution always starts at `templates/base.html`.

use std::collections::BTreeMap;
use std::sync::{Arc, RwLock};

use blogflow_otel::spans;
use blogflow_overlayfs::{DirEntry, Fs, FsError};

use crate::renderer::{self, FuncMap, Node, TemplateSet};
use crate::value::Value;

/// Errors from template loading and rendering (Go `theme` package errors).
#[derive(Debug)]
pub struct ThemeError {
    msg: String,
}

impl ThemeError {
    fn new(msg: impl Into<String>) -> Self {
        ThemeError { msg: msg.into() }
    }
}

impl std::fmt::Display for ThemeError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.msg)
    }
}

impl std::error::Error for ThemeError {}

impl From<FsError> for ThemeError {
    fn from(e: FsError) -> Self {
        ThemeError::new(e.to_string())
    }
}

struct EngineState {
    /// Shared base set: `templates/base.html` plus every partial, with
    /// their `{{define}}` exports merged in.
    base: TemplateSet,
    /// Page template sources keyed by walkdir path.
    pages: BTreeMap<String, String>,
    funcs: FuncMap,
}

/// Engine loads and caches templates from the overlay FS.
pub struct Engine {
    fsys: Arc<dyn Fs>,
    state: RwLock<EngineState>,
}

impl Engine {
    /// Creates a theme engine that reads templates from the given FS.
    pub fn new(fsys: Arc<dyn Fs>) -> Result<Engine, ThemeError> {
        let engine = Engine {
            fsys,
            state: RwLock::new(EngineState {
                base: TemplateSet::new(),
                pages: BTreeMap::new(),
                funcs: crate::funcmap::default_func_map(),
            }),
        };
        engine.load_templates()?;
        Ok(engine)
    }

    /// Renders a page using base.html with the named page template's
    /// block overrides. Each page template is cloned+parsed per request
    /// so defines don't collide. Returns the rendered document.
    pub fn render(&self, name: &str, data: &Value) -> Result<String, ThemeError> {
        let _span = spans::start_span("theme.Render", &[("theme.template_name", name.to_string())]);
        let (base, pages, funcs) = {
            let st = self.state.read().map_err(|_| ThemeError::new("theme: state poisoned"))?;
            (st.base.clone(), st.pages.clone(), st.funcs.clone())
        };

        let src = pages.get(name).ok_or_else(|| {
            let e = ThemeError::new(format!("theme: template {name:?} not found"));
            _span.record_error(&e.msg);
            e
        })?;

        // Per-request clone: page defines are parsed into a copy of the
        // shared set, isolating them from the shared base/partials set.
        let mut set = base;
        let parsed = match renderer::parse_file(src) {
            Ok(p) => p,
            Err(e) => {
                let e = ThemeError::new(format!("theme: parse page {name}: {e}"));
                _span.record_error(&e.msg);
                return Err(e);
            }
        };
        merge_defines(&mut set, &parsed.defines);
        set.insert(name.to_string(), parsed.body);

        let mut out = String::new();
        let base_body = set
            .get("templates/base.html")
            .ok_or_else(|| ThemeError::new("theme: templates/base.html not found"))?;
        let mut vars = BTreeMap::new();
        if let Err(e) = renderer::execute(&set, base_body, data, &mut vars, &funcs, &mut out) {
            let e = ThemeError::new(format!("theme: execute {name}: {e}"));
            _span.record_error(&e.msg);
            return Err(e);
        }
        Ok(out)
    }

    /// Renders a named template to a string (Go `RenderToString`).
    pub fn render_to_string(&self, name: &str, data: &Value) -> Result<String, ThemeError> {
        self.render(name, data)
    }

    /// Re-reads all templates from the filesystem (Go `Reload`).
    pub fn reload(&self) -> Result<(), ThemeError> {
        self.load_templates()
    }

    fn load_templates(&self) -> Result<(), ThemeError> {
        let funcs = {
            let st = self.state.read().map_err(|_| ThemeError::new("theme: state poisoned"))?;
            st.funcs.clone()
        };
        let mut base = TemplateSet::new();
        let mut pages = BTreeMap::new();

        let entries = walk(&self.fsys, "templates")?;
        for path in entries {
            if !path.ends_with(".html") {
                continue;
            }
            let handle = self.fsys.open(&path)?;
            let data = handle.read_all()?;
            let src = String::from_utf8_lossy(&data).into_owned();
            let parsed = renderer::parse_file(&src)
                .map_err(|e| ThemeError::new(format!("parsing template {path}: {e}")))?;

            // Base template and partials go into the shared base set; page
            // templates (list, post, page, 404, …) are stored separately
            // and cloned+parsed per request.
            if path.contains("partials/") || path == "templates/base.html" {
                base.insert(path.clone(), parsed.body);
                merge_defines(&mut base, &parsed.defines);
            } else {
                pages.insert(path, src);
            }
        }

        if !base.contains_key("templates/base.html") {
            return Err(ThemeError::new(
                "loading templates: templates/base.html not found (required)",
            ));
        }

        let mut st = self
            .state
            .write()
            .map_err(|_| ThemeError::new("theme: state poisoned"))?;
        st.base = base;
        st.pages = pages;
        Ok(())
    }
}

fn merge_defines(set: &mut TemplateSet, defines: &BTreeMap<String, Vec<Node>>) {
    for (name, body) in defines {
        set.insert(name.clone(), body.clone());
    }
}

/// Walks the FS under `dir`, returning file paths in lexical order
/// (Go `fs.WalkDir`).
fn walk(fsys: &Arc<dyn Fs>, dir: &str) -> Result<Vec<String>, ThemeError> {
    let mut out = Vec::new();
    walk_into(fsys, dir, &mut out)?;
    out.sort();
    Ok(out)
}

fn walk_into(fsys: &Arc<dyn Fs>, dir: &str, out: &mut Vec<String>) -> Result<(), ThemeError> {
    let entries = match fsys.read_dir(dir) {
        Ok(e) => e,
        Err(e) if e.is_not_exist() => return Ok(()),
        Err(e) => {
            let e: ThemeError = e.into();
            return Err(ThemeError::new(format!("loading templates: {e}")));
        }
    };
    let mut sorted: Vec<DirEntry> = entries;
    sorted.sort_by(|a, b| a.name().cmp(b.name()));
    for entry in sorted {
        let path = if dir == "." {
            entry.name().to_string()
        } else {
            format!("{dir}/{}", entry.name())
        };
        if entry.is_dir() {
            walk_into(fsys, &path, out)?;
        } else {
            out.push(path);
        }
    }
    Ok(())
}

/// Helper for building page data (used by the server crate).
pub fn page_data(pairs: impl IntoIterator<Item = (&'static str, Value)>) -> Value {
    Value::map(pairs)
}