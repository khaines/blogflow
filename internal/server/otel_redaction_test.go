package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	bfotel "github.com/khaines/blogflow/internal/otel"
)

// TestOtelhttpSpans_NeverCarryQuery drives requests through the real
// s.middleware chain (otelhttp uses the global TracerProvider) and asserts
// that no exported span carries the request query string (design 001 §7.3).
// Not parallel: it swaps the global TracerProvider.
func TestOtelhttpSpans_NeverCarryQuery(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := bfotel.NewTracerProviderForTest(resource.Empty(), exp)
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

	const canary = "CANARY7f3a9c"
	var gotQ string
	cfg := defaultTestConfig()
	cfg.Search.Enabled = true
	s := New(cfg, nil)
	opts := testRouteOptions()
	opts.SearchHandler = func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.Query().Get("q")
		_, _ = fmt.Fprint(w, "q="+gotQ)
	}
	s.RegisterRoutes(opts)

	cases := []struct {
		name, target string
		markers      []string
	}{
		{"search", "/search?q=john+doe%40example.com&page=2", []string{"john", "example.com"}},
		{"other", "/healthz?token=" + canary + "&x=" + canary, []string{canary}},
	}
	for _, tc := range cases {
		exp.Reset()
		resp := httptest.NewRecorder()
		// httptest's default Host is example.com, which would collide with the
		// marker; use a distinct host so only the query can introduce it.
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		req.Host = "blog.test"
		s.httpServer.Handler.ServeHTTP(resp, req)
		if err := tp.ForceFlush(context.Background()); err != nil {
			t.Fatal(err)
		}
		spans := exp.GetSpans()
		if len(spans) == 0 {
			t.Fatalf("%s: no spans exported; the scan would pass vacuously", tc.name)
		}
		var havePath bool
		for _, sp := range spans {
			dump := []string{sp.Name, sp.Status.Description}
			add := func(kvs []attribute.KeyValue) {
				for _, kv := range kvs {
					if kv.Key == "url.query" || kv.Key == "url.full" {
						t.Errorf("%s: span %q carries %s", tc.name, sp.Name, kv.Key)
					}
					if kv.Key == "url.path" {
						havePath = true
					}
					dump = append(dump, string(kv.Key), kv.Value.String())
				}
			}
			add(sp.Attributes)
			for _, ev := range sp.Events {
				dump = append(dump, ev.Name)
				add(ev.Attributes)
			}
			for _, d := range dump {
				for _, m := range tc.markers {
					if strings.Contains(strings.ToLower(d), strings.ToLower(m)) {
						t.Errorf("%s: marker %q leaked in span %q: %q", tc.name, m, sp.Name, d)
					}
				}
			}
		}
		if !havePath {
			t.Errorf("%s: url.path missing from spans", tc.name)
		}
	}
	// Inner handlers keep the query.
	if gotQ != "john doe@example.com" {
		t.Errorf("search handler got q=%q, want the original value", gotQ)
	}
}

// TestOtelhttpSpans_NeverCarryVisitorAddress drives requests through the real
// middleware chain and the production export filter and asserts that no span
// carries the visitor's address: neither the value a caller forged into
// X-Forwarded-For nor the peer address of the connection, and none of the keys
// otelhttp uses for them (#394). url.path is the control: the filter is not
// dropping everything.
func TestOtelhttpSpans_NeverCarryVisitorAddress(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := bfotel.NewTracerProviderForTest(resource.Empty(), exp)
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(bfotel.Propagator())
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})

	const (
		forgedAddress = "192.0.2.55"
		peerAddress   = "10.1.2.3"
	)
	deniedKeys := []attribute.Key{"client.address", "network.peer.address", "network.peer.port"}

	cases := []struct {
		name    string
		trusted []string
	}{
		{"unlisted peer", nil},
		{"listed peer", []string{"10.0.0.0/8"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp.Reset()
			cfg := defaultTestConfig()
			cfg.Server.TrustedProxyCIDRs = tc.trusted
			s := New(cfg, nil)
			s.RegisterRoutes(testRouteOptions())

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = peerAddress + ":4567"
			req.Header.Set("X-Forwarded-For", forgedAddress)
			resp := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(resp, req)

			if err := tp.ForceFlush(context.Background()); err != nil {
				t.Fatal(err)
			}
			spans := exp.GetSpans()
			if len(spans) == 0 {
				t.Fatal("no spans exported; the check would pass vacuously")
			}
			var havePath bool
			for _, sp := range spans {
				for _, kv := range sp.Attributes {
					for _, key := range deniedKeys {
						if kv.Key == key {
							t.Errorf("span %q carries %s=%s", sp.Name, kv.Key, kv.Value.String())
						}
					}
					if kv.Key == "url.path" {
						havePath = true
					}
					val := strings.ToLower(kv.Value.String())
					for _, addr := range []string{forgedAddress, peerAddress} {
						if strings.Contains(val, addr) {
							t.Errorf("span %q attribute %s carries the address %s: %q", sp.Name, kv.Key, addr, kv.Value.String())
						}
					}
				}
				for _, ev := range sp.Events {
					for _, kv := range ev.Attributes {
						val := strings.ToLower(kv.Value.String())
						for _, addr := range []string{forgedAddress, peerAddress} {
							if strings.Contains(val, addr) {
								t.Errorf("span %q event %s carries the address %s", sp.Name, ev.Name, addr)
							}
						}
					}
				}
			}
			if !havePath {
				t.Error("url.path missing from spans: the filter dropped more than the address")
			}
		})
	}
}
