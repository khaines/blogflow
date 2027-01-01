package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// contentOverlayForTest builds the content overlay through the same production
// helper main calls, then scans it with the production scanner defaults.
func contentOverlayForTest(t *testing.T, themePath, contentPath, configPath string) (*overlayfs.OverlayFS, *content.Index) {
	t.Helper()
	overlay, err := contentOverlay(themePath, contentPath, configPath)
	if err != nil {
		t.Fatalf("contentOverlay(%q, %q, %q): %v", themePath, contentPath, configPath, err)
	}
	scanner := content.NewScanner(content.NewRenderer(), "", "", 0, nil)
	idx, err := scanner.Scan(overlay)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	return overlay, idx
}

func writeContentFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const testPost = "---\ntitle: \"Hello\"\ndate: 2026-01-02\n---\n\nBody.\n"

// A start without flags serves the embedded About page: the README quick start
// promises a working blog with embedded sample content.
func TestContentOverlay_NoFlagsServesEmbeddedAboutPage(t *testing.T) {
	overlay, idx := contentOverlayForTest(t, "", "", "")

	if overlay.LayerCount() != 1 {
		t.Errorf("LayerCount = %d, want 1", overlay.LayerCount())
	}
	if len(idx.Posts) != 0 || len(idx.Pages) != 1 {
		t.Fatalf("posts = %d, pages = %d; want 0 posts and 1 page", len(idx.Posts), len(idx.Pages))
	}
	page := idx.PageBySlug["about"]
	if page == nil {
		t.Fatal("no page with slug \"about\"")
	}
	if page.Path != "pages/about.md" {
		t.Errorf("about page path = %q, want %q", page.Path, "pages/about.md")
	}

	// The published page is the embedded file, not a shadow of it.
	got, err := fs.ReadFile(overlay, "pages/about.md")
	if err != nil {
		t.Fatalf("read pages/about.md: %v", err)
	}
	want, err := fs.ReadFile(blogflow.Defaults, "content/pages/about.md")
	if err != nil {
		t.Fatalf("read embedded content/pages/about.md: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("pages/about.md differs from the embedded file")
	}

	for _, p := range []string{"templates/base.html", "static/css/main.css", "config/defaults.yaml"} {
		if _, err := overlay.Open(p); err != nil {
			t.Errorf("open %s: %v", p, err)
		}
	}

	res, err := overlay.Resolve("pages/about.md")
	if err != nil {
		t.Fatalf("resolve pages/about.md: %v", err)
	}
	if res.LayerName != "defaults" {
		t.Errorf("resolve layer = %q, want %q", res.LayerName, "defaults")
	}
}

// With --content set and the default posts and pages directories, a site
// with content of its own shows no page that its operator did not write:
// the embedded defaults pass through unchanged.
func TestContentOverlay_ContentDirHasNoAboutPage(t *testing.T) {
	dir := t.TempDir()
	writeContentFile(t, dir, "posts/hello.md", testPost)

	_, idx := contentOverlayForTest(t, "", dir, "")
	if len(idx.Pages) != 0 {
		t.Errorf("pages = %d, want 0", len(idx.Pages))
	}
	if len(idx.Posts) != 1 {
		t.Errorf("posts = %d, want 1", len(idx.Posts))
	}
}

// The operator's own pages/about.md wins over the embedded one.
func TestContentOverlay_OperatorAboutPageWins(t *testing.T) {
	dir := t.TempDir()
	writeContentFile(t, dir, "pages/about.md", "---\ntitle: \"Mine\"\nslug: \"about\"\n---\n\nMy page.\n")

	_, idx := contentOverlayForTest(t, "", dir, "")
	if len(idx.Pages) != 1 {
		t.Fatalf("pages = %d, want 1", len(idx.Pages))
	}
	if idx.PageBySlug["about"] == nil || idx.PageBySlug["about"].Title != "Mine" {
		t.Errorf("about page title = %v, want %q", idx.PageBySlug["about"], "Mine")
	}
}

// A theme and a config directory survive a start without --content: their
// layers still resolve, and the embedded page still comes from defaults.
func TestContentOverlay_ThemeAndConfigPreservedWithoutContent(t *testing.T) {
	themeDir := t.TempDir()
	writeContentFile(t, themeDir, "templates/base.html", "<html>theme</html>\n")
	configDir := t.TempDir()
	writeContentFile(t, configDir, "site.yaml", "site:\n  title: \"Mine\"\n")

	overlay, idx := contentOverlayForTest(t, themeDir, "", configDir)

	for path, wantLayer := range map[string]string{
		"templates/base.html": "theme",
		"site.yaml":           "config",
		"pages/about.md":      "defaults",
	} {
		res, err := overlay.Resolve(path)
		if err != nil {
			t.Errorf("resolve %s: %v", path, err)
			continue
		}
		if res.LayerName != wantLayer {
			t.Errorf("resolve %s layer = %q, want %q", path, res.LayerName, wantLayer)
		}
	}
	if len(idx.Pages) != 1 || idx.PageBySlug["about"] == nil {
		t.Errorf("pages = %d, want the embedded about page", len(idx.Pages))
	}
}
