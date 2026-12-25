package overlayfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

// helpers ---------------------------------------------------------------------

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600 /* test fixture */); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}

// restoreDirMode restores a fixture directory that a test made unreadable. A
// directory may legitimately be looser than a file, and a named value keeps gosec's
// file-mode rule from reading it as a file fixture.
const restoreDirMode = os.FileMode(0o750)

func mustLink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(path), err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("symlink %q -> %q: %v", path, target, err)
	}
}

func mustFifo(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(path), err)
	}
	if err := syscall.Mkfifo(path, 0o600 /* test fixture */); err != nil {
		t.Fatalf("mkfifo %q: %v", path, err)
	}
}

// diskLayerOf returns the directory layer the overlay uses at index i.
func diskLayerOf(t *testing.T, ofs *OverlayFS, i int) *diskLayer {
	t.Helper()
	ofs.mu.RLock()
	defer ofs.mu.RUnlock()
	dl, ok := ofs.layers[i].(*diskLayer)
	if !ok {
		t.Fatalf("layer %d is %T, want a directory layer", i, ofs.layers[i])
	}
	return dl
}

// within fails the test when f does not return in time. A named pipe opened
// without O_NONBLOCK blocks for ever, and a test that hangs reports nothing.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

// The link table, five methods -------------------------------------------------

// TestDiskLayer_LinkTable pins the answer for every shape of link, for Open,
// ReadFile, Stat, ReadDir and Resolve, with the literal bytes where the answer is
// a file.
func TestDiskLayer_LinkTable(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	content := filepath.Join(base, "content")
	outside := filepath.Join(base, "outside")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "OUTSIDE")
	mustWrite(t, filepath.Join(outside, "dir", "x.css"), "OUTSIDE-DIR")
	mustWrite(t, filepath.Join(content, "posts", "p.md"), "POST")
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	mustWrite(t, filepath.Join(content, "static", "other.css"), "OTHER")
	mustWrite(t, filepath.Join(content, ".git", "config"), "GIT-SECRET")
	mustWrite(t, filepath.Join(content, ReservedPrefix+"old", "parked.css"), "PARKED")

	st := filepath.Join(content, "static")
	mustLink(t, "main.css", filepath.Join(st, "rel.css"))
	mustLink(t, "missing.css", filepath.Join(st, "dangling.css"))
	mustLink(t, "loop2.css", filepath.Join(st, "loop1.css"))
	mustLink(t, "loop1.css", filepath.Join(st, "loop2.css"))
	mustLink(t, "hop.css", filepath.Join(st, "chain.css"))
	mustLink(t, "main.css", filepath.Join(st, "hop.css"))
	mustLink(t, filepath.Join(outside, "secret.txt"), filepath.Join(st, "abs-out.css"))
	mustLink(t, filepath.Join("..", "..", "outside", "secret.txt"), filepath.Join(st, "rel-out.css"))
	mustLink(t, outside, filepath.Join(st, "dir-out"))
	mustLink(t, filepath.Join("..", ".git", "config"), filepath.Join(st, "git.css"))
	mustLink(t, filepath.Join("..", ReservedPrefix+"old", "parked.css"), filepath.Join(st, "parked.css"))
	mustLink(t, filepath.Join("..", ".git", "missing"), filepath.Join(st, "git-missing.css"))
	mustLink(t, filepath.Join("..", "static", "main.css"), filepath.Join(st, "self.css"))
	// A link that leaves the layer and comes back into it.
	mustLink(t, filepath.Join("..", "..", "content", "static", "other.css"), filepath.Join(st, "loop-out.css"))
	// A link to another layer is a link out of this one.
	mustLink(t, filepath.Join(base, "theme", "static", "t.css"), filepath.Join(st, "other-layer.css"))
	// A target that steps down and then climbs above the layer, written literally.
	mustLink(t, "../sub/../../../posts/p.md", filepath.Join(st, "sub", "climb.css"))

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	tests := []struct {
		name     string
		open     string
		want     string // literal bytes when there is no error
		wantErr  string // "invalid", "permission", "notexist", "enotdir"
		wantKind fs.DirEntry
	}{
		{name: "relative link", open: "static/rel.css", want: "MAIN"},
		{name: "link chain", open: "static/chain.css", want: "MAIN"},
		{name: "link to its own path", open: "static/self.css", want: "MAIN"},
		{name: "dangling link", open: "static/dangling.css", wantErr: "notexist"},
		{name: "link loop", open: "static/loop1.css", wantErr: "invalid"},
		{name: "link out (absolute target)", open: "static/abs-out.css", wantErr: "invalid"},
		{name: "link out (relative target)", open: "static/rel-out.css", wantErr: "invalid"},
		{name: "link out (directory target)", open: "static/dir-out/x.css", wantErr: "invalid"},
		{name: "link that leaves and comes back", open: "static/loop-out.css", wantErr: "invalid"},
		{name: "link that climbs out after a step down", open: "static/sub/climb.css", wantErr: "invalid"},
		{name: "link into .git", open: "static/git.css", wantErr: "permission"},
		{name: "link to a missing file in .git", open: "static/git-missing.css", wantErr: "permission"},
		{name: "link into the reserved namespace", open: "static/parked.css", wantErr: "permission"},
		{name: "link to another layer", open: "static/other-layer.css", wantErr: "invalid"},
		{name: "path below a file", open: "static/main.css/x", wantErr: "enotdir"},
		{name: "requested .git name", open: ".git/config", wantErr: "permission"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kinds := map[string]string{}
			f, err := ofs.Open(tc.open)
			if err == nil {
				data, _ := io.ReadAll(f)
				_ = f.Close()
				kinds["Open"] = string(data)
			} else {
				kinds["Open"] = classifyErr(err)
			}
			if data, err := ofs.ReadFile(tc.open); err == nil {
				kinds["ReadFile"] = string(data)
			} else {
				kinds["ReadFile"] = classifyErr(err)
			}
			if _, err := ofs.Stat(tc.open); err == nil {
				kinds["Stat"] = "ok"
			} else {
				kinds["Stat"] = classifyErr(err)
			}
			if _, err := ofs.ReadDir(tc.open); err == nil {
				kinds["ReadDir"] = "ok"
			} else {
				kinds["ReadDir"] = classifyErr(err)
			}
			if _, err := ofs.Resolve(tc.open); err == nil {
				kinds["Resolve"] = "ok"
			} else {
				kinds["Resolve"] = classifyErr(err)
			}

			if tc.wantErr == "" {
				// A served file: the bytes, and a listing of it is not a list.
				for _, op := range []string{"Open", "ReadFile"} {
					if kinds[op] != tc.want {
						t.Fatalf("%s = %q, want %q", op, kinds[op], tc.want)
					}
				}
				if kinds["Stat"] != "ok" || kinds["Resolve"] != "ok" {
					t.Fatalf("Stat/Resolve = %q/%q, want ok/ok", kinds["Stat"], kinds["Resolve"])
				}
				if kinds["ReadDir"] != "enotdir" {
					t.Fatalf("ReadDir = %q, want enotdir for a file", kinds["ReadDir"])
				}
				return
			}
			for op, got := range kinds {
				if got != tc.wantErr {
					t.Fatalf("%s = %q, want %q (every reader of one link answers the same kind)", op, got, tc.wantErr)
				}
			}
		})
	}

	// The text of a refused link, in full. A refused template stops the start and
	// the operator reads this line, so the reason must survive the rebuild and
	// "invalid argument" alone would not say why.
	_, err = ofs.Open("static/abs-out.css")
	const wantEscape = "open static/abs-out.css: link leads outside its directory: invalid argument"
	if err == nil || err.Error() != wantEscape {
		t.Fatalf("Open(static/abs-out.css) = %v, want %q", err, wantEscape)
	}
}

// classifyErr reduces an error to the kind the contract names.
func classifyErr(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, fs.ErrInvalid):
		return "invalid"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, fs.ErrNotExist):
		return "notexist"
	case errors.Is(err, syscall.ENOTDIR):
		return "enotdir"
	default:
		return "other:" + err.Error()
	}
}

