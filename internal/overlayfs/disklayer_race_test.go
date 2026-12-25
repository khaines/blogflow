package overlayfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// Most tests in this file act between two steps of the walk, in the reader's own
// goroutine: no sleeps, no second goroutine, and literal bytes in every
// assertion. `TestWalkRootedParentBecomesALink` and
// `TestWalkRootedDirectoryStaysALink` set no hook and act before the read.

// raceFixture is a content layer with a secret in .git, a public file, a public
// directory, and a lower layer that answers with the same names.
type raceFixture struct {
	base    string
	content string
	outside string
	ofs     *OverlayFS
	layer   *diskLayer
}

func newRaceFixture(t *testing.T) *raceFixture {
	t.Helper()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	outside := filepath.Join(base, "outside")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "OUTSIDE-SECRET")
	mustWrite(t, filepath.Join(outside, "config"), "OUTSIDE-CONFIG")
	mustWrite(t, filepath.Join(content, ".git", "config"), "GIT-SECRET")
	mustWrite(t, filepath.Join(content, ".git", "HEAD"), "ref: refs/heads/main")
	mustWrite(t, filepath.Join(content, "robots.txt"), "PUBLIC-ROBOTS")
	mustWrite(t, filepath.Join(content, "pub", "config"), "PUBLIC-CONFIG")
	mustWrite(t, filepath.Join(content, "static", "x.css"), "PUBLIC-CSS")
	mustWrite(t, filepath.Join(content, "static", ".env"), "STATIC-DOTFILE")
	mustWrite(t, filepath.Join(content, "live.css"), "BODY-OLD")

	defaults := fstest.MapFS{
		"robots.txt":    &fstest.MapFile{Data: []byte("LOWER-ROBOTS")},
		"pub/config":    &fstest.MapFile{Data: []byte("LOWER-CONFIG")},
		"static/x.css":  &fstest.MapFile{Data: []byte("LOWER-CSS")},
		"live.css":      &fstest.MapFile{Data: []byte("LOWER-LIVE")},
		"static/.env":   &fstest.MapFile{Data: []byte("LOWER-DOTFILE")},
		".git/config":   &fstest.MapFile{Data: []byte("LOWER-GIT")},
		"static/absent": &fstest.MapFile{Data: []byte("LOWER-ABSENT")},
	}
	ofs, err := NewFromPaths("", content, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	f := &raceFixture{base: base, content: content, outside: outside, ofs: ofs}
	f.layer = diskLayerOf(t, ofs, 0)
	t.Cleanup(func() { f.layer.hook = nil })
	return f
}

// swapLink replaces path with a link to target, atomically.
func swapLink(t *testing.T, target, path string) {
	t.Helper()
	tmp := path + ".swap"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename: %v", err)
	}
}

// R1: the last element becomes a link into .git after it was looked at.
func TestWalkR1_LastElementBecomesALinkIntoGit(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "robots.txt" {
			swapLink(t, ".git/config", filepath.Join(f.content, "robots.txt"))
		}
	}
	data, err := f.ofs.ReadFile("robots.txt")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ReadFile = %q, %v; want fs.ErrPermission", data, err)
	}
	if f := f.ofs; f != nil {
		if _, err := f.Stat("robots.txt"); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("Stat = %v, want fs.ErrPermission", err)
		}
	}
}

// R2: a directory becomes a link into .git after it was looked at.
func TestWalkR2_DirectoryBecomesALinkIntoGit(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		run  func(f *raceFixture) error
	}{
		{name: "read through it", run: func(f *raceFixture) error {
			_, err := f.ofs.ReadFile("pub/config")
			return err
		}},
		{name: "list it", run: func(f *raceFixture) error {
			entries, err := f.ofs.ReadDir("pub")
			for _, e := range entries {
				if e.Name() == "config" || strings.EqualFold(e.Name(), "HEAD") {
					t.Errorf("listing a swapped directory published %q", e.Name())
				}
			}
			return err
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newRaceFixture(t)
			f.layer.hook = func(p walkPoint, rel string) {
				if p == pointSeen && rel == "pub" {
					// pub is a real directory here; replace it wholesale.
					if err := os.RemoveAll(filepath.Join(f.content, "pub")); err != nil {
						t.Fatalf("remove: %v", err)
					}
					swapLink(t, ".git", filepath.Join(f.content, "pub"))
				}
			}
			if err := row.run(f); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("%s = %v, want fs.ErrPermission", row.name, err)
			}
		})
	}
}

