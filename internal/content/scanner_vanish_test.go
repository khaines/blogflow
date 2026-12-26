package content

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// hookFS runs before ahead of every operation on the wrapped filesystem. The
// hook can change the tree, or return the error the operation then fails with.
type hookFS struct {
	inner  fs.FS
	before func(op, name string) error
}

func (h hookFS) Open(name string) (fs.File, error) {
	if err := h.before("open", name); err != nil {
		return nil, err
	}
	return h.inner.Open(name)
}

func (h hookFS) Stat(name string) (fs.FileInfo, error) {
	if err := h.before("stat", name); err != nil {
		return nil, err
	}
	return fs.Stat(h.inner, name)
}

func (h hookFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := h.before("readdir", name); err != nil {
		return nil, err
	}
	return fs.ReadDir(h.inner, name)
}

// at returns a hook that acts at the nth call of op on name.
func at(op, name string, nth int, act func() error) func(string, string) error {
	seen := 0
	return func(gotOp, gotName string) error {
		if gotOp != op || gotName != name {
			return nil
		}
		if seen++; seen != nth {
			return nil
		}
		return act()
	}
}

// statFailsThenGone fails the first stat of a root with another error than "not
// found", and removes the root before the stat of its walk.
func statFailsThenGone(dir, root string) func(string, string) error {
	first := at("stat", root, 1, func() error { return fs.ErrPermission })
	walk := at("stat", root, 2, func() error { return os.RemoveAll(filepath.Join(dir, root)) })
	return func(op, name string) error { return errors.Join(first(op, name), walk(op, name)) }
}

// diskContent writes the files into a directory layer over the real defaults.
func diskContent(t *testing.T, files ...string) (string, fs.FS) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "content")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(mkPost(f, "", "2026-01-02", nil, false, "Body.\n")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	overlay, err := overlayfs.NewFromPaths("", dir, "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	return dir, overlay
}

func publishedPaths(idx *Index) string {
	var paths []string
	for _, p := range append(append([]*Post{}, idx.Posts...), idx.Pages...) {
		paths = append(paths, p.Path)
	}
	sort.Strings(paths)
	return strings.Join(paths, " ")
}

const disappeared = ": a file or directory disappeared during the scan; if this error comes back, check the content volume: "

func TestScan_ContentDisappearsDuringScan(t *testing.T) {
	remove := func(p string) func() error { return func() error { return os.RemoveAll(p) } }
	tests := []struct {
		name string
		hook func(dir string) func(string, string) error
		want string
	}{
		{"subdirectory ReadDir reports not found", func(string) func(string, string) error {
			return at("readdir", "posts/sub", 1, func() error { return fmt.Errorf("injected: %w", fs.ErrNotExist) })
		}, "scanning posts" + disappeared + "injected: file does not exist"},
		{"root removed after its stat", func(dir string) func(string, string) error {
			return at("readdir", "posts", 1, remove(dir+"/posts"))
		}, "scanning posts" + disappeared + "readdir posts: file does not exist"},
		{"listed file removed", func(dir string) func(string, string) error {
			return at("open", "posts/a.md", 1, remove(dir+"/posts/a.md"))
		}, "scanning posts" + disappeared + "open posts/a.md: file does not exist"},
		{"listed page removed", func(dir string) func(string, string) error {
			return at("open", "pages/p.md", 1, remove(dir+"/pages/p.md"))
		}, "scanning pages" + disappeared + "open pages/p.md: file does not exist"},
		// The second stat of a root is the one its walk makes.
		{"posts root removed before its walk", func(dir string) func(string, string) error {
			return at("stat", "posts", 2, remove(dir+"/posts"))
		}, "scanning posts" + disappeared + "stat posts: file does not exist"},
		{"root not seen at first, gone during its walk", func(string) func(string, string) error {
			gone := func() error { return fmt.Errorf("injected: %w", fs.ErrNotExist) }
			first, walk := at("stat", "posts", 1, gone), at("readdir", "posts", 1, gone)
			return func(op, name string) error { return errors.Join(first(op, name), walk(op, name)) }
		}, "scanning posts" + disappeared + "injected: file does not exist"},
		{"pages removed during the posts walk", func(dir string) func(string, string) error {
			return at("open", "posts/a.md", 1, remove(dir+"/pages"))
		}, "scanning pages" + disappeared + "stat pages: file does not exist"},
		{"posts not readable at first, then gone", func(dir string) func(string, string) error {
			return statFailsThenGone(dir, "posts")
		}, "scanning posts" + disappeared + "stat posts: file does not exist"},
		{"pages not readable at first, then gone", func(dir string) func(string, string) error {
			return statFailsThenGone(dir, "pages")
		}, "scanning pages" + disappeared + "stat pages: file does not exist"},
		{"content directory moved between posts and pages", func(dir string) func(string, string) error {
			return at("stat", "pages", 2, func() error { return os.Rename(dir, dir+".gone") })
		}, "scanning pages" + disappeared + "stat pages: file does not exist"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, overlay := diskContent(t, "posts/a.md", "posts/sub/b.md", "pages/p.md")
			idx, err := newTestScanner().Scan(hookFS{overlay, tc.hook(dir)})
			if idx != nil {
				t.Errorf("published %q", publishedPaths(idx))
			}
			if !errors.Is(err, fs.ErrNotExist) || err.Error() != tc.want {
				t.Errorf("error = %v\nwant   %s", err, tc.want)
			}
		})
	}
}

