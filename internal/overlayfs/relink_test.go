package overlayfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
)

// A git-sync checkout is a directory that is named after the commit, in a
// directory beside the link git-sync switches.
const (
	relinkCommitA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	relinkCommitB = "8f5f0b4f2f0b6b0e6c8e1f3d5a7b9c1d3e5f7a90"
	relinkCommitC = "1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d"
)

// relinkTempDir returns a temporary directory with its links resolved: on macOS
// a temporary directory is itself behind a link.
func relinkTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temporary directory: %v", err)
	}
	return dir
}

// relinkCheckout writes a checkout named after hash into volume.
func relinkCheckout(t *testing.T, volume, hash string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(volume, ".worktrees", hash)
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	return dir
}

// relinkLinks writes symbolic links into a checkout.
func relinkLinks(t *testing.T, volume, hash string, links map[string]string) {
	t.Helper()
	dir := filepath.Join(volume, ".worktrees", hash)
	for name, target := range links {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
}

// relinkSwitch replaces the link atomically, as git-sync does: a new link under a
// temporary name, renamed over the destination.
func relinkSwitch(t *testing.T, link, target string) {
	t.Helper()
	tmp := link + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

// relinkOverlay builds the standard overlay whose content layer is
// volume/current, with the defaults layer answering DEFAULT.
func relinkOverlay(t *testing.T, volume string) *OverlayFS {
	t.Helper()
	defaults := fstest.MapFS{
		"posts/hello.md":     {Data: []byte("DEFAULT")},
		"posts/onlymd.md":    {Data: []byte("DEFAULT")},
		"posts/added.md":     {Data: []byte("DEFAULT")},
		"static/css/app.css": {Data: []byte("DEFAULT")},
	}
	ofs, err := NewFromPaths("", filepath.Join(volume, "current"), "", defaults)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	return ofs
}

func relinkSetup(t *testing.T) (volume string, ofs *OverlayFS) {
	t.Helper()
	volume = filepath.Join(relinkTempDir(t), "content")
	relinkCheckout(t, volume, relinkCommitA, map[string]string{
		"posts/hello.md":     "A",
		"static/css/app.css": "A",
	})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)
	return volume, relinkOverlay(t, volume)
}

// relinkRead reads a name through a fresh read, which is what a request does.
func relinkRead(t *testing.T, ofs *OverlayFS, name string) (string, error) {
	t.Helper()
	b, err := fs.ReadFile(ofs, name)
	return string(b), err
}

func TestRelinkLayer_FollowsLinkSwitch(t *testing.T) {
	volume, ofs := relinkSetup(t)
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "A" {
		t.Fatalf("before the switch: %q, %v", got, err)
	}

	relinkCheckout(t, volume, relinkCommitB, map[string]string{
		"posts/hello.md":     "B",
		"static/css/app.css": "B",
	})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)

	// Nothing has relinked yet: the layer still serves the checkout it resolved.
	if got, _ := relinkRead(t, ofs, "posts/hello.md"); got != "A" {
		t.Fatalf("after the switch, before the relink: %q, want A", got)
	}

	dir, changed, err := ofs.RelinkLayer("content")
	if err != nil || !changed {
		t.Fatalf("RelinkLayer = %q, %v, %v; want the new checkout", dir, changed, err)
	}
	if want := filepath.Join(volume, ".worktrees", relinkCommitB); dir != want {
		t.Fatalf("RelinkLayer dir = %q, want %q", dir, want)
	}
	for name, want := range map[string]string{"posts/hello.md": "B", "static/css/app.css": "B"} {
		if got, err := relinkRead(t, ofs, name); err != nil || got != want {
			t.Fatalf("%s after the relink: %q, %v; want %q", name, got, err, want)
		}
	}
	// The name is reported as the requested one, not as the checkout's.
	if info, err := ofs.Stat("posts/hello.md"); err != nil || info.Name() != "hello.md" {
		t.Fatalf("Stat after the relink: %v, %v", info, err)
	}
}

// TestRelinkLayer_StartIsCarriedOver pins that every value keeps the directory of
// the start, so each relink is judged against it and not against the previous one.
func TestRelinkLayer_StartIsCarriedOver(t *testing.T) {
	volume, ofs := relinkSetup(t)
	first := filepath.Join(volume, ".worktrees", relinkCommitA)
	for _, commit := range []string{relinkCommitB, relinkCommitC} {
		relinkCheckout(t, volume, commit, map[string]string{"posts/hello.md": commit})
		relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+commit)
		if _, _, err := ofs.RelinkLayer("content"); err != nil {
			t.Fatalf("relink to %s: %v", commit, err)
		}
		layer, ok := ofs.layers[0].(*diskLayer)
		if !ok {
			t.Fatal("the content layer is not a directory layer")
		}
		if layer.start != first {
			t.Fatalf("after the relink to %s the value starts at %q, want %q", commit, layer.start, first)
		}
	}
}