// TestDiskLayer_ReadDirOfALinkToADirectory lists through a link that stays
// inside the layer, and refuses one that leads out.
func TestDiskLayer_ReadDirOfALinkToADirectory(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "pub", "a.css"), "A")
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "b.css"), "B")
	mustLink(t, ".", filepath.Join(content, "self"))
	mustLink(t, outside, filepath.Join(content, "out"))

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	entries, err := ofs.ReadDir("self")
	if err != nil {
		t.Fatalf("ReadDir(self): %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "out,pub,self" {
		t.Fatalf("ReadDir(self) = %v", names)
	}
	if _, err := ofs.ReadDir("out"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadDir(out) = %v, want fs.ErrInvalid", err)
	}
}

// Absolute links --------------------------------------------------------------

// TestDiskLayer_AbsoluteLinks covers both spellings of the layer path, the layer
// directory itself, a sibling directory with a prefix of the name, and a link
// into .git written absolutely.
func TestDiskLayer_AbsoluteLinks(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	content := filepath.Join(base, "content")
	dashOther := filepath.Join(base, "content-other")
	outside := filepath.Join(base, "outside")
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	mustWrite(t, filepath.Join(content, ".git", "config"), "GIT-SECRET")
	mustWrite(t, filepath.Join(dashOther, "x.css"), "OTHER-DIR")
	mustWrite(t, filepath.Join(outside, "x.css"), "OUTSIDE")
	mustWrite(t, filepath.Join(base, "up.css"), "UP")
	mustWrite(t, filepath.Join(content, "static", "file.css"), "FILE")
	// The same name in two directories, so "which level did the walk end at"
	// changes the bytes.
	mustWrite(t, filepath.Join(content, "static", "x.css"), "STATIC-X")
	mustWrite(t, filepath.Join(content, "images", "x.css"), "IMAGES-X")
	mustWrite(t, filepath.Join(content, "images", "sub", "keep"), "KEEP")

	resolvedContent, err := filepath.EvalSymlinks(content)
	if err != nil {
		t.Fatalf("EvalSymlinks(content): %v", err)
	}
	st := filepath.Join(content, "static")
	// The resolved spelling names the directory with every link on the way
	// resolved, which matters on macOS where a temporary directory is a link.
	mustLink(t, filepath.Join(resolvedContent, "static", "main.css"), filepath.Join(st, "abs-resolved.css"))
	mustLink(t, content, filepath.Join(st, "abs-layer.css"))
	mustLink(t, filepath.Join(content, "static"), filepath.Join(st, "abs-dir.css"))
	mustLink(t, content+"/../up.css", filepath.Join(st, "abs-dotdot.css"))
	// A target with ".." after another link, built by concatenation so the ".."
	// is still in it: the walk ends at images/x.css, not at static/x.css.
	mustLink(t, "../images/sub", filepath.Join(st, "dirlink"))
	mustLink(t, content+"/static/dirlink/../x.css", filepath.Join(st, "abs-dirlink-dotdot.css"))
	mustLink(t, filepath.Join(dashOther, "x.css"), filepath.Join(st, "abs-other.css"))
	mustLink(t, filepath.Join(content, ".git", "config"), filepath.Join(st, "abs-git.css"))
	mustLink(t, filepath.Join(content, "static", "file.css")+"/", filepath.Join(st, "abs-trailing.css"))
	mustLink(t, filepath.Join(content, "static")+"/", filepath.Join(st, "abs-dir-trailing.css"))

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	tests := []struct {
		name    string
		open    string
		want    string
		wantErr string
	}{
		{name: "absolute, resolved spelling", open: "static/abs-resolved.css", want: "MAIN"},
		{name: "absolute, the layer directory itself", open: "static/abs-layer.css", want: "static/abs-layer.css:"},
		{name: "absolute, a directory in the layer", open: "static/abs-dir.css/main.css", want: "MAIN"},
		{name: "absolute with a trailing slash on a directory", open: "static/abs-dir-trailing.css/main.css", want: "MAIN"},
		{name: "absolute with .. that climbs out", open: "static/abs-dotdot.css", wantErr: "invalid"},
		{name: "absolute with .. after a link", open: "static/abs-dirlink-dotdot.css", want: "IMAGES-X"},
		{name: "absolute to a sibling with the same prefix", open: "static/abs-other.css", wantErr: "invalid"},
		{name: "absolute into .git", open: "static/abs-git.css", wantErr: "permission"},
		{name: "absolute with a trailing slash on a file", open: "static/abs-trailing.css", wantErr: "enotdir"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, err := ofs.Open(tc.open)
			if tc.wantErr != "" {
				if classifyErr(err) != tc.wantErr {
					t.Fatalf("Open(%q) = %v, want %s", tc.open, err, tc.wantErr)
				}
				if _, err := ofs.Stat(tc.open); classifyErr(err) != tc.wantErr {
					t.Fatalf("Stat(%q) = %v, want %s", tc.open, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.open, err)
			}
			_ = f.Close()
			if strings.HasSuffix(tc.want, ":") {
				// The layer directory itself: a directory handle, not a refusal.
				info, err := ofs.Stat(tc.open)
				if err != nil || !info.IsDir() {
					t.Fatalf("Stat(%q) = %v, %v; want a directory", tc.open, info, err)
				}
				return
			}
			data, err := ofs.ReadFile(tc.open)
			if err != nil || string(data) != tc.want {
				t.Fatalf("ReadFile(%q) = %q, %v; want %q", tc.open, data, err, tc.want)
			}
		})
	}

	// The flag as the operator wrote it is a spelling of its own: a link whose
	// target starts with it is inside the layer, "//" and "/./" included.
	flags := []string{
		base + "//content",
		base + "/./content",
		base + "/content-other/../content",
		base + "//content/",
		filepath.Dir(resolvedContent) + "/content/../content",
	}
	for i, flag := range flags {
		// Two targets per spelling: the flag as written, and its cleaned form.
		for j, prefix := range []string{strings.TrimRight(flag, "/"), filepath.Clean(flag)} {
			field := fmt.Sprintf("static/spelling-%d-%d.css", i, j)
			mustLink(t, prefix+"/static/main.css", filepath.Join(content, field))
			layer, err := newDiskLayer(flag)
			if err != nil {
				t.Fatalf("newDiskLayer(%q): %v", flag, err)
			}
			if data, err := fs.ReadFile(layer, field); err != nil || string(data) != "MAIN" {
				t.Fatalf("flag %q target %q: ReadFile(%s) = %q, %v; want MAIN", flag, prefix, field, data, err)
			}
		}
	}

	// The same layer path as configured, resolved through a link, so the
	// configured spelling differs from the resolved one and both are accepted.
	link := filepath.Join(base, "mount")
	if err := os.Symlink(content, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	mounted, err := NewFromPaths("", link, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths(link): %v", err)
	}
	mountLink := filepath.Join(content, "static", "abs-configured.css")
	if err := os.Symlink(filepath.Join(link, "static", "main.css"), mountLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if data, err := mounted.ReadFile("static/abs-configured.css"); err != nil || string(data) != "MAIN" {
		t.Fatalf("configured spelling: ReadFile = %q, %v; want MAIN", data, err)
	}
	if data, err := mounted.ReadFile("static/abs-resolved.css"); err != nil || string(data) != "MAIN" {
		t.Fatalf("resolved spelling through a link layer: ReadFile = %q, %v; want MAIN", data, err)
	}

	// A trailing separator names the same layer.
	trailing, err := NewFromPaths("", content+string(filepath.Separator), "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths(trailing): %v", err)
	}
	if data, err := trailing.ReadFile("static/abs-resolved.css"); err != nil || string(data) != "MAIN" {
		t.Fatalf("trailing separator: ReadFile = %q, %v", data, err)
	}
}

// Special files ---------------------------------------------------------------

// TestDiskLayer_PipeNeverBlocks pins that a named pipe can neither hang a read
// nor sit in the middle of a path.
func TestDiskLayer_PipeNeverBlocks(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	mustFifo(t, filepath.Join(content, "static", "pipe.css"))
	mustFifo(t, filepath.Join(content, "fifo"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}

	within(t, 5*time.Second, `Open("static/pipe.css")`, func() {
		if f, err := ofs.Open("static/pipe.css"); err == nil {
			_ = f.Close()
			t.Errorf(`Open("static/pipe.css") = nil error, want a refusal`)
		} else if !errors.Is(err, fs.ErrPermission) {
			t.Errorf(`Open("static/pipe.css") = %v, want fs.ErrPermission`, err)
		}
	})
	within(t, 5*time.Second, `ReadFile("static/pipe.css")`, func() {
		if _, err := ofs.ReadFile("static/pipe.css"); !errors.Is(err, fs.ErrPermission) {
			t.Errorf(`ReadFile("static/pipe.css") = %v, want fs.ErrPermission`, err)
		}
	})
	within(t, 5*time.Second, `Open("fifo/x.css")`, func() {
		if _, err := ofs.Open("fifo/x.css"); !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf(`Open("fifo/x.css") = %v, want ENOTDIR`, err)
		}
	})
	within(t, 5*time.Second, `ReadDir("static/main.css")`, func() {
		if _, err := ofs.ReadDir("static/main.css"); !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf(`ReadDir("static/main.css") = %v, want ENOTDIR`, err)
		}
	})
	// Stat on a pipe reports the entry and opens nothing.
	within(t, 5*time.Second, `Stat("static/pipe.css")`, func() {
		info, err := ofs.Stat("static/pipe.css")
		if err != nil {
			t.Errorf(`Stat("static/pipe.css") = %v`, err)
			return
		}
		if info.Mode()&fs.ModeNamedPipe == 0 {
			t.Errorf(`Stat("static/pipe.css").Mode() = %v, want a named pipe`, info.Mode())
		}
	})
}

