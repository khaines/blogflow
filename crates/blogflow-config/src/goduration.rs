//! Go `time.ParseDuration` semantics: signed sequences of decimal numbers
//! with units `ns`, `us`/`µs`, `ms`, `s`, `m`, `h`; `"0"` is valid; a bare
//! number is only valid when zero.

use std::time::Duration;

/// Parses a Go duration string (e.g. `"5s"`, `"1h30m"`, `"500ms"`).
pub fn parse_go_duration(s: &str) -> Result<Duration, String> {
    let s = s.trim();
    if s.is_empty() {
        return Err("time: invalid duration".to_string());
    }
    let (sign, rest) = match s.strip_prefix('-') {
        Some(r) => (-1i64, r),
        None => (1i64, s.strip_prefix('+').unwrap_or(s)),
    };
    if rest == "0" {
        return Ok(Duration::ZERO);
    }
    let mut total_nanos: f64 = 0.0;
    let chars: Vec<char> = rest.chars().collect();
    let mut i = 0;
    let mut saw_number = false;
    while i < chars.len() {
        // Number (possibly fractional).
        let start = i;
        let mut saw_dot = false;
        while i < chars.len() && (chars[i].is_ascii_digit() || chars[i] == '.') {
            if chars[i] == '.' {
                if saw_dot {
                    return Err("time: invalid duration".to_string());
                }
                saw_dot = true;
            }
            i += 1;
        }
        if start == i {
            return Err("time: invalid duration".to_string());
        }
        let num: String = chars[start..i].iter().collect();
        let value: f64 = num
            .parse()
            .map_err(|_| "time: invalid duration".to_string())?;
        // Unit.
        let unit_start = i;
        while i < chars.len() && chars[i].is_alphabetic() {
            i += 1;
        }
        let unit: String = chars[unit_start..i].iter().collect();
        let mult: f64 = match unit.as_str() {
            "ns" => 1.0,
            "us" | "\u{00b5}s" => 1_000.0,
            "ms" => 1_000_000.0,
            "s" => 1_000_000_000.0,
            "m" => 60.0 * 1_000_000_000.0,
            "h" => 3600.0 * 1_000_000_000.0,
            _ => return Err(format!("time: unknown unit {unit:?} in duration {s:?}")),
        };
        total_nanos += value * mult;
        saw_number = true;
    }
    if !saw_number {
        return Err("time: invalid duration".to_string());
    }
    let nanos = (total_nanos * sign as f64) as i128;
    if !(0..=i64::MAX as i128).contains(&nanos.abs()) {
        return Err("time: invalid duration".to_string());
    }
    Ok(Duration::from_nanos(nanos.unsigned_abs() as u64))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_parse_go_duration() {
        assert_eq!(parse_go_duration("5s").unwrap(), Duration::from_secs(5));
        assert_eq!(
            parse_go_duration("1h30m").unwrap(),
            Duration::from_secs(5400)
        );
        assert_eq!(
            parse_go_duration("500ms").unwrap(),
            Duration::from_millis(500)
        );
        assert_eq!(parse_go_duration("0").unwrap(), Duration::ZERO);
        assert!(parse_go_duration("5").is_err());
        assert!(parse_go_duration("abc").is_err());
        assert!(parse_go_duration("").is_err());
        assert!(parse_go_duration("5x").is_err());
    }
}
