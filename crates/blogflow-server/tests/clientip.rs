//! Behaviour test: client IP is resolved from forwarded headers right to
//! left.

use blogflow_server::clientip::ClientIpResolver;

/// client ip is resolved from forwarded headers right to left
#[test]
fn client_ip_is_resolved_from_forwarded_headers_right_to_left() {
    // Untrusted proxy: forwarded headers are ignored entirely.
    let r = ClientIpResolver::new(&[]).unwrap();
    assert_eq!(
        r.client_ip("203.0.113.7:5678", &["10.0.0.1".to_string()], ""),
        "203.0.113.7"
    );

    // Trusted proxy: walk the XFF chain from the right; the first
    // untrusted hop is the client.
    let r = ClientIpResolver::new(&["10.0.0.0/8".to_string()]).unwrap();
    assert_eq!(
        r.client_ip("10.0.0.1:1234", &["198.51.100.9, 10.0.0.2".to_string()], ""),
        "198.51.100.9"
    );
    // Every hop trusted → left-most returned.
    assert_eq!(
        r.client_ip("10.0.0.1:1234", &["10.0.0.5, 10.0.0.6".to_string()], ""),
        "10.0.0.5"
    );
    // Multiple XFF lines are joined before walking (some proxies add a
    // new header line instead of extending the existing one).
    assert_eq!(
        r.client_ip(
            "10.0.0.1:1234",
            &["10.0.0.2".to_string(), "198.51.100.9".to_string()],
            ""
        ),
        "198.51.100.9"
    );
    // A non-IP hop ("unknown") ends the walk; nothing left of it is
    // attributable, so RemoteAddr is returned.
    assert_eq!(
        r.client_ip("10.0.0.1:1234", &["unknown".to_string()], ""),
        "10.0.0.1"
    );
    // Hops with ports, IPv6 brackets, and zones are normalised.
    assert_eq!(
        r.client_ip("10.0.0.1:1234", &["[2001:db8::1]:443".to_string()], ""),
        "2001:db8::1"
    );
    // X-Real-IP is consulted only when XFF is absent/empty.
    assert_eq!(
        r.client_ip("10.0.0.1:1234", &[], "198.51.100.3"),
        "198.51.100.3"
    );
    assert_eq!(
        r.client_ip("10.0.0.1:1234", &["".to_string()], "198.51.100.3"),
        "198.51.100.3"
    );
    // Bare-IP trusted entries work as /32.
    let r = ClientIpResolver::new(&["10.0.0.1".to_string()]).unwrap();
    assert_eq!(
        r.client_ip("10.0.0.1:9", &["198.51.100.9".to_string()], ""),
        "198.51.100.9"
    );
    // Invalid CIDRs are rejected at construction.
    assert!(ClientIpResolver::new(&["not-an-ip".to_string()]).is_err());
}
