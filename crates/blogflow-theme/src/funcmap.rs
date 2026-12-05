//! Default template functions (port of `defaultFuncMap` in
//! `internal/theme/theme.go`) plus the html/template builtins the
//! templates use, and the `urlize` transliteration pipeline.

use chrono::Utc;
use std::collections::BTreeMap;

use unicode_general_category::get_general_category;
use unicode_normalization::UnicodeNormalization;

use crate::renderer::{Func, FuncMap};
use crate::value::Value;

/// Builds the default function table: the ten Go FuncMap names plus the
/// comparison/boolean builtins.
pub fn default_func_map() -> FuncMap {
    let mut m: FuncMap = BTreeMap::new();
    let f = |g: fn(Vec<Value>) -> Result<Value, String>| -> Func { std::sync::Arc::new(g) };

    m.insert("formatDate".into(), f(format_date));
    m.insert("now".into(), f(now));
    m.insert("lower".into(), f(lower));
    m.insert("upper".into(), f(upper));
    m.insert("truncate".into(), f(truncate));
    m.insert("readingTime".into(), f(reading_time));
    m.insert("urlize".into(), f(urlize_func));
    m.insert("add".into(), f(add));
    m.insert("sub".into(), f(sub));
    m.insert("seq".into(), f(seq));

    // html/template builtins.
    m.insert("eq".into(), f(compare));
    m.insert("ne".into(), f(ne));
    m.insert("lt".into(), f(cmp_lt));
    m.insert("le".into(), f(cmp_le));
    m.insert("gt".into(), f(cmp_gt));
    m.insert("ge".into(), f(cmp_ge));
    m.insert("and".into(), f(logic_and));
    m.insert("or".into(), f(logic_or));
    m.insert("not".into(), f(logic_not));
    m
}

// -- FuncMap functions ------------------------------------------------------

fn format_date(args: Vec<Value>) -> Result<Value, String> {
    let (t, layout) = two_args(&args, "formatDate")?;
    match (&t, &layout) {
        (Value::Time(t), Value::Str(l)) => {
            let v = Value::Time(*t);
            Ok(Value::Str(crate::gofmt::format_time(&v, l)))
        }
        (other, _) => Err(format!(
            "formatDate expects time.Time and string layout, got {} and {}",
            other.to_go_string(),
            args.get(1).map(|v| v.to_go_string()).unwrap_or_default()
        )),
    }
}

fn now(_args: Vec<Value>) -> Result<Value, String> {
    Ok(Value::Time(Utc::now()))
}

fn lower(args: Vec<Value>) -> Result<Value, String> {
    let (s,) = one_arg(&args, "lower")?;
    Ok(Value::Str(str_of(&s)?.to_lowercase()))
}

fn upper(args: Vec<Value>) -> Result<Value, String> {
    let (s,) = one_arg(&args, "upper")?;
    Ok(Value::Str(str_of(&s)?.to_uppercase()))
}

fn truncate(args: Vec<Value>) -> Result<Value, String> {
    let (s, n) = two_args(&args, "truncate")?;
    let s = str_of(&s)?;
    let n = n
        .as_int()
        .ok_or_else(|| "truncate expects an int count".to_string())?;
    if n <= 0 {
        return Ok(Value::Str(String::new()));
    }
    let runes: Vec<char> = s.chars().collect();
    if (runes.len() as i64) <= n {
        return Ok(Value::Str(s.to_string()));
    }
    let truncated: String = runes[..n as usize].iter().collect();
    if let Some(idx) = truncated.rfind(' ').filter(|i| *i > 0) {
        Ok(Value::Str(format!("{}…", &truncated[..idx])))
    } else {
        Ok(Value::Str(format!("{truncated}…")))
    }
}

fn reading_time(args: Vec<Value>) -> Result<Value, String> {
    let (content,) = one_arg(&args, "readingTime")?;
    let words = content.to_go_string().split_whitespace().count() as i64;
    Ok(Value::Int((words / 200).max(1)))
}

fn urlize_func(args: Vec<Value>) -> Result<Value, String> {
    let (s,) = one_arg(&args, "urlize")?;
    Ok(Value::Str(urlize(&str_of(&s)?)))
}

fn add(args: Vec<Value>) -> Result<Value, String> {
    let (a, b) = two_args(&args, "add")?;
    let (a, b) = int_pair(a, b, "add")?;
    Ok(Value::Int(a + b))
}

