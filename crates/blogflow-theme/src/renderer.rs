//! A hand-rolled renderer for the Go `text/template` / `html/template`
//! syntax subset the BlogFlow templates use: `{{define}}`, `{{block}}`,
//! `{{template}}`, `{{if}}/else if/else`, `{{range}}`, `{{with}}`,
//! pipelines, range variables, field chains, method calls
//! (`.Date.Format "2006-01-02"`), string/int/float literals, the
//! comparison and boolean builtins (`eq ne lt le gt ge and or not`) and
//! `{{/* */}}` comments.
//!
//! Values interpolated into the output are HTML-escaped unless they are
//! [`Value::Html`] (Go `template.HTML`), matching html/template's text and
//! attribute contexts as the existing templates exercise them. Pipeline
//! values are appended as the final argument of the next command's
//! function, exactly as `text/template` does.

use std::collections::BTreeMap;

use crate::value::{html_escape, Value};

/// A template function: receives evaluated arguments, returns a value or a
/// Go-style error message that aborts execution.
pub type Func = std::sync::Arc<dyn Fn(Vec<Value>) -> Result<Value, String> + Send + Sync>;

/// A parsed node of a template body.
#[derive(Clone, Debug)]
pub enum Node {
    Text(String),
    /// `{{pipeline}}` — interpolated (escaped) into the output.
    Action(Vec<Command>),
    /// `{{template "name" [dot]}}` — the referenced body's output is
    /// spliced in raw.
    Template {
        name: Term,
        dot: Option<Term>,
    },
    /// `{{block "name" [dot]}}body{{end}}` — executes the named body when
    /// defined, else the inline body (html/template semantics).
    Block {
        name: String,
        dot: Option<Term>,
        body: Vec<Node>,
    },
    If {
        branches: Vec<(Vec<Command>, Vec<Node>)>,
        els: Option<Vec<Node>>,
    },
    Range {
        key_var: Option<String>,
        val_var: Option<String>,
        seq: Vec<Command>,
        body: Vec<Node>,
        els: Option<Vec<Node>>,
    },
    With {
        pipe: Vec<Command>,
        body: Vec<Node>,
        els: Option<Vec<Node>>,
    },
}

/// A command: a head term plus evaluated arguments.
#[derive(Clone, Debug)]
pub struct Command {
    pub head: Term,
    pub args: Vec<Term>,
}

/// A term: the dot, a field/variable chain, or a literal.
#[derive(Clone, Debug)]
pub enum Term {
    Dot,
    /// `.Field.Sub` on the dot value, or `$var.Field.Sub` on a variable.
    /// A single-element path may also be a function name (call head).
    Field {
        var: Option<String>,
        path: Vec<String>,
    },
    Str(String),
    Int(i64),
    Float(f64),
}

/// A parsed template file: its body plus `{{define}}` exports.
#[derive(Clone, Debug, Default)]
pub struct ParsedFile {
    pub body: Vec<Node>,
    pub defines: BTreeMap<String, Vec<Node>>,
}

/// A template set: template name → body (Go `template.Template` assoc).
pub type TemplateSet = BTreeMap<String, Vec<Node>>;

// ---------------------------------------------------------------------------
// Parsing
// ---------------------------------------------------------------------------

struct Parser {
    src: Vec<char>,
    pos: usize,
    defines: BTreeMap<String, Vec<Node>>,
}

/// Parses a template file, hoisting `{{define}}` exports (Go
/// `template.Template.Parse` semantics).
pub fn parse_file(src: &str) -> Result<ParsedFile, String> {
    let mut p = Parser {
        src: src.chars().collect(),
        pos: 0,
        defines: BTreeMap::new(),
    };
    let body = p.parse_nodes(false)?;
    Ok(ParsedFile {
        body,
        defines: p.defines,
    })
}

