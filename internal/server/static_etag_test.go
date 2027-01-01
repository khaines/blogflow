package server

import (
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/overlayfs"
)

const etagFile = "static/js/mermaid-init.js"

// etagServer wires /static/ the way main.go does and returns a request function.
// headers are name, value pairs.
func etagServer(t *testing.T, ofs *overlayfs.OverlayFS) func(method, path string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatal(err)
	}
	s := New(defaultTestConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	opts := testRouteOptions()
	opts.StaticFS = view
	s.RegisterRoutes(opts)
	return func(method, path string, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/"+path, nil)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		return rec
	}
}

func TestStatic_EmbeddedETag(t *testing.T) {
	get := etagServer(t, overlayfs.NewOverlayFS(blogflow.Defaults))
	data, err := fs.ReadFile(blogflow.Defaults, etagFile)
	if err != nil {
		t.Fatal(err)
	}
	first := get("GET", etagFile) // computes the tag, then has to rewind the file
	tag := first.Header().Get("ETag")
	if first.Body.String() != string(data) || tag == "" {
		t.Fatalf("first GET: %d bytes, ETag %q; want the embedded file and a tag", first.Body.Len(), tag)
	}
	if rec := get("GET", etagFile); rec.Body.String() != string(data) || rec.Header().Get("ETag") != tag {
		t.Fatalf("second GET: %d bytes, ETag %q", rec.Body.Len(), rec.Header().Get("ETag"))
	}
	for sent, want := range map[string]int{tag: http.StatusNotModified, `"a"`: http.StatusOK} {
		if rec := get("GET", etagFile, "If-None-Match", sent); rec.Code != want {
			t.Errorf("If-None-Match %s: %d, want %d", sent, rec.Code, want)
		}
	}
}

// TestStatic_ETagChangesWithContent: the tag of the build before an upgrade gets
// the new file.
func TestStatic_ETagChangesWithContent(t *testing.T) {
	oldTag := etagServer(t, overlayfs.NewOverlayFS(blogflow.Defaults))("GET", etagFile).Header().Get("ETag")
	upgraded := fstest.MapFS{etagFile: {Data: []byte("changed")}}
	rec := etagServer(t, overlayfs.NewOverlayFS(upgraded, blogflow.Defaults))("GET", etagFile, "If-None-Match", oldTag)
	if rec.Code != 200 || rec.Body.String() != "changed" || rec.Header().Get("ETag") == oldTag {
		t.Fatalf("after the upgrade: %d %q, ETag %q", rec.Code, rec.Body.String(), rec.Header().Get("ETag"))
	}
}