// R3: a directory is exchanged after the walk entered it; the walk keeps reading
// through the directory it holds.
func TestWalkR3_EnteredDirectoryIsExchanged(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		target func(f *raceFixture) string
	}{
		{name: "link into .git", target: func(f *raceFixture) string { return f.content + "/.git" }},
		{name: "link to an outside directory", target: func(f *raceFixture) string { return f.outside }},
		{name: "link to an outside directory without the file", target: func(f *raceFixture) string {
			empty := filepath.Join(f.base, "outside-empty")
			if err := os.MkdirAll(empty, 0o750 /* test fixture */); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			return empty
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newRaceFixture(t)
			swapped := false
			f.layer.hook = func(p walkPoint, rel string) {
				if p == pointEntered && rel == "pub" && !swapped {
					swapped = true
					moved := filepath.Join(f.base, "pub-moved")
					if err := os.Rename(filepath.Join(f.content, "pub"), moved); err != nil {
						t.Fatalf("rename: %v", err)
					}
					swapLink(t, row.target(f), filepath.Join(f.content, "pub"))
				}
			}
			data, err := f.ofs.ReadFile("pub/config")
			if err != nil {
				t.Fatalf("ReadFile = %v", err)
			}
			if string(data) != "PUBLIC-CONFIG" {
				t.Fatalf("ReadFile = %q, want PUBLIC-CONFIG from the directory the walk holds", data)
			}
		})
	}
}

// R3b/R4b: a directory element is exchanged for a link to a named pipe outside
// the layer, after it was looked at. os.Root refuses the escape before anything
// is opened, so this cannot block.
func TestWalkR3b_DirectoryBecomesALinkToAPipeOutside(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	fifo := filepath.Join(f.outside, "fifo")
	mustFifo(t, fifo)
	swapped := false
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "pub" && !swapped {
			swapped = true
			if err := os.RemoveAll(filepath.Join(f.content, "pub")); err != nil {
				t.Fatalf("remove: %v", err)
			}
			swapLink(t, fifo, filepath.Join(f.content, "pub"))
		}
	}
	within(t, 5*time.Second, "ReadFile through a directory swapped for a pipe", func() {
		if _, err := f.ofs.ReadFile("pub/config"); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("ReadFile = %v, want fs.ErrInvalid", err)
		}
	})
}

// R4: the file is exchanged after it was looked at, and its directory with it.
// The walk reads the file through the directory it holds, so it serves the
// original bytes, after exactly one attempt.
func TestWalkR4_FileIsExchangedWithItsDirectory(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	attempts := 0
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointRooted {
			attempts++
		}
		if p == pointSeen && rel == "pub/config" {
			if err := os.Rename(filepath.Join(f.content, "pub"), filepath.Join(f.base, "pub-moved")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			swapLink(t, f.outside, filepath.Join(f.content, "pub"))
		}
	}
	data, err := f.ofs.ReadFile("pub/config")
	if err != nil {
		t.Fatalf("ReadFile = %v", err)
	}
	if string(data) != "PUBLIC-CONFIG" {
		t.Fatalf("ReadFile = %q, want PUBLIC-CONFIG from the held directory", data)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

// R4c: the file is exchanged for a named pipe inside the layer. The type rule
// refuses it within the deadline instead of blocking on the open.
func TestWalkR4c_FileBecomesAPipe(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	swapped := false
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "live.css" && !swapped {
			swapped = true
			staged := filepath.Join(f.content, ".pipe.next")
			mustFifo(t, staged)
			if err := os.Rename(staged, filepath.Join(f.content, "live.css")); err != nil {
				t.Fatalf("rename: %v", err)
			}
		}
	}
	within(t, 5*time.Second, "ReadFile with a pipe swapped in", func() {
		if _, err := f.ofs.ReadFile("live.css"); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ReadFile = %v, want fs.ErrPermission", err)
		}
	})
}