func TestRelinkLayer_SecondCallChangesNothing(t *testing.T) {
	_, ofs := relinkSetup(t)
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || changed {
		t.Fatalf("RelinkLayer with an unchanged link = changed %v, %v; want false, nil", changed, err)
	}
}

// TestRelinkLayer_IdleChecksKeepTheNegativeCache pins that an unchanged link clears
// nothing: the negative cache generation does not move over 100 checks.
func TestRelinkLayer_IdleChecksKeepTheNegativeCache(t *testing.T) {
	_, ofs := relinkSetup(t)
	// A name that only a lower layer has is answered and remembered.
	if got, err := relinkRead(t, ofs, "posts/onlymd.md"); err != nil || got != "DEFAULT" {
		t.Fatalf("lower-layer answer: %q, %v; want DEFAULT", got, err)
	}
	gen := ofs.negCacheGen.Load()
	for i := 0; i < 100; i++ {
		if _, changed, err := ofs.RelinkLayer("content"); err != nil || changed {
			t.Fatalf("idle relink %d: changed %v, %v", i, changed, err)
		}
	}
	if got := ofs.negCacheGen.Load(); got != gen {
		t.Fatalf("negative cache generation moved from %d to %d over 100 idle checks", gen, got)
	}
}

func TestRelinkLayer_ClearsNegativeCache(t *testing.T) {
	volume, ofs := relinkSetup(t)
	// The name exists in the lower layer only, and is answered from there.
	if got, err := relinkRead(t, ofs, "posts/added.md"); err != nil || got != "DEFAULT" {
		t.Fatalf("before: %q, %v; want DEFAULT", got, err)
	}
	relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/added.md": "B"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	if got, err := relinkRead(t, ofs, "posts/added.md"); err != nil || got != "B" {
		t.Fatalf("after the relink: %q, %v; want B", got, err)
	}
}

func TestRelinkLayer_SubdirectoryOfACheckoutIsFollowed(t *testing.T) {
	base := relinkTempDir(t)
	volume := filepath.Join(base, "content")
	relinkCheckout(t, volume, relinkCommitA, map[string]string{"docs/posts/hello.md": "A"})
	relinkCheckout(t, volume, relinkCommitB, map[string]string{"docs/posts/hello.md": "B"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)

	ofs, err := NewFromPaths("", filepath.Join(volume, "current", "docs"), "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || !changed {
		t.Fatalf("RelinkLayer of a subdirectory = changed %v, %v; want true", changed, err)
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "B" {
		t.Fatalf("after the relink: %q, %v; want B", got, err)
	}
}

func TestRelinkLayer_DocsLinkSwitchedTogether(t *testing.T) {
	base := relinkTempDir(t)
	volume := filepath.Join(base, "content")
	a := relinkCheckout(t, volume, relinkCommitA, map[string]string{"site/posts/hello.md": "A"})
	b := relinkCheckout(t, volume, relinkCommitB, map[string]string{"site/posts/hello.md": "B"})
	for _, dir := range []string{a, b} {
		if err := os.Symlink("site", filepath.Join(dir, "docs")); err != nil {
			t.Fatal(err)
		}
	}
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)

	ofs, err := NewFromPaths("", filepath.Join(volume, "current", "docs"), "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || !changed {
		t.Fatalf("RelinkLayer = changed %v, %v; want true", changed, err)
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "B" {
		t.Fatalf("after the relink: %q, %v; want B", got, err)
	}
}

// TestRelinkLayer_RefusedTargets is the refused-target table: every fixture has the
// shape of its name, points at a real directory, and the layer keeps its
// directory. The name rows (`.git`, the reserved namespace, a non-hash) are
// refused because a component of the path is not a commit hash.
func TestRelinkLayer_RefusedTargets(t *testing.T) {
	rows := []struct {
		name    string
		target  string
		fixture string
	}{
		{"outside the volume, another commit", filepath.Join("..", "elsewhere", ".worktrees", relinkCommitB), "elsewhere"},
		{"a commit hash with a suffix", ".worktrees/" + relinkCommitB + "ff", "suffix"},
		{"a 39-character hash", ".worktrees/" + relinkCommitB[:39], "short"},
		{"a name that is not a hash", ".worktrees/rev2", "name"},
		{"a refused directory name", ".worktrees/.git", "git"},
		{"the reserved namespace", ".worktrees/.blogflow-old-1", "reserved"},
		{"a commit hash name that is a link out", ".worktrees/" + relinkCommitB, "links"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			base := relinkTempDir(t)
			volume := filepath.Join(base, "content")
			relinkCheckout(t, volume, relinkCommitA, map[string]string{"posts/hello.md": "A"})
			relinkRefusedFixture(t, row.fixture, base, volume)
			relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)
			ofs := relinkOverlay(t, volume)

			relinkSwitch(t, filepath.Join(volume, "current"), row.target)
			_, changed, err := ofs.RelinkLayer("content")
			if err == nil {
				t.Fatalf("RelinkLayer followed a target it must refuse (changed=%v)", changed)
			}
			if !errors.Is(err, errTargetRefused) {
				t.Fatalf("the refusal is %v, want the target rule's reason", err)
			}
			if strings.Contains(err.Error(), base) || strings.Contains(err.Error(), relinkCommitB) ||
				strings.Contains(err.Error(), ".worktrees") {
				t.Fatalf("the refusal names the target: %q", err.Error())
			}
			if got, readErr := relinkRead(t, ofs, "posts/hello.md"); readErr != nil || got != "A" {
				t.Fatalf("after a refused relink: %q, %v; want A to keep serving", got, readErr)
			}
		})
	}
}

