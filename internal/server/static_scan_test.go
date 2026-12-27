package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// capturedLog is a goroutine-safe log sink for the background scan.
type capturedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capturedLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capturedLog) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// waitForScanInfo waits for the scan's INFO line and returns it with its fields.
func waitForScanInfo(t *testing.T, log *capturedLog) (line string, fields map[string]string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out := log.String()
		if idx := strings.Index(out, `msg="static scan completed"`); idx >= 0 {
			rest := out[idx:]
			if end := strings.IndexByte(rest, '\n'); end >= 0 {
				rest = rest[:end]
			} else {
				rest = strings.TrimSpace(rest)
			}
			fields = map[string]string{}
			for _, kv := range strings.Fields(rest) {
				if k, v, ok := strings.Cut(kv, "="); ok {
					fields[k] = strings.Trim(v, `"`)
				}
			}
			return rest, fields
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no static scan completed line; log:\n%s", log.String())
	return "", nil
}

// runStaticScan triggers one scan on an overlay of the given layers.
func runStaticScan(t *testing.T, theme, content string) (*capturedLog, map[string]string) {
	t.Helper()
	ofs, err := overlayfs.NewFromPaths(theme, content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	log := &capturedLog{}
	scanner := NewStaticScanner(ofs, view, slog.New(slog.NewTextHandler(log, nil)))
	scanner.Trigger()
	_, fields := waitForScanInfo(t, log)
	return log, fields
}

// scanContent builds a content layer whose static/ holds only what the test names.
func scanContent(t *testing.T, build func(root string)) string {
	t.Helper()
	root := t.TempDir()
	writeOverlayFile(t, filepath.Join(root, "static/css/main.css"), "body{}")
	if build != nil {
		build(root)
	}
	return root
}

func TestStaticScan_CleanContent(t *testing.T) {
	content := scanContent(t, nil)
	log, fields := runStaticScan(t, "", content)
	if fields["refused"] != "0" || fields["unreadable"] != "0" ||
		fields["linked_dirs_skipped"] != "0" || fields["complete"] != "true" {
		t.Fatalf("clean content: %v (log:\n%s)", fields, log.String())
	}
}

func TestStaticScan_ConfigMapTheme(t *testing.T) {
	theme := t.TempDir()
	ts := filepath.Join(theme, overlayTestTimestamp)
	writeOverlayFile(t, filepath.Join(ts, "static/css/main.css"), "body{k1}")
	linkOverlayFile(t, overlayTestTimestamp, filepath.Join(theme, "..data"))
	linkOverlayFile(t, "..data/static", filepath.Join(theme, "static"))

	content := scanContent(t, nil)
	log, fields := runStaticScan(t, theme, content)
	if fields["refused"] != "0" || fields["complete"] != "true" {
		t.Fatalf("ConfigMap theme: %v (log:\n%s)", fields, log.String())
	}
	if strings.Contains(log.String(), "static file refused") {
		t.Fatalf("a mount's own directories were reported: %s", log.String())
	}
}

// TestStaticScan_EachIncompleteCause pins each reason a run cannot claim an
// all-clear on its own tree, so a change to one does not hide behind another.
func TestStaticScan_EachIncompleteCause(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	tests := []struct {
		name   string
		build  func(t *testing.T, root string)
		want   map[string]string
		absent []string // substrings the log must not contain
	}{
		{
			name: "a hidden file is refused, the run is complete",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/.env"), "SECRET")
			},
			want: map[string]string{"refused": "1", "unreadable": "0", "linked_dirs_skipped": "0", "complete": "true"},
		},
		{
			name: "a refused link is refused, the run is complete",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, ".git/config"), "[core]")
				writeOverlayFile(t, filepath.Join(root, "static/x.css"), "x")
				if err := os.Symlink("../.git/config", filepath.Join(root, "static/gitcfg")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			want: map[string]string{"refused": "1", "unreadable": "0", "complete": "true"},
		},
		{
			name: "a skipped directory link makes the run incomplete",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "media/images/hero.png"), "hero")
				if err := os.MkdirAll(filepath.Join(root, "static"), 0o750); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.Symlink("../media", filepath.Join(root, "static/media")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			want:   map[string]string{"refused": "0", "unreadable": "0", "linked_dirs_skipped": "1", "complete": "false"},
			absent: []string{"static/media"},
		},
		{
			name: "an unreadable file makes the run incomplete",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/locked.css"), "locked")
				if err := os.Chmod(filepath.Join(root, "static/locked.css"), 0o000); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "static/locked.css"), 0o600) })
			},
			want: map[string]string{"refused": "0", "unreadable": "1", "complete": "false"},
		},
		{
			name: "a hidden directory is one line and the run is complete",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/.private/a.css"), "x")
			},
			want:   map[string]string{"refused": "1", "unreadable": "0", "complete": "true"},
			absent: []string{"a.css"},
		},
		{
			name: "a backup file is refused, the run is complete",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/backup.sql"), "SECRET")
			},
			want: map[string]string{"refused": "1", "unreadable": "0", "complete": "true"},
		},
		{
			name: "an unreadable backup file is refused, not unreadable",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "static/locked.sql"), "SECRET")
				if err := os.Chmod(filepath.Join(root, "static/locked.sql"), 0o000); err != nil {
					t.Fatalf("chmod: %v", err)
				}
			},
			want: map[string]string{"refused": "1", "unreadable": "0", "complete": "false"},
		},
		{
			name: "an unreadable linked directory with a backup name is not an all-clear",
			build: func(t *testing.T, root string) {
				dir := filepath.Join(root, "media")
				writeOverlayFile(t, filepath.Join(dir, "hero.png"), "hero")
				linkOverlayFile(t, "../media", filepath.Join(root, "static/d.old"))
				if err := os.Chmod(dir, 0o000); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				//nolint:gosec // G302: a directory needs its execute bit back before cleanup
				t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
			},
			want: map[string]string{"refused": "1", "unreadable": "0", "complete": "false"},
		},
		{
			name: "a linked directory with a backup name is not a refused file",
			build: func(t *testing.T, root string) {
				writeOverlayFile(t, filepath.Join(root, "media/hero.png"), "hero")
				linkOverlayFile(t, "../media", filepath.Join(root, "static/d.old"))
			},
			want:   map[string]string{"refused": "0", "unreadable": "0", "linked_dirs_skipped": "1", "complete": "false"},
			absent: []string{"static/d.old"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content := scanContent(t, func(root string) { tc.build(t, root) })
			log, fields := runStaticScan(t, "", content)
			for field, want := range tc.want {
				if fields[field] != want {
					t.Fatalf("%s = %q, want %q (log:\n%s)", field, fields[field], want, log.String())
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(log.String(), absent) {
					t.Fatalf("the log names %q, which it must not:\n%s", absent, log.String())
				}
			}
		})
	}
}

