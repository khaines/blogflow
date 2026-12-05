//! Behaviour test: security headers match the expected set with HSTS
//! gated on tls_terminated.

use blogflow_server::security;

/// security headers match the expected set with hsts gated on tls_terminated
#[test]
fn security_headers_match_the_expected_set_with_hsts_gated_on_tls_terminated() {
    // Without TLS termination: the restrictive set, no HSTS.
    let mut headers = Vec::new();
    security::apply(&mut headers, false, 31_536_000);
    let get = |name: &str| {
        headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.clone())
    };

    assert_eq!(get("X-Content-Type-Options").unwrap(), "nosniff");
    assert_eq!(get("X-Frame-Options").unwrap(), "SAMEORIGIN");
    assert_eq!(
        get("Referrer-Policy").unwrap(),
        "strict-origin-when-cross-origin"
    );
    assert_eq!(
        get("Content-Security-Policy").unwrap(),
        "default-src 'none'; script-src 'self'; object-src 'none'; \
connect-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' https: data:; \
font-src 'self' https:; base-uri 'self'; form-action 'self'; \
frame-ancestors 'self'"
    );
    assert_eq!(
        get("Permissions-Policy").unwrap(),
        "camera=(), microphone=(), geolocation=(), payment=(), usb=(), \
browsing-topics=(), interest-cohort=()"
    );
    assert!(
        get("Strict-Transport-Security").is_none(),
        "HSTS must be absent without TLS"
    );

    // With TLS termination: HSTS appears with the configured max-age.
    let mut headers = Vec::new();
    security::apply(&mut headers, true, 63_072_000);
    let hsts = headers
        .iter()
        .find(|(k, _)| k == "Strict-Transport-Security")
        .map(|(_, v)| v.clone())
        .expect("HSTS with tls_terminated");
    assert_eq!(hsts, "max-age=63072000; includeSubDomains");

    // Applying twice does not duplicate headers.
    security::apply(&mut headers, true, 63_072_000);
    let csp_count = headers
        .iter()
        .filter(|(k, _)| k == "Content-Security-Policy")
        .count();
    assert_eq!(csp_count, 1);
}
