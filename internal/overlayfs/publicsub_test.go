package overlayfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
)

const testAtomicTimestamp = "..2026_12_22_10_11_12.123456789"

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func linkTestFile(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

// staticContentView builds the content layer the T1 rows describe: a public tree
// plus every shape a committed link can take.
func staticContentView(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	writeTestFile(t, filepath.Join(root, "static/css/main.css"), "main")
	linkTestFile(t, "main.css", filepath.Join(root, "static/css/alias.css"))

	// A dotfile at the content root and one inside static/, reached by links.
	writeTestFile(t, filepath.Join(root, ".env"), "ROOT_SECRET")
	writeTestFile(t, filepath.Join(root, "static/.env"), "STATIC_SECRET")
	linkTestFile(t, "../../.env", filepath.Join(root, "static/media/brand.svg"))
	linkTestFile(t, "../.env", filepath.Join(root, "static/media/style.css.map"))

	// A link to a link to a dotfile.
	linkTestFile(t, "hop.css", filepath.Join(root, "static/chain.css"))
	linkTestFile(t, "../.env", filepath.Join(root, "static/hop.css"))

	// A link to a hidden directory.
	writeTestFile(t, filepath.Join(root, ".private/a.css"), "private")
	linkTestFile(t, "../.private", filepath.Join(root, "static/hidden"))

	// A link into .git and into the reserved namespace.
	writeTestFile(t, filepath.Join(root, ".git/config"), "[core]")
	linkTestFile(t, "../.git/config", filepath.Join(root, "static/gitcfg"))
	writeTestFile(t, filepath.Join(root, ".blogflow-old-1/x.css"), "parked")
	linkTestFile(t, "../.blogflow-old-1/x.css", filepath.Join(root, "static/parked.css"))

	// A link that escapes the layer.
	outside := filepath.Join(t.TempDir(), "outside.css")
	writeTestFile(t, outside, "outside")
	linkTestFile(t, outside, filepath.Join(root, "static/abs"))

	// A link whose target cannot be resolved, because a directory in the path
	// cannot be traversed. The mode is restored so TempDir cleanup works.
	writeTestFile(t, filepath.Join(root, "locked/file.css"), "locked")
	if err := os.Chmod(filepath.Join(root, "locked"), 0o000); err != nil {
		t.Fatalf("chmod locked: %v", err)
	}
	//nolint:gosec // G302: a directory needs its execute bit back before cleanup
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "locked"), 0o700) })
	linkTestFile(t, "../locked/file.css", filepath.Join(root, "static/locked.css"))

	// A committed directory named ..data, and a link through it. The exemption
	// covers the atomic writer's timestamp only, never ..data itself, even when
	// removing the element would give back exactly the requested name.
	writeTestFile(t, filepath.Join(root, "static/..data/a.css"), "committed")
	linkTestFile(t, "..data/a.css", filepath.Join(root, "static/data.css"))
	writeTestFile(t, filepath.Join(root, "static/..data/peek.css"), "committed")
	linkTestFile(t, "..data/peek.css", filepath.Join(root, "static/peek.css"))

	// A committed ..2026 directory, and a link through a timestamp-shaped
	// directory to a hidden file: neither is the exemption's shape.
	writeTestFile(t, filepath.Join(root, "static/..2026/a.css"), "near")
	linkTestFile(t, "..2026/a.css", filepath.Join(root, "static/near.css"))
	writeTestFile(t, filepath.Join(root, "static", testAtomicTimestamp, ".env"), "TS_SECRET")
	linkTestFile(t, testAtomicTimestamp+"/.env", filepath.Join(root, "static/ts.css"))

	// A Secret mount inside the layer: its files resolve through one timestamp
	// directory, so this link looks exempt but its target is not the name that
	// was asked for.
	writeTestFile(t, filepath.Join(root, "secrets", testAtomicTimestamp, "token"), "mounted")
	linkTestFile(t, testAtomicTimestamp, filepath.Join(root, "secrets/..data"))
	linkTestFile(t, "..data/token", filepath.Join(root, "secrets/token"))
	linkTestFile(t, "../secrets/token", filepath.Join(root, "static/secrettoken.txt"))

	// A link to a public name elsewhere in the layer: followed.
	writeTestFile(t, filepath.Join(root, "shared/up.css"), "up")
	linkTestFile(t, "../shared/up.css", filepath.Join(root, "static/up.css"))

	// A hidden directory the process may not enter: a hidden request name stays a
	// refusal even though the host would answer with its own permission error.
	writeTestFile(t, filepath.Join(root, "static/.noexec/x.css"), "x")
	if err := os.Chmod(filepath.Join(root, "static/.noexec"), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	//nolint:gosec // G302: a directory needs its execute bit back before cleanup
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "static/.noexec"), 0o750) })

	// A public file, for the baseline row.
	writeTestFile(t, filepath.Join(root, "static/plain.css"), "plain")

	// Every link above must resolve except the one whose parent cannot be
	// traversed; a dangling link would make its row prove nothing.
	checkFixtureLinks(t, root, "static/locked.css")

	return root
}

