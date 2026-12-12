package server

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// staticTestFS models a static root with public assets plus the kind of files
// an operator can leak by accident: dotfiles, VCS metadata, and a nested
// directory.
func staticTestFS() fstest.MapFS {
	return fstest.MapFS{
		"css/style.css":            {Data: []byte("body { color: red; }")},
		"js/app.js":                {Data: []byte("console.log('app');")},
		"images/favicon.svg":       {Data: []byte("<svg/>")},
		".env":                     {Data: []byte("SECRET_TOKEN=hunter2")},
		".git/config":              {Data: []byte("[core]\n\trepositoryformatversion = 0\n")},
		"css/.style.css.swp":       {Data: []byte("vim swap")},
		"images/.hidden-image.png": {Data: []byte("png")},
	}
}

func newStaticTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	opts := testRouteOptions()
	opts.StaticFS = staticTestFS()
	s.RegisterRoutes(opts)
	return s
}

// getStatic issues a GET and follows redirects (up to 5 hops) so assertions
// describe what a browser ends up with. Unnormalized paths such as
// "/static/css/../.env" first draw a clean-path 307 from the ServeMux; the
// interesting question is what the destination answers.
func getStatic(t *testing.T, s *Server, target string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	for hop := 0; hop < 5; hop++ {
		location := rec.Header().Get("Location")
		if rec.Code < 300 || rec.Code >= 400 || location == "" {
			break
		}
		req = httptest.NewRequest(http.MethodGet, location, nil)
		rec = httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
	}

	return rec
}

// TestStaticFileServing_DotfilesAndDirectories404 is the regression test for
// issue #312: /static/ must not list directories and must not serve any path
// element beginning with a dot.
func TestStaticFileServing_DotfilesAndDirectories404(t *testing.T) {
	s := newStaticTestServer(t)

	tests := []struct {
		name string
		path string
		want int
		body string // substring the body must contain, when want is 200
	}{
		// Public assets keep working.
		{name: "css file", path: "/static/css/style.css", want: http.StatusOK, body: "color: red"},
		{name: "js file", path: "/static/js/app.js", want: http.StatusOK, body: "console.log"},
		{name: "nested image", path: "/static/images/favicon.svg", want: http.StatusOK, body: "<svg"},

		// Directory listings are gone: the static root, a subdirectory, and
		// a subdirectory addressed with a trailing slash all 404.
		{name: "static root", path: "/static/", want: http.StatusNotFound},
		{name: "subdirectory", path: "/static/css", want: http.StatusNotFound},
		{name: "subdirectory with slash", path: "/static/css/", want: http.StatusNotFound},
		{name: "nested directory", path: "/static/images/", want: http.StatusNotFound},

		// Dotfiles and VCS metadata are unreachable.
		{name: "dotenv at root", path: "/static/.env", want: http.StatusNotFound},
		{name: "git config", path: "/static/.git/config", want: http.StatusNotFound},
		{name: "git directory", path: "/static/.git/", want: http.StatusNotFound},
		{name: "editor swap file", path: "/static/css/.style.css.swp", want: http.StatusNotFound},
		{name: "dot-prefixed image", path: "/static/images/.hidden-image.png", want: http.StatusNotFound},
		{name: "well-known is not special-cased", path: "/static/.well-known/security.txt", want: http.StatusNotFound},

		// Traversal stays blocked. These normalize to a path outside the
		// static root, so the destination 404s too.
		{name: "dotdot to dotfile", path: "/static/css/../.env", want: http.StatusNotFound},
		{name: "dotdot escaping root", path: "/static/../../etc/passwd", want: http.StatusNotFound},
		{name: "encoded dotdot to dotfile", path: "/static/css/%2e%2e/.env", want: http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := getStatic(t, s, tc.path)
			if rec.Code != tc.want {
				t.Fatalf("GET %s status = %d, want %d (body %q)", tc.path, rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusOK && !strings.Contains(rec.Body.String(), tc.body) {
				t.Errorf("GET %s body = %q, want containing %q", tc.path, rec.Body.String(), tc.body)
			}
			// A 404 must not leak the file's contents, even partially.
			if tc.want == http.StatusNotFound && strings.Contains(rec.Body.String(), "SECRET_TOKEN") {
				t.Errorf("GET %s leaked dotfile contents: %q", tc.path, rec.Body.String())
			}
		})
	}
}

// TestStaticFileServing_DirectoryListingHasNoEntries asserts the listing
// itself is gone, not merely emptied: the overlay layer names must not appear.
func TestStaticFileServing_DirectoryListingHasNoEntries(t *testing.T) {
	s := newStaticTestServer(t)

	for _, target := range []string{"/static/", "/static/css/"} {
		rec := getStatic(t, s, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want %d", target, rec.Code, http.StatusNotFound)
		}
		body := rec.Body.String()
		for _, leak := range []string{"style.css", "app.js", "favicon.svg", ".env", "<pre>"} {
			if strings.Contains(body, leak) {
				t.Errorf("GET %s body leaked %q: %q", target, leak, body)
			}
		}
	}
}

func TestSafeStaticFS_Open(t *testing.T) {
	fsys := newSafeStaticFS(staticTestFS())

	// Public file: opens and returns the expected contents.
	f, err := fsys.Open("css/style.css")
	if err != nil {
		t.Fatalf("Open(css/style.css) error: %v", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll error: %v", err)
	}
	if closeErr := f.Close(); closeErr != nil {
		t.Fatalf("Close error: %v", closeErr)
	}
	if !strings.Contains(string(data), "color: red") {
		t.Errorf("contents = %q, want CSS", data)
	}

	// Directories and dot-prefixed elements report fs.ErrNotExist.
	for _, name := range []string{
		".",
		"..",
		"css",
		"css/",
		".env",
		".git/config",
		"css/.style.css.swp",
		"css/../.env",
	} {
		_, openErr := fsys.Open(name)
		if openErr == nil {
			t.Errorf("Open(%q) = nil error, want fs.ErrNotExist", name)
			continue
		}
		if !errors.Is(openErr, fs.ErrNotExist) {
			t.Errorf("Open(%q) error = %v, want fs.ErrNotExist", name, openErr)
		}
	}

	// Genuinely missing files still surface as not-found.
	if _, err := fsys.Open("css/missing.css"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(css/missing.css) error = %v, want fs.ErrNotExist", err)
	}
}

func TestIsPublicStaticPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "plain file", path: "css/style.css", want: true},
		{name: "nested file", path: "images/icons/logo.svg", want: true},
		{name: "empty path", path: "", want: false},
		{name: "root dot", path: ".", want: false},
		{name: "dotdot", path: "..", want: false},
		{name: "dotfile", path: ".env", want: false},
		{name: "nested dotfile", path: "css/.style.css.swp", want: false},
		{name: "vcs metadata", path: ".git/config", want: false},
		{name: "dotdot escape", path: "css/../.env", want: false},
		{name: "well-known", path: ".well-known/security.txt", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPublicStaticPath(tc.path); got != tc.want {
				t.Errorf("isPublicStaticPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