impl Parser {
    /// Scans from the cursor for the next action, returning (open offset
    /// in chars, action body). None means plain text to EOF. Offsets are
    /// always char offsets into `self.src`, never byte offsets: templates
    /// may contain multi-byte UTF-8 before an action.
    fn next_action(&self) -> Option<(usize, String)> {
        let open = find_action_open(&self.src[self.pos..])?;
        let body_start = self.pos + open + 2;
        let mut i = body_start;
        while i + 1 < self.src.len() {
            if self.src[i] == '}' && self.src[i + 1] == '}' {
                let body: String = self.src[body_start..i].iter().collect();
                return Some((open, body));
            }
            i += 1;
        }
        None
    }

    /// Parses nodes until end-of-input or (when `stop`) until an
    /// `{{end}}`/`{{else}}` action, which is left at the cursor for the
    /// caller to consume.
    fn parse_nodes(&mut self, stop: bool) -> Result<Vec<Node>, String> {
        let mut out = Vec::new();
        loop {
            let Some((open, body)) = self.next_action() else {
                let text: String = self.src[self.pos..].iter().collect();
                if !text.is_empty() {
                    out.push(Node::Text(text));
                }
                self.pos = self.src.len();
                break;
            };
            let trimmed = body.trim();
            let action_len = open + 2 + body.find("}}").unwrap_or(body.len()) + 2;
            if open > 0 {
                let text: String = self.src[self.pos..self.pos + open].iter().collect();
                out.push(Node::Text(text));
            }
            if trimmed.starts_with("/*") {
                self.pos += action_len;
                continue;
            }
            let word = leading_word(trimmed).unwrap_or("").to_string();
            if stop && (word == "end" || word == "else") {
                break;
            }
            match word.as_str() {
                "define" => {
                    let name = string_literal_arg(trimmed)
                        .ok_or_else(|| "usage: {{define \"name\"}}".to_string())?;
                    self.pos += action_len;
                    let body = self.parse_nodes(true)?;
                    self.expect_keyword("end")?;
                    if self.defines.insert(name.clone(), body).is_some() {
                        return Err(format!(
                            "template: define {name} redeclared in this template"
                        ));
                    }
                }
                "block" => {
                    let name = string_literal_arg(trimmed)
                        .ok_or_else(|| "usage: {{block \"name\" .}}".to_string())?;
                    let dot = second_term_arg(trimmed);
                    self.pos += action_len;
                    let body = self.parse_nodes(true)?;
                    self.expect_keyword("end")?;
                    out.push(Node::Block { name, dot, body });
                }
                "if" => {
                    let cond_src = after_word(trimmed);
                    self.pos += action_len;
                    let cond = parse_pipeline(&cond_src)?;
                    let body = self.parse_nodes(true)?;
                    let (branches, els) = self.parse_if_chain(cond, body)?;
                    out.push(Node::If { branches, els });
                }
                "range" => {
                    let pipe_src = after_word(trimmed);
                    self.pos += action_len;
                    let node = self.parse_range(&pipe_src)?;
                    out.push(node);
                }
                "with" => {
                    let pipe_src = after_word(trimmed);
                    self.pos += action_len;
                    let node = self.parse_with(&pipe_src)?;
                    out.push(node);
                }
                "template" => {
                    let pipe_src = after_word(trimmed);
                    self.pos += action_len;
                    let args = tokenize(&pipe_src)?;
                    if args.is_empty() {
                        return Err("template: missing template name".to_string());
                    }
                    let name = parse_term(&args[0])?
                        .ok_or_else(|| "template: missing template name".to_string())?;
                    let dot = match args.get(1) {
                        Some(t) => parse_term(t)?,
                        None => None,
                    };
                    if args.len() > 2 {
                        return Err(
                            "template: too many arguments; want name and optional dot".to_string()
                        );
                    }
                    out.push(Node::Template { name, dot });
                }
                "end" | "else" => return Err(format!("unexpected {}", kw_action(&word))),
                _ => {
                    self.pos += action_len;
                    let pipe = parse_pipeline(trimmed)?;
                    out.push(Node::Action(pipe));
                }
            }
        }
        Ok(out)
    }

