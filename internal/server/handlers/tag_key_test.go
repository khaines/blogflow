package handlers

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/theme"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// tagKeyTheme is a minimal theme whose list page shows both values a tag page
// carries: the title the handler builds, and the tag itself. The default
// theme prints only the title, so a theme like this is what pins .Tag.
func tagKeyTheme(t *testing.T) *theme.Engine {
	t.Helper()
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`{{block "content" .}}{{end}}`),
		},
		"templates/list.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}<h1>{{.Title}}</h1><p id="tag">{{.Tag}}</p>{{end}}`),
		},
		"templates/404.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}<h1>Not found</h1>{{end}}`),
		},
	})
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	return eng
}

// tagKeyDeps builds Deps with one post tagged "Go".
func tagKeyDeps(t *testing.T) *Deps {
	t.Helper()
	cfg := config.Default()
	cfg.Site.Title = "Tag key"
	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	p := &content.Post{Slug: "hello", Summary: "summary", Tags: []string{"Go"}}
	p.Title = "Hello"
	p.Date = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	idx.Posts = append(idx.Posts, p)
	idx.BySlug[p.Slug] = p
	idx.ByTag["go"] = []*content.Post{p}
	return NewDeps(cfg, idx, tagKeyTheme(t))
}

// serveTag runs the real TagHandler for one request spelling. The path value is
// the decoded segment, as net/http's router hands it to a handler.
func serveTag(t *testing.T, deps *Deps, spelling string) *httptest.ResponseRecorder {
	t.Helper()
	decoded, err := url.PathUnescape(spelling)
	if err != nil {
		t.Fatalf("request spelling %q does not decode: %v", spelling, err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/tags/"+spelling, nil)
	req.SetPathValue("tag", decoded)
	TagHandler(deps)(rec, req)
	return rec
}

// tagPage is what the theme rendered for one request.
type tagPage struct {
	title string
	tag   string
}

func readTagPage(t *testing.T, body string) tagPage {
	t.Helper()
	decoded := html.UnescapeString(body)
	out := tagPage{}
	if i := strings.Index(decoded, "<h1>"); i >= 0 {
		if j := strings.Index(decoded[i:], "</h1>"); j >= 0 {
			out.title = strings.TrimSpace(decoded[i+len("<h1>") : i+j])
		}
	}
	if i := strings.Index(decoded, `id="tag">`); i >= 0 {
		rest := decoded[i+len(`id="tag">`):]
		if j := strings.Index(rest, "</p>"); j >= 0 {
			out.tag = rest[:j]
		}
	}
	return out
}

// TestTagHandler_UsesTheTagKey proves that the requested spelling is reduced to
// the stored key exactly once: every spelling serves the "go" page, whose title
// and shown tag are the key, and records the "go" series and no series of its
// own. An unknown tag is a 404 and records nothing at all.
func TestTagHandler_UsesTheTagKey(t *testing.T) {
	deps := tagKeyDeps(t)

	// Read the baseline for the series before the request: reading a series
	// creates it, so the count below compares like with like.
	beforeGo := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeTag, "go"))
	beforeSeries := testutil.CollectAndCount(contentViewsTotal)

	spellings := []string{"go", "Go", "GO", "%20go%20"}
	for _, spelling := range spellings {
		rec := serveTag(t, deps, spelling)
		if rec.Code != http.StatusOK {
			t.Errorf("GET /tags/%s = %d, want 200", spelling, rec.Code)
			continue
		}
		page := readTagPage(t, rec.Body.String())
		if page.title != `Posts tagged "go"` {
			t.Errorf("GET /tags/%s: title = %q, want the key: %q", spelling, page.title, `Posts tagged "go"`)
		}
		if page.tag != "go" {
			t.Errorf("GET /tags/%s: shown tag = %q, want %q", spelling, page.tag, "go")
		}
	}
	if got := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeTag, "go")); got-beforeGo != float64(len(spellings)) {
		t.Errorf("the go series gained %v, want %d: one per request", got-beforeGo, len(spellings))
	}
	if got := testutil.CollectAndCount(contentViewsTotal); got != beforeSeries {
		t.Errorf("series count = %d, want %d: a series was created for a request spelling", got, beforeSeries)
	}

	// An unknown tag records nothing.
	beforeUnknown := testutil.CollectAndCount(contentViewsTotal)
	if rec := serveTag(t, deps, "nope"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /tags/nope = %d, want 404", rec.Code)
	}
	if got := testutil.CollectAndCount(contentViewsTotal); got != beforeUnknown {
		t.Errorf("series count = %d after an unknown tag, want %d: a 404 must record nothing", got, beforeUnknown)
	}
}

// TestTagPageURLUsesTheKey pins the pagination links: page 1 is the tag's own
// path with no query string, and a tag with a character that needs encoding
// stays encoded on every page.
func TestTagPageURLUsesTheKey(t *testing.T) {
	tests := []struct {
		tag  string
		page int
		want string
	}{
		{"c#", 1, "/tags/c%23"},
		{"c#", 2, "/tags/c%23?page=2"},
		{"Go", 1, "/tags/go"},
		{"ci/cd", 1, "/tags/ci%2Fcd"},
		{"  padded ", 1, "/tags/padded"},
	}
	for _, tc := range tests {
		if got := tagPageURL(tc.tag, tc.page); got != tc.want {
			t.Errorf("tagPageURL(%q, %d) = %q, want %q", tc.tag, tc.page, got, tc.want)
		}
	}
}
