//! Client-IP resolution behind trusted reverse proxies (port of
//! `internal/server/clientip.go`). The X-Forwarded-For chain is walked
//! from the right; the first untrusted hop is returned.

/// Resolves the real client IP from a request, honouring forwarded
/// headers only when the request originates from a trusted proxy CIDR.
pub struct ClientIpResolver {
    trusted: Vec<(String, u32, bool)>, // (network text, prefix len, is_v6)
}

impl ClientIpResolver {
    /// Creates a resolver with the given trusted proxy CIDRs. An empty
    /// list means forwarded headers are never trusted.
    pub fn new(cidrs: &[String]) -> Result<ClientIpResolver, String> {
        let mut trusted = Vec::new();
        for cidr in cidrs {
            let cidr = cidr.trim();
            if let Some((net, prefix)) = cidr.split_once('/') {
                let prefix: u32 = prefix
                    .parse()
                    .map_err(|_| format!("invalid IP or CIDR: {cidr:?}"))?;
                let is_v6 = net.contains(':');
                if is_v6 && prefix > 128 {
                    return Err(format!("invalid IP or CIDR: {cidr:?}"));
                }
                if !is_v6 && prefix > 32 {
                    return Err(format!("invalid IP or CIDR: {cidr:?}"));
                }
                trusted.push((net.to_string(), prefix, is_v6));
            } else {
                // Bare IP — wrap as /32 or /128.
                let is_v6 = cidr.contains(':');
                if cidr.parse::<std::net::IpAddr>().is_err() {
                    return Err(format!("invalid IP or CIDR: {cidr:?}"));
                }
                trusted.push((cidr.to_string(), if is_v6 { 128 } else { 32 }, is_v6));
            }
        }
        Ok(ClientIpResolver { trusted })
    }

    /// Returns the best-effort real client IP for the request.
    ///
    /// `remote_addr` is like `"1.2.3.4:5678"`; `xff_lines` are all
    /// X-Forwarded-For header values in order; `x_real_ip` is the
    /// X-Real-IP header value.
    pub fn client_ip(&self, remote_addr: &str, xff_lines: &[String], x_real_ip: &str) -> String {
        let remote_ip = extract_ip(remote_addr);
        if !self.is_trusted(&remote_ip) {
            return remote_ip;
        }

        if !xff_lines.is_empty() {
            let joined = xff_lines.join(",");
            let hops: Vec<&str> = joined.split(',').collect();
            let mut leftmost = String::new();
            let mut saw_hop = false;
            for raw in hops.iter().rev() {
                let raw = raw.trim();
                if raw.is_empty() {
                    continue;
                }
                saw_hop = true;
                let Some(ip) = normalize_hop(raw) else { break };
                if !self.is_trusted(&ip) {
                    return ip;
                }
                leftmost = ip;
            }
            if !leftmost.is_empty() {
                return leftmost;
            }
            if saw_hop {
                return remote_ip;
            }
            // Empty X-Forwarded-For: fall through to X-Real-IP.
        }

        if let Some(ip) = normalize_hop(x_real_ip.trim()) {
            return ip;
        }

        remote_ip
    }

    fn is_trusted(&self, ip: &str) -> bool {
        let Ok(parsed) = ip.parse::<std::net::IpAddr>() else {
            return false;
        };
        self.trusted
            .iter()
            .any(|(net, prefix, is_v6)| cidr_contains(net, *prefix, *is_v6, parsed))
    }
}

fn cidr_contains(net_str: &str, prefix_len: u32, is_v6: bool, target: std::net::IpAddr) -> bool {
    if is_v6 {
        let (Ok(net), std::net::IpAddr::V6(addr)) = (net_str.parse::<std::net::Ipv6Addr>(), target)
        else {
            return false;
        };
        if prefix_len > 128 {
            return false;
        }
        let mask: u128 = if prefix_len == 0 {
            0
        } else {
            u128::MAX << (128 - prefix_len)
        };
        u128::from(net) & mask == u128::from(addr) & mask
    } else {
        let (Ok(net), std::net::IpAddr::V4(addr)) = (net_str.parse::<std::net::Ipv4Addr>(), target)
        else {
            return false;
        };
        if prefix_len > 32 {
            return false;
        }
        let mask = if prefix_len == 0 {
            0
        } else {
            u32::MAX << (32 - prefix_len)
        };
        u32::from(net) & mask == u32::from(addr) & mask
    }
}

/// Strips the port from an address like "1.2.3.4:5678" or "[::1]:80".
pub fn extract_ip(addr: &str) -> String {
    // SplitHostPort equivalent.
    if let Some(rest) = addr.strip_prefix('[') {
        if let Some(close) = rest.find(']') {
            return rest[..close].to_string();
        }
        return addr.to_string();
    }
    match addr.rsplit_once(':') {
        Some((host, port)) if !port.is_empty() && port.chars().all(|c| c.is_ascii_digit()) => {
            host.to_string()
        }
        _ => addr.to_string(),
    }
}

/// Parses a forwarded-for hop that may carry a port, IPv6 brackets or an
/// IPv6 zone, returning the bare canonical IP.
pub fn normalize_hop(hop: &str) -> Option<String> {
    if hop.is_empty() {
        return None;
    }
    if let Ok(addr) = hop.parse::<std::net::IpAddr>() {
        return Some(addr.to_string());
    }
    // host:port (IPv4 or bracketed IPv6).
    if let Some(rest) = hop.strip_prefix('[') {
        if let Some(close) = rest.find(']') {
            let inner = &rest[..close];
            let after = &rest[close + 1..];
            if let Some(port) = after.strip_prefix(':') {
                if !port.is_empty() && port.chars().all(|c| c.is_ascii_digit()) {
                    if let Ok(addr) = inner.parse::<std::net::Ipv6Addr>() {
                        return Some(addr.to_string());
                    }
                }
            }
        }
    }
    if let Some((host, port)) = hop.rsplit_once(':') {
        if !port.is_empty() && port.chars().all(|c| c.is_ascii_digit()) {
            if let Ok(addr) = host.parse::<std::net::IpAddr>() {
                return Some(addr.to_string());
            }
        }
    }
    // "[v6]" without a port.
    if hop.len() > 2 && hop.starts_with('[') && hop.ends_with(']') {
        if let Ok(addr) = hop[1..hop.len() - 1].parse::<std::net::Ipv6Addr>() {
            return Some(addr.to_string());
        }
    }
    None
}
/// The gitops IP-resolver seam: the webhook strategy calls this to resolve
/// the client IP behind trusted proxies.
impl blogflow_gitops::IPResolver for ClientIpResolver {
    fn client_ip(
        &self,
        remote_addr: &str,
        headers: &std::collections::BTreeMap<String, String>,
    ) -> String {
        let xff = headers
            .get("x-forwarded-for")
            .map(|v| v.as_str())
            .unwrap_or("");
        let x_real_ip = headers.get("x-real-ip").map(|v| v.as_str()).unwrap_or("");
        let xff_lines: Vec<String> = if xff.is_empty() {
            Vec::new()
        } else {
            xff.split(',').map(|s| s.trim().to_string()).collect()
        };
        self.client_ip(remote_addr, &xff_lines, x_real_ip)
    }
}
