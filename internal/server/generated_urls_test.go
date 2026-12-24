package server

// TestGeneratedURLsResolve walks the whole pipeline for every producer of a
// post, page or tag URL: front matter files are scanned by the real scanner,
// rendered with the real embedded default theme, served over the real routes and
// middleware of a real server, and every URL the site emits is parsed, fetched
// and checked against the page it must open.
//
// The oracle is the router and the page it serves. Each fixture item carries an
// opaque marker in its title, the target's <h1> must show that marker, and the
// set of markers reached must be the whole fixture, so page size, feed.items or
// a search limit cannot hide a post. No escaper is used as an oracle, a
// redirect is a failure, and an unparseable URL is reported with t.Errorf: the
// loop continues and the package finishes.

import (
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// urlFixturePost is one post: the title carries the marker, so the served page
// identifies itself.
type urlFixturePost struct {
	Marker string
	Slug   string
	Tags   []string
}

type urlFixturePage struct {
	Marker string
	Slug   string
}

// The fixture is written out by hand. Every slug shape this release has to
// carry is here, including the ones that used to be refused or to break a link,
// and the ones that must keep working. Pages have their own slugs, because a
// post and a page cannot share one.
var (
	urlFixturePosts = []urlFixturePost{
		{Marker: "marker-01", Slug: "plain"},
		{Marker: "marker-02", Slug: "a b"},
		{Marker: "marker-03", Slug: "what-now?"},
		{Marker: "marker-04", Slug: "c#d"},
		{Marker: "marker-05", Slug: "100%"},
		{Marker: "marker-06", Slug: "a%2Fb"},
		{Marker: "marker-07", Slug: "%2e%2e"},
		{Marker: "marker-08", Slug: "javascript:alert(1)"},
		{Marker: "marker-09", Slug: "a+b"},
		{Marker: "marker-10", Slug: "ü"},
		{Marker: "marker-11", Slug: "<x>"},
		{Marker: "marker-12", Slug: "a\tb"},
		{Marker: "marker-13", Slug: "a\nb"},
		{Marker: "marker-14", Slug: "a&b"},
		{Marker: "marker-15", Slug: ". ."},
		{Marker: "marker-16", Slug: "tagged", Tags: []string{"Go", "c#", "c++", "ci/cd", "a b", "  Padded "}},
	}
	urlFixturePages = []urlFixturePage{
		{Marker: "marker-p1", Slug: "about"},
		{Marker: "marker-p2", Slug: "contact us"},
		{Marker: "marker-p3", Slug: "c#"},
		{Marker: "marker-p4", Slug: "50%"},
	}

	// The tag links the default theme must emit for marker-16, written out.
	urlFixtureTagPaths = []string{
		"/tags/go",
		"/tags/c%23",
		"/tags/c++",
		"/tags/ci%2Fcd",
		"/tags/a%20b",
		// "  Padded " is stored under its trimmed, lowercased key.
		"/tags/padded",
	}
)

func yamlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// urlFixtureFS writes the fixture as the markdown files an operator would
// commit, so the real scanner produces the index.
func urlFixtureFS() fstest.MapFS {
	mfs := fstest.MapFS{}
	for i, p := range urlFixturePosts {
		var tags string
		if len(p.Tags) > 0 {
			quoted := make([]string, len(p.Tags))
			for j, tag := range p.Tags {
				quoted[j] = yamlQuote(tag)
			}
			tags = "\ntags: [" + strings.Join(quoted, ", ") + "]"
		}
		body := fmt.Sprintf("---\ntitle: %s\nslug: %s\ndate: 2026-01-%02d%s\n---\n\nBody of %s.\n",
			yamlQuote("Post "+p.Marker), yamlQuote(p.Slug), i+2, tags, p.Marker)
		mfs[fmt.Sprintf("posts/p%02d.md", i)] = &fstest.MapFile{Data: []byte(body)}
	}
	for i, p := range urlFixturePages {
		body := fmt.Sprintf("---\ntitle: %s\nslug: %s\n---\n\nBody of %s.\n",
			yamlQuote("Page "+p.Marker), yamlQuote(p.Slug), p.Marker)
		mfs[fmt.Sprintf("pages/g%02d.md", i)] = &fstest.MapFile{Data: []byte(body)}
	}
	return mfs
}

// urlFixtureMarkers maps the title of each fixture item to its marker.
func urlFixtureMarkers() map[string]string {
	out := map[string]string{}
	for _, p := range urlFixturePosts {
		out["Post "+p.Marker] = p.Marker
	}
	for _, p := range urlFixturePages {
		out["Page "+p.Marker] = p.Marker
	}
	return out
}

func urlFixturePostMarkers() []string {
	out := make([]string, 0, len(urlFixturePosts))
	for _, p := range urlFixturePosts {
		out = append(out, p.Marker)
	}
	sort.Strings(out)
	return out
}

// hrefPostList matches a link to a post as the rendered list page writes it,
// which is how the home page and the post list identify themselves.
const hrefPostList = `href="/posts/`

var (
	h1Pattern    = regexp.MustCompile(`(?s)<h1[^>]*>(.*?)</h1>`)
	hrefPattern  = regexp.MustCompile(`href="([^"]*)"`)
	ogURLPattern = regexp.MustCompile(`property="og:url" content="([^"]*)"`)
)

func firstH1(body string) string {
	m := h1Pattern.FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(m[1]))
}