    fn parse_if_chain(
        &mut self,
        first_cond: Vec<Command>,
        first_body: Vec<Node>,
    ) -> Result<IfChain, String> {
        let mut branches = vec![(first_cond, first_body)];
        let mut els = None;
        loop {
            let Some((open, body)) = self.next_action() else {
                return Err("unexpected EOF in {{if}}".to_string());
            };
            let trimmed = body.trim();
            let word = leading_word(trimmed).unwrap_or("");
            let close = body.find("}}").unwrap_or(body.len());
            let action_len = open + 2 + close + 2;
            if word == "else" {
                let rest = after_word(trimmed);
                if rest.is_empty() {
                    self.pos += action_len;
                    els = Some(self.parse_nodes(true)?);
                    self.expect_keyword("end")?;
                    break;
                }
                let cond_src = rest
                    .strip_prefix("if")
                    .filter(|r| r.starts_with(char::is_whitespace))
                    .ok_or_else(|| "expected {{else}} or {{else if}}".to_string())?;
                self.pos += action_len;
                let cond = parse_pipeline(cond_src)?;
                let body = self.parse_nodes(true)?;
                branches.push((cond, body));
            } else if word == "end" {
                self.pos += action_len;
                break;
            } else {
                return Err(format!("unexpected {} in {{{{if}}}}", kw_action(word)));
            }
        }
        Ok((branches, els))
    }

    fn parse_range(&mut self, pipe_src: &str) -> Result<Node, String> {
        let (key_var, val_var, seq_src) = match find_top_level(pipe_src, ":=") {
            Some(idx) => {
                let vars: Vec<String> = pipe_src[..idx]
                    .split(',')
                    .map(|s| s.trim().to_string())
                    .collect();
                match vars.as_slice() {
                    [k, v] => (
                        Some(k.clone()),
                        Some(v.clone()),
                        pipe_src[idx + 2..].trim().to_string(),
                    ),
                    [v] => (
                        None,
                        Some(v.clone()),
                        pipe_src[idx + 2..].trim().to_string(),
                    ),
                    _ => return Err("invalid {{range}} variables".to_string()),
                }
            }
            None => (None, None, pipe_src.to_string()),
        };
        if seq_src.is_empty() {
            return Err("missing pipeline for {{range}}".to_string());
        }
        let seq = parse_pipeline(&seq_src)?;
        let body = self.parse_nodes(true)?;
        let mut els = None;
        match self.next_action() {
            None => return Err("unexpected EOF in {{range}}".to_string()),
            Some((open, next)) if leading_word(next.trim()) == Some("else") => {
                let close = next.find("}}").unwrap_or(next.len());
                self.pos += open + 2 + close + 2;
                els = Some(self.parse_nodes(true)?);
                self.expect_keyword("end")?;
            }
            Some((open, next)) if leading_word(next.trim()) == Some("end") => {
                let close = next.find("}}").unwrap_or(next.len());
                self.pos += open + 2 + close + 2;
            }
            Some(_) => return Err("expected {{else}} or {{end}} after {{range}}".to_string()),
        }
        Ok(Node::Range {
            key_var,
            val_var,
            seq,
            body,
            els,
        })
    }

    fn parse_with(&mut self, pipe_src: &str) -> Result<Node, String> {
        let seq_src = match find_top_level(pipe_src, ":=") {
            Some(idx) => pipe_src[idx + 2..].trim().to_string(),
            None => pipe_src.to_string(),
        };
        if seq_src.is_empty() {
            return Err("missing pipeline for {{with}}".to_string());
        }
        let pipe = parse_pipeline(&seq_src)?;
        let body = self.parse_nodes(true)?;
        let mut els = None;
        match self.next_action() {
            None => return Err("unexpected EOF in {{with}}".to_string()),
            Some((open, next)) if leading_word(next.trim()) == Some("else") => {
                let close = next.find("}}").unwrap_or(next.len());
                self.pos += open + 2 + close + 2;
                els = Some(self.parse_nodes(true)?);
                self.expect_keyword("end")?;
            }
            Some((open, next)) if leading_word(next.trim()) == Some("end") => {
                let close = next.find("}}").unwrap_or(next.len());
                self.pos += open + 2 + close + 2;
            }
            Some(_) => return Err("expected {{else}} or {{end}} after {{with}}".to_string()),
        }
        Ok(Node::With { pipe, body, els })
    }

