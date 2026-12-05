//! `slog.NewTextHandler`-style `key=value` text logging on stderr.
//!
//! Mirrors the Go engine's log format: `time=... level=INFO msg=... k=v`
//! lines with Go-style quoting, plus `trace_id`/`span_id` injection when an
//! OpenTelemetry span is active (set via [`set_trace_context_provider`]).

use std::fmt::Write as _;
use std::io::Write as _;
use std::sync::OnceLock;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// A structured log field value.
#[derive(Debug, Clone)]
pub enum Field {
    /// String value.
    Str(String),
    /// Integer value.
    I64(i64),
    /// Floating-point value.
    F64(f64),
    /// Boolean value.
    Bool(bool),
    /// Duration value rendered Go-slog style (e.g. `1.234ms`).
    Dur(Duration),
    /// Optional string; `None` fields are omitted from the line.
    OptStr(Option<String>),
}

impl Field {
    fn render(&self) -> Option<String> {
        match self {
            Field::Str(s) => Some(quote_if_needed(s)),
            Field::I64(v) => Some(v.to_string()),
            Field::F64(v) => Some(format_duration_like(*v)),
            Field::Bool(b) => Some(b.to_string()),
            Field::Dur(d) => Some(quote_if_needed(&format_go_duration(*d))),
            Field::OptStr(None) => None,
            Field::OptStr(Some(s)) => Some(quote_if_needed(s)),
        }
    }
}

/// Verbosity levels, mirroring `slog.Level`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum Level {
    /// Debug.
    Debug,
    /// Info.
    Info,
    /// Warn.
    Warn,
    /// Error.
    Error,
}

impl Level {
    fn as_str(self) -> &'static str {
        match self {
            Level::Debug => "DEBUG",
            Level::Info => "INFO",
            Level::Warn => "WARN",
            Level::Error => "ERROR",
        }
    }
}

/// The active trace-context provider (installed by the OTel init module).
type TraceProvider = Box<dyn Fn() -> Option<(String, String)> + Send + Sync>;

static TRACE_PROVIDER: OnceLock<TraceProvider> = OnceLock::new();

/// Installs the provider consulted for `trace_id`/`span_id` injection. The
/// OTel init module installs one that returns the active span context when
/// tracing is enabled; without it, no trace fields are ever emitted.
pub fn set_trace_context_provider(
    f: impl Fn() -> Option<(String, String)> + Send + Sync + 'static,
) {
    let _ = TRACE_PROVIDER.set(Box::new(f));
}

fn trace_context() -> Option<(String, String)> {
    TRACE_PROVIDER.get().and_then(|f| f())
}

/// A structured logger writing slog-style text lines to stderr.
pub struct Logger {
    level: std::sync::atomic::AtomicU8,
}

impl Default for Logger {
    fn default() -> Self {
        Self::new(Level::Info)
    }
}

impl Logger {
    /// Creates a logger at the given minimum level.
    pub fn new(level: Level) -> Self {
        Self {
            level: std::sync::atomic::AtomicU8::new(level as u8),
        }
    }

    /// Returns the current minimum level.
    pub fn level(&self) -> Level {
        match self.level.load(std::sync::atomic::Ordering::Relaxed) {
            0 => Level::Debug,
            1 => Level::Info,
            2 => Level::Warn,
            _ => Level::Error,
        }
    }

    /// Raises or lowers the minimum level (e.g. `--dev` → Debug).
    pub fn set_level(&self, level: Level) {
        self.level
            .store(level as u8, std::sync::atomic::Ordering::Relaxed);
    }

    /// Logs at Debug, if enabled.
    pub fn debug(&self, msg: &str, fields: &[(&str, Field)]) {
        self.log(Level::Debug, msg, fields);
    }
    /// Logs at Info, if enabled.
    pub fn info(&self, msg: &str, fields: &[(&str, Field)]) {
        self.log(Level::Info, msg, fields);
    }
    /// Logs at Warn, if enabled.
    pub fn warn(&self, msg: &str, fields: &[(&str, Field)]) {
        self.log(Level::Warn, msg, fields);
    }
    /// Logs at Error, if enabled.
    pub fn error(&self, msg: &str, fields: &[(&str, Field)]) {
        self.log(Level::Error, msg, fields);
    }

    fn log(&self, level: Level, msg: &str, fields: &[(&str, Field)]) {
        if level < self.level() {
            return;
        }
        let mut line = String::new();
        let _ = write!(
            line,
            "time={} level={} msg={}",
            rfc3339_millis(),
            level.as_str(),
            quote_if_needed(msg)
        );
        for (k, v) in fields {
            if let Some(rendered) = v.render() {
                let _ = write!(line, " {}={}", k, rendered);
            }
        }
        if let Some((trace_id, span_id)) = trace_context() {
            let _ = write!(line, " trace_id={} span_id={}", trace_id, span_id);
        }
        line.push('\n');
        let stderr = std::io::stderr();
        let mut handle = stderr.lock();
        let _ = handle.write_all(line.as_bytes());
        let _ = handle.flush();
    }
}

