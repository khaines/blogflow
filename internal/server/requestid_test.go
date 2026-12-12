package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestGenerateUUID_Format(t *testing.T) {
	seen := make(map[string]bool, 100)
	for range 100 {
		id, err := generateUUID()
		if err != nil {
			t.Fatalf("generateUUID() error: %v", err)
		}
		if !uuidV4Re.MatchString(id) {
			t.Errorf("generateUUID() = %q, does not match UUID v4 pattern", id)
		}
		if seen[id] {
			t.Errorf("duplicate UUID in 100 iterations: %s", id)
		}
		seen[id] = true
	}
}

func TestIsValidRequestID(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{"valid uuid", "550e8400-e29b-41d4-a716-446655440000", true},
		{"valid short", "abc123", true},
		{"empty", "", false},
		{"too long", string(make([]byte, 129)), false},
		{"has space", "abc 123", false},
		{"has tab", "abc\t123", false},
		{"has newline", "abc\n123", false},
		{"has null", "abc\x00def", false},
		{"non-ascii", "café", false},
		{"printable symbols", "req-123_456.test", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isValidRequestID(tt.input); got != tt.want {
				t.Errorf("isValidRequestID(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

// newRequestIDTestServer builds a server whose trusted_proxy_cidrs are the
// given CIDRs. With none, every peer is untrusted — the default deployment
// shape when BlogFlow is reachable directly.
func newRequestIDTestServer(t *testing.T, trustedProxyCIDRs ...string) *Server {
	t.Helper()
	cfg := defaultTestConfig()
	cfg.Server.TrustedProxyCIDRs = trustedProxyCIDRs
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())
	return s
}

func TestRequestIDMiddleware_GeneratesNew(t *testing.T) {
	s := newRequestIDTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	id := rec.Header().Get(requestIDHeader)
	if id == "" {
		t.Fatal("expected X-Request-Id response header, got empty")
	}
	if !uuidV4Re.MatchString(id) {
		t.Errorf("generated ID %q does not match UUID v4 pattern", id)
	}
}

func TestRequestIDMiddleware_IgnoresClientSuppliedID(t *testing.T) {
	s := newRequestIDTestServer(t)

	incoming := "spoofed-correlation-id"
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set(requestIDHeader, incoming)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	got := rec.Header().Get(requestIDHeader)
	if got == incoming {
		t.Error("untrusted peer's request ID must not be echoed")
	}
	if !uuidV4Re.MatchString(got) {
		t.Errorf("expected a fresh UUID for an untrusted peer, got %q", got)
	}
}

func TestRequestIDMiddleware_PropagatesValidFromTrustedProxy(t *testing.T) {
	s := newRequestIDTestServer(t, "10.0.0.0/8")

	incoming := "trace-abc-123"
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set(requestIDHeader, incoming)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Header().Get(requestIDHeader); got != incoming {
		t.Errorf("X-Request-Id = %q, want %q", got, incoming)
	}
}

func TestRequestIDMiddleware_IgnoresForwardedHeaderFromUntrustedPeer(t *testing.T) {
	// A client on the open internet cannot acquire trust by addressing the
	// service through a proxy hop it controls; only RemoteAddr counts.
	s := newRequestIDTestServer(t, "10.0.0.0/8")

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("X-Forwarded-For", "10.0.0.1")
	req.Header.Set(requestIDHeader, "spoofed-correlation-id")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	got := rec.Header().Get(requestIDHeader)
	if got == "spoofed-correlation-id" {
		t.Error("X-Forwarded-For must not grant trust for the request ID")
	}
	if !uuidV4Re.MatchString(got) {
		t.Errorf("expected a fresh UUID, got %q", got)
	}
}

func TestRequestIDMiddleware_RejectsInvalid(t *testing.T) {
	s := newRequestIDTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set(requestIDHeader, "bad\nheader")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	id := rec.Header().Get(requestIDHeader)
	if id == "bad\nheader" {
		t.Error("invalid request ID should not be propagated")
	}
	if !uuidV4Re.MatchString(id) {
		t.Errorf("expected new UUID for invalid input, got %q", id)
	}
}

func TestRequestIDMiddleware_InContext(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	var ctxID string
	opts := testRouteOptions()
	opts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
		ctxID = RequestIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}
	s.RegisterRoutes(opts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	headerID := rec.Header().Get(requestIDHeader)
	if ctxID == "" {
		t.Fatal("request ID not found in context")
	}
	if ctxID != headerID {
		t.Errorf("context ID %q != header ID %q", ctxID, headerID)
	}
}

func TestRequestIDMiddleware_TrustedProxyStillValidates(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"control character", "bad\nheader"},
		{"empty value", ""},
		{"too long", strings.Repeat("a", 129)},
		{"non-ascii", "café"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newRequestIDTestServer(t, "10.0.0.0/8")

			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = "10.1.2.3:1234"
			req.Header.Set(requestIDHeader, tt.input)
			rec := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(rec, req)

			got := rec.Header().Get(requestIDHeader)
			if got == tt.input && tt.input != "" {
				t.Errorf("invalid request ID %q was propagated from a trusted proxy", tt.input)
			}
			if !uuidV4Re.MatchString(got) {
				t.Errorf("expected a fresh UUID for invalid input, got %q", got)
			}
		})
	}
}

// TestRequestIDMiddleware_TrustedProxyAcceptsMaxLength guards the upper bound
// of the trusted path: a 128-character ID is still adopted, 129 is not.
func TestRequestIDMiddleware_TrustedProxyAcceptsMaxLength(t *testing.T) {
	s := newRequestIDTestServer(t, "10.0.0.0/8")

	incoming := strings.Repeat("a", 128)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set(requestIDHeader, incoming)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Header().Get(requestIDHeader); got != incoming {
		t.Errorf("X-Request-Id = %q, want the 128-character inbound value", got)
	}
}

func TestRequestIDFromContext_EmptyContext(t *testing.T) {
	if got := RequestIDFromContext(httptest.NewRequest(http.MethodGet, "/", nil).Context()); got != "" {
		t.Errorf("RequestIDFromContext on empty context = %q, want empty", got)
	}
}
