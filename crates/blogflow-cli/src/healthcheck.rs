//! Port of `cmd/blogflow/healthcheck.go` — the `healthcheck` subcommand.
//!
//! Performs an HTTP GET against the local `/healthz` endpoint and exits 0
//! on success (HTTP 200) or 1 on any failure, so distroless containers
//! (no curl/wget) can use the binary itself as the Docker HEALTHCHECK or
//! a Kubernetes liveness probe.

use std::io::{Read, Write};
use std::net::{TcpStream, TcpStream as _};
use std::time::Duration;

/// The healthcheck probe timeout.
pub const HEALTHCHECK_TIMEOUT: Duration = Duration::from_secs(2);
/// The path probed.
pub const HEALTHCHECK_PATH: &str = "/healthz";
/// The port probed when none is configured.
pub const DEFAULT_PORT: i64 = 8080;

/// Returns the port to probe when `--port` is not supplied.
///
/// Honours the server's runtime configuration: with
/// `BLOGFLOW_SERVER_PRIVATE_HEALTH` enabled, `/healthz` is served only on
/// the ops port (`BLOGFLOW_SERVER_OPS_PORT`, falling back to the
/// deprecated `BLOGFLOW_SERVER_METRICS_PORT` alias); otherwise it follows
/// `BLOGFLOW_SERVER_PORT`, falling back to the compiled-in default.
pub fn default_port() -> i64 {
    let private = std::env::var("BLOGFLOW_SERVER_PRIVATE_HEALTH")
        .ok()
        .and_then(|v| v.parse::<bool>().ok())
        .unwrap_or(false);
    if private {
        if let Some(n) = env_port("BLOGFLOW_SERVER_OPS_PORT") {
            return n;
        }
        if let Some(n) = env_port("BLOGFLOW_SERVER_METRICS_PORT") {
            return n;
        }
    }
    if let Some(n) = env_port("BLOGFLOW_SERVER_PORT") {
        return n;
    }
    DEFAULT_PORT
}

fn env_port(key: &str) -> Option<i64> {
    std::env::var(key).ok().and_then(|v| v.trim().parse::<i64>().ok()).filter(|n| *n > 0)
}

/// Runs the healthcheck. `args` are the arguments after the subcommand
/// (e.g. `["--port", "8081"]`). Returns the process exit code.
pub fn run(args: &[String]) -> i32 {
    let mut port = default_port();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--port" | "-port" if i + 1 < args.len() => {
                match args[i + 1].parse::<i64>() {
                    Ok(n) if n > 0 => port = n,
                    _ => {
                        eprintln!("healthcheck: invalid port {:?}", args[i + 1]);
                        return 1;
                    }
                }
                i += 2;
            }
            "--port=" | "-port=" => {
                let v = args[i].trim_start_matches('-').trim_start_matches("port=");
                match v.parse::<i64>() {
                    Ok(n) if n > 0 => port = n,
                    _ => {
                        eprintln!("healthcheck: invalid port {v:?}");
                        return 1;
                    }
                }
                i += 1;
            }
            other => {
                eprintln!("healthcheck: unknown flag {other:?}");
                return 1;
            }
        }
    }

    let url_port = port;
    match probe(url_port) {
        Ok(status) if status == 200 => 0,
        Ok(status) => {
            eprintln!("healthcheck: unhealthy (status {status})");
            1
        }
        Err(e) => {
            eprintln!("healthcheck: {e}");
            1
        }
    }
}

/// Performs the HTTP GET and returns the status code.
fn probe(port: i64) -> std::io::Result<u16> {
    let addr = format!("localhost:{port}");
    let mut stream = TcpStream::connect(&addr)?;
    stream.set_read_timeout(Some(HEALTHCHECK_TIMEOUT))?;
    stream.set_write_timeout(Some(HEALTHCHECK_TIMEOUT))?;
    let req = format!(
        "GET {HEALTHCHECK_PATH} HTTP/1.0\r\nHost: localhost:{port}\r\nUser-Agent: blogflow-healthcheck\r\nConnection: close\r\n\r\n"
    );
    stream.write_all(req.as_bytes())?;
    let mut buf = Vec::new();
    stream.read_to_end(&mut buf)?;
    let head = String::from_utf8_lossy(&buf);
    let status_line = head.lines().next().unwrap_or("");
    let code: u16 = status_line
        .split_whitespace()
        .nth(1)
        .and_then(|v| v.parse().ok())
        .unwrap_or(0);
    Ok(code)
}