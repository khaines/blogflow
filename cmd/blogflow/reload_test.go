package main

import (
	"bytes"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/gitops"
	"github.com/khaines/blogflow/internal/overlayfs"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// testFS returns a minimal content filesystem for reload tests.
func testFS() fstest.MapFS {
	return fstest.MapFS{
		"posts/hello.md": &fstest.MapFile{
			Data: []byte("---\ntitle: Hello\ndate: 2024-01-01T00:00:00Z\n---\nHello world\n"),
		},
	}
}

// testThemeFS returns a minimal theme filesystem for theme.Engine.
func testThemeFS() fstest.MapFS {
	return fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`{{define "templates/base.html"}}{{block "content" .}}{{end}}{{end}}`),
		},
		"templates/post.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}post{{end}}`),
		},
	}
}

// testConfigFS returns a minimal config filesystem for config.Loader.
func testConfigFS() fstest.MapFS {
	return fstest.MapFS{
		"site.yaml": &fstest.MapFile{
			Data: []byte("site:\n  title: Test Blog\n  base_url: http://localhost\n"),
		},
	}
}

// mergeFS combines two MapFS into one.
func mergeFS(a, b fstest.MapFS) fstest.MapFS {
	m := make(fstest.MapFS, len(a)+len(b))
	for k, v := range a {
		m[k] = v
	}
	for k, v := range b {
		m[k] = v
	}
	return m
}

// switchableFS delegates to an underlying fs.FS that can be swapped at runtime.
// When broken is true, Open returns a fs.PathError for every path.
type switchableFS struct {
	inner  fs.FS
	broken bool
}

func (s *switchableFS) Open(name string) (fs.File, error) {
	if s.broken {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return s.inner.Open(name)
}

// switchableDeniedFS is switchableFS with a failure that is not "not exist":
// config Load treats a missing site.yaml as "use the defaults" and succeeds,
// so only a different error makes the reload really fail.
type switchableDeniedFS struct {
	inner  fs.FS
	broken bool
}

func (s *switchableDeniedFS) Open(name string) (fs.File, error) {
	if s.broken {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return s.inner.Open(name)
}

func TestContentReloaderUpdatesIndex(t *testing.T) {
	t.Parallel()

	contentFS := testFS()
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)

	idx, err := scanner.Scan(contentFS)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	deps := handlers.NewDeps(nil, idx, nil)
	reloader := newContentReloader(scanner, contentFS, deps, nil, nil, slog.Default())

	if err := reloader(); err != nil {
		t.Fatalf("reloader returned error: %v", err)
	}

	if deps.LoadIndex() == idx {
		t.Error("expected deps index to be updated to a new pointer after reload")
	}

	if len(deps.LoadIndex().Posts) != 1 {
		t.Errorf("expected 1 post after reload, got %d", len(deps.LoadIndex().Posts))
	}
}

func TestContentReloaderTriggersThemeReload(t *testing.T) {
	t.Parallel()

	combined := mergeFS(testFS(), testThemeFS())
	engine, err := theme.NewEngine(combined)
	if err != nil {
		t.Fatalf("theme.NewEngine: %v", err)
	}

	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	idx, err := scanner.Scan(combined)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	deps := handlers.NewDeps(nil, idx, engine)
	reloader := newContentReloader(scanner, combined, deps, nil, engine, slog.Default())

	// Theme reload should succeed without error.
	if err := reloader(); err != nil {
		t.Fatalf("reloader returned error: %v", err)
	}
}

func TestContentReloaderTriggersConfigReload(t *testing.T) {
	t.Parallel()

	cfgFS := testConfigFS()
	loader := config.NewLoader(cfgFS, config.WithLogger(slog.Default()))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("initial load: %v", err)
	}

	contentFS := testFS()
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	idx, err := scanner.Scan(contentFS)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	deps := handlers.NewDeps(loader.Get(), idx, nil)
	reloader := newContentReloader(scanner, contentFS, deps, loader, nil, slog.Default())

	if err := reloader(); err != nil {
		t.Fatalf("reloader returned error: %v", err)
	}

	cfg := loader.Get()
	if cfg == nil {
		t.Fatal("expected config to be non-nil after reload")
	}
	if cfg.Site.Title != "Test Blog" {
		t.Errorf("expected title 'Test Blog', got %q", cfg.Site.Title)
	}
}

