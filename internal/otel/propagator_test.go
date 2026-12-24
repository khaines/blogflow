package otel_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"

	"go.opentelemetry.io/otel"

	blogotel "github.com/khaines/blogflow/internal/otel"
)

// TestInit_RegistersTheProductionPropagator proves that the propagator the
// process registers when tracing is on is the one the server derives its
// header list from: the trust middleware deletes what this propagator would
// extract, so registering a different composite would leave headers un-deleted.
// Not parallel: it swaps the global providers.
func TestInit_RegistersTheProductionPropagator(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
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
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	got := otel.GetTextMapPropagator().Fields()
	want := blogotel.Propagator().Fields()
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("registered propagator fields = %v, want the production set %v", got, want)
	}
	for _, h := range []string{"traceparent", "tracestate", "baggage"} {
		if !contains(got, h) {
			t.Errorf("registered propagator is missing %q: %v", h, got)
		}
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