    fn expect_keyword(&mut self, kw: &str) -> Result<(), String> {
        match self.next_action() {
            None => Err(format!("unexpected EOF: expected {}", kw_action(kw))),
            Some((open, body)) if leading_word(body.trim()) == Some(kw) => {
                let close = body.find("}}").unwrap_or(body.len());
                self.pos += open + 2 + close + 2;
                Ok(())
            }
            Some((_, body)) => Err(format!(
                "expected {}, found {}",
                kw_action(kw),
                kw_action(body.trim())
            )),
        }
    }
}

fn leading_word(s: &str) -> Option<&str> {
    let end = s
        .find(|c: char| c.is_whitespace() || c == '"' || c == '$' || c == '.')
        .unwrap_or(s.len());
    if end == 0 {
        None
    } else {
        Some(&s[..end])
    }
}

fn after_word(s: &str) -> String {
    let end = s
        .find(|c: char| c.is_whitespace() || c == '"' || c == '$' || c == '.')
        .unwrap_or(s.len());
    s[end..].trim().to_string()
}

fn string_literal_arg(s: &str) -> Option<String> {
    let rest = s
        .split_once(char::is_whitespace)
        .map(|(_, r)| r.trim_start())?;
    if !rest.starts_with('"') {
        return None;
    }
    let inner = rest[1..].split_once('"')?.0.to_string();
    Some(unescape_go_string(&inner))
}

/// Extracts the second argument of `{{block "name" .}}` as a term source.
fn second_term_arg(s: &str) -> Option<Term> {
    let rest = s
        .split_once(char::is_whitespace)
        .map(|(_, r)| r.trim_start())?;
    let after_name = rest.split_once('"')?.1;
    let after_quote = after_name.split_once('"')?.1.trim();
    if after_quote.is_empty() {
        return None;
    }
    parse_term(tokenize(after_quote).ok()?.first()?).ok()?
}

fn find_top_level(s: &str, needle: &str) -> Option<usize> {
    let chars: Vec<char> = s.chars().collect();
    let nchars: Vec<char> = needle.chars().collect();
    let mut in_str = false;
    let mut i = 0;
    while i < chars.len() {
        match chars[i] {
            '"' => in_str = !in_str,
            c if !in_str && c == nchars[0] && chars[i..i + nchars.len()] == nchars[..] => {
                return Some(i);
            }
            _ => {}
        }
        i += 1;
    }
    None
}

fn unescape_go_string(inner: &str) -> String {
    let mut out = String::new();
    let mut chars = inner.chars();
    while let Some(c) = chars.next() {
        if c == '\\' {
            match chars.next() {
                Some('n') => out.push('\n'),
                Some('t') => out.push('\t'),
                Some('r') => out.push('\r'),
                Some(other) => out.push(other),
                None => out.push('\\'),
            }
        } else {
            out.push(c);
        }
    }
    out
}

/// Splits a pipeline source on top-level `|`.
fn split_pipes(src: &str) -> Vec<String> {
    let mut parts = Vec::new();
    let mut cur = String::new();
    let mut in_str = false;
    let mut prev_escape = false;
    for c in src.chars() {
        if in_str {
            cur.push(c);
            if c == '"' && !prev_escape {
                in_str = false;
            }
            prev_escape = c == '\\' && !prev_escape;
            continue;
        }
        match c {
            '"' => {
                in_str = true;
                cur.push(c);
            }
            '|' => parts.push(std::mem::take(&mut cur)),
            _ => cur.push(c),
        }
    }
    parts.push(cur);
    parts
}

