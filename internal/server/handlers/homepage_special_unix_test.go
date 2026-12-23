//go:build unix

package handlers_test

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// TestHomeHandler_StaticHomepageIsAPipe: the homepage path is a named pipe. The
// view refuses it before opening, so "/" shows the post list instead of blocking.
func TestHomeHandler_StaticHomepageIsAPipe(t *testing.T) {
	captureDefaultLog(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	pipe := filepath.Join(root, "docs/home.html")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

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
	cfg := deps.LoadConfig()
	cfgCopy := *cfg
	cfgCopy.Site.Homepage = "static:docs/home.html"
	deps.SetConfig(&cfgCopy)

	done := make(chan string, 1)
	go func() {
		rec := serveHome(t, deps)
		done <- rec.Body.String()
	}()
	select {
	case body := <-done:
		if !strings.Contains(body, "posts=") {
			t.Fatalf("GET / = %q, want the post list", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("GET / blocked on the named pipe")
	}
}
