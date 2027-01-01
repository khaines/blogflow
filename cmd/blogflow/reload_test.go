package main

import (
	"bytes"
	"errors"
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

// --- #474: the content directory guard ---

// countingOverlayFS wraps a real overlay and counts every read the reloader
// makes through it, and can run a hook before a ReadDir delegation. It embeds
// *overlayfs.OverlayFS, so the reloader's contentInvalidator and
// contentLayerLocator assertions still see the production type's methods.
type countingOverlayFS struct {
	*overlayfs.OverlayFS
	readDirHook func(name string)
	reads       *int
}

func (c *countingOverlayFS) Open(name string) (fs.File, error) {
	*c.reads++
	return c.OverlayFS.Open(name)
}

func (c *countingOverlayFS) ReadFile(name string) ([]byte, error) {
	*c.reads++
	return c.OverlayFS.ReadFile(name)
}

func (c *countingOverlayFS) Stat(name string) (fs.FileInfo, error) {
	*c.reads++
	return c.OverlayFS.Stat(name)
}

func (c *countingOverlayFS) ReadDir(name string) ([]fs.DirEntry, error) {
	*c.reads++
	if c.readDirHook != nil {
		c.readDirHook(name)
	}
	return c.OverlayFS.ReadDir(name)
}

// contentDirSite lays out a content directory on disk from a map of
// slash-separated relative paths to file bodies, and returns the directory
// with its symlinks resolved — the form NewFromPaths stores, so a test-owned
// path compares equal to LayerDir even when TMPDIR runs through a symlink
// (macOS: /tmp or /var; the Go fallback: /tmp).
func contentDirSite(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve %s: %v", dir, err)
	}
	return resolved
}

const (
	guardTestPostMD   = "---\ntitle: Hello\ndate: 2024-01-01T00:00:00Z\n---\nHello world\n"
	guardTestNoticeMD = "---\ntitle: Notice\ndate: 2024-01-02T00:00:00Z\n---\nLegal notice\n"
)

