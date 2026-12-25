package main

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// staticAssetFixture writes a content layer with a public file, a dotfile and a
// public link to that dotfile, plus a Kubernetes-style ConfigMap theme whose
// static/css/main.css shadows the content one.
func staticAssetFixture(t *testing.T) (contentDir, themeDir string) {
	t.Helper()
	contentDir = t.TempDir()
	writeFile := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	writeFile(filepath.Join(contentDir, "posts/hello.md"),
		"---\ntitle: \"Hello\"\nslug: \"hello\"\ndate: 2026-01-02\ntags: [\"go\"]\ndraft: false\n---\nBody.\n")
	writeFile(filepath.Join(contentDir, "static/css/content.css"), "body{content}")
	writeFile(filepath.Join(contentDir, "static/.env"), "SECRET_TOKEN=static")
	writeFile(filepath.Join(contentDir, ".env"), "SECRET_TOKEN=root")
	if err := os.MkdirAll(filepath.Join(contentDir, "static/media"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink("../../.env", filepath.Join(contentDir, "static/media/brand.svg")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	const ts = "..2026_12_22_10_11_12.123456789"
	themeDir = t.TempDir()
	writeFile(filepath.Join(themeDir, ts, "static/css/main.css"), "body{theme}")
	if err := os.Symlink(ts, filepath.Join(themeDir, "..data")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink("..data/static", filepath.Join(themeDir, "static")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	checkFixtureLinks(t, contentDir)
	checkFixtureLinks(t, themeDir)
	return contentDir, themeDir
}

// checkFixtureLinks fails when a symlink in the tree does not resolve: a dangling
// link would make its row prove nothing.
func checkFixtureLinks(t *testing.T, root string) {
	t.Helper()
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		if _, statErr := os.Stat(p); statErr != nil { // follows the link
			rel, _ := filepath.Rel(root, p)
			t.Errorf("fixture link %s does not resolve: %v", rel, statErr)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk fixture: %v", walkErr)
	}
}

// startBlogflow starts the built binary and waits for its readiness endpoint.
func startBlogflow(t *testing.T, bin, contentDir, themeDir string, port int) (*exec.Cmd, *procWaiter, *lockedBuffer) {
	t.Helper()
	//nolint:gosec // G204: bin is built by this test and the arguments are temp dirs
	cmd := exec.Command(bin,
		"--content", contentDir,
		"--theme", themeDir,
		"--port", strconv.Itoa(port),
	)
	cmd.Env = envWithout(os.Environ(), "BLOGFLOW_", "OTEL_")
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	w := startWaiter(cmd)
	t.Cleanup(func() {
		if !w.exited() {
			_ = cmd.Process.Kill()
		}
		_ = w.wait(5 * time.Second)
	})

	deadline := time.Now().Add(20 * time.Second)
	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:noctx,gosec // test-only request to a local port
		if err == nil {
			_ = resp.Body.Close()
			return cmd, w, out
		}
		if w.exited() {
			t.Fatalf("process exited before it served; output:\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no ready response on %s; output:\n%s", url, out.String())
	return nil, nil, nil
}

// getStatusAndBody fetches a path from the running server.
func getStatusAndBody(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path)) //nolint:noctx,gosec // test-only
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if readErr != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

// waitForLogLine waits for want to appear n times in the process output.
func waitForLogLine(t *testing.T, out *lockedBuffer, want string, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Count(out.String(), want) >= n {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("waited for %d x %q; output:\n%s", n, want, out.String())
}

// TestMainServesStaticThroughThePublicView is T4: the production wiring (main.go
// builds the PublicSub view, RegisterRoutes applies safeStaticFS) is what the
// tests above assume. Without this row main.go could go back to fs.Sub with every
// other test green.
func TestMainServesStaticThroughThePublicView(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	contentDir, themeDir := staticAssetFixture(t)
	port := freePort(t)

	_, _, out := startBlogflow(t, bin, contentDir, themeDir, port)

	// The ConfigMap theme's file wins over the content layer's.
	if code, body := getStatusAndBody(t, port, "/static/css/main.css"); code != http.StatusOK || !strings.Contains(body, "body{theme}") {
		t.Fatalf("GET /static/css/main.css = %d %q, want the theme's file", code, body)
	}
	// A public-named link to a dotfile is refused.
	if code, body := getStatusAndBody(t, port, "/static/media/brand.svg"); code != http.StatusNotFound {
		t.Fatalf("GET /static/media/brand.svg = %d %q, want 404", code, body)
	}
	// The directory listing is gone.
	if code, _ := getStatusAndBody(t, port, "/static/"); code != http.StatusNotFound {
		t.Fatalf("GET /static/ = %d, want 404", code)
	}

	// The startup check names the dotfile and the refused link, and says it
	// covered the whole tree.
	waitForLogLine(t, out, `msg="static scan completed"`, 1)
	logged := out.String()
	if !strings.Contains(logged, `msg="static file refused" path=static/.env`) {
		t.Fatalf("the scan did not report static/.env:\n%s", logged)
	}
	if !strings.Contains(logged, `msg="static file refused" path=static/media/brand.svg`) {
		t.Fatalf("the scan did not report the refused link:\n%s", logged)
	}
	if !strings.Contains(logged, "refused=2 unreadable=0 linked_dirs_skipped=0 complete=true") {
		t.Fatalf("the scan totals are wrong:\n%s", logged)
	}
}

// TestMainStaticScanRunsAgainAfterAReload: a content reload triggers a second
// check, so the last INFO line describes the latest content.
func TestMainStaticScanRunsAgainAfterAReload(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	contentDir, themeDir := staticAssetFixture(t)
	port := freePort(t)

	_, _, out := startBlogflow(t, bin, contentDir, themeDir, port)
	waitForLogLine(t, out, `msg="static scan completed"`, 1)

	// Adding a public file is a content change the watch strategy reloads.
	if err := os.WriteFile(filepath.Join(contentDir, "static/css/added.css"), []byte("body{added}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	waitForLogLine(t, out, `msg="content reloaded"`, 1)
	waitForLogLine(t, out, `msg="static scan completed"`, 2)
	if code, _ := getStatusAndBody(t, port, "/static/css/added.css"); code != http.StatusOK {
		t.Fatalf("GET /static/css/added.css = %d after the reload, want 200", code)
	}
}

// TestMainHomepageRefusedFallsBack pins the homepage wiring: main.go hands the
// handler a view of the overlay root, so a homepage that is a link to a hidden
// file is refused and the post list is shown. With the plain overlay in its place
// the dotfile would be served.
func TestMainHomepageRefusedFallsBack(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	contentDir, themeDir := staticAssetFixture(t)
	port := freePort(t)

	// docs/index.html is a link to the content dotfile.
	if err := os.MkdirAll(filepath.Join(contentDir, "docs"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink("../.env", filepath.Join(contentDir, "docs/index.html")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	//nolint:gosec // G204: bin is built by this test and the arguments are temp dirs
	cmd := exec.Command(bin,
		"--content", contentDir,
		"--theme", themeDir,
		"--port", strconv.Itoa(port),
	)
	cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"),
		"BLOGFLOW_SITE_HOMEPAGE=static:docs/index.html")
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	w := startWaiter(cmd)
	t.Cleanup(func() {
		if !w.exited() {
			_ = cmd.Process.Kill()
		}
		_ = w.wait(5 * time.Second)
	})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port)) //nolint:noctx,gosec // test-only
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if w.exited() {
			t.Fatalf("process exited before it served; output:\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	code, body := getStatusAndBody(t, port, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", code)
	}
	if strings.Contains(body, "SECRET_TOKEN") {
		t.Fatalf("GET / published the dotfile: %q", body)
	}
	if !strings.Contains(body, "Hello") {
		t.Fatalf("GET / = %q, want the post list", body)
	}
	waitForLogLine(t, out, `msg="static homepage refused, falling back to post list" path=docs/index.html`, 1)
}

// TestMainHomepageDirectoryCannotBeEntered pins the fallback for a homepage file
// that cannot be reached: the file is public and is not a link, but a directory on
// the way to it cannot be entered. The site shows the post list, and the log names
// the overlay path, never the host path.
func TestMainHomepageDirectoryCannotBeEntered(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	if os.Geteuid() == 0 {
		t.Skip("a mode-0600 fixture says nothing when run as root")
	}
	bin := buildBlogflowBinary(t)
	contentDir, themeDir := staticAssetFixture(t)
	port := freePort(t)

	docs := filepath.Join(contentDir, "docs")
	// Readable but not enterable, which is the shape this test needs. The modes are
	// named, so gosec's file-mode rule (G302) does not read them as a file
	// fixture: a directory may legitimately be looser than 0600.
	unenterable := os.FileMode(0o600)
	restorable := os.FileMode(0o750)
	if err := os.MkdirAll(docs, restorable); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(docs, "index.html"), []byte("<html>homepage</html>"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(docs, unenterable); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(docs, restorable) })

	//nolint:gosec // G204: bin is built by this test and the arguments are temp dirs
	cmd := exec.Command(bin,
		"--content", contentDir,
		"--theme", themeDir,
		"--port", strconv.Itoa(port),
	)
	cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"),
		"BLOGFLOW_SITE_HOMEPAGE=static:docs/index.html")
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	w := startWaiter(cmd)
	t.Cleanup(func() {
		if !w.exited() {
			_ = cmd.Process.Kill()
		}
		_ = w.wait(5 * time.Second)
	})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port)) //nolint:noctx,gosec // test-only
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if w.exited() {
			t.Fatalf("process exited before it served; output:\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	code, body := getStatusAndBody(t, port, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", code)
	}
	if strings.Contains(body, "homepage</html>") {
		t.Fatalf("GET / served the homepage file from a directory it may not enter: %q", body)
	}
	if !strings.Contains(body, "Hello") {
		t.Fatalf("GET / = %q, want the post list", body)
	}
	waitForLogLine(t, out, `msg="static homepage file not found, falling back to post list" path=docs/index.html`, 1)
	// The homepage and static scan lines name the overlay path. Other lines, such
	// as the gitops watcher's about a directory it cannot walk, can name the host
	// path and are not this check's subject.
	for _, line := range strings.Split(out.String(), "\n") {
		if !strings.Contains(line, "static homepage") && !strings.Contains(line, "static file refused") {
			continue
		}
		for _, host := range []string{contentDir, themeDir, filepath.Dir(contentDir)} {
			if strings.Contains(line, host) {
				t.Fatalf("a static line names the host path %q: %s", host, line)
			}
		}
	}
}
