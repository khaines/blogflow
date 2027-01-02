package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

// OpsReady closes once the ops listener is bound, and stays open in the two
// cases where there is nothing to wait for: no ops port (StartOps returns
// without binding) and a failed bind (the caller learns of it through the
// error, not through this channel). #508
func TestOpsReady(t *testing.T) {
	t.Run("closes after a successful bind", func(t *testing.T) {
		cfg := defaultTestConfig()
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Server.OpsPort = probe.Addr().(*net.TCPAddr).Port
		_ = probe.Close() // free immediately: the bind below holds it

		s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		done := make(chan error, 1)
		go func() { done <- s.StartOps() }()
		t.Cleanup(func() {
			_ = s.Shutdown(context.Background())
			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		select {
		case <-s.OpsReady():
		case <-time.After(2 * time.Second):
			t.Fatal("OpsReady did not close after the ops listener bound")
		}
	})

	t.Run("stays open on a failed bind", func(t *testing.T) {
		// The probe holds the exact address the ops listener binds, so the
		// failure is deterministic; no listen-close-reuse pick.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Close() }()
		port := probe.Addr().(*net.TCPAddr).Port

		cfg := defaultTestConfig()
		cfg.Server.OpsPort = port
		cfg.Server.OpsHost = "127.0.0.1"
		s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		done := make(chan error, 1)
		go func() { done <- s.StartOps() }()

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("StartOps succeeded on an occupied port")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("StartOps did not return on an occupied port")
		}
		select {
		case <-s.OpsReady():
			t.Fatal("OpsReady closed after a failed bind")
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("stays open when no ops port is configured", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.Server.OpsPort = 0
		cfg.Server.MetricsPort = 0
		s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err := s.StartOps(); err != nil {
			t.Fatalf("StartOps with no ops port: %v", err)
		}
		select {
		case <-s.OpsReady():
			t.Fatal("OpsReady closed with no ops port")
		case <-time.After(100 * time.Millisecond):
		}
	})
}