struct Tok(String);

/// Tokenizes an action argument list into quoted strings, operators and
/// bare words.
fn tokenize(src: &str) -> Result<Vec<Tok>, String> {
    let mut toks = Vec::new();
    let chars: Vec<char> = src.chars().collect();
    let mut i = 0;
    while i < chars.len() {
        let c = chars[i];
        if c.is_whitespace() {
            i += 1;
            continue;
        }
        if c == '"' {
            let mut j = i + 1;
            let mut s = String::new();
            while j < chars.len() && chars[j] != '"' {
                if chars[j] == '\\' && j + 1 < chars.len() {
                    s.push('\\');
                    s.push(chars[j + 1]);
                    j += 2;
                } else {
                    s.push(chars[j]);
                    j += 1;
                }
            }
            if j >= chars.len() {
                return Err("unterminated string literal".to_string());
            }
            toks.push(Tok(format!("\"{s}\"")));
            i = j + 1;
            continue;
        }
        let mut j = i;
        while j < chars.len() && !chars[j].is_whitespace() && chars[j] != '|' && chars[j] != '"' {
            j += 1;
        }
        let word: String = chars[i..j].iter().collect();
        toks.push(Tok(word));
        i = j;
    }
    Ok(toks)
}

fn parse_term(tok: &Tok) -> Result<Option<Term>, String> {
    let w = &tok.0;
    if w.starts_with('"') {
        if w.len() < 2 || !w.ends_with('"') {
            return Err("bad string literal".to_string());
        }
        Ok(Some(Term::Str(unescape_go_string(&w[1..w.len() - 1]))))
    } else if let Ok(i) = w.parse::<i64>() {
        Ok(Some(Term::Int(i)))
    } else if w == "." {
        Ok(Some(Term::Dot))
    } else if w.starts_with('$') {
        let mut parts = w.split('.');
        let var = parts.next().unwrap_or("$").to_string();
        let path: Vec<String> = parts.map(str::to_string).collect();
        Ok(Some(Term::Field {
            var: Some(var),
            path,
        }))
    } else if let Some(stripped) = w.strip_prefix('.') {
        let path: Vec<String> = stripped.split('.').map(str::to_string).collect();
        Ok(Some(Term::Field { var: None, path }))
    } else if let Ok(f) = w.parse::<f64>() {
        if w.contains('.') {
            Ok(Some(Term::Float(f)))
        } else {
            Ok(Some(Term::Int(f as i64)))
        }
    } else {
        // Bare identifier: a function name or field chain on the dot.
        let path: Vec<String> = w.split('.').map(str::to_string).collect();
        Ok(Some(Term::Field { var: None, path }))
    }
}

/// Parses a pipeline source (keywords stripped) into commands.
fn parse_pipeline(src: &str) -> Result<Vec<Command>, String> {
    let mut cmds = Vec::new();
    for part in split_pipes(src) {
        let part = part.trim();
        if part.is_empty() {
            continue;
        }
        let toks = tokenize(part)?;
        let mut toks = toks.into_iter();
        let head_tok = toks.next().ok_or_else(|| "empty command".to_string())?;
        let head = parse_term(&head_tok)?
            .ok_or_else(|| format!("unexpected {:?} in head position", head_tok.0))?;
        let mut args = Vec::new();
        for t in toks {
            if let Some(term) = parse_term(&t)? {
                args.push(term);
            }
        }
        cmds.push(Command { head, args });
    }
    if cmds.is_empty() {
        return Err("empty pipeline".to_string());
    }
    Ok(cmds)
}

// ---------------------------------------------------------------------------
// Execution
// ---------------------------------------------------------------------------

/// Function table: name → implementation.
pub type FuncMap = BTreeMap<String, Func>;

