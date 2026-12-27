package theme

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// linkBase renders two partials, so a test needs no page data. The footer comes
// from the defaults: a link must not hide it.
const (
	linkBase   = `{{template "partials/header.html" .}}{{template "partials/footer.html" .}}`
	linkHeader = `{{define "partials/header.html"}}LINKED{{end}}`
)

// linkTree writes files below a new directory. A value that starts with "->" is
// a symbolic link to the rest of it.
func linkTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["theme/templates/base.html"] = linkBase
	for name, v := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		var err error
		if target, ok := strings.CutPrefix(v, "->"); ok {
			err = os.Symlink(target, p)
		} else {
			err = os.WriteFile(p, []byte(v), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// linkEngine loads an engine over root/theme and the built-in defaults.
func linkEngine(t *testing.T, root string) (*Engine, error) {
	t.Helper()
	o, err := overlayfs.NewFromPaths(filepath.Join(root, "theme"), "", "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	return NewEngine(o)
}

func linkRender(t *testing.T, e *Engine) string {
	t.Helper()
	data := map[string]any{"Site": map[string]any{"Title": "T"}, "Search": nil}
	out, err := e.RenderToString(context.Background(), "templates/list.html", data)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return out
}

func TestNewEngine_LoadsLinkedTemplateDirectory(t *testing.T) {
	const ts = "..2026_01_01_00_00_00.111"
	for name, files := range map[string]map[string]string{
		"link inside the theme": {
			"theme/shared/header.html": linkHeader,
			"theme/templates/partials": "->../shared",
		},
		"ConfigMap mount with a path in items": {
			"theme/templates/" + ts + "/partials/header.html": linkHeader,
			"theme/templates/..data":                          "->" + ts,
			"theme/templates/partials":                        "->..data/partials",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := linkEngine(t, linkTree(t, files))
			if err != nil {
				t.Fatal(err)
			}
			if out := linkRender(t, e); !strings.Contains(out, "LINKED") || !strings.Contains(out, "site-footer") {
				t.Errorf("render = %q, want the linked partial and the built-in footer", out)
			}
		})
	}
}

func TestNewEngine_RefusesTemplateLinkItCannotFollow(t *testing.T) {
	for name, tc := range map[string]struct{ link, target string }{
		"out of the theme": {"partials", "../../shared"},
		"into .git":        {"partials", "../.git/x"},
		"loop":             {"again", "."},
	} {
		t.Run(name, func(t *testing.T) {
			root := linkTree(t, map[string]string{
				"shared/header.html":       linkHeader,
				"theme/.git/x/header.html": linkHeader,
			})
			e, err := linkEngine(t, root)
			if err != nil {
				t.Fatal(err)
			}
			before := linkRender(t, e)
			if err := os.Symlink(tc.target, filepath.Join(root, "theme", "templates", tc.link)); err != nil {
				t.Fatal(err)
			}
			want := "templates/" + tc.link
			if _, err := linkEngine(t, root); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("NewEngine error = %v, want one that names %s", err, want)
			}
			if err := e.Reload(); err == nil {
				t.Error("Reload succeeded, want an error")
			}
			if after := linkRender(t, e); after != before {
				t.Errorf("render after a failed reload = %q, want %q", after, before)
			}
		})
	}
}

// The served neighbours of the refusals above: a rule that refuses too much
// fails here.
func TestNewEngine_StartsBesideHarmlessLinks(t *testing.T) {
	for name, tc := range map[string]struct{ link, target string }{
		"link to a missing file":      {"README", "missing"},
		"link to a missing directory": {"partials", "missing"},
		// Kubernetes replaces this link while a mount changes; it is not followed.
		"..data_tmp": {"..data_tmp", "../../shared"},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := linkEngine(t, linkTree(t, map[string]string{
				"shared/header.html":         linkHeader,
				"theme/templates/" + tc.link: "->" + tc.target,
			}))
			if err != nil {
				t.Fatal(err)
			}
			if out := linkRender(t, e); !strings.Contains(out, "site-header") {
				t.Errorf("render = %q, want the built-in header", out)
			}
		})
	}
}
