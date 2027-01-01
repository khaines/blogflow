package handlers_test

import (
	"bytes"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/overlayfs"
	"github.com/khaines/blogflow/internal/server/handlers"
)

// homeLog captures the default logger while a test runs. serveStaticHome logs
// through the package-level slog, so the default has to be swapped.
type homeLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (h *homeLog) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.Write(p)
}

func (h *homeLog) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

func captureDefaultLog(t *testing.T) *homeLog {
	t.Helper()
	prev := slog.Default()
	log := &homeLog{}
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return log
}

func writeHomeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// checkFixtureLinks fails when a symlink in the tree does not resolve, unless it
// is listed in allow: a dangling link would make its row prove nothing.
func checkFixtureLinks(t *testing.T, root string, allow ...string) {
	t.Helper()
	allowed := make(map[string]bool, len(allow))
	for _, name := range allow {
		allowed[filepath.ToSlash(name)] = true
	}
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		if allowed[filepath.ToSlash(rel)] {
			return nil
		}
		if _, statErr := os.Stat(p); statErr != nil { // follows the link
			t.Errorf("fixture link %s does not resolve: %v", rel, statErr)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk fixture: %v", walkErr)
	}
}

// staticHomeDeps builds deps whose overlay root is the given directory tree, with
// the homepage set to static:<homepage>.
func staticHomeDeps(t *testing.T, overlayRoot, homepage string) *handlers.Deps {
	t.Helper()
	ofs, err := overlayfs.NewFromPaths("", overlayRoot, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub(".")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	posts := []*content.Post{makePost("a", "Alpha", nil)}
	deps := testDeps(t, posts, nil)
	deps.Overlay = view
	cfg := deps.LoadConfig()
	cfgCopy := *cfg
	cfgCopy.Site.Homepage = "static:" + homepage
	deps.SetConfig(&cfgCopy)
	return deps
}

// serveHome renders "/" through HomeHandler and returns the response.
func serveHome(t *testing.T, deps *handlers.Deps) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handlers.HomeHandler(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

// TestHomeHandler_StaticHomepageRegularFile: a configured static file is served
// and then cached until the content changes.
func TestHomeHandler_StaticHomepageRegularFile(t *testing.T) {
	captureDefaultLog(t)
	root := t.TempDir()
	file := filepath.Join(root, "docs/index.html")
	writeHomeFile(t, file, "<html>docs-home</html>")

	deps := staticHomeDeps(t, root, "docs/index.html")
	rec := serveHome(t, deps)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "docs-home") {
		t.Fatalf("GET / = %d %q, want the homepage file", rec.Code, rec.Body.String())
	}

	// The content is cached: removing the file does not change the answer until
	// the next content reload.
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove: %v", err)
	}
	rec = serveHome(t, deps)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "docs-home") {
		t.Fatalf("GET / after removing the file = %d %q, want the cached homepage", rec.Code, rec.Body.String())
	}

	// A content reload clears the cache, so the missing file now falls back.
	deps.SetIndex(deps.LoadIndex())
	rec = serveHome(t, deps)
	if strings.Contains(rec.Body.String(), "docs-home") {
		t.Fatalf("GET / after the reload = %q, want the post list", rec.Body.String())
	}
}