/// Executes `nodes` with `dot`, appending rendered output to `out`.
pub fn execute(
    set: &TemplateSet,
    nodes: &[Node],
    dot: &Value,
    vars: &mut BTreeMap<String, Value>,
    funcs: &FuncMap,
    out: &mut String,
) -> Result<(), String> {
    for node in nodes {
        match node {
            Node::Text(t) => out.push_str(t),
            Node::Action(pipe) => {
                let v = exec_pipeline(set, pipe, dot, vars, funcs)?;
                out.push_str(&render_value(&v));
            }
            Node::Template {
                name,
                dot: dot_term,
            } => {
                let name_val = eval_term(set, name, dot, vars, funcs)?;
                let name = match name_val {
                    Value::Str(s) | Value::Html(s) => s,
                    other => {
                        return Err(format!(
                            "template: name of template to execute must be a string, \
                             given {}",
                            other.to_go_string()
                        ))
                    }
                };
                let dot_arg = match dot_term {
                    Some(t) => eval_term(set, t, dot, vars, funcs)?,
                    None => dot.clone(),
                };
                let body = set.get(&name).ok_or_else(|| {
                    format!("template: can't execute template {} (not defined)", name)
                })?;
                execute(set, body, &dot_arg, &mut vars.clone(), funcs, out)?;
            }
            Node::Block {
                name,
                dot: dot_term,
                body,
            } => {
                let dot_arg = match dot_term {
                    Some(t) => eval_term(set, t, dot, vars, funcs)?,
                    None => dot.clone(),
                };
                match set.get(name) {
                    Some(def) => execute(set, def, &dot_arg, &mut vars.clone(), funcs, out)?,
                    None => execute(set, body, &dot_arg, &mut vars.clone(), funcs, out)?,
                }
            }
            Node::If { branches, els } => {
                let mut taken = false;
                for (cond, branch) in branches {
                    let v = exec_pipeline(set, cond, dot, vars, funcs)?;
                    if v.is_truthy() {
                        execute(set, branch, dot, vars, funcs, out)?;
                        taken = true;
                        break;
                    }
                }
                if !taken {
                    if let Some(els) = els {
                        execute(set, els, dot, vars, funcs, out)?;
                    }
                }
            }
            Node::Range {
                key_var,
                val_var,
                seq,
                body,
                els,
            } => {
                let v = exec_pipeline(set, seq, dot, vars, funcs)?;
                let items: Vec<(Value, Value)> = match &v {
                    Value::Seq(s) => s.iter().map(|x| (Value::Int(0), x.clone())).collect(),
                    Value::Map(m) => m
                        .iter()
                        .map(|(k, x)| (Value::Str(k.clone()), x.clone()))
                        .collect(),
                    other => {
                        return Err(format!("range can't iterate over {}", other.to_go_string()))
                    }
                };
                if items.is_empty() {
                    if let Some(els) = els {
                        execute(set, els, dot, vars, funcs, out)?;
                    }
                } else {
                    for (i, (k, item)) in items.into_iter().enumerate() {
                        let idx = Value::Int(i as i64);
                        if let Some(kvar) = key_var {
                            let kv = if key_var == val_var { idx } else { k.clone() };
                            vars.insert(kvar.clone(), kv);
                        }
                        if let Some(vvar) = val_var {
                            if val_var != key_var {
                                vars.insert(vvar.clone(), item.clone());
                            }
                        }
                        execute(set, body, &item, vars, funcs, out)?;
                    }
                }
            }
            Node::With { pipe, body, els } => {
                let v = exec_pipeline(set, pipe, dot, vars, funcs)?;
                if v.is_truthy() {
                    execute(set, body, &v, vars, funcs, out)?;
                } else if let Some(els) = els {
                    execute(set, els, dot, vars, funcs, out)?;
                }
            }
        }
    }
    Ok(())
}

/// Renders a value into output text, escaping like html/template.
fn render_value(v: &Value) -> String {
    match v {
        Value::Html(s) => s.clone(),
        other => html_escape(&other.to_go_string()),
    }
}