// checkFixtureLinks fails when a symlink in the tree does not resolve, unless it
// is listed in allow. A link that dangles by accident makes its row prove
// nothing: the refusal would come from absence rather than from the rule.
func checkFixtureLinks(t *testing.T, root string, allow ...string) {
	t.Helper()
	allowed := make(map[string]bool, len(allow))
	for _, name := range allow {
		allowed[filepath.ToSlash(name)] = true
	}
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // an unreadable fixture directory is a case under test
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		if allowed[filepath.ToSlash(rel)] {
			return nil
		}
		if _, statErr := os.Stat(p); statErr != nil { // follows the link
			t.Errorf("fixture link %s does not resolve: %v", rel, statErr)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk fixture: %v", walkErr)
	}
}

// staticDefaults returns the defaults layer: a lower-priority copy of a refused
// name (row 3 must not fall through to it), a public file and a hidden file.
func staticDefaults() fstest.MapFS {
	return fstest.MapFS{
		"static/js/app.js":       {Data: []byte("app")},
		"static/.hidden.css":     {Data: []byte("hidden")},
		"static/media/brand.svg": {Data: []byte("DEFAULT_BRAND")},
	}
}

// readPublic opens name through the view and returns its bytes.
func readPublic(t *testing.T, view fs.FS, name string) (string, error) {
	t.Helper()
	f, err := view.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// TestPublicSub_Open is the T1 table: every row opens through the real overlay
// and the public static view, on a real tree with real links.
func TestPublicSub_Open(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	content := staticContentView(t)
	ofs, err := NewFromPaths("", content, "", staticDefaults())
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}

	tests := []struct {
		name    string
		open    string
		want    string // expected body when wantErr is ""
		wantErr error  // fs.ErrPermission (refused) or fs.ErrInvalid (escape)
	}{
		{name: "1 public file", open: "css/main.css", want: "main"},
		{name: "2 link to a public file", open: "css/alias.css", want: "main"},
		{name: "3 link to the root dotfile", open: "media/brand.svg", wantErr: fs.ErrPermission},
		{name: "4 link to the static dotfile", open: "media/style.css.map", wantErr: fs.ErrPermission},
		{name: "5 link to a link to a dotfile", open: "chain.css", wantErr: fs.ErrPermission},
		{name: "6 link to a hidden directory", open: "hidden/a.css", wantErr: fs.ErrPermission},
		{name: "7 link into .git", open: "gitcfg", wantErr: fs.ErrPermission},
		{name: "8 link into the reserved namespace", open: "parked.css", wantErr: fs.ErrPermission},
		{name: "9 link outside the layer", open: "abs", wantErr: fs.ErrInvalid},
		{name: "10 link into an untraversable directory", open: "locked.css", wantErr: fs.ErrPermission},
		{name: "11 link through a committed ..data", open: "data.css", wantErr: fs.ErrPermission},
		{name: "11a link that ..data would exempt if any dot name were exempt", open: "peek.css", wantErr: fs.ErrPermission},
		{name: "12 link through a timestamp-shaped directory", open: "near.css", wantErr: fs.ErrPermission},
		{name: "13 timestamp directory holding a hidden file", open: "ts.css", wantErr: fs.ErrPermission},
		{name: "14a link through a Secret mount is not the requested name", open: "secrettoken.txt", wantErr: fs.ErrPermission},
		{name: "14 link to a public name elsewhere", open: "up.css", want: "up"},
		{name: "15 defaults file", open: "js/app.js", want: "app"},
		{name: "16 defaults hidden file", open: ".hidden.css", wantErr: fs.ErrPermission},
		{name: "17 hidden directory the host may not enter", open: ".noexec/x.css", wantErr: fs.ErrPermission},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, openErr := readPublic(t, view, tc.open)
			if tc.wantErr != nil {
				if openErr == nil {
					t.Fatalf("Open(%q) = %q, want %v", tc.open, got, tc.wantErr)
				}
				if !errors.Is(openErr, tc.wantErr) {
					t.Fatalf("Open(%q) error = %v, want %v", tc.open, openErr, tc.wantErr)
				}
				var errno syscall.Errno
				if errors.As(openErr, &errno) {
					t.Fatalf("Open(%q) error carries errno %v; a refusal must not", tc.open, errno)
				}
				// A refusal must not leak the bytes it refused, and row 3 must
				// not fall through to the lower layer either.
				if strings.Contains(got, "SECRET") || strings.Contains(got, "DEFAULT_BRAND") {
					t.Fatalf("Open(%q) leaked %q", tc.open, got)
				}
				return
			}
			if openErr != nil {
				t.Fatalf("Open(%q) error = %v, want %q", tc.open, openErr, tc.want)
			}
			if got != tc.want {
				t.Fatalf("Open(%q) = %q, want %q", tc.open, got, tc.want)
			}
		})
	}
}