// TestHomeHandler_StaticHomepageRefusedLink: a homepage that is a link to a
// hidden file is refused, the post list is shown, and the refusal is logged once
// until the next content reload.
func TestHomeHandler_StaticHomepageRefusedLink(t *testing.T) {
	log := captureDefaultLog(t)
	root := t.TempDir()
	writeHomeFile(t, filepath.Join(root, ".env"), "SECRET_TOKEN=home")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink("../.env", filepath.Join(root, "docs/index.html")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	checkFixtureLinks(t, root)

	deps := staticHomeDeps(t, root, "docs/index.html")
	for i := 0; i < 2; i++ {
		rec := serveHome(t, deps)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "SECRET_TOKEN") {
			t.Fatalf("GET / published the dotfile: %q", rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "posts=") {
			t.Fatalf("GET / = %q, want the post list", rec.Body.String())
		}
	}
	if got := strings.Count(log.String(), "static homepage refused"); got != 1 {
		t.Fatalf("refusal WARNs = %d, want 1 for two requests\n%s", got, log.String())
	}

	// A content reload makes the reason worth repeating once.
	deps.SetIndex(deps.LoadIndex())
	rec := serveHome(t, deps)
	if !strings.Contains(rec.Body.String(), "posts=") {
		t.Fatalf("GET / after the reload = %q, want the post list", rec.Body.String())
	}
	if got := strings.Count(log.String(), "static homepage refused"); got != 2 {
		t.Fatalf("refusal WARNs = %d, want 2 after a content reload\n%s", got, log.String())
	}
}

// TestHomeHandler_StaticHomepageConfigMapMount: a homepage file mounted from a
// Kubernetes ConfigMap resolves through the atomic writer's timestamp directory.
func TestHomeHandler_StaticHomepageConfigMapMount(t *testing.T) {
	captureDefaultLog(t)
	const ts = "..2026_12_22_10_11_12.123456789"

	theme := t.TempDir()
	writeHomeFile(t, filepath.Join(theme, ts, "docs/index.html"), "<html>cm-home</html>")
	if err := os.Symlink(ts, filepath.Join(theme, "..data")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// The kubelet links every top-level entry of the mount through ..data.
	if err := os.Symlink("..data/docs", filepath.Join(theme, "docs")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	contentDir := t.TempDir()

	ofs, err := overlayfs.NewFromPaths(theme, contentDir, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub(".")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	checkFixtureLinks(t, theme)
	deps := testDeps(t, []*content.Post{makePost("a", "Alpha", nil)}, nil)
	deps.Overlay = view
	cfg := deps.LoadConfig()
	cfgCopy := *cfg
	cfgCopy.Site.Homepage = "static:docs/index.html"
	deps.SetConfig(&cfgCopy)

	rec := serveHome(t, deps)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cm-home") {
		t.Fatalf("GET / = %d %q, want the ConfigMap homepage", rec.Code, rec.Body.String())
	}
}

// TestHomeHandler_StaticHomepageHiddenPathConfigured: the operator may name a
// hidden file directly. Only a path that resolves through a hidden element is
// refused, which is the link case above.
func TestHomeHandler_StaticHomepageHiddenPathConfigured(t *testing.T) {
	captureDefaultLog(t)
	root := t.TempDir()
	writeHomeFile(t, filepath.Join(root, ".env"), "SECRET_TOKEN=configured")

	deps := staticHomeDeps(t, root, ".env")
	rec := serveHome(t, deps)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "configured") {
		t.Fatalf("GET / = %d %q, want the configured hidden file", rec.Code, rec.Body.String())
	}
}

// TestHomeHandler_StaticHomepageUnreadable: an unreadable homepage file is not a
// refusal, so it must not be logged as one.
func TestHomeHandler_StaticHomepageUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	log := captureDefaultLog(t)
	root := t.TempDir()
	file := filepath.Join(root, "docs/index.html")
	writeHomeFile(t, file, "<html>locked</html>")
	if err := os.Chmod(file, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o600) })

	deps := staticHomeDeps(t, root, "docs/index.html")
	rec := serveHome(t, deps)
	if strings.Contains(rec.Body.String(), "locked") {
		t.Fatalf("GET / served the unreadable file: %q", rec.Body.String())
	}
	if strings.Contains(log.String(), "static homepage refused") {
		t.Fatalf("an unreadable file was logged as refused:\n%s", log.String())
	}
}

// TestHomeHandler_StaticHomepageInAnUnenterableDirectory: the same distinction for
// a file whose directory the server may not enter. The host's permission error is
// reported as not found, not as a refusal.
func TestHomeHandler_StaticHomepageInAnUnenterableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	log := captureDefaultLog(t)
	root := t.TempDir()
	writeHomeFile(t, filepath.Join(root, "noexec/home.html"), "<html>noexec</html>")
	if err := os.Chmod(filepath.Join(root, "noexec"), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	//nolint:gosec // G302: a directory needs its execute bit back before cleanup
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "noexec"), 0o750) })

	deps := staticHomeDeps(t, root, "noexec/home.html")
	rec := serveHome(t, deps)
	if strings.Contains(rec.Body.String(), "noexec") {
		t.Fatalf("GET / served a file it may not read: %q", rec.Body.String())
	}
	if strings.Contains(log.String(), "static homepage refused") {
		t.Fatalf("the host's permission error was logged as a refusal:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "permission denied") {
		t.Fatalf("the log does not carry the system error text:\n%s", log.String())
	}
}

// reloadOnOpen runs reload once, between the lookup of the file and its read:
// a request that a publish overtakes.
type reloadOnOpen struct {
	fs.FS
	reload func()
}

func (o *reloadOnOpen) Open(name string) (fs.File, error) {
	f, err := o.FS.Open(name)
	if reload := o.reload; reload != nil {
		o.reload = nil
		reload()
	}
	return f, err
}

