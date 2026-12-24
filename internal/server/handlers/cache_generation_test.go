package handlers_test

import (
	"context"
	"encoding/xml"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// datedPost builds a post whose date and summary the test controls.
func datedPost(slug, summary string, date time.Time) *content.Post {
	p := &content.Post{Slug: slug, Summary: summary, Content: template.HTML("<p>body of " + slug + "</p>")} //nolint:gosec // test data
	p.Title = "Post " + slug
	p.Date = date
	return p
}

func indexOf(posts ...*content.Post) *content.Index {
	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	idx.Posts = posts
	for _, p := range posts {
		idx.BySlug[p.Slug] = p
	}
	return idx
}

// TestFeedHandler_NewIndexUnderTheSameGenerationIsNotRebuilt is the proof that
// the handlers actually consult the cache, and it needs no counter in production
// code: the published index is changed in place WITHOUT a new
// generation, so a handler that rebuilds shows the change and a handler that
// serves the cached document does not.
func TestFeedHandler_NewIndexUnderTheSameGenerationIsNotRebuilt(t *testing.T) {
	for _, feedType := range []string{"atom", "rss"} {
		t.Run(feedType, func(t *testing.T) {
			cfg := testConfig()
			cfg.Feed.Type = feedType
			deps := handlers.NewDeps(cfg, indexOf(testIndex(1).Posts...), nil)
			deps.SetSnapshot(deps.NextGeneration(), testIndex(1), nil)
			h := handlers.NewFeedHandler(deps)

			first := feedRequest(t, h, "")
			if first.Code != http.StatusOK {
				t.Fatalf("first status = %d", first.Code)
			}
			firstETag := first.Header().Get("ETag")

			// Publish a different index under the SAME generation number.
			other := indexOf(append(append([]*content.Post{}, testIndex(1).Posts...),
				datedPost("added", "added summary", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)))...)
			deps.SetSnapshot(deps.LoadSnapshot().Generation, other, nil)

			cached := feedRequest(t, h, "")
			if cached.Header().Get("ETag") != firstETag {
				t.Fatal("the ETag changed although no new generation was published")
			}
			if cached.Body.String() != first.Body.String() {
				t.Fatal("the body changed although no new generation was published: the handler rebuilt it")
			}

			// A new generation must rebuild.
			deps.SetSnapshot(deps.NextGeneration(), other, nil)
			fresh := feedRequest(t, h, "")
			if fresh.Header().Get("ETag") == firstETag {
				t.Fatal("a new generation did not rebuild the feed")
			}
			if !strings.Contains(fresh.Body.String(), "added") {
				t.Fatal("the rebuilt feed does not hold the post added with the new generation")
			}
		})
	}
}

// TestSitemapHandler_NewIndexUnderTheSameGenerationIsNotRebuilt is the sitemap
// half of the proof above, and it also counts the URLs of the rebuilt document
// so a stale body cannot pass by looking plausible.
func TestSitemapHandler_NewIndexUnderTheSameGenerationIsNotRebuilt(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, indexOf(testIndex(2).Posts...), nil)
	deps.SetSnapshot(deps.NextGeneration(), testIndex(2), nil)
	h := handlers.NewSitemapHandler(deps)

	first := sitemapRequest(t, h, "")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d", first.Code)
	}
	firstETag := first.Header().Get("ETag")

	other := indexOf(append(append([]*content.Post{}, testIndex(2).Posts...),
		datedPost("added", "added", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)))...)
	deps.SetSnapshot(deps.LoadSnapshot().Generation, other, nil)

	cached := sitemapRequest(t, h, "")
	if cached.Body.String() != first.Body.String() || cached.Header().Get("ETag") != firstETag {
		t.Fatal("the sitemap was rebuilt although no new generation was published")
	}

	deps.SetSnapshot(deps.NextGeneration(), other, nil)
	fresh := sitemapRequest(t, h, "")
	var sm handlers.URLSet
	if err := xml.Unmarshal(fresh.Body.Bytes(), &sm); err != nil {
		t.Fatalf("sitemap XML: %v", err)
	}
	if got, want := len(sm.URLs), 1+3; got != want {
		t.Fatalf("urls = %d, want %d after the new generation", got, want)
	}
}

// TestFeedHandler_EmptyIndexIsStableForAGeneration: an empty index puts
// time.Now() in <updated>, so without the cache the body and the ETag changed
// every second. The clock is still read, but once per published state.
func TestFeedHandler_EmptyIndexIsStableForAGeneration(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, indexOf(), nil)
	deps.SetSnapshot(deps.NextGeneration(), indexOf(), nil)
	h := handlers.NewFeedHandler(deps)

	first := feedRequest(t, h, "")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d", first.Code)
	}
	etag := first.Header().Get("ETag")
	time.Sleep(1100 * time.Millisecond)
	second := feedRequest(t, h, "")
	if second.Header().Get("ETag") != etag {
		t.Fatal("the empty feed's ETag changed within one generation")
	}
	if second.Body.String() != first.Body.String() {
		t.Fatal("the empty feed's body changed within one generation")
	}
	// A conditional request with the same ETag now answers 304, which it could
	// never do while the fallback was time.Now() per request.
	if rec := feedRequest(t, h, etag); rec.Code != http.StatusNotModified {
		t.Fatalf("conditional request = %d, want 304", rec.Code)
	}
}