// urlTestSite is a real server over the scanned fixture and the real default
// theme, with its own client that refuses to follow a redirect.
type urlTestSite struct {
	t    *testing.T
	ts   *httptest.Server
	base string

	// Kept so the test can publish a reloaded configuration, the way a real
	// config reload does, and check that the documents follow it.
	deps *handlers.Deps
	cfg  *config.Config
	idx  *content.Index
	si   *search.SearchIndex
}

func newURLTestSite(t *testing.T, trailingSlash bool, feedType string) *urlTestSite {
	t.Helper()

	// The listener is created first, so site.base_url can name the address the
	// test really serves on: every emitted URL is then fetched as written.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()
	if trailingSlash {
		baseURL += "/"
	}

	idx, err := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil).Scan(urlFixtureFS())
	if err != nil {
		t.Fatalf("scanning the fixture: %v", err)
	}
	if got, want := len(idx.Posts), len(urlFixturePosts); got != want {
		t.Fatalf("posts = %d, want %d: the fixture holds a slug the scanner refuses", got, want)
	}
	if got, want := len(idx.Pages), len(urlFixturePages); got != want {
		t.Fatalf("pages = %d, want %d", got, want)
	}

	eng, err := theme.NewEngine(blogflow.Defaults)
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}

	cfg := config.Default()
	cfg.Site.Title = "URL fixture"
	cfg.Site.Description = "URL fixture"
	cfg.Site.BaseURL = baseURL
	cfg.Site.Author.Name = "Author"
	cfg.Feed.Enabled = true
	cfg.Feed.Type = feedType
	cfg.Feed.Items = 100
	cfg.Search.Enabled = true
	cfg.Search.MaxResults = 100
	cfg.Content.PostsPerPage = 100
	cfg.Sync.Strategy = "watch"

	deps := handlers.NewDeps(cfg, idx, eng)
	deps.SetSearchEnabled(true)
	si := search.Build(context.Background(), idx, cfg.Search, 1)
	if si == nil {
		t.Fatal("the search index was not built")
	}
	deps.SetSnapshot(deps.NextGeneration(), idx, si)

	srv := New(cfg, nil)
	srv.RegisterRoutes(RouteOptions{
		HomeHandler:      handlers.HomeHandler(deps),
		ListHandler:      handlers.ListHandler(deps),
		PostsListHandler: handlers.PostsListHandler(deps),
		PostHandler:      handlers.PostHandler(deps),
		PageHandler:      handlers.PageHandler(deps),
		TagHandler:       handlers.TagHandler(deps),
		FeedHandler:      handlers.NewFeedHandler(deps).ServeHTTP,
		SitemapHandler:   handlers.NewSitemapHandler(deps).ServeHTTP,
		SearchHandler:    handlers.SearchHandler(deps),
		StaticFS:         blogflow.Defaults,
	})

	ts := httptest.NewUnstartedServer(srv.httpServer.Handler)
	ts.Listener = ln
	ts.Start()
	t.Cleanup(ts.Close)
	return &urlTestSite{
		t:    t,
		ts:   ts,
		base: strings.TrimRight(baseURL, "/"),
		deps: deps,
		cfg:  cfg,
		idx:  idx,
		si:   si,
	}
}

