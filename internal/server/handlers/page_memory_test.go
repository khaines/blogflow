// The memory shape of a page request: one GET holds one copy of the page (the
// slope pin), a HEAD builds nothing (the status/body/CSP table, the allocation
// pin and the broken-template 500s), and a mid-render failure still answers
// 500 without partial content (the AC4 guard).
package handlers_test

import (
	"bytes"
	"context"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/csp"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
	"github.com/prometheus/client_golang/prometheus"
)

// headDeps builds Deps for the HEAD and allocation tests: three posts (one
// with a Mermaid diagram, printed by the list template below) and one page.
// listTmpl is the list template's source; the default prints only the title.
func headDeps(t *testing.T, listTmpl string) (*handlers.Deps, *config.Config) {
	t.Helper()
	diagram := cspPost("diagram", renderedBody(t, "```mermaid\ngraph TD; A-->B;\n```\n"))
	plain := cspPost("plain", renderedBody(t, "hello\n"))
	third := cspPost("third", renderedBody(t, "third post\n"))
	posts := []*content.Post{diagram, plain, third}
	pages := []*content.Post{cspPost("about", renderedBody(t, "about\n"))}

	idx := &content.Index{
		Posts:      posts,
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		Pages:      pages,
		PageBySlug: make(map[string]*content.Post),
	}
	for _, p := range posts {
		idx.BySlug[p.Slug] = p
		idx.ByTag["go"] = append(idx.ByTag["go"], p)
	}
	for _, p := range pages {
		idx.PageBySlug[p.Slug] = p
	}

	tmplFS := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head></head><body>{{block "content" .}}{{end}}</body></html>`),
		},
		"templates/post.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}{{.Post.Content}}{{end}}`),
		},
		"templates/page.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}{{.Page.Content}}{{end}}`),
		},
		"templates/list.html": &fstest.MapFile{
			Data: []byte(listTmpl),
		},
		"templates/404.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}not found{{end}}`),
		},
		"templates/search.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}search{{end}}`),
		},
	}
	eng, err := theme.NewEngine(tmplFS)
	if err != nil {
		t.Fatalf("creating theme engine: %v", err)
	}
	cfg := config.Default()
	cfg.Content.PostsPerPage = 2
	return handlers.NewDeps(cfg, idx, eng), cfg
}

// printBodyListTmpl prints every listed post's body, so a list page really
// shows the Mermaid diagram of a listed post.
const printBodyListTmpl = `{{define "content"}}{{range .Posts}}{{.Content}}{{end}}{{end}}`

const titleOnlyListTmpl = `{{define "content"}}list{{end}}`