// R5: the file becomes a link to a hidden file in the same directory, seen
// through the public view.
func TestWalkR5_FileBecomesALinkToAHiddenFile(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	view, err := f.ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	swapped := false
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "static/x.css" && !swapped {
			swapped = true
			swapLink(t, ".env", filepath.Join(f.content, "static", "x.css"))
		}
	}
	if _, err := fs.ReadFile(view, "x.css"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ReadFile = %v, want fs.ErrPermission", err)
	}
}

// R6: one ordinary rename-over update is served, from the second attempt. The
// swap lands after the open, so the first handle is stale; a swap before the open
// would be seen by the second look and served on the first attempt.
func TestWalkR6_OneRenameOverIsServed(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	attempts := 0
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointRooted {
			attempts++
		}
		if p == pointOpened && rel == "live.css" && attempts == 1 {
			tmp := filepath.Join(f.content, ".new")
			if err := os.WriteFile(tmp, []byte("BODY-NEW"), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if err := os.Rename(tmp, filepath.Join(f.content, "live.css")); err != nil {
				t.Fatalf("rename: %v", err)
			}
		}
	}
	data, err := f.ofs.ReadFile("live.css")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "BODY-NEW" {
		t.Fatalf("ReadFile = %q, want BODY-NEW", data)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

// R7: the file changes on every attempt. The reader gets one error, which is
// not a refusal and not a miss, after exactly four attempts, and nothing is
// cached.
func TestWalkR7_ChangesOnEveryAttempt(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	attempts := 0
	bodies := []string{"BODY-A", "BODY-B", "BODY-C", "BODY-D", "BODY-E"}
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointRooted {
			attempts++
		}
		if p == pointOpened && rel == "live.css" {
			body := bodies[attempts%len(bodies)]
			tmp := filepath.Join(f.content, ".new")
			if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if err := os.Rename(tmp, filepath.Join(f.content, "live.css")); err != nil {
				t.Fatalf("rename: %v", err)
			}
		}
	}
	data, err := f.ofs.ReadFile("live.css")
	if err == nil {
		t.Fatalf("ReadFile = %q, want an error", data)
	}
	if !errors.Is(err, errChanged) {
		t.Fatalf("ReadFile = %v, want errChanged", err)
	}
	for _, not := range []error{fs.ErrNotExist, fs.ErrPermission, fs.ErrInvalid} {
		if errors.Is(err, not) {
			t.Fatalf("the error matches %v", not)
		}
	}
	if IsRefusal(err) {
		t.Fatalf("the error is a refusal: %v", err)
	}
	if attempts != maxAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, maxAttempts)
	}
	if n := f.ofs.negCacheLen(); n != 0 {
		t.Fatalf("negative cache entries = %d, want 0", n)
	}
	if data, err := f.ofs.ReadFile("robots.txt"); err != nil || string(data) != "PUBLIC-ROBOTS" {
		t.Fatalf("a later ordinary read = %q, %v", data, err)
	}
}

// R8: the file becomes a link to a missing file in .git. The refusal must not
// let a lower layer answer.
func TestWalkR8_FileBecomesALinkToAMissingGitFile(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	swapped := false
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "robots.txt" && !swapped {
			swapped = true
			swapLink(t, ".git/missing", filepath.Join(f.content, "robots.txt"))
		}
	}
	data, err := f.ofs.ReadFile("robots.txt")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ReadFile = %q, %v; want fs.ErrPermission", data, err)
	}
}

// Rooted rows: the layer directory itself.

// TestWalkRootedParentBecomesALink: a parent of the layer directory becomes a
// link for the whole operation.
func TestWalkRootedParentBecomesALink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	content := filepath.Join(parent, "content")
	mustWrite(t, filepath.Join(content, "site.css"), "LAYER-CSS")
	elsewhere := filepath.Join(base, "elsewhere")
	mustWrite(t, filepath.Join(elsewhere, "content", "site.css"), "OUTSIDE-CSS")

	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	ofs := NewOverlayFS(layer)

	// The parent is renamed and replaced by a link for the whole operation.
	if err := os.Rename(parent, parent+"-real"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := os.Symlink(elsewhere, parent); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if data, err := ofs.ReadFile("site.css"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadFile = %q, %v; want fs.ErrInvalid", data, err)
	}
}