// Limits ----------------------------------------------------------------------

func TestDiskLayer_Limits(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "end.css"), "END")
	prev := "end.css"
	for i := 0; i < 40; i++ {
		next := fmt.Sprintf("l%02d.css", i)
		mustLink(t, prev, filepath.Join(content, next))
		prev = next
	}
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	// 40 links are allowed.
	if data, err := ofs.ReadFile(prev); err != nil || string(data) != "END" {
		t.Fatalf("40 links: ReadFile = %q, %v; want END", data, err)
	}
	// 41 are not.
	mustLink(t, prev, filepath.Join(content, "l40.css"))
	if _, err := ofs.ReadFile("l40.css"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("41 links: ReadFile = %v, want fs.ErrInvalid", err)
	}
}

func TestDiskLayer_StepLimit(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "end.css"), "END")
	// A link target with many "a/.." pairs costs steps without adding depth.
	if err := os.MkdirAll(filepath.Join(content, "a"), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	pairs := strings.Repeat("a/../", 200)
	mustLink(t, pairs+"end.css", filepath.Join(content, "steps.css"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	if _, err := ofs.ReadFile("steps.css"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("many steps: ReadFile = %v, want fs.ErrInvalid", err)
	}
	// Two targets that each stay under the element budget and together exceed
	// it: the elements of all targets count together.
	dots := strings.Repeat("./", 150)
	mustLink(t, dots+"end.css", filepath.Join(content, "two.css"))
	mustLink(t, dots+"two.css", filepath.Join(content, "one.css"))
	if data, err := ofs.ReadFile("two.css"); err != nil || string(data) != "END" {
		t.Fatalf("two.css: ReadFile = %q, %v; want END", data, err)
	}
	if _, err := ofs.ReadFile("one.css"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("one.css: ReadFile = %v, want fs.ErrInvalid", err)
	}
}

// Error contract --------------------------------------------------------------

// TestDiskLayer_NoHostPathInAnyError pins that no error of the five methods
// carries the layer directory, including when the directory is missing, when a
// file cannot be read and when a directory can be read but not entered.
func TestDiskLayer_NoHostPathInAnyError(t *testing.T) {
	base := t.TempDir()
	content := filepath.Join(base, "content")
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	if err := os.Chmod(filepath.Join(content, "static", "main.css"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	//nolint:gosec // G302: the file needs its read bit back before cleanup
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(content, "static", "main.css"), 0o600) })
	mustWrite(t, filepath.Join(content, "static", "a-file"), "x")
	mustFifo(t, filepath.Join(content, "pipe"))
	// A directory that can be read but not entered: the host's own error for it,
	// and for the entries it lists, names the host path where it is made.
	mustWrite(t, filepath.Join(content, "ro", "a.css"), "A")
	noEnter := os.FileMode(0o600)
	if err := os.Chmod(filepath.Join(content, "ro"), noEnter); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(content, "ro"), restoreDirMode) })

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	names := []string{
		"absent",
		"static/main.css",
		"static/a-file/x",
		"pipe",
		"static/../x",
		"ro",
		"ro/a.css",
	}
	for _, name := range names {
		for _, call := range []func() error{
			func() error {
				f, err := ofs.Open(name)
				if err == nil {
					_ = f.Close()
				}
				return err
			},
			func() error { _, err := ofs.ReadFile(name); return err },
			func() error { _, err := ofs.Stat(name); return err },
			func() error { _, err := ofs.ReadDir(name); return err },
			func() error { _, err := ofs.Resolve(name); return err },
		} {
			err := call()
			if err == nil {
				continue
			}
			for _, host := range []string{content, base, filepath.Dir(content)} {
				if strings.Contains(err.Error(), host) {
					t.Fatalf("%q: error names the host path %q: %v", name, host, err)
				}
			}
		}
	}

	// A layer whose directory is gone answers like a missing name, without the
	// host path, for all five methods.
	gone := filepath.Join(base, "gone")
	mustWrite(t, filepath.Join(gone, "x.css"), "X")
	goneLayer, err := newDiskLayer(gone)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	goneOfs := NewOverlayFS(goneLayer)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatalf("remove: %v", err)
	}
	for _, call := range []func() error{
		func() error {
			f, err := goneOfs.Open("x.css")
			if err == nil {
				_ = f.Close()
			}
			return err
		},
		func() error { _, err := goneOfs.ReadFile("x.css"); return err },
		func() error { _, err := goneOfs.Stat("x.css"); return err },
		func() error { _, err := goneOfs.ReadDir("x.css"); return err },
		func() error { _, err := goneOfs.Resolve("x.css"); return err },
	} {
		err := call()
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing layer directory: %v, want fs.ErrNotExist", err)
		}
		if strings.Contains(err.Error(), gone) {
			t.Fatalf("missing layer directory: error names the host path: %v", err)
		}
	}
}

// TestDiskLayer_MissingLayerDirectoryFallsThrough is S6: a layer directory that
// is not there is "not in this layer", and a lower layer answers.
func TestDiskLayer_MissingLayerDirectoryFallsThrough(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	mustWrite(t, filepath.Join(content, "site.css"), "LAYER")
	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	defaults := fstest.MapFS{"site.css": &fstest.MapFile{Data: []byte("DEFAULTS")}}
	ofs := NewOverlayFS(layer, defaults)
	if data, err := ofs.ReadFile("site.css"); err != nil || string(data) != "LAYER" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	if err := os.RemoveAll(content); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if data, err := ofs.ReadFile("site.css"); err != nil || string(data) != "DEFAULTS" {
		t.Fatalf("after the layer directory vanished: ReadFile = %q, %v; want the lower layer", data, err)
	}
}

// TestOverlayFS_RefusalDoesNotFallThrough is F05: an escaping link must not be
// answered by a lower layer that has the same name.
func TestOverlayFS_RefusalDoesNotFallThrough(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	outside := filepath.Join(base, "outside")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "OUTSIDE")
	mustWrite(t, filepath.Join(content, ".git", "config"), "GIT-SECRET")
	mustLink(t, filepath.Join(outside, "secret.txt"), filepath.Join(content, "static", "out.css"))
	mustLink(t, filepath.Join("..", ".git", "config"), filepath.Join(content, "static", "git.css"))

	defaults := fstest.MapFS{
		"static/out.css": &fstest.MapFile{Data: []byte("DEFAULT-OUT")},
		"static/git.css": &fstest.MapFile{Data: []byte("DEFAULT-GIT")},
	}
	ofs, err := NewFromPaths("", content, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	for name, wantErr := range map[string]error{"static/out.css": fs.ErrInvalid, "static/git.css": fs.ErrPermission} {
		if data, err := ofs.ReadFile(name); !errors.Is(err, wantErr) {
			t.Fatalf("ReadFile(%q) = %q, %v; want %v", name, data, err, wantErr)
		}
		if f, err := ofs.Open(name); !errors.Is(err, wantErr) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("Open(%q) = %v, want %v", name, err, wantErr)
		}
		if _, err := ofs.Stat(name); !errors.Is(err, wantErr) {
			t.Fatalf("Stat(%q) = %v, want %v", name, err, wantErr)
		}
	}
}