// TestHeadRequestsMatchGetWithoutBuildingThePage: for every content route a
// HEAD answers the same status as the GET, an empty body, the same
// Content-Type, and a CSP that is never wider than the GET's. Post and page
// routes decide the policy from the route's own post, so HEAD carries the
// same policy as GET. A list route's diagram check reads the finished page,
// so HEAD on a list keeps the strict policy even where the GET widens: the
// documented narrowing, and HEAD never wider than GET.
func TestHeadRequestsMatchGetWithoutBuildingThePage(t *testing.T) {
	tests := []struct {
		name string
		// build returns the handler and a GET request for the route.
		build func(deps *handlers.Deps) (http.HandlerFunc, *http.Request)
		// printBody: the list template prints bodies, so a GET of this route
		// widens for the diagram post.
		printBody bool
	}{
		{"post with diagram", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			req := httptest.NewRequest(http.MethodGet, "/posts/diagram", nil)
			req.SetPathValue("slug", "diagram")
			return handlers.PostHandler(d), req
		}, false},
		{"post without diagram", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			req := httptest.NewRequest(http.MethodGet, "/posts/plain", nil)
			req.SetPathValue("slug", "plain")
			return handlers.PostHandler(d), req
		}, false},
		{"page", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			req := httptest.NewRequest(http.MethodGet, "/pages/about", nil)
			req.SetPathValue("slug", "about")
			return handlers.PageHandler(d), req
		}, false},
		{"list", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			return handlers.ListHandler(d), httptest.NewRequest(http.MethodGet, "/", nil)
		}, false},
		{"paginated list", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			return handlers.ListHandler(d), httptest.NewRequest(http.MethodGet, "/?page=2", nil)
		}, false},
		{"tag list", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			req := httptest.NewRequest(http.MethodGet, "/tags/go", nil)
			req.SetPathValue("tag", "go")
			return handlers.TagHandler(d), req
		}, false},
		{"missing post", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			req := httptest.NewRequest(http.MethodGet, "/posts/nope", nil)
			req.SetPathValue("slug", "nope")
			return handlers.PostHandler(d), req
		}, false},
		{"list printing bodies", func(d *handlers.Deps) (http.HandlerFunc, *http.Request) {
			return handlers.ListHandler(d), httptest.NewRequest(http.MethodGet, "/", nil)
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listTmpl := titleOnlyListTmpl
			if tc.printBody {
				listTmpl = printBodyListTmpl
			}
			deps, cfg := headDeps(t, listTmpl)
			strict := csp.Policy(cfg, csp.Strict)
			inline := csp.Policy(cfg, csp.InlineStyles)

			handler, getReq := tc.build(deps)
			getRec := httptest.NewRecorder()
			getRec.Header().Set("Content-Security-Policy", strict)
			handler(getRec, getReq)

			headReq := getReq.Clone(context.Background())
			headReq.Method = http.MethodHead
			headRec := httptest.NewRecorder()
			headRec.Header().Set("Content-Security-Policy", strict)
			handler(headRec, headReq)

			if headRec.Code != getRec.Code {
				t.Errorf("HEAD status = %d, GET status = %d", headRec.Code, getRec.Code)
			}
			if headRec.Body.Len() != 0 {
				t.Errorf("HEAD body = %q, want empty", headRec.Body.String())
			}
			if got := headRec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Errorf("HEAD Content-Type = %q", got)
			}
			if headRec.Header().Get("Content-Type") != getRec.Header().Get("Content-Type") {
				t.Errorf("HEAD Content-Type = %q, GET = %q",
					headRec.Header().Get("Content-Type"), getRec.Header().Get("Content-Type"))
			}

			headCSP := headRec.Header().Get("Content-Security-Policy")
			getCSP := getRec.Header().Get("Content-Security-Policy")
			switch {
			case tc.printBody:
				// The documented narrowing: the GET widens because a listed
				// diagram post was printed; the HEAD keeps the strict policy.
				if getCSP != inline {
					t.Errorf("GET of a body-printing list must widen for the diagram post, got: %s", getCSP)
				}
				if headCSP != strict {
					t.Errorf("HEAD on a list route must keep the strict policy, got: %s", headCSP)
				}
			case strings.HasPrefix(tc.name, "post with diagram"):
				if getCSP != inline || headCSP != inline {
					t.Errorf("diagram post: GET = %s, HEAD = %s, want both %s", getCSP, headCSP, inline)
				}
			default:
				if getCSP != strict || headCSP != strict {
					t.Errorf("%s: GET = %s, HEAD = %s, want both the strict policy", tc.name, getCSP, headCSP)
				}
			}
		})
	}
}

// TestHeadSearchLandingIsNotBuilt covers the one other route that renders:
// HEAD /search answers 200 with an empty body and keeps the strict policy.
func TestHeadSearchLandingIsNotBuilt(t *testing.T) {
	deps, cfg := headDeps(t, titleOnlyListTmpl)
	deps.SetSearchEnabled(true)

	req := httptest.NewRequest(http.MethodHead, "/search", nil)
	rec := httptest.NewRecorder()
	strict := csp.Policy(cfg, csp.Strict)
	rec.Header().Set("Content-Security-Policy", strict)
	handlers.SearchHandler(deps)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD /search = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD /search body = %q, want empty", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != strict {
		t.Errorf("HEAD /search CSP = %q, want the strict policy", got)
	}
}