fn exec_pipeline(
    set: &TemplateSet,
    pipe: &[Command],
    dot: &Value,
    vars: &mut BTreeMap<String, Value>,
    funcs: &FuncMap,
) -> Result<Value, String> {
    let mut fed: Option<Value> = None;
    let mut last = Value::Null;
    for cmd in pipe {
        last = exec_command(set, cmd, dot, fed.as_ref(), vars, funcs)?;
        fed = Some(last.clone());
    }
    Ok(last)
}

fn exec_command(
    set: &TemplateSet,
    cmd: &Command,
    dot: &Value,
    fed: Option<&Value>,
    vars: &mut BTreeMap<String, Value>,
    funcs: &FuncMap,
) -> Result<Value, String> {
    match &cmd.head {
        Term::Dot => Ok(if cmd.args.is_empty() {
            fed.cloned().unwrap_or_else(|| dot.clone())
        } else {
            return Err("cannot evaluate . with arguments".to_string());
        }),
        Term::Field { var, path } => {
            // Function call: single bare name that resolves in funcs.
            if path.len() == 1 && var.is_none() && funcs.contains_key(&path[0]) {
                return call_func(funcs, &path[0], &cmd.args, dot, vars, fed);
            }
            let start = match var {
                Some(v) => vars
                    .get(v)
                    .ok_or_else(|| format!("undefined variable \"{}\"", v))?,
                None => dot,
            };
            // Method call: `.Date.Format "layout"`.
            if !cmd.args.is_empty() && path.len() >= 2 {
                let (nav, method) = path.split_at(path.len() - 1);
                let base = exec_field_path(start, nav)?;
                let mut args = Vec::with_capacity(cmd.args.len() + 1);
                for a in &cmd.args {
                    args.push(eval_term(set, a, dot, vars, funcs)?);
                }
                if let Some(pv) = fed {
                    args.push(pv.clone());
                }
                return exec_method(&base, &method[0], args);
            }
            if !cmd.args.is_empty() {
                return Err(format!(
                    "can't evaluate field {} in type {}",
                    path.last().unwrap(),
                    type_name_of(start)
                ));
            }
            if let Some(fed) = fed {
                if path.len() == 1 {
                    // Piped value replaces a bare field lookup.
                    return Ok(fed.clone());
                }
            }
            exec_field_path(start, path)
        }
        Term::Str(s) => Ok(Value::Str(s.clone())),
        Term::Int(i) => Ok(Value::Int(*i)),
        Term::Float(f) => Ok(Value::Float(*f)),
    }
}

fn call_func(
    funcs: &FuncMap,
    name: &str,
    args: &[Term],
    dot: &Value,
    vars: &mut BTreeMap<String, Value>,
    fed: Option<&Value>,
) -> Result<Value, String> {
    let mut vals = Vec::with_capacity(args.len() + 1);
    for a in args {
        vals.push(eval_term(funcs_set_placeholder(), a, dot, vars, funcs)?);
    }
    // Go semantics: a piped value becomes the final argument.
    if let Some(pv) = fed {
        vals.push(pv.clone());
    }
    let f = &funcs[name];
    f(vals).map_err(|e| format!("error calling {name}: {e}"))
}

fn funcs_set_placeholder() -> &'static TemplateSet {
    // Terms never reference named templates inside function arguments; an
    // empty set keeps `eval_term` total.
    static EMPTY: std::sync::OnceLock<TemplateSet> = std::sync::OnceLock::new();
    EMPTY.get_or_init(TemplateSet::new)
}

fn exec_field_path(base: &Value, path: &[String]) -> Result<Value, String> {
    let mut cur = base.clone();
    for seg in path {
        cur = match &cur {
            Value::Map(m) => m.get(seg).cloned().ok_or_else(|| {
                format!("can't evaluate field {seg} in type map[string]interface {{}}")
            })?,
            other => {
                return Err(format!(
                    "can't evaluate field {seg} in type {}",
                    type_name_of(other)
                ))
            }
        };
    }
    Ok(cur)
}

