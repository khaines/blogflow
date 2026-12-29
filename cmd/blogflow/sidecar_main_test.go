package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// The checkouts a git-sync link names are commit hashes.
const (
	sidecarMainCommitA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	sidecarMainCommitB = "8f5f0b4f2f0b6b0e6c8e1f3d5a7b9c1d3e5f7a90"
)

// sidecarMainVolume builds a content volume with two checkouts and a link that
// names the first one.
func sidecarMainVolume(t *testing.T) string {
	t.Helper()
	return sidecarMainVolumeUnder(t, "")
}

// sidecarMainVolumeUnder builds the volume with the posts and static files in a
// subdirectory of each checkout, as a repository that keeps them in docs/ does.
func sidecarMainVolumeUnder(t *testing.T, prefix string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(base, "content")
	for commit, body := range map[string]string{sidecarMainCommitA: "A", sidecarMainCommitB: "B"} {
		base := filepath.Join(volume, ".worktrees", commit, prefix)
		posts := filepath.Join(base, "posts")
		static := filepath.Join(base, "static", "css")
		for _, dir := range []string{posts, static} {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(posts, "hello.md"),
			[]byte("---\ntitle: \"Hello "+body+"\"\nslug: \"hello\"\ndate: 2026-01-01\n---\n\n"+body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(static, "x.css"), []byte("/* "+body+" */\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(".worktrees/"+sidecarMainCommitA, filepath.Join(volume, "current")); err != nil {
		t.Fatal(err)
	}
	return volume
}

// sidecarMainPublish points the link at another checkout and deletes the one it
// replaced, as git-sync does.
func sidecarMainPublish(t *testing.T, volume, commit, old string) {
	t.Helper()
	link := filepath.Join(volume, "current")
	tmp := link + ".tmp"
	if err := os.Symlink(".worktrees/"+commit, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
	if old != "" {
		if err := os.RemoveAll(filepath.Join(volume, ".worktrees", old)); err != nil {
			t.Fatal(err)
		}
	}
}

// sidecarMainConfig writes a configuration that enables search and the sidecar
// strategy, so the run is the shape the guide describes.
func sidecarMainConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	site := body + "\ncontent:\n  posts_dir: posts\nsearch:\n  enabled: true\nsync:\n  strategy: sidecar\n"
	if err := os.WriteFile(filepath.Join(dir, "site.yaml"), []byte(site), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// sidecarMainStart starts the binary and waits until it answers.
func sidecarMainStart(t *testing.T, bin string, args, env []string) (*exec.Cmd, int, *lockedBuffer) {
	t.Helper()
	port := freePort(t)
	log := &lockedBuffer{}
	//nolint:gosec // G204: the binary was built by this test
	cmd := exec.Command(bin, append(args, "--port", fmt.Sprint(port))...)
	cmd.Env = envWithout(append(env, os.Environ()...), "BLOGFLOW_", "OTEL_")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port)) //nolint:noctx // a local probe
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return cmd, port, log
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no answer from the server; log:\n%s", log.String())
	return nil, 0, nil
}

// sidecarMainLine returns the first line of the log that holds msg, and "".
func sidecarMainLine(log *lockedBuffer, msg string) string {
	for _, line := range strings.Split(log.String(), "\n") {
		if strings.Contains(line, msg) {
			return line
		}
	}
	return ""
}

// sidecarMainProbe reads one address and returns its status, or 0 while nothing
// listens there yet.
func sidecarMainProbe(port int, path string) int {
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path)) //nolint:noctx // a local probe
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// sidecarMainGet reads one address and returns its status and body.
func sidecarMainGet(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path)) //nolint:noctx // a local probe
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

// sidecarMainWaitFor reads an address until the body holds want, and fails after
// the deadline with the log.
func sidecarMainWaitFor(t *testing.T, port int, path, want string, log *lockedBuffer) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		status, body := sidecarMainGet(t, port, path)
		last = fmt.Sprintf("%d %q", status, body)
		if status == http.StatusOK && strings.Contains(body, want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s never held %q; last answer %s; log:\n%s", path, want, last, log.String())
}

// TestMainSidecarFollowsTheLink is the production wiring end to end: the real
// binary, the link switched, the replaced checkout deleted, and no restart.
func TestMainSidecarFollowsTheLink(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	for _, row := range []struct {
		name    string
		volume  func(*testing.T) string
		content func(volume string) string
	}{
		{
			"content at the link", sidecarMainVolume,
			func(volume string) string { return filepath.Join(volume, "current") },
		},
		{
			"content in a docs subdirectory", func(t *testing.T) string { return sidecarMainVolumeUnder(t, "docs") },
			func(volume string) string { return filepath.Join(volume, "current", "docs") },
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			volume := row.volume(t)
			content := row.content(volume)
			cfg := sidecarMainConfig(t, "site:\n  title: \"Sidecar\"\n  base_url: \"http://localhost:8080\"")
			_, port, log := sidecarMainStart(t, bin,
				[]string{"--content", content, "--config", cfg},
				[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"})

			// The start line names the directory that is watched, which is --content
			// and not the default, and the commit the startup scan read.
			start := sidecarMainLine(log, "sidecar strategy started")
			if !strings.Contains(start, "dir="+content) || !strings.Contains(start, "revision="+sidecarMainCommitA) {
				t.Fatalf("the start line = %q, want dir=%s and revision=%s", start, content, sidecarMainCommitA)
			}

			if status, body := sidecarMainGet(t, port, "/posts/hello"); status != http.StatusOK || !strings.Contains(body, "Hello A") {
				t.Fatalf("before the switch: %d %q", status, body)
			}
			sidecarMainPublish(t, volume, sidecarMainCommitB, sidecarMainCommitA)
			sidecarMainWaitFor(t, port, "/posts/hello", "Hello B", log)
			sidecarMainWaitFor(t, port, "/static/css/x.css", "/* B */", log)
			if status, _ := sidecarMainGet(t, port, "/posts/hello"); status != http.StatusOK {
				t.Fatalf("the post answered %d after the switch", status)
			}
			// The line follows the reload, which publishes the posts before it returns.
			var update string
			for deadline := time.Now().Add(15 * time.Second); update == "" && time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
				update = sidecarMainLine(log, "sidecar sync: content updated")
			}
			if !strings.Contains(update, "dir="+content) || !strings.Contains(update, "revision="+sidecarMainCommitB) {
				t.Fatalf("the update line = %q, want dir=%s and revision=%s; log:\n%s", update, content, sidecarMainCommitB, log.String())
			}
		})
	}
}

// sidecarFullVolume builds a content volume whose checkouts hold content,
// configuration and theme, as one repository that serves all three would, and
// a link that names the first checkout.
func sidecarFullVolume(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(base, "content")
	for commit, body := range map[string]string{sidecarMainCommitA: "A", sidecarMainCommitB: "B"} {
		root := filepath.Join(volume, ".worktrees", commit)
		for _, dir := range []string{"posts", "config", "theme/static/css", "theme/templates/partials"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		files := map[string]string{
			"posts/hello.md":                          "---\ntitle: \"Hello " + body + "\"\nslug: \"hello\"\ndate: 2026-01-01\n---\n\n" + body + "\n",
			"config/site.yaml":                        "site:\n  title: \"Config " + body + "\"\n  base_url: \"http://localhost:8080\"\n  homepage: static:home.html\ncontent:\n  posts_dir: posts\n",
			"config/home.html":                        "<p>Home " + body + "</p>\n",
			"theme/static/css/theme.css":              "/* theme " + body + " */\n",
			"theme/templates/partials/post-meta.html": "{{define \"post-meta\"}}<div class=\"post-meta\">meta " + body + "</div>{{end}}\n",
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Symlink(".worktrees/"+sidecarMainCommitA, filepath.Join(volume, "current")); err != nil {
		t.Fatal(err)
	}
	return volume
}

// TestMainSidecarFollowsThemeAndConfigLinks is the production wiring end to end
// for #440: one git-sync link feeds --content, --theme and --config, and one
// switch moves every layer without a restart. The replaced checkout stays, so a
// stale value cannot be confused with a layer that fell back to a lower one.
func TestMainSidecarFollowsThemeAndConfigLinks(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	volume := sidecarFullVolume(t)
	content := filepath.Join(volume, "current")
	_, port, log := sidecarMainStart(t, bin,
		[]string{"--content", content, "--theme", filepath.Join(content, "theme"), "--config", filepath.Join(content, "config")},
		[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"})

	// Each row names the layer it proves: the post body (content), the page
	// title (site.yaml through the configuration overlay), the post-meta marker
	// (the theme layer, re-parsed), the static homepage (the configuration
	// layer of the content overlay, per request) and the theme's static file
	// (the theme layer, per request).
	rows := func(body string) []struct{ path, want string } {
		return []struct{ path, want string }{
			{"/posts/hello", "Hello " + body},
			{"/posts/hello", "Config " + body},
			{"/posts/hello", "meta " + body},
			{"/", "Home " + body},
			{"/static/css/theme.css", "theme " + body},
		}
	}
	for _, row := range rows("A") {
		sidecarMainWaitFor(t, port, row.path, row.want, log)
	}

	sidecarMainPublish(t, volume, sidecarMainCommitB, "")
	for _, row := range rows("B") {
		sidecarMainWaitFor(t, port, row.path, row.want, log)
	}
}

// TestMainSidecarReloadMetrics scrapes the real binary's ops port: the three
// outcomes exist at 0 from the start, and a switch counts one published reload.
func TestMainSidecarReloadMetrics(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	volume := sidecarMainVolume(t)
	opsPort := freePort(t)
	content := filepath.Join(volume, "current")
	_, port, log := sidecarMainStart(t, bin,
		[]string{"--content", content, "--config", sidecarMainConfig(t, "site:\n  title: \"Metrics\"")},
		[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar", "BLOGFLOW_SERVER_OPS_PORT=" + fmt.Sprint(opsPort)})

	// The main listener answers before the ops listener exists, so the ops port is
	// waited for on its own, with a deadline.
	opsUp := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if sidecarMainProbe(opsPort, "/metrics") == http.StatusOK {
			opsUp = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !opsUp {
		t.Fatalf("the ops port never answered; log:\n%s", log.String())
	}

	series := func(outcome string) string {
		return `blogflow_sync_reload_total{outcome="` + outcome + `",strategy="sidecar"} `
	}
	status, body := sidecarMainGet(t, opsPort, "/metrics")
	if status != http.StatusOK {
		t.Fatalf("/metrics answered %d; log:\n%s", status, log.String())
	}
	for _, outcome := range []string{"ok", "relink_failed", "reload_failed"} {
		if !strings.Contains(body, series(outcome)+"0\n") {
			t.Fatalf("%s is not 0 right after the start; log:\n%s", series(outcome), log.String())
		}
	}

	// The switch is followed, and the old checkout stays, so no watcher event adds
	// a second reload to the count.
	sidecarMainPublish(t, volume, sidecarMainCommitB, "")
	sidecarMainWaitFor(t, port, "/posts/hello", "Hello B", log)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		_, body = sidecarMainGet(t, opsPort, "/metrics")
		if strings.Contains(body, series("ok")+"1\n") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("one switch did not count one ok reload; metrics:\n%s\nlog:\n%s", body, log.String())
}

// TestMainSidecarDoesNotCreateTheContentPath pins the cold start: BlogFlow must
// not create a real directory where git-sync needs its link, and must say why it
// stopped.
func TestMainSidecarDoesNotCreateTheContentPath(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "content", "current")

	log := &lockedBuffer{}
	//nolint:gosec // G204: the binary was built by this test
	cmd := exec.Command(bin, "--content", link, "--config", sidecarMainConfig(t, "site:\n  title: \"S\""))
	cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"), "BLOGFLOW_SYNC_STRATEGY=sidecar")
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !startWaiter(cmd).wait(20 * time.Second) {
		_ = cmd.Process.Kill()
		t.Fatal("the process kept running with no content directory")
	}
	if cmd.ProcessState.Success() {
		t.Fatalf("it exited 0 with no content directory; log:\n%s", log.String())
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("the content path was created (%v); it must stay absent for git-sync", err)
	}
	if !strings.Contains(log.String(), "content directory not found") {
		t.Fatalf("no line about the missing content directory; log:\n%s", log.String())
	}
}

// TestMainSidecarWithoutContentLogsAnError pins that the strategy with nothing to
// serve says so, and does not stop the site.
func TestMainSidecarWithoutContentLogsAnError(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	_, port, log := sidecarMainStart(t, bin,
		[]string{"--config", sidecarMainConfig(t, "site:\n  title: \"No content\"")},
		[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"})
	if status, _ := sidecarMainGet(t, port, "/healthz"); status != http.StatusOK {
		t.Fatalf("the server stopped without --content; log:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "sync will not follow git-sync — --content is not set") {
		t.Fatalf("no error about the missing --content; log:\n%s", log.String())
	}
}

// TestMainWarnsAboutLinksThatAreNotFollowed pins the startup warnings that say
// a path keeps the directory it has: a link in the --content path that names no
// checkout, and — only when the sidecar has no --content, so no relinker is
// wired and no link is followed — a theme or config path inside a checkout.
//
// A healthy git-sync link, a followed theme or config link, and every other
// strategy log neither of them.
func TestMainWarnsAboutLinksThatAreNotFollowed(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	const (
		checkoutWarn = "git-sync updates are not followed for this directory"
		contentWarn  = "links in the --content path are read only at startup"
	)

	volume := sidecarMainVolume(t)
	base := filepath.Dir(volume)
	checkout := filepath.Join(volume, ".worktrees", sidecarMainCommitA)
	// A theme and a configuration inside the checkout, behind the link.
	themeInCheckout := filepath.Join(checkout, "theme")
	configInCheckout := filepath.Join(checkout, "config")
	for _, dir := range []string{themeInCheckout, configInCheckout} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(configInCheckout, "site.yaml"),
		[]byte("site:\n  title: \"In a checkout\"\nsync:\n  strategy: sidecar\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := sidecarMainConfig(t, "site:\n  title: \"Plain\"")

	// A content directory that only a link above it reaches, with no checkout in
	// the path.
	plain := filepath.Join(base, "real", "plain")
	if err := os.MkdirAll(plain, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "linked")); err != nil {
		t.Fatal(err)
	}
	linkedPlain := filepath.Join(base, "linked", "plain")

	for _, row := range []struct {
		name string
		args []string
		env  []string
		want []string
		gone []string
	}{
		{
			"a healthy git-sync link",
			[]string{"--content", filepath.Join(volume, "current"), "--config", cfg},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"},
			nil,
			[]string{checkoutWarn, contentWarn},
		},
		{
			"the theme inside a checkout",
			[]string{"--content", filepath.Join(volume, "current"), "--theme", filepath.Join(volume, "current", "theme"), "--config", cfg},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"},
			nil,
			[]string{checkoutWarn, contentWarn},
		},
		{
			"the config inside a checkout",
			[]string{"--content", filepath.Join(volume, "current"), "--config", filepath.Join(volume, "current", "config")},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"},
			nil,
			[]string{checkoutWarn, contentWarn},
		},
		{
			// No --content: buildSyncStrategy wires no relinker, so nothing is
			// followed and the theme inside a checkout is still reported.
			"the sidecar without --content does not follow the theme",
			[]string{"--theme", filepath.Join(volume, "current", "theme")},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"},
			[]string{checkoutWarn, "flag=--theme", "dir=" + filepath.Join(volume, "current", "theme")},
			[]string{contentWarn},
		},
		{
			"a content directory below a linked parent",
			[]string{"--content", linkedPlain, "--config", cfg},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"},
			[]string{contentWarn, "dir=" + linkedPlain},
			[]string{checkoutWarn},
		},
		{
			// A path with no link in it at all: every element is real, so there is
			// nothing that could be switched.
			"a plain content directory",
			[]string{"--content", plain, "--config", cfg},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"},
			nil,
			[]string{checkoutWarn, contentWarn},
		},
		{
			// The same two paths as the rows above, with a strategy that has no link
			// of its own to follow.
			"another strategy logs neither",
			[]string{"--content", linkedPlain, "--theme", filepath.Join(volume, "current", "theme"), "--config", cfg},
			[]string{"BLOGFLOW_SYNC_STRATEGY=watch"},
			nil,
			[]string{checkoutWarn, contentWarn},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, _, log := sidecarMainStart(t, bin, row.args, row.env)
			for _, want := range row.want {
				if !strings.Contains(log.String(), want) {
					t.Fatalf("no %q in the log; log:\n%s", want, log.String())
				}
			}
			for _, gone := range row.gone {
				if strings.Contains(log.String(), gone) {
					t.Fatalf("the log holds %q, which must not be logged here; log:\n%s", gone, log.String())
				}
			}
		})
	}
}

// TestStartupRevisionComesFromTheLayer pins that the start line names the commit
// the startup scan read, although the link moves before the strategy is built.
func TestStartupRevisionComesFromTheLayer(t *testing.T) {
	volume := sidecarMainVolume(t)
	link := filepath.Join(volume, "current")
	ofs, err := overlayfs.NewFromPaths("", link, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	if got := startupRevision(link, ofs); got != sidecarMainCommitA {
		t.Fatalf("before the switch: %q, want %s", got, sidecarMainCommitA)
	}
	// The link moves after the layer was made, before the strategy is wired.
	sidecarMainPublish(t, volume, sidecarMainCommitB, sidecarMainCommitA)
	if got := startupRevision(link, ofs); got != sidecarMainCommitA {
		t.Fatalf("after the switch: %q, want the commit the scan read (%s)", got, sidecarMainCommitA)
	}
}

// TestStartupRevisionWithoutACheckout pins that a path that names no checkout has
// no revision, so the start line leaves it out.
func TestStartupRevisionWithoutACheckout(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(base, "content")
	if err := os.MkdirAll(plain, 0o750); err != nil {
		t.Fatal(err)
	}
	ofs, err := overlayfs.NewFromPaths("", plain, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	if got := startupRevision(plain, ofs); got != "" {
		t.Fatalf("a plain directory: %q, want no revision", got)
	}
}