// TestWalkRootedDirectoryIsALinkThenRestored: the directory is a link when it is
// opened, and the real directory is put back right after. The walk opens the
// layer's own directory on its second attempt.
func TestWalkRootedDirectoryIsALinkThenRestored(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	realDir := content + "-real"
	mustWrite(t, filepath.Join(content, "site.css"), "LAYER-CSS")
	outside := filepath.Join(base, "outside")
	mustWrite(t, filepath.Join(outside, "site.css"), "OUTSIDE-CSS")

	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	ofs := NewOverlayFS(layer)

	// Before the operation: the directory is a link to an outside directory.
	if err := os.Rename(content, realDir); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := os.Symlink(outside, content); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	attempts := 0
	layer.hook = func(p walkPoint, rel string) {
		if p != pointRooted {
			return
		}
		attempts++
		if attempts == 1 {
			if err := os.Remove(content); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if err := os.Rename(realDir, content); err != nil {
				t.Fatalf("rename back: %v", err)
			}
		}
	}
	t.Cleanup(func() { layer.hook = nil })

	data, err := ofs.ReadFile("site.css")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "LAYER-CSS" {
		t.Fatalf("ReadFile = %q, want LAYER-CSS", data)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

// TestWalkRootedDirectoryStaysALink: the directory is a link for the whole
// operation.
func TestWalkRootedDirectoryStaysALink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	mustWrite(t, filepath.Join(content, "site.css"), "LAYER-CSS")
	outside := filepath.Join(base, "outside")
	mustWrite(t, filepath.Join(outside, "site.css"), "OUTSIDE-CSS")

	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	ofs := NewOverlayFS(layer)
	if err := os.Rename(content, content+"-real"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := os.Symlink(outside, content); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if data, err := ofs.ReadFile("site.css"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadFile = %q, %v; want fs.ErrInvalid", data, err)
	}
}

// TestWalkRootedDirectoryIsReplacedByAnotherDirectory: a real directory takes the
// place of the one that was opened. That is a change, not a refusal, and the next
// attempt serves the new bytes.
func TestWalkRootedDirectoryIsReplacedByAnotherDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	mustWrite(t, filepath.Join(content, "site.css"), "FIRST-CSS")
	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	ofs := NewOverlayFS(layer)
	attempts := 0
	layer.hook = func(p walkPoint, rel string) {
		if p != pointRooted {
			return
		}
		attempts++
		if attempts != 1 {
			return
		}
		// Move the opened directory away and put a fresh real one in its place.
		if err := os.Rename(content, content+"-old"); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := os.MkdirAll(content, 0o750 /* test fixture */); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		mustWrite(t, filepath.Join(content, "site.css"), "SECOND-CSS")
	}
	t.Cleanup(func() { layer.hook = nil })

	data, err := ofs.ReadFile("site.css")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "SECOND-CSS" {
		t.Fatalf("ReadFile = %q, want SECOND-CSS", data)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

// R9: the object keeps its number while its name becomes a link. The second look
// compares the held object with the entry, so a moved file that is linked back
// under the same name cannot pass.
func TestWalkR9_FileMovedAndLinkedBack(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	swapped := false
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "robots.txt" && !swapped {
			swapped = true
			if err := os.Rename(filepath.Join(f.content, "robots.txt"),
				filepath.Join(f.content, ".git", "moved")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			swapLink(t, ".git/moved", filepath.Join(f.content, "robots.txt"))
		}
	}
	data, err := f.ofs.ReadFile("robots.txt")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ReadFile = %q, %v; want fs.ErrPermission", data, err)
	}
}

// R9 directory: the same shape with a directory.
func TestWalkR9_DirectoryMovedAndLinkedBack(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	swapped := false
	f.layer.hook = func(p walkPoint, rel string) {
		if p == pointSeen && rel == "pub" && !swapped {
			swapped = true
			if err := os.Rename(filepath.Join(f.content, "pub"),
				filepath.Join(f.content, ".git", "pub-moved")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			swapLink(t, ".git/pub-moved", filepath.Join(f.content, "pub"))
		}
	}
	data, err := f.ofs.ReadFile("pub/config")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ReadFile = %q, %v; want fs.ErrPermission", data, err)
	}
}
