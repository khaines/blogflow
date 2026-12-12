package overlayfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// newContentLayer builds a content layer where symlinks try to reach a secret
// that lives outside the layer root.
func newContentLayer(t *testing.T) (contentDir, secret string) {
	t.Helper()

	outsideDir := t.TempDir()
	secret = filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP-SECRET"), 0o600 /* test fixture */); err != nil {
		t.Fatalf("write secret: %v", err)
	}

	contentDir = t.TempDir()
	writeLayerFile(t, contentDir, "posts/ok.md", "fine")

	// Absolute symlinks and a relative one that climbs out of the layer, plus
	// a chain that leaves the layer only at its last hop.
	linkLayer(t, contentDir, "abs-file.txt", secret)
	linkLayer(t, contentDir, "abs-dir", outsideDir)
	relToOutside, err := filepath.Rel(contentDir, outsideDir)
	if err != nil {
		t.Fatalf("rel path: %v", err)
	}
	linkLayer(t, contentDir, "rel-dir", relToOutside)
	linkLayer(t, contentDir, "chain/inner", outsideDir)

	return contentDir, secret
}

// newContentOverlay builds the standard overlay over contentDir with no other
// layers, so a miss cannot be satisfied by defaults.
func newContentOverlay(t *testing.T, contentDir string) *OverlayFS {
	t.Helper()
	ofs, err := NewFromPaths("", contentDir, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	t.Cleanup(func() { _ = ofs.Close() })
	return ofs
}

// TestOverlayFS_DiskLayerConfinesOpen pins the TOCTOU fix: a disk layer built
// through os.OpenRoot can no longer serve a symlink whose target is outside the
// layer root, for any of the read paths.
func TestOverlayFS_DiskLayerConfinesOpen(t *testing.T) {
	t.Parallel()

	contentDir, secret := newContentLayer(t)
	ofs := newContentOverlay(t, contentDir)

	// Sanity: an ordinary file is still served.
	if data, err := fs.ReadFile(ofs, "posts/ok.md"); err != nil || string(data) != "fine" {
		t.Fatalf("ReadFile(posts/ok.md) = %q, %v", data, err)
	}

	for _, name := range []string{
		"abs-file.txt",
		"abs-dir/secret.txt",
		"rel-dir/secret.txt",
		"chain/inner/secret.txt",
	} {
		if f, err := ofs.Open(name); err == nil {
			data, _ := io.ReadAll(f)
			_ = f.Close()
			t.Errorf("Open(%q) succeeded and returned %q; want refusal", name, data)
		}
		if data, err := ofs.ReadFile(name); err == nil {
			t.Errorf("ReadFile(%q) succeeded and returned %q; want refusal", name, data)
		}
		if _, err := fs.Stat(ofs, name); err == nil {
			t.Errorf("Stat(%q) succeeded; want refusal", name)
		}
	}

	// Nothing above may ever have leaked the secret file's contents.
	if _, err := fs.ReadFile(ofs, filepath.Base(secret)); err == nil {
		t.Error("overlay served a file from outside the layer root")
	}
}

// TestOverlayFS_ReadDirRefusesEscapingDirectory covers the ReadDir gap: listing
// a directory that resolves outside the layer root must fail instead of leaking
// the names it contains.
func TestOverlayFS_ReadDirRefusesEscapingDirectory(t *testing.T) {
	t.Parallel()

	contentDir, _ := newContentLayer(t)
	ofs := newContentOverlay(t, contentDir)

	for _, name := range []string{"abs-dir", "rel-dir", "chain/inner", "abs-dir/."} {
		entries, err := fs.ReadDir(ofs, name)
		if err == nil {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("ReadDir(%q) listed %v; want refusal", name, names)
		}
		for _, e := range entries {
			if e.Name() == "secret.txt" {
				t.Errorf("ReadDir(%q) leaked an entry from outside the layer root", name)
			}
		}
	}

	// The layer root itself is still listable.
	entries, err := fs.ReadDir(ofs, ".")
	if err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		if e.Name() == "secret.txt" {
			t.Error("ReadDir(.) leaked an entry from outside the layer root")
		}
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"posts", "abs-file.txt", "chain"} {
		if !strings.Contains(joined, want) {
			t.Errorf("ReadDir(.) = %v, want it to include %q", names, want)
		}
	}
}