// TestStaticScan_HostPermissionPaths pins the path each unreadable shape names.
// Both shapes fail the listing itself, and then the directory is the path: a
// directory the process may not enter cannot be listed through the layer, because
// the layer opens every directory it walks and looks at each entry of the one it
// lists. The scan reports one host error for the directory, names nothing inside
// it, and never calls either shape a refusal. A request for a file inside it is
// still 403 (TestStaticOverlay_LinkFallThrough, "lower layer cannot be entered").
func TestStaticScan_HostPermissionPaths(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	tests := []struct {
		name   string
		mode   os.FileMode
		want   map[string]string
		exact  []string
		absent []string
	}{
		{
			name: "0600: not enterable",
			mode: 0o600,
			want: map[string]string{"refused": "0", "unreadable": "1", "complete": "false"},
			exact: []string{
				`msg="static file unreadable" path=static/noexec error="permission denied"`,
			},
			absent: []string{"path=static/noexec/"},
		},
		{
			name: "0000: not listable",
			mode: 0o000,
			want: map[string]string{"refused": "0", "unreadable": "1", "complete": "false"},
			exact: []string{
				`msg="static file unreadable" path=static/noexec error="permission denied"`,
			},
			absent: []string{"path=static/noexec/"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content := scanContent(t, func(root string) {
				dir := filepath.Join(root, "static/noexec")
				writeOverlayFile(t, filepath.Join(dir, "b.css"), "b")
				writeOverlayFile(t, filepath.Join(dir, ".env"), "SECRET")
				if err := os.Chmod(dir, tc.mode); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				//nolint:gosec // G302: a directory needs its execute bit back before cleanup
				t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
			})
			log, fields := runStaticScan(t, "", content)
			for field, want := range tc.want {
				if fields[field] != want {
					t.Fatalf("%s = %q, want %q (log:\n%s)", field, fields[field], want, log.String())
				}
			}
			for _, want := range tc.exact {
				if !strings.Contains(log.String(), want) {
					t.Fatalf("log missing %q:\n%s", want, log.String())
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(log.String(), absent) {
					t.Fatalf("log names %q, which it must not in this shape:\n%s", absent, log.String())
				}
			}
		})
	}
}

// TestStaticScan_RefusedDirectory: a directory the mount itself refuses is a
// refusal, not an unreadable host directory, and it makes the run incomplete.
func TestStaticScan_RefusedDirectory(t *testing.T) {
	theme := t.TempDir()
	writeOverlayFile(t, filepath.Join(theme, "static/media/logo.svg"), "<svg/>")
	content := scanContent(t, func(root string) {
		writeOverlayFile(t, filepath.Join(root, ".git/config"), "[core]")
		linkOverlayFile(t, "../.git", filepath.Join(root, "static/media"))
	})
	log, fields := runStaticScan(t, theme, content)
	if fields["refused"] != "1" || fields["unreadable"] != "0" || fields["complete"] != "false" {
		t.Fatalf("refused directory: %v (log:\n%s)", fields, log.String())
	}
	if !strings.Contains(log.String(), `msg="static file refused" path=static/media`) {
		t.Fatalf("log does not report the refusal:\n%s", log.String())
	}
}

// TestStaticScan_RefusedStaticRoot: static/ itself is a link into .git, and one
// that leaves the layer. Both are refusals.
func TestStaticScan_RefusedStaticRoot(t *testing.T) {
	for _, target := range []string{".git/assets", "../outside"} {
		t.Run(target, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			writeOverlayFile(t, filepath.Join(root, ".git/assets/x.css"), "x")
			writeOverlayFile(t, filepath.Join(outside, "x.css"), "x")
			full := target
			if target == "../outside" {
				full = outside
			}
			if err := os.Symlink(full, filepath.Join(root, "static")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			ofs, err := overlayfs.NewFromPaths("", root, "", nil)
			if err != nil {
				t.Fatalf("NewFromPaths: %v", err)
			}
			view, err := ofs.PublicSub("static")
			if err != nil {
				t.Fatalf("PublicSub: %v", err)
			}
			log := &capturedLog{}
			NewStaticScanner(ofs, view, slog.New(slog.NewTextHandler(log, nil))).Trigger()
			_, fields := waitForScanInfo(t, log)
			if fields["refused"] != "1" || fields["unreadable"] != "0" || fields["complete"] != "false" {
				t.Fatalf("refused static root: %v (log:\n%s)", fields, log.String())
			}
		})
	}
}

// TestStaticScan_UnreadableDirectoryErrorText: a host directory the scan cannot
// read is unreadable, and the error attribute is the system text alone.
func TestStaticScan_UnreadableDirectoryErrorText(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	content := scanContent(t, func(root string) {
		writeOverlayFile(t, filepath.Join(root, "static/locked/a.css"), "x")
		if err := os.Chmod(filepath.Join(root, "static/locked"), 0o000); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		//nolint:gosec // G302: a directory needs its execute bit back before cleanup
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "static/locked"), 0o750) })
	})
	log, fields := runStaticScan(t, "", content)
	if fields["unreadable"] != "1" || fields["complete"] != "false" {
		t.Fatalf("unreadable directory: %v (log:\n%s)", fields, log.String())
	}
	if !strings.Contains(log.String(), `msg="static file unreadable" path=static/locked error="permission denied"`) {
		t.Fatalf("log does not carry the bare error text:\n%s", log.String())
	}
	if strings.Contains(log.String(), "open static/locked") {
		t.Fatalf("the error attribute carries the wrapped path error:\n%s", log.String())
	}
}

