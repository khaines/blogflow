package handlers_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// searchQuerySpans returns the finished spans named "search.Query" and the
// exporter they came from.
type spanRecorder struct {
	exporter *tracetest.InMemoryExporter
	restore  func()
}

// installSearchTracer installs a provider globally, because the handler takes
// its tracer from otel.Tracer when SearchHandler is built. A provider that only
// wraps the request context is invisible to it, which is how a test can look
// green while the code does the opposite of what it claims.
func installSearchTracer(t *testing.T) *spanRecorder {
	t.Helper()
	previous := otel.GetTracerProvider()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	otel.SetTracerProvider(tp)
	r := &spanRecorder{exporter: exporter, restore: func() {
		otel.SetTracerProvider(previous)
		_ = tp.Shutdown(context.Background())
	}}
	t.Cleanup(r.restore)
	return r
}

// reset clears what earlier requests recorded.
func (r *spanRecorder) reset() { r.exporter.Reset() }

// querySpans returns the spans named "search.Query", and fails the test when
// there are none: the observations below are worth nothing if the span never
// arrived.
func (r *spanRecorder) querySpans(t *testing.T, when string) []tracetest.SpanStub {
	t.Helper()
	var out []tracetest.SpanStub
	for _, stub := range r.exporter.GetSpans() {
		if stub.Name == "search.Query" {
			out = append(out, stub)
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s: no span named search.Query was recorded", when)
	}
	return out
}

// TestSearchHandler_SpanCarriesNoQueryText verifies the design's rule that the
// handler never attaches the query to its span, on every branch a query can take.
// It also pins that a length refusal carries no attribute of its own.
func TestSearchHandler_SpanCarriesNoQueryText(t *testing.T) {
	// No t.Parallel(): the tracer provider is global.
	recorder := installSearchTracer(t)
	deps := searchDeps(t, true, paddingCorpus()...)
	// doSearch builds the handler inside the request, which happens after the
	// provider is installed: SearchHandler captures its tracer at build time.

	const marker = "secretquerytext"
	cases := []struct {
		name   string
		target string
		status int
		says   string
	}{
		{"served", "/search?q=" + marker + "+common", http.StatusOK, ""},
		{"served, padded", "/search?q=" + url.QueryEscape(marker+" common"+strings.Repeat(" ", 1000)), http.StatusOK, ""},
		{"refused for its length", "/search?q=" + url.QueryEscape(marker+" "+strings.Repeat("B", 5000)), http.StatusBadRequest, "too long"},
		{"too short", "/search?q=a", http.StatusOK, ""},
		{"too many terms", "/search?q=" + url.QueryEscape(marker+" "+uniqueTerms(27)+" a b c d e f"), http.StatusBadRequest, "too complex"},
	}

	for _, tc := range cases {
		recorder.reset()
		rec := doSearch(t, deps, tc.target)
		if rec.Code != tc.status {
			t.Fatalf("%s: status = %d, want %d", tc.name, rec.Code, tc.status)
		}
		// The branch that ran must be the one the name says: a term-count
		// refusal says "too complex", a length refusal says "too long".
		body := rec.Body.String()
		if want := tc.says; want != "" && !strings.Contains(body, want) {
			t.Fatalf("%s: the page does not say %q", tc.name, want)
		}
		for _, span := range recorder.querySpans(t, tc.name) {
			for _, attr := range span.Attributes {
				if strings.Contains(attr.Value.String(), marker) {
					t.Errorf("%s: attribute %q carries the query text: %q", tc.name, attr.Key, attr.Value.String())
				}
				if string(attr.Key) == "search.query_too_long" {
					t.Errorf("%s: a refusal sets attribute %q; it must carry none of its own", tc.name, attr.Key)
				}
			}
			if strings.Contains(span.Name, marker) {
				t.Errorf("%s: the span name carries the query text: %q", tc.name, span.Name)
			}
			if span.Status.Description != "" && strings.Contains(span.Status.Description, marker) {
				t.Errorf("%s: the span status carries the query text: %q", tc.name, span.Status.Description)
			}
			for _, event := range span.Events {
				if strings.Contains(event.Name, marker) {
					t.Errorf("%s: an event name carries the query text: %q", tc.name, event.Name)
				}
				for _, attr := range event.Attributes {
					if strings.Contains(attr.Value.String(), marker) {
						t.Errorf("%s: event attribute %q carries the query text: %q", tc.name, attr.Key, attr.Value.String())
					}
				}
			}
		}
	}

	// The served case must also produce the span shape the design lists, so a
	// handler that records nothing but the refusal path cannot pass either.
	recorder.reset()
	if rec := doSearch(t, deps, "/search?q="+marker+"+common"); rec.Code != http.StatusOK {
		t.Fatalf("served query status = %d", rec.Code)
	}
	spans := recorder.querySpans(t, "the attribute-shape check")
	keys := map[string]bool{}
	for _, attr := range spans[0].Attributes {
		keys[string(attr.Key)] = true
	}
	for _, want := range []string{"search.enabled", "search.duration_ms", "search.query_terms_count"} {
		if !keys[want] {
			t.Errorf("the served span does not carry %q; recorded keys: %v", want, keys)
		}
	}
}
