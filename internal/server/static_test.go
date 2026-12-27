package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

// staticTestFS models a static root with public assets plus the kind of files an
// operator can leak by accident: dotfiles, VCS metadata, a .well-known file, and
// nested directories.
//
// This MapFS is used for the requested-name cases only. A MapFS cannot model a
// committed symlink (a ModeSymlink entry is not openable, and reading a link
// entry returns its literal data), so the resolved-path cases run against a real
// disk layer in static_overlay_test.go.
func staticTestFS() fstest.MapFS {
	return fstest.MapFS{
		"css/style.css":            {Data: []byte("body { color: red; }")},
		"js/app.js":                {Data: []byte("console.log('app');")},
		"images/favicon.svg":       {Data: []byte("<svg/>")},
		".env":                     {Data: []byte("SECRET_TOKEN=hunter2")},
		".git/config":              {Data: []byte("[core]\n\trepositoryformatversion = 0\n")},
		"css/.style.css.swp":       {Data: []byte("vim swap")},
		"images/.hidden-image.png": {Data: []byte("png")},
		".well-known/security.txt": {Data: []byte("Contact: mailto:sec@example.com\n")},
		"backup.sql":               {Data: []byte("SECRET_TOKEN=hunter2")},
		"db/dump.sql.gz":           {Data: []byte("SECRET_TOKEN=hunter2")},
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

// getStaticChain issues one request per hop, resolving a relative Location
// against the request that produced it. http.FileServerFS emits relative
// Locations ("./" for a path ending in index.html, "../style.css" for a trailing
// slash on a file), and httptest.NewRequest panics on those, so the chain is
// resolved here instead of being handed on raw.
func getStaticChain(t *testing.T, s *Server, method, target string) (*httptest.ResponseRecorder, []string) {
	t.Helper()

	current, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parse %q: %v", target, err)
	}
	var hops []string
	for hop := 0; hop <= 5; hop++ {
		req := httptest.NewRequest(method, current.RequestURI(), nil)
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		hops = append(hops, fmt.Sprintf("%d %s", rec.Code, current.RequestURI()))

		location := rec.Header().Get("Location")
		if rec.Code < 300 || rec.Code >= 400 || location == "" {
			return rec, hops
		}
		next, parseErr := url.Parse(location)
		if parseErr != nil {
			t.Fatalf("%s %s: Location %q cannot be resolved: %v", method, target, location, parseErr)
		}
		current = current.ResolveReference(next)
	}
	t.Fatalf("%s %s: more than 5 redirects: %v", method, target, hops)
	return nil, hops
}

// TestStaticFileServing_DotfilesAndDirectories404 is the requested-name
// regression test for issue #312: /static/ must not list a directory and must not
// serve any path element beginning with a dot. The resolved-path cases are in
// static_overlay_test.go.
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

		// Directory listings are gone: the static root, a subdirectory, and a
		// subdirectory addressed with a trailing slash all 404.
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

		// .well-known is not special-cased. The fixture contains the file, so
		// this row fails if the dot rule is deleted.
		{name: "well-known is not special-cased", path: "/static/.well-known/security.txt", want: http.StatusNotFound},
		{name: "well-known directory", path: "/static/.well-known/", want: http.StatusNotFound},

		// A backup or dump file is refused.
		{name: "database dump", path: "/static/backup.sql", want: http.StatusNotFound},
		{name: "compressed dump", path: "/static/db/dump.sql.gz", want: http.StatusNotFound},

		// A missing public file is the same 404.
		{name: "missing public file", path: "/static/missing.css", want: http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec, hops := getStaticChain(t, s, method, tc.path)
				if rec.Code != tc.want {
					t.Fatalf("%s %s status = %d, want %d (hops %v, body %q)",
						method, tc.path, rec.Code, tc.want, hops, rec.Body.String())
				}
				if method == http.MethodGet && tc.want == http.StatusOK && !strings.Contains(rec.Body.String(), tc.body) {
					t.Errorf("%s %s body = %q, want containing %q", method, tc.path, rec.Body.String(), tc.body)
				}
				if method == http.MethodGet && tc.want == http.StatusNotFound && strings.Contains(rec.Body.String(), "SECRET_TOKEN") {
					t.Errorf("%s %s leaked dotfile contents: %q", method, tc.path, rec.Body.String())
				}
			}
		})
	}
}

