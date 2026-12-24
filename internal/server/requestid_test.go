package server

import (
	"bytes"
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

// requestIDObservations is what one request tells us about the ID in use.
type requestIDObservations struct {
	responseHeader string
	handlerHeader  string
	contextID      string
	logLine        string
}

// observeRequestID sends one request through the full main-listener chain with a
// handler that reports the header and the context, and returns the four places
// the ID appears. It builds its own server so the logger can capture the access
// line.
func observeRequestID(t *testing.T, trusted []string, remoteAddr string, headers http.Header) requestIDObservations {
	t.Helper()

	var buf bytes.Buffer
	cfg := defaultTestConfig()
	cfg.Server.TrustedProxyCIDRs = trusted
	s := New(cfg, slog.New(slog.NewTextHandler(&buf, nil)))

	obs := requestIDObservations{}
	opts := testRouteOptions()
	opts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
		obs.handlerHeader = r.Header.Get(requestIDHeader)
		obs.contextID = RequestIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}
	s.RegisterRoutes(opts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remoteAddr
	for name, values := range headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	obs.responseHeader = rec.Header().Get(requestIDHeader)
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(line, "msg=request") {
			continue
		}
		if idx := strings.Index(line, "request_id="); idx >= 0 {
			rest := line[idx+len("request_id="):]
			if end := strings.IndexAny(rest, " \n"); end >= 0 {
				obs.logLine = rest[:end]
			} else {
				obs.logLine = rest
			}
		}
	}
	return obs
}

func headerWith(values ...string) http.Header {
	h := http.Header{}
	for _, v := range values {
		h.Add(requestIDHeader, v)
	}
	return h
}

// viaProxy adds the header every listed proxy sends. Trust must come from the
// connection, so a listed peer is still trusted with it in place.
func viaProxy(h http.Header) http.Header {
	h.Set("X-Forwarded-For", "198.51.100.7")
	return h
}

// TestRequestIDMiddleware_OneIDEverywhere pins the four places the request ID
// appears to the same value, for both trust states and every header shape.
func TestRequestIDMiddleware_OneIDEverywhere(t *testing.T) {
	tests := []struct {
		name       string
		trusted    []string
		remoteAddr string
		headers    http.Header
		want       string // "" means: a fresh UUID v4, never the sent value
	}{
		{
			name:       "unlisted peer, valid value",
			remoteAddr: "203.0.113.9:1234",
			headers:    headerWith("chosen-by-client"),
			want:       "",
		},
		{
			name:       "unlisted peer, invalid value",
			remoteAddr: "203.0.113.9:1234",
			headers:    headerWith("bad\nheader"),
			want:       "",
		},
		{
			name:       "unlisted peer, doubled value",
			remoteAddr: "203.0.113.9:1234",
			headers:    headerWith("first-id", "second-id"),
			want:       "",
		},
		{
			name:       "unlisted peer, no header",
			remoteAddr: "203.0.113.9:1234",
			want:       "",
		},
		{
			name:       "listed peer, valid value",
			trusted:    []string{"10.0.0.0/8"},
			remoteAddr: "10.1.2.3:1234",
			headers:    viaProxy(headerWith("proxy-chosen-id")),
			want:       "proxy-chosen-id",
		},
		{
			name:       "listed peer, doubled value",
			trusted:    []string{"10.0.0.0/8"},
			remoteAddr: "10.1.2.3:1234",
			headers:    viaProxy(headerWith("first-id", "second-id")),
			want:       "",
		},
		{
			name:       "listed peer, invalid value",
			trusted:    []string{"10.0.0.0/8"},
			remoteAddr: "10.1.2.3:1234",
			headers:    viaProxy(headerWith("has space")),
			want:       "",
		},
		{
			name:       "listed peer, no header",
			trusted:    []string{"10.0.0.0/8"},
			remoteAddr: "10.1.2.3:1234",
			headers:    viaProxy(http.Header{}),
			want:       "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obs := observeRequestID(t, tt.trusted, tt.remoteAddr, tt.headers)

			if obs.responseHeader == "" {
				t.Fatal("no X-Request-Id response header")
			}
			if tt.want != "" {
				if obs.responseHeader != tt.want {
					t.Errorf("response X-Request-Id = %q, want %q", obs.responseHeader, tt.want)
				}
			} else if !uuidV4Re.MatchString(obs.responseHeader) {
				t.Errorf("response X-Request-Id = %q, want a fresh UUID v4", obs.responseHeader)
			}
			for name, value := range map[string]string{
				"handler header": obs.handlerHeader,
				"context":        obs.contextID,
				"log line":       obs.logLine,
			} {
				if value != obs.responseHeader {
					t.Errorf("%s ID = %q, want the response's %q", name, value, obs.responseHeader)
				}
			}
			if tt.want == "" {
				for _, sent := range tt.headers.Values(requestIDHeader) {
					if obs.responseHeader == sent {
						t.Errorf("the caller's value %q was echoed", sent)
					}
				}
			}
		})
	}
}

func TestRequestIDMiddleware_IgnoresForwardedHeaderFromUnlistedPeer(t *testing.T) {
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

// TestRequestIDMiddleware_ListedPeerStillValidates is the validation coverage
// for the trusted path: a value from a listed proxy is still checked before it is
// adopted.
func TestRequestIDMiddleware_ListedPeerStillValidates(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"control character", "bad\nheader"},
		{"null byte", "abc\x00def"},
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
				t.Errorf("invalid request ID %q was adopted from a listed peer", tt.input)
			}
			if !uuidV4Re.MatchString(got) {
				t.Errorf("expected a fresh UUID for invalid input, got %q", got)
			}
		})
	}
}

// TestRequestIDMiddleware_ListedPeerAcceptsMaxLength guards the upper bound of
// the trusted path: a 128-character ID is still adopted, 129 is not.
func TestRequestIDMiddleware_ListedPeerAcceptsMaxLength(t *testing.T) {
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