// TestFeedHandler_ConfigReloadRebuilds is the config half of the wiring: a
// config-only reload must change the body, including a change of the feed format
// and of its content type.
func TestFeedHandler_ConfigReloadRebuilds(t *testing.T) {
	cfg := testConfig()
	cfg.Feed.Type = "atom"
	deps := handlers.NewDeps(cfg, testIndex(2), nil)
	deps.SetSnapshot(deps.NextGeneration(), testIndex(2), nil)
	h := handlers.NewFeedHandler(deps)

	first := feedRequest(t, h, "")
	if ct := first.Header().Get("Content-Type"); ct != "application/atom+xml; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if strings.Contains(first.Body.String(), "<rss") {
		t.Fatal("the atom request served an RSS document")
	}

	// A new base URL invalidates the cached body.
	reconfigured := testConfig()
	reconfigured.Site.BaseURL = "https://elsewhere.example.org"
	deps.SetConfig(reconfigured)
	moved := feedRequest(t, h, "")
	if moved.Header().Get("ETag") == first.Header().Get("ETag") {
		t.Fatal("a config-only reload did not rebuild the feed")
	}
	if !strings.Contains(moved.Body.String(), "https://elsewhere.example.org") {
		t.Fatalf("the rebuilt feed does not use the new base URL: %s", moved.Body.String())
	}

	// A change of feed.type rebuilds it as RSS, with RSS's content type.
	rss := testConfig()
	rss.Feed.Type = "rss"
	deps.SetConfig(rss)
	switched := feedRequest(t, h, "")
	if ct := switched.Header().Get("Content-Type"); ct != "application/rss+xml; charset=utf-8" {
		t.Fatalf("Content-Type after switching to RSS = %q", ct)
	}
	if !strings.Contains(switched.Body.String(), "<rss") {
		t.Fatalf("the RSS request did not serve an RSS document: %s", switched.Body.String())
	}
}

// TestFeedAndSitemapHandler_ConcurrentReloadsAndConfigChanges runs requests
// against a reloader that publishes generations AND configurations, and then
// requires the body a long-lived handler serves to equal the body a freshly
// built handler on the same deps serves: nothing about a superseded state is
// left pinned in a cache.
func TestFeedAndSitemapHandler_ConcurrentReloadsAndConfigChanges(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(1), nil)
	deps.SetSnapshot(deps.NextGeneration(), testIndex(1), nil)
	feed := handlers.NewFeedHandler(deps)
	sitemap := handlers.NewSitemapHandler(deps)

	validCounts := map[int]bool{1: true, 2: true, 4: true}
	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		counts := []int{2, 4, 1}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			deps.SetSnapshot(deps.NextGeneration(), testIndex(counts[i%len(counts)]), nil)
			c := testConfig()
			c.Site.Title = fmt.Sprintf("Title %d", i)
			deps.SetConfig(c)
		}
	}()

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				rec := feedRequest(t, feed, "")
				var f handlers.AtomFeed
				if err := xml.Unmarshal(rec.Body.Bytes(), &f); err != nil {
					t.Errorf("feed XML: %v", err)
					return
				}
				if !validCounts[len(f.Entries)] {
					t.Errorf("feed entries = %d, not a published generation", len(f.Entries))
					return
				}
				rec = sitemapRequest(t, sitemap, "")
				var sm handlers.URLSet
				if err := xml.Unmarshal(rec.Body.Bytes(), &sm); err != nil {
					t.Errorf("sitemap XML: %v", err)
					return
				}
				if !validCounts[len(sm.URLs)-1] {
					t.Errorf("sitemap urls = %d, not a published generation", len(sm.URLs))
					return
				}
			}
		}()
	}

	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()

	// Settle on one known state, then compare the long-lived handlers against
	// fresh ones built on the same deps.
	deps.SetSnapshot(deps.NextGeneration(), testIndex(3), nil)
	deps.SetConfig(testConfig())
	if got, want := feedRequest(t, feed, "").Body.String(), feedRequest(t, handlers.NewFeedHandler(deps), "").Body.String(); got != want {
		t.Fatalf("the long-lived feed handler serves a different body than a fresh one")
	}
	if got, want := sitemapRequest(t, sitemap, "").Body.String(), sitemapRequest(t, handlers.NewSitemapHandler(deps), "").Body.String(); got != want {
		t.Fatalf("the long-lived sitemap handler serves a different body than a fresh one")
	}
}