// Bytes read before a publish must not answer a request after it (#436).
func TestStaticHome_ReadOvertakenByReload(t *testing.T) {
	captureDefaultLog(t)
	content := func(d *handlers.Deps) { d.SetIndex(d.LoadIndex()) }
	tests := []struct {
		name    string
		publish func(d *handlers.Deps, file string)
		want    string
	}{
		{"replaced", func(d *handlers.Deps, file string) {
			_ = os.Remove(file) // a new file: the open one keeps the old bytes
			writeHomeFile(t, file, "NEW")
			content(d)
		}, "NEW"},
		{"removed", func(d *handlers.Deps, file string) {
			_ = os.Remove(file)
			content(d)
		}, "posts=1"}, // the post list
		{"other path", func(d *handlers.Deps, _ string) {
			cfg := *d.LoadConfig()
			cfg.Site.Homepage = "static:second.html"
			d.SetConfig(&cfg)
		}, "SECOND"},
	}
	for _, tc := range tests {
		root := t.TempDir()
		file := filepath.Join(root, "home.html")
		writeHomeFile(t, file, "OLD")
		writeHomeFile(t, filepath.Join(root, "second.html"), "SECOND")
		deps := staticHomeDeps(t, root, "home.html")
		deps.Overlay = &reloadOnOpen{FS: deps.Overlay, reload: func() { tc.publish(deps, file) }}
		first, next := serveHome(t, deps).Body.String(), serveHome(t, deps).Body.String()
		if first != "OLD" || !strings.Contains(next, tc.want) {
			t.Errorf("%s: overtaken request %q, next %q; want OLD, %q", tc.name, first, next, tc.want)
		}
	}
}

// A request that a publish overtook must not silence the next warning.
func TestStaticHome_RefusalWarnedAfterOvertakenRequest(t *testing.T) {
	log := captureDefaultLog(t)
	root := t.TempDir()
	writeHomeFile(t, filepath.Join(root, ".env"), "SECRET")
	if err := os.Symlink(".env", filepath.Join(root, "home.html")); err != nil {
		t.Fatal(err)
	}
	deps := staticHomeDeps(t, root, "home.html")
	deps.Overlay = &reloadOnOpen{FS: deps.Overlay, reload: func() { deps.SetIndex(deps.LoadIndex()) }}
	for i, want := range []int{1, 2, 2} {
		serveHome(t, deps)
		if got := strings.Count(log.String(), "static homepage refused"); got != want {
			t.Fatalf("warnings after request %d = %d, want %d", i+1, got, want)
		}
	}
}

// TestHomeHandler_StaticHomepageMissingWarnedOncePerState: a missing static
// homepage file logs one WARN for each published state, not one per visit
// (#499). A content reload makes it worth repeating once.
func TestHomeHandler_StaticHomepageMissingWarnedOncePerState(t *testing.T) {
	log := captureDefaultLog(t)
	root := t.TempDir() // no home.html at all
	deps := staticHomeDeps(t, root, "missing.html")
	for i := 0; i < 10; i++ {
		rec := serveHome(t, deps)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "posts=") {
			t.Fatalf("GET / = %d %q, want the post list", rec.Code, rec.Body.String())
		}
	}
	if got := strings.Count(log.String(), "static homepage file not found"); got != 1 {
		t.Fatalf("missing-file WARNs = %d, want 1 for ten requests\n%s", got, log.String())
	}
	deps.SetIndex(deps.LoadIndex()) // a content reload
	serveHome(t, deps)
	if got := strings.Count(log.String(), "static homepage file not found"); got != 2 {
		t.Fatalf("missing-file WARNs = %d, want 2 after a content reload\n%s", got, log.String())
	}
}