func TestContentReloaderThemeFailureDoesNotBlockContentScan(t *testing.T) {
	t.Parallel()

	// Create a switchable FS that starts valid and can be broken later.
	sfs := &switchableFS{inner: testThemeFS()}
	engine, err := theme.NewEngine(sfs)
	if err != nil {
		t.Fatalf("theme.NewEngine: %v", err)
	}
	// Break the FS so the next Reload() fails.
	sfs.broken = true

	contentFS := testFS()
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	idx, err := scanner.Scan(contentFS)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	deps := handlers.NewDeps(nil, idx, engine)
	reloader := newContentReloader(scanner, contentFS, deps, nil, engine, slog.Default())

	// Reloader must NOT return an error — theme failure is logged, not propagated.
	if err := reloader(); err != nil {
		t.Fatalf("reloader should not return error on theme failure, got: %v", err)
	}

	// Content should still be updated despite theme reload failure.
	if len(deps.LoadIndex().Posts) != 1 {
		t.Errorf("expected 1 post after reload, got %d", len(deps.LoadIndex().Posts))
	}
}

func TestContentReloaderConfigFailureDoesNotBlockContentScan(t *testing.T) {
	t.Parallel()

	// Create a switchable FS that starts valid and can be broken later. The
	// failure is a permission error, not "not exist": a missing site.yaml is "use the defaults" and succeeds, so switchableFS never enters the failure arm.
	sfs := &switchableDeniedFS{inner: testConfigFS()}
	loader := config.NewLoader(sfs, config.WithLogger(slog.Default()))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("initial load: %v", err)
	}
	// Break the FS so the next Reload() fails.
	sfs.broken = true

	contentFS := testFS()
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	idx, err := scanner.Scan(contentFS)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	deps := handlers.NewDeps(loader.Get(), idx, nil)
	reloader := newContentReloader(scanner, contentFS, deps, loader, nil, slog.Default())

	// Reloader must NOT return an error — config failure is logged, not propagated.
	if err := reloader(); err != nil {
		t.Fatalf("reloader should not return error on config failure, got: %v", err)
	}

	// Content should still be updated.
	if len(deps.LoadIndex().Posts) != 1 {
		t.Errorf("expected 1 post after reload, got %d", len(deps.LoadIndex().Posts))
	}
}

// A path that missed while the checkout was being swapped must not stay pinned
// to a lower layer: the reloader clears the overlay's negative cache before it
// rescans, so the file that appeared in the content layer is served from it.
// The overlay is built the way main.go builds it (overlayfs.NewFromPaths).
func TestContentReloaderInvalidatesOverlayNegativeCache(t *testing.T) {
	contentDir := t.TempDir()
	defaults := fstest.MapFS{
		"posts/hello.md": &fstest.MapFile{
			Data: []byte("---\ntitle: Hello\ndate: 2024-01-01T00:00:00Z\n---\nDefaults hello\n"),
		},
		"static/main.css": &fstest.MapFile{Data: []byte("default stylesheet\n")},
	}

	// The content layer starts without static/main.css, so resolving it is a
	// miss in the content layer and a hit in defaults: exactly the answer the
	// negative cache records.
	for _, dir := range []string{"static", "posts"} {
		if err := os.MkdirAll(filepath.Join(contentDir, dir), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	post := []byte("---\ntitle: Hello\ndate: 2024-01-01T00:00:00Z\n---\nContent hello\n")
	if err := os.WriteFile(filepath.Join(contentDir, "posts", "hello.md"), post, 0o600); err != nil {
		t.Fatalf("write post: %v", err)
	}

	overlay, err := overlayfs.NewFromPaths("", contentDir, "", defaults)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}

	if data, readErr := fs.ReadFile(overlay, "static/main.css"); readErr != nil || string(data) != "default stylesheet\n" {
		t.Fatalf("initial ReadFile(static/main.css) = %q, %v", data, readErr)
	}

	// A sync lands the file in the content layer.
	if writeErr := os.WriteFile(filepath.Join(contentDir, "static", "main.css"), []byte("content stylesheet\n"), 0o600); writeErr != nil {
		t.Fatalf("write content css: %v", writeErr)
	}

	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	idx, scanErr := scanner.Scan(overlay)
	if scanErr != nil {
		t.Fatalf("initial scan: %v", scanErr)
	}
	deps := handlers.NewDeps(nil, idx, nil)

	reloader := newContentReloader(scanner, overlay, deps, nil, nil, slog.Default())
	if reloadErr := reloader(); reloadErr != nil {
		t.Fatalf("reloader returned error: %v", reloadErr)
	}

	if data, readErr := fs.ReadFile(overlay, "static/main.css"); readErr != nil || string(data) != "content stylesheet\n" {
		t.Fatalf("after the reload ReadFile(static/main.css) = %q, %v; want the content layer", data, readErr)
	}
}

// A content filesystem that cannot be invalidated is reported when the reloader
// is built, not silently ignored.
func TestContentReloaderWarnsWhenInvalidationUnsupported(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	contentFS := testFS()
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	idx, err := scanner.Scan(contentFS)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(nil, idx, nil)

	_ = newContentReloader(scanner, contentFS, deps, nil, nil, logger)

	if !strings.Contains(logs.String(), "cache invalidation") {
		t.Errorf("expected a warning about the missing invalidation, got: %s", logs.String())
	}
}

// syncSeries reads one series of a blogflow_sync_* family whose labels are
// exactly the ones given; found is false when the series does not exist.
func syncSeries(t *testing.T, family string, want map[string]string) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, m := range f.GetMetric() {
			got := make(map[string]string, len(want))
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if maps.Equal(got, want) {
				if m.Gauge != nil {
					return m.GetGauge().GetValue(), true
				}
				return m.GetCounter().GetValue(), true
			}
		}
	}
	return 0, false
}