/// Formats an f64 the way Go renders float log values (`%v`): integers stay
/// bare, fractions use the shortest representation.
fn format_duration_like(v: f64) -> String {
    if v == v.trunc() && v.abs() < 1e15 {
        format!("{}", v as i64)
    } else {
        format!("{}", v)
    }
}

/// Formats a duration the way Go's `slog` text handler does (e.g.
/// `1.017506437s`, `502.345µs`, `1h0m0.1s`).
fn format_go_duration(d: Duration) -> String {
    if d.is_zero() {
        return "0s".to_string();
    }
    let secs = d.as_secs();
    let nanos = d.subsec_nanos();
    if secs == 0 {
        if nanos >= 1_000_000 {
            return format!("{:.3}ms", nanos as f64 / 1e6);
        }
        if nanos >= 1_000 {
            return format!("{:.3}\u{b5}s", nanos as f64 / 1e3);
        }
        return format!("{}ns", nanos);
    }
    let hours = secs / 3600;
    let minutes = (secs % 3600) / 60;
    let rest = secs % 60;
    let mut out = String::new();
    if hours > 0 {
        let _ = write!(out, "{}h", hours);
    }
    if minutes > 0 || hours > 0 {
        let _ = write!(out, "{}m", minutes);
    }
    if nanos > 0 {
        let frac = format!("{:09}", nanos);
        let frac = frac.trim_end_matches('0');
        let _ = write!(out, "{}.{}s", rest, frac);
    } else {
        let _ = write!(out, "{}s", rest);
    }
    out
}

fn rfc3339_millis() -> String {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or(Duration::ZERO);
    let secs = now.as_secs() as i64;
    let millis = now.subsec_millis();
    // Days since epoch → y/m/d (Howard Hinnant's civil algorithm).
    let days = secs.div_euclid(86_400);
    let rem = secs.rem_euclid(86_400);
    let (h, m, s) = ((rem / 3600) % 24, (rem / 60) % 60, rem % 60);
    let (y, mth, d) = civil_from_days(days);
    format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}.{:03}Z",
        y, mth, d, h, m, s, millis
    )
}

/// Converts days since 1970-01-01 to a proleptic Gregorian (y, m, d).
fn civil_from_days(days: i64) -> (i64, u32, u32) {
    let z = days + 719_468;
    let era = if z >= 0 { z } else { z - 146_096 } / 146_097;
    let doe = z - era * 146_097;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146_096) / 365;
    let y = yoe + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = (doy - (153 * mp + 2) / 5 + 1) as u32;
    let m = if mp < 10 { mp + 3 } else { mp - 9 } as u32;
    (if m <= 2 { y + 1 } else { y }, m, d)
}

/// Quotes a value the way slog's TextHandler does when the value contains
/// characters outside the safe set or is empty.
fn quote_if_needed(s: &str) -> String {
    let needs_quote = s.is_empty()
        || !s
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.' | ':' | '/'));
    if !needs_quote {
        return s.to_string();
    }
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for c in s.chars() {
        match c {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\n' => out.push_str("\\n"),
            '\t' => out.push_str("\\t"),
            '\r' => out.push_str("\\r"),
            _ => out.push(c),
        }
    }
    out.push('"');
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_go_duration_formatting() {
        assert_eq!(format_go_duration(Duration::ZERO), "0s");
        assert_eq!(format_go_duration(Duration::from_micros(1017)), "1.017ms");
        assert_eq!(format_go_duration(Duration::from_secs(5)), "5s");
        assert_eq!(
            format_go_duration(Duration::from_secs(3661) + Duration::from_millis(100)),
            "1h1m1.1s"
        );
    }

    #[test]
    fn test_quoting() {
        assert_eq!(quote_if_needed("plain"), "plain");
        assert_eq!(quote_if_needed(""), "\"\"");
        assert_eq!(quote_if_needed("two words"), "\"two words\"");
        assert_eq!(quote_if_needed("a\"b"), "\"a\\\"b\"");
        assert_eq!(quote_if_needed("/{$}"), "\"/{$}\"");
    }

    #[test]
    fn test_rfc3339_shape() {
        let t = rfc3339_millis();
        assert_eq!(t.len(), 24);
        assert!(t.ends_with('Z'));
        assert!(t.chars().nth(4) == Some('-'));
    }
}
