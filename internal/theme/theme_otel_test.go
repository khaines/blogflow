package theme

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func setupThemeTestTracer(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
	})
	return exp
}

func TestRender_CreatesSpan(t *testing.T) {
	exp := setupThemeTestTracer(t)

	fs := testFS(map[string]string{
		"templates/index.html": `{{define "content"}}<h1>Hello</h1>{{end}}`,
	})

	e, err := NewEngine(fs)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var b strings.Builder
	if err := e.Render(context.Background(), &b, "templates/index.html", nil); err != nil {
		t.Fatalf("Render: %v", err)
	}

	spans := exp.GetSpans()
	var found bool
	for _, s := range spans {
		if s.Name == "theme.Render" {
			found = true
			attrs := make(map[string]any)
			for _, a := range s.Attributes {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			if v, ok := attrs["theme.template_name"]; !ok || v != "templates/index.html" {
				t.Errorf("theme.template_name = %v, want 'templates/index.html'", v)
			}
		}
	}
	if !found {
		names := make([]string, len(spans))
		for i, s := range spans {
			names[i] = s.Name
		}
		t.Errorf("span 'theme.Render' not found; got: %s", strings.Join(names, ", "))
	}
}

func TestRender_ErrorSetsSpanStatus(t *testing.T) {
	exp := setupThemeTestTracer(t)

	fs := testFS(map[string]string{})
	e, err := NewEngine(fs)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var b strings.Builder
	err = e.Render(context.Background(), &b, "nonexistent.html", nil)
	if err == nil {
		t.Fatal("expected error rendering nonexistent template")
	}

	spans := exp.GetSpans()
	var found bool
	for _, s := range spans {
		if s.Name == "theme.Render" {
			found = true
			if s.Status.Code.String() != "Error" {
				t.Errorf("span status = %v, want Error", s.Status.Code)
			}
		}
	}
	if !found {
		t.Error("expected 'theme.Render' span on error path")
	}
}

// errWriter461 fails every Write with a fixed error whose text holds a marker.
type errWriter461 struct{ msg string }

func (w errWriter461) Write(p []byte) (int, error) { return 0, errors.New(w.msg) }

// TestRender_ErrorSpanCarriesNoErrorText is the pin for #461: every failure
// kind of Render answers on its span with a fixed status text and no exception
// event, so no value from the page data, the template source or a writer can
// reach a trace backend through the span. The returned error keeps the full
// text, which is what the caller's log line holds. Reverting any one site to
// err.Error() or RecordError fails the matching row.
func TestRender_ErrorSpanCarriesNoErrorText(t *testing.T) {
	exp := setupThemeTestTracer(t)

	cases := []struct {
		name string
		// wantStatus is the exact fixed description the span must carry.
		wantStatus string
		// marker must be absent from the span when it is not empty.
		marker string
		// exemptName: theme.template_name legitimately holds the marker in this
		// row, because the row fails on a template name that carries it.
		exemptName bool
		// wantCanceled: the returned error is context.Canceled.
		wantCanceled bool
		// render performs one failing Render against a purpose-built engine.
		render func(t *testing.T) error
	}{
		{
			name:       "execution error carries no page-data value",
			wantStatus: "template execution failed",
			marker:     "MARKER461-EXEC",
			render: func(t *testing.T) error {
				e, err := NewEngine(testFS(map[string]string{
					"templates/post.html": `{{define "content"}}{{range .Marker}}x{{end}}{{end}}`,
				}))
				if err != nil {
					t.Fatalf("NewEngine: %v", err)
				}
				return e.Render(context.Background(), io.Discard, "templates/post.html",
					struct{ Marker string }{Marker: "MARKER461-EXEC"})
			},
		},
		{
			name:       "parse error carries no template source",
			wantStatus: "template parse failed",
			marker:     "MARKER461-PARSE",
			exemptName: true,
			render: func(t *testing.T) error {
				e, err := NewEngine(testFS(map[string]string{
					"templates/MARKER461-PARSE.html": `{{define "content"}}{{if "x" ~ }}y{{end}}{{end}}`,
				}))
				if err != nil {
					t.Fatalf("NewEngine: %v", err)
				}
				return e.Render(context.Background(), io.Discard, "templates/MARKER461-PARSE.html", nil)
			},
		},
		{
			name:       "not-found error carries no unknown value",
			wantStatus: "template not found",
			marker:     "MARKER461-NOTFOUND",
			exemptName: true,
			render: func(t *testing.T) error {
				e, err := NewEngine(testFS(map[string]string{}))
				if err != nil {
					t.Fatalf("NewEngine: %v", err)
				}
				return e.Render(context.Background(), io.Discard, "templates/MARKER461-NOTFOUND.html", nil)
			},
		},
		{
			name:         "cancelled render carries no error text",
			wantStatus:   "render cancelled",
			wantCanceled: true,
			render: func(t *testing.T) error {
				e, err := NewEngine(testFS(map[string]string{
					"templates/post.html": `{{define "content"}}ok{{end}}`,
				}))
				if err != nil {
					t.Fatalf("NewEngine: %v", err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return e.Render(ctx, io.Discard, "templates/post.html", nil)
			},
		},
		{
			name:       "write error carries no writer text",
			wantStatus: "response write failed",
			marker:     "MARKER461-WRITE",
			render: func(t *testing.T) error {
				e, err := NewEngine(testFS(map[string]string{
					"templates/post.html": `{{define "content"}}ok{{end}}`,
				}))
				if err != nil {
					t.Fatalf("NewEngine: %v", err)
				}
				return e.Render(context.Background(), errWriter461{msg: "disk full on MARKER461-WRITE"}, "templates/post.html", nil)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp.Reset()
			err := tc.render(t)
			if err == nil {
				t.Fatal("Render returned no error")
			}
			if tc.wantCanceled && !errors.Is(err, context.Canceled) {
				t.Errorf("returned error = %v, want context.Canceled", err)
			}

			spans := exp.GetSpans()
			var span *tracetest.SpanStub
			for i := range spans {
				if spans[i].Name == "theme.Render" {
					span = &spans[i]
				}
			}
			if span == nil {
				t.Fatal("no theme.Render span was recorded")
			}
			if span.Status.Code != codes.Error {
				t.Errorf("status code = %v, want Error", span.Status.Code)
			}
			if span.Status.Description != tc.wantStatus {
				t.Errorf("status = %q, want the fixed %q", span.Status.Description, tc.wantStatus)
			}
			if len(span.Events) != 0 {
				t.Errorf("span holds %d events, want none (no RecordError)", len(span.Events))
			}
			if tc.marker == "" {
				return
			}
			if strings.Contains(span.Status.Description, tc.marker) {
				t.Errorf("status carries the marker: %q", span.Status.Description)
			}
			for _, a := range span.Attributes {
				if tc.exemptName && string(a.Key) == "theme.template_name" {
					continue
				}
				if strings.Contains(fmt.Sprint(a.Value.AsInterface()), tc.marker) {
					t.Errorf("attribute %s carries the marker: %v", a.Key, a.Value.AsInterface())
				}
			}
			if !strings.Contains(err.Error(), tc.marker) {
				t.Errorf("the returned error must still hold the marker for the log: %v", err)
			}
		})
	}
}
