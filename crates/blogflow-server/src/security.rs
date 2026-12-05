//! Security headers middleware (port of
//! `internal/server/server.go` `securityHeadersMiddleware`).

/// The restrictive CSP applied to every response.
pub const CSP: &str = "default-src 'none'; script-src 'self'; object-src 'none'; \
connect-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' https: data:; \
font-src 'self' https:; base-uri 'self'; form-action 'self'; \
frame-ancestors 'self'";

/// The Permissions-Policy applied to every response.
pub const PERMISSIONS_POLICY: &str = "camera=(), microphone=(), geolocation=(), \
payment=(), usb=(), browsing-topics=(), interest-cohort=()";

/// Applies the security header set to a response builder. HSTS is added
/// only when `tls_terminated` is set.
pub fn apply(headers: &mut Vec<(String, String)>, tls_terminated: bool, hsts_max_age: i64) {
    let set = |headers: &mut Vec<(String, String)>, name: &str, value: &str| {
        headers.retain(|(k, _)| k != name);
        headers.push((name.to_string(), value.to_string()));
    };
    set(headers, "X-Content-Type-Options", "nosniff");
    set(headers, "X-Frame-Options", "SAMEORIGIN");
    set(
        headers,
        "Referrer-Policy",
        "strict-origin-when-cross-origin",
    );
    set(headers, "Content-Security-Policy", CSP);
    set(headers, "Permissions-Policy", PERMISSIONS_POLICY);
    if tls_terminated {
        set(
            headers,
            "Strict-Transport-Security",
            &format!("max-age={hsts_max_age}; includeSubDomains"),
        );
    }
}
