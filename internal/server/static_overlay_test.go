package server

import (
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/overlayfs"
)

const overlayTestTimestamp = "..2026_12_22_10_11_12.123456789"

// writeOverlayFile and linkOverlayFile build the fixture tree.
func writeOverlayFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func linkOverlayFile(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

// checkFixtureLinks fails when a symlink in the tree does not resolve, unless it
// is listed in allow. A link that dangles by accident makes its HTTP row prove
// nothing: the 404 would come from absence rather than from the rule.
func checkFixtureLinks(t *testing.T, root string, allow ...string) {
	t.Helper()
	allowed := make(map[string]bool, len(allow))
	for _, name := range allow {
		allowed[filepath.ToSlash(name)] = true
	}
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // an unreadable fixture directory is a case under test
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

// overlayStaticFixture is a content layer with every refused shape, plus a theme
// layer mounted as a Kubernetes ConfigMap at the theme root (K1).
type overlayStaticFixture struct {
	content string
	theme   string
}

func buildOverlayStaticFixture(t *testing.T) overlayStaticFixture {
	t.Helper()
	content := t.TempDir()

	writeOverlayFile(t, filepath.Join(content, "static/css/main.css"), "body{content}")
	writeOverlayFile(t, filepath.Join(content, "static/css/style.css"), "body{style}")
	writeOverlayFile(t, filepath.Join(content, "static/js/app.js"), "app")
	linkOverlayFile(t, "css/main.css", filepath.Join(content, "static/.alias.css"))

	writeOverlayFile(t, filepath.Join(content, ".env"), "SECRET_TOKEN=root")
	writeOverlayFile(t, filepath.Join(content, "static/.env"), "SECRET_TOKEN=static")
	linkOverlayFile(t, "../../.env", filepath.Join(content, "static/media/brand.svg"))
	linkOverlayFile(t, "../.env", filepath.Join(content, "static/media/style.css.map"))

	writeOverlayFile(t, filepath.Join(content, ".git/config"), "[core]")
	linkOverlayFile(t, "../.git/config", filepath.Join(content, "static/gitcfg"))

	outside := filepath.Join(t.TempDir(), "outside.css")
	writeOverlayFile(t, outside, "outside")
	linkOverlayFile(t, outside, filepath.Join(content, "static/abs"))

	linkOverlayFile(t, "loop", filepath.Join(content, "static/loop"))

	// A real media tree under static/, and a real index.html inside a directory.
	writeOverlayFile(t, filepath.Join(content, "static/media/images/hero.png"), "hero")
	writeOverlayFile(t, filepath.Join(content, "static/landing/index.html"), "<html>landing</html>")

	writeOverlayFile(t, filepath.Join(content, "static/..data/a.css"), "committed")
	linkOverlayFile(t, "..data/a.css", filepath.Join(content, "static/data.css"))
	writeOverlayFile(t, filepath.Join(content, "static/..data/peek.css"), "committed")
	linkOverlayFile(t, "..data/peek.css", filepath.Join(content, "static/peek.css"))

	writeOverlayFile(t, filepath.Join(content, "static/.well-known/security.txt"), "Contact: mailto:sec@example.com\n")

	// A Secret mount inside the content layer. A public link to one of its files
	// resolves through a timestamp directory but not to the requested name, so
	// the exemption does not apply.
	writeOverlayFile(t, filepath.Join(content, "secrets", overlayTestTimestamp, "token"), "mounted")
	linkOverlayFile(t, overlayTestTimestamp, filepath.Join(content, "secrets/..data"))
	linkOverlayFile(t, "..data/token", filepath.Join(content, "secrets/token"))
	linkOverlayFile(t, "../secrets/token", filepath.Join(content, "static/secrettoken.txt"))

	// A public file nobody may read, and one behind a refused link.
	writeOverlayFile(t, filepath.Join(content, "static/locked.css"), "locked")
	if err := os.Chmod(filepath.Join(content, "static/locked.css"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	writeOverlayFile(t, filepath.Join(content, ".locked/file.css"), "locked")
	writeOverlayFile(t, filepath.Join(content, "lockeddir/file.css"), "locked")
	if err := os.Chmod(filepath.Join(content, ".locked"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := os.Chmod(filepath.Join(content, "lockeddir"), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(content, "static/locked.css"), 0o600)
		//nolint:gosec // G302: a directory needs its execute bit back before cleanup
		_ = os.Chmod(filepath.Join(content, ".locked"), 0o700)
		//nolint:gosec // G302: a directory needs its execute bit back before cleanup
		_ = os.Chmod(filepath.Join(content, "lockeddir"), 0o700)
	})
	linkOverlayFile(t, "../.locked/file.css", filepath.Join(content, "static/locked-link.css"))
	linkOverlayFile(t, "../lockeddir", filepath.Join(content, "static/dirlink"))

	// Directories the server may not enter: a public one, and a hidden one.
	writeOverlayFile(t, filepath.Join(content, "static/noexec/b.css"), "b")
	if err := os.Symlink("../../.env", filepath.Join(content, "static/noexec/link.css")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	writeOverlayFile(t, filepath.Join(content, "static/.noexec/x.css"), "x")
	for _, dir := range []string{filepath.Join(content, "static/noexec"), filepath.Join(content, "static/.noexec")} {
		if err := os.Chmod(dir, 0o600); err != nil {
			t.Fatalf("chmod %s: %v", dir, err)
		}
	}
	t.Cleanup(func() {
		//nolint:gosec // G302: a directory needs its execute bit back before cleanup
		_ = os.Chmod(filepath.Join(content, "static/noexec"), 0o750)
		//nolint:gosec // G302: a directory needs its execute bit back before cleanup
		_ = os.Chmod(filepath.Join(content, "static/.noexec"), 0o750)
	})

	// A theme mounted as a ConfigMap at the theme root (K1).
	theme := t.TempDir()
	ts := filepath.Join(theme, overlayTestTimestamp)
	writeOverlayFile(t, filepath.Join(ts, "static/css/main.css"), "body{k1}")
	linkOverlayFile(t, overlayTestTimestamp, filepath.Join(theme, "..data"))
	linkOverlayFile(t, "..data/static", filepath.Join(theme, "static"))

	// The loop and the link into an untraversable directory are the only links
	// that may fail to resolve; everything else must be real.
	checkFixtureLinks(t, content, "static/loop", "static/locked-link.css", "static/noexec/link.css", "static/dirlink")
	checkFixtureLinks(t, theme)
	return overlayStaticFixture{content: content, theme: theme}
}

// server wires the fixture the way main.go does: PublicSub holds the
// resolved-path rule and RegisterRoutes applies safeStaticFS.
func (f overlayStaticFixture) server(t *testing.T, withTheme bool) *Server {
	t.Helper()
	theme := ""
	if withTheme {
		theme = f.theme
	}
	ofs, err := overlayfs.NewFromPaths(theme, f.content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	s := New(defaultTestConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	opts := testRouteOptions()
	opts.StaticFS = view
	s.RegisterRoutes(opts)
	return s
}

// TestStaticOverlay_RefusedPaths is the T2 table: the production shape (a real
// overlay, the public static view, RegisterRoutes) through HTTP, for GET and HEAD,
// with every refused path answering exactly like a missing one.
func TestStaticOverlay_RefusedPaths(t *testing.T) {
	fixture := buildOverlayStaticFixture(t)
	s := fixture.server(t, false)

	longName := "/static/" + strings.Repeat("a", 300)

	tests := []struct {
		name string
		path string
		want int
	}{
		// The resolved-path rule.
		{name: "link to the root dotfile", path: "/static/media/brand.svg", want: http.StatusNotFound},
		{name: "link to the static dotfile", path: "/static/media/style.css.map", want: http.StatusNotFound},
		{name: "link into .git", path: "/static/gitcfg", want: http.StatusNotFound},
		{name: "link outside the layer", path: "/static/abs", want: http.StatusNotFound},
		{name: "link through a committed ..data", path: "/static/data.css", want: http.StatusNotFound},
		{name: "link that ..data would exempt if any dot name were", path: "/static/peek.css", want: http.StatusNotFound},
		{name: "link through a Secret mount in the layer", path: "/static/secrettoken.txt", want: http.StatusNotFound},
		{name: "symlink loop", path: "/static/loop", want: http.StatusNotFound},

		// The requested-name rule.
		{name: "dotenv", path: "/static/.env", want: http.StatusNotFound},
		{name: "git config", path: "/static/.git/config", want: http.StatusNotFound},
		{name: "well-known", path: "/static/.well-known/security.txt", want: http.StatusNotFound},
		{name: "hidden alias to a public file", path: "/static/.alias.css", want: http.StatusNotFound},

		// The directory and regular-file rules.
		{name: "static root", path: "/static/", want: http.StatusNotFound},
		{name: "subdirectory", path: "/static/css", want: http.StatusNotFound},
		{name: "subdirectory with slash", path: "/static/css/", want: http.StatusNotFound},

		// Malformed names are answers, not faults.
		{name: "path below a file", path: "/static/css/main.css/x", want: http.StatusNotFound},
		{name: "name too long", path: longName, want: http.StatusNotFound},
		{name: "nul name", path: "/static/%00", want: http.StatusNotFound},
		{name: "invalid utf8 name", path: "/static/%ff", want: http.StatusNotFound},

		// Baseline.
		{name: "public file", path: "/static/css/main.css", want: http.StatusOK},
		{name: "media under static", path: "/static/media/images/hero.png", want: http.StatusOK},

		// A directory that holds a real index.html is still a directory.
		{name: "directory with an index.html", path: "/static/landing/", want: http.StatusNotFound},
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		missing := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(missing, httptest.NewRequest(method, "/static/missing.css", nil))
		if missing.Code != http.StatusNotFound {
			t.Fatalf("%s /static/missing.css = %d, want 404", method, missing.Code)
		}

		for _, tc := range tests {
			rec := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, tc.path, nil))
			if rec.Code != tc.want {
				t.Errorf("%s %s status = %d, want %d (body %q)", method, tc.path, rec.Code, tc.want, rec.Body.String())
				continue
			}
			if tc.want != http.StatusNotFound {
				continue
			}
			if rec.Body.String() != missing.Body.String() {
				t.Errorf("%s %s body = %q, want the missing-file body %q", method, tc.path, rec.Body.String(), missing.Body.String())
			}
			for name, want := range missing.Header() {
				if name == "X-Request-Id" {
					continue
				}
				if got := rec.Header()[name]; strings.Join(got, ",") != strings.Join(want, ",") {
					t.Errorf("%s %s header %s = %v, want %v", method, tc.path, name, got, want)
				}
			}
			for name := range rec.Header() {
				if name == "X-Request-Id" {
					continue
				}
				if _, ok := missing.Header()[name]; !ok {
					t.Errorf("%s %s has header %s that the missing file does not", method, tc.path, name)
				}
			}
		}
	}
}

// TestStaticOverlay_HostPermissionRows: a path with no link, blocked by a
// directory the server may not enter, is the host's error (403), whether or not
// the file exists, and so is a link inside that directory. A hidden name is still
// refused (404), and a link into an unreadable directory is still refused.
func TestStaticOverlay_HostPermissionRows(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	fixture := buildOverlayStaticFixture(t)
	s := fixture.server(t, false)

	serve := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		existing := serve(method, "/static/noexec/b.css")
		if existing.Code != http.StatusForbidden {
			t.Errorf("%s /static/noexec/b.css = %d, want 403", method, existing.Code)
		}
		// A name that does not exist, a link inside the same directory, and the
		// existing file answer identically: the directory is what the server hit.
		archived := []*httptest.ResponseRecorder{
			serve(method, "/static/noexec/absent.css"),
			serve(method, "/static/noexec/link.css"),
			existing,
		}
		for _, rec := range archived {
			if rec.Code != http.StatusForbidden || rec.Body.String() != existing.Body.String() {
				t.Errorf("%s: a path under the unreadable directory answers %d %q, want 403 %q",
					method, rec.Code, rec.Body.String(), existing.Body.String())
			}
		}
		if code := serve(method, "/static/locked-link.css").Code; code != http.StatusNotFound {
			t.Errorf("%s /static/locked-link.css = %d, want 404", method, code)
		}
		if code := serve(method, "/static/.noexec/x.css").Code; code != http.StatusNotFound {
			t.Errorf("%s /static/.noexec/x.css = %d, want 404", method, code)
		}
	}
}

// TestStaticOverlay_RedirectChains pins the two redirects the mount cannot
// refuse, because net/http answers them before the guard: any path ending in
// index.html, and a trailing slash on a public file.
func TestStaticOverlay_RedirectChains(t *testing.T) {
	fixture := buildOverlayStaticFixture(t)
	s := fixture.server(t, false)

	tests := []struct {
		name string
		path string
		want []string
	}{
		{
			name: "index.html redirects to its directory, which 404s",
			path: "/static/landing/index.html",
			want: []string{"301 /static/landing/index.html", "404 /static/landing/"},
		},
		{
			name: "trailing slash on a public file redirects to the file",
			path: "/static/css/style.css/",
			want: []string{"301 /static/css/style.css/", "200 /static/css/style.css"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, hops := getStaticChain(t, s, http.MethodGet, tc.path)
			if len(hops) != len(tc.want) {
				t.Fatalf("GET %s hops = %v, want %v", tc.path, hops, tc.want)
			}
			for i := range hops {
				if hops[i] != tc.want[i] {
					t.Fatalf("GET %s hops = %v, want %v", tc.path, hops, tc.want)
				}
			}
		})
	}
}

// TestStaticOverlay_MediaThroughALink: a public link to a directory elsewhere in
// the layer is followed, so media can live outside static/.
func TestStaticOverlay_MediaThroughALink(t *testing.T) {
	content := t.TempDir()
	writeOverlayFile(t, filepath.Join(content, "media/images/hero.png"), "hero")
	if err := os.MkdirAll(filepath.Join(content, "static"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkOverlayFile(t, "../media", filepath.Join(content, "static/media"))
	checkFixtureLinks(t, content)

	s := overlayStaticFixture{content: content}.server(t, false)

	tests := []struct {
		path string
		want int
		body string
	}{
		{path: "/static/media/images/hero.png", want: http.StatusOK, body: "hero"},
		{path: "/static/media/", want: http.StatusNotFound},
		{path: "/static/media", want: http.StatusNotFound},
	}
	for _, tc := range tests {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, tc.path, nil))
			if rec.Code != tc.want {
				t.Errorf("%s %s = %d, want %d", method, tc.path, rec.Code, tc.want)
				continue
			}
			if method == http.MethodGet && tc.body != "" && !strings.Contains(rec.Body.String(), tc.body) {
				t.Errorf("%s %s body = %q, want %q", method, tc.path, rec.Body.String(), tc.body)
			}
		}
	}
}

// TestStaticOverlay_ConfigMapThemeRows: a ConfigMap theme mount at the theme root
// serves its file, and a request that names the mount's own directories is
// refused by the requested-name rule alone.
func TestStaticOverlay_ConfigMapThemeRows(t *testing.T) {
	fixture := buildOverlayStaticFixture(t)
	theme := fixture.server(t, true)
	content := fixture.server(t, false)

	serve := func(s *Server, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := serve(theme, "/static/css/main.css"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "body{k1}") {
		t.Fatalf("theme mount /static/css/main.css = %d %q, want 200 body{k1}", rec.Code, rec.Body.String())
	}
	if rec := serve(content, "/static/css/main.css"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "body{content}") {
		t.Fatalf("content layer /static/css/main.css = %d %q, want 200 body{content}", rec.Code, rec.Body.String())
	}

	for _, path := range []string{
		"/static/css/..data/main.css",
		"/static/css/" + overlayTestTimestamp + "/main.css",
		"/static/..data/main.css",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			theme.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", method, path, rec.Code)
			}
		}
	}
}

// TestStaticOverlay_UnreadableFiles pins the two permission answers: a public file
// the server may not read is 403, and a link into a directory that cannot be
// traversed is a refusal (404), because resolution failed.
func TestStaticOverlay_UnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	fixture := buildOverlayStaticFixture(t)
	s := fixture.server(t, false)

	tests := []struct {
		path string
		want int
	}{
		{path: "/static/locked.css", want: http.StatusForbidden},
		{path: "/static/locked-link.css", want: http.StatusNotFound},
		{path: "/static/dirlink/file.css", want: http.StatusNotFound},
	}
	for _, tc := range tests {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, tc.path, nil))
			if rec.Code != tc.want {
				t.Errorf("%s %s = %d, want %d", method, tc.path, rec.Code, tc.want)
			}
		}
	}
}