// TestHeadBrokenTemplateAnswers500: HEAD checks the template, so a missing or
// unparseable page template answers 500 exactly as GET does. A real server is
// used because only it strips the body of a HEAD response: the 500 carries no
// body on the wire.
func TestHeadBrokenTemplateAnswers500(t *testing.T) {
	posts := []*content.Post{cspPost("hello", renderedBody(t, "hello\n"))}
	idx := &content.Index{
		Posts:      posts,
		BySlug:     map[string]*content.Post{"hello": posts[0]},
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}

	tests := []struct {
		name string
		fs   fstest.MapFS
	}{
		{"missing page template", fstest.MapFS{
			"templates/base.html": &fstest.MapFile{Data: []byte(`{{block "content" .}}{{end}}`)},
			"templates/404.html":  &fstest.MapFile{Data: []byte(`{{define "content"}}nf{{end}}`)},
		}},
		{"unparseable page template", fstest.MapFS{
			"templates/base.html": &fstest.MapFile{Data: []byte(`{{block "content" .}}{{end}}`)},
			"templates/post.html": &fstest.MapFile{Data: []byte(`{{define "content"}}{{if}}{{end}}`)},
			"templates/404.html":  &fstest.MapFile{Data: []byte(`{{define "content"}}nf{{end}}`)},
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, err := theme.NewEngine(tc.fs)
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			deps := handlers.NewDeps(config.Default(), idx, eng)

			mux := http.NewServeMux()
			mux.HandleFunc("GET /posts/{slug}", handlers.PostHandler(deps))
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			headReq, _ := http.NewRequest(http.MethodHead, srv.URL+"/posts/hello", nil)
			headResp, err := http.DefaultClient.Do(headReq)
			if err != nil {
				t.Fatalf("HEAD: %v", err)
			}
			defer func() { _ = headResp.Body.Close() }()
			if headResp.StatusCode != http.StatusInternalServerError {
				t.Errorf("HEAD status = %d, want 500", headResp.StatusCode)
			}
			body, readErr := io.ReadAll(headResp.Body)
			if readErr != nil {
				t.Fatalf("reading HEAD body: %v", readErr)
			}
			if len(body) != 0 {
				t.Errorf("HEAD body = %q, want empty", body)
			}

			// Control: the GET answers the same 500.
			getResp, err := http.Get(srv.URL + "/posts/hello")
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer func() { _ = getResp.Body.Close() }()
			if getResp.StatusCode != http.StatusInternalServerError {
				t.Errorf("GET status = %d, want 500", getResp.StatusCode)
			}
		})
	}
}

// TestRenderTemplate_MidRenderFailureIs500WithoutPartialContent is the AC4
// guard: the page template writes literal text and then fails at execution.
// renderTemplate buffers, so the client gets a 500 and none of the partial
// page. The pre-existing TestRenderTemplate_500 cannot see this: its template
// set has no page template, so nothing is ever written before the failure.
// This test fails if the buffer is dropped from renderTemplate.
func TestRenderTemplate_MidRenderFailureIs500WithoutPartialContent(t *testing.T) {
	post := cspPost("hello", renderedBody(t, "hello\n"))
	idx := &content.Index{
		Posts:      []*content.Post{post},
		BySlug:     map[string]*content.Post{"hello": post},
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`{{block "content" .}}{{end}}`)},
		"templates/post.html": &fstest.MapFile{Data: []byte(`{{define "content"}}posts=partial{{seq 5 1}}{{end}}`)},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	deps := handlers.NewDeps(config.Default(), idx, eng)

	req := httptest.NewRequest(http.MethodGet, "/posts/hello", nil)
	req.SetPathValue("slug", "hello")
	rec := httptest.NewRecorder()
	handlers.PostHandler(deps)(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "posts=partial") {
		t.Errorf("partial template content leaked into the 500: %q", rec.Body.String())
	}
}

// bigPostBaseTmpl and bigPostTmpl are the two template sources the one-copy
// pin parses. The handler's engine and the two-buffer replica must parse
// byte-identical sources, so both live here.
const (
	bigPostBaseTmpl = `{{block "content" .}}{{end}}`
	bigPostTmpl     = `{{define "content"}}{{.Post.Content}}{{end}}`
)

