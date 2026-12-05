//! Small network/path utilities used by validation (port of the Go
//! `net.ParseCIDR`/`net.ParseIP`/`url.Parse`/`fs.ValidPath` checks).

/// Parses an IPv4 or IPv6 address literal.
pub fn parse_ip(s: &str) -> Option<()> {
    if s.contains(':') {
        // Minimal IPv6 validation: hex groups and optional "::" compression.
        let mut groups = 0usize;
        let mut compressed = false;
        let mut prev_empty = false;
        for part in s.split(':') {
            if part.is_empty() {
                if prev_empty {
                    return None;
                }
                prev_empty = true;
                compressed = true;
                continue;
            }
            prev_empty = false;
            if part.len() > 4 || !part.chars().all(|c| c.is_ascii_hexdigit()) {
                return None;
            }
            groups += 1;
        }
        if !compressed && groups != 8 {
            return None;
        }
        if compressed && groups > 7 {
            return None;
        }
        Some(())
    } else {
        // IPv4: four dot-separated decimal octets.
        let octs: Vec<&str> = s.split('.').collect();
        if octs.len() != 4 {
            return None;
        }
        for o in octs {
            if o.is_empty() || o.len() > 3 || !o.chars().all(|c| c.is_ascii_digit()) {
                return None;
            }
            if o.parse::<u16>().ok()? > 255 {
                return None;
            }
        }
        Some(())
    }
}

/// Parses a CIDR block (`a.b.c.d/n` or IPv6 form). Returns the network
/// string and prefix length.
pub fn parse_cidr(s: &str) -> Result<(String, u32), ()> {
    let (addr, prefix) = s.split_once('/').ok_or(())?;
    let plen: u32 = prefix.parse().map_err(|_| ())?;
    if addr.contains(':') {
        if plen > 128 {
            return Err(());
        }
        parse_ip(addr).ok_or(())?;
    } else {
        if plen > 32 {
            return Err(());
        }
        parse_ip(addr).ok_or(())?;
    }
    Ok((addr.to_string(), plen))
}

/// Validates a URL with an http/https scheme and a non-empty host.
pub fn valid_http_url(s: &str) -> bool {
    let lower = s.to_ascii_lowercase();
    let (scheme, _rest) = match lower.split_once("://") {
        Some(p) => p,
        None => return false,
    };
    if scheme != "http" && scheme != "https" {
        return false;
    }
    // Strip optional userinfo, then take the host part up to '/' or '?'.
    let after = &s[3 + scheme.len()..];
    let hostpart = after.split(['/', '?', '#']).next().unwrap_or("");
    let host = hostpart.rsplit('@').next().unwrap_or("");
    if host.is_empty() {
        return false;
    }
    // Host may carry a port.
    let hostonly = host.split(':').next().unwrap_or("");
    !hostonly.is_empty()
}

/// `io/fs.ValidPath` semantics: `"."` or slash-separated non-empty
/// elements that are neither `"."` nor `".."`.
pub fn valid_fs_path(name: &str) -> bool {
    if name == "." {
        return true;
    }
    let mut rest = name;
    loop {
        let idx = rest.find('/').unwrap_or(rest.len());
        let elem = &rest[..idx];
        if elem.is_empty() || elem == "." || elem == ".." {
            return false;
        }
        if idx == rest.len() {
            return true;
        }
        rest = &rest[idx + 1..];
    }
}
