package content

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// mountTS is the issue's own atomic-writer timestamp: the layout #517 describes.
const mountTS = "..2026_01_01_00_00_00.111"

// linksFixture writes a content directory layer over the real defaults: files
// maps a walk path to its body, links maps a walk path to a symlink target.
func linksFixture(t *testing.T, files, links map[string]string) (string, *overlayfs.OverlayFS) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "content")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range links {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	overlay, err := overlayfs.NewFromPaths("", dir, "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	return dir, overlay
}

// k8sMount writes the Kubernetes atomic-writer layout the issue describes at
// root/at: the real ..<timestamp> directory holding files, the ..data symlink
// to it, and one symlink per file through ..data.
func k8sMount(t *testing.T, root, at, ts string, files map[string]string) {
	t.Helper()
	mnt := filepath.Join(root, at)
	for name, body := range files {
		p := filepath.Join(mnt, ts, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(ts, filepath.Join(mnt, "..data")); err != nil {
		t.Fatal(err)
	}
	for name := range files {
		p := filepath.Join(mnt, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..data", name), p); err != nil {
			t.Fatal(err)
		}
	}
}

func matchingLines(log, needle string) []string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, needle) {
			out = append(out, l)
		}
	}
	return out
}

func completedLine(t *testing.T, log string) string {
	t.Helper()
	lines := matchingLines(log, `msg="content scan completed"`)
	if len(lines) != 1 {
		t.Fatalf("want one content scan completed line, got %d:\n%s", len(lines), log)
	}
	return lines[0]
}

func countSlug(posts []*Post, slug string) int {
	n := 0
	for _, p := range posts {
		if p.Slug == slug {
			n++
		}
	}
	return n
}

