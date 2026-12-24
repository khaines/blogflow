package handlers_test

// The three golden bodies pin the bytes these routes publish: the XML header, the
// indent, the `feed.items` cap, which post decides `updated`/`pubDate`, the fields
// that reach the document, and the dates written in UTC. They are the proof of
// "byte-identical to the code before the XML cache was added": the same file, run
// unchanged against 55b1255 (the last commit before the cache), produces the same
// three strings.

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
)

// goldenFixture builds the state the three bodies were written from: three posts
// with feed.items 2, a newest post whose UTC date is a day after its local date, a
// title with an ampersand and angle brackets, a slug with a space, and a page with
// a zero date.
func goldenFixture(t *testing.T, feedType string) *handlers.Deps {
	t.Helper()
	cfg := config.Default()
	cfg.Feed.Items = 2
	cfg.Feed.Type = feedType
	cfg.Site.Title = "Golden"
	cfg.Site.Description = "A & B <desc>"
	cfg.Site.BaseURL = "https://blogflow.test"
	cfg.Site.Language = "en-GB"
	cfg.Site.Author.Name = "Ada & Bob"
	cfg.Site.Author.Email = "ada@blogflow.test"

	newest := &content.Post{Slug: "newest", Summary: "newest summary"}
	newest.Title = "Newest & first <one>"
	newest.Date = time.Date(2026, 3, 1, 23, 30, 0, 0, time.FixedZone("-05", -5*3600))
	newest.Content = "<p>newest body</p>"
	middle := &content.Post{Slug: "a b", Summary: "middle summary"}
	middle.Title = "Middle post"
	middle.Date = time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	middle.Content = "<p>middle body</p>"
	oldest := &content.Post{Slug: "oldest", Summary: "oldest summary"}
	oldest.Title = "Oldest post"
	oldest.Date = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	oldest.Content = "<p>oldest body</p>"
	page := &content.Post{Slug: "about", Summary: "about summary"} // no date
	page.Title = "About"
	page.Content = "<p>about body</p>"

	idx := &content.Index{
		Posts:      []*content.Post{newest, middle, oldest},
		BySlug:     map[string]*content.Post{"newest": newest, "a b": middle, "oldest": oldest},
		ByTag:      map[string][]*content.Post{},
		ByYear:     map[int][]*content.Post{},
		Pages:      []*content.Post{page},
		PageBySlug: map[string]*content.Post{"about": page},
	}
	deps := handlers.NewDeps(cfg, idx, nil)
	deps.SetSnapshot(deps.NextGeneration(), idx, nil)
	return deps
}

func goldenResponse(h http.Handler, target string) string {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec.Body.String()
}

const goldenAtom = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Golden</title>
  <link href="https://blogflow.test/feed.xml" rel="self" type="application/atom+xml"></link>
  <link href="https://blogflow.test/" rel="alternate" type="text/html"></link>
  <updated>2026-03-02T04:30:00Z</updated>
  <author>
    <name>Ada &amp; Bob</name>
    <email>ada@blogflow.test</email>
  </author>
  <id>https://blogflow.test/</id>
  <entry>
    <title>Newest &amp; first &lt;one&gt;</title>
    <link href="https://blogflow.test/posts/newest" rel="alternate"></link>
    <id>https://blogflow.test/posts/newest</id>
    <updated>2026-03-02T04:30:00Z</updated>
    <summary>newest summary</summary>
  </entry>
  <entry>
    <title>Middle post</title>
    <link href="https://blogflow.test/posts/a%20b" rel="alternate"></link>
    <id>https://blogflow.test/posts/a b</id>
    <updated>2026-02-01T12:00:00Z</updated>
    <summary>middle summary</summary>
  </entry>
</feed>`

const goldenRSS = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Golden</title>
    <link>https://blogflow.test</link>
    <description>A &amp; B &lt;desc&gt;</description>
    <language>en-GB</language>
    <pubDate>Mon, 02 Mar 2026 04:30:00 +0000</pubDate>
    <item>
      <title>Newest &amp; first &lt;one&gt;</title>
      <link>https://blogflow.test/posts/newest</link>
      <description>newest summary</description>
      <pubDate>Mon, 02 Mar 2026 04:30:00 +0000</pubDate>
      <guid isPermaLink="false">https://blogflow.test/posts/newest</guid>
    </item>
    <item>
      <title>Middle post</title>
      <link>https://blogflow.test/posts/a%20b</link>
      <description>middle summary</description>
      <pubDate>Sun, 01 Feb 2026 12:00:00 +0000</pubDate>
      <guid isPermaLink="false">https://blogflow.test/posts/a b</guid>
    </item>
  </channel>
</rss>`

const goldenSitemap = `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url>
    <loc>https://blogflow.test/</loc>
    <lastmod>2026-03-02</lastmod>
    <changefreq>daily</changefreq>
    <priority>1.0</priority>
  </url>
  <url>
    <loc>https://blogflow.test/posts/newest</loc>
    <lastmod>2026-03-02</lastmod>
    <changefreq>weekly</changefreq>
    <priority>0.8</priority>
  </url>
  <url>
    <loc>https://blogflow.test/posts/a%20b</loc>
    <lastmod>2026-02-01</lastmod>
    <changefreq>weekly</changefreq>
    <priority>0.8</priority>
  </url>
  <url>
    <loc>https://blogflow.test/posts/oldest</loc>
    <lastmod>2026-01-01</lastmod>
    <changefreq>weekly</changefreq>
    <priority>0.8</priority>
  </url>
  <url>
    <loc>https://blogflow.test/pages/about</loc>
    <changefreq>monthly</changefreq>
    <priority>0.6</priority>
  </url>
</urlset>`

// TestFeedBytesAreTheGoldenDocument pins the Atom body byte for byte.
func TestFeedBytesAreTheGoldenDocument(t *testing.T) {
	deps := goldenFixture(t, "atom")
	if got := goldenResponse(handlers.NewFeedHandler(deps), "/feed.xml"); got != goldenAtom {
		t.Fatalf("the Atom feed is not the golden document:\n--- got ---\n%s\n--- want ---\n%s", got, goldenAtom)
	}
}

// TestFeedBytesAreTheGoldenRSSDocument pins the RSS body byte for byte.
func TestFeedBytesAreTheGoldenRSSDocument(t *testing.T) {
	deps := goldenFixture(t, "rss")
	if got := goldenResponse(handlers.NewFeedHandler(deps), "/feed.xml"); got != goldenRSS {
		t.Fatalf("the RSS feed is not the golden document:\n--- got ---\n%s\n--- want ---\n%s", got, goldenRSS)
	}
}

// TestSitemapBytesAreTheGoldenDocument pins the sitemap body byte for byte,
// including the page whose date is zero and therefore carries no lastmod.
func TestSitemapBytesAreTheGoldenDocument(t *testing.T) {
	deps := goldenFixture(t, "atom")
	if got := goldenResponse(handlers.NewSitemapHandler(deps), "/sitemap.xml"); got != goldenSitemap {
		t.Fatalf("the sitemap is not the golden document:\n--- got ---\n%s\n--- want ---\n%s", got, goldenSitemap)
	}
}