// TestSecurityTxt: /.well-known/security.txt is static/security.txt, under the
// rules of /static/, and without a file it answers like an unknown page.
func TestSecurityTxt(t *testing.T) {
	const body = "<!DOCTYPE html>Contact: mailto:sec@example.com\n"
	tests := []struct {
		name  string
		build func(t *testing.T, root string)
		want  int
	}{
		{
			name: "file",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/security.txt"), body)
				writeOverlayFile(t, filepath.Join(root, "static/other.txt"), body)
			},
			want: http.StatusOK,
		},
		{name: "missing", build: func(*testing.T, string) {}, want: http.StatusNotFound},
		{
			name: "link to a hidden file",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, ".env"), "SECRET")
				linkOverlayFile(t, "../.env", filepath.Join(root, "static/security.txt"))
			},
			want: http.StatusNotFound,
		},
		{
			name: "directory",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/security.txt/a.txt"), "a")
			},
			want: http.StatusNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content := t.TempDir()
			tc.build(t, content)
			checkFixtureLinks(t, content)
			s := overlayStaticFixture{content: content}.server(t, false)

			// One path and no other, for reading only.
			if tc.want == http.StatusOK {
				for target, want := range map[string]int{"GET /.well-known/other.txt": 404, "POST /.well-known/security.txt": 405} {
					method, path, _ := strings.Cut(target, " ")
					rec := httptest.NewRecorder()
					s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
					if rec.Code != want {
						t.Errorf("%s status = %d, want %d", target, rec.Code, want)
					}
				}
			}

			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, "/.well-known/security.txt", nil))
				if rec.Code != tc.want {
					t.Fatalf("%s status = %d, want %d (body %q)", method, rec.Code, tc.want, rec.Body.String())
				}
				if tc.want == http.StatusOK {
					if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
						t.Errorf("%s Content-Type = %q", method, got)
					}
					if got := rec.Header().Get("Cache-Control"); got != "" {
						t.Errorf("%s Cache-Control = %q, want none", method, got)
					}
					if method == http.MethodGet && rec.Body.String() != body {
						t.Errorf("body = %q, want %q", rec.Body.String(), body)
					}
					continue
				}
				unknown := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(unknown, httptest.NewRequest(method, "/unknown", nil))
				if rec.Body.String() != unknown.Body.String() {
					t.Errorf("%s body = %q, want that of an unknown page %q", method, rec.Body.String(), unknown.Body.String())
				}
				got, want := rec.Header().Clone(), unknown.Header().Clone()
				got.Del("X-Request-Id")
				want.Del("X-Request-Id")
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s headers = %v, want those of an unknown page %v", method, got, want)
				}
			}
		})
	}
}
