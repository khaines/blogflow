package overlayfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// newReservedContentLayer builds a content directory that looks like a content
// repo whose re-clone scaffolding is present: a parked previous checkout and an
// incomplete staging clone, both in the reserved namespace, plus a symlink that
// points into the parked checkout.
func newReservedContentLayer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dirs := []string{
		".git",
		"posts",
		"static",
		ReservedPrefix + "old-abc123/posts",
		ReservedPrefix + "reclone-xyz789/posts",
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o750 /* test fixture */); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		".git/config":   "url = https://u:" + "SECRET" + "@host/r.git\n",
		"posts/kept.md": "# Kept\n",
		"static/ok.css": "body{}",
		ReservedPrefix + "old-abc123/posts/removed.md":   "# Removed upstream\n",
		ReservedPrefix + "reclone-xyz789/posts/draft.md": "# Draft\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600 /* test fixture */); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../"+ReservedPrefix+"old-abc123/posts/removed.md", filepath.Join(root, "static", "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../"+ReservedPrefix+"old-abc123", filepath.Join(root, "static", "old")); err != nil {
		t.Fatal(err)
	}
	return root
}

// The reserved namespace is refused by name at every entry point, on any layer.
func TestReservedNamespaceRefusedByName(t *testing.T) {
	content := newReservedContentLayer(t)

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	denied := []string{
		ReservedPrefix + "old-abc123",
		ReservedPrefix + "old-abc123/posts/removed.md",
		ReservedPrefix + "reclone-xyz789/posts/draft.md",
		strings.ToUpper(ReservedPrefix) + "OLD-abc123/posts/removed.md", // case-insensitive
	}

	for _, name := range denied {
		if _, err := ofs.Open(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Open(%q) = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.ReadFile(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ReadFile(%q) = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.Stat(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Stat(%q) = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.ReadDir(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ReadDir(%q) = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.Resolve(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Resolve(%q) = %v, want fs.ErrPermission", name, err)
		}
	}

	// The ordinary content is unaffected.
	if data, err := fs.ReadFile(ofs, "posts/kept.md"); err != nil || string(data) != "# Kept\n" {
		t.Fatalf("ReadFile(posts/kept.md) = %q, %v", data, err)
	}
}

// A symlink that points into the reserved namespace is refused, both as a file
// symlink and through a symlinked intermediate directory.
func TestReservedNamespaceSymlinksRefused(t *testing.T) {
	content := newReservedContentLayer(t)

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	for _, name := range []string{
		"static/leak.txt",
		"static/old/posts/removed.md",
	} {
		if _, err := ofs.Open(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Open(%q) = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.ReadFile(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ReadFile(%q) = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.Stat(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Stat(%q) = %v, want fs.ErrPermission", name, err)
		}
	}
	if _, err := ofs.ReadDir("static/old"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("ReadDir(static/old) = %v, want fs.ErrPermission", err)
	}
}

// The reserved namespace is hidden from the merged listing and from the
// directory handle http.FileServerFS lists through.
func TestReservedNamespaceHiddenFromListings(t *testing.T) {
	content := newReservedContentLayer(t)

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	entries, err := ofs.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	for _, e := range entries {
		if isDeniedName(e.Name()) {
			t.Errorf("ReadDir(.) advertised %q", e.Name())
		}
	}
	if len(entries) != 2 { // posts, static
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("ReadDir(.) = %v, want [posts static]", names)
	}

	// The handle Open(".") returns is what http.FileServerFS lists.
	f, err := ofs.Open(".")
	if err != nil {
		t.Fatalf("Open(.): %v", err)
	}
	defer func() { _ = f.Close() }()
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		t.Fatal("Open(.) does not return a ReadDirFile")
	}
	handleEntries, err := d.ReadDir(-1)
	if err != nil {
		t.Fatalf("handle ReadDir: %v", err)
	}
	for _, e := range handleEntries {
		if isDeniedName(e.Name()) {
			t.Errorf("directory handle advertised %q", e.Name())
		}
	}
}

// The reserved namespace is refused by name at every entry point, on non-disk
// layers too: the policy does not depend on which filesystem backs the layer or
// on the path resolving to anything (the symlink checks are skipped for a MapFS
// layer).
func TestReservedNamespaceRefusedOnMapLayer(t *testing.T) {
	layer := fstest.MapFS{
		ReservedPrefix + "old-abc123/posts/removed.md": &fstest.MapFile{Data: []byte("# Removed\n")},
		"posts/kept.md": &fstest.MapFile{Data: []byte("# Kept\n")},
	}
	ofs := NewOverlayFS(layer)

	names := []string{
		ReservedPrefix + "old-abc123/posts/removed.md", // exists in the layer
		ReservedPrefix + "old-abc123/posts/absent.md",  // does not exist
		ReservedPrefix + "old-abc123",
	}
	for _, name := range names {
		if _, err := ofs.Open(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Open(%q) on a MapFS layer = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.ReadFile(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ReadFile(%q) on a MapFS layer = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.Stat(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Stat(%q) on a MapFS layer = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.ReadDir(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ReadDir(%q) on a MapFS layer = %v, want fs.ErrPermission", name, err)
		}
		if _, err := ofs.Resolve(name); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Resolve(%q) on a MapFS layer = %v, want fs.ErrPermission", name, err)
		}
	}

	entries, err := ofs.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	for _, e := range entries {
		if isDeniedName(e.Name()) {
			t.Errorf("ReadDir(.) advertised %q from a MapFS layer", e.Name())
		}
	}
}

// The symlink-containment check refuses a reserved path by name alone, whether
// or not the path exists on disk, so a request cannot probe for the scaffolding.
func TestCheckSymlinkSafeRefusesReservedName(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ReservedPrefix+"old-abc123", "posts"), 0o750 /* test fixture */); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		ReservedPrefix + "old-abc123/posts/removed.md", // absent
		ReservedPrefix + "old-abc123/posts",            // present
	} {
		err := checkSymlinkSafe(root, name)
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("checkSymlinkSafe(%q) = %v, want fs.ErrPermission", name, err)
		}
	}
	if err := checkSymlinkSafe(root, "posts/kept.md"); err != nil {
		t.Errorf("checkSymlinkSafe(posts/kept.md) = %v, want nil", err)
	}
}

func TestIsDeniedName(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		".git":                      true,
		".GIT":                      true,
		ReservedPrefix + "old-x":    true,
		".BLOGFLOW-OLD-x":           true,
		".blogflow":                 false, // shorter than the reserved prefix
		".blogflowx":                false, // not the reserved prefix
		"posts":                     false,
		".gitkeep":                  false,
		"blogflow-old":              false,
		"static/.blogflow-x/config": false, // component check is per element
	} {
		if got := isDeniedName(name); got != want {
			t.Errorf("isDeniedName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestHasDeniedComponentReserved(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		ReservedPrefix + "old-x":                    true,
		"static/" + ReservedPrefix + "old-x/config": true,
		"static/ok.css":                             false,
		strings.ToUpper(ReservedPrefix) + "old-x/a": true,
	} {
		if got := hasDeniedComponent(name); got != want {
			t.Errorf("hasDeniedComponent(%q) = %v, want %v", name, got, want)
		}
	}
}