// TestContentReloaderReloadErrorCounter counts the failed reload steps of a
// publish: a broken site.yaml counts config and leaves theme alone, a broken
// template counts theme and leaves config alone. The content still publishes.
// Not parallel: the counters are global.
func TestContentReloaderReloadErrorCounter(t *testing.T) {
	const family = "blogflow_sync_reload_errors_total"
	kind := func(k string) float64 {
		v, ok := syncSeries(t, family, map[string]string{"kind": k})
		if !ok {
			t.Fatalf("no series for kind %q", k)
		}
		return v
	}

	// A broken site.yaml: config counts, theme does not move. The failure is a
	// permission error, not "not exist": a missing site.yaml falls back to the
	// defaults and the reload would succeed.
	sfs := &switchableDeniedFS{inner: testConfigFS()}
	loader := config.NewLoader(sfs, config.WithLogger(slog.Default()))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("initial load: %v", err)
	}
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, "posts", "pages", 200, nil)
	contentFS := testFS()
	idx, err := scanner.Scan(contentFS)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(loader.Get(), idx, nil)
	reloader := newContentReloader(scanner, contentFS, deps, loader, nil, slog.Default())

	cfgBefore, themeBefore := kind("config"), kind("theme")
	sfs.broken = true
	if err := reloader(); err != nil {
		t.Fatalf("reloader should not return error on config failure, got: %v", err)
	}
	if got := kind("config"); got != cfgBefore+1 {
		t.Errorf("config counter = %v, want %v", got, cfgBefore+1)
	}
	if got := kind("theme"); got != themeBefore {
		t.Errorf("theme counter = %v, want %v", got, themeBefore)
	}
	if len(deps.LoadIndex().Posts) != 1 {
		t.Errorf("expected 1 post after reload, got %d", len(deps.LoadIndex().Posts))
	}

	// A broken template: theme counts, config does not move.
	tsfs := &switchableFS{inner: testThemeFS()}
	engine, err := theme.NewEngine(tsfs)
	if err != nil {
		t.Fatalf("theme.NewEngine: %v", err)
	}
	deps2 := handlers.NewDeps(nil, idx, engine)
	reloader2 := newContentReloader(scanner, testFS(), deps2, nil, engine, slog.Default())

	cfgBefore, themeBefore = kind("config"), kind("theme")
	tsfs.broken = true
	if err := reloader2(); err != nil {
		t.Fatalf("reloader should not return error on theme failure, got: %v", err)
	}
	if got := kind("theme"); got != themeBefore+1 {
		t.Errorf("theme counter = %v, want %v", got, themeBefore+1)
	}
	if got := kind("config"); got != cfgBefore {
		t.Errorf("config counter = %v, want %v", got, cfgBefore)
	}
	if len(deps2.LoadIndex().Posts) != 1 {
		t.Errorf("expected 1 post after reload, got %d", len(deps2.LoadIndex().Posts))
	}

	// A successful publish moves neither counter: only the failure arms record.
	okLoader := config.NewLoader(testConfigFS(), config.WithLogger(slog.Default()))
	if _, err := okLoader.Load(); err != nil {
		t.Fatalf("initial load: %v", err)
	}
	okEngine, err := theme.NewEngine(testThemeFS())
	if err != nil {
		t.Fatalf("theme.NewEngine: %v", err)
	}
	deps3 := handlers.NewDeps(okLoader.Get(), idx, okEngine)
	reloader3 := newContentReloader(scanner, testFS(), deps3, okLoader, okEngine, slog.Default())

	cfgBefore, themeBefore = kind("config"), kind("theme")
	if err := reloader3(); err != nil {
		t.Fatalf("reloader returned error on a valid FS: %v", err)
	}
	if got := kind("config"); got != cfgBefore {
		t.Errorf("config counter moved on a successful publish: %v, want %v", got, cfgBefore)
	}
	if got := kind("theme"); got != themeBefore {
		t.Errorf("theme counter moved on a successful publish: %v, want %v", got, themeBefore)
	}
	if len(deps3.LoadIndex().Posts) != 1 {
		t.Errorf("expected 1 post after reload, got %d", len(deps3.LoadIndex().Posts))
	}

	// An unknown kind is ignored: the family keeps its two series.
	gitops.RecordReloadError("not-a-kind")
	if n, _ := testutil.GatherAndCount(prometheus.DefaultGatherer, family); n != 2 {
		t.Errorf("the reload errors family has %d series, want 2", n)
	}
}

