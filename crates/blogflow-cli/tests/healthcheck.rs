//! Behaviour test: the `healthcheck` subcommand exits 0 only on HTTP
//! 200 and resolves its port with the documented precedence.

use std::net::TcpListener;

/// Starts a one-shot HTTP server on an ephemeral port returning the given
/// status for `/healthz`; returns the port.
fn spawn_health_server(status: u16) -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind");
    let port = listener.local_addr().unwrap().port();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(mut stream) = stream else { break };
            use std::io::{Read, Write};
            let mut buf = [0u8; 1024];
            let _ = stream.read(&mut buf);
            let reason = match status {
                200 => "OK",
                503 => "Service Unavailable",
                _ => "Error",
            };
            let resp = format!(
                "HTTP/1.1 {status} {reason}\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"
            );
            let _ = stream.write_all(resp.as_bytes());
            let _ = stream.flush();
        }
    });
    port
}

/// healthcheck exits zero only on http 200 using documented port precedence
#[test]
fn healthcheck_exits_zero_only_on_http_200_using_documented_port_precedence() {
    // Healthy: exit 0.
    let port = spawn_health_server(200);
    let args = vec!["--port".to_string(), port.to_string()];
    assert_eq!(blogflow_cli::healthcheck::run(&args), 0);

    // Unhealthy (503): exit 1.
    let port = spawn_health_server(503);
    let args = vec!["--port".to_string(), port.to_string()];
    assert_eq!(blogflow_cli::healthcheck::run(&args), 1);

    // Connection refused: exit 1 (bind then drop to guarantee refusal).
    let refused = {
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        l.local_addr().unwrap().port()
    };
    let args = vec!["--port".to_string(), refused.to_string()];
    assert_eq!(blogflow_cli::healthcheck::run(&args), 1);

    // Unknown flag: exit 1.
    let args = vec!["--bogus".to_string()];
    assert_eq!(blogflow_cli::healthcheck::run(&args), 1);

    // Documented port precedence (env-driven; run serially in one test).
    // Default.
    std::env::remove_var("BLOGFLOW_SERVER_PRIVATE_HEALTH");
    std::env::remove_var("BLOGFLOW_SERVER_OPS_PORT");
    std::env::remove_var("BLOGFLOW_SERVER_METRICS_PORT");
    std::env::remove_var("BLOGFLOW_SERVER_PORT");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 8080);

    // Custom server port.
    std::env::set_var("BLOGFLOW_SERVER_PORT", "9090");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 9090);

    // Private health uses the ops port.
    std::env::set_var("BLOGFLOW_SERVER_PRIVATE_HEALTH", "true");
    std::env::set_var("BLOGFLOW_SERVER_OPS_PORT", "8081");
    std::env::set_var("BLOGFLOW_SERVER_METRICS_PORT", "9090");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 8081);

    // Private health prefers ops over the metrics alias.
    std::env::remove_var("BLOGFLOW_SERVER_OPS_PORT");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 9090);

    // Private health without ops/metrics falls back to the server port.
    std::env::remove_var("BLOGFLOW_SERVER_METRICS_PORT");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 9090);

    // Private health without any port falls back to the default.
    std::env::remove_var("BLOGFLOW_SERVER_PORT");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 8080);

    // private=false ignores ops and metrics.
    std::env::set_var("BLOGFLOW_SERVER_PRIVATE_HEALTH", "false");
    std::env::set_var("BLOGFLOW_SERVER_OPS_PORT", "8081");
    std::env::set_var("BLOGFLOW_SERVER_METRICS_PORT", "9090");
    assert_eq!(blogflow_cli::healthcheck::default_port(), 8080);

    // Cleanup.
    std::env::remove_var("BLOGFLOW_SERVER_PRIVATE_HEALTH");
    std::env::remove_var("BLOGFLOW_SERVER_OPS_PORT");
    std::env::remove_var("BLOGFLOW_SERVER_METRICS_PORT");
}
