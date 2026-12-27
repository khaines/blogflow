package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
)

func TestHealthcheckHost(t *testing.T) {
	for value, want := range map[string]string{
		"": "localhost", "0.0.0.0": "localhost", "::": "localhost", "::ffff:0.0.0.0": "localhost", "example.com": "localhost",
		"127.0.0.1": "127.0.0.1", "::ffff:127.0.0.1": "127.0.0.1", "192.0.2.10": "192.0.2.10",
		"::1": "::1", "fe80::1%eth0": "fe80::1%eth0",
	} {
		t.Setenv("BLOGFLOW_SERVER_OPS_HOST", value)
		if got := healthcheckHost(); got != want {
			t.Errorf("healthcheckHost() with %q = %q, want %q", value, got, want)
		}
	}
}

// The check asks the address in the variable, not localhost, also when private
// health is off and the port is the main one.
func TestRunHealthcheck_DialsOpsHost(t *testing.T) {
	ln := newTestHealthServer(t, http.StatusOK) // on 127.0.0.1 only
	defer ln.Close()                            //nolint:errcheck
	args := []string{"--port", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
	t.Setenv("BLOGFLOW_SERVER_PRIVATE_HEALTH", "false")

	for host, want := range map[string]int{"127.0.0.1": 0, "::1": 1} {
		t.Setenv("BLOGFLOW_SERVER_OPS_HOST", host)
		if code := runHealthcheck(args); code != want {
			t.Errorf("ops host %s: exit code = %d, want %d", host, code, want)
		}
	}
}

// An IPv6 address needs brackets in the URL.
func TestRunHealthcheck_IPv6OpsHost(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})} //nolint:gosec // G112: test server
	go srv.Serve(ln)                                                                            //nolint:errcheck
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("BLOGFLOW_SERVER_OPS_HOST", "::1")
	if code := runHealthcheck([]string{"--port", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

// The check never goes through a proxy. Not parallel: it replaces the default
// transport, with a proxy that Go would also use for loopback.
func TestRunHealthcheck_UsesNoProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	http.DefaultTransport = &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	t.Cleanup(func() { http.DefaultTransport = old })

	ln := newTestHealthServer(t, http.StatusOK)
	defer ln.Close() //nolint:errcheck
	if code := runHealthcheck([]string{"--port", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

// flag.Parse stops at such an argument, so the check would probe the default
// port and pass on the wrong listener. The argument is never printed.
func TestRunHealthcheck_RefusesArguments(t *testing.T) {
	const want = "healthcheck: unexpected argument: it is not a flag. Remove it, because healthcheck would ignore every flag after it\n"
	ln := newTestHealthServer(t, http.StatusOK)
	defer ln.Close() //nolint:errcheck
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	t.Setenv("BLOGFLOW_SERVER_PORT", port)

	for _, args := range [][]string{{"canary9"}, {"--port", port, "canary9"}, {"canary9", "--port", "1"}} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stderr
		os.Stderr = w
		code := runHealthcheck(args)
		os.Stderr = old
		_ = w.Close()
		out, _ := io.ReadAll(r)
		if code != 1 || string(out) != want {
			t.Errorf("args %q: exit code = %d, stderr = %q", args, code, out)
		}
	}
}
