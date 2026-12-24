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

// otherCase returns the identity case with the other trailing-slash form of the
// same base URL: what a reload to that form must produce.
func (c identityCase) otherCase() identityCase {
	for _, other := range identityCases {
		if other.baseURL == c.baseURL {
			continue
		}
		if strings.TrimRight(other.baseURL, "/") == strings.TrimRight(c.baseURL, "/") {
			return other
		}
	}
	return c
}

// atomHandler builds a feed handler for a base URL, with its index published the
// way a reload publishes one.
func atomHandler(t *testing.T, cfgBaseURL, feedType string) (*handlers.FeedHandler, *handlers.Deps) {
	t.Helper()
	cfg := testConfig()
	cfg.Site.BaseURL = cfgBaseURL
	cfg.Feed.Type = feedType
	deps := handlers.NewDeps(cfg, identityIndex(t, identitySlugs...), nil)
	deps.SetSnapshot(deps.NextGeneration(), identityIndex(t, identitySlugs...), nil)
	return handlers.NewFeedHandler(deps), deps
}

func atomRequest(t *testing.T, h *handlers.FeedHandler) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/feed.xml", nil))
	return rec
}

// TestFeedIdentityIsUnchanged pins the identity of a feed entry at the exact
// string v0.5.0 wrote: the configured base URL as written, "/posts/" and the raw
// slug. A reader treats a changed identity as a new entry, so neither the
// escaping of the link nor the trimming of a trailing slash may reach it.
//
// Each case runs three times: on the first answer, on a second answer from the
// same handler, and after a base_url reload to the other trailing-slash form,
// where the identity must follow the value as written.
func TestFeedIdentityIsUnchanged(t *testing.T) {
	t.Parallel()

	for _, tc := range identityCases {
		t.Run("atom "+tc.baseURL, func(t *testing.T) {
			t.Parallel()
			h, deps := atomHandler(t, tc.baseURL, "atom")

			check := func(rec *httptest.ResponseRecorder, want identityCase, when string) {
				t.Helper()
				var feed handlers.AtomFeed
				if err := xml.Unmarshal(rec.Body.Bytes(), &feed); err != nil {
					t.Fatalf("%s: invalid Atom XML: %v", when, err)
				}
				if feed.ID != want.feedID {
					t.Errorf("%s: feed id = %q, want %q", when, feed.ID, want.feedID)
				}
				if len(feed.Entries) != len(want.ids) {
					t.Fatalf("%s: entries = %d, want %d", when, len(feed.Entries), len(want.ids))
				}
				for i, wantID := range want.ids {
					if got := feed.Entries[i].ID; got != wantID {
						t.Errorf("%s: entry[%d] id = %q, want the raw identity %q", when, i, got, wantID)
					}
				}
			}

			first := atomRequest(t, h)
			check(first, tc, "first answer")

			// A later request must carry the same identity. This checks what the
			// answer says, not how it was produced.
			second := atomRequest(t, h)
			check(second, tc, "second answer")
			if second.Body.String() != first.Body.String() {
				t.Fatalf("the second answer differs from the first")
			}

			// A reload to the other trailing-slash form: the identity follows the
			// base URL as written.
			reloaded := tc.otherCase()
			cfg := testConfig()
			cfg.Site.BaseURL = reloaded.baseURL
			cfg.Feed.Type = "atom"
			deps.SetConfig(cfg)
			check(atomRequest(t, h), reloaded, "after a base_url reload")
		})

		t.Run("rss "+tc.baseURL, func(t *testing.T) {
			t.Parallel()
			h, deps := atomHandler(t, tc.baseURL, "rss")

			check := func(rec *httptest.ResponseRecorder, want identityCase, when string) {
				t.Helper()
				var feed handlers.RSSFeed
				if err := xml.Unmarshal(rec.Body.Bytes(), &feed); err != nil {
					t.Fatalf("%s: invalid RSS XML: %v", when, err)
				}
				if feed.Channel.Link != want.channel {
					t.Errorf("%s: channel link = %q, want %q", when, feed.Channel.Link, want.channel)
				}
				if len(feed.Channel.Items) != len(want.ids) {
					t.Fatalf("%s: items = %d, want %d", when, len(feed.Channel.Items), len(want.ids))
				}
				for i, wantID := range want.ids {
					item := feed.Channel.Items[i]
					if item.GUID.Value != wantID {
						t.Errorf("%s: item[%d] guid = %q, want the raw identity %q", when, i, item.GUID.Value, wantID)
					}
					if item.GUID.PermaLink {
						t.Errorf("%s: item[%d] marks the guid as a permalink; the identity is not always a URL", when, i)
					}
				}
				// The serialised attribute is part of the wire format.
				if n := strings.Count(rec.Body.String(), `<guid isPermaLink="false">`); n != len(want.ids) {
					t.Errorf("%s: guids with isPermaLink=\"false\" = %d, want %d", when, n, len(want.ids))
				}
				if strings.Contains(rec.Body.String(), `<guid isPermaLink="true">`) {
					t.Errorf("%s: a guid is marked as a permalink", when)
				}
			}

			first := atomRequest(t, h)
			check(first, tc, "first answer")

			second := atomRequest(t, h)
			check(second, tc, "second answer")
			if second.Body.String() != first.Body.String() {
				t.Fatalf("the second answer differs from the first")
			}

			reloaded := tc.otherCase()
			cfg := testConfig()
			cfg.Site.BaseURL = reloaded.baseURL
			cfg.Feed.Type = "rss"
			deps.SetConfig(cfg)
			check(atomRequest(t, h), reloaded, "after a base_url reload")
		})
	}
}
