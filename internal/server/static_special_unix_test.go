//go:build unix

package server

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// specialFixture writes a named pipe, a link to it, and a unix socket under
// static/, plus a public file for the baseline.
func specialFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "static")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.css"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := os.Symlink("pipe.css", filepath.Join(dir, "fifo-link.css")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// A short path: a unix socket path has a tight length limit.
	sockDir, err := os.MkdirTemp("", "bfs")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	unixListener, ok := listener.(*net.UnixListener)
	if ok {
		unixListener.SetUnlinkOnClose(false) // keep the socket file for the test
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Symlink(sockPath, filepath.Join(dir, "sock.css")); err != nil {
		t.Fatalf("symlink socket: %v", err)
	}
	writeOverlayFile(t, filepath.Join(dir, "main.css"), "body{}")
	return root
}

// serveWithin runs one request and fails the test if it outlives the deadline.
// Opening a named pipe without the stat refuses it would block forever here.
func serveWithin(t *testing.T, s *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		done <- rec
	}()
	select {
	case rec := <-done:
		return rec
	case <-time.After(5 * time.Second):
		t.Fatalf("%s %s did not answer within 5s: the request blocked on the special file", method, path)
		return nil
	}
}

// TestStaticSpecialFilesAreRefused: a named pipe, a link to one, and a socket are
// refused before the open, so they neither block nor answer differently from a
// missing file.
func TestStaticSpecialFilesAreRefused(t *testing.T) {
	root := specialFixture(t)
	ofs, err := overlayfs.NewFromPaths("", root, "", fstest.MapFS{})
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

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		missing := serveWithin(t, s, method, "/static/missing.css")
		if missing.Code != http.StatusNotFound {
			t.Fatalf("%s /static/missing.css = %d, want 404", method, missing.Code)
		}
		for _, path := range []string{"/static/pipe.css", "/static/fifo-link.css", "/static/sock.css"} {
			rec := serveWithin(t, s, method, path)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", method, path, rec.Code)
				continue
			}
			if rec.Body.String() != missing.Body.String() {
				t.Errorf("%s %s body = %q, want the missing-file body %q", method, path, rec.Body.String(), missing.Body.String())
			}
		}
		if code := serveWithin(t, s, method, "/static/main.css").Code; code != http.StatusOK {
			t.Errorf("%s /static/main.css = %d, want 200", method, code)
		}
	}
}

// TestStaticScan_SpecialFiles: the check reports a pipe and a refused link and
// finishes; it must never block on the pipe.
func TestStaticScan_SpecialFiles(t *testing.T) {
	content := t.TempDir()
	dir := filepath.Join(content, "static")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "a-pipe"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	writeOverlayFile(t, filepath.Join(content, ".env"), "SECRET")
	if err := os.Symlink("../.env", filepath.Join(dir, "zz.svg")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	log, fields := runStaticScan(t, "", content)
	if fields["refused"] != "2" {
		t.Fatalf("refused = %s, want 2 (log:\\n%s)", fields["refused"], log.String())
	}
}

// TestStaticSpecialFileInTheView: the view itself refuses a special file, so the
// homepage path is covered by the same check.
func TestStaticSpecialFileInTheView(t *testing.T) {
	root := specialFixture(t)
	ofs, err := overlayfs.NewFromPaths("", root, "", fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub(".")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	for _, name := range []string{"static/pipe.css", "static/fifo-link.css", "static/sock.css"} {
		done := make(chan error, 1)
		go func() {
			f, openErr := view.Open(name)
			if openErr == nil {
				_ = f.Close()
			}
			done <- openErr
		}()
		select {
		case openErr := <-done:
			if openErr == nil {
				t.Errorf("Open(%s) = nil error, want a refusal", name)
				continue
			}
			if !overlayfs.IsRefusal(openErr) {
				t.Errorf("Open(%s) = %v, want a refusal", name, openErr)
			}
			if strings.Contains(openErr.Error(), root) {
				t.Errorf("Open(%s) error carries the host path: %v", name, openErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Open(%s) blocked", name)
		}
	}
}