// A reload that starts while the content directory is missing fails before
// the scan: the content scan makes no read through the overlay, the previous
// index stays online, and the error is the guard's, not a scan's. (The theme
// reload may read through fsys before the guard; this test runs with no
// theme engine.)
func TestContentReloaderMissingContentDirFailsBeforeScan(t *testing.T) {
	dir := contentDirSite(t, map[string]string{"posts/hello.md": guardTestPostMD})
	overlay, err := overlayfs.NewFromPaths("", dir, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	if got := overlay.LayerDir("content"); got != dir {
		t.Fatalf("LayerDir(\"content\") = %q, want the test-owned %q", got, dir)
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(nil, idx, nil)

	var reads int
	cfs := &countingOverlayFS{OverlayFS: overlay, reads: &reads}
	reloader := newContentReloader(scanner, cfs, deps, nil, nil, slog.Default())

	// Control: with the directory in place the reload publishes.
	if err := reloader(); err != nil {
		t.Fatalf("control reload: %v", err)
	}
	before := deps.LoadIndex()
	if len(before.Posts) != 1 {
		t.Fatalf("control: want 1 post, got %d", len(before.Posts))
	}

	// Something removes the content directory outside BlogFlow.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	reads = 0
	err = reloader()
	want := "content reload: content directory not found: " + dir
	if err == nil || err.Error() != want {
		t.Fatalf("reloader error = %v, want %q", err, want)
	}
	if reads != 0 {
		t.Errorf("after the guard failed the content scan made %d reads through the overlay; want 0", reads)
	}
	if deps.LoadIndex() != before {
		t.Error("the failed reload replaced the previous index")
	}
}

// A content path that is no longer a directory (replaced by a file) fails
// the reload with the guard's own text.
func TestContentReloaderContentPathNotADirectory(t *testing.T) {
	dir := contentDirSite(t, map[string]string{"posts/hello.md": guardTestPostMD})
	overlay, err := overlayfs.NewFromPaths("", dir, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	if got := overlay.LayerDir("content"); got != dir {
		t.Fatalf("LayerDir(\"content\") = %q, want the test-owned %q", got, dir)
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(nil, idx, nil)
	reloader := newContentReloader(scanner, overlay, deps, nil, nil, slog.Default())

	if err := reloader(); err != nil {
		t.Fatalf("control reload: %v", err)
	}
	before := deps.LoadIndex()

	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = reloader()
	want := "content reload: content directory is not a directory: " + dir
	if err == nil || err.Error() != want {
		t.Fatalf("reloader error = %v, want %q", err, want)
	}
	if deps.LoadIndex() != before {
		t.Error("the failed reload replaced the previous index")
	}
}

// A content directory that disappears during a scan fails the reload even
// when another layer has its own pages: the theme's notice must not be
// published over the site, the previous index and its live view series stay,
// and no new "content reloaded" line is logged. Not parallel: the view series
// and the default logger are global.
func TestContentReloaderContentDirDisappearsDuringScan(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	prevDefault := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	contentDir := contentDirSite(t, map[string]string{
		"posts/hello.md": guardTestPostMD,
		"pages/ours.md":  guardTestNoticeMD,
	})
	themeDir := contentDirSite(t, map[string]string{
		"pages/notice.md": guardTestNoticeMD,
	})
	overlay, err := overlayfs.NewFromPaths(themeDir, contentDir, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	if got := overlay.LayerDir("content"); got != contentDir {
		t.Fatalf("LayerDir(\"content\") = %q, want the test-owned %q", got, contentDir)
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	// The overlay merges the directories: the content's page and the theme's
	// page are both in the initial index.
	if len(idx.Posts) != 1 || len(idx.Pages) != 2 {
		t.Fatalf("initial scan: posts=%d pages=%d, want 1 and 2", len(idx.Posts), len(idx.Pages))
	}
	deps := handlers.NewDeps(nil, idx, nil)

	var reads int
	cfs := &countingOverlayFS{OverlayFS: overlay, reads: &reads}
	reloader := newContentReloader(scanner, cfs, deps, nil, nil, logger)

	if err := reloader(); err != nil {
		t.Fatalf("control reload: %v", err)
	}
	before := deps.LoadIndex()

	handlers.RecordContentView(httptest.NewRequest(http.MethodGet, "/posts/hello", nil),
		handlers.ContentTypePost, "hello", "Hello", nil)
	if !hasViewSeries(handlers.ContentTypePost, "hello") {
		t.Fatal("the post series is not recorded before the failed reload")
	}
	reloadsBefore := strings.Count(logBuf.String(), "content reloaded")

	// The content directory is removed while the scan is walking pages: the
	// theme layer answers for them, and only the guard sees the loss.
	cfs.readDirHook = func(name string) {
		if name == "pages" {
			_ = os.RemoveAll(contentDir)
		}
	}
	err = reloader()
	want := "content reload: content directory " + contentDir + " disappeared during the scan"
	if err == nil || err.Error() != want {
		t.Fatalf("reloader error = %v, want %q", err, want)
	}
	if deps.LoadIndex() != before {
		t.Error("the failed reload replaced the previous index")
	}
	// The degraded scan (the content's page gone, only the theme's left) must
	// not be what the site serves: the previous index still holds both pages.
	if len(deps.LoadIndex().Pages) != 2 {
		t.Errorf("the site serves %d pages after the failed reload, want the previous 2", len(deps.LoadIndex().Pages))
	}
	if !hasViewSeries(handlers.ContentTypePost, "hello") {
		t.Error("the failed reload dropped the live post series")
	}
	if got := strings.Count(logBuf.String(), "content reloaded") - reloadsBefore; got != 0 {
		t.Errorf("the failed reload logged %d new content-reloaded lines, want 0", got)
	}
}

// A takedown that empties the content directory but keeps it still publishes:
// the emptied directory serves 0 posts AND 0 pages, so a removed privacy
// notice does not stay online.
func TestContentReloaderEmptiedContentDirPublishesEmptySite(t *testing.T) {
	dir := contentDirSite(t, map[string]string{
		"posts/hello.md":   guardTestPostMD,
		"pages/privacy.md": guardTestNoticeMD,
	})
	overlay, err := overlayfs.NewFromPaths("", dir, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	if len(idx.Posts) != 1 || len(idx.Pages) != 1 {
		t.Fatalf("initial scan: posts=%d pages=%d, want 1 and 1", len(idx.Posts), len(idx.Pages))
	}
	deps := handlers.NewDeps(nil, idx, nil)
	reloader := newContentReloader(scanner, overlay, deps, nil, nil, slog.Default())

	if err := reloader(); err != nil {
		t.Fatalf("control reload: %v", err)
	}
	before := deps.LoadIndex()

	// Keep the directory; remove the posts and the pages.
	for _, sub := range []string{"posts", "pages"} {
		if err := os.RemoveAll(filepath.Join(dir, sub)); err != nil {
			t.Fatal(err)
		}
	}
	if err := reloader(); err != nil {
		t.Fatalf("an emptied content directory must still publish, got: %v", err)
	}
	after := deps.LoadIndex()
	if after == before {
		t.Error("the emptied directory did not replace the previous index")
	}
	if len(after.Posts) != 0 || len(after.Pages) != 0 {
		t.Errorf("after emptying: posts=%d pages=%d, want 0 and 0", len(after.Posts), len(after.Pages))
	}
}

// A start without --content has no operator content layer, so the guard does
// not apply: the reload succeeds and the built-in About page stays online.
// The overlay is built through contentOverlay, the one construction call in
// main.go, so the gate semantics under test are the production ones.
func TestContentReloaderNoContentLayerIsNotGuarded(t *testing.T) {
	overlay, err := contentOverlay("", "", "")
	if err != nil {
		t.Fatalf("contentOverlay: %v", err)
	}
	if got := overlay.LayerDir("content"); got != "" {
		t.Fatalf("LayerDir(%q) = %q, want %q for a start without --content", "content", got, "")
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	if idx.PageBySlug["about"] == nil {
		t.Fatal("the built-in About page is not in the initial index")
	}
	deps := handlers.NewDeps(nil, idx, nil)
	reloader := newContentReloader(scanner, overlay, deps, nil, nil, slog.Default())

	if err := reloader(); err != nil {
		t.Fatalf("reload without a content layer: %v", err)
	}
	if deps.LoadIndex().PageBySlug["about"] == nil {
		t.Error("the built-in About page did not survive the reload")
	}
}

// A content filesystem that reports no layer directory is warned about when
// the reloader is built: the missing-directory guard is then not wired.
func TestContentReloaderWarnsWhenLocatorUnsupported(t *testing.T) {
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

	if !strings.Contains(logs.String(), "does not report the content layer directory") {
		t.Errorf("expected a warning about the missing layer locator, got: %s", logs.String())
	}
}

// scriptedLocator answers LayerDir("content") with a prepared sequence of
// directories instead of the real layer's one, and counts the calls. The
// contract it pins: the reloader reads LayerDir("content") at each check
// point — once before the scan, and once after it when the scan succeeded —
// and each check stats the directory the locator reported at that moment, so
// a relink that installs a new directory mid-process is followed. A capture
// mutant (one read at construction) records 1 call; a double-read per check
// records more. The dirs are test-owned paths, never read back from the real
// LayerDir. It embeds the real overlay so InvalidateAll and the scan stay
// real and the contentLayerLocator assertion still holds.
type scriptedLocator struct {
	*overlayfs.OverlayFS
	dirs  []string
	calls int
}

func (s *scriptedLocator) LayerDir(name string) string {
	dir := ""
	if s.calls < len(s.dirs) {
		dir = s.dirs[s.calls]
	}
	s.calls++
	if dir == "" {
		return s.OverlayFS.LayerDir(name)
	}
	return dir
}

// runScriptedReload runs one reload whose content layer's directory sequence
// is scripted, over a real overlay holding one post. It returns the locator's
// call count, the deps whose index must stay in place when the guard fails,
// and the reload's error.
func runScriptedReload(t *testing.T, dirs []string) (int, *handlers.Deps, error) {
	t.Helper()
	good := contentDirSite(t, map[string]string{"posts/hello.md": guardTestPostMD})
	overlay, err := overlayfs.NewFromPaths("", good, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(nil, idx, nil)
	loc := &scriptedLocator{OverlayFS: overlay, dirs: dirs}
	reloader := newContentReloader(scanner, loc, deps, nil, nil, slog.Default())
	err = reloader()
	return loc.calls, deps, err
}

// The guard reads the content layer's directory at EACH check point, and the
// error names the directory the check after the scan saw — the sequence a
// sidecar relink produces mid-reload.
func TestContentReloaderGuardReadsLayerDirPerCheck(t *testing.T) {
	good := contentDirSite(t, map[string]string{"posts/hello.md": guardTestPostMD})
	missing := filepath.Join(t.TempDir(), "gone")
	plainFile := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(plainFile, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	statErrorPath := filepath.Join(blocker, "content")

	t.Run("post-scan sees a new missing directory", func(t *testing.T) {
		calls, deps, err := runScriptedReload(t, []string{good, missing})
		want := "content reload: content directory " + missing + " disappeared during the scan"
		if err == nil || err.Error() != want {
			t.Fatalf("reloader error = %v, want %q", err, want)
		}
		if strings.Contains(err.Error(), good) {
			t.Errorf("the error names the pre-scan directory %q; want the post-scan one", good)
		}
		if calls != 2 {
			t.Errorf("LayerDir calls = %d, want 2 (one per check)", calls)
		}
		if len(deps.LoadIndex().Posts) != 1 {
			t.Error("the failed reload replaced the previous index")
		}
	})

	t.Run("pre-scan sees a missing directory", func(t *testing.T) {
		calls, deps, err := runScriptedReload(t, []string{missing, good})
		want := "content reload: content directory not found: " + missing
		if err == nil || err.Error() != want {
			t.Fatalf("reloader error = %v, want %q", err, want)
		}
		if calls != 1 {
			t.Errorf("LayerDir calls = %d, want 1 (the pre-scan check failed)", calls)
		}
		if len(deps.LoadIndex().Posts) != 1 {
			t.Error("the failed reload replaced the previous index")
		}
	})

	t.Run("post-scan sees a path that is not a directory", func(t *testing.T) {
		calls, deps, err := runScriptedReload(t, []string{good, plainFile})
		want := "content reload: content directory " + plainFile + " disappeared during the scan"
		if err == nil || err.Error() != want {
			t.Fatalf("reloader error = %v, want %q", err, want)
		}
		if calls != 2 {
			t.Errorf("LayerDir calls = %d, want 2 (one per check)", calls)
		}
		if len(deps.LoadIndex().Posts) != 1 {
			t.Error("the failed reload replaced the previous index")
		}
	})

	// The post-scan check that cannot stat the directory at all fails with the
	// OS error wrapped, naming the directory, so the deployment guide's "or
	// names that directory" branch still routes it.
	t.Run("post-scan cannot stat the directory", func(t *testing.T) {
		calls, deps, err := runScriptedReload(t, []string{good, statErrorPath})
		if err == nil {
			t.Fatal("reloader returned no error")
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Error("the stat error is reported as not-found")
		}
		var pathErr *fs.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("the error does not wrap the OS stat error: %v", err)
		}
		if pathErr.Op != "stat" || pathErr.Path != statErrorPath {
			t.Errorf("stat error = %v %v, want stat of %q", pathErr.Op, pathErr.Path, statErrorPath)
		}
		if calls != 2 {
			t.Errorf("LayerDir calls = %d, want 2 (one per check)", calls)
		}
		if len(deps.LoadIndex().Posts) != 1 {
			t.Error("the failed reload replaced the previous index")
		}
	})
}

// A content directory that cannot be checked — here ENOTDIR, forced
// deterministically by a regular-file blocker in the path — fails the pre-scan
// guard with the OS error wrapped, not the "not found" text. ENOTDIR does not
// map to fs.ErrNotExist, so it hits the other-stat branch on every unix
// runner. Exact whole-string comparison is reserved for the panel-bound T2
// strings; the OS-derived text is asserted with a prefix and errors.As.
func TestContentReloaderContentDirStatErrorFailsBeforeScan(t *testing.T) {
	good := contentDirSite(t, map[string]string{"posts/hello.md": guardTestPostMD})
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	scripted := filepath.Join(blocker, "content")

	overlay, err := overlayfs.NewFromPaths("", good, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(nil, idx, nil)
	before := deps.LoadIndex()

	loc := &scriptedLocator{OverlayFS: overlay, dirs: []string{scripted}}
	reloader := newContentReloader(scanner, loc, deps, nil, nil, slog.Default())
	err = reloader()
	if err == nil {
		t.Fatal("reloader returned no error")
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Error("the stat error is reported as not-found")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("the error does not wrap the OS stat error: %v", err)
	}
	if pathErr.Op != "stat" || pathErr.Path != scripted {
		t.Errorf("stat error = %v %v, want stat of %q", pathErr.Op, pathErr.Path, scripted)
	}
	if !strings.HasPrefix(err.Error(), "content reload: content directory: stat "+scripted+": ") {
		t.Errorf("reloader error = %q, want the %q prefix", err.Error(),
			"content reload: content directory: stat "+scripted+": ")
	}
	if deps.LoadIndex() != before {
		t.Error("the failed reload replaced the previous index")
	}
	if loc.calls != 1 {
		t.Errorf("LayerDir calls = %d, want 1 (the pre-scan check failed)", loc.calls)
	}
}