// TestPublicSub_OpenReadsAFileItMayNotRead pins the other side of row 10: a link
// that resolves to a public path but whose target cannot be read reports the
// host's error (EACCES), not a refusal. The server turns that into 403.
func TestPublicSub_OpenReadsAFileItMayNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	content := t.TempDir()
	writeTestFile(t, filepath.Join(content, "static/locked.css"), "locked")
	if err := os.Chmod(filepath.Join(content, "static/locked.css"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	ofs, err := NewFromPaths("", content, "", staticDefaults())
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	err = func() error {
		f, openErr := view.Open("locked.css")
		if openErr != nil {
			return openErr
		}
		_ = f.Close()
		return nil
	}()
	if err == nil {
		t.Fatal("Open(locked.css) = nil error, want a permission error")
	}
	if IsRefusal(err) {
		t.Fatalf("Open(locked.css) = %v, classified as a refusal; an unreadable file is a host fault", err)
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) || (errno != syscall.EACCES && errno != syscall.EPERM) {
		t.Fatalf("Open(locked.css) error = %v, want EACCES or EPERM", err)
	}
}

// TestPublicSub_ConfigMapMounts is the K1-K5 table: a Kubernetes atomic-writer
// mount at the theme root, at static/ and at static/css/ resolves through one
// timestamp directory and is exempt exactly once.
func TestPublicSub_ConfigMapMounts(t *testing.T) {
	mkTimestamp := func(root string) string {
		dir := filepath.Join(root, testAtomicTimestamp)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		return dir
	}

	mountAtRoot := func(t *testing.T, body string) string {
		theme := t.TempDir()
		ts := mkTimestamp(theme)
		writeTestFile(t, filepath.Join(ts, "static/css/main.css"), body)
		linkTestFile(t, testAtomicTimestamp, filepath.Join(theme, "..data"))
		linkTestFile(t, "..data/static", filepath.Join(theme, "static"))
		return theme
	}

	t.Run("K1 mounted at the theme root", func(t *testing.T) {
		theme := mountAtRoot(t, "K1")
		ofs, err := NewFromPaths(theme, "", "", staticDefaults())
		if err != nil {
			t.Fatalf("NewFromPaths: %v", err)
		}
		view, err := ofs.PublicSub("static")
		if err != nil {
			t.Fatalf("PublicSub: %v", err)
		}
		if got, err := readPublic(t, view, "css/main.css"); err != nil || got != "K1" {
			t.Fatalf("Open(css/main.css) = %q, %v; want K1", got, err)
		}
	})

	t.Run("K2 mounted at static", func(t *testing.T) {
		theme := t.TempDir()
		ts := mkTimestamp(filepath.Join(theme, "static"))
		writeTestFile(t, filepath.Join(ts, "css/main.css"), "K2")
		linkTestFile(t, testAtomicTimestamp, filepath.Join(theme, "static/..data"))
		linkTestFile(t, "..data/css", filepath.Join(theme, "static/css"))

		ofs, err := NewFromPaths(theme, "", "", staticDefaults())
		if err != nil {
			t.Fatalf("NewFromPaths: %v", err)
		}
		view, err := ofs.PublicSub("static")
		if err != nil {
			t.Fatalf("PublicSub: %v", err)
		}
		if got, err := readPublic(t, view, "css/main.css"); err != nil || got != "K2" {
			t.Fatalf("Open(css/main.css) = %q, %v; want K2", got, err)
		}
	})

	t.Run("K3 mounted at static/css", func(t *testing.T) {
		theme := t.TempDir()
		ts := mkTimestamp(filepath.Join(theme, "static/css"))
		writeTestFile(t, filepath.Join(ts, "main.css"), "K3")
		linkTestFile(t, testAtomicTimestamp, filepath.Join(theme, "static/css/..data"))
		linkTestFile(t, "..data/main.css", filepath.Join(theme, "static/css/main.css"))

		ofs, err := NewFromPaths(theme, "", "", staticDefaults())
		if err != nil {
			t.Fatalf("NewFromPaths: %v", err)
		}
		view, err := ofs.PublicSub("static")
		if err != nil {
			t.Fatalf("PublicSub: %v", err)
		}
		if got, err := readPublic(t, view, "css/main.css"); err != nil || got != "K3" {
			t.Fatalf("Open(css/main.css) = %q, %v; want K3", got, err)
		}
	})

	t.Run("K4 the mount is swapped", func(t *testing.T) {
		theme := mountAtRoot(t, "old")
		ofs, err := NewFromPaths(theme, "", "", staticDefaults())
		if err != nil {
			t.Fatalf("NewFromPaths: %v", err)
		}
		view, err := ofs.PublicSub("static")
		if err != nil {
			t.Fatalf("PublicSub: %v", err)
		}
		if got, _ := readPublic(t, view, "css/main.css"); got != "old" {
			t.Fatalf("before the swap = %q, want old", got)
		}

		const next = "..2026_12_23_09_08_07.987654321"
		writeTestFile(t, filepath.Join(theme, next, "static/css/main.css"), "new")
		linkTestFile(t, next, filepath.Join(theme, "..data.next"))
		// The kubelet's swap: rename the new ..data over the old one, then drop
		// the payload it replaced.
		if err := os.Rename(filepath.Join(theme, "..data.next"), filepath.Join(theme, "..data")); err != nil {
			t.Fatalf("swap ..data: %v", err)
		}
		if err := os.RemoveAll(filepath.Join(theme, testAtomicTimestamp)); err != nil {
			t.Fatalf("remove old payload: %v", err)
		}
		if got, err := readPublic(t, view, "css/main.css"); err != nil || got != "new" {
			t.Fatalf("after the swap = %q, %v; want new", got, err)
		}
	})

	t.Run("K5 a hidden file inside the mount", func(t *testing.T) {
		theme := mountAtRoot(t, "K5")
		writeTestFile(t, filepath.Join(theme, testAtomicTimestamp, "static/.env"), "CM_SECRET")
		ofs, err := NewFromPaths(theme, "", "", staticDefaults())
		if err != nil {
			t.Fatalf("NewFromPaths: %v", err)
		}
		view, err := ofs.PublicSub("static")
		if err != nil {
			t.Fatalf("PublicSub: %v", err)
		}
		if got, err := readPublic(t, view, ".env"); err == nil {
			t.Fatalf("Open(.env) = %q, want a refusal", got)
		} else if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("Open(.env) error = %v, want fs.ErrPermission", err)
		}
	})
}