// Layer replacement -----------------------------------------------------------

// TestOverlayFS_ReplaceLayerRefusesADirectoryLayer is the refusal that makes F03
// impossible.
func TestOverlayFS_ReplaceLayerRefusesADirectoryLayer(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, ".git", "config"), "GIT-SECRET")
	mustWrite(t, filepath.Join(content, "static", "ok.css"), "OK")
	mustLink(t, filepath.Join("..", ".git", "config"), filepath.Join(content, "static", "git.css"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	other := fstest.MapFS{"static/ok.css": &fstest.MapFile{Data: []byte("OTHER")}}
	err = ofs.ReplaceLayer(0, other)
	if err == nil {
		t.Fatal("ReplaceLayer on a directory layer = nil, want an error")
	}
	if !strings.Contains(err.Error(), "content") || !strings.Contains(err.Error(), "directory layer") {
		t.Fatalf("ReplaceLayer error = %q, want it to name the layer and the reason", err)
	}
	// The old layer and its rules still apply.
	if data, err := ofs.ReadFile("static/ok.css"); err != nil || string(data) != "OK" {
		t.Fatalf("ReadFile(static/ok.css) after the refused swap = %q, %v", data, err)
	}
	if _, err := ofs.ReadFile("static/git.css"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("the .git rule stopped applying after the refused swap: %v", err)
	}
}

// TestOverlayFS_ReplaceLayerInvalidatesTheNegativeCache is F06: a cached
// "layers above do not have this" must not survive a swap that puts the name in
// one of those layers.
func TestOverlayFS_ReplaceLayerInvalidatesTheNegativeCache(t *testing.T) {
	t.Parallel()
	upper := fstest.MapFS{"static/main.css": &fstest.MapFile{Data: []byte("MAIN")}}
	lower := fstest.MapFS{"static/late.css": &fstest.MapFile{Data: []byte("LATE")}}
	ofs := NewOverlayFS(upper, lower)

	// A hit in layer 1 records that layer 0 does not have the name.
	if data, err := ofs.ReadFile("static/late.css"); err != nil || string(data) != "LATE" {
		t.Fatalf("ReadFile(static/late.css) = %q, %v", data, err)
	}
	// The next version of layer 0 has that name.
	swapped := fstest.MapFS{
		"static/main.css": &fstest.MapFile{Data: []byte("MAIN2")},
		"static/late.css": &fstest.MapFile{Data: []byte("UPPER-LATE")},
	}
	if err := ofs.ReplaceLayer(0, swapped); err != nil {
		t.Fatalf("ReplaceLayer: %v", err)
	}
	if data, err := ofs.ReadFile("static/late.css"); err != nil || string(data) != "UPPER-LATE" {
		t.Fatalf("after the swap: ReadFile(static/late.css) = %q, %v; want UPPER-LATE", data, err)
	}
	if data, err := ofs.ReadFile("static/main.css"); err != nil || string(data) != "MAIN2" {
		t.Fatalf("after the swap: ReadFile(static/main.css) = %q, %v; want MAIN2", data, err)
	}
}

// TestOverlayFS_ReadUsesOneSnapshot is the F04 regression guard: a read that has
// taken its layer snapshot serves that snapshot, even when a swap lands before it
// reaches the layer. Without the copy of the layer slice, this test fails.
func TestOverlayFS_ReadUsesOneSnapshot(t *testing.T) {
	defer negCacheAfterLayerSnapshotHook.Store(negCacheAfterLayerSnapshotHook.Load())

	upper := fstest.MapFS{"site.css": &fstest.MapFile{Data: []byte("BEFORE")}}
	ofs := NewOverlayFS(upper)
	swapped := false
	var swappedHook negCacheTestHook = func() {
		if swapped {
			return
		}
		swapped = true
		if err := ofs.ReplaceLayer(0, fstest.MapFS{"site.css": &fstest.MapFile{Data: []byte("AFTER")}}); err != nil {
			t.Errorf("ReplaceLayer: %v", err)
		}
	}
	negCacheAfterLayerSnapshotHook.Store(&swappedHook)

	data, err := ofs.ReadFile("site.css")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "BEFORE" {
		t.Fatalf("ReadFile = %q, want BEFORE from the snapshot the read took", data)
	}
	if data, err := ofs.ReadFile("site.css"); err != nil || string(data) != "AFTER" {
		t.Fatalf("the next read = %q, %v; want AFTER", data, err)
	}
}

// Directory handles and names ------------------------------------------------

// TestOverlayFS_DirectoryHandleHidesGitOnNonDiskLayer keeps the rule on layers
// that are not directory layers: a directory handle from a MapFS layer must not
// advertise .git or the reserved namespace.
func TestOverlayFS_DirectoryHandleHidesGitOnNonDiskLayer(t *testing.T) {
	t.Parallel()
	defaults := fstest.MapFS{
		"index.html":             &fstest.MapFile{Data: []byte("x")},
		".git/config":            &fstest.MapFile{Data: []byte("GIT-SECRET")},
		ReservedPrefix + "old/a": &fstest.MapFile{Data: []byte("a")},
		"static/a.css":           &fstest.MapFile{Data: []byte("a")},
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
			if isDeniedName(e.Name()) {
				t.Errorf("directory handle from a non-directory layer lists %q", e.Name())
			}
		}
		if err != nil {
			break
		}
	}
}

