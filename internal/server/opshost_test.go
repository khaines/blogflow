package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"
)

func TestNew_OpsListenerAddrDefault(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.OpsPort = 19096

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if got := s.OpsServer().Addr; got != ":19096" {
		t.Errorf("ops Addr = %q, want %q", got, ":19096")
	}
}

func TestNew_OpsListenerAddrFromOpsHost(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.OpsPort = 19096
	cfg.Server.OpsHost = "127.0.0.1"

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if got := s.OpsServer().Addr; got != "127.0.0.1:19096" {
		t.Errorf("ops Addr = %q, want %q", got, "127.0.0.1:19096")
	}
	if got, want := s.httpServer.Addr, fmt.Sprintf(":%d", cfg.Server.Port); got != want {
		t.Errorf("public Addr = %q, want %q", got, want)
	}
}

// Only an IPv4 address means IPv4 alone: with the network "tcp", Go would listen
// on IPv6 too for 0.0.0.0.
func TestStartOps_Network(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	_ = probe.Close()

	for _, row := range []struct {
		host   string
		v4, v6 bool // does the listener answer on 127.0.0.1, and on ::1
	}{
		{"0.0.0.0", true, false},
		{"", true, true},
		{"::1", false, true},
	} {
		t.Run("ops_host="+row.host, func(t *testing.T) {
			free, err := net.Listen("tcp", ":0") //nolint:gosec // G102: the port must be free on every address
			if err != nil {
				t.Fatal(err)
			}
			port := free.Addr().(*net.TCPAddr).Port
			_ = free.Close()

			cfg := defaultTestConfig()
			cfg.Server.OpsPort = port
			cfg.Server.OpsHost = row.host
			s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			done := make(chan error, 1)
			go func() { done <- s.StartOps() }()
			t.Cleanup(func() {
				_ = s.Shutdown(context.Background())
				if err := <-done; err != nil {
					t.Error(err)
				}
			})

			answers := func(host string) bool {
				c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), time.Second)
				if err == nil {
					_ = c.Close()
				}
				return err == nil
			}
			deadline := time.Now().Add(5 * time.Second)
			for !answers("127.0.0.1") && !answers("::1") {
				if time.Now().After(deadline) {
					t.Fatal("ops listener did not answer")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if v4, v6 := answers("127.0.0.1"), answers("::1"); v4 != row.v4 || v6 != row.v6 {
				t.Errorf("answers on 127.0.0.1 = %t, on ::1 = %t, want %t and %t", v4, v6, row.v4, row.v6)
			}
		})
	}
}