// TestStaticFileServing_RedirectChains pins the two redirects net/http still
// sends: any path ending in index.html, and a trailing slash on a public file.
// Neither can be refused by the guard, because net/http answers before it.
func TestStaticFileServing_RedirectChains(t *testing.T) {
	s := newStaticTestServer(t)

	tests := []struct {
		name string
		path string
		want []string
	}{
		{
			name: "index.html redirects to the directory, which 404s",
			path: "/static/css/index.html",
			want: []string{"301 /static/css/index.html", "404 /static/css/"},
		},
		{
			name: "trailing slash on a file redirects to the file",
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

// TestStaticTraversal_IsHandledByServeMux documents that a ".." in the request is
// cleaned by the ServeMux before the static handler runs, so traversal is a
// mux-level property and not guard coverage. Dropping this row from the guard
// table is deliberate: it would pass with the guard removed.
func TestStaticTraversal_IsHandledByServeMux(t *testing.T) {
	s := newStaticTestServer(t)

	tests := []struct {
		path string
		want []string
	}{
		{path: "/static/../../etc/passwd", want: []string{"307 /static/../../etc/passwd", "404 /etc/passwd"}},
		{path: "/static/css/../.env", want: []string{"307 /static/css/../.env", "404 /static/.env"}},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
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

// TestSafeStaticFS_Open covers the wrapper's own decisions on a MapFS: a public
// file opens, a directory or a dot name does not. The string forms that
// fs.ValidPath already rejects ("..", "css/", "css/../.env") are not listed here:
// they answer ErrNotExist whatever the wrapper does, so a row for them would pass
// with the rules deleted. TestIsPublicStaticPath covers those strings.
func TestSafeStaticFS_Open(t *testing.T) {
	fsys := newSafeStaticFS(staticTestFS())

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

	for _, name := range []string{
		".",
		"css",
		".env",
		".git/config",
		"css/.style.css.swp",
		".well-known/security.txt",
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

	if _, err := fsys.Open("css/missing.css"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(css/missing.css) error = %v, want fs.ErrNotExist", err)
	}
}

// errFS fails every Open with a fixed error.
type errFS struct{ err error }

func (e errFS) Open(string) (fs.File, error) { return nil, e.err }

// fileFS serves one fs.File for any name, so a handle's Stat and Mode can be put
// in front of the wrapper.
type fileFS struct{ file fs.File }

func (f fileFS) Open(string) (fs.File, error) { return f.file, nil }

// fakeFile is a handle with a fixed mode and Stat error.
type fakeFile struct {
	mode    fs.FileMode
	statErr error
}

func (f fakeFile) Stat() (fs.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return fakeInfo{mode: f.mode}, nil
}
func (f fakeFile) Read([]byte) (int, error)       { return 0, io.EOF }
func (f fakeFile) Seek(int64, int) (int64, error) { return 0, nil }
func (f fakeFile) Close() error                   { return nil }

type fakeInfo struct{ mode fs.FileMode }

func (i fakeInfo) Name() string       { return "fake" }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() fs.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return nil }

// TestSafeStaticFS_ErrorMapping is the T3 table: what the filesystem returns is
// mapped to the status a client sees, through the real http.FileServerFS.
func TestSafeStaticFS_ErrorMapping(t *testing.T) {
	pathErr := func(err error) error {
		return &fs.PathError{Op: "open", Path: "x", Err: err}
	}

	tests := []struct {
		name string
		fsys fs.FS
		path string
		want int
	}{
		{name: "missing", fsys: errFS{pathErr(fs.ErrNotExist)}, path: "/x", want: http.StatusNotFound},
		{name: "policy refusal", fsys: errFS{pathErr(fs.ErrPermission)}, path: "/x", want: http.StatusNotFound},
		{name: "escape", fsys: errFS{pathErr(fs.ErrInvalid)}, path: "/x", want: http.StatusNotFound},
		{name: "not a directory", fsys: errFS{pathErr(syscall.ENOTDIR)}, path: "/x", want: http.StatusNotFound},
		{name: "name too long", fsys: errFS{pathErr(syscall.ENAMETOOLONG)}, path: "/x", want: http.StatusNotFound},
		{name: "link loop", fsys: errFS{pathErr(syscall.ELOOP)}, path: "/x", want: http.StatusNotFound},
		{name: "nul name", fsys: errFS{pathErr(syscall.EINVAL)}, path: "/x%00", want: http.StatusNotFound},
		{name: "invalid utf8 name", fsys: errFS{pathErr(syscall.EILSEQ)}, path: "/x%ff", want: http.StatusNotFound},
		{name: "not readable", fsys: errFS{pathErr(syscall.EACCES)}, path: "/x", want: http.StatusForbidden},
		{name: "not permitted", fsys: errFS{pathErr(syscall.EPERM)}, path: "/x", want: http.StatusForbidden},
		{name: "io error", fsys: errFS{pathErr(syscall.EIO)}, path: "/x", want: http.StatusInternalServerError},
		{name: "stat error", fsys: fileFS{file: fakeFile{statErr: syscall.EIO}}, path: "/x", want: http.StatusInternalServerError},
		{name: "named pipe", fsys: fileFS{file: fakeFile{mode: fs.ModeNamedPipe}}, path: "/x", want: http.StatusNotFound},
		{name: "directory", fsys: fileFS{file: fakeFile{mode: fs.ModeDir | 0o755}}, path: "/x", want: http.StatusNotFound},
		{name: "regular file", fsys: fileFS{file: fakeFile{mode: 0o644}}, path: "/x", want: http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newStaticHandler(tc.fsys)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.want {
				t.Fatalf("GET %s status = %d, want %d", tc.path, rec.Code, tc.want)
			}
		})
	}
}

// TestIsPublicStaticPath is a predicate test, not a consumer test: it pins which
// strings the requested-name rule refuses, including the forms fs.ValidPath
// rejects before the rule can see them.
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

// TestIsBackupName pins the refused names, and the names beside them.
func TestIsBackupName(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: "a.sql", want: true},
		{path: "a.bak", want: true},
		{path: "a.dump", want: true},
		{path: "a.old", want: true},
		{path: "a.orig", want: true},
		{path: "a.swp", want: true},
		{path: "a.swo", want: true},
		{path: "app.css~", want: true},
		{path: "css/app.js.bak", want: true},
		{path: "a.sql.gz", want: true},
		{path: "app.css~.gz", want: true},
		{path: "BACKUP.SQL", want: true},
		{path: "dump.SQL.GZ", want: true},

		{path: "schema.sql.txt", want: false},
		{path: "backup.sql.1", want: false},
		{path: "jquery.old.min.js", want: false},
		{path: "logo.orig.png", want: false},
		{path: "sql", want: false},
		{path: "sql.gz", want: false},
		{path: "site.zip", want: false},
		{path: "v1.old/logo.png", want: false},
		{path: "site.bak/index.css", want: false},
		{path: "a~b.png", want: false},
		{path: "v1~/logo.png", want: false},
	}

	for _, tc := range tests {
		if got := isBackupName(tc.path); got != tc.want {
			t.Errorf("isBackupName(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