// getAllocOfPostPage measures the TotalAlloc delta of one GET of the post
// page, warming up once so lazy initialization is not counted. The request
// mechanism is the production one: PostHandler through a recorder.
func getAllocOfPostPage(t *testing.T, post *content.Post) uint64 {
	t.Helper()
	idx := &content.Index{
		Posts:      []*content.Post{post},
		BySlug:     map[string]*content.Post{"big": post},
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(bigPostBaseTmpl)},
		"templates/post.html": &fstest.MapFile{Data: []byte(bigPostTmpl)},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	deps := handlers.NewDeps(config.Default(), idx, eng)

	newReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/posts/big", nil)
		req.SetPathValue("slug", "big")
		return req
	}
	handlers.PostHandler(deps)(httptest.NewRecorder(), newReq()) // warm-up

	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	handlers.PostHandler(deps)(httptest.NewRecorder(), newReq())
	runtime.ReadMemStats(&m1)
	return m1.TotalAlloc - m0.TotalAlloc
}

// getAllocOfTwoBufferRender measures the TotalAlloc delta of rendering the
// same post through the OLD shape: html/template directly into an inner
// buffer, the inner buffer written into a caller buffer, the caller written
// into a recorder. It is the two-buffer chain the request used before the
// fix, built here with html/template so the replica is independent of
// theme.Engine: a replica that drove the engine would grow with the engine's
// own internal buffer and could not tell the shapes apart. Same window
// discipline as getAllocOfPostPage: one warm-up (the escape pass and the
// template build are not counted), then GC, ReadMemStats, run, ReadMemStats.
func getAllocOfTwoBufferRender(t *testing.T, post *content.Post) uint64 {
	t.Helper()
	base, err := template.New("templates/base.html").Parse(bigPostBaseTmpl)
	if err != nil {
		t.Fatalf("parsing base: %v", err)
	}
	tmpl := base.New("templates/post.html")
	if _, err := tmpl.Parse(bigPostTmpl); err != nil {
		t.Fatalf("parsing post: %v", err)
	}
	data := struct{ Post *content.Post }{Post: post}

	run := func() {
		var inner bytes.Buffer
		if err := tmpl.ExecuteTemplate(&inner, "templates/base.html", data); err != nil {
			t.Fatalf("executing replica: %v", err)
		}
		var caller bytes.Buffer
		_, _ = inner.WriteTo(&caller)
		rec := httptest.NewRecorder()
		_, _ = caller.WriteTo(rec)
	}
	run() // warm-up

	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	run()
	runtime.ReadMemStats(&m1)
	return m1.TotalAlloc - m0.TotalAlloc
}

// TestPageRequestHoldsOneCopyOfThePage pins the per-request memory by shape,
// not by an absolute number: the production request chain must be at least
// half a page cheaper than a local two-buffer replica of the old shape, both
// measured in the same process with the same build, so a change in the build
// moves both together. The replica renders the same post through html/template
// into an inner buffer, a caller buffer and a recorder; every production term
// has an identical replica counterpart, so the only free term is the buffer a
// regression adds — a full body-sized copy.
//
// Local no-race numbers with this test (8 MiB body):
//
//	production ≈ 3.00 bytes per body byte, replica ≈ 4.00, gap ≈ 1.00
//	(go test ./internal/server/handlers/ -run TestPageRequestHoldsOneCopyOfThePage -v)
//
// CI's -race run reported the clean head's old absolute slope as 5.00 on both
// amd64 and arm64, which is why the pin compares shapes instead of an
// absolute bound. Removal check: restoring the internal buffer in
// theme.Engine.Render moves the gap to ≈ 0 and fails this test
// (go test ./internal/server/handlers/ -run TestPageRequestHoldsOneCopyOfThePage -v).
// Not parallel: the measurement is process-wide.
func TestPageRequestHoldsOneCopyOfThePage(t *testing.T) {
	bodySize := 8 << 20
	post := &content.Post{
		FrontMatter: content.FrontMatter{Title: "Big", Date: time.Now()},
		Slug:        "big",
		Content:     template.HTML(strings.Repeat("a", bodySize)), //nolint:gosec // test data
	}

	prod := getAllocOfPostPage(t, post)
	replica := getAllocOfTwoBufferRender(t, post)

	gap := uint64(0)
	if replica > prod {
		gap = replica - prod
	}
	t.Logf("prod=%d replica=%d gap=%d", prod, replica, gap)
	if replica <= prod+uint64(bodySize/2) {
		t.Fatalf("production came within half a page of the two-buffer replica (prod=%d, replica=%d, gap=%d): a second full-page buffer is back", prod, replica, gap)
	}
}