// reload publishes a new base_url the way a config reload does: one SetConfig a
// request can observe, and a new content generation so nothing old stays
// pinned. The host and port are the listener's, so every URL the site emits
// after the reload can still be fetched.
func (s *urlTestSite) reload(trailingSlash bool) {
	s.t.Helper()
	cfg := *s.cfg
	cfg.Site.BaseURL = strings.TrimRight(s.base, "/")
	if trailingSlash {
		cfg.Site.BaseURL += "/"
	}
	s.cfg = &cfg
	s.deps.SetConfig(&cfg)
	s.deps.SetSnapshot(s.deps.NextGeneration(), s.idx, s.si)
	s.base = strings.TrimRight(cfg.Site.BaseURL, "/")
}

// documentTwice fetches the same document twice and requires the two answers to
// be byte-identical. It checks that a later answer is right, not how it was
// produced.
func (s *urlTestSite) documentTwice(target, where string) (first, second string) {
	s.t.Helper()
	first = s.fetch(target, where)
	second = s.fetch(target, where+" (second answer)")
	if first != second {
		s.t.Errorf("%s: the second answer differs from the first (%d bytes against %d)", where, len(second), len(first))
	}
	return first, second
}

// fetch reads raw as a client would: the URL must parse, and the answer must be
// exactly 200, because a redirect means the emitted URL is not the address of
// the content.
func (s *urlTestSite) fetch(raw, where string) string {
	s.t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		s.t.Errorf("%s emitted a URL that does not parse: %q (%v)", where, raw, err)
		return ""
	}
	if u.String() != raw {
		s.t.Errorf("%s emitted %q, which normalises to %q", where, raw, u.String())
		return ""
	}
	if strings.Contains(u.Path, "//") {
		s.t.Errorf("%s emitted a path with an empty segment: %q", where, raw)
		return ""
	}
	// A path-only link is what a browser resolves against the page it is on.
	target := raw
	if !u.IsAbs() {
		target = s.base + raw
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
	resp, err := client.Get(target)
	if err != nil {
		s.t.Errorf("%s emitted %q, which a client cannot fetch: %v", where, raw, err)
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Errorf("%s: reading %q failed: %v", where, raw, err)
		return ""
	}
	if resp.StatusCode != http.StatusOK {
		s.t.Errorf("%s emitted %q, which answered %d, not 200", where, raw, resp.StatusCode)
		return ""
	}
	return string(body)
}

// marker follows raw and returns the marker its <h1> shows. An unknown or
// missing marker is an error.
func (s *urlTestSite) marker(raw, where string) string {
	s.t.Helper()
	body := s.fetch(raw, where)
	if body == "" {
		return ""
	}
	h1 := firstH1(body)
	m, ok := urlFixtureMarkers()[h1]
	if !ok {
		s.t.Errorf("%s emitted %q, which served %q: not a fixture page", where, raw, h1)
		return ""
	}
	return m
}

// hrefs returns the decoded href values of body that contain fragment.
func hrefs(body, fragment string) []string {
	var out []string
	for _, m := range hrefPattern.FindAllStringSubmatch(body, -1) {
		href := html.UnescapeString(m[1])
		if strings.Contains(href, fragment) {
			out = append(out, href)
		}
	}
	return out
}

// checkReached reports a marker the producer did not reach.
func checkReached(t *testing.T, where string, reached map[string]bool, want []string) {
	t.Helper()
	var missed []string
	for _, m := range want {
		if !reached[m] {
			missed = append(missed, m)
		}
	}
	if len(missed) != 0 {
		sort.Strings(missed)
		t.Errorf("%s did not reach %v", where, missed)
	}
}