// TestStaticScan_DirectoryOverAFile: a theme directory over a content file of the
// same name cannot be listed, and that is a host error (ENOTDIR), not a refusal:
// it says nothing about a disclosure.
func TestStaticScan_DirectoryOverAFile(t *testing.T) {
	theme := t.TempDir()
	writeOverlayFile(t, filepath.Join(theme, "static/css/main.css"), "body{}")
	content := t.TempDir()
	writeOverlayFile(t, filepath.Join(content, "static/main.css"), "body{}")
	writeOverlayFile(t, filepath.Join(content, "static/css"), "a file, not a directory")
	log, fields := runStaticScan(t, theme, content)
	if fields["refused"] != "0" || fields["unreadable"] != "1" || fields["complete"] != "false" {
		t.Fatalf("directory over a file: %v (log:\n%s)", fields, log.String())
	}
}

// TestStaticScan_ConfigMapMountAtStatic: a mount at static/ has no content of its
// own to report, but the linked directory it exposes is skipped, so the run is
// incomplete and says so without a WARN.
func TestStaticScan_ConfigMapMountAtStatic(t *testing.T) {
	const ts = "..2026_12_22_10_11_12.123456789"
	content := t.TempDir()
	writeOverlayFile(t, filepath.Join(content, "static", ts, "css/main.css"), "body{}")
	if err := os.Symlink(ts, filepath.Join(content, "static/..data")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink("..data/css", filepath.Join(content, "static/css")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	log, fields := runStaticScan(t, "", content)
	if fields["refused"] != "0" || fields["unreadable"] != "0" ||
		fields["linked_dirs_skipped"] != "1" || fields["complete"] != "false" {
		t.Fatalf("mount at static/: %v (log:\n%s)", fields, log.String())
	}
	if strings.Contains(log.String(), "static file refused") || strings.Contains(log.String(), "static file unreadable") {
		t.Fatalf("a mount's own directories were reported:\n%s", log.String())
	}
}

// TestStaticScan_ConfigMapMountAtStaticCSS: a mount at static/css/ exposes no
// directory link, so a clean tree reports an all-clear.
func TestStaticScan_ConfigMapMountAtStaticCSS(t *testing.T) {
	const ts = "..2026_12_22_10_11_12.123456789"
	content := t.TempDir()
	writeOverlayFile(t, filepath.Join(content, "static/css", ts, "main.css"), "body{}")
	if err := os.Symlink(ts, filepath.Join(content, "static/css/..data")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink("..data/main.css", filepath.Join(content, "static/css/main.css")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	log, fields := runStaticScan(t, "", content)
	if fields["refused"] != "0" || fields["unreadable"] != "0" ||
		fields["linked_dirs_skipped"] != "0" || fields["complete"] != "true" {
		t.Fatalf("mount at static/css/: %v (log:\n%s)", fields, log.String())
	}
	if strings.Contains(log.String(), "static file refused") {
		t.Fatalf("a mount's own directories were reported:\n%s", log.String())
	}
}

// TestStaticScan_CommittedDotData: a committed real ..data/ is content, not mount
// plumbing, and a .gitkeep link is not scaffolding.
func TestStaticScan_CommittedDotData(t *testing.T) {
	t.Run("committed ..data directory", func(t *testing.T) {
		content := scanContent(t, func(root string) {
			writeOverlayFile(t, filepath.Join(root, "static/..data/a.css"), "x")
		})
		log, fields := runStaticScan(t, "", content)
		if fields["refused"] != "1" || fields["complete"] != "true" {
			t.Fatalf("committed ..data: %v (log:\n%s)", fields, log.String())
		}
	})
	t.Run("gitkeep as a link", func(t *testing.T) {
		content := scanContent(t, func(root string) {
			writeOverlayFile(t, filepath.Join(root, ".env"), "SECRET")
			if err := os.Symlink("../.env", filepath.Join(root, "static/.gitkeep")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		})
		log, fields := runStaticScan(t, "", content)
		if fields["refused"] != "1" {
			t.Fatalf(".gitkeep link: %v (log:\n%s)", fields, log.String())
		}
	})
}

func TestStaticScan_HiddenDirectoryIsReportedOnce(t *testing.T) {
	content := scanContent(t, func(root string) {
		for _, name := range []string{"a.css", "b.css", "c.css"} {
			writeOverlayFile(t, filepath.Join(root, "static/.private", name), "x")
		}
		// An empty hidden directory is reported once as well.
		if err := os.MkdirAll(filepath.Join(root, "static/.empty"), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	})

	log, fields := runStaticScan(t, "", content)
	if fields["refused"] != "2" { // .private and .empty, one line each
		t.Fatalf("refused = %s, want 2 (log:\n%s)", fields["refused"], log.String())
	}
	if got := strings.Count(log.String(), `msg="static file refused"`); got != 2 {
		t.Fatalf("WARN lines = %d, want 2 (log:\n%s)", got, log.String())
	}
	out := log.String()
	for _, want := range []string{"path=static/.private", "path=static/.empty"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "a.css") {
		t.Fatalf("the scan entered the hidden directory:\n%s", out)
	}
}

// TestStaticScan_IndexHTML: the scan has no index.html rule. A regular one opens
// through the view and is not reported; a link to a hidden file is refused,
// because v0.5.0 published it.
func TestStaticScan_IndexHTML(t *testing.T) {
	t.Run("regular index.html is not reported", func(t *testing.T) {
		content := scanContent(t, func(root string) {
			writeOverlayFile(t, filepath.Join(root, "static/docs/index.html"), "<html/>")
		})
		log, fields := runStaticScan(t, "", content)
		if fields["refused"] != "0" || fields["complete"] != "true" {
			t.Fatalf("regular index.html: %v (log:\n%s)", fields, log.String())
		}
	})

	t.Run("index.html that is a link to a hidden file is refused", func(t *testing.T) {
		content := scanContent(t, func(root string) {
			writeOverlayFile(t, filepath.Join(root, ".env"), "SECRET")
			if err := os.MkdirAll(filepath.Join(root, "static/docs"), 0o750); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.Symlink("../../.env", filepath.Join(root, "static/docs/index.html")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		})
		log, fields := runStaticScan(t, "", content)
		if fields["refused"] != "1" {
			t.Fatalf("linked index.html: %v (log:\n%s)", fields, log.String())
		}
		if !strings.Contains(log.String(), `msg="static file refused" path=static/docs/index.html`) {
			t.Fatalf("log does not name the link:\n%s", log.String())
		}
	})
}

// TestStaticScan_StarterTree: the tree in examples/starter has an empty static/
// directory and a .gitkeep, and reports nothing.
func TestStaticScan_StarterTree(t *testing.T) {
	starter := filepath.Join("..", "..", "examples", "starter")
	if _, err := os.Stat(starter); err != nil {
		t.Skipf("examples/starter not available: %v", err)
	}
	copied := t.TempDir()
	copyDir(t, starter, copied)
	log, fields := runStaticScan(t, "", copied)
	if fields["refused"] != "0" || fields["unreadable"] != "0" || fields["complete"] != "true" {
		t.Fatalf("examples/starter: %v (log:\n%s)", fields, log.String())
	}
}

// copyDir copies a directory tree, following nothing: the scan reads it from disk.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(src, p)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		//nolint:gosec // G304: p comes from walking the fixture tree in this test
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		//nolint:gosec // G703: target is dst joined with the same relative path
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
}

// TestStaticErrorText pins the error attribute: the system error text only, never
// the path a *fs.PathError wraps.
func TestStaticErrorText(t *testing.T) {
	inner := &fs.PathError{Op: "open", Path: "static/media", Err: syscall.EACCES}
	outer := &fs.PathError{Op: "readdir", Path: "static", Err: inner}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "errno", err: inner, want: "permission denied"},
		{name: "nested path errors", err: outer, want: "permission denied"},
		{name: "overlay refusal", err: &fs.PathError{Op: "open", Path: "static/.env", Err: fs.ErrPermission}, want: "permission denied"},
		{name: "io fault", err: &fs.PathError{Op: "open", Path: "static/x", Err: syscall.EIO}, want: "input/output error"},
		{name: "plain error", err: errors.New("nothing to unwrap"), want: "nothing to unwrap"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := staticErrorText(tc.err); got != tc.want {
				t.Fatalf("staticErrorText(%v) = %q, want %q", tc.err, got, tc.want)
			}
			if strings.Contains(staticErrorText(tc.err), "static/") {
				t.Fatalf("staticErrorText(%v) leaked a path: %q", tc.err, staticErrorText(tc.err))
			}
		})
	}
}

func TestStaticScan_WarnCapKeepsCounting(t *testing.T) {
	content := scanContent(t, func(root string) {
		for i := 0; i < 25; i++ {
			writeOverlayFile(t, filepath.Join(root, fmt.Sprintf("static/.hidden-%02d.css", i)), "x")
		}
	})
	log, fields := runStaticScan(t, "", content)
	if fields["refused"] != "25" {
		t.Fatalf("refused = %s, want 25 (log:\n%s)", fields["refused"], log.String())
	}
	if got := strings.Count(log.String(), `msg="static file refused"`); got != staticScanWarnLimit {
		t.Fatalf("WARN lines = %d, want %d", got, staticScanWarnLimit)
	}
}

func TestStaticScan_EntryCap(t *testing.T) {
	content := scanContent(t, func(root string) {
		for i := 0; i < staticScanEntryLimit; i++ {
			writeOverlayFile(t, filepath.Join(root, fmt.Sprintf("static/f%05d.css", i)), "x")
		}
	})
	log, fields := runStaticScan(t, "", content)
	if fields["complete"] != "false" {
		t.Fatalf("complete = %s, want false at the entry cap (log:\n%s)", fields["complete"], log.String())
	}
}

// TestStaticScanner_CoalescesTriggers pins the queue: at most one scan runs, and
// triggers that arrive while it runs collapse into exactly one more.
func TestStaticScanner_CoalescesTriggers(t *testing.T) {
	content := scanContent(t, nil)
	ofs, err := overlayfs.NewFromPaths("", content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	log := &capturedLog{}
	scanner := NewStaticScanner(ofs, view, slog.New(slog.NewTextHandler(log, nil)))

	// Pretend a scan is running, then trigger three times.
	scanner.mu.Lock()
	scanner.running = true
	scanner.mu.Unlock()
	for i := 0; i < 3; i++ {
		scanner.Trigger()
	}

	scanner.mu.Lock()
	queued := scanner.queued
	running := scanner.running
	scanner.mu.Unlock()
	if !running || !queued {
		t.Fatalf("after three triggers: running=%v queued=%v, want both true", running, queued)
	}

	// Drain: the run loop performs the scan that was "in flight" and then exactly
	// one more for the queued trigger, and stops.
	scanner.run()
	if got := strings.Count(log.String(), `msg="static scan completed"`); got != 2 {
		t.Fatalf("scans = %d, want 2 (the in-flight one and the single queued one)", got)
	}
	scanner.mu.Lock()
	defer scanner.mu.Unlock()
	if scanner.running || scanner.queued {
		t.Fatalf("after the drain: running=%v queued=%v, want both false", scanner.running, scanner.queued)
	}
}

// TestStaticScanner_NilIsSafe keeps the "no static directory" startup path quiet.
func TestStaticScanner_NilIsSafe(t *testing.T) {
	var scanner *StaticScanner
	scanner.Trigger() // must not panic: startup calls it only when the view exists
}

// TestStaticScan_DoesNotPinALowerLayer: the scan is a report, so it must not change
// which layer serves a later request. The content layer holds static/css/logo.svg
// and the theme layer has an empty static/css/. One overlay and one view are built;
// that same view serves the route and is given to the scan. If the scan recorded that
// the theme lacks the file, a file written into the theme afterwards would stay
// hidden; it must be served by the very next request.
func TestStaticScan_DoesNotPinALowerLayer(t *testing.T) {
	theme := t.TempDir()
	content := t.TempDir()
	if err := os.MkdirAll(filepath.Join(theme, "static/css"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeOverlayFile(t, filepath.Join(content, "static/css/logo.svg"), "content")

	ofs, err := overlayfs.NewFromPaths(theme, content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	s := New(defaultTestConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	opts := testRouteOptions()
	opts.StaticFS = view
	s.RegisterRoutes(opts)

	// The scan runs before any request, so any cache entry it leaves is its own.
	log := &capturedLog{}
	NewStaticScanner(ofs, view, slog.New(slog.NewTextHandler(log, nil))).Trigger()
	waitForScanInfo(t, log)

	// A file appears in the higher layer after the scan looked.
	writeOverlayFile(t, filepath.Join(theme, "static/css/logo.svg"), "theme")

	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/css/logo.svg", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "theme") {
		t.Fatalf("first GET /static/css/logo.svg = %d %q, want 200 with the theme's body", rec.Code, rec.Body.String())
	}
}