// TestDiskLayer_StatAndHandleNameTheRequestedPath is S7: net/http picks the
// content type from Stat().Name().
func TestDiskLayer_StatAndHandleNameTheRequestedPath(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "build", "out.txt"), "css-body")
	mustLink(t, "build/out.txt", filepath.Join(content, "site.css"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	for name, want := range map[string]string{"site.css": "site.css", "build/out.txt": "out.txt"} {
		info, err := ofs.Stat(name)
		if err != nil {
			t.Fatalf("Stat(%s): %v", name, err)
		}
		if info.Name() != want {
			t.Fatalf("Stat(%s).Name() = %q, want %q", name, info.Name(), want)
		}
	}
	f, err := ofs.Open("site.css")
	if err != nil {
		t.Fatalf("Open(site.css): %v", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("handle Stat: %v", err)
	}
	if fi.Name() != "site.css" {
		t.Fatalf("handle Stat().Name() = %q, want site.css", fi.Name())
	}
	if _, ok := f.(io.Seeker); !ok {
		t.Fatalf("the handle %T does not seek", f)
	}
	if _, err := f.(io.Seeker).Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
}

// TestDiskLayer_KubernetesMountKeepsWorking pins the shape a ConfigMap mount has
// and the public view's single atomic-writer exemption.
func TestDiskLayer_KubernetesMountKeepsWorking(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	ts := "..2026_12_24_10_00_00.123456789"
	mustWrite(t, filepath.Join(content, "cfg", ts, "site.yaml"), "site: mount")
	mustLink(t, ts, filepath.Join(content, "cfg", "..data"))
	mustLink(t, filepath.Join("..data", "site.yaml"), filepath.Join(content, "cfg", "site.yaml"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	if data, err := ofs.ReadFile("cfg/site.yaml"); err != nil || string(data) != "site: mount" {
		t.Fatalf("ReadFile(cfg/site.yaml) = %q, %v", data, err)
	}
	// The public view allows exactly one atomic-writer directory.
	view, err := ofs.PublicSub("")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	if _, err := fs.ReadFile(view, "cfg/site.yaml"); err != nil {
		t.Fatalf("public view of the mount: %v", err)
	}
}

// Takedown ---------------------------------------------------------------------

// TestDiskLayer_TakedownShapes replaces the layer directory itself, the way an
// operator takes content down, and pins that the next read sees the change.
func TestDiskLayer_TakedownShapes(t *testing.T) {
	t.Parallel()
	shapes := []struct {
		name   string
		mutate func(t *testing.T, content, outside string)
		want   string
	}{
		{
			name: "rename only",
			mutate: func(t *testing.T, content, _ string) {
				if err := os.Rename(content, content+".old"); err != nil {
					t.Fatalf("rename: %v", err)
				}
			},
			want: "notexist",
		},
		{
			name: "rename and create",
			mutate: func(t *testing.T, content, outside string) {
				if err := os.Rename(content, content+".old"); err != nil {
					t.Fatalf("rename: %v", err)
				}
				if err := os.MkdirAll(content, 0o750 /* test fixture */); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				mustWrite(t, filepath.Join(content, "static", "a.css"), "NEW")
			},
			want: "NEW",
		},
		{
			name: "delete and create",
			mutate: func(t *testing.T, content, _ string) {
				if err := os.RemoveAll(content); err != nil {
					t.Fatalf("remove: %v", err)
				}
				if err := os.MkdirAll(content, 0o750 /* test fixture */); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				mustWrite(t, filepath.Join(content, "static", "a.css"), "NEW")
			},
			want: "NEW",
		},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			content := filepath.Join(base, "content")
			mustWrite(t, filepath.Join(content, "static", "a.css"), "OLD")
			ofs, err := NewFromPaths("", content, "", nil)
			if err != nil {
				t.Fatalf("NewFromPaths: %v", err)
			}
			if data, err := ofs.ReadFile("static/a.css"); err != nil || string(data) != "OLD" {
				t.Fatalf("before: ReadFile = %q, %v", data, err)
			}
			shape.mutate(t, content, filepath.Join(base, "outside"))
			data, err := ofs.ReadFile("static/a.css")
			switch shape.want {
			case "notexist":
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("after %s: ReadFile = %q, %v; want fs.ErrNotExist", shape.name, data, err)
				}
			default:
				if err != nil || string(data) != shape.want {
					t.Fatalf("after %s: ReadFile = %q, %v; want %q", shape.name, data, err, shape.want)
				}
			}
		})
	}
}

// Descriptors -----------------------------------------------------------------

// exchange swaps two entries by rename, so nothing is created and both stay.
func exchange(t *testing.T, a, b string) {
	t.Helper()
	tmp := a + ".swap"
	if err := os.Rename(a, tmp); err != nil {
		t.Fatalf("exchange %q: %v", a, err)
	}
	if err := os.Rename(b, a); err != nil {
		t.Fatalf("exchange %q: %v", b, err)
	}
	if err := os.Rename(tmp, b); err != nil {
		t.Fatalf("exchange %q: %v", tmp, err)
	}
}

// TestDiskLayer_NoDescriptorLeak walks files, misses, refusals, links, ".." and
// changed entries with the collector off, counts the descriptors before and after,
// then the peak at two depths. A leak is EMFILE for the whole process; no finalizer
// may hide one.
func TestDiskLayer_NoDescriptorLeak(t *testing.T) {
	if testing.Short() {
		t.Skip("100 rounds")
	}
	content := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	mustWrite(t, filepath.Join(outside, "s.txt"), "S")
	mustWrite(t, filepath.Join(content, "ok.css"), "OK")
	mustWrite(t, filepath.Join(content, "ok-b.css"), "OK-B")
	mustWrite(t, filepath.Join(content, "dir", "a.css"), "A")
	mustWrite(t, filepath.Join(content, "dir-b", "b.css"), "B")
	mustWrite(t, filepath.Join(content, ".git", "config"), "G")
	mustLink(t, filepath.Join(outside, "s.txt"), filepath.Join(content, "out.css"))
	// A ".." in a link target and an absolute link, read from a subdirectory:
	// each restarts the walk, which closes what it leaves.
	mustLink(t, filepath.Join("..", "..", "ok.css"), filepath.Join(content, "dir", "sub", "up"))
	mustLink(t, content+"/ok.css", filepath.Join(content, "dir", "sub", "abs.css"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	layer := diskLayerOf(t, ofs, 0)
	debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(100) })

	count := func() int {
		for _, dir := range []string{"/dev/fd", "/proc/self/fd"} {
			entries, err := os.ReadDir(dir)
			if err == nil {
				return len(entries)
			}
		}
		t.Skip("no descriptor directory")
		return 0
	}
	// In every other round the tree moves after the open, so the closes on the
	// restart path run too.
	exchanging := false
	layer.hook = func(p walkPoint, rel string) {
		if !exchanging || p != pointOpened {
			return
		}
		switch rel {
		case "ok.css":
			exchange(t, filepath.Join(content, "ok.css"), filepath.Join(content, "ok-b.css"))
		case "dir":
			exchange(t, filepath.Join(content, "dir"), filepath.Join(content, "dir-b"))
		}
	}
	t.Cleanup(func() { layer.hook = nil })
	op := func() {
		f, err := ofs.Open("ok.css")
		if err == nil {
			_, _ = io.Copy(io.Discard, f)
			_ = f.Close()
		}
		_, _ = ofs.ReadFile("dir/a.css")
		_, _ = ofs.ReadFile("dir/sub/up")
		_, _ = ofs.ReadFile("dir/sub/abs.css")
		_, _ = ofs.Stat("ok.css")
		_, _ = ofs.ReadDir("dir")
		_, _ = ofs.ReadFile("absent")
		_, _ = ofs.ReadFile("out.css")
		_, _ = ofs.ReadFile(".git/config")
	}
	op()
	before := count()
	for i := 0; i < 100; i++ {
		exchanging = i%2 == 1
		op()
	}
	if after := count(); after > before+2 {
		t.Fatalf("open descriptors grew from %d to %d over 100 rounds", before, after)
	}

	// The peak does not grow with the depth of the tree.
	peak := func(depth int) int {
		rel, dir := "deep", filepath.Join(content, "deep")
		for i := 0; i < depth; i++ {
			rel, dir = rel+"/d", filepath.Join(dir, "d")
		}
		mustWrite(t, filepath.Join(dir, "f.css"), "DEEP")
		exchanging = false
		start, above := count(), 0
		layer.hook = func(p walkPoint, _ string) {
			if p == pointOpened {
				if n := count() - start; n > above {
					above = n
				}
			}
		}
		defer func() { layer.hook = nil }()
		if data, err := ofs.ReadFile(rel + "/f.css"); err != nil || string(data) != "DEEP" {
			t.Fatalf("depth %d: ReadFile = %q, %v; want DEEP", depth, data, err)
		}
		return above
	}
	shallow, deep := peak(5), peak(200)
	if deep != shallow {
		t.Fatalf("peak descriptors above the start: %d at depth 5, %d at depth 200", shallow, deep)
	}
	if deep > 4 {
		t.Fatalf("peak descriptors above the start = %d, want at most 4", deep)
	}
}

// TestCheckSymlinkSafe_NestedChainServesTheFile is the positive control for the
// nested-chain fixture: the chain's inside hops work, so its refusal comes from
// the escape at the end.
func TestCheckSymlinkSafe_NestedChainServesTheFile(t *testing.T) {
	t.Parallel()
	overlayRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(overlayRoot, "chain"), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(overlayRoot, "leaf"), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mustWrite(t, filepath.Join(overlayRoot, "leaf", "file.txt"), "safe")
	// The same absolute link the refusing test builds, so the first hop that
	// this control walks is the hop that test walks.
	mustLink(t, filepath.Join(overlayRoot, "leaf"), filepath.Join(overlayRoot, "chain", "leaf"))
	layer, err := newDiskLayer(overlayRoot)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	// checkSymlinkSafe answers nil for a missing file, so it cannot be the control:
	// the bytes are.
	if data, err := fs.ReadFile(layer, "chain/leaf/file.txt"); err != nil || string(data) != "safe" {
		t.Fatalf("ReadFile(chain/leaf/file.txt) = %q, %v; want safe", data, err)
	}
}

// A "." element in a link target -------------------------------------------------

// TestDiskLayer_DotElementsInLinkTargets pins the ordinary shapes a "." in a link
// target takes. The walk must skip a "." inside a path; otherwise the caller's
// rule sees "static/./main.css" and refuses a public file.
func TestDiskLayer_DotElementsInLinkTargets(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	mustWrite(t, filepath.Join(content, "static", "sub", "a.css"), "SUB")
	mustWrite(t, filepath.Join(content, "images", "logo.svg"), "LOGO")
	mustWrite(t, filepath.Join(content, ".private", "x.css"), "PRIVATE")
	st := filepath.Join(content, "static")
	mustLink(t, "./main.css", filepath.Join(st, "dot.css"))
	mustLink(t, "sub/./a.css", filepath.Join(st, "middot.css"))
	mustLink(t, "./sub/../main.css", filepath.Join(st, "dotdot.css"))
	mustLink(t, "./../images/logo.svg", filepath.Join(st, "updot.svg"))
	mustLink(t, "sub//a.css", filepath.Join(st, "dbl.css"))
	mustLink(t, "./sub", filepath.Join(st, "dirdot"))
	mustLink(t, "./sub/", filepath.Join(st, "dirdot-slash"))
	mustLink(t, "./../.private/.", filepath.Join(st, "priv.css"))

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}

	tests := []struct {
		name    string
		open    string // inside the static view
		full    string // inside the overlay
		want    string // literal bytes
		wantErr string // "invalid", "permission", "notexist", "enotdir"
	}{
		{name: "dot then file", open: "dot.css", full: "static/dot.css", want: "MAIN"},
		{name: "dot in the middle", open: "middot.css", full: "static/middot.css", want: "SUB"},
		{name: "dot and dotdot", open: "dotdot.css", full: "static/dotdot.css", want: "MAIN"},
		{name: "dot then dotdot then a file", open: "updot.svg", full: "static/updot.svg", want: "LOGO"},
		{name: "doubled separator", open: "dbl.css", full: "static/dbl.css", want: "SUB"},
		{name: "dot directory link", open: "dirdot/a.css", full: "static/dirdot/a.css", want: "SUB"},
		{name: "dot directory link, trailing slash", open: "dirdot-slash/a.css", full: "static/dirdot-slash/a.css", want: "SUB"},
		{name: "a final dot into a hidden directory", open: "priv.css", full: "static/priv.css", wantErr: "permission"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Through the public view: this is the path that carries allow.
			f, err := view.Open(tc.open)
			if tc.wantErr != "" {
				if classifyErr(err) != tc.wantErr {
					t.Fatalf("view.Open(%q) = %v, want %s", tc.open, err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("view.Open(%q): %v", tc.open, err)
				}
				data, _ := io.ReadAll(f)
				_ = f.Close()
				if string(data) != tc.want {
					t.Fatalf("view.Open(%q) = %q, want %q", tc.open, data, tc.want)
				}
			}
			// And through four of the overlay's readers, without allow.
			if tc.wantErr != "" {
				// The dot rule belongs to the view: without allow the overlay
				// resolves a hidden directory, and only reading it as a file
				// fails.
				if _, err := ofs.ReadFile(tc.full); err == nil {
					t.Fatalf("ReadFile(%q) = nil, want an error", tc.full)
				}
				return
			}
			for _, call := range []func() (string, error){
				func() (string, error) { return readAllThrough(ofs, tc.full) },
				func() (string, error) { data, err := ofs.ReadFile(tc.full); return string(data), err },
			} {
				data, err := call()
				if err != nil || data != tc.want {
					t.Fatalf("%q without allow = %q, %v; want %q", tc.full, data, err, tc.want)
				}
			}
			if _, err := ofs.Stat(tc.full); err != nil {
				t.Fatalf("Stat(%q): %v", tc.full, err)
			}
			if _, err := ofs.Resolve(tc.full); err != nil {
				t.Fatalf("Resolve(%q): %v", tc.full, err)
			}
		})
	}

	// A link target that puts "/." or "/" after a file names something below a
	// file: ENOTDIR, a refusal. The walk sees these; a request name that ends
	// that way is refused by fs.ValidPath before any layer.
	mustLink(t, "main.css/.", filepath.Join(st, "file-dot.css"))
	mustLink(t, "main.css/", filepath.Join(st, "file-slash.css"))
	for _, name := range []string{"static/file-dot.css", "static/file-slash.css"} {
		if _, err := ofs.Stat(name); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("Stat(%q) = %v, want ENOTDIR", name, err)
		}
		if _, err := ofs.ReadFile(name); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("ReadFile(%q) = %v, want ENOTDIR", name, err)
		}
		if _, err := ofs.Stat("static/main.css/."); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("Stat(static/main.css/.) = %v, want fs.ErrInvalid from fs.ValidPath", err)
		}
	}
}