// TestStatic_DiskCopyHasItsOwnContentTag: a copy in a directory answers with a
// tag of its own content, not the built-in file's, and the built-in tag is back
// when the copy is gone. The two copies differ in content, so a copy that
// answers from the wrong directory would carry the wrong tag.
func TestStatic_DiskCopyHasItsOwnContentTag(t *testing.T) {
	const file = "static/css/main.css"
	content, theme := t.TempDir(), t.TempDir()
	ofs, err := overlayfs.NewFromPaths(theme, content, "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	get := etagServer(t, ofs)
	builtin := get("GET", file).Header().Get("ETag")
	if builtin == "" {
		t.Fatal("the built-in file has no ETag")
	}
	for i, dir := range []string{theme, content} {
		body := "copy-" + string(rune('a'+i)) + "{}"
		writeOverlayFile(t, filepath.Join(dir, file), body)
		ofs.InvalidateAll() // what a content reload does
		rec := get("GET", file)
		tag := rec.Header().Get("ETag")
		modified := rec.Header().Get("Last-Modified")
		if rec.Code != 200 || rec.Body.String() != body || tag == "" || tag == builtin || modified == "" {
			t.Fatalf("copy: %d %q, ETag %q, Last-Modified %q; want the copy, a tag of its own content, a date", rec.Code, rec.Body.String(), tag, modified)
		}
		if rec := get("GET", file, "If-None-Match", tag); rec.Code != http.StatusNotModified {
			t.Fatalf("copy with its own tag: %d, want 304", rec.Code)
		}
		if err := os.Remove(filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
		ofs.InvalidateAll()
		if rec := get("GET", file); rec.Code != 200 || rec.Header().Get("ETag") != builtin {
			t.Fatalf("copy removed: %d, ETag %q; want 200, %q", rec.Code, rec.Header().Get("ETag"), builtin)
		}
	}
}

// overlayDir builds a one-directory overlay and returns its request function,
// the directory and the overlay, so a test can replace the file and invalidate
// what the overlay resolved, the way a content reload does.
func overlayDir(t *testing.T, body string) (func(method, path string, headers ...string) *httptest.ResponseRecorder, string, *overlayfs.OverlayFS) {
	t.Helper()
	dir := t.TempDir()
	ofs, err := overlayfs.NewFromPaths("", dir, "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		writeOverlayFile(t, filepath.Join(dir, etagFile), body)
		ofs.InvalidateAll()
	}
	return etagServer(t, ofs), dir, ofs
}

// TestStatic_ReplacedByAnOlderFileIsSentAgain: a file replaced by one with an
// older modification time is sent again in full, to a request carrying both
// headers a browser that holds the earlier file sends (#495). The unchanged
// file still answers 304 to the same two headers, and that 304 carries the
// ETag and no Last-Modified.
func TestStatic_ReplacedByAnOlderFileIsSentAgain(t *testing.T) {
	get, dir, ofs := overlayDir(t, "current{}")
	path := filepath.Join(dir, etagFile)
	first := get("GET", etagFile)
	oldTag, oldDate := first.Header().Get("ETag"), first.Header().Get("Last-Modified")
	if first.Code != 200 || oldTag == "" || oldDate == "" {
		t.Fatalf("first GET: %d, ETag %q, Last-Modified %q", first.Code, oldTag, oldDate)
	}

	// Replace with an older file: older content and an older modification
	// time, as cp -p, rsync -a, an unpacked archive or an older image do.
	writeOverlayFile(t, path, "older-content{}")
	old := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	// The overlay caches what it resolved; a content reload is what notices.
	ofs.InvalidateAll()

	rec := get("GET", etagFile, "If-None-Match", oldTag, "If-Modified-Since", oldDate)
	if rec.Code != 200 || rec.Body.String() != "older-content{}" {
		t.Fatalf("replaced by an older file: %d %q; want 200 %q", rec.Code, rec.Body.String(), "older-content{}")
	}
	if tag := rec.Header().Get("ETag"); tag == "" || tag == oldTag {
		t.Fatalf("replaced answer ETag %q; want a tag of the new content", tag)
	}

	// Control: the file that did not change still answers 304 to both headers.
	again := get("GET", etagFile)
	tag := again.Header().Get("ETag")
	rec = get("GET", etagFile, "If-None-Match", tag, "If-Modified-Since", again.Header().Get("Last-Modified"))
	if rec.Code != 304 || rec.Header().Get("ETag") != tag || rec.Header().Get("Last-Modified") != "" {
		t.Fatalf("unchanged file: %d, ETag %q, Last-Modified %q; want 304, %q, no date", rec.Code, rec.Header().Get("ETag"), rec.Header().Get("Last-Modified"), tag)
	}
}

// TestStatic_ReplacementWithAnotherSizeIsHashedAgain: the disk cache compares
// the modification time and the size, so a replacement with another size is
// hashed again even at the same modification time (#495).
func TestStatic_ReplacementWithAnotherSizeIsHashedAgain(t *testing.T) {
	get, dir, ofs := overlayDir(t, "AAAA")
	path := filepath.Join(dir, etagFile)
	stamp := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	ofs.InvalidateAll()
	first := get("GET", etagFile)
	oldTag, oldDate := first.Header().Get("ETag"), first.Header().Get("Last-Modified")

	writeOverlayFile(t, path, "BBBBBB") // same modification time, another size
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	ofs.InvalidateAll()
	rec := get("GET", etagFile, "If-None-Match", oldTag, "If-Modified-Since", oldDate)
	if rec.Code != 200 || rec.Body.String() != "BBBBBB" || rec.Header().Get("ETag") == oldTag {
		t.Fatalf("same time, another size: %d %q, ETag %q; want 200 %q and a new tag", rec.Code, rec.Body.String(), rec.Header().Get("ETag"), "BBBBBB")
	}
}

// TestStatic_ReplacementWithAnotherModificationTimeIsHashedAgain: the cache
// compares the full modification time, not the second the Last-Modified header
// shows, so a replacement one nanosecond later at the same size is hashed
// again (#495).
func TestStatic_ReplacementWithAnotherModificationTimeIsHashedAgain(t *testing.T) {
	get, dir, ofs := overlayDir(t, "AAAA")
	path := filepath.Join(dir, etagFile)
	stamp := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	ofs.InvalidateAll()
	first := get("GET", etagFile)
	oldTag, oldDate := first.Header().Get("ETag"), first.Header().Get("Last-Modified")

	writeOverlayFile(t, path, "BBBB") // same size, one nanosecond later
	later := stamp.Add(time.Nanosecond)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	ofs.InvalidateAll()
	rec := get("GET", etagFile, "If-None-Match", oldTag, "If-Modified-Since", oldDate)
	if rec.Code != 200 || rec.Body.String() != "BBBB" || rec.Header().Get("ETag") == oldTag {
		t.Fatalf("same size, another modification time: %d %q, ETag %q; want 200 %q and a new tag", rec.Code, rec.Body.String(), rec.Header().Get("ETag"), "BBBB")
	}
}

// TestStatic_IMSOnlyRequestGetsTheFile: a request that carries only
// If-Modified-Since, with no If-None-Match, is answered with the file itself,
// even at a date at or after the file's modification time, and the answer
// carries the ETag so the client asks by ETag thereafter (#495). The
// /.well-known/security.txt route is served by the same handler and behaves
// the same.
func TestStatic_IMSOnlyRequestGetsTheFile(t *testing.T) {
	get, dir, ofs := overlayDir(t, "")
	writeOverlayFile(t, filepath.Join(dir, etagFile), "current{}")
	writeOverlayFile(t, filepath.Join(dir, "static/security.txt"), "Contact: mailto:sec@example.com\n")
	ofs.InvalidateAll()
	const future = "Sat, 01 Jan 2050 00:00:00 GMT"
	for _, path := range []string{etagFile, ".well-known/security.txt"} {
		plain := get("GET", path)
		if plain.Code != 200 || plain.Body.Len() == 0 {
			t.Fatalf("%s: %d, %d bytes; want the file", path, plain.Code, plain.Body.Len())
		}
		rec := get("GET", path, "If-Modified-Since", future)
		if rec.Code != 200 || rec.Body.String() != plain.Body.String() || rec.Header().Get("ETag") == "" {
			t.Fatalf("%s with a future If-Modified-Since: %d, %d bytes, ETag %q; want the file and its ETag", path, rec.Code, rec.Body.Len(), rec.Header().Get("ETag"))
		}
	}
}
