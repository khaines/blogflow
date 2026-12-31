// Package handlers provides HTTP handlers for BlogFlow content routes, feeds, and sitemaps.
package handlers

import (
	"context"
	"encoding/xml"
	"log/slog"
	"net/http"
	"time"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/urlpath"
)

// Atom XML structures.

// AtomFeed represents an Atom 1.0 feed document.
type AtomFeed struct {
	XMLName xml.Name    `xml:"feed"`
	XMLNS   string      `xml:"xmlns,attr"`
	Title   string      `xml:"title"`
	Links   []AtomLink  `xml:"link"`
	Updated string      `xml:"updated"`
	Author  AtomAuthor  `xml:"author"`
	ID      string      `xml:"id"`
	Entries []AtomEntry `xml:"entry"`
}

// AtomLink represents a link element in an Atom feed.
type AtomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
	Type string `xml:"type,attr,omitempty"`
}

// AtomAuthor represents an author element in an Atom feed.
type AtomAuthor struct {
	Name  string `xml:"name"`
	Email string `xml:"email,omitempty"`
}

// AtomEntry represents an entry element in an Atom feed.
type AtomEntry struct {
	Title   string   `xml:"title"`
	Link    AtomLink `xml:"link"`
	ID      string   `xml:"id"`
	Updated string   `xml:"updated"`
	Summary string   `xml:"summary"`
}

// RSS 2.0 XML structures.

// RSSFeed represents an RSS 2.0 feed document.
type RSSFeed struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel RSSChannel `xml:"channel"`
}

// RSSChannel represents a channel element in an RSS feed.
type RSSChannel struct {
	Title       string    `xml:"title"`
	Link        string    `xml:"link"`
	Description string    `xml:"description"`
	Language    string    `xml:"language,omitempty"`
	PubDate     string    `xml:"pubDate,omitempty"`
	Items       []RSSItem `xml:"item"`
}

// RSSItem represents an item element in an RSS feed.
type RSSItem struct {
	Title       string  `xml:"title"`
	Link        string  `xml:"link"`
	Description string  `xml:"description"`
	PubDate     string  `xml:"pubDate,omitempty"`
	GUID        RSSGUID `xml:"guid"`
}

// RSSGUID is the identity of an RSS item. It is never a link: the value is the
// string v0.5.0 wrote, which is not always a URL (a slug may hold a space or a
// '?'), so every item carries isPermaLink="false" and a reader takes the
// address of the post from <link>. See entryID.
type RSSGUID struct {
	PermaLink bool   `xml:"isPermaLink,attr"`
	Value     string `xml:",chardata"`
}

// FeedHandler serves an Atom or RSS 2.0 feed from the content index.
//
// The document is built once per published state - one content+search
// generation and one configuration generation - and its bytes and ETag are
// reused until one of them changes, so anonymous feed requests cannot force
// repeated XML encoding and hashing of the whole post list.
type FeedHandler struct {
	deps  *Deps
	cache xmlCache
}

// NewFeedHandler creates a FeedHandler backed by the shared Deps.
func NewFeedHandler(deps *Deps) *FeedHandler {
	return &FeedHandler{deps: deps}
}

func (h *FeedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	doc, err := h.cache.get(r.Context(), h.deps.loadSiteState, buildFeed)
	if err != nil {
		slog.ErrorContext(r.Context(), "XML encode failed", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	writeCachedXML(w, r, doc)
}

// buildFeed serializes the feed in the format the published configuration asks
// for. The format, the content type and every field come from st, the same
// state the cached document is keyed on.
func buildFeed(_ context.Context, st siteState) ([]byte, string, error) {
	if st.cfg.Feed.Type == "rss" {
		return buildRSS(st)
	}
	return buildAtom(st)
}

// limitedPosts returns the newest posts admitted to the feed, capped by
// feed.items. The slice is a view of the snapshot's immutable post list.
func limitedPosts(st siteState) []*content.Post {
	limit := st.cfg.Feed.Items
	if limit <= 0 {
		limit = 20
	}
	if st.snap == nil || st.snap.Content == nil {
		return nil
	}
	posts := st.snap.Content.Posts
	if len(posts) > limit {
		posts = posts[:limit]
	}
	return posts
}

func buildAtom(st siteState) ([]byte, string, error) {
	const contentType = "application/atom+xml; charset=utf-8"

	baseURL := st.cfg.Site.BaseURL

	posts := limitedPosts(st)
	updated := time.Now().UTC().Format(time.RFC3339)
	if len(posts) > 0 {
		updated = posts[0].Date.UTC().Format(time.RFC3339)
	}

	entries := make([]AtomEntry, 0, len(posts))
	for _, p := range posts {
		entries = append(entries, AtomEntry{
			Title: p.Title,
			Link: AtomLink{
				Href: urlpath.Base(baseURL) + urlpath.Post(p.Slug),
				Rel:  "alternate",
			},
			ID:      entryID(baseURL, p.Slug),
			Updated: p.Date.UTC().Format(time.RFC3339),
			Summary: p.Summary,
		})
	}

	feed := AtomFeed{
		XMLNS: "http://www.w3.org/2005/Atom",
		Title: st.cfg.Site.Title,
		Links: []AtomLink{
			{Href: urlpath.Base(baseURL) + "/feed.xml", Rel: "self", Type: "application/atom+xml"},
			{Href: urlpath.Base(baseURL) + "/", Rel: "alternate", Type: "text/html"},
		},
		Updated: updated,
		Author: AtomAuthor{
			Name:  st.cfg.Site.Author.Name,
			Email: st.cfg.Site.Author.Email,
		},
		ID:      baseURL + "/",
		Entries: entries,
	}

	body, err := encodeXML(feed)
	return body, contentType, err
}

func buildRSS(st siteState) ([]byte, string, error) {
	const contentType = "application/rss+xml; charset=utf-8"

	baseURL := st.cfg.Site.BaseURL

	var pubDate string
	posts := limitedPosts(st)
	if len(posts) > 0 {
		pubDate = posts[0].Date.UTC().Format(time.RFC1123Z)
	}

	items := make([]RSSItem, 0, len(posts))
	for _, p := range posts {
		items = append(items, RSSItem{
			Title:       p.Title,
			Link:        urlpath.Base(baseURL) + urlpath.Post(p.Slug),
			Description: p.Summary,
			PubDate:     p.Date.UTC().Format(time.RFC1123Z),
			GUID:        RSSGUID{Value: entryID(baseURL, p.Slug)},
		})
	}

	feed := RSSFeed{
		Version: "2.0",
		Channel: RSSChannel{
			Title:       st.cfg.Site.Title,
			Link:        baseURL,
			Description: st.cfg.Site.Description,
			Language:    st.cfg.Site.Language,
			PubDate:     pubDate,
			Items:       items,
		},
	}

	body, err := encodeXML(feed)
	return body, contentType, err
}

// entryID is the identity of a feed entry: the configured base URL, "/posts/"
// and the slug exactly as the front matter or the file name gives it.
//
// It is frozen at the string v0.5.0 wrote. A feed reader treats a changed
// identity as a new entry, so every escape and every trim that this release
// applies to a *link* must stay out of here: do not call urlpath.Post and do
// not call urlpath.Base. A slug with a space or a '?' makes the value not a
// URL, which is why every RSS <guid> carries isPermaLink="false" and readers
// take the address from the link.
func entryID(baseURL, slug string) string {
	return baseURL + "/posts/" + slug
}