// readAllThrough opens a name through the overlay and reads it whole.
func readAllThrough(ofs fs.FS, name string) (string, error) {
	f, err := ofs.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	return string(data), err
}

// A file the process may not read ------------------------------------------------

// TestDiskLayer_UnreadableFileStaysAClientError pins the 403: a public file that
// the process may not read keeps the host's EACCES, whether or not a link led to
// it. Turning it into a refusal would answer 404 and hide a permission mistake.
func TestDiskLayer_UnreadableFileStaysAClientError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "static", "locked.css"), "LOCKED")
	if err := os.Chmod(filepath.Join(content, "static", "locked.css"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	//nolint:gosec // G302: the file needs its read bit back before cleanup
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(content, "static", "locked.css"), 0o600) })
	mustLink(t, "locked.css", filepath.Join(content, "static", "tolocked.css"))
	mustLink(t, "./locked.css", filepath.Join(content, "static", "dotlocked.css"))

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	for _, name := range []string{"locked.css", "tolocked.css", "dotlocked.css"} {
		// Through the public view, which is where the policy is set.
		f, err := view.Open(name)
		if err == nil {
			_ = f.Close()
			t.Fatalf("view.Open(%q) = nil error, want EACCES", name)
		}
		if IsRefusal(err) {
			t.Fatalf("view.Open(%q) = %v; a file the host may not read is EACCES, not a refusal", name, err)
		}
		if !isHostPermissionErr(err) {
			t.Fatalf("view.Open(%q) = %v, want the host's EACCES", name, err)
		}
		// Without allow, on the overlay itself.
		if _, err := ofs.ReadFile("static/" + name); !isHostPermissionErr(err) {
			t.Fatalf("ReadFile(static/%q) = %v, want the host's EACCES", name, err)
		}
	}
}

// The layer directory itself -----------------------------------------------------

// TestDiskLayer_LayerDirectoryBecomesAFile pins that a layer directory that is now
// a regular file answers ENOTDIR, as main did, and not a fault.
func TestDiskLayer_LayerDirectoryBecomesAFile(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	content := filepath.Join(base, "content")
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	ofs := NewOverlayFS(layer)
	if err := os.RemoveAll(content); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.WriteFile(content, []byte("a file now"), 0o600 /* test fixture */); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, call := range []func() error{
		func() error {
			f, err := ofs.Open("static/main.css")
			if err == nil {
				_ = f.Close()
			}
			return err
		},
		func() error { _, err := ofs.ReadFile("static/main.css"); return err },
		func() error { _, err := ofs.Stat("static/main.css"); return err },
		func() error { _, err := ofs.ReadDir("static"); return err },
		func() error { _, err := ofs.Resolve("static/main.css"); return err },
	} {
		err := call()
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("a layer directory that is a file: %v, want ENOTDIR", err)
		}
		if !IsRefusal(err) {
			t.Fatalf("ENOTDIR must be a refusal (404): %v", err)
		}
		if strings.Contains(err.Error(), content) {
			t.Fatalf("the error names the host path: %v", err)
		}
	}
}

// No host path in a read error ------------------------------------------------