// TestCheckLayer_AbsentNameIsNotExist: with a policy set, a name no layer has
// must still report fs.ErrNotExist, not a nil check, so the caller can fall
// through to the next layer.
func TestCheckLayer_AbsentNameIsNotExist(t *testing.T) {
	content := t.TempDir()
	writeTestFile(t, filepath.Join(content, "static/css/main.css"), "main")
	ofs, err := NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	err = ofs.checkLayer(0, "static/absent.css", func(string) bool { return true }, true)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("checkLayer = %v, want fs.ErrNotExist", err)
	}
}

// TestOverlayReadFile_ConfigMapMountUnchanged: the resolved-path policy belongs to
// PublicSub. A config layer mounted from a ConfigMap still reads site.yaml through
// the plain overlay, which is how every shipped shape loads its configuration.
func TestOverlayReadFile_ConfigMapMountUnchanged(t *testing.T) {
	config := t.TempDir()
	ts := filepath.Join(config, testAtomicTimestamp)
	writeTestFile(t, filepath.Join(ts, "site.yaml"), "site:\n  title: T\n")
	linkTestFile(t, testAtomicTimestamp, filepath.Join(config, "..data"))
	linkTestFile(t, "..data/site.yaml", filepath.Join(config, "site.yaml"))

	ofs, err := NewFromPaths("", "", config, nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	data, err := ofs.ReadFile("site.yaml")
	if err != nil {
		t.Fatalf("ReadFile(site.yaml): %v", err)
	}
	if !strings.Contains(string(data), "title: T") {
		t.Fatalf("ReadFile(site.yaml) = %q", data)
	}
}

// TestWithoutCacheWrites: a view from WithoutCacheWrites serves the same file but
// records nothing in the overlay's negative cache, and the caller's own view still
// records. That is what keeps the static scan from pinning a lower layer.
func TestWithoutCacheWrites(t *testing.T) {
	content := t.TempDir()
	writeTestFile(t, filepath.Join(content, "static/css/lower.css"), "lower")
	theme := t.TempDir()
	if err := os.MkdirAll(filepath.Join(theme, "static/css"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	ofs, err := NewFromPaths(theme, content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}

	quietView := WithoutCacheWrites(view)
	quiet, err := quietView.Open("css/lower.css")
	if err != nil {
		t.Fatalf("quiet Open: %v", err)
	}
	_ = quiet.Close()
	assertNegCacheContains(t, ofs, "static/css/lower.css", false)

	loud, err := view.Open("css/lower.css")
	if err != nil {
		t.Fatalf("caller Open: %v", err)
	}
	_ = loud.Close()
	assertNegCacheContains(t, ofs, "static/css/lower.css", true)
}

// listingEntry is the fs.DirEntry stub IsAtomicWriterMount's contract test
// needs: the predicate reads Name and Type alone.
type listingEntry struct {
	name string
	typ  fs.FileMode
}

func (e listingEntry) Name() string      { return e.name }
func (e listingEntry) IsDir() bool       { return e.typ.IsDir() }
func (e listingEntry) Type() fs.FileMode { return e.typ.Type() }
func (e listingEntry) Info() (fs.FileInfo, error) {
	return nil, errors.New("listingEntry: Info is not used")
}

// TestIsAtomicWriterMountContract pins the exported mount predicate the static
// check and the content scan share, following TestIsDeniedEntryNameContract: a
// ..data symlink anywhere in the listing is a mount; a real ..data or
// ..<timestamp> directory beside no link is content.
func TestIsAtomicWriterMountContract(t *testing.T) {
	dir, sym, reg := fs.ModeDir, fs.ModeSymlink, fs.FileMode(0)
	rows := []struct {
		name    string
		entries []fs.DirEntry
		want    bool
	}{
		{"empty listing", nil, false},
		{"only a real ..data directory", []fs.DirEntry{listingEntry{"..data", dir}}, false},
		{"only a ..<timestamp> directory", []fs.DirEntry{listingEntry{testAtomicTimestamp, dir}}, false},
		{"..data as a symlink", []fs.DirEntry{listingEntry{"..data", sym}}, true},
		{"a mount's shape: real timestamp dir and a ..data symlink", []fs.DirEntry{
			listingEntry{testAtomicTimestamp, dir},
			listingEntry{"hello.md", reg},
			listingEntry{"..data", sym},
		}, true},
		{"..data as a regular file", []fs.DirEntry{listingEntry{"..data", reg}}, false},
	}
	for _, row := range rows {
		if got := IsAtomicWriterMount(row.entries); got != row.want {
			t.Errorf("IsAtomicWriterMount(%s) = %v, want %v", row.name, got, row.want)
		}
	}
}