// relinkRefusedFixture builds the directory that a refused row points at, so that
// the row fails on the rule and not on a missing directory. Every target holds a
// post, and the row asserts that its body is never served.
func relinkRefusedFixture(t *testing.T, kind, base, volume string) {
	t.Helper()
	refused := map[string]string{"posts/hello.md": "REFUSED", "posts/only.md": "REFUSED"}
	switch kind {
	case "elsewhere":
		relinkCheckout(t, filepath.Join(base, "elsewhere"), relinkCommitB, refused)
	case "suffix":
		relinkCheckout(t, volume, relinkCommitB+"ff", refused)
	case "short":
		relinkCheckout(t, volume, relinkCommitB[:39], refused)
	case "name":
		relinkCheckout(t, volume, "rev2", refused)
	case "git":
		relinkCheckout(t, volume, ".git", refused)
	case "reserved":
		relinkCheckout(t, volume, ".blogflow-old-1", refused)
	case "links":
		// The checkout itself is a link to a checkout beside the volume.
		relinkCheckout(t, filepath.Join(base, "elsewhere"), relinkCommitB, refused)
		worktrees := filepath.Join(volume, ".worktrees")
		if err := os.MkdirAll(worktrees, 0o750); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(base, "elsewhere", ".worktrees", relinkCommitB)
		if err := os.Symlink(target, filepath.Join(worktrees, relinkCommitB)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAllowedTarget pins the rule itself, condition by condition.
func TestAllowedTarget(t *testing.T) {
	const (
		configured = "/data/content/current"
		start      = "/data/content/.worktrees/" + relinkCommitA
	)
	rows := []struct {
		name   string
		conf   string
		start  string
		next   string
		accept bool
	}{
		{"another commit", configured, start, "/data/content/.worktrees/" + relinkCommitB, true},
		{"the same directory", configured, start, start, true},
		{"a subdirectory of another checkout", configured, start + "/docs", "/data/content/.worktrees/" + relinkCommitB + "/docs", true},
		{"a 64-character hash", configured, start, "/data/content/.worktrees/" + relinkCommitB + relinkCommitB[:24], true},
		{"no hash at that place", configured, start, "/data/content/.worktrees/rev2", false},
		{"a shorter element", configured, start, "/data/content/.worktrees/" + relinkCommitA[:39], false},
		{"an upper-case hash", configured, start, "/data/content/.worktrees/" + strings.ToUpper(relinkCommitB), false},
		{"a hash with a suffix", configured, start, "/data/content/.worktrees/" + relinkCommitB + "ff", false},
		{"a different directory", configured, start, "/data/other/.worktrees/" + relinkCommitB, false},
		{
			"the link is a checkout and the target is a plain directory", "/data/" + relinkCommitA,
			"/data/" + relinkCommitA, "/data/config", false,
		},
		{"two changed elements", configured, start, "/data/other/.worktrees/" + relinkCommitC, false},
		{"a target one element shorter", configured, start + "/docs", start, false},
		{
			"an element after the checkout differs", configured, start + "/docs",
			"/data/content/.worktrees/" + relinkCommitB + "/other", false,
		},
		{
			"two hashes, the last one changes", "/data/content/current",
			"/x/" + relinkCommitC + "/content/.worktrees/" + relinkCommitA,
			"/x/" + relinkCommitC + "/content/.worktrees/" + relinkCommitB, true,
		},
		{
			"two hashes, the first one changes", "/data/content/current",
			"/x/" + relinkCommitC + "/content/.worktrees/" + relinkCommitA,
			"/x/" + relinkCommitB + "/content/.worktrees/" + relinkCommitA, false,
		},
		{
			"the same hash at another place", configured, start,
			"/data/other/.worktrees/" + relinkCommitA, false,
		},
		{
			"a hash the operator wrote elsewhere", "/data/" + relinkCommitB + "/current",
			"/data/content/.worktrees/" + relinkCommitA, "/data/content/.worktrees/" + relinkCommitB, true,
		},
		{"a refused name at that place", configured, start, "/data/content/.worktrees/.git", false},
		{
			"a start without a checkout element", configured, "/data/content/.worktrees/docs",
			"/data/content/.worktrees/" + relinkCommitB, false,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			err := allowedTarget(row.conf, row.start, row.next)
			if row.accept && err != nil {
				t.Fatalf("allowedTarget refused %q: %v", row.next, err)
			}
			if !row.accept && err == nil {
				t.Fatalf("allowedTarget accepted %q", row.next)
			}
			if err != nil && (strings.Contains(err.Error(), row.next) || strings.Contains(err.Error(), "/data/")) {
				t.Fatalf("the refusal names the target: %q", err.Error())
			}
		})
	}
}

// TestCheckoutRevision pins where a checkout is recognised in a path.
func TestCheckoutRevision(t *testing.T) {
	rows := []struct {
		name   string
		conf   string
		dir    string
		expect string
	}{
		{"the leaf of the link", "/data/content/current", "/data/content/.worktrees/" + relinkCommitA, relinkCommitA},
		{"a subdirectory of the checkout", "/data/content/current/docs", "/data/content/.worktrees/" + relinkCommitA + "/docs", relinkCommitA},
		{"a plain directory", "/data/content", "/data/content", ""},
		{"a link to a directory that is not a checkout", "/data/content/current", "/data/config", ""},
		{"a hash the operator wrote", "/data/content/" + relinkCommitA, "/data/content/" + relinkCommitA, ""},
		{"a platform link in the path", "/var/run/content/current", "/private/var/run/content/.worktrees/" + relinkCommitA, relinkCommitA},
		{
			"two hashes, the last one is the checkout", "/data/content/current",
			"/x/" + relinkCommitC + "/content/.worktrees/" + relinkCommitA, relinkCommitA,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := CheckoutRevision(row.conf, row.dir); got != row.expect {
				t.Fatalf("CheckoutRevision(%q, %q) = %q, want %q", row.conf, row.dir, got, row.expect)
			}
		})
	}
}

func TestRelinkLayer_DanglingAndFileKeepPrevious(t *testing.T) {
	for _, row := range []struct {
		name   string
		target func(volume string) string
	}{
		{"dangling", func(string) string { return ".worktrees/" + relinkCommitC }},
		{"a file", func(string) string { return ".worktrees/" + relinkCommitA + "/posts/hello.md" }},
	} {
		t.Run(row.name, func(t *testing.T) {
			volume, ofs := relinkSetup(t)
			relinkSwitch(t, filepath.Join(volume, "current"), row.target(volume))
			if _, _, err := ofs.RelinkLayer("content"); err == nil {
				t.Fatal("RelinkLayer accepted a target that leads nowhere usable")
			}
			if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "A" {
				t.Fatalf("after a failed relink: %q, %v; want A", got, err)
			}
		})
	}
}

func TestRelinkLayer_UnknownAndNonDirectoryLayers(t *testing.T) {
	_, ofs := relinkSetup(t)
	if _, _, err := ofs.RelinkLayer("missing"); err == nil || !strings.Contains(err.Error(), `no layer named "missing"`) {
		t.Fatalf("unknown layer = %v", err)
	}
	if _, _, err := ofs.RelinkLayer("defaults"); err == nil || !strings.Contains(err.Error(), "is not a directory layer") {
		t.Fatalf("non-directory layer = %v", err)
	}
}

// TestRelinkLayer_PlainDirectoryIsNeverTouched pins that a layer whose path names
// no checkout is left alone, so a real directory that becomes a link stays
// refused by the walk.
func TestRelinkLayer_PlainDirectoryIsNeverTouched(t *testing.T) {
	base := relinkTempDir(t)
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(filepath.Join(plain, "posts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plain, "posts", "hello.md"), []byte("PLAIN"), 0o600); err != nil {
		t.Fatal(err)
	}
	ofs, err := NewFromPaths("", plain, "", fstest.MapFS{"posts/hello.md": {Data: []byte("DEFAULT")}})
	if err != nil {
		t.Fatal(err)
	}
	if dir, changed, err := ofs.RelinkLayer("content"); err != nil || changed || dir != plain {
		t.Fatalf("RelinkLayer of a plain directory = %q, %v, %v; want the same directory", dir, changed, err)
	}
	// It becomes a link to another directory: the walk refuses the layer, and a
	// relink does not make it serve the link.
	other := relinkCheckout(t, base, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	if err := os.Rename(plain, filepath.Join(base, "plain-real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, plain); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer of a directory that became a link must change nothing, got %v", err)
	}
	if _, err := fs.ReadFile(ofs, "posts/hello.md"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("a real directory that became a link: %v; want fs.ErrInvalid", err)
	}
}

// TestRelinkLayer_FollowsASeriesOfSwitches pins that a series of switches is
// followed.
func TestRelinkLayer_FollowsASeriesOfSwitches(t *testing.T) {
	volume, ofs := relinkSetup(t)
	for _, commit := range []string{relinkCommitB, relinkCommitC, relinkCommitB} {
		relinkCheckout(t, volume, commit, map[string]string{"posts/hello.md": commit})
		relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+commit)
		if _, changed, err := ofs.RelinkLayer("content"); err != nil || !changed {
			t.Fatalf("switch to %s: changed %v, %v", commit, changed, err)
		}
		if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != commit {
			t.Fatalf("after the switch to %s: %q, %v", commit, got, err)
		}
	}
	// A switch back to the first checkout is followed like any other.
	relinkCheckout(t, volume, relinkCommitA, map[string]string{"posts/hello.md": relinkCommitA})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || !changed {
		t.Fatalf("the switch back to the first checkout: changed %v, %v", changed, err)
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != relinkCommitA {
		t.Fatalf("after the switch back: %q, %v", got, err)
	}
}

func TestRelinkLayer_EscapeRefusedAfterRelink(t *testing.T) {
	volume, ofs := relinkSetup(t)
	relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	relinkLinks(t, volume, relinkCommitB, map[string]string{"posts/evil": "/etc/passwd"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || !changed {
		t.Fatalf("RelinkLayer = changed %v, %v", changed, err)
	}
	// A normal file in the new checkout is served, so the refusal is the link.
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "B" {
		t.Fatalf("normal file after the relink: %q, %v", got, err)
	}
	if _, err := fs.ReadFile(ofs, "posts/evil"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("an escaping link after the relink: %v; want fs.ErrInvalid", err)
	}
}

func TestRelinkLayer_ReservedAndGitNamesRefusedAfterRelink(t *testing.T) {
	volume, ofs := relinkSetup(t)
	relinkCheckout(t, volume, relinkCommitB, map[string]string{
		"posts/hello.md":                "B",
		".git/config":                   "secrets",
		".blogflow-old-1/posts/gone.md": "parked",
	})
	relinkLinks(t, volume, relinkCommitB, map[string]string{"posts/link": "../.git/config"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	for name, want := range map[string]error{
		".git/config":                   fs.ErrPermission,
		".blogflow-old-1/posts/gone.md": fs.ErrPermission,
		"posts/link":                    fs.ErrPermission,
	} {
		if _, err := fs.ReadFile(ofs, name); !errors.Is(err, want) {
			t.Fatalf("%s after the relink: %v; want %v", name, err, want)
		}
	}
}

// TestRelinkLayer_NewCheckoutBecomesALink: the switch is accepted, and the walk
// then refuses the layer, as it does for a directory that is not a checkout.
func TestRelinkLayer_NewCheckoutBecomesALink(t *testing.T) {
	volume, ofs := relinkSetup(t)
	b := relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	if err := os.Rename(b, b+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(volume, ".worktrees", relinkCommitA), b); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.ReadFile(ofs, "posts/hello.md"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("a checkout that became a link: %v; want fs.ErrInvalid", err)
	}
}

// TestRelinkLayer_GapIsAnsweredByALowerLayer pins the decision about a lookup
// that took its layer before the relink: one lookup may be answered by a lower
// layer, and that answer is not stored.
func TestRelinkLayer_GapIsAnsweredByALowerLayer(t *testing.T) {
	volume, ofs := relinkSetup(t)
	// Pause a reader after it took layers and generation, before it stores.
	gate := make(chan struct{})
	resumed := make(chan struct{})
	var once sync.Once
	setNegCacheAfterLayerSnapshotHook(t, func() {
		once.Do(func() {
			close(gate)
			<-resumed
		})
	})

	var got atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		body, err := fs.ReadFile(ofs, "posts/added.md")
		if err != nil {
			got.Store("err: " + err.Error())
			return
		}
		got.Store(string(body))
	}()

	<-gate
	relinkCheckout(t, volume, relinkCommitB, map[string]string{
		"posts/hello.md": "B",
		"posts/added.md": "B",
	})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(volume, ".worktrees", relinkCommitA))
	close(resumed)
	wg.Wait()

	if body, _ := got.Load().(string); body != "DEFAULT" {
		t.Fatalf("the paused lookup = %q; want the lower layer's DEFAULT", body)
	}
	// The miss it would store belongs to the previous generation, so it is dropped.
	if got, err := relinkRead(t, ofs, "posts/added.md"); err != nil || got != "B" {
		t.Fatalf("the next lookup: %q, %v; want B", got, err)
	}
}

func TestRelinkLayer_HandleAcrossSwitch(t *testing.T) {
	volume, ofs := relinkSetup(t)
	f, err := ofs.Open("posts/hello.md")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(volume, ".worktrees", relinkCommitA))
	buf := make([]byte, 8)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		t.Fatalf("an open handle after the switch: %v", err)
	}
	if string(buf[:n]) != "A" {
		t.Fatalf("an open handle read %q; want the checkout it was opened in", string(buf[:n]))
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "B" {
		t.Fatalf("the next lookup: %q, %v; want B", got, err)
	}
}

// TestRelinkLayer_ReadAcrossSwitchThroughHook switches the link inside the walk:
// the lookup finishes in the checkout it started in.
func TestRelinkLayer_ReadAcrossSwitchThroughHook(t *testing.T) {
	volume, ofs := relinkSetup(t)
	layer, ok := ofs.layers[0].(*diskLayer)
	if !ok {
		t.Fatal("the content layer is not a directory layer")
	}
	var once sync.Once
	layer.hook = func(p walkPoint, rel string) {
		if p != pointSeen || rel != "posts/hello.md" {
			return
		}
		once.Do(func() {
			relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
			relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
			if _, _, err := ofs.RelinkLayer("content"); err != nil {
				t.Errorf("RelinkLayer inside the walk: %v", err)
			}
		})
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "A" {
		t.Fatalf("a read across the switch: %q, %v; want A", got, err)
	}
	layer.hook = nil
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "B" {
		t.Fatalf("the next read: %q, %v; want B", got, err)
	}
}

// TestRelinkLayer_PublicSubFollowsTheLayer pins that a public view of the overlay
// needs no rewiring after a relink.
func TestRelinkLayer_PublicSubFollowsTheLayer(t *testing.T) {
	volume, ofs := relinkSetup(t)
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	if got, err := fs.ReadFile(view, "css/app.css"); err != nil || string(got) != "A" {
		t.Fatalf("before the switch: %q, %v", got, err)
	}
	relinkCheckout(t, volume, relinkCommitB, map[string]string{
		"static/css/app.css": "B",
		"static/.env":        "SECRET",
	})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	if got, err := fs.ReadFile(view, "css/app.css"); err != nil || string(got) != "B" {
		t.Fatalf("after the relink: %q, %v; want B", got, err)
	}
	if _, err := fs.ReadFile(view, ".env"); err == nil {
		t.Fatal("a hidden file in the new checkout was served")
	}
}

// TestRelinkLayer_LinkChangesBetweenCheckAndInstall pins that the value the rule
// checked is the value that is installed, and that the next check refuses the new
// target.
func TestRelinkLayer_LinkChangesBetweenCheckAndInstall(t *testing.T) {
	base := relinkTempDir(t)
	volume := filepath.Join(base, "content")
	relinkCheckout(t, volume, relinkCommitA, map[string]string{"posts/hello.md": "A"})
	relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	other := filepath.Join(base, "elsewhere")
	relinkCheckout(t, other, relinkCommitB, map[string]string{"posts/hello.md": "REFUSED"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)
	ofs := relinkOverlay(t, volume)

	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	var once sync.Once
	setRelinkBuiltHook(t, func() {
		once.Do(func() {
			// The link moves on after the value was built and checked.
			relinkSwitch(t, filepath.Join(volume, "current"), filepath.Join(other, ".worktrees", relinkCommitB))
		})
	})
	_, changed, err := ofs.RelinkLayer("content")
	if err != nil || !changed {
		t.Fatalf("RelinkLayer = changed %v, %v; want the checked checkout installed", changed, err)
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "B" {
		t.Fatalf("after the install: %q, %v; want B, the value that was checked", got, err)
	}
	if _, _, err := ofs.RelinkLayer("content"); err == nil || !errors.Is(err, errTargetRefused) {
		t.Fatalf("the next check = %v, want the target refused", err)
	}
}

// TestRelinkLayer_LayerChangesBetweenCheckAndInstall pins the comparison of the
// value: a layer replaced while the relink runs is not overwritten.
func TestRelinkLayer_LayerChangesBetweenCheckAndInstall(t *testing.T) {
	volume, ofs := relinkSetup(t)
	relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)

	replacement, err := newDiskLayer(filepath.Join(volume, ".worktrees", relinkCommitC))
	if err != nil {
		relinkCheckout(t, volume, relinkCommitC, map[string]string{"posts/hello.md": "C"})
		replacement, err = newDiskLayer(filepath.Join(volume, ".worktrees", relinkCommitC))
		if err != nil {
			t.Fatal(err)
		}
	}
	var once sync.Once
	setRelinkBuiltHook(t, func() {
		once.Do(func() {
			ofs.mu.Lock()
			ofs.layers[0] = replacement
			ofs.mu.Unlock()
		})
	})
	_, _, relinkErr := ofs.RelinkLayer("content")
	if !errors.Is(relinkErr, errRelinkRace) {
		t.Fatalf("RelinkLayer = %v, want the layer-changed error", relinkErr)
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "C" {
		t.Fatalf("after the refused install: %q, %v; want the other value to stay", got, err)
	}
}

// setRelinkBuiltHook installs a hook in RelinkLayer for one test.
func setRelinkBuiltHook(t *testing.T, fn func()) {
	t.Helper()
	hook := relinkBuiltHookFunc(fn)
	relinkBuiltHook.Store(&hook)
	t.Cleanup(func() { relinkBuiltHook.Store(nil) })
}

// TestRelinkLayer_ConfigMapThemeFilesAndHiddenFiles pins the two rules a relink
// must keep: a theme file mounted from a ConfigMap still answers, and a hidden
// file of the new checkout is still refused.
func TestRelinkLayer_ConfigMapThemeFilesAndHiddenFiles(t *testing.T) {
	base := relinkTempDir(t)
	volume := filepath.Join(base, "content")
	theme := filepath.Join(base, "theme")
	// A ConfigMap mount: a link to a hidden timestamp directory.
	if err := os.MkdirAll(filepath.Join(theme, "..2026_01_01_00_00_00.000"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(theme, "..2026_01_01_00_00_00.000", "base.html"), []byte("CONFIGMAP"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..2026_01_01_00_00_00.000", filepath.Join(theme, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..data/base.html", filepath.Join(theme, "base.html")); err != nil {
		t.Fatal(err)
	}

	for commit, hidden := range map[string]string{relinkCommitA: "OLD", relinkCommitB: "SECRET"} {
		dir := filepath.Join(volume, ".worktrees", commit)
		for _, d := range []string{"posts", "static/css"} {
			if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "posts", "hello.md"), []byte(commit), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "static", "css", "app.css"), []byte(commit), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "static", ".env"), []byte(hidden), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)

	ofs, err := NewFromPaths(theme, filepath.Join(volume, "current"), "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitB)
	if _, _, err := ofs.RelinkLayer("content"); err != nil {
		t.Fatalf("RelinkLayer: %v", err)
	}
	if got, err := relinkRead(t, ofs, "base.html"); err != nil || got != "CONFIGMAP" {
		t.Fatalf("the ConfigMap theme file after the relink: %q, %v; want CONFIGMAP", got, err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	if _, err := fs.ReadFile(view, ".env"); err == nil {
		t.Fatal("a hidden file of the new checkout was served under /static/")
	}
	if got, err := fs.ReadFile(view, "css/app.css"); err != nil || string(got) != relinkCommitB {
		t.Fatalf("a public file of the new checkout: %q, %v", got, err)
	}
}

// TestRelinkLayer_FollowsAHashTheOperatorWroteElsewhere pins that a hash the
// operator wrote in --content decides only which element is the checkout's: a
// switch to that very commit is followed, and so is a series of switches after it.
func TestRelinkLayer_FollowsAHashTheOperatorWroteElsewhere(t *testing.T) {
	base := relinkTempDir(t)
	volume := filepath.Join(base, "content")
	// The operator's path names commit B, so a directory called B is not taken
	// for the checkout.
	configured := filepath.Join(volume, relinkCommitB, "current")

	for _, commit := range []string{relinkCommitA, relinkCommitB, relinkCommitC} {
		relinkCheckout(t, volume, commit, map[string]string{"posts/hello.md": commit})
	}
	link := filepath.Join(volume, relinkCommitB, "current")
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(volume, ".worktrees", relinkCommitA), link); err != nil {
		t.Fatal(err)
	}
	overlay, err := NewFromPaths("", configured, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	relinkSwitchTo := func(commit string) {
		t.Helper()
		tmp := link + ".tmp"
		_ = os.Remove(tmp)
		if err := os.Symlink("../.worktrees/"+commit, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, commit := range []string{relinkCommitB, relinkCommitC} {
		relinkSwitchTo(commit)
		if _, changed, err := overlay.RelinkLayer("content"); err != nil || !changed {
			t.Fatalf("switch to %s: changed %v, %v; want it followed", commit, changed, err)
		}
		if got, err := relinkRead(t, overlay, "posts/hello.md"); err != nil || got != commit {
			t.Fatalf("after the switch to %s: %q, %v", commit, got, err)
		}
	}
}

// TestIsDeniedEntryNameContract pins the exported predicate that callers outside
// this package use to recognise the same names the walk refuses.
func TestIsDeniedEntryNameContract(t *testing.T) {
	rows := map[string]bool{
		".git":                          true,
		".GIT":                          true,
		".blogflow-old-abc":             true,
		".BlogFlow-reclone-1":           true,
		".blogflow-":                    true,
		"blogflow-old":                  false,
		".gitignore":                    false,
		".env":                          false,
		"posts":                         false,
		"..data":                        false,
		"..2026_01_01_00_00_00.0000001": false,
	}
	for name, want := range rows {
		if got := IsDeniedEntryName(name); got != want {
			t.Fatalf("IsDeniedEntryName(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestRelinkLayer_RefusalReasonsAreExact pins the whole reason of each failed
// relink: the errno text, never a path.
func TestRelinkLayer_RefusalReasonsAreExact(t *testing.T) {
	var restore func()
	rows := []struct {
		name   string
		target func(base, volume string) string
		reason error
	}{
		{"dangling", func(base, volume string) string { return ".worktrees/" + relinkCommitC }, syscall.ENOENT},
		{"a checkout without permissions", func(base, volume string) string {
			dir := relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
			if err := os.Chmod(dir, 0o000); err != nil {
				t.Fatal(err)
			}
			restore = func() { _ = os.Chmod(dir, 0o750) } //nolint:gosec // the row's directory must be readable again
			return ".worktrees/" + relinkCommitB
		}, syscall.EACCES},
		{"a checkout that is a file", func(base, volume string) string {
			p := filepath.Join(volume, ".worktrees", relinkCommitB)
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
			return ".worktrees/" + relinkCommitB
		}, errNotDirectory},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root reads a directory with mode 0")
			}
			base := relinkTempDir(t)
			volume := filepath.Join(base, "content")
			relinkCheckout(t, volume, relinkCommitA, map[string]string{"posts/hello.md": "A"})
			target := row.target(base, volume)
			relinkSwitch(t, filepath.Join(volume, "current"), ".worktrees/"+relinkCommitA)
			ofs := relinkOverlay(t, volume)
			relinkSwitch(t, filepath.Join(volume, "current"), target)
			_, _, err := ofs.RelinkLayer("content")
			if restore != nil {
				restore()
			}
			if err == nil {
				t.Fatal("RelinkLayer accepted a target it must refuse")
			}
			if err.Error() != row.reason.Error() {
				t.Fatalf("reason = %q, want %q", err.Error(), row.reason.Error())
			}
			if strings.Contains(err.Error(), base) {
				t.Fatalf("the reason names a path: %q", err.Error())
			}
			if got, readErr := relinkRead(t, ofs, "posts/hello.md"); readErr != nil || got != "A" {
				t.Fatalf("after the refusal: %q, %v; want A", got, readErr)
			}
		})
	}
}

// TestRelinkLayer_OperatorHashDirectoryIsNeverFollowed pins that a path whose
// hash element the operator wrote names no checkout: it is never followed, also
// when that directory is replaced by a link to another directory.
func TestRelinkLayer_OperatorHashDirectoryIsNeverFollowed(t *testing.T) {
	base := relinkTempDir(t)
	x := filepath.Join(base, "x")
	real := filepath.Join(x, relinkCommitA)
	if err := os.MkdirAll(filepath.Join(real, "posts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "posts", "hello.md"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(x, relinkCommitB)
	if err := os.MkdirAll(filepath.Join(other, "posts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "posts", "hello.md"), []byte("REFUSED"), 0o600); err != nil {
		t.Fatal(err)
	}
	ofs, err := NewFromPaths("", real, "", fstest.MapFS{"posts/hello.md": {Data: []byte("DEFAULT")}})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	// The directory becomes a link to the other one.
	if err := os.Rename(real, real+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, real); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || changed {
		t.Fatalf("RelinkLayer = changed %v, %v; want nothing, because the hash is the operator's", changed, err)
	}
	if _, err := fs.ReadFile(ofs, "posts/hello.md"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("a directory that became a link: %v; want fs.ErrInvalid", err)
	}
}

// TestRelinkLayer_AStartWithoutACheckoutIsNeverFollowed pins that a first target
// that is not a checkout is never replaced by a checkout.
func TestRelinkLayer_AStartWithoutACheckoutIsNeverFollowed(t *testing.T) {
	base := relinkTempDir(t)
	volume := filepath.Join(base, "content")
	if err := os.MkdirAll(filepath.Join(volume, "rev1"), 0o750); err != nil {
		t.Fatal(err)
	}
	relinkCheckout(t, volume, relinkCommitB, map[string]string{"posts/hello.md": "B"})
	link := filepath.Join(volume, "current")
	if err := os.Symlink("rev1", link); err != nil {
		t.Fatal(err)
	}
	ofs, err := NewFromPaths("", link, "", fstest.MapFS{"posts/hello.md": {Data: []byte("DEFAULT")}})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	relinkSwitch(t, link, ".worktrees/"+relinkCommitB)
	if _, changed, err := ofs.RelinkLayer("content"); err != nil || changed {
		t.Fatalf("RelinkLayer = changed %v, %v; want nothing", changed, err)
	}
	if got, err := relinkRead(t, ofs, "posts/hello.md"); err != nil || got != "DEFAULT" {
		t.Fatalf("the layer moved to a checkout: %q, %v", got, err)
	}
}