// TestOverlayFS_ServesSymlinkInsideLayer guards against over-blocking: a
// symlink that stays inside the layer root is still followed.
func TestOverlayFS_ServesSymlinkInsideLayer(t *testing.T) {
	t.Parallel()

	contentDir := t.TempDir()
	writeLayerFile(t, contentDir, "static/ok.css", "body{}")
	linkLayer(t, contentDir, "static/alias.css", "ok.css")
	linkLayer(t, contentDir, "static/css", ".")

	ofs := newContentOverlay(t, contentDir)

	if data, err := fs.ReadFile(ofs, "static/alias.css"); err != nil || string(data) != "body{}" {
		t.Fatalf("ReadFile(static/alias.css) = %q, %v; want body{}", data, err)
	}
	if data, err := fs.ReadFile(ofs, "static/css/ok.css"); err != nil || string(data) != "body{}" {
		t.Fatalf("ReadFile(static/css/ok.css) = %q, %v; want body{}", data, err)
	}
	// static/css is a symlink to static itself, so the listing is static's.
	entries, err := fs.ReadDir(ofs, "static/css")
	if err != nil {
		t.Fatalf("ReadDir(static/css): %v", err)
	}
	var listed []string
	for _, e := range entries {
		listed = append(listed, e.Name())
	}
	if strings.Join(listed, ",") != "alias.css,css,ok.css" {
		t.Fatalf("ReadDir(static/css) = %v, want [alias.css css ok.css]", listed)
	}
}

