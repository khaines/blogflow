package overlayfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
)

// writeWorktree creates a content worktree with a single post holding body.
func writeWorktree(t *testing.T, root, body string) {
	t.Helper()
	dir := filepath.Join(root, "posts")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", dir, err)
	}
	path := filepath.Join(dir, "hello.md")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil { //nolint:gosec // G306: test fixture
		t.Fatalf("write %q: %v", path, err)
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

func readOverlay(t *testing.T, ofs *OverlayFS, name string) string {
	t.Helper()
	data, err := fs.ReadFile(ofs, name)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", name, err)
	}
	return string(data)
}

// Issue #319: NewFromPaths resolves the content symlink once. A git-sync swap
// leaves the layer pinned to the startup worktree until the layer is relinked.
func TestRelinkLayer_FollowsSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	v2 := filepath.Join(dir, "worktree-v2")
	writeWorktree(t, v1, "body-v1")
	writeWorktree(t, v2, "body-v2")

	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	defaults := fstest.MapFS{"posts/defaults-only.md": {Data: []byte("embedded")}}
	ofs, err := NewFromPaths("", link, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	if got := readOverlay(t, ofs, "posts/hello.md"); got != "body-v1" {
		t.Fatalf("before swap: got %q, want %q", got, "body-v1")
	}

	swapSymlink(t, link, v2)

	// The layer is still pinned to the worktree resolved at startup — this is
	// exactly the bug RelinkLayer exists to fix.
	if got := readOverlay(t, ofs, "posts/hello.md"); got != "body-v1" {
		t.Fatalf("after swap before relink: got %q, want the still-pinned %q", got, "body-v1")
	}

	if err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer(content): %v", err)
	}

	if got := readOverlay(t, ofs, "posts/hello.md"); got != "body-v2" {
		t.Fatalf("after relink: got %q, want %q", got, "body-v2")
	}

	// Lower-layer fallthrough still works after the swap.
	if got := readOverlay(t, ofs, "posts/defaults-only.md"); got != "embedded" {
		t.Fatalf("defaults fallthrough after relink: got %q, want %q", got, "embedded")
	}
}

// Relinking must also drop negative-cache entries produced against the old
// worktree, or a file created by the new worktree would stay shadowed by the
// lower layer it used to fall through to.
func TestRelinkLayer_InvalidatesNegativeCache(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	v2 := filepath.Join(dir, "worktree-v2")
	writeWorktree(t, v1, "body-v1")
	writeWorktree(t, v2, "body-v2")

	// posts/shadowed.md exists only in the defaults layer for v1, and only in
	// the worktree for v2.
	defaults := fstest.MapFS{"posts/shadowed.md": {Data: []byte("from-defaults")}}
	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	ofs, err := NewFromPaths("", link, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	// Reading it warms a negative entry: "content layer has no posts/shadowed.md".
	if got := readOverlay(t, ofs, "posts/shadowed.md"); got != "from-defaults" {
		t.Fatalf("before swap: got %q, want %q", got, "from-defaults")
	}

	if err := os.WriteFile(filepath.Join(v2, "posts", "shadowed.md"), []byte("from-v2"), 0o600); err != nil { //nolint:gosec // G306: test fixture
		t.Fatalf("write v2 shadowed: %v", err)
	}
	swapSymlink(t, link, v2)

	if err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer(content): %v", err)
	}

	if got := readOverlay(t, ofs, "posts/shadowed.md"); got != "from-v2" {
		t.Fatalf("after relink: got %q, want %q", got, "from-v2")
	}
}

// A swap observed halfway through (link missing, or target not yet populated)
// must fail the relink and leave the previous worktree serving.
func TestRelinkLayer_UnresolvablePathKeepsPreviousLayer(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	writeWorktree(t, v1, "body-v1")
	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	ofs, err := NewFromPaths("", link, "", fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	// Replace the link with one that points nowhere.
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), link); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}

	if err := ofs.RelinkLayer("content"); err == nil {
		t.Fatal("RelinkLayer on a dangling link returned nil, want error")
	}

	if got := readOverlay(t, ofs, "posts/hello.md"); got != "body-v1" {
		t.Fatalf("after failed relink: got %q, want the previous %q", got, "body-v1")
	}
}

func TestRelinkLayer_UnknownOrNonDiskLayer(t *testing.T) {
	dir := t.TempDir()
	writeWorktree(t, dir, "body")
	defaults := fstest.MapFS{"posts/x.md": {Data: []byte("default")}}
	ofs, err := NewFromPaths("", dir, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	if err := ofs.RelinkLayer("missing"); !errors.Is(err, ErrLayerNotFound) {
		t.Errorf("RelinkLayer(missing) = %v, want ErrLayerNotFound", err)
	}
	if err := ofs.RelinkLayer("defaults"); err == nil {
		t.Error("RelinkLayer(defaults) = nil, want error for a non-disk layer")
	}
}

// Requests must keep working while the link is swapped and relinked.
func TestRelinkLayer_ConcurrentReadsDuringSwaps(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "worktree-v1")
	v2 := filepath.Join(dir, "worktree-v2")
	writeWorktree(t, v1, "body-v1")
	writeWorktree(t, v2, "body-v2")
	link := filepath.Join(dir, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	ofs, err := NewFromPaths("", link, "", fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	const swaps = 25
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, readErr := fs.ReadFile(ofs, "posts/hello.md")
				if readErr != nil {
					select {
					case errCh <- readErr:
					default:
					}
					return
				}
				if got := string(data); got != "body-v1" && got != "body-v2" {
					select {
					case errCh <- fmt.Errorf("read unexpected body %q during swap", got):
					default:
					}
					return
				}
			}
		}()
	}

	for i := 0; i < swaps; i++ {
		target := v1
		if i%2 == 0 {
			target = v2
		}
		swapSymlink(t, link, target)
		if err := ofs.RelinkLayer("content"); err != nil {
			t.Fatalf("RelinkLayer after swap %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)

	for readErr := range errCh {
		t.Fatalf("concurrent read failed during swap: %v", readErr)
	}
}
