package config

import (
	"context"
	"os"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func setupConfigTestTracer(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
	})
	return exp
}

func TestReload_CreatesSpan(t *testing.T) {
	exp := setupConfigTestTracer(t)

	dir := t.TempDir()
	writeYAML(t, dir, `site:
  title: "Test"
  base_url: "http://localhost:8080"
`)
	loader := NewLoader(os.DirFS(dir))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("initial Load: %v", err)
	}

	_, err := loader.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}

	spans := exp.GetSpans()
	var found bool
	for _, s := range spans {
		if s.Name == "config.Reload" {
			found = true
			attrs := make(map[string]any)
			for _, a := range s.Attributes {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			if v, ok := attrs["config.path"]; !ok || v != "site.yaml" {
				t.Errorf("config.path = %v, want 'site.yaml'", v)
			}
			if v, ok := attrs["config.success"]; !ok || v != true {
				t.Errorf("config.success = %v, want true", v)
			}
		}
	}
	if !found {
		names := make([]string, len(spans))
		for i, s := range spans {
			names[i] = s.Name
		}
		t.Errorf("span 'config.Reload' not found; got: %s", strings.Join(names, ", "))
	}
}

func TestReload_ErrorSetsSpanStatus(t *testing.T) {
	exp := setupConfigTestTracer(t)

	dir := t.TempDir()
	// Write valid YAML first so Load() succeeds.
	writeYAML(t, dir, `site:
  title: "Test"
  base_url: "http://localhost:8080"
`)
	loader := NewLoader(os.DirFS(dir))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("initial Load: %v", err)
	}

	// Write invalid YAML so Reload fails.
	writeYAML(t, dir, `site:
  title: ""
  base_url: "not-a-url"
`)
	_, err := loader.Reload()
	if err == nil {
		t.Fatal("expected Reload to fail with invalid config")
	}

	spans := exp.GetSpans()
	var found bool
	for _, s := range spans {
		if s.Name == "config.Reload" {
			found = true
			if s.Status.Code.String() != "Error" {
				t.Errorf("span status = %v, want Error", s.Status.Code)
			}
			attrs := make(map[string]any)
			for _, a := range s.Attributes {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			if v, ok := attrs["config.success"]; !ok || v != false {
				t.Errorf("config.success = %v, want false", v)
			}
		}
	}
	if !found {
		t.Error("expected 'config.Reload' span on error path")
	}
}

func TestReload_ErrorKeepsConfigValuesOffSpan(t *testing.T) {
	const valid = "site:\n  title: T\n  base_url: http://localhost:8080\n"
	for _, tc := range []struct{ name, yaml, canary string }{
		{"bad address", valid + "server:\n  trusted_proxy_cidrs: [\"203.0.113.77x\"]\n", "203.0.113.77x"},
		// yaml.v3 cuts a quoted value of more than 10 characters to 7.
		{"type error", valid + "server:\n  port: canary77\n", "canary77"},
		{"unknown key", valid + "canary_key_77: 1\n", "canary_key_77"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp := setupConfigTestTracer(t)
			dir := t.TempDir()
			writeYAML(t, dir, tc.yaml)

			_, err := NewLoader(os.DirFS(dir)).Reload()
			if err == nil || !strings.Contains(err.Error(), tc.canary) {
				t.Fatalf("Reload error = %v, want one that quotes %q", err, tc.canary)
			}

			spans := exp.GetSpans()
			if len(spans) != 1 || spans[0].Name != "config.Reload" {
				t.Fatalf("spans = %v, want one config.Reload", spans)
			}
			s := spans[0]
			if s.Status.Code != codes.Error || s.Status.Description != "config reload failed" {
				t.Errorf("status = %v %q, want Error %q", s.Status.Code, s.Status.Description, "config reload failed")
			}
			if len(s.Events) != 0 {
				t.Errorf("events = %v, want none", s.Events)
			}
			for _, a := range s.Attributes {
				if strings.Contains(a.Value.String(), tc.canary) {
					t.Errorf("attribute %s holds the config value", a.Key)
				}
			}
		})
	}
}