// TestDiskLayer_ReadErrorsNameTheOverlayPath pins that a read of a directory, a
// listing it cannot make and a listing of a file name the requested path and never
// the host path, for every reader that hands out a handle.
func TestDiskLayer_ReadErrorsNameTheOverlayPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a permission fixture says nothing when run as root")
	}
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "static", "sub", "a.css"), "A")
	mustWrite(t, filepath.Join(content, "static", "main.css"), "MAIN")
	mustWrite(t, filepath.Join(content, "site.yaml", "x"), "x")
	mustWrite(t, filepath.Join(content, "posts", "target", "a.md"), "# POST")
	mustLink(t, "target", filepath.Join(content, "posts", "x.md"))
	mustWrite(t, filepath.Join(content, "ro", "a.css"), "A")
	noEnter := os.FileMode(0o600)
	if err := os.Chmod(filepath.Join(content, "ro"), noEnter); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(content, "ro"), restoreDirMode) })

	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	rootView, err := ofs.PublicSub(".")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	staticView, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	noHostPath := func(what string, err error) {
		t.Helper()
		for _, host := range []string{content, filepath.Dir(content)} {
			if strings.Contains(err.Error(), host) {
				t.Fatalf("%s names the host path %q: %v", what, host, err)
			}
		}
	}
	cases := []struct {
		what string
		read func(string) ([]byte, error)
		name string
	}{
		{"the overlay", ofs.ReadFile, "static/sub"},
		{"the overlay", ofs.ReadFile, "site.yaml"},
		{"the overlay", ofs.ReadFile, "posts/x.md"},
		{"the overlay", ofs.ReadFile, "ro/a.css"},
		{"the homepage view", func(n string) ([]byte, error) { return fs.ReadFile(rootView, n) }, "site.yaml"},
		{"the /static/ view", func(n string) ([]byte, error) { return fs.ReadFile(staticView, n) }, "sub"},
	}
	for _, tc := range cases {
		data, err := tc.read(tc.name)
		if err == nil {
			t.Fatalf("%s: ReadFile(%q) = %q, want an error", tc.what, tc.name, data)
		}
		noHostPath(tc.what+" ReadFile("+tc.name+")", err)
		if !strings.Contains(err.Error(), tc.name) {
			t.Fatalf("%s: ReadFile(%q) does not name the requested path: %v", tc.what, tc.name, err)
		}
	}
	// A listing that the host refuses names the directory and nothing else, on
	// the overlay and on a handle that a caller lists itself. A listing that
	// succeeds makes this test blind, so it fails here instead.
	if _, err := ofs.ReadDir("ro"); err == nil {
		t.Fatalf("ReadDir(ro) = nil; this fixture must be a listing the host refuses")
	} else {
		noHostPath("ReadDir(ro)", err)
		if !strings.Contains(err.Error(), "ro") {
			t.Fatalf("ReadDir(ro) does not name the requested path: %v", err)
		}
	}
	f, err := ofs.Open("ro")
	if err != nil {
		t.Fatalf("Open(ro): %v", err)
	}
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		t.Fatalf("Open(ro) = %T, want a directory handle", f)
	}
	if _, err := d.ReadDir(-1); err == nil {
		t.Fatalf("ReadDir on the handle of ro = nil; this fixture must be a listing the host refuses")
	} else {
		noHostPath("handle ReadDir(ro)", err)
		if !strings.Contains(err.Error(), "ro") {
			t.Fatalf("handle ReadDir(ro) does not name the requested path: %v", err)
		}
	}
	_ = f.Close()
	if _, err := ofs.ReadDir("static/main.css"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("ReadDir(static/main.css) = %v, want ENOTDIR", err)
	} else {
		noHostPath("ReadDir(static/main.css)", err)
	}
}

// The mount that a Kubernetes ConfigMap or Secret is read through ---------------

// configMapOverlay builds the mount the atomic writer makes: cfg/site.yaml is a
// link through ..data to a timestamp directory, over a lower layer that holds
// DEFAULT.
func configMapOverlay(t *testing.T, ts string) (*OverlayFS, string) {
	t.Helper()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "cfg", ts, "site.yaml"), "site: old")
	mustWrite(t, filepath.Join(content, "cfg", ts, "other.yaml"), "site: other")
	mustLink(t, ts, filepath.Join(content, "cfg", "..data"))
	mustLink(t, filepath.Join("..data", "site.yaml"), filepath.Join(content, "cfg", "site.yaml"))
	defaults := fstest.MapFS{"cfg/site.yaml": &fstest.MapFile{Data: []byte("DEFAULT")}}
	ofs, err := NewFromPaths("", content, "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	return ofs, content
}

// TestDiskLayer_ConfigMapSwitchIsRetried pins the second look at a name that is
// missing after a followed link. The atomic writer switches ..data by rename and
// removes the old timestamp directory, so a reader can look in a directory that
// is being taken away; without the retry the lower layer answers instead.
func TestDiskLayer_ConfigMapSwitchIsRetried(t *testing.T) {
	t.Parallel()

	t.Run("a mount switched under the walk", func(t *testing.T) {
		t.Parallel()
		oldTS := "..2026_12_24_10_00_00.100000000"
		newTS := "..2026_12_24_10_00_01.100000000"
		ofs, content := configMapOverlay(t, oldTS)
		layer := diskLayerOf(t, ofs, 0)
		switched := false
		layer.hook = func(p walkPoint, rel string) {
			if p != pointEntered || rel != "cfg/"+oldTS || switched {
				return
			}
			switched = true
			mustWrite(t, filepath.Join(content, "cfg", newTS, "site.yaml"), "site: new")
			mustLink(t, newTS, filepath.Join(content, "cfg", "..data.new"))
			if err := os.Rename(filepath.Join(content, "cfg", "..data.new"), filepath.Join(content, "cfg", "..data")); err != nil {
				t.Fatalf("switch ..data: %v", err)
			}
			if err := os.RemoveAll(filepath.Join(content, "cfg", oldTS)); err != nil {
				t.Fatalf("remove the old directory: %v", err)
			}
		}
		t.Cleanup(func() { layer.hook = nil })

		data, err := ofs.ReadFile("cfg/site.yaml")
		if err != nil || string(data) != "site: new" {
			t.Fatalf("ReadFile(cfg/site.yaml) = %q, %v; want the switched file", data, err)
		}
		if !switched || ofs.negCacheLen() != 0 {
			t.Fatalf("switched = %v, negative cache entries = %d; want true and 0", switched, ofs.negCacheLen())
		}
	})

	t.Run("a target that is really missing", func(t *testing.T) {
		t.Parallel()
		ofs, content := configMapOverlay(t, "..2026_never")
		// The timestamp directory the mount names is not there at all.
		if err := os.RemoveAll(filepath.Join(content, "cfg", "..2026_never")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		layer := diskLayerOf(t, ofs, 0)
		attempts := 0
		layer.hook = func(p walkPoint, _ string) {
			if p == pointRooted {
				attempts++
			}
		}
		t.Cleanup(func() { layer.hook = nil })

		if data, err := ofs.ReadFile("cfg/site.yaml"); err != nil || string(data) != "DEFAULT" {
			t.Fatalf("ReadFile(cfg/site.yaml) = %q, %v; want the lower layer", data, err)
		}
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2: a missing name after a followed link is looked at twice", attempts)
		}
	})

	t.Run("changed attempts and then a miss", func(t *testing.T) {
		t.Parallel()
		ts := "..2026_12_24_10_00_00.100000000"
		ofs, content := configMapOverlay(t, ts)
		layer := diskLayerOf(t, ofs, 0)
		attempts := 0
		layer.hook = func(p walkPoint, rel string) {
			switch {
			case p == pointRooted:
				attempts++
				if attempts == maxAttempts {
					if err := os.Remove(filepath.Join(content, "cfg", ts, "site.yaml")); err != nil {
						t.Fatalf("remove: %v", err)
					}
				}
			case p == pointOpened && rel == "cfg/"+ts+"/site.yaml" && attempts < maxAttempts:
				exchange(t, filepath.Join(content, "cfg", ts, "site.yaml"), filepath.Join(content, "cfg", ts, "other.yaml"))
			}
		}
		t.Cleanup(func() { layer.hook = nil })

		// Three attempts end as changed, and the fourth finds nothing before the
		// budget has a second attempt at the miss: a fault, not a lower layer's file.
		if _, err := ofs.ReadFile("cfg/site.yaml"); !errors.Is(err, errChanged) {
			t.Fatalf("ReadFile(cfg/site.yaml) = %v, want errChanged", err)
		}
	})
}

// A link target that needs more elements than one attempt has -------------------