fn sub(args: Vec<Value>) -> Result<Value, String> {
    let (a, b) = two_args(&args, "sub")?;
    let (a, b) = int_pair(a, b, "sub")?;
    Ok(Value::Int(a - b))
}

fn seq(args: Vec<Value>) -> Result<Value, String> {
    let (start, end) = two_args(&args, "seq")?;
    let start = start
        .as_int()
        .ok_or_else(|| "seq expects ints".to_string())?;
    let end = end.as_int().ok_or_else(|| "seq expects ints".to_string())?;
    if end - start > 10000 || end - start < 0 {
        return Err(format!("seq: range {} exceeds maximum 10000", end - start));
    }
    Ok(Value::Seq((start..=end).map(Value::Int).collect()))
}

// -- builtins ----------------------------------------------------------------

fn eq_impl(args: &[Value], negate: bool) -> Result<Value, String> {
    if args.len() < 2 {
        return Err("wrong number of args".to_string());
    }
    for pair in args.windows(2) {
        let same = values_equal(&pair[0], &pair[1]);
        if same == negate {
            return Ok(Value::Bool(true));
        }
    }
    Ok(Value::Bool(false))
}

fn compare(args: Vec<Value>) -> Result<Value, String> {
    eq_impl(&args, false)
}

fn ne(args: Vec<Value>) -> Result<Value, String> {
    eq_impl(&args, true)
}

fn values_equal(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Null, Value::Null) => true,
        (Value::Bool(x), Value::Bool(y)) => x == y,
        (Value::Str(x), Value::Str(y)) => x == y,
        (Value::Html(x), Value::Html(y)) => x == y,
        (Value::Int(x), Value::Int(y)) => x == y,
        (Value::Float(x), Value::Float(y)) => x == y,
        (Value::Int(x), Value::Float(y)) | (Value::Float(y), Value::Int(x)) => *x as f64 == *y,
        _ => false,
    }
}

fn cmp_lt(args: Vec<Value>) -> Result<Value, String> {
    ordered(args, Ordering::Less)
}

fn cmp_le(args: Vec<Value>) -> Result<Value, String> {
    ordered(args, Ordering::LessOrEqual)
}

fn cmp_gt(args: Vec<Value>) -> Result<Value, String> {
    ordered(args, Ordering::Greater)
}

fn cmp_ge(args: Vec<Value>) -> Result<Value, String> {
    ordered(args, Ordering::GreaterOrEqual)
}

/// Comparison outcomes for lt/le/gt/ge (Go text/template operators).
#[derive(Clone, Copy, PartialEq, Eq)]
enum Ordering {
    Less,
    LessOrEqual,
    Greater,
    GreaterOrEqual,
}

fn ordered(args: Vec<Value>, want: Ordering) -> Result<Value, String> {
    if args.len() != 2 {
        return Err("comparison takes exactly two arguments".to_string());
    }
    let ord = match (&args[0], &args[1]) {
        (Value::Int(a), Value::Int(b)) => a.cmp(b),
        (Value::Float(a), Value::Float(b)) => a.partial_cmp(b).ok_or("NaN comparison")?,
        (Value::Int(a), Value::Float(b)) => {
            let a = *a as f64;
            a.partial_cmp(b).ok_or("NaN comparison")?
        }
        (Value::Float(a), Value::Int(b)) => {
            let b = *b as f64;
            a.partial_cmp(&b).ok_or("NaN comparison")?
        }
        (Value::Str(a), Value::Str(b)) => a.cmp(b),
        _ => return Err("invalid type for comparison".to_string()),
    };
    let holds = matches!(
        (want, ord),
        (Ordering::Less, std::cmp::Ordering::Less)
            | (Ordering::LessOrEqual, std::cmp::Ordering::Less)
            | (Ordering::LessOrEqual, std::cmp::Ordering::Equal)
            | (Ordering::Greater, std::cmp::Ordering::Greater)
            | (Ordering::GreaterOrEqual, std::cmp::Ordering::Greater)
            | (Ordering::GreaterOrEqual, std::cmp::Ordering::Equal)
    );
    Ok(Value::Bool(holds))
}

fn logic_and(args: Vec<Value>) -> Result<Value, String> {
    for a in args {
        if !a.is_truthy() {
            return Ok(a);
        }
    }
    Ok(Value::Bool(true))
}

fn logic_or(args: Vec<Value>) -> Result<Value, String> {
    for a in args {
        if a.is_truthy() {
            return Ok(a);
        }
    }
    Ok(Value::Bool(false))
}