// TestHomeHandler_StaticHomepageMissingThenRefusedLogsBoth: a missing file and
// a refused link are different messages for an operator. Within one published
// state, a file that is missing and then replaced by a refused link logs both
// (#499): each message has its own slot, so the refusal is logged even though
// the published state has not changed. After a reload the refusal logs once
// more while the missing message stays at its one.
func TestHomeHandler_StaticHomepageMissingThenRefusedLogsBoth(t *testing.T) {
	log := captureDefaultLog(t)
	root := t.TempDir()
	writeHomeFile(t, filepath.Join(root, ".env"), "SECRET_TOKEN=home")
	// Build the deps inline so the test keeps the overlay and can clear its
	// negative cache without a content reload.
	ofs, err := overlayfs.NewFromPaths("", root, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub(".")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	deps := testDeps(t, []*content.Post{makePost("a", "Alpha", nil)}, nil)
	deps.Overlay = view
	cfg := *deps.LoadConfig()
	cfg.Site.Homepage = "static:home.html"
	deps.SetConfig(&cfg)

	// The file is missing: one WARN, not one per visit.
	serveHome(t, deps)
	serveHome(t, deps)
	if got := strings.Count(log.String(), "static homepage file not found"); got != 1 {
		t.Fatalf("missing-file WARNs = %d, want 1\n%s", got, log.String())
	}

	// The file appears as a refused link, within the same published state. Clear
	// the overlay's negative cache so the link is seen without a reload; the
	// refusal is a different message and logs once, even though the state key is
	// unchanged.
	if err := os.Symlink(".env", filepath.Join(root, "home.html")); err != nil {
		t.Fatal(err)
	}
	checkFixtureLinks(t, root)
	ofs.InvalidateAll()
	rec := serveHome(t, deps)
	if !strings.Contains(rec.Body.String(), "posts=") {
		t.Fatalf("GET / = %q, want the post list", rec.Body.String())
	}
	if got := strings.Count(log.String(), "static homepage refused"); got != 1 {
		t.Fatalf("refused WARNs = %d, want 1\n%s", got, log.String())
	}
	if got := strings.Count(log.String(), "static homepage file not found"); got != 1 {
		t.Fatalf("missing-file WARNs = %d, want still 1\n%s", got, log.String())
	}

	// A content reload makes the refusal worth repeating once; the missing
	// message stays at its one.
	deps.SetIndex(deps.LoadIndex())
	serveHome(t, deps)
	if got := strings.Count(log.String(), "static homepage refused"); got != 2 {
		t.Fatalf("refused WARNs = %d, want 2 after a content reload\n%s", got, log.String())
	}
	if got := strings.Count(log.String(), "static homepage file not found"); got != 1 {
		t.Fatalf("missing-file WARNs = %d, want still 1\n%s", got, log.String())
	}
}

// TestHomeHandler_PageHomepageMissingWarnedOncePerState: the page:<slug>
// fallback logs one WARN for each published state, not one per visit (#499).
func TestHomeHandler_PageHomepageMissingWarnedOncePerState(t *testing.T) {
	log := captureDefaultLog(t)
	deps := testDepsWithHomepage(t, []*content.Post{makePost("a", "Alpha", nil)}, nil, "page:nope")
	for i := 0; i < 10; i++ {
		rec := serveHome(t, deps)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "posts=") {
			t.Fatalf("GET / = %d %q, want the post list", rec.Code, rec.Body.String())
		}
	}
	if got := strings.Count(log.String(), "homepage page not found"); got != 1 {
		t.Fatalf("page WARNs = %d, want 1 for ten requests\n%s", got, log.String())
	}
	deps.SetIndex(deps.LoadIndex()) // a content reload
	serveHome(t, deps)
	if got := strings.Count(log.String(), "homepage page not found"); got != 2 {
		t.Fatalf("page WARNs = %d, want 2 after a content reload\n%s", got, log.String())
	}
}

// TestHomeHandler_StaticHomepageOverlayMissingWarnedOncePerState: the
// overlay-not-configured fallback logs one WARN for each published state, not
// one per visit (#499). A configuration reload makes it worth repeating once.
func TestHomeHandler_StaticHomepageOverlayMissingWarnedOncePerState(t *testing.T) {
	log := captureDefaultLog(t)
	deps := testDepsWithHomepage(t, []*content.Post{makePost("a", "Alpha", nil)}, nil, "static:home.html")
	if deps.Overlay != nil {
		t.Fatal("the fixture must have no overlay")
	}
	for i := 0; i < 10; i++ {
		rec := serveHome(t, deps)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "posts=") {
			t.Fatalf("GET / = %d %q, want the post list", rec.Code, rec.Body.String())
		}
	}
	if got := strings.Count(log.String(), "overlay FS not configured"); got != 1 {
		t.Fatalf("overlay WARNs = %d, want 1 for ten requests\n%s", got, log.String())
	}
	cfg := *deps.LoadConfig()
	deps.SetConfig(&cfg) // a configuration reload
	serveHome(t, deps)
	if got := strings.Count(log.String(), "overlay FS not configured"); got != 2 {
		t.Fatalf("overlay WARNs = %d, want 2 after a configuration reload\n%s", got, log.String())
	}
}