// TestOverlayFS_NonDiskLayersUnaffected covers the mixed case: layers that are
// not real directories (embed.FS, fstest.MapFS, a bare os.DirFS) keep working,
// including as the lowest defaults layer under Root-backed disk layers.
func TestOverlayFS_NonDiskLayersUnaffected(t *testing.T) {
	t.Parallel()

	contentDir := t.TempDir()
	writeLayerFile(t, contentDir, "posts/local.md", "local")

	defaults := fstest.MapFS{
		"templates/base.html": {Data: []byte("base")},
		"posts/embedded.md":   {Data: []byte("embedded")},
		"static/site.css":     {Data: []byte("css")},
	}

	ofs, err := NewFromPaths("", contentDir, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	t.Cleanup(func() { _ = ofs.Close() })

	if len(ofs.layerRoots) < 2 || ofs.layerRoots[0] == nil {
		t.Fatalf("layerRoots = %v, want a root for the content layer", ofs.layerRoots)
	}
	if ofs.layerRoots[1] != nil {
		t.Error("the MapFS defaults layer must not be treated as a disk layer")
	}

	if data, err := fs.ReadFile(ofs, "posts/local.md"); err != nil || string(data) != "local" {
		t.Fatalf("ReadFile(posts/local.md) = %q, %v", data, err)
	}
	if data, err := fs.ReadFile(ofs, "posts/embedded.md"); err != nil || string(data) != "embedded" {
		t.Fatalf("ReadFile(posts/embedded.md) = %q, %v; want the defaults layer to serve it", data, err)
	}
	entries, err := fs.ReadDir(ofs, "templates")
	if err != nil || len(entries) != 1 || entries[0].Name() != "base.html" {
		t.Fatalf("ReadDir(templates) = %v, %v", entries, err)
	}

	// An overlay with no disk layer at all keeps the non-disk path: no roots,
	// no checks, same behaviour as before.
	pure := NewOverlayFS(defaults)
	if data, err := fs.ReadFile(pure, "static/site.css"); err != nil || string(data) != "css" {
		t.Fatalf("ReadFile(static/site.css) = %q, %v", data, err)
	}
	for i, root := range pure.layerRoots {
		if root != nil {
			t.Errorf("layerRoots[%d] = %v, want nil for a non-disk layer", i, root)
		}
	}
}

func TestOverlayFS_CloseReleasesRoots(t *testing.T) {
	t.Parallel()

	contentDir := t.TempDir()
	writeLayerFile(t, contentDir, "posts/ok.md", "fine")
	ofs := newContentOverlay(t, contentDir)

	if _, err := fs.ReadFile(ofs, "posts/ok.md"); err != nil {
		t.Fatalf("ReadFile before Close: %v", err)
	}
	if err := ofs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ofs.Close(); err != nil {
		t.Fatalf("second Close must be a no-op, got: %v", err)
	}
	for i, root := range ofs.layerRoots {
		if root != nil {
			t.Errorf("layerRoots[%d] still set after Close", i)
		}
	}
	if _, err := fs.ReadFile(ofs, "posts/ok.md"); err == nil {
		t.Error("ReadFile after Close succeeded; want fail-closed")
	}
}

func TestOverlayFS_ReplaceDiskLayer(t *testing.T) {
	t.Parallel()

	firstDir := t.TempDir()
	writeLayerFile(t, firstDir, "posts/from-first.md", "first")

	secondDir := t.TempDir()
	writeLayerFile(t, secondDir, "posts/from-second.md", "second")
	writeLayerFile(t, secondDir, ".git/config", "url = https://u:SECRET@host/r.git\n")
	linkLayer(t, secondDir, "static/leak.css", "../.git/config")
	outsideDir := t.TempDir()
	writeLayerFile(t, outsideDir, "secret.txt", "TOP-SECRET")
	linkLayer(t, secondDir, "escape", outsideDir)

	ofs := newContentOverlay(t, firstDir)
	if data, err := fs.ReadFile(ofs, "posts/from-first.md"); err != nil || string(data) != "first" {
		t.Fatalf("ReadFile(posts/from-first.md) = %q, %v", data, err)
	}
	if err := os.MkdirAll(secondDir, 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir second layer: %v", err)
	}

	if err := ofs.ReplaceDiskLayer(0, secondDir); err != nil {
		t.Fatalf("ReplaceDiskLayer: %v", err)
	}

	if data, err := fs.ReadFile(ofs, "posts/from-second.md"); err != nil || string(data) != "second" {
		t.Fatalf("ReadFile(posts/from-second.md) = %q, %v", data, err)
	}
	if _, err := fs.ReadFile(ofs, "posts/from-first.md"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadFile(posts/from-first.md) after swap = %v, want fs.ErrNotExist", err)
	}

	// The replacement is still Root-backed: the .git rule and the escape rule
	// both hold for the new directory.
	if _, err := fs.ReadFile(ofs, "static/leak.css"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("ReadFile(static/leak.css) after swap = %v, want fs.ErrPermission", err)
	}
	if _, err := fs.ReadFile(ofs, "escape/secret.txt"); err == nil {
		t.Error("ReadFile(escape/secret.txt) after swap succeeded; want refusal")
	}

	if err := ofs.ReplaceDiskLayer(7, secondDir); err == nil {
		t.Error("ReplaceDiskLayer with an out-of-range index succeeded; want error")
	}
}

func TestOverlayFS_ReplaceLayerDropsDiskRoot(t *testing.T) {
	t.Parallel()

	firstDir := t.TempDir()
	writeLayerFile(t, firstDir, "posts/from-first.md", "first")
	secondDir := t.TempDir()
	writeLayerFile(t, secondDir, "posts/from-second.md", "second")

	ofs := newContentOverlay(t, firstDir)
	if err := ofs.ReplaceLayer(0, os.DirFS(secondDir)); err != nil {
		t.Fatalf("ReplaceLayer: %v", err)
	}
	if ofs.layerRoots[0] != nil {
		t.Error("ReplaceLayer kept a stale os.Root for the replaced layer")
	}
	if data, err := fs.ReadFile(ofs, "posts/from-second.md"); err != nil || string(data) != "second" {
		t.Fatalf("ReadFile(posts/from-second.md) = %q, %v", data, err)
	}
}

// TestOverlayFS_DirectoryHandleHidesGitOnNonDiskLayer keeps the #309 rule on
// layers that os.Root does not back: a directory handle from a MapFS layer must
// not advertise .git either, because http.FileServerFS lists through the handle.
func TestOverlayFS_DirectoryHandleHidesGitOnNonDiskLayer(t *testing.T) {
	t.Parallel()

	defaults := fstest.MapFS{
		"index.html":   {Data: []byte("x")},
		".git/config":  {Data: []byte("url = https://u:SECRET@host/r.git\n")},
		"static/a.css": {Data: []byte("a")},
	}
	ofs := NewOverlayFS(defaults)

	f, err := ofs.Open(".")
	if err != nil {
		t.Fatalf("Open(.): %v", err)
	}
	defer func() { _ = f.Close() }()

	d, ok := f.(fs.ReadDirFile)
	if !ok {
		t.Fatalf("Open(.) returned %T, want fs.ReadDirFile", f)
	}
	for {
		batch, err := d.ReadDir(1)
		for _, e := range batch {
			if strings.EqualFold(e.Name(), ".git") {
				t.Error("directory handle from a non-disk layer lists .git")
			}
		}
		if err != nil {
			break
		}
	}

	entries, err := fs.ReadDir(ofs, ".")
	if err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), ".git") {
			t.Error("ReadDir(.) lists .git")
		}
	}
	if _, err := fs.ReadFile(ofs, ".git/config"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("ReadFile(.git/config) = %v, want fs.ErrPermission", err)
	}
}
