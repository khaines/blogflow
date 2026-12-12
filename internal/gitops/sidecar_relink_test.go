package gitops

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// writeWorktree creates a content worktree holding one post with body.
func writeWorktree(t *testing.T, root, body string) {
	t.Helper()
	dir := filepath.Join(root, "posts")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.md"), []byte(body), 0o600); err != nil { //nolint:gosec // G306: test fixture
		t.Fatalf("write post: %v", err)
	}
}

// swapSymlink atomically repoints link at target, the way git-sync publishes a
// new worktree: create the link under a temporary name, then rename over it.
func swapSymlink(t *testing.T, link, target string) {
	t.Helper()
	tmp := link + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatalf("symlink %q -> %q: %v", tmp, target, err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatalf("rename %q -> %q: %v", tmp, link, err)
	}
}

// waitFor polls cond until it is true or the deadline expires.
func waitFor(t *testing.T, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// Issue #319: after a git-sync symlink swap the sidecar strategy must re-point
// the content layer at the new worktree before reloading, so the reload reads
// the new worktree instead of the one resolved at startup.
func TestSidecarStrategy_RelinkFollowsSymlinkSwap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	v2 := filepath.Join(dir, "worktree-v2")
	writeWorktree(t, v1, "body-v1")

	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	ofs, err := overlayfs.NewFromPaths("", link, "", fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	var (
		mu       sync.Mutex
		observed []string
		reloads  atomic.Int32
	)
	reloader := ContentReloader(func() error {
		data, readErr := fs.ReadFile(ofs, "posts/hello.md")
		if readErr != nil {
			return readErr
		}
		mu.Lock()
		observed = append(observed, string(data))
		mu.Unlock()
		reloads.Add(1)
		return nil
	})

	s := NewSidecarStrategy(reloader, sidecarTestLogger())
	s.SetDir(dir)
	s.SetRelinker(func() error { return ofs.RelinkLayer("content") })
	s.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if startErr := s.Start(ctx); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	// Let the watcher settle, then publish a new worktree and point the link at
	// it — the order git-sync uses, and the one fsnotify reports.
	time.Sleep(100 * time.Millisecond)
	writeWorktree(t, v2, "body-v2")
	swapSymlink(t, link, v2)

	if !waitFor(t, func() bool { return reloads.Load() >= 1 }) {
		t.Fatal("reloader was never called after the symlink swap")
	}

	if got, readErr := fs.ReadFile(ofs, "posts/hello.md"); readErr != nil {
		t.Fatalf("ReadFile after swap: %v", readErr)
	} else if string(got) != "body-v2" {
		t.Fatalf("overlay serves %q after swap, want %q", got, "body-v2")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observed) == 0 || observed[len(observed)-1] != "body-v2" {
		t.Fatalf("reload observed %v, want the last reload to read %q", observed, "body-v2")
	}
}

// A relink that cannot resolve the swapped link must not publish content from
// the worktree git-sync is replacing: the reload is skipped and the previous
// layer keeps serving.
func TestSidecarStrategy_RelinkerFailureSkipsReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	v2 := filepath.Join(dir, "worktree-v2")
	writeWorktree(t, v1, "body-v1")
	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	ofs, err := overlayfs.NewFromPaths("", link, "", fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	var reloads atomic.Int32
	relinkCalls := atomic.Int32{}

	s := NewSidecarStrategy(func() error {
		reloads.Add(1)
		return nil
	}, sidecarTestLogger())
	s.SetDir(dir)
	s.SetRelinker(func() error {
		relinkCalls.Add(1)
		return errors.New("link unresolved")
	})
	s.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if startErr := s.Start(ctx); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	writeWorktree(t, v2, "body-v2")
	swapSymlink(t, link, v2)

	if !waitFor(t, func() bool { return relinkCalls.Load() >= 1 }) {
		t.Fatal("relinker was never called after the symlink swap")
	}
	if got := reloads.Load(); got != 0 {
		t.Errorf("reloader ran %d times after a failed relink, want 0", got)
	}
	if got, readErr := fs.ReadFile(ofs, "posts/hello.md"); readErr != nil {
		t.Fatalf("ReadFile: %v", readErr)
	} else if string(got) != "body-v1" {
		t.Errorf("overlay serves %q after failed relink, want %q", got, "body-v1")
	}
}

// A symlink content path must also put the link's own directory under watch,
// because the swap events land there, not in the worktree the link resolves to.
func TestSidecarStrategy_WatchesLinkParentWhenDirIsSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	v2 := filepath.Join(dir, "worktree-v2")
	writeWorktree(t, v1, "body-v1")
	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	var reloads atomic.Int32
	s := NewSidecarStrategy(func() error {
		reloads.Add(1)
		return nil
	}, sidecarTestLogger())
	// Watch the link itself, the shape a git-sync deployment uses.
	s.SetDir(link)
	s.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	writeWorktree(t, v2, "body-v2")
	swapSymlink(t, link, v2)

	if !waitFor(t, func() bool { return reloads.Load() >= 1 }) {
		t.Fatal("swap of a symlinked content dir was not detected")
	}
}

func TestWatchRoots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	worktree := filepath.Join(dir, "worktree")
	if err := os.Mkdir(worktree, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	link := filepath.Join(dir, "current")
	if err := os.Symlink(worktree, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	t.Run("plain directory", func(t *testing.T) {
		t.Parallel()
		got := watchRoots(worktree)
		if len(got) != 1 || got[0] != worktree {
			t.Errorf("watchRoots(%q) = %v, want [%q]", worktree, got, worktree)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		got := watchRoots(link)
		if len(got) != 2 || got[0] != link || got[1] != dir {
			t.Errorf("watchRoots(%q) = %v, want [%q %q]", link, got, link, dir)
		}
	})

	t.Run("missing path", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(dir, "nope")
		got := watchRoots(missing)
		if len(got) != 1 || got[0] != missing {
			t.Errorf("watchRoots(%q) = %v, want [%q]", missing, got, missing)
		}
	})
}
