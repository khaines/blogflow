package otel

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type recordingExporter struct {
	*tracetest.InMemoryExporter
	shutdowns, flushes int
}

func (r *recordingExporter) Shutdown(ctx context.Context) error {
	r.shutdowns++
	return r.InMemoryExporter.Shutdown(ctx)
}

func (r *recordingExporter) ForceFlush(context.Context) error {
	r.flushes++
	return nil
}

func TestRedactingExporter_DropsDenylistedKeys(t *testing.T) {
	inner := &recordingExporter{InMemoryExporter: tracetest.NewInMemoryExporter()}
	res, err := buildResource("test", "0")
	if err != nil {
		t.Fatal(err)
	}
	tp := newTracerProvider(res, inner)

	_, span := tp.Tracer("t").Start(context.Background(), "op")
	span.SetAttributes(
		attribute.String("url.query", "q=secret"),
		attribute.String("url.full", "https://x/?q=secret"),
		attribute.String("url.path", "/search"),
	)
	span.AddEvent("ev", oteltrace.WithAttributes(attribute.String("ev.key", "ev.val")))
	span.End()
	if err := tp.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := inner.GetSpans()
	if len(got) != 1 {
		t.Fatalf("exported %d spans, want 1 (wrapper must wrap the exporter it is given)", len(got))
	}
	var haveBenign bool
	for _, kv := range got[0].Attributes {
		switch kv.Key {
		case "url.query", "url.full":
			t.Errorf("denylisted key %q was exported (value %q)", kv.Key, kv.Value.String())
		case "url.path":
			haveBenign = kv.Value.AsString() == "/search"
		}
	}
	if !haveBenign {
		t.Error("benign attribute url.path was dropped")
	}
	if len(got[0].Events) != 1 || got[0].Events[0].Name != "ev" ||
		len(got[0].Events[0].Attributes) != 1 {
		t.Errorf("event not preserved: %+v", got[0].Events)
	}
}

func TestRedactingExporter_PassesShutdownAndForceFlush(t *testing.T) {
	inner := &recordingExporter{InMemoryExporter: tracetest.NewInMemoryExporter()}
	var exp sdktrace.SpanExporter = &redactingExporter{inner: inner}

	ff, ok := exp.(interface{ ForceFlush(context.Context) error })
	if !ok {
		t.Fatal("wrapper does not expose ForceFlush")
	}
	if err := ff.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := exp.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if inner.flushes != 1 || inner.shutdowns != 1 {
		t.Errorf("flushes=%d shutdowns=%d, want 1 and 1", inner.flushes, inner.shutdowns)
	}
}
