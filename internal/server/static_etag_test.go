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

// TestStatic_DiskCopyHasNoEmbeddedTag: a copy in a directory answers without the
// embedded file's tag, and the tag is back when the copy is gone.
func TestStatic_DiskCopyHasNoEmbeddedTag(t *testing.T) {
	const file = "static/css/main.css"
	content, theme := t.TempDir(), t.TempDir()
	ofs, err := overlayfs.NewFromPaths(theme, content, "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	get := etagServer(t, ofs)
	for _, dir := range []string{theme, content} {
		tag := get("GET", file).Header().Get("ETag")
		writeOverlayFile(t, filepath.Join(dir, file), "copy{}")
		ofs.InvalidateAll() // what a content reload does
		rec := get("GET", file, "If-None-Match", tag)
		modified := rec.Header().Get("Last-Modified")
		if rec.Code != 200 || rec.Body.String() != "copy{}" || rec.Header().Get("ETag") != "" || modified == "" {
			t.Fatalf("copy: %d %q, ETag %q, Last-Modified %q; want the copy, a date and no ETag", rec.Code, rec.Body.String(), rec.Header().Get("ETag"), modified)
		}
		if err := os.Remove(filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
		ofs.InvalidateAll()
		if rec := get("GET", file, "If-Modified-Since", modified); rec.Code != 200 || rec.Header().Get("ETag") != tag || tag == "" {
			t.Fatalf("copy removed: %d, ETag %q; want 200, %q", rec.Code, rec.Header().Get("ETag"), tag)
		}
	}
}