// TestContentReloaderScanFailureKeepsPreviousIndex is the existing-behaviour
// regression check of the failed-scan clause: a content scan that fails returns
// above the publish and above the prune, so the previous index stays online AND
// a failed scan prunes nothing — a live series survives, and the failed reload
// logs neither a pruning failure (the prune never ran) nor a second "content
// reloaded" line. Moving the prune call above the error return would log the
// pruning failure and fail this. Not parallel: the counters and the default
// logger are global.
func TestContentReloaderScanFailureKeepsPreviousIndex(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	// PruneContentViews logs its recover through slog.Default(), so the default
	// logger is pointed at the same buffer for the duration of this test.
	prevDefault := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(testFS())
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(nil, idx, nil)
	sfs := &switchableDeniedFS{inner: testFS()}
	reloader := newContentReloader(scanner, sfs, deps, nil, nil, logger)

	if err := reloader(); err != nil {
		t.Fatalf("the first reload should succeed: %v", err)
	}
	before := deps.LoadIndex()

	// Record a live post's series through the real recorder: a failed scan must
	// leave it in place, because the prune runs only after a successful scan.
	handlers.RecordContentView(httptest.NewRequest(http.MethodGet, "/posts/hello", nil),
		handlers.ContentTypePost, "hello", "Hello", nil)
	if !hasViewSeries(handlers.ContentTypePost, "hello") {
		t.Fatal("the post series is not recorded before the failed reload")
	}
	reloadsBefore := strings.Count(logBuf.String(), "content reloaded")

	sfs.broken = true
	if err := reloader(); err == nil {
		t.Fatal("a broken content filesystem should fail the reload")
	}
	if deps.LoadIndex() != before {
		t.Error("the failed scan replaced the previous index")
	}
	if !hasViewSeries(handlers.ContentTypePost, "hello") {
		t.Error("the failed scan dropped the live post series")
	}
	if got := strings.Count(logBuf.String(), "content view series pruning failed"); got != 0 {
		t.Errorf("the failed reload logged %d pruning-failure lines, want 0", got)
	}
	if got := strings.Count(logBuf.String(), "content reloaded") - reloadsBefore; got != 0 {
		t.Errorf("the failed reload logged %d new content-reloaded lines, want 0", got)
	}
}