fn type_name_of(v: &Value) -> &'static str {
    match v {
        Value::Null => "<nil>",
        Value::Bool(_) => "bool",
        Value::Int(_) => "int",
        Value::Float(_) => "float64",
        Value::Str(_) => "string",
        Value::Html(_) => "template.HTML",
        Value::Time(_) => "time.Time",
        Value::Seq(_) => "[]interface {}",
        Value::Map(_) => "map[string]interface {}",
    }
}

fn exec_method(base: &Value, method: &str, args: Vec<Value>) -> Result<Value, String> {
    match (base, method) {
        (Value::Time(_), "Format") if args.len() == 1 => match &args[0] {
            Value::Str(layout) => Ok(Value::Str(crate::gofmt::format_time(base, layout))),
            _ => Err("Format expects a string layout".to_string()),
        },
        _ => Err(format!(
            "can't evaluate method {method} on {}",
            type_name_of(base)
        )),
    }
}

/// The result of parsing an `{{if}}` chain: branches plus an optional
/// `{{else}}` body.
type IfChain = (Vec<(Vec<Command>, Vec<Node>)>, Option<Vec<Node>>);

fn eval_term(
    _set: &TemplateSet,
    term: &Term,
    dot: &Value,
    vars: &BTreeMap<String, Value>,
    funcs: &FuncMap,
) -> Result<Value, String> {
    match term {
        Term::Dot => Ok(dot.clone()),
        Term::Str(s) => Ok(Value::Str(s.clone())),
        Term::Int(i) => Ok(Value::Int(*i)),
        Term::Float(f) => Ok(Value::Float(*f)),
        Term::Field { var, path } => {
            if path.len() == 1 && var.is_none() && funcs.contains_key(&path[0]) {
                return Err("function reference not allowed as argument".to_string());
            }
            let start = match var {
                Some(v) => vars
                    .get(v)
                    .ok_or_else(|| format!("undefined variable \"{}\"", v))?,
                None => dot,
            };
            exec_field_path(start, path)
        }
    }
}
/// Renders a word as a Go action token for error text: `end` → `{{end}}`.
fn kw_action(word: &str) -> String {
    format!("{{{{{word}}}}}")
}

#[cfg(test)]
mod dbg_tests {
    use super::*;
    #[test]
    fn dbg_footer() {
        let src =
            r##"{{define "partials/footer.html"}}<footer>&copy; {{ .Year }}</footer>{{end}}"##;
        let r = parse_file(src);
        println!(
            "{:?}",
            r.as_ref()
                .map(|p| p.defines.keys().cloned().collect::<Vec<_>>())
        );
        r.unwrap();
    }
}

/// Finds the next `{{` action opener in `s` (character offsets).
fn find_action_open(chars: &[char]) -> Option<usize> {
    let mut i = 0;
    while i + 1 < chars.len() {
        if chars[i] == '{' && chars[i + 1] == '{' {
            return Some(i);
        }
        i += 1;
    }
    None
}

#[cfg(test)]
mod dbg2 {
    use super::*;
    use crate::funcmap::default_func_map;
    use crate::value::Value;
    #[test]
    fn dbg_exec() {
        let mut set: TemplateSet = BTreeMap::new();
        set.insert(
            "t".to_string(),
            parse_file(r##"{{define "c"}}{{ urlize .Title }}{{end}}x{{template "p" .}}"##)
                .unwrap()
                .body,
        );
        let funcs = default_func_map();
        let d = Value::map([("Title", Value::str("Café"))]);
        let mut out = String::new();
        let r = execute(&set, &set["t"], &d, &mut BTreeMap::new(), &funcs, &mut out);
        println!(
            "ERR={r:?} OUT={out:?} PARSED={:#?} DEF={:#?}",
            parse_file(r##"{{define "c"}}{{ urlize .Title }}{{end}}x{{template "p" .}}"##),
            parse_file(r##"{{define "c"}}{{ urlize .Title }}{{end}}x{{template "p" .}}"##)
                .unwrap()
                .defines
        );
    }
}
