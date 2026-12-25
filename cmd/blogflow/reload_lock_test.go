package main

import (
	"context"
	"io/fs"
	"log/slog"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
)

// errScanPanic is what a scan of this fixture panics with.
var errScanPanic = &scanPanicError{}

type scanPanicError struct{}

func (*scanPanicError) Error() string { return "scan panicked" }

// reloadFS is the content filesystem: the disk can be swapped while a reload is
// in flight, and every reload that gets past the lock reports itself by
// invalidating the cache.
type reloadFS struct {
	disk    atomic.Pointer[fstest.MapFS]
	entered chan struct{} // one value per reload that got past the lock
	panicOn atomic.Bool
}

func newReloadFS(disk fstest.MapFS) *reloadFS {
	f := &reloadFS{entered: make(chan struct{}, 8)}
	f.disk.Store(&disk)

	return f
}

func (f *reloadFS) set(disk fstest.MapFS) { f.disk.Store(&disk) }

func (f *reloadFS) InvalidateAll() { f.entered <- struct{}{} }

func (f *reloadFS) Open(name string) (fs.File, error) {
	if f.panicOn.CompareAndSwap(true, false) {
		panic(errScanPanic)
	}

	return (*f.disk.Load()).Open(name)
}

// holdFirst holds the first reload that reaches a named log line: here the
// moment between its scan and its publish.
type holdFirst struct {
	slog.Handler

	hook             string
	taken            atomic.Bool
	holding, release chan struct{}
}

func (h *holdFirst) Enabled(context.Context, slog.Level) bool { return true }

func (h *holdFirst) Handle(_ context.Context, r slog.Record) error {
	if h.hook != "" && strings.HasPrefix(r.Message, h.hook) && h.taken.CompareAndSwap(false, true) {
		close(h.holding)
		<-h.release
	}

	return nil
}

func (h *holdFirst) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *holdFirst) WithGroup(string) slog.Handler      { return h }

// reloadWaitsForLock reports whether a goroutine is parked on a mutex inside the
// reloader, the way Go's own tests detect a blocked goroutine.
func reloadWaitsForLock() bool {
	buf := make([]byte, 1<<20)
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		header, frames, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "[sync.Mutex.Lock") && strings.Contains(frames, "newContentReloader") {
			return true
		}
	}

	return false
}

// reloadTest builds one reloader over the given filesystem, with search enabled
// in the file and off in the router, so each reload reaches the WARN before its
// publish.
func reloadTest(t *testing.T, fsys fs.FS, logger *slog.Logger) (func() error, *handlers.Deps) {
	t.Helper()

	cfgFS := fstest.MapFS{"site.yaml": &fstest.MapFile{
		Data: []byte("site:\n  title: T\n  base_url: http://localhost\nsearch:\n  enabled: true\n"),
	}}
	loader := config.NewLoader(cfgFS)
	if _, err := loader.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	deps := handlers.NewDeps(loader.Get(), nil, nil)
	deps.SetSearchEnabled(false)
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, slog.Default())

	return newContentReloader(scanner, fsys, deps, nil, loader, nil, logger), deps
}

// postsDisk is one disk state: post "a" with a title, and "removed" on request.
func postsDisk(title string, withRemoved bool) fstest.MapFS {
	disk := fstest.MapFS{"posts/a.md": &fstest.MapFile{
		Data: []byte("---\ntitle: " + title + "\ndate: 2024-01-01T00:00:00Z\n---\nbody\n"),
	}}
	if withRemoved {
		disk["posts/removed.md"] = &fstest.MapFile{
			Data: []byte("---\ntitle: Removed\ndate: 2024-01-02T00:00:00Z\n---\ntaken down\n"),
		}
	}

	return disk
}

// The reload that starts last is the one published: a scan that read older content
// cannot replace newer content published while it was running. #317
func TestContentReloaderPublishesInScanOrder(t *testing.T) {
	hook := &holdFirst{hook: "search.enabled change ignored", holding: make(chan struct{}), release: make(chan struct{})}
	disk := newReloadFS(postsDisk("old", true))
	reload, deps := reloadTest(t, disk, slog.New(hook))

	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- reload() }()
	select {
	case <-hook.holding: // the first scan is done and nothing is published yet
	case <-time.After(10 * time.Second):
		t.Fatal("the first reload never reached the point before its publish")
	}
	<-disk.entered

	disk.set(postsDisk("new", false)) // the newer content, which lacks a post
	go func() { second <- reload() }()

	// The second reload can only finish, or wait for the first.
	secondRan, done := false, time.Now().Add(10*time.Second)
	for !secondRan {
		select {
		case err := <-second:
			secondRan = true
			if err != nil {
				t.Fatalf("the second reload failed: %v", err)
			}
		default:
		}
		if secondRan || reloadWaitsForLock() {
			break
		}
		if time.Now().After(done) {
			t.Fatal("the second reload neither finished nor waited for the first")
		}
		runtime.Gosched()
	}
	if got := len(disk.entered); got != 0 {
		t.Error("the second reload entered before the first published")
	}

	close(hook.release)
	if err := <-first; err != nil {
		t.Fatalf("the first reload failed: %v", err)
	}
	if !secondRan {
		if err := <-second; err != nil {
			t.Fatalf("the second reload failed: %v", err)
		}
	}

	idx := deps.LoadIndex()
	if post := idx.BySlug["a"]; post == nil || post.Title != "new" {
		t.Errorf("the published post is %v, want the newer scan's", post)
	}
	if _, ok := idx.BySlug["removed"]; ok {
		t.Error("a removed post is still published")
	}
}

// A panic inside a reload must not leave the reload path locked. #317
func TestContentReloaderReleasesTheLockAfterAPanic(t *testing.T) {
	disk := newReloadFS(postsDisk("a", false))
	disk.panicOn.Store(true)
	reload, _ := reloadTest(t, disk, slog.New(slog.DiscardHandler))

	recovered := func() (rec any) {
		defer func() { rec = recover() }()
		_ = reload()
		return nil
	}()
	if recovered != any(errScanPanic) {
		t.Fatalf("recovered %v, want the scan's own panic", recovered)
	}

	done := make(chan error, 1)
	go func() { done <- reload() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reload after a panic: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the path stayed locked after a panicking scan")
	}
}
