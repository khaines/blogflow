package overlayfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// openRoot opens dir as an *os.Root, the confinement primitive every disk
// layer is built on.
func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("os.OpenRoot(%q): %v", dir, err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// writeLayerFile creates a file (and parents) under dir.
func writeLayerFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600 /* test fixture */); err != nil {
		t.Fatalf("write %q: %v", full, err)
	}
}

// linkLayer creates a symlink at dir/rel pointing at target.
func linkLayer(t *testing.T, dir, rel, target string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(full), err)
	}
	if err := os.Symlink(target, full); err != nil {
		t.Fatalf("symlink %q -> %q: %v", full, target, err)
	}
}

// escapeFixture builds a layer root with every shape of symlink the resolver
// has to handle, plus a directory outside the root holding a secret.
func escapeFixture(t *testing.T) (layerDir, outsideDir string) {
	t.Helper()
	layerDir = t.TempDir()
	outsideDir = t.TempDir()

	writeLayerFile(t, outsideDir, "secret.txt", "TOP-SECRET")
	writeLayerFile(t, layerDir, "a.txt", "a")
	writeLayerFile(t, layerDir, "sub/b.txt", "b")
	writeLayerFile(t, layerDir, "sub/inner/c.txt", "c")

	linkLayer(t, layerDir, "alias.txt", "a.txt")
	linkLayer(t, layerDir, "sublink", "sub")
	linkLayer(t, layerDir, "sub/rel.txt", "inner/c.txt")
	linkLayer(t, layerDir, "out", outsideDir)
	linkLayer(t, layerDir, "abs", filepath.Join(outsideDir, "secret.txt"))
	linkLayer(t, layerDir, "upup", "../..")
	linkLayer(t, layerDir, "dangling", "missing")
	linkLayer(t, layerDir, "loop1", "loop2")
	linkLayer(t, layerDir, "loop2", "loop1")

	return layerDir, outsideDir
}

func TestResolveWithinRoot(t *testing.T) {
	t.Parallel()

	layerDir, _ := escapeFixture(t)
	root := openRoot(t, layerDir)

	tests := []struct {
		name         string
		in           string
		want         string
		wantErr      bool
		wantNotExist bool
	}{
		{name: "regular file", in: "a.txt", want: "a.txt"},
		{name: "nested file", in: "sub/b.txt", want: "sub/b.txt"},
		{name: "root itself", in: ".", want: "."},
		{name: "redundant dots", in: "sub/./inner/c.txt", want: "sub/inner/c.txt"},
		{name: "symlink inside root", in: "alias.txt", want: "a.txt"},
		{name: "dir symlink inside root", in: "sublink/b.txt", want: "sub/b.txt"},
		{name: "symlink chain inside root", in: "sub/rel.txt", want: "sub/inner/c.txt"},
		{name: "missing path", in: "nope.txt", wantErr: true, wantNotExist: true},
		{name: "dangling symlink", in: "dangling", wantErr: true, wantNotExist: true},
		{name: "absolute symlink", in: "abs", wantErr: true},
		{name: "dir symlink out of root", in: "out", wantErr: true},
		{name: "path through escaping symlink", in: "out/secret.txt", wantErr: true},
		{name: "escape via dotdot target", in: "upup", wantErr: true},
		{name: "symlink loop", in: "loop1", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveWithinRoot(root, tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveWithinRoot(%q) = %q, want error", tc.in, got)
				}
				if tc.wantNotExist && !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("resolveWithinRoot(%q) error = %v, want fs.ErrNotExist", tc.in, err)
				}
				if !tc.wantNotExist && !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("resolveWithinRoot(%q) error = %v, want fs.ErrPermission", tc.in, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveWithinRoot(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("resolveWithinRoot(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCheckGitSafe(t *testing.T) {
	t.Parallel()

	layerDir := t.TempDir()
	writeLayerFile(t, layerDir, ".git/config", "url = https://u:SECRET@host/r.git\n")
	writeLayerFile(t, layerDir, "static/ok.css", "body{}")
	linkLayer(t, layerDir, "static/leak.css", "../.git/config")
	linkLayer(t, layerDir, "static/gitdir", "../.git")
	linkLayer(t, layerDir, "static/alias.css", "ok.css")
	linkLayer(t, layerDir, "static/hop1", "hop2")
	linkLayer(t, layerDir, "static/hop2", "../.git/config")
	outsideDir := t.TempDir()
	writeLayerFile(t, outsideDir, "secret.txt", "TOP-SECRET")
	linkLayer(t, layerDir, "escape", outsideDir)

	root := openRoot(t, layerDir)

	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{name: "regular file", in: "static/ok.css"},
		{name: "symlink to a sibling inside the layer", in: "static/alias.css"},
		{name: "missing path falls through", in: "static/not-there.css"},
		{name: "symlink into .git", in: "static/leak.css", wantErr: true},
		{name: "directory symlink into .git", in: "static/gitdir", wantErr: true},
		{name: "file through directory symlink into .git", in: "static/gitdir/config", wantErr: true},
		{name: "symlink chain into .git", in: "static/hop1", wantErr: true},
		{name: "escaping symlink", in: "escape/secret.txt", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := checkGitSafe(root, tc.in)
			if tc.wantErr {
				if !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("checkGitSafe(%q) error = %v, want fs.ErrPermission", tc.in, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("checkGitSafe(%q): %v", tc.in, err)
			}
		})
	}
}

func TestCheckGitSafe_MissingRootPathFallsThrough(t *testing.T) {
	t.Parallel()

	root := openRoot(t, t.TempDir())
	if err := checkGitSafe(root, "does-not-exist.txt"); err != nil {
		t.Fatalf("expected nil for a path missing from this layer, got: %v", err)
	}
}

// TestCheckGitSafe_ClosesOnPathIntoGitDespiteValidName documents that the rule
// is enforced on the *resolved* path: the requested name is clean, the target
// is not.
func TestCheckGitSafe_ClosesOnPathIntoGitDespiteValidName(t *testing.T) {
	t.Parallel()

	layerDir := t.TempDir()
	writeLayerFile(t, layerDir, ".git/HEAD", "ref: refs/heads/main\n")
	linkLayer(t, layerDir, "posts/latest.md", "../.git/HEAD")

	root := openRoot(t, layerDir)
	if err := checkGitSafe(root, "posts/latest.md"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("checkGitSafe(posts/latest.md) = %v, want fs.ErrPermission", err)
	}
}