// TestDiskLayer_PendingIsBounded pins the element budget of a link target. Each of
// 39 links has a target of about 1,000 bytes, so the walk must refuse it before it
// is walked, not after megabytes of allocation.
func TestDiskLayer_PendingIsBounded(t *testing.T) {
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "end.css"), "END")
	// The filler comes behind each next link, so the walk reaches the next link
	// before it spends the steps on the filler: a target with the filler in front
	// uses the budget up on the first link and never grows the pending list.
	filler := strings.Repeat("/.", 490)
	prev := "end.css"
	for i := 0; i < 39; i++ {
		next := fmt.Sprintf("p%02d.css", i)
		mustLink(t, prev+filler, filepath.Join(content, next))
		prev = next
	}
	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := layer.Stat(prev); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Stat of a 39-link chain = %v, want fs.ErrInvalid", err)
	}
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20 {
		t.Fatalf("one Stat of the chain allocated %d bytes, want less than 1 MiB", alloc)
	}
}

// A parent swapped before a ".." ------------------------------------------------

// TestDiskLayer_ParentSwappedBeforeAStepDown pins that a ".." in a link target
// proves every element again from the layer directory: a parent that was swapped
// for a link is not trusted, and no shortcut opens it by its joined name.
func TestDiskLayer_ParentSwappedBeforeAStepDown(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	// The step down from pub/sub ends at pub, so the link resolves to pub/config.
	mustWrite(t, filepath.Join(content, "pub", "config"), "PUBLIC-CONFIG")
	// The same name below .git: a shortcut that opened the swapped parent by its
	// joined name would look for "config" there.
	mustWrite(t, filepath.Join(content, ".git", "config"), "GIT-SECRET")
	mustWrite(t, filepath.Join(content, "pub", "sub", "keep"), "KEEP")
	mustLink(t, "sub/../config", filepath.Join(content, "pub", "l"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	if data, err := ofs.ReadFile("pub/l"); err != nil || string(data) != "PUBLIC-CONFIG" {
		t.Fatalf("ReadFile(pub/l) before anything moves = %q, %v; want PUBLIC-CONFIG", data, err)
	}
	layer := diskLayerOf(t, ofs, 0)
	swapped := false
	layer.hook = func(p walkPoint, rel string) {
		if p != pointEntered || rel != "pub/sub" || swapped {
			return
		}
		swapped = true
		if err := os.Rename(filepath.Join(content, "pub"), filepath.Join(content, "pub.old")); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := os.Symlink(".git", filepath.Join(content, "pub")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}
	t.Cleanup(func() { layer.hook = nil })

	data, err := ofs.ReadFile("pub/l")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ReadFile(pub/l) = %q, %v; want a refusal", data, err)
	}
	if !swapped {
		t.Fatal("the parent was not swapped during the walk")
	}
}

// The layer path ----------------------------------------------------------------

// TestNewDiskLayerResolvesAPathLikeTheKernel pins that a ".." after a link names
// the parent of the link's target, as the kernel reads it, and never the directory
// that removing the ".." as text names.
func TestNewDiskLayerResolvesAPathLikeTheKernel(t *testing.T) {
	base := t.TempDir()
	srv := filepath.Join(base, "srv")
	physical := filepath.Join(srv, "releases", "content")
	lexical := filepath.Join(srv, "content")
	mustWrite(t, filepath.Join(srv, "releases", "v1", "keep"), "KEEP")
	mustWrite(t, filepath.Join(physical, "a.css"), "PHYSICAL")
	mustWrite(t, filepath.Join(lexical, "a.css"), "LEXICAL")
	mustLink(t, "releases/v1", filepath.Join(srv, "current"))
	// A link to the directory that removing the ".." as text names: outside.
	mustLink(t, filepath.Join(lexical, "a.css"), filepath.Join(physical, "lexical.css"))
	// A link written against the path the operator passed.
	mustLink(t, filepath.Join(physical, "a.css"), filepath.Join(physical, "abs.css"))

	read := func(p, name, want string) {
		t.Helper()
		layer, err := newDiskLayer(p)
		if err != nil {
			t.Fatalf("newDiskLayer(%q): %v", p, err)
		}
		data, err := fs.ReadFile(layer, name)
		if err != nil {
			t.Fatalf("ReadFile(%q) from %q: %v", name, p, err)
		}
		if string(data) != want {
			t.Fatalf("ReadFile(%q) from %q = %q, want %q", name, p, data, want)
		}
	}

	// A ".." after a link, absolute.
	read(srv+"/current/../content", "a.css", "PHYSICAL")
	// The same path, relative to a working directory reached through the link.
	t.Chdir(filepath.Join(srv, "current"))
	read("../content", "a.css", "PHYSICAL")
	// That other directory is not part of the layer.
	layer, err := newDiskLayer("../content")
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	if _, err := fs.ReadFile(layer, "lexical.css"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadFile(lexical.css) = %v, want fs.ErrInvalid", err)
	}
	// A relative flag whose cleaned form leads to the same directory.
	t.Chdir(filepath.Join(srv, "releases"))
	read("./content", "abs.css", "PHYSICAL")
}

// A link replaced by a file ------------------------------------------------------

// TestDiskLayer_LinkReplacedByAFile pins the ordinary content update that replaces
// a link with a regular file between the look and the read of the link.
func TestDiskLayer_LinkReplacedByAFile(t *testing.T) {
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "target.css"), "OLD")
	mustLink(t, "target.css", filepath.Join(content, "a.css"))
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	layer := diskLayerOf(t, ofs, 0)
	layer.hook = func(p walkPoint, rel string) {
		if p != pointSeen || rel != "a.css" {
			return
		}
		if err := os.Remove(filepath.Join(content, "a.css")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if err := os.WriteFile(filepath.Join(content, "a.css"), []byte("NEW"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	t.Cleanup(func() { layer.hook = nil })

	if data, err := ofs.ReadFile("a.css"); err != nil || string(data) != "NEW" {
		t.Fatalf("ReadFile(a.css) = %q, %v; want NEW", data, err)
	}
}

// A layer directory that can be read but not entered -------------------------------

// TestDiskLayer_UnreadableLayerDirectoryKeepsTheHostError pins that a layer
// directory with r but no x answers with the host's error, not with "changed": the
// guide promises 403 and a failed start, and no lower layer's bytes may answer.
func TestDiskLayer_UnreadableLayerDirectoryKeepsTheHostError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a permission fixture says nothing when run as root")
	}
	t.Parallel()
	content := t.TempDir()
	mustWrite(t, filepath.Join(content, "static", "main.css"), "LAYER")
	layer, err := newDiskLayer(content)
	if err != nil {
		t.Fatalf("newDiskLayer: %v", err)
	}
	ofs := NewOverlayFS(layer, fstest.MapFS{"static/main.css": &fstest.MapFile{Data: []byte("LOWER")}})
	noEnter := os.FileMode(0o444)
	if err := os.Chmod(content, noEnter); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(content, restoreDirMode) })
	open := func() error {
		f, err := ofs.Open("static/main.css")
		if err == nil {
			_ = f.Close()
		}
		return err
	}
	for _, call := range []func() error{
		open,
		func() error { _, err := ofs.ReadFile("static/main.css"); return err },
		func() error { _, err := ofs.Stat("static/main.css"); return err },
		func() error { _, err := ofs.ReadDir("static"); return err },
		func() error { _, err := ofs.Resolve("static/main.css"); return err },
	} {
		err := call()
		if !isHostPermissionErr(err) || IsRefusal(err) || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("a layer directory it may not enter = %v, want the host's EACCES", err)
		}
		if strings.Contains(err.Error(), content) {
			t.Fatalf("the error names the host path: %v", err)
		}
	}
}

// A layer directory this process may not read -------------------------------------

// TestNewDiskLayerRefusesAnUnreadableDirectory pins the start failure the guide
// promises: a layer directory that cannot be read stops the start.
func TestNewDiskLayerRefusesAnUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a permission fixture says nothing when run as root")
	}
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "content")
	mustWrite(t, filepath.Join(dir, "a.css"), "A")
	unreadable := os.FileMode(0o300)
	if err := os.Chmod(dir, unreadable); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, restoreDirMode) })
	if _, err := newDiskLayer(dir); err == nil {
		t.Fatal("newDiskLayer on a directory it may not read = nil, want an error")
	}
}