// A ConfigMap or Secret mounted at the posts directory starts, and each post is
// shown once: the real ..<timestamp> directory is plumbing and is not walked;
// the files publish through their own links. A real post in an ordinary
// directory is still published.
func TestScan_ConfigMapMountPostsPublishedOnce(t *testing.T) {
	var buf bytes.Buffer
	dir, overlay := linksFixture(t,
		map[string]string{"posts/real.md": mkPost("Real", "real", "2026-01-02", nil, false, "RealBody\n")}, nil)
	k8sMount(t, dir, "posts", mountTS, map[string]string{"hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "MountBody\n")})

	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(overlay)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := countSlug(idx.Posts, "hello"); got != 1 {
		t.Errorf("hello published %d times, want 1; paths: %s", got, publishedPaths(idx))
	}
	if got := countSlug(idx.Posts, "real"); got != 1 {
		t.Errorf("the ordinary post is missing: %s", publishedPaths(idx))
	}
	for _, p := range idx.Posts {
		if p.Slug == "hello" && p.Path != "posts/hello.md" {
			t.Errorf("hello published from %s, want the link posts/hello.md", p.Path)
		}
	}
	if lines := matchingLines(buf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
		t.Errorf("a mount logged linked-directory lines: %v", lines)
	}
	if got := completedLine(t, buf.String()); !strings.Contains(got, "linked_dirs_skipped=0") {
		t.Errorf("completed line lacks linked_dirs_skipped=0: %s", got)
	}
}

// The same for the pages directory, which the issue had not run.
func TestScan_ConfigMapMountPagesPublishedOnce(t *testing.T) {
	var buf bytes.Buffer
	dir, overlay := linksFixture(t,
		map[string]string{"pages/contact.md": mkPage("Contact", "contact", 0, "ContactBody\n")}, nil)
	k8sMount(t, dir, "pages", mountTS, map[string]string{"about.md": mkPage("About", "about", 0, "MountBody\n")})

	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(overlay)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := countSlug(idx.Pages, "about"); got != 1 {
		t.Errorf("about published %d times, want 1; paths: %s", got, publishedPaths(idx))
	}
	if got := countSlug(idx.Pages, "contact"); got != 1 {
		t.Errorf("the ordinary page is missing: %s", publishedPaths(idx))
	}
	if lines := matchingLines(buf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
		t.Errorf("a mount logged linked-directory lines: %v", lines)
	}
}

// The mount check looks at the directory's own listing: a committed real
// ..data/ directory with no ..data link is content, and stays published. This
// is the rule the static scanner has always carried, now shared.
func TestScan_CommittedRealDataDirectoryStaysPublished(t *testing.T) {
	var buf bytes.Buffer
	_, overlay := linksFixture(t,
		map[string]string{"posts/..data/hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "RealBody\n")}, nil)

	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(overlay)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := publishedPaths(idx); got != "posts/..data/hello.md" {
		t.Errorf("published %q, want the committed real ..data/ directory", got)
	}
	if lines := matchingLines(buf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
		t.Errorf("logged linked-directory lines: %v", lines)
	}
}

// The mount switches while the scan runs, as Kubernetes does: a new
// ..<timestamp> directory, ..data_tmp renamed onto ..data, the old directory
// removed. Every scan answers nil, the post appears at most once, and no scan
// logs a linked-directory line for ..data or ..data_tmp. After the switch
// stops, one quiescent scan publishes the new content exactly once. The
// assertions are at-most-once in the window on purpose: a read that lands in
// the resolve-..data window can transiently fail as a link and skip, which is
// the B3 rule, not a defect.
func TestScan_MountSwitchDuringScan(t *testing.T) {
	dir, overlay := linksFixture(t,
		map[string]string{"posts/real.md": mkPost("Real", "real", "2026-01-02", nil, false, "RealBody\n")}, nil)
	k8sMount(t, dir, "posts", mountTS, map[string]string{"hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "Body 0\n")})

	var (
		mu     sync.Mutex
		recs   []string
		ntsw   int // written by the switch goroutine only; read after it is joined
		stop   atomic.Bool
		done   = make(chan struct{})
		record = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			recs = append(recs, fmt.Sprintf(format, args...))
		}
	)
	go func() {
		defer close(done)
		old := ""
		n := 0
		for !stop.Load() {
			n++
			ts := fmt.Sprintf("..2026_01_01_00_00_00.%06d", n)
			mnt := filepath.Join(dir, "posts")
			p := filepath.Join(mnt, ts, "hello.md")
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				record("mkdir %s: %v", ts, err)
				continue
			}
			body := mkPost("Hello", "hello", "2026-01-02", nil, false, fmt.Sprintf("Body %d\n", n))
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				record("write %s: %v", ts, err)
				continue
			}
			// The atomic writer's own sequence: ..data_tmp, the rename, then
			// the old directory — the old one only once ..data points to the
			// new one, so ..data never dangles.
			if err := os.Symlink(ts, filepath.Join(mnt, "..data_tmp")); err != nil {
				record("symlink ..data_tmp: %v", err)
				continue
			}
			// Hold ..data_tmp in the listing long enough for a scan to meet
			// it: the quiet-..data_tmp assertion below is only honest if a
			// scan can actually see the shape during a switch.
			time.Sleep(5 * time.Millisecond)
			if err := os.Rename(filepath.Join(mnt, "..data_tmp"), filepath.Join(mnt, "..data")); err != nil {
				record("rename ..data: %v", err)
				continue
			}
			if old != "" {
				if err := os.RemoveAll(filepath.Join(mnt, old)); err != nil {
					record("remove %s: %v", old, err)
				}
			}
			old = ts
			ntsw++
			time.Sleep(2 * time.Millisecond)
		}
	}()

	renderer := NewRenderer()
	deadline := time.Now().Add(20 * time.Second)
	scans := 0
	for i := 0; i < 200 && time.Now().Before(deadline); i++ {
		// A reload drops the cached layer misses before it scans; mirror it.
		overlay.InvalidateAll()
		var scanBuf bytes.Buffer
		idx, err := NewScanner(renderer, "", "", 200, testLogger(&scanBuf)).Scan(overlay)
		scans++
		if err != nil {
			t.Errorf("scan %d failed: %v", i, err)
		} else {
			if got := countSlug(idx.Posts, "hello"); got > 1 {
				t.Errorf("scan %d published hello %d times", i, got)
			}
			if lines := matchingLines(scanBuf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
				t.Errorf("scan %d logged linked-directory lines: %v", i, lines)
			}
			if lines := matchingLines(scanBuf.String(), "..data_tmp"); len(lines) != 0 {
				t.Errorf("scan %d logged ..data_tmp: %v", i, lines)
			}
			if lines := matchingLines(scanBuf.String(), "..data"); len(lines) != 0 {
				t.Errorf("scan %d logged ..data: %v", i, lines)
			}
		}
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	<-done
	mu.Lock()
	for _, r := range recs {
		t.Errorf("switch goroutine: %s", r)
	}
	mu.Unlock()
	if scans == 0 {
		t.Fatal("no scan ran")
	}
	t.Logf("mount switched %d times against %d scans", ntsw, scans)

	// The quiescent scan: the switch has stopped and been joined.
	overlay.InvalidateAll()
	var qBuf bytes.Buffer
	idx, err := NewScanner(renderer, "", "", 200, testLogger(&qBuf)).Scan(overlay)
	if err != nil {
		t.Fatalf("quiescent Scan() error: %v", err)
	}
	if got := countSlug(idx.Posts, "hello"); got != 1 {
		t.Errorf("quiescent scan published hello %d times, want 1; paths: %s", got, publishedPaths(idx))
	}
	for _, p := range idx.Posts {
		if p.Slug != "hello" {
			continue
		}
		body := string(p.Content)
		// Every goroutine iteration that failed was recorded and fails the
		// test, so the quiescent content is the body of the final switch —
		// never the initial one.
		if want := fmt.Sprintf("Body %d", ntsw); !strings.Contains(body, want) {
			t.Errorf("quiescent hello body %q lacks the final switched body %q", body, want)
		}
		if strings.Contains(body, "Body 0") {
			t.Errorf("quiescent hello body is the initial content: %q", body)
		}
	}
	if got := countSlug(idx.Posts, "real"); got != 1 {
		t.Errorf("quiescent scan lost the ordinary post: %s", publishedPaths(idx))
	}
	if got := completedLine(t, qBuf.String()); !strings.Contains(got, "linked_dirs_skipped=0") {
		t.Errorf("quiescent completed line lacks linked_dirs_skipped=0: %s", got)
	}
}

// The deterministic companion, no goroutine: one switch performed between two
// scans. The old timestamp directory's removal must never error the scan, and
// the new content must publish exactly once.
func TestScan_MountSwitchBetweenScans(t *testing.T) {
	dir, overlay := linksFixture(t,
		map[string]string{"posts/real.md": mkPost("Real", "real", "2026-01-02", nil, false, "RealBody\n")}, nil)
	k8sMount(t, dir, "posts", mountTS, map[string]string{"hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "Body V1\n")})

	var first bytes.Buffer
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&first)).Scan(overlay)
	if err != nil {
		t.Fatalf("first Scan() error: %v", err)
	}
	if got := countSlug(idx.Posts, "hello"); got != 1 {
		t.Fatalf("first scan published hello %d times", got)
	}

	// One switch, synchronously, exactly as the atomic writer does it.
	mnt := filepath.Join(dir, "posts")
	ts2 := "..2026_01_01_00_00_01.222"
	p := filepath.Join(mnt, ts2, "hello.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(mkPost("Hello", "hello", "2026-01-02", nil, false, "Body V2\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ts2, filepath.Join(mnt, "..data_tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(mnt, "..data_tmp"), filepath.Join(mnt, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(mnt, mountTS)); err != nil {
		t.Fatal(err)
	}

	overlay.InvalidateAll()
	var second bytes.Buffer
	idx, err = NewScanner(NewRenderer(), "", "", 200, testLogger(&second)).Scan(overlay)
	if err != nil {
		t.Fatalf("the old timestamp directory's removal errored the scan: %v", err)
	}
	if got := countSlug(idx.Posts, "hello"); got != 1 {
		t.Fatalf("second scan published hello %d times, want 1", got)
	}
	for _, post := range idx.Posts {
		if post.Slug == "hello" && !strings.Contains(string(post.Content), "Body V2") {
			t.Errorf("the switched content did not publish: %q", string(post.Content))
		}
	}
	if lines := matchingLines(second.String(), `msg="skipping linked directory"`); len(lines) != 0 {
		t.Errorf("the switch logged linked-directory lines: %v", lines)
	}
}

// The mount check's own listing cannot be read: the check treats it as not a
// mount and the walk proceeds as it does for any other directory — here into
// the real ..<timestamp> directory, where the duplicate slug bites as it does
// today. The fallback fails toward content, so the strict scan still bites; it
// never turns a mount into a silent suppression.
func TestScan_MountCheckReadDirErrorIsNotAMount(t *testing.T) {
	dir, overlay := linksFixture(t, nil, nil)
	k8sMount(t, dir, "posts", mountTS, map[string]string{"hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "Body\n")})
	// The second listing of posts is the mount check's; fail it.
	hook := at("readdir", "posts", 2, func() error { return fs.ErrPermission })

	idx, err := NewScanner(NewRenderer(), "", "", 200, nil).Scan(hookFS{overlay, hook})
	if idx != nil {
		t.Errorf("published %q, want no index", publishedPaths(idx))
	}
	if err == nil || !strings.Contains(err.Error(), "duplicate post slug") {
		t.Errorf("error = %v, want the duplicate-slug error the walk reaches without the mount check", err)
	}
	if errors.Is(err, fs.ErrPermission) {
		t.Errorf("the scan failed with the listing's own error: %v", err)
	}
}

// A real ..<timestamp> directory that the mount check does not suppress (its
// listing carries no ..data link) is walked; if it vanishes between the walk's
// read of the parent and the read inside it, the strict scan fails with the
// disappeared rule, and no index is published. This is the deterministic
// companion that pins B3's rule for a mount-shaped directory.
func TestScan_MountDirVanishesDuringScan(t *testing.T) {
	dir, overlay := linksFixture(t,
		map[string]string{"posts/" + mountTS + "/hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "Body\n")}, nil)
	// The second listing of posts is the mount check's; remove the timestamp
	// directory there, between the walk's read of the parent and the read
	// inside it.
	hook := at("readdir", "posts", 2, func() error { return os.RemoveAll(filepath.Join(dir, "posts", mountTS)) })

	idx, err := NewScanner(NewRenderer(), "", "", 200, nil).Scan(hookFS{overlay, hook})
	if idx != nil {
		t.Errorf("published %q, want no index", publishedPaths(idx))
	}
	if err == nil || !strings.Contains(err.Error(), "disappeared during the scan") {
		t.Errorf("error = %v, want the disappeared-during-the-scan rule", err)
	}
}

// A mount below the scan directory, at posts/2026/, is suppressed by the check
// on that directory's own listing, not on the scan root's.
func TestScan_NestedMountPublishedOnce(t *testing.T) {
	var buf bytes.Buffer
	dir, overlay := linksFixture(t, nil, nil)
	k8sMount(t, dir, "posts/2026", mountTS, map[string]string{"hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "MountBody\n")})

	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(overlay)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := countSlug(idx.Posts, "hello"); got != 1 {
		t.Errorf("hello published %d times, want 1; paths: %s", got, publishedPaths(idx))
	}
	for _, p := range idx.Posts {
		if p.Slug == "hello" && p.Path != "posts/2026/hello.md" {
			t.Errorf("hello published from %s, want the link posts/2026/hello.md", p.Path)
		}
	}
	if lines := matchingLines(buf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
		t.Errorf("a nested mount logged linked-directory lines: %v", lines)
	}
}

// The mount check never runs at the walk root itself: a scan directory that is
// itself atomic-writer-named is content, and a ..data symlink at the content
// root must not suppress the whole scan. Production config rejects ".." in
// posts_dir and pages_dir, so this pins the scanner's own confinement rule for
// a programmatic caller: the check applies only within the posts/pages walks.
func TestScan_AtomicWriterNamedScanDirStillPublishes(t *testing.T) {
	var buf bytes.Buffer
	_, overlay := linksFixture(t,
		map[string]string{mountTS + "/hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "MountBody\n")},
		map[string]string{"..data": mountTS})

	idx, err := NewScanner(NewRenderer(), mountTS, "", 200, testLogger(&buf)).Scan(overlay)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := countSlug(idx.Posts, "hello"); got != 1 {
		t.Errorf("hello published %d times, want 1; paths: %s", got, publishedPaths(idx))
	}
	for _, p := range idx.Posts {
		if p.Slug == "hello" && p.Path != mountTS+"/hello.md" {
			t.Errorf("hello published from %s, want %s/hello.md", p.Path, mountTS)
		}
	}
	if lines := matchingLines(buf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
		t.Errorf("logged linked-directory lines: %v", lines)
	}
	if got := completedLine(t, buf.String()); !strings.Contains(got, "linked_dirs_skipped=0") {
		t.Errorf("completed line lacks linked_dirs_skipped=0: %s", got)
	}
}

// A linked directory below the posts or pages directory is left out at any
// depth, and one WARN names it per scan; its posts are not published. The WARN
// is pinned as an exact line — time, level, msg and the walk path, and nothing
// after path=: a link target, a resolved path or an error text fails the pin.
func TestScan_LinkedDirectoryLogged(t *testing.T) {
	tests := []struct {
		name, link, target, path string
	}{
		{"posts", "posts/sub", "../other", "posts/sub"},
		{"pages", "pages/sub", "../other", "pages/sub"},
		{"posts nested", "posts/2026/sub", "../../other", "posts/2026/sub"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			_, overlay := linksFixture(t,
				map[string]string{"other/inner.md": mkPost("Inner", "inner", "2026-01-02", nil, false, "InnerBody\n")},
				map[string]string{tc.link: tc.target})

			idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(overlay)
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			if got := publishedPaths(idx); got != "" {
				t.Errorf("published %q, want nothing: the linked directory is left out", got)
			}
			want := regexp.MustCompile(`^time=\S+ level=WARN msg="skipping linked directory" path=` + regexp.QuoteMeta(tc.path) + `$`)
			warns := matchingLines(buf.String(), `msg="skipping linked directory"`)
			if len(warns) != 1 {
				t.Fatalf("want one linked-directory WARN, got %d:\n%s", len(warns), buf.String())
			}
			if !want.MatchString(warns[0]) {
				t.Errorf("WARN = %s\nwant an exact match of %q: the WARN carries only the walk path", warns[0], want)
			}
			if got := completedLine(t, buf.String()); !strings.Contains(got, "linked_dirs_skipped=1") {
				t.Errorf("completed line lacks linked_dirs_skipped=1: %s", got)
			}
		})
	}
}

// Shapes that must stay quiet: a mount and its ..data_tmp link, a linked file,
// a .md link to a directory (a file skip, never a linked-directory line), a
// real hidden directory, a broken link, and a stat error on a linked
// directory. None of them is a linked directory the rule names, so none logs
// "skipping linked directory", and the count stays 0.
func TestScan_LinkedDirectoryQuietControls(t *testing.T) {
	tests := []struct {
		name          string
		files, links  map[string]string
		hook          func(dir string) func(string, string) error
		buildMount    bool
		wantPublished string
		wantSkipFile  string // a path expected to log "skipping file" reason=read; "" asserts nothing
	}{
		{"a mount with a ..data_tmp link", nil, nil, nil, true, "posts/hello.md", ""},
		{
			"a linked file publishes",
			map[string]string{"other/inner.md": mkPost("Inner", "inner", "2026-01-02", nil, false, "InnerBody\n")},
			map[string]string{"posts/inner.md": "../other/inner.md"},
			nil, false, "posts/inner.md", "",
		},
		{
			"a .md link to a directory is a file skip",
			map[string]string{"other/inner.md": mkPost("Inner", "inner", "2026-01-02", nil, false, "InnerBody\n")},
			map[string]string{"posts/link.md": "../other"},
			nil, false, "", "posts/link.md",
		},
		{
			"a real hidden directory publishes",
			map[string]string{"posts/.h/inner.md": mkPost("Inner", "inner", "2026-01-02", nil, false, "InnerBody\n")},
			nil, nil, false, "posts/.h/inner.md", "",
		},
		{"a broken link is silent", nil, map[string]string{"posts/gone": "../nowhere"}, nil, false, "", ""},
		{
			"a stat error is silent",
			map[string]string{"other/inner.md": mkPost("Inner", "inner", "2026-01-02", nil, false, "InnerBody\n")},
			map[string]string{"posts/sub": "../other"},
			func(string) func(string, string) error {
				return at("stat", "posts/sub", 1, func() error { return fs.ErrPermission })
			}, false, "", "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			dir, overlay := linksFixture(t, tc.files, tc.links)
			if tc.buildMount {
				k8sMount(t, dir, "posts", mountTS, map[string]string{"hello.md": mkPost("Hello", "hello", "2026-01-02", nil, false, "MountBody\n")})
				if err := os.Symlink(mountTS, filepath.Join(dir, "posts", "..data_tmp")); err != nil {
					t.Fatal(err)
				}
			}
			var scanned fs.FS = overlay
			if tc.hook != nil {
				scanned = hookFS{overlay, tc.hook(dir)}
			}
			idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(scanned)
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			if got := publishedPaths(idx); got != tc.wantPublished {
				t.Errorf("published %q, want %q", got, tc.wantPublished)
			}
			if lines := matchingLines(buf.String(), `msg="skipping linked directory"`); len(lines) != 0 {
				t.Errorf("logged linked-directory lines: %v", lines)
			}
			if got := completedLine(t, buf.String()); !strings.Contains(got, "linked_dirs_skipped=0") {
				t.Errorf("completed line lacks linked_dirs_skipped=0: %s", got)
			}
			if tc.wantSkipFile != "" {
				var found bool
				for _, l := range matchingLines(buf.String(), `msg="skipping file"`) {
					if strings.Contains(l, "reason=read") && strings.Contains(l, "path="+tc.wantSkipFile) {
						found = true
					}
				}
				if !found {
					t.Errorf("want a skipping file reason=read line for %s; log:\n%s", tc.wantSkipFile, buf.String())
				}
			}
		})
	}
}