func TestGeneratedURLsResolve(t *testing.T) {
	t.Parallel()

	for _, trailingSlash := range []bool{false, true} {
		name := "base without a trailing slash"
		if trailingSlash {
			name = "base with a trailing slash"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			atom := newURLTestSite(t, trailingSlash, "atom")
			rss := newURLTestSite(t, trailingSlash, "rss")
			postMarkers := urlFixturePostMarkers()

			t.Run("later answers and a reloaded base_url", func(t *testing.T) {
				// The same document twice: the second answer must be
				// byte-identical to the first.
				sitemap, _ := atom.documentTwice(atom.ts.URL+"/sitemap.xml", "the sitemap")
				feedBefore, _ := atom.documentTwice(atom.ts.URL+"/feed.xml", "the Atom feed")
				_, _ = rss.documentTwice(rss.ts.URL+"/feed.xml", "the RSS feed")

				// Publish the other trailing-slash form of the same base URL, the
				// way a config reload does.
				atom.reload(!trailingSlash)

				// Links are built from the normalised base URL, so the sitemap
				// must NOT change, and every loc must still open.
				reloaded, _ := atom.documentTwice(atom.ts.URL+"/sitemap.xml", "the sitemap after a base_url reload")
				if reloaded != sitemap {
					t.Fatal("the sitemap changed for a trailing slash: its links are built from the normalised base URL")
				}
				var urlset handlers.URLSet
				if err := xml.Unmarshal([]byte(reloaded), &urlset); err != nil {
					t.Fatalf("sitemap XML: %v", err)
				}
				for _, u := range urlset.URLs {
					if home := strings.TrimSuffix(u.Loc, "/"); home == atom.base {
						if got := atom.fetch(u.Loc, "the reloaded home loc"); !strings.Contains(got, hrefPostList) {
							t.Errorf("the reloaded home loc %q does not serve the post list", u.Loc)
						}
						continue
					}
					if m := atom.marker(u.Loc, "the sitemap after the reload"); m == "" {
						t.Errorf("the reloaded sitemap loc %q does not reach a fixture page", u.Loc)
					}
				}

				// The feed's identity is the base URL as written (unit 10's
				// rule), so adding a trailing slash must change it, and every
				// entry link must still open through the real router.
				feedAfter, _ := atom.documentTwice(atom.ts.URL+"/feed.xml", "the Atom feed after a base_url reload")
				if trailingSlash {
					if feedAfter == feedBefore {
						t.Fatal("removing the trailing slash did not change the feed identity")
					}
				} else if feedAfter == feedBefore {
					t.Fatal("adding the trailing slash did not change the feed identity")
				}
				var feed handlers.AtomFeed
				if err := xml.Unmarshal([]byte(feedAfter), &feed); err != nil {
					t.Fatalf("Atom XML after the reload: %v", err)
				}
				wantIDPrefix := strings.Repeat("s", 0) + atom.cfg.Site.BaseURL + "/posts/"
				for _, e := range feed.Entries {
					if !strings.HasPrefix(e.ID, wantIDPrefix) {
						t.Errorf("entry %q has id %q, want it to start with %q", e.Title, e.ID, wantIDPrefix)
					}
					if m := atom.marker(e.Link.Href, "the Atom feed after the reload"); m == "" {
						t.Errorf("the reloaded entry link %q does not reach a fixture page", e.Link.Href)
					}
				}

				// Put the site back for the subtests that follow.
				atom.reload(trailingSlash)
			})

			t.Run("sitemap", func(t *testing.T) {
				body := atom.fetch(atom.ts.URL+"/sitemap.xml", "the sitemap")
				if body == "" {
					return
				}
				var urlset handlers.URLSet
				if err := xml.Unmarshal([]byte(body), &urlset); err != nil {
					t.Fatalf("sitemap XML: %v", err)
				}
				if want := 1 + len(urlFixturePosts) + len(urlFixturePages); len(urlset.URLs) != want {
					t.Errorf("sitemap has %d urls, want %d", len(urlset.URLs), want)
				}
				reached := map[string]bool{}
				homeLoc := false
				for _, u := range urlset.URLs {
					if strings.TrimSuffix(u.Loc, "/") == atom.base {
						// The home loc must open the post list, not a redirect.
						homeLoc = true
						if got := atom.fetch(u.Loc, "the sitemap home loc"); !strings.Contains(got, hrefPostList) {
							t.Errorf("the sitemap home loc %q does not serve the post list", u.Loc)
						}
						continue
					}
					if m := atom.marker(u.Loc, "the sitemap"); m != "" {
						reached[m] = true
					}
				}
				if !homeLoc {
					t.Errorf("the sitemap has no home loc under %q", atom.base)
				}
				// The sitemap carries posts and pages.
				want := append([]string{}, postMarkers...)
				for _, p := range urlFixturePages {
					want = append(want, p.Marker)
				}
				checkReached(t, "the sitemap", reached, want)
			})

			t.Run("atom links", func(t *testing.T) {
				body := atom.fetch(atom.ts.URL+"/feed.xml", "the Atom feed")
				if body == "" {
					return
				}
				var feed handlers.AtomFeed
				if err := xml.Unmarshal([]byte(body), &feed); err != nil {
					t.Fatalf("Atom XML: %v", err)
				}
				if len(feed.Entries) != len(urlFixturePosts) {
					t.Fatalf("entries = %d, want %d: feed.items must not hide a post", len(feed.Entries), len(urlFixturePosts))
				}
				reached := map[string]bool{}
				for _, e := range feed.Entries {
					if m := atom.marker(e.Link.Href, "the Atom feed"); m != "" {
						reached[m] = true
					}
					// The identity is not a link in this release: it keeps the
					// string v0.5.0 wrote, and TestFeedIdentityIsUnchanged pins
					// it per format.
					if e.ID == "" {
						t.Errorf("entry %q has no id", e.Title)
					}
				}
				checkReached(t, "the Atom feed", reached, postMarkers)

				// The feed's own links must open as they are written in the
				// feed: the self link serves the feed, the alternate link the
				// post list.
				var self, alternate string
				for _, l := range feed.Links {
					switch l.Rel {
					case "self":
						self = l.Href
					case "alternate":
						alternate = l.Href
					}
				}
				if self == "" || alternate == "" {
					t.Fatalf("the Atom feed carries self=%q and alternate=%q, want both", self, alternate)
				}
				if got := atom.fetch(self, "the Atom self link"); !strings.Contains(got, "<feed") {
					t.Errorf("the Atom self link %q does not serve the feed", self)
				}
				if got := atom.fetch(alternate, "the Atom alternate link"); !strings.Contains(got, hrefPostList) {
					t.Errorf("the Atom alternate link %q does not serve the post list", alternate)
				}
			})

			t.Run("rss links", func(t *testing.T) {
				body := rss.fetch(rss.ts.URL+"/feed.xml", "the RSS feed")
				if body == "" {
					return
				}
				var feed handlers.RSSFeed
				if err := xml.Unmarshal([]byte(body), &feed); err != nil {
					t.Fatalf("RSS XML: %v", err)
				}
				if len(feed.Channel.Items) != len(urlFixturePosts) {
					t.Fatalf("items = %d, want %d", len(feed.Channel.Items), len(urlFixturePosts))
				}
				reached := map[string]bool{}
				for _, item := range feed.Channel.Items {
					if m := rss.marker(item.Link, "the RSS feed"); m != "" {
						reached[m] = true
					}
				}
				checkReached(t, "the RSS feed", reached, postMarkers)
			})

			t.Run("list links", func(t *testing.T) {
				body := atom.fetch(atom.ts.URL+"/posts", "the post list")
				if body == "" {
					return
				}
				links := hrefs(body, "/posts/")
				if len(links) != len(urlFixturePosts) {
					t.Errorf("the post list links to %d posts, want %d", len(links), len(urlFixturePosts))
				}
				reached := map[string]bool{}
				for _, href := range links {
					if m := atom.marker(href, "the post list"); m != "" {
						reached[m] = true
					}
				}
				checkReached(t, "the post list", reached, postMarkers)
			})

			t.Run("og url of posts", func(t *testing.T) {
				for _, p := range urlFixturePosts {
					page := atom.fetch(atom.ts.URL+"/posts/"+url.PathEscape(p.Slug), "a post page")
					if page == "" {
						continue
					}
					if got := firstH1(page); got != "Post "+p.Marker {
						t.Errorf("post page for %s served %q", p.Marker, got)
					}
					m := ogURLPattern.FindStringSubmatch(page)
					if m == nil {
						t.Errorf("post %s has no og:url", p.Marker)
						continue
					}
					og := html.UnescapeString(m[1])
					if got := atom.marker(og, "og:url of "+p.Marker); got != p.Marker {
						t.Errorf("og:url of %s reaches %q, want the same post", p.Marker, got)
					}
				}
			})

			t.Run("og url of pages", func(t *testing.T) {
				for _, p := range urlFixturePages {
					page := atom.fetch(atom.ts.URL+"/pages/"+url.PathEscape(p.Slug), "a page")
					if page == "" {
						continue
					}
					if got := firstH1(page); got != "Page "+p.Marker {
						t.Errorf("page %s served %q", p.Marker, got)
					}
					m := ogURLPattern.FindStringSubmatch(page)
					if m == nil {
						t.Errorf("page %s has no og:url", p.Marker)
						continue
					}
					og := html.UnescapeString(m[1])
					if got := atom.marker(og, "og:url of "+p.Marker); got != p.Marker {
						t.Errorf("og:url of page %s reaches %q, want the same page", p.Marker, got)
					}
				}
			})

			t.Run("search results", func(t *testing.T) {
				body := atom.fetch(atom.ts.URL+"/search?q=Body", "the search results")
				if body == "" {
					return
				}
				links := hrefs(body, "/posts/")
				if len(links) != len(urlFixturePosts) {
					t.Errorf("the search results link to %d posts, want %d", len(links), len(urlFixturePosts))
				}
				reached := map[string]bool{}
				for _, href := range links {
					if m := atom.marker(href, "the search results"); m != "" {
						reached[m] = true
					}
				}
				checkReached(t, "the search results", reached, postMarkers)
			})

			t.Run("tag links", func(t *testing.T) {
				// Two default partials emit tag links: post-meta.html on a post
				// page, and search-result.html on the search page. Both must
				// carry the same, working links.
				for _, page := range []struct{ where, url string }{
					{"the tagged post", atom.ts.URL + "/posts/tagged"},
					{"the search results", atom.ts.URL + "/search?q=Body"},
				} {
					body := atom.fetch(page.url, page.where)
					if body == "" {
						continue
					}
					got := map[string]bool{}
					for _, href := range hrefs(body, "/tags/") {
						got[strings.TrimPrefix(href, atom.base)] = true
						if target := atom.fetch(href, page.where+" tag link"); target != "" && !strings.Contains(target, "Posts tagged") {
							t.Errorf("%s: tag link %q does not serve a tag page", page.where, href)
						}
					}
					for _, want := range urlFixtureTagPaths {
						if !got[want] {
							t.Errorf("%s has no link to %s; it has %v", page.where, want, got)
						}
					}
					if len(got) != len(urlFixtureTagPaths) {
						t.Errorf("%s links to %d tags, want %d: %v", page.where, len(got), len(urlFixtureTagPaths), got)
					}
				}
			})

			t.Run("direct tag url", func(t *testing.T) {
				page := atom.fetch(atom.ts.URL+"/tags/Go", "the direct tag URL")
				if page == "" {
					return
				}
				if !strings.Contains(page, "marker-16") && !strings.Contains(page, "Post marker-16") {
					t.Errorf("/tags/Go does not list the tagged post")
				}
				if !strings.Contains(page, "Posts tagged") {
					t.Errorf("/tags/Go does not serve a tag page")
				}
			})
		})
	}
}
