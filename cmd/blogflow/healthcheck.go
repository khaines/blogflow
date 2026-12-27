package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

const (
	healthcheckTimeout = 2 * time.Second
	healthcheckPath    = "/healthz"
	defaultPort        = 8080
)

// healthcheckDefaultPort returns the port to probe when --port is not supplied.
// It honors the server's runtime configuration so the built-in Docker
// HEALTHCHECK keeps working when health & readiness are moved to the internal
// ops port via private_health: with BLOGFLOW_SERVER_PRIVATE_HEALTH enabled,
// /healthz is served only on the ops port (BLOGFLOW_SERVER_OPS_PORT, or the
// deprecated BLOGFLOW_SERVER_METRICS_PORT alias). Otherwise it follows
// BLOGFLOW_SERVER_PORT, falling back to the compiled-in default.
func healthcheckDefaultPort() int {
	if private, _ := strconv.ParseBool(os.Getenv("BLOGFLOW_SERVER_PRIVATE_HEALTH")); private {
		// Prefer the canonical ops port; fall back to the deprecated metrics_port alias.
		if n, err := strconv.Atoi(os.Getenv("BLOGFLOW_SERVER_OPS_PORT")); err == nil && n > 0 {
			return n
		}
		if n, err := strconv.Atoi(os.Getenv("BLOGFLOW_SERVER_METRICS_PORT")); err == nil && n > 0 {
			return n
		}
	}
	if n, err := strconv.Atoi(os.Getenv("BLOGFLOW_SERVER_PORT")); err == nil && n > 0 {
		return n
	}
	return defaultPort
}

// healthcheckHost returns the address in BLOGFLOW_SERVER_OPS_HOST if it is one
// address, and localhost otherwise. The main port listens on every address, so
// it answers there too.
func healthcheckHost() string {
	host := config.ServerConfig{OpsHost: os.Getenv("BLOGFLOW_SERVER_OPS_HOST")}.OpsBindHost()
	if a, err := netip.ParseAddr(host); err == nil && !a.IsUnspecified() {
		return host
	}
	return "localhost"
}

// runHealthcheck performs an HTTP GET against the local /healthz endpoint
// and exits 0 on success (HTTP 200) or 1 on any failure. This allows
// distroless containers (no curl/wget) to use the binary itself as a
// Docker HEALTHCHECK or Kubernetes liveness probe command.
func runHealthcheck(args []string) int {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	port := fs.Int("port", healthcheckDefaultPort(), "port to probe")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}

	if fs.NArg() > 0 {
		// Never print the argument: it can be anything.
		fmt.Fprintln(os.Stderr, "healthcheck: unexpected argument: it is not a flag. Remove it, because healthcheck would ignore every flag after it")
		return 1
	}

	target := url.URL{Scheme: "http", Host: net.JoinHostPort(healthcheckHost(), strconv.Itoa(*port)), Path: healthcheckPath}

	// No proxy: this is a request to the process's own host, and Go exempts
	// only localhost and loopback addresses from HTTP_PROXY.
	client := &http.Client{Timeout: healthcheckTimeout, Transport: &http.Transport{}}
	resp, err := client.Get(target.String())
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort close

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: unhealthy (status %d)\n", resp.StatusCode)
		return 1
	}
	return 0
}
