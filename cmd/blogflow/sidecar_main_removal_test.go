package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sidecarRemovalVolume builds a volume with one post and one static file that a
// later publish removes, the checkout that removes them, a commit whose scan
// fails, and a good commit after it.
func sidecarRemovalVolume(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(base, "content")
	write := func(commit string, files map[string]string) {
		dir := filepath.Join(volume, ".worktrees", commit)
		for name, body := range files {
			p := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	post := func(slug, title string) string {
		return "---\ntitle: \"" + title + "\"\nslug: \"" + slug + "\"\ndate: 2026-01-01\n---\n\n" + title + "\n"
	}
	write(sidecarRemovalA, map[string]string{
		"posts/keep.md":     post("keep", "Keep This"),
		"posts/gone.md":     post("gone", "Gone Soon"),
		"static/css/x.css":  "/* keep */\n",
		"static/css/by.css": "/* removal */\n",
	})
	write(sidecarRemovalB, map[string]string{
		"posts/keep.md":    post("keep", "Keep This"),
		"static/css/x.css": "/* keep */\n",
	})
	// A commit whose scan fails: two posts with one slug.
	write(sidecarRemovalC, map[string]string{
		"posts/keep.md":    post("keep", "Keep This"),
		"posts/one.md":     post("dup", "First Duplicate"),
		"posts/two.md":     post("dup", "Second Duplicate"),
		"static/css/x.css": "/* keep */\n",
	})
	write(sidecarRemovalD, map[string]string{
		"posts/keep.md":    post("keep", "Keep This"),
		"static/css/x.css": "/* keep */\n",
	})
	if err := os.Symlink(".worktrees/"+sidecarRemovalA, filepath.Join(volume, "current")); err != nil {
		t.Fatal(err)
	}
	return volume
}

const (
	sidecarRemovalA = "a111111111111111111111111111111111111111"
	sidecarRemovalB = "b222222222222222222222222222222222222222"
	sidecarRemovalC = "c333333333333333333333333333333333333333"
	sidecarRemovalD = "d444444444444444444444444444444444444444"
)

// sidecarRemovalChecks reads the six places a removed post and its static file
// appear.
func sidecarRemovalChecks(t *testing.T, port int) map[string]string {
	t.Helper()
	status := func(path string) (int, string) { return sidecarMainGet(t, port, path) }
	out := map[string]string{}
	st, _ := status("/posts/gone")
	out["post"] = fmt.Sprint(st)
	_, home := status("/")
	out["home"] = sidecarRemovalPresent(home)
	_, feed := status("/feed.xml")
	out["feed"] = sidecarRemovalPresent(feed)
	_, sitemap := status("/sitemap.xml")
	out["sitemap"] = sidecarRemovalPresent(sitemap)
	_, search := status("/search?q=Gone")
	out["search"] = sidecarRemovalPresent(search)
	st, _ = status("/static/css/by.css")
	out["static"] = fmt.Sprint(st)
	return out
}

// sidecarRemovalPresent says whether the removed post or its file still appears.
func sidecarRemovalPresent(body string) string {
	for _, needle := range []string{"Gone Soon", "/posts/gone", "by.css"} {
		if strings.Contains(body, needle) {
			return "online"
		}
	}
	return "gone"
}

// TestMainRemovesAPost checks the removal with the real binary: a
// publish that removes a post and a static file takes both off every address,
// also when a dangling link or a commit that fails to scan came before it.
func TestMainRemovesAPost(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	start := func(t *testing.T) (string, int, *lockedBuffer) {
		volume := sidecarRemovalVolume(t)
		cfg := sidecarMainConfig(t, "site:\n  title: \"Removal\"\n  base_url: \"http://localhost:8080\"")
		_, port, log := sidecarMainStart(t, bin,
			[]string{"--content", filepath.Join(volume, "current"), "--config", cfg},
			[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"})
		return volume, port, log
	}
	// beforeThePush: every address lists the post that the push removes, so the
	// checks below cannot pass on a site that was empty from the start.
	expectStillOnline := func(t *testing.T, port int) {
		t.Helper()
		if got := sidecarRemovalChecks(t, port); got["post"] != "200" || got["home"] != "online" ||
			got["feed"] != "online" || got["sitemap"] != "online" || got["search"] != "online" ||
			got["static"] != "200" {
			t.Fatalf("before the push every address must list the post, got %v", got)
		}
	}
	expectRemoved := func(t *testing.T, port int, log *lockedBuffer) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		var last map[string]string
		for time.Now().Before(deadline) {
			last = sidecarRemovalChecks(t, port)
			if last["post"] == "404" && last["home"] == "gone" && last["feed"] == "gone" &&
				last["sitemap"] == "gone" && last["search"] == "gone" && last["static"] == "404" {
				// What the push keeps still answers.
				for _, path := range []string{"/posts/keep", "/static/css/x.css"} {
					if status, _ := sidecarMainGet(t, port, path); status != http.StatusOK {
						t.Fatalf("%s answered %d after the push; log:\n%s", path, status, log.String())
					}
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("the removed post is still online: %v; log:\n%s", last, log.String())
	}

	for _, row := range []struct {
		name  string
		phase func(t *testing.T, volume string, port int, log *lockedBuffer)
	}{
		{"plain publish", func(t *testing.T, volume string, port int, log *lockedBuffer) {
			sidecarMainPublish(t, volume, sidecarRemovalB, sidecarRemovalA)
		}},
		{"after a dangling link", func(t *testing.T, volume string, port int, log *lockedBuffer) {
			link := filepath.Join(volume, "current")
			tmp := link + ".tmp"
			if err := os.Symlink(".worktrees/"+strings.Repeat("9", 40), tmp); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, link); err != nil {
				t.Fatal(err)
			}
			const warn = "sidecar sync: cannot follow the link — the old posts and pages stay online"
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) && sidecarMainLine(log, warn) == "" {
				time.Sleep(50 * time.Millisecond)
			}
			line := sidecarMainLine(log, warn)
			if line == "" {
				t.Fatalf("the dangling link was not reported; log:\n%s", log.String())
			}
			if !strings.Contains(line, `reason="no such file or directory"`) {
				t.Fatalf("the warning line = %q, want reason=\"no such file or directory\"", line)
			}
			if strings.Contains(log.String(), ".worktrees") {
				t.Fatalf("a log line names the target; log:\n%s", log.String())
			}
			expectStillOnline(t, port)
			sidecarMainPublish(t, volume, sidecarRemovalB, sidecarRemovalA)
		}},
		{"after a commit that fails to scan", func(t *testing.T, volume string, port int, log *lockedBuffer) {
			sidecarMainPublish(t, volume, sidecarRemovalC, "")
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) && !strings.Contains(log.String(), "content reload failed") {
				time.Sleep(50 * time.Millisecond)
			}
			if !strings.Contains(log.String(), "content reload failed") {
				t.Fatalf("the broken commit did not fail to scan; log:\n%s", log.String())
			}
			// The link was followed, so /static/ already comes from the new checkout;
			// the posts, the feed, the sitemap and the search keep the previous
			// content, so the removed post is still online there.
			if got := sidecarRemovalChecks(t, port); got["post"] != "200" || got["feed"] != "online" {
				t.Fatalf("the previous content must keep serving, got %v", got)
			}
			if strings.Contains(log.String(), "revision="+sidecarRemovalC) {
				t.Fatalf("the failing commit was reported as published; log:\n%s", log.String())
			}
			sidecarMainPublish(t, volume, sidecarRemovalD, sidecarRemovalC)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			volume, port, log := start(t)
			expectStillOnline(t, port)
			row.phase(t, volume, port, log)
			expectRemoved(t, port, log)
		})
	}
}
