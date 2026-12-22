package otel_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	blogotel "github.com/khaines/blogflow/internal/otel"
)

// TestInit_OTLPHTTPExportNeverCarriesQuery drives the production Init path
// over OTLP/HTTP into a local receiver and scans the raw request bodies. It
// proves the export denylist (design 001 §7.3) is wired into Init, not just
// into newTracerProvider. Not parallel: it swaps the global providers.
func TestInit_OTLPHTTPExportNeverCarriesQuery(t *testing.T) {
	const canary = "CANARY-q-8c41d2"

	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	prevTP, prevMP, prevProp := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
		otel.SetTextMapPropagator(prevProp)
	})

	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")

	shutdown, err := blogotel.Init(context.Background(), "test-svc", "0.0.0", nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	_, span := otel.Tracer("t").Start(context.Background(), "GET /search")
	span.SetAttributes(
		attribute.String("url.query", "q="+canary),
		attribute.String("url.full", "https://host.invalid/search?q="+canary),
		attribute.String("url.path", "/search"),
	)
	span.End()

	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("receiver got no export requests; the scan would pass vacuously")
	}
	all := bytes.Join(bodies, nil)
	if !bytes.Contains(all, []byte("/search")) {
		t.Error("positive control failed: exported bodies do not contain /search")
	}
	for _, leak := range []string{"url.query", "url.full", canary} {
		if bytes.Contains(all, []byte(leak)) {
			t.Errorf("exported OTLP bodies contain %q", leak)
		}
	}
}