// TestHeadLargePostBuildsNothing: HEAD of an 8 MiB post page answers 200 with
// an empty body and allocates under 1 MiB — the GET of the same page
// allocates tens of MiB. Warm-up happens inside the measurement helper.
func TestHeadLargePostBuildsNothing(t *testing.T) {
	body := strings.Repeat("a", 8<<20)
	post := &content.Post{
		FrontMatter: content.FrontMatter{Title: "Big", Date: time.Now()},
		Slug:        "big",
		Content:     template.HTML(body), //nolint:gosec // test data
	}
	idx := &content.Index{
		Posts:      []*content.Post{post},
		BySlug:     map[string]*content.Post{"big": post},
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`{{block "content" .}}{{end}}`)},
		"templates/post.html": &fstest.MapFile{Data: []byte(`{{define "content"}}{{.Post.Content}}{{end}}`)},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	deps := handlers.NewDeps(config.Default(), idx, eng)

	newReq := func(method string) *http.Request {
		req := httptest.NewRequest(method, "/posts/big", nil)
		req.SetPathValue("slug", "big")
		return req
	}
	handler := handlers.PostHandler(deps)
	handler(httptest.NewRecorder(), newReq(http.MethodGet)) // warm-up

	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	rec := httptest.NewRecorder()
	handler(rec, newReq(http.MethodHead))
	runtime.ReadMemStats(&m1)

	got := m1.TotalAlloc - m0.TotalAlloc
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD body = %d bytes, want empty", rec.Body.Len())
	}
	const bound = 1 << 20 // 1 MiB
	if got > bound {
		t.Fatalf("HEAD of an 8 MiB post allocated %.2f MiB, over the 1 MiB bound: the page was built", float64(got)/1e6)
	}
}

// searchQueryCount reads blogflow_search_queries_total{status=...} with a
// gather-based read: a WithLabelValues read would materialize an absent series
// and could not tell "zero" from "never incremented".
func searchQueryCount(t *testing.T, status string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() != "blogflow_search_queries_total" {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "status" && l.GetValue() == status {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// brokenSearchDeps builds Deps with a real search index over the sample corpus
// but a theme whose search template is broken: searchSrc is the source of
// templates/search.html, or "" for a theme that has none. A query that matches
// the corpus therefore reaches the 200-results path, and the render of the
// results page fails — as a missing or half-saved template file would make it
// fail on every search route answer.
func brokenSearchDeps(t *testing.T, searchSrc string) *handlers.Deps {
	t.Helper()
	files := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`{{block "content" .}}{{end}}`)},
		"templates/post.html": &fstest.MapFile{Data: []byte(`{{define "content"}}post{{end}}`)},
		"templates/list.html": &fstest.MapFile{Data: []byte(`{{define "content"}}list{{end}}`)},
		"templates/404.html":  &fstest.MapFile{Data: []byte(`{{define "content"}}nf{{end}}`)},
	}
	if searchSrc != "" {
		files["templates/search.html"] = &fstest.MapFile{Data: []byte(searchSrc)}
	}
	eng, err := theme.NewEngine(files)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	cfg := config.Default()
	cfg.Search.Enabled = true
	cfg.Search.MinQueryLength = 2
	idx := searchIndex(sampleCorpus()...)
	si := search.Build(context.Background(), idx, cfg.Search, 1)
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.SetSearchEnabled(true)
	deps.SetSnapshot(1, idx, si)
	return deps
}

