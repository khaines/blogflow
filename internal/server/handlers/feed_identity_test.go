package handlers_test

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
)

// identityIndex builds one post per slug, in the order the feed serves them.
func identityIndex(t *testing.T, slugs ...string) *content.Index {
	t.Helper()
	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	base := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	for i, slug := range slugs {
		p := &content.Post{Slug: slug, Summary: "summary"}
		p.Title = "Post " + slug
		p.Date = base.AddDate(0, 0, -i)
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[slug] = p
	}
	return idx
}

// identityCase is one configured base URL, with the identities that follow from
// it written out by hand: the feed's own id, and every entry's id in feed order.
type identityCase struct {
	baseURL string
	feedID  string
	ids     []string
	channel string // the RSS channel link
}

// The expectations are literals on purpose: computing them with the production
// formula would let a change to that formula pass unnoticed.
var identityCases = []identityCase{
	{
		baseURL: "https://host.test",
		feedID:  "https://host.test/",
		ids: []string{
			"https://host.test/posts/plain",
			"https://host.test/posts/a b",
			"https://host.test/posts/a?b",
			"https://host.test/posts/100%",
			"https://host.test/posts/ü",
		},
		channel: "https://host.test",
	},
	{
		// The base URL as written, trailing slash and all: an identity that
		// once carried "//" must keep carrying it.
		baseURL: "https://host.test/",
		feedID:  "https://host.test//",
		ids: []string{
			"https://host.test//posts/plain",
			"https://host.test//posts/a b",
			"https://host.test//posts/a?b",
			"https://host.test//posts/100%",
			"https://host.test//posts/ü",
		},
		channel: "https://host.test/",
	},
}

// identitySlugs is the order the fixture is created in, which is the order the
// feed serves it in.
var identitySlugs = []string{"plain", "a b", "a?b", "100%", "ü"}

// TestFeedIdentityIsUnchanged pins the identity of a feed entry at the exact
// string v0.5.0 wrote: the configured base URL as written, "/posts/" and the raw
// slug. A reader treats a changed identity as a new entry, so neither the
// escaping of the link nor the trimming of a trailing slash may reach it.
func TestFeedIdentityIsUnchanged(t *testing.T) {
	t.Parallel()

	for _, tc := range identityCases {
		t.Run("atom "+tc.baseURL, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.Site.BaseURL = tc.baseURL
			cfg.Feed.Type = "atom"
			h := handlers.NewFeedHandler(handlers.NewDeps(cfg, identityIndex(t, identitySlugs...), nil))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/feed.xml", nil))

			var feed handlers.AtomFeed
			if err := xml.Unmarshal(rec.Body.Bytes(), &feed); err != nil {
				t.Fatalf("invalid Atom XML: %v", err)
			}
			if feed.ID != tc.feedID {
				t.Errorf("feed id = %q, want %q", feed.ID, tc.feedID)
			}
			if len(feed.Entries) != len(tc.ids) {
				t.Fatalf("entries = %d, want %d", len(feed.Entries), len(tc.ids))
			}
			for i, want := range tc.ids {
				if got := feed.Entries[i].ID; got != want {
					t.Errorf("entry[%d] id = %q, want the raw identity %q", i, got, want)
				}
			}
		})

		t.Run("rss "+tc.baseURL, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.Site.BaseURL = tc.baseURL
			cfg.Feed.Type = "rss"
			h := handlers.NewFeedHandler(handlers.NewDeps(cfg, identityIndex(t, identitySlugs...), nil))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/feed.xml", nil))

			var feed handlers.RSSFeed
			if err := xml.Unmarshal(rec.Body.Bytes(), &feed); err != nil {
				t.Fatalf("invalid RSS XML: %v", err)
			}
			if feed.Channel.Link != tc.channel {
				t.Errorf("channel link = %q, want %q", feed.Channel.Link, tc.channel)
			}
			if len(feed.Channel.Items) != len(tc.ids) {
				t.Fatalf("items = %d, want %d", len(feed.Channel.Items), len(tc.ids))
			}
			for i, want := range tc.ids {
				item := feed.Channel.Items[i]
				if item.GUID.Value != want {
					t.Errorf("item[%d] guid = %q, want the raw identity %q", i, item.GUID.Value, want)
				}
				if item.GUID.PermaLink {
					t.Errorf("item[%d] marks the guid as a permalink; the identity is not always a URL", i)
				}
			}
			// The serialised attribute is part of the wire format.
			if n := strings.Count(rec.Body.String(), `<guid isPermaLink="false">`); n != len(tc.ids) {
				t.Errorf("guids with isPermaLink=\"false\" = %d, want %d", n, len(tc.ids))
			}
			if strings.Contains(rec.Body.String(), `<guid isPermaLink="true">`) {
				t.Error("a guid is marked as a permalink")
			}
		})
	}
}