fn logic_not(args: Vec<Value>) -> Result<Value, String> {
    if args.len() != 1 {
        return Err("not takes exactly one argument".to_string());
    }
    Ok(Value::Bool(!args[0].is_truthy()))
}

// -- coercion helpers ---------------------------------------------------------

fn one_arg(args: &[Value], name: &str) -> Result<(Value,), String> {
    if args.len() != 1 {
        return Err(format!(
            "{name} takes exactly one argument, got {}",
            args.len()
        ));
    }
    Ok((args[0].clone(),))
}

fn two_args(args: &[Value], name: &str) -> Result<(Value, Value), String> {
    if args.len() != 2 {
        return Err(format!(
            "{name} takes exactly two arguments, got {}",
            args.len()
        ));
    }
    Ok((args[0].clone(), args[1].clone()))
}

fn str_of(v: &Value) -> Result<String, String> {
    match v {
        Value::Str(s) | Value::Html(s) => Ok(s.clone()),
        other => Err(format!("expected string, found {}", other.to_go_string())),
    }
}

fn int_pair(a: Value, b: Value, name: &str) -> Result<(i64, i64), String> {
    let ai = a.as_int().ok_or_else(|| format!("{name} expects ints"))?;
    let bi = b.as_int().ok_or_else(|| format!("{name} expects ints"))?;
    Ok((ai, bi))
}

// -- urlize --------------------------------------------------------------------

/// Non-decomposable Latin characters mapped to ASCII equivalents (Go
/// `latinTranslit`).
const LATIN_TRANSLIT: &[(char, &str)] = &[
    ('ß', "ss"),
    ('æ', "ae"),
    ('œ', "oe"),
    ('ø', "o"),
    ('đ', "d"),
    ('ł', "l"),
    ('þ', "th"),
    ('ð', "d"),
];

/// Converts a human-readable title into a URL-safe slug.
///
/// Lowercases, NFKD-decomposes, strips combining marks, transliterates
/// non-decomposable Latin characters, maps spaces to `-`, keeps
/// `[a-z0-9-]` plus non-Latin letters/numbers, and NFC-recomposes.
pub fn urlize(s: &str) -> String {
    let s = s.to_lowercase();
    let s: String = s.nfkd().collect();
    let mut s = s;
    for (old, repl) in LATIN_TRANSLIT {
        s = s.replace(*old, repl);
    }
    s = s.replace(' ', "-");

    let mut b = String::new();
    for r in s.chars() {
        if r.is_ascii_lowercase() || r.is_ascii_digit() || r == '-' {
            b.push(r);
        } else if get_general_category(r)
            == unicode_general_category::GeneralCategory::NonspacingMark
        {
            // Drop combining marks (diacritics) left over from NFKD.
        } else if r.is_alphabetic() || r.is_numeric() {
            // Keep non-Latin scripts (CJK, Cyrillic, Arabic, …) as-is.
            b.push(r);
        }
    }
    b.nfc().collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_urlize_ascii() {
        assert_eq!(urlize("Hello World"), "hello-world");
        assert_eq!(urlize("Hello, World!"), "hello-world");
        assert_eq!(urlize("a  b"), "a--b");
        assert_eq!(urlize(""), "");
        assert_eq!(urlize("my-post"), "my-post");
    }

    #[test]
    fn test_urlize_diacritics_and_translit() {
        assert_eq!(urlize("café"), "cafe");
        assert_eq!(urlize("Ärger über Öl"), "arger-uber-ol");
        assert_eq!(urlize("Straße"), "strasse");
        assert_eq!(urlize("Ærodynamik"), "aerodynamik");
        assert_eq!(urlize("Œuvre"), "oeuvre");
        assert_eq!(urlize("Ørsted"), "orsted");
        assert_eq!(urlize("Łódź"), "lodz");
        assert_eq!(urlize("Þór"), "thor");
        assert_eq!(urlize("Norðurland"), "nordurland");
        assert_eq!(urlize("İstanbul"), "istanbul");
        assert_eq!(urlize("hello\u{200B}world"), "helloworld");
        assert_eq!(urlize("break\u{00AD}point"), "breakpoint");
    }

    #[test]
    fn test_urlize_non_latin() {
        assert_eq!(urlize("你好世界"), "你好世界");
        assert_eq!(urlize("서울 타워"), "서울-타워");
        assert_eq!(urlize("Привет Мир"), "привет-мир");
    }
}
