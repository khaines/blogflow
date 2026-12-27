package server

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// statusForHeadOfSize sends a head of size bytes on a new connection.
func statusForHeadOfSize(t *testing.T, addr string, size int) int {
	t.Helper()
	const head, end = "GET /healthz HTTP/1.1\r\nHost: x\r\nConnection: close\r\nX-Pad: ", "\r\n\r\n"
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck // test connection
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	// The server may close before it has read everything: ignore write errors.
	_, _ = io.WriteString(conn, head+strings.Repeat("a", size-len(head)-len(end))+end)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read the answer to %d bytes: %v", size, err)
	}
	defer resp.Body.Close() //nolint:errcheck // test response
	return resp.StatusCode
}

// Both listeners accept 64 KiB of request line and headers and refuse 80 KiB. #435
func TestListenersLimitRequestHeaders(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.OpsPort = 9090 // builds the ops server; the test brings its own listener
	s := New(cfg, slog.New(slog.DiscardHandler))
	s.RegisterRoutes(testRouteOptions())

	for name, srv := range map[string]*http.Server{"public": s.httpServer, "ops": s.OpsServer()} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve(ln) }()
			defer srv.Close() //nolint:errcheck // test server
			for size, want := range map[int]int{65536: http.StatusOK, 81920: http.StatusRequestHeaderFieldsTooLarge} {
				if got := statusForHeadOfSize(t, ln.Addr().String(), size); got != want {
					t.Errorf("request of %d bytes: status %d, want %d", size, got, want)
				}
			}
		})
	}
}