// TestURLValidators_IfModifiedSinceNeverHidesAChange replays the sequence from
// the comment on #313 with real documents: an older-dated post is added, a
// summary is edited and an older post is removed, and a request that carries
// only If-Modified-Since must still receive the new body.
func TestURLValidators_IfModifiedSinceNeverHidesAChange(t *testing.T) {
	cfg := testConfig()
	newest := datedPost("newest", "newest summary", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	older := datedPost("older", "older summary", time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC))
	deps := handlers.NewDeps(cfg, indexOf(newest, older), nil)
	deps.SetSnapshot(deps.NextGeneration(), indexOf(newest, older), nil)
	feed := handlers.NewFeedHandler(deps)
	sitemap := handlers.NewSitemapHandler(deps)

	// 1. The client's copy: same date as the newest post.
	ims := "Sun, 01 Mar 2026 00:00:00 GMT"
	firstFeed := feedRequest(t, feed, "")
	firstSitemap := sitemapRequest(t, sitemap, "")
	if lm := firstFeed.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("the feed sends Last-Modified: %q", lm)
	}

	// 2. Add a post with an older date, edit a summary, remove a post.
	added := datedPost("added", "added summary", time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC))
	edited := datedPost("newest", "newest summary, edited", newest.Date)
	deps.SetSnapshot(deps.NextGeneration(), indexOf(added, edited), nil)

	conditional := func(h http.Handler, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("If-Modified-Since", ims)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	feedAfter := conditional(feed, "/feed.xml")
	if feedAfter.Code != http.StatusOK {
		t.Fatalf("feed after the reload answered %d to a date-only request, want 200", feedAfter.Code)
	}
	if feedAfter.Body.String() == firstFeed.Body.String() {
		t.Fatal("the feed body did not change after the reload")
	}
	if !strings.Contains(feedAfter.Body.String(), "added summary") {
		t.Fatal("the feed does not hold the added post")
	}
	if strings.Contains(feedAfter.Body.String(), "older summary") {
		t.Fatal("the feed still holds the removed post")
	}
	if lm := feedAfter.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("the feed sends Last-Modified: %q", lm)
	}

	sitemapAfter := conditional(sitemap, "/sitemap.xml")
	if sitemapAfter.Code != http.StatusOK || sitemapAfter.Body.String() == firstSitemap.Body.String() {
		t.Fatalf("the sitemap did not change after the reload (status %d)", sitemapAfter.Code)
	}
	if strings.Contains(sitemapAfter.Body.String(), "/posts/older") {
		t.Fatal("the sitemap still lists the removed post")
	}

	// An exact ETag still saves the body, and that 304 carries no Last-Modified.
	etag := feedAfter.Header().Get("ETag")
	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	feed.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional request with the current ETag = %d, want 304", rec.Code)
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("the 304 sends Last-Modified: %q", lm)
	}
}

// TestRemovedPostLeavesNoRoute checks that a post removed by a reload is gone
// from the search results, the feed and the sitemap, not only from the post
// list: a cached or remembered body must not keep publishing it.
func TestRemovedPostLeavesNoRoute(t *testing.T) {
	eng, err := theme.NewEngine(blogflow.Defaults)
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	cfg := config.Default()
	cfg.Search.Enabled = true
	cfg.Search.MinQueryLength = 2
	cfg.Search.MaxResults = 20
	cfg.Feed.Items = 20
	cfg.Site.BaseURL = "https://blogflow.test"
	cfg.Site.Title = "Test"
	cfg.Site.Author.Name = "A"

	keep := mkSearchPost("keep-me", "Keep me", nil, 2, "<p>A searchable body that stays.</p>")
	remove := mkSearchPost("remove-me", "Remove me", nil, 3, "<p>A searchable body that goes away.</p>")

	idx := searchIndex(keep, remove)
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.SetSearchEnabled(true)
	deps.SetSnapshot(deps.NextGeneration(), idx, search.Build(context.Background(), idx, cfg.Search, 1))

	feed := handlers.NewFeedHandler(deps)
	sitemap := handlers.NewSitemapHandler(deps)
	next := deps.NextGeneration() // a reload has taken its number and is still building

	// Fill all three answers with the post in them, so a document kept in a cache
	// is in the caches when the takedown happens.
	if body := doSearch(t, deps, "/search?q=searchable").Body.String(); !strings.Contains(body, "Remove me") {
		t.Fatal("the first search does not hold the post that will be removed")
	}
	if body := feedRequest(t, feed, "").Body.String(); !strings.Contains(body, "remove-me") {
		t.Fatal("the first feed does not hold the post that will be removed")
	}
	if body := sitemapRequest(t, sitemap, "").Body.String(); !strings.Contains(body, "remove-me") {
		t.Fatal("the first sitemap does not hold the post that will be removed")
	}

	// A reload without the post, published under the number it took above.
	idx2 := searchIndex(keep)
	deps.SetSnapshot(next, idx2, search.Build(context.Background(), idx2, cfg.Search, next))

	if body := doSearch(t, deps, "/search?q=searchable").Body.String(); strings.Contains(body, "Remove me") {
		t.Fatal("the search page still shows a post that was removed")
	}
	if body := feedRequest(t, feed, "").Body.String(); strings.Contains(body, "remove-me") {
		t.Fatal("the feed still lists a post that was removed")
	}
	if body := sitemapRequest(t, sitemap, "").Body.String(); strings.Contains(body, "remove-me") {
		t.Fatal("the sitemap still lists a post that was removed")
	}
}
