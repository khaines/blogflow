package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
)

func testLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestLoad_LogsConfigFileLoaded(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{
			Data: []byte("site:\n  title: \"Log Test\"\n"),
		},
	}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "config file loaded") {
		t.Errorf("expected 'config file loaded' log, got:\n%s", out)
	}
	if !strings.Contains(out, "path=site.yaml") {
		t.Errorf("expected path=site.yaml in log, got:\n%s", out)
	}
	if !strings.Contains(out, "duration=") {
		t.Errorf("expected duration in log, got:\n%s", out)
	}
}

func TestLoad_LogsDefaultsWhenNoConfig(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	fsys := fstest.MapFS{}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "no config file found") {
		t.Errorf("expected 'no config file found' log, got:\n%s", out)
	}
}

func TestLoad_LogsEnvOverrides(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	t.Setenv("BLOGFLOW_SITE_TITLE", "Override Title")
	t.Setenv("BLOGFLOW_SERVER_PORT", "9090")

	fsys := fstest.MapFS{}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "env var overrides applied") {
		t.Errorf("expected 'env var overrides applied' log, got:\n%s", out)
	}
	if !strings.Contains(out, "count=2") {
		t.Errorf("expected count=2 in log, got:\n%s", out)
	}
	if !strings.Contains(out, "BLOGFLOW_SITE_TITLE") {
		t.Errorf("expected BLOGFLOW_SITE_TITLE in log, got:\n%s", out)
	}
	if !strings.Contains(out, "BLOGFLOW_SERVER_PORT") {
		t.Errorf("expected BLOGFLOW_SERVER_PORT in log, got:\n%s", out)
	}
}

func TestLoad_LogsEnvOverridesRedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", strings.Repeat("s", 32))
	t.Setenv("BLOGFLOW_SYNC_STRATEGY", "webhook")

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{
			Data: []byte("sync:\n  strategy: webhook\n  webhook:\n    allowed_events: [push]\n    rate_limit: 10\n"),
		},
	}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "BLOGFLOW_WEBHOOK_SECRET=[REDACTED]") {
		t.Errorf("expected BLOGFLOW_WEBHOOK_SECRET=[REDACTED] in log, got:\n%s", out)
	}
	// The secret value itself must NOT appear
	if strings.Contains(out, strings.Repeat("s", 32)) {
		t.Errorf("secret value leaked in log output")
	}
}

func TestLoad_LogsValidationPassed(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	fsys := fstest.MapFS{}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "config validation passed") {
		t.Errorf("expected 'config validation passed' log, got:\n%s", out)
	}
}

func TestLoad_LogsValidationFailed(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{
			Data: []byte("server:\n  port: 0\n"),
		},
	}
	loader := NewLoader(fsys, WithLogger(logger))
	_, err := loader.Load()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}

	out := buf.String()
	if !strings.Contains(out, "config validation failed") {
		t.Errorf("expected 'config validation failed' log, got:\n%s", out)
	}
}

func TestLoad_NilLoggerDoesNotPanic(t *testing.T) {
	fsys := fstest.MapFS{}
	loader := NewLoader(fsys)
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}
}

func TestLoad_LogsMetricsPortDeprecation(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("server:\n  metrics_port: 9090\n")},
	}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "metrics_port is deprecated") {
		t.Errorf("expected metrics_port deprecation warning, got:\n%s", out)
	}
}

func TestLoad_NoDeprecationWarningForOpsPort(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("server:\n  ops_port: 8081\n")},
	}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if strings.Contains(out, "metrics_port is deprecated") {
		t.Errorf("did not expect deprecation warning when using ops_port, got:\n%s", out)
	}
}

func TestLoad_LogsMetricsPortDeprecation_FromEnv(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	t.Setenv("BLOGFLOW_SERVER_METRICS_PORT", "9090")
	fsys := fstest.MapFS{}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "metrics_port is deprecated") {
		t.Errorf("expected metrics_port deprecation warning from env, got:\n%s", out)
	}
}

func TestLoad_NoDeprecationWarningWhenOpsPortAlsoSet(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	// Same value for both — a valid belt-and-suspenders migration state; the
	// user is already on the canonical ops_port, so no deprecation nudge.
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("server:\n  ops_port: 8081\n  metrics_port: 8081\n")},
	}
	loader := NewLoader(fsys, WithLogger(logger))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	out := buf.String()
	if strings.Contains(out, "metrics_port is deprecated") {
		t.Errorf("did not expect deprecation warning when ops_port is set, got:\n%s", out)
	}
}

// Loading and reloading a config must not claim that the server timeouts are in
// effect: the listeners bind them once, in server.New, which is the only place
// that logs "server timeouts effective". Load() runs on every content sync, so
// a line here would describe values the running process never adopts. #326
func TestLoad_DoesNotLogServerTimeouts(t *testing.T) {
	check := func(t *testing.T, label, out string) {
		t.Helper()
		if strings.Contains(out, "server timeouts effective") {
			t.Errorf("%s logged the effective timeouts; only server.New may:\n%s", label, out)
		}
		// A silent logger would make the check above pass by accident.
		if !strings.Contains(out, "config validation passed") {
			t.Errorf("%s did not log \"config validation passed\"; the logger is not capturing output:\n%s", label, out)
		}
	}

	t.Run("load", func(t *testing.T) {
		var buf bytes.Buffer
		fsys := fstest.MapFS{
			"site.yaml": &fstest.MapFile{
				Data: []byte("server:\n  read_timeout: \"6s\"\n  write_timeout: \"11s\"\n  idle_timeout: \"90s\"\n"),
			},
		}
		loader := NewLoader(fsys, WithLogger(testLogger(&buf)))
		if _, err := loader.Load(); err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		check(t, "Load", buf.String())
	})

	t.Run("reload", func(t *testing.T) {
		var buf bytes.Buffer
		fsys := fstest.MapFS{
			"site.yaml": &fstest.MapFile{
				Data: []byte("server:\n  read_timeout: \"6s\"\n"),
			},
		}
		loader := NewLoader(fsys, WithLogger(testLogger(&buf)))
		if _, err := loader.Load(); err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		fsys["site.yaml"] = &fstest.MapFile{
			Data: []byte("server:\n  read_timeout: \"40s\"\n  idle_timeout: \"1s\"\n"),
		}
		if _, err := loader.Reload(); err != nil {
			t.Fatalf("Reload() error: %v", err)
		}
		if !strings.Contains(buf.String(), "config validation passed") {
			t.Fatal("the logger captured nothing")
		}
		check(t, "Reload", buf.String())
	})

	t.Run("defaults", func(t *testing.T) {
		var buf bytes.Buffer
		loader := NewLoader(fstest.MapFS{}, WithLogger(testLogger(&buf)))
		if _, err := loader.Load(); err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		check(t, "Load with defaults", buf.String())
	})
}

// A timeout below the minimum is rejected at load time over the YAML path, and
// the rejection is logged.
func TestLoad_RejectsSubSecondTimeoutFromYAML(t *testing.T) {
	var buf bytes.Buffer
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{
			Data: []byte("server:\n  read_timeout: \"100ms\"\n"),
		},
	}
	loader := NewLoader(fsys, WithLogger(testLogger(&buf)))
	_, err := loader.Load()
	if err == nil {
		t.Fatal("expected Load() to reject read_timeout: 100ms")
	}
	if !strings.Contains(err.Error(), "server.read_timeout") {
		t.Errorf("expected error to name server.read_timeout, got: %v", err)
	}
	if !strings.Contains(buf.String(), "config validation failed") {
		t.Errorf("expected 'config validation failed' log, got:\n%s", buf.String())
	}
}
