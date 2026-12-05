//! Value model for the hand-rolled Go-template renderer.
//!
//! Mirrors the data the Go handlers pass to `html/template`: strings,
//! booleans, ints, floats, pre-rendered HTML (`template.HTML`), times,
//! slices and struct-like maps. `Html` values are emitted raw; every other
//! value interpolated into the output is HTML-escaped (html/template
//! semantics as exercised by the existing templates).

use std::collections::BTreeMap;

use chrono::{DateTime, Utc};

/// A template value.
#[derive(Clone, Debug)]
pub enum Value {
    /// Go `nil`.
    Null,
    Bool(bool),
    Int(i64),
    Float(f64),
    /// A plain string; HTML-escaped when printed.
    Str(String),
    /// `template.HTML` — emitted raw, never escaped.
    Html(String),
    /// A UTC timestamp.
    Time(DateTime<Utc>),
    Seq(Vec<Value>),
    /// Struct-like record with named fields.
    Map(BTreeMap<String, Value>),
}

impl Value {
    /// Builds a record from ordered pairs (duplicates keep the last).
    pub fn map<K: Into<String>, V: Into<Value>>(pairs: impl IntoIterator<Item = (K, V)>) -> Self {
        let mut m = BTreeMap::new();
        for (k, v) in pairs {
            m.insert(k.into(), v.into());
        }
        Value::Map(m)
    }

    /// Convenience: a plain string value.
    pub fn str(s: impl Into<String>) -> Self {
        Value::Str(s.into())
    }

    /// Convenience: an HTML (raw, unescaped) value.
    pub fn html(s: impl Into<String>) -> Self {
        Value::Html(s.into())
    }

    /// Go `html/template` truthiness: nil, false, 0, 0.0 and empty
    /// strings/slices/maps are false; everything else is true.
    pub fn is_truthy(&self) -> bool {
        match self {
            Value::Null => false,
            Value::Bool(b) => *b,
            Value::Int(i) => *i != 0,
            Value::Float(f) => *f != 0.0,
            Value::Str(s) => !s.is_empty(),
            Value::Html(s) => !s.is_empty(),
            Value::Time(_) => true,
            Value::Seq(s) => !s.is_empty(),
            Value::Map(m) => !m.is_empty(),
        }
    }

    /// Go `%v`-style rendering (no escaping). Used for `{{.}}`,
    /// `readingTime` inputs and error text.
    pub fn to_go_string(&self) -> String {
        match self {
            Value::Null => "<nil>".to_string(),
            Value::Bool(b) => b.to_string(),
            Value::Int(i) => i.to_string(),
            Value::Float(f) => format_float_go(*f),
            Value::Str(s) => s.clone(),
            Value::Html(s) => s.clone(),
            Value::Time(t) => t.format("%Y-%m-%d %H:%M:%S +0000 UTC").to_string(),
            Value::Seq(s) => {
                let parts: Vec<String> = s.iter().map(Value::to_go_string).collect();
                format!("[{}]", parts.join(" "))
            }
            Value::Map(m) => {
                let parts: Vec<String> = m
                    .iter()
                    .map(|(k, v)| format!("{k}:{}", Value::to_go_string(v)))
                    .collect();
                format!("map[{}]", parts.join(" "))
            }
        }
    }

    /// Best-effort coercion to an integer (Go `cast.MakeInt64`).
    pub fn as_int(&self) -> Option<i64> {
        match self {
            Value::Int(i) => Some(*i),
            Value::Bool(b) => Some(i64::from(*b)),
            Value::Float(f) if f.fract() == 0.0 => Some(*f as i64),
            Value::Str(s) => s.trim().parse().ok(),
            _ => None,
        }
    }

    /// Best-effort coercion to a float.
    pub fn as_float(&self) -> Option<f64> {
        match self {
            Value::Int(i) => Some(*i as f64),
            Value::Float(f) => Some(*f),
            Value::Str(s) => s.trim().parse().ok(),
            _ => None,
        }
    }
}

/// Go `%v` formatting for floats (strconv 'g'-ish shortest form).
pub fn format_float_go(f: f64) -> String {
    if f.is_nan() {
        return "NaN".to_string();
    }
    if f.is_infinite() {
        return if f > 0.0 {
            "+Inf".to_string()
        } else {
            "-Inf".to_string()
        };
    }
    if f == f.trunc() && f.abs() < 1e21 {
        format!("{f:.0}")
    } else {
        format!("{f}")
    }
}

/// HTML-escapes a string exactly like Go's `html.EscapeString`:
/// `&` → `&amp;`, `<` → `&lt;`, `>` → `&gt;`, `"` → `&#34;`, `'` → `&#39;`.
pub fn html_escape(s: &str) -> String {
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
