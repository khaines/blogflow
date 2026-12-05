//! Go `time.Format` reference-layout rendering for [`Value::Time`].
//!
//! Implements the reference-time tokens the templates use (`2006`, `06`,
//! `January`, `Jan`, `Mon`, `Monday`, `01`, `1`, `02`, `2`, `15`, `03`,
//! `3`, `PM`, `pm`, `MST`, `-0700`, `-07:00`, `Z07:00`, `04`, `05`) with
//! literal pass-through, in UTC (the front-matter dates the engine parses
//! are UTC).

use chrono::{DateTime, Datelike, Timelike, Utc};

use crate::value::Value;

/// Formats `v` (must be a [`Value::Time`]) using a Go reference layout.
pub fn format_time(v: &Value, layout: &str) -> String {
    let t = match v {
        Value::Time(t) => *t,
        _ => return v.to_go_string(),
    };
    format_with_layout(&t, layout)
}

fn format_with_layout(t: &DateTime<Utc>, layout: &str) -> String {
    let chars: Vec<char> = layout.chars().collect();
    let mut out = String::new();
    let mut i = 0;
    while i < chars.len() {
        // Try each reference token, longest first where ambiguous.
        let rest: String = chars[i..].iter().collect();
        if let Some(tok) = match_token(&rest) {
            out.push_str(&render_token(t, tok));
            i += tok.chars().count();
            continue;
        }
        out.push(chars[i]);
        i += 1;
    }
    out
}

/// Recognised Go reference tokens, matched longest-first.
const TOKENS: &[&str] = &[
    "MST", "-07:00", "-0700", "Z07:00", "Z0700", "January", "Monday", "Jan", "Mon", "2006", "01",
    "02", "15", "03", "04", "05", "06", "PM", "pm", "AM", "am", "2", "1", "3", "4", "5",
];

fn match_token(rest: &str) -> Option<&'static str> {
    TOKENS.iter().copied().find(|tok| rest.starts_with(tok))
}

fn render_token(t: &DateTime<Utc>, tok: &str) -> String {
    match tok {
        "2006" => format!("{:04}", t.year()),
        "06" => format!("{:02}", t.year() % 100),
        "January" => full_month(t.month()).to_string(),
        "Jan" => short_month(t.month()).to_string(),
        "Monday" => full_weekday(t.weekday()).to_string(),
        "Mon" => short_weekday(t.weekday()).to_string(),
        "01" => format!("{:02}", t.month()),
        "1" => format!("{}", t.month()),
        "02" => format!("{:02}", t.day()),
        "2" => format!("{}", t.day()),
        "15" => format!("{:02}", t.hour()),
        "03" => {
            let h = t.hour() % 12;
            format!("{:02}", if h == 0 { 12 } else { h })
        }
        "3" => {
            let h = t.hour() % 12;
            format!("{}", if h == 0 { 12 } else { h })
        }
        "PM" | "pm" => {
            if t.hour() < 12 {
                "AM".into()
            } else {
                "PM".into()
            }
        }
        "AM" | "am" => {
            if t.hour() < 12 {
                "AM".into()
            } else {
                "PM".into()
            }
        }
        "04" => format!("{:02}", t.minute()),
        "4" => format!("{}", t.minute()),
        "05" => format!("{:02}", t.second()),
        "5" => format!("{}", t.second()),
        "MST" => "UTC".to_string(),
        "-0700" | "Z0700" => "+0000".to_string(),
        "-07:00" | "Z07:00" => "+00:00".to_string(),
        _ => tok.to_string(),
    }
}

fn full_month(m: u32) -> &'static str {
    [
        "",
        "January",
        "February",
        "March",
        "April",
        "May",
        "June",
        "July",
        "August",
        "September",
        "October",
        "November",
        "December",
    ]
    .get(m as usize)
    .copied()
    .unwrap_or("")
}

fn short_month(m: u32) -> &'static str {
    [
        "", "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ]
    .get(m as usize)
    .copied()
    .unwrap_or("")
}

fn full_weekday(d: chrono::Weekday) -> &'static str {
    use chrono::Weekday::*;
    match d {
        Mon => "Monday",
        Tue => "Tuesday",
        Wed => "Wednesday",
        Thu => "Thursday",
        Fri => "Friday",
        Sat => "Saturday",
        Sun => "Sunday",
    }
}

fn short_weekday(d: chrono::Weekday) -> &'static str {
    use chrono::Weekday::*;
    match d {
        Mon => "Mon",
        Tue => "Tue",
        Wed => "Wed",
        Thu => "Thu",
        Fri => "Fri",
        Sat => "Sat",
        Sun => "Sun",
    }
}