func TestScan_BestEffortRecordsWhatDisappeared(t *testing.T) {
	dir, overlay := diskContent(t, "posts/a.md", "posts/sub/b.md", "posts/z.md")
	removeFile := at("open", "posts/a.md", 1, func() error { return os.Remove(dir + "/posts/a.md") })
	removeDir := at("readdir", "posts/sub", 1, func() error { return os.RemoveAll(dir + "/posts/sub") })
	hook := func(op, name string) error { return errors.Join(removeFile(op, name), removeDir(op, name)) }

	idx, err := newTestScanner().Scan(hookFS{overlay, hook}, WithBestEffort())
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := publishedPaths(idx); got != "posts/z.md" {
		t.Errorf("published %q, want the later sibling", got)
	}
	want := []string{
		"scanning posts" + disappeared + "open posts/a.md: file does not exist",
		"scanning posts" + disappeared + "readdir posts/sub: file does not exist",
	}
	if got := fmt.Sprint(idx.Errors()); got != fmt.Sprint(want) {
		t.Errorf("errors = %s\nwant     %s", got, want)
	}
	if got := skipGauge(skipReasonRead); got != 1 {
		t.Errorf("read gauge = %v, want 1", got)
	}
}

// What a site may hold today without failing to start.
func TestScan_StillSucceeds(t *testing.T) {
	post := &fstest.MapFile{Data: []byte(mkPost("A", "", "2026-01-02", nil, false, "a\n"))}
	onDisk := func(files ...string) func(*testing.T) fs.FS {
		return func(t *testing.T) fs.FS { _, overlay := diskContent(t, files...); return overlay }
	}
	tests := []struct {
		name            string
		content         func(t *testing.T) fs.FS
		want, readSkips string
	}{
		{"never had pages", onDisk("posts/a.md"), "posts/a.md", ""},
		{"never had posts", onDisk("pages/p.md"), "pages/p.md", ""},
		{"neither", onDisk("other.txt"), "", ""},
		{"a link that leads nowhere", func(t *testing.T) fs.FS {
			dir, overlay := diskContent(t, "posts/a.md")
			if err := os.Symlink("nowhere.md", dir+"/posts/link.md"); err != nil {
				t.Fatal(err)
			}
			return overlay
		}, "posts/a.md", "posts/link.md"},
		{"an error other than not found", func(*testing.T) fs.FS {
			fail := func() error { return errors.New("file changed while it was being opened") }
			return hookFS{fstest.MapFS{"posts/a.md": post, "posts/link.md": post}, at("open", "posts/link.md", 1, fail)}
		}, "posts/a.md", "posts/link.md"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(tc.content(t))
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			if got := publishedPaths(idx); got != tc.want {
				t.Errorf("published %q, want %q", got, tc.want)
			}
			skips := strings.Count(buf.String(), `msg="skipping file"`)
			if tc.readSkips == "" && skips != 0 ||
				tc.readSkips != "" && (skips != 1 || !strings.Contains(buf.String(), "reason=read path="+tc.readSkips)) {
				t.Errorf("skips = %d, want only %q; log:\n%s", skips, tc.readSkips, buf.String())
			}
		})
	}
}