// TestHeadSearchBrokenTemplateRecordsError: the HEAD branch of renderSearch
// answers 500 for a broken search template, and finishSearch must record the
// query as an error — exactly as it records a failed GET render. Before the
// fix the HEAD branch wrote the 500 and returned success, so a search that
// answered 500 was counted as a successful search
// (blogflow_search_queries_total{status="ok"}) and the error rate could not
// see the template fault. The query matches the sample corpus, so the route
// reaches the 200-results path whose logical status is "ok" — the one path
// where the mutant's nil return is counted as success.
func TestHeadSearchBrokenTemplateRecordsError(t *testing.T) {
	for _, tc := range []struct{ name, searchSrc string }{
		{"missing template", ""},
		{"unparseable template", `{{define "content"}}{{if}}{{end}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := brokenSearchDeps(t, tc.searchSrc)

			okBefore := searchQueryCount(t, "ok")
			errBefore := searchQueryCount(t, "error")

			req := httptest.NewRequest(http.MethodHead, "/search?q=go", nil)
			rec := httptest.NewRecorder()
			handlers.SearchHandler(deps)(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("HEAD /search = %d, want 500 for the broken template", rec.Code)
			}
			// The body is not asserted here: the recorder keeps what http.Error
			// writes, and only a real server strips a HEAD body. The empty-body
			// case is pinned by TestHeadBrokenTemplateAnswers500, which runs a
			// real server.
			if errAfter := searchQueryCount(t, "error") - errBefore; errAfter != 1 {
				t.Errorf("queries_total{status=error} delta = %v, want 1", errAfter)
			}
			if okAfter := searchQueryCount(t, "ok") - okBefore; okAfter != 0 {
				t.Errorf("queries_total{status=ok} delta = %v, want 0: a 500 was counted as a successful search", okAfter)
			}

			// Control: the GET of the same route answers the same 500 and records
			// the same error.
			errBefore = searchQueryCount(t, "error")
			getRec := httptest.NewRecorder()
			handlers.SearchHandler(deps)(getRec, httptest.NewRequest(http.MethodGet, "/search?q=go", nil))
			if getRec.Code != http.StatusInternalServerError {
				t.Fatalf("GET /search = %d, want 500", getRec.Code)
			}
			if errAfter := searchQueryCount(t, "error") - errBefore; errAfter != 1 {
				t.Errorf("GET queries_total{status=error} delta = %v, want 1", errAfter)
			}
		})
	}
}

// TestHeadSearchStatusesMatchGet: HEAD /search keeps the statuses the GET
// route answers — 400 for an over-long query, 503 for a route whose index is
// unavailable — with an empty body.
func TestHeadSearchStatusesMatchGet(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(cfg *config.Config)
		query  string
		status int
	}{
		{"over-long query", func(cfg *config.Config) { cfg.Search.MaxQueryLength = 5 }, "abcdefgh", http.StatusBadRequest},
		{"index unavailable", func(cfg *config.Config) {}, "hello", http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps, cfg := headDeps(t, titleOnlyListTmpl)
			tc.setup(cfg)
			deps.SetSearchEnabled(true)

			getRec := httptest.NewRecorder()
			handlers.SearchHandler(deps)(getRec, httptest.NewRequest(http.MethodGet, "/search?q="+tc.query, nil))
			if getRec.Code != tc.status {
				t.Fatalf("GET /search = %d, want %d", getRec.Code, tc.status)
			}

			headRec := httptest.NewRecorder()
			handlers.SearchHandler(deps)(headRec, httptest.NewRequest(http.MethodHead, "/search?q="+tc.query, nil))
			if headRec.Code != tc.status {
				t.Errorf("HEAD /search = %d, want %d", headRec.Code, tc.status)
			}
			if headRec.Body.Len() != 0 {
				t.Errorf("HEAD /search body = %q, want empty", headRec.Body.String())
			}
		})
	}
}
