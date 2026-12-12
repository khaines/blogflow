// Package handlers provides HTTP handlers for BlogFlow content routes, feeds, and sitemaps.
package handlers

import (
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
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
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate,omitempty"`
	GUID        string `xml:"guid"`
}

// FeedHandler serves an Atom or RSS 2.0 feed from the content index.
//
// Feed documents are rebuilt only when the content snapshot generation or the
// published config changes; within a generation the serialized body and its
// ETag are reused, so anonymous feed requests cannot force repeated XML
// encoding and hashing of the whole post list.
type FeedHandler struct {
	deps *Deps
	atom xmlCache
	rss  xmlCache
}

// NewFeedHandler creates a FeedHandler backed by the shared Deps.
func NewFeedHandler(deps *Deps) *FeedHandler {
	return &FeedHandler{deps: deps}
}

func (h *FeedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.LoadConfig()
	snap := h.deps.LoadSnapshot()
	gen := snapshotGeneration(snap)
	posts := limitedPosts(cfg, snap)

	if cfg.Feed.Type == "rss" {
		h.serveRSS(w, r, cfg, gen, posts)
		return
	}
	h.serveAtom(w, r, cfg, gen, posts)
}

// limitedPosts returns the newest posts admitted to the feed, capped by
// feed.items. The slice is a view of the snapshot's immutable post list.
func limitedPosts(cfg *config.Config, snap *SiteSnapshot) []*content.Post {
	limit := cfg.Feed.Items
	if limit <= 0 {
		limit = 20
	}
	if snap == nil || snap.Content == nil {
		return nil
	}
	posts := snap.Content.Posts
	if len(posts) > limit {
		posts = posts[:limit]
	}
	return posts
}

func (h *FeedHandler) serveAtom(w http.ResponseWriter, r *http.Request, cfg *config.Config, gen uint64, posts []*content.Post) {
	// The document is built at most once per (generation, config) and reused
	// across requests. The empty-index "updated" fallback therefore stays
	// fixed for the generation instead of changing on every request, which
	// keeps the ETag stable as well.
	doc, err := h.atom.get(gen, cfg, func() ([]byte, time.Time, error) {
		return buildAtom(cfg, posts)
	})
	if err != nil {
		slog.Error("XML encode failed", "format", "atom", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	writeCachedXML(w, r, "application/atom+xml; charset=utf-8", doc)
}

func buildAtom(cfg *config.Config, posts []*content.Post) ([]byte, time.Time, error) {
	baseURL := cfg.Site.BaseURL

	var lastMod time.Time
	updated := time.Now().UTC().Format(time.RFC3339)
	if len(posts) > 0 {
		lastMod = posts[0].Date.UTC()
		updated = lastMod.Format(time.RFC3339)
	}

	entries := make([]AtomEntry, 0, len(posts))
	for _, p := range posts {
		entries = append(entries, AtomEntry{
			Title: p.Title,
			Link: AtomLink{
				Href: fmt.Sprintf("%s/posts/%s", baseURL, p.Slug),
				Rel:  "alternate",
			},
			ID:      fmt.Sprintf("%s/posts/%s", baseURL, p.Slug),
			Updated: p.Date.UTC().Format(time.RFC3339),
			Summary: p.Summary,
		})
	}

	feed := AtomFeed{
		XMLNS: "http://www.w3.org/2005/Atom",
		Title: cfg.Site.Title,
		Links: []AtomLink{
			{Href: baseURL + "/feed.xml", Rel: "self", Type: "application/atom+xml"},
			{Href: baseURL + "/", Rel: "alternate", Type: "text/html"},
		},
		Updated: updated,
		Author: AtomAuthor{
			Name:  cfg.Site.Author.Name,
			Email: cfg.Site.Author.Email,
		},
		ID:      baseURL + "/",
		Entries: entries,
	}

	body, err := encodeXML(feed)
	return body, lastMod, err
}

func (h *FeedHandler) serveRSS(w http.ResponseWriter, r *http.Request, cfg *config.Config, gen uint64, posts []*content.Post) {
	doc, err := h.rss.get(gen, cfg, func() ([]byte, time.Time, error) {
		return buildRSS(cfg, posts)
	})
	if err != nil {
		slog.Error("XML encode failed", "format", "rss", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	writeCachedXML(w, r, "application/rss+xml; charset=utf-8", doc)
}

func buildRSS(cfg *config.Config, posts []*content.Post) ([]byte, time.Time, error) {
	baseURL := cfg.Site.BaseURL

	var lastMod time.Time
	var pubDate string
	if len(posts) > 0 {
		lastMod = posts[0].Date.UTC()
		pubDate = lastMod.Format(time.RFC1123Z)
	}

	items := make([]RSSItem, 0, len(posts))
	for _, p := range posts {
		items = append(items, RSSItem{
			Title:       p.Title,
			Link:        fmt.Sprintf("%s/posts/%s", baseURL, p.Slug),
			Description: p.Summary,
			PubDate:     p.Date.UTC().Format(time.RFC1123Z),
			GUID:        fmt.Sprintf("%s/posts/%s", baseURL, p.Slug),
		})
	}

	feed := RSSFeed{
		Version: "2.0",
		Channel: RSSChannel{
			Title:       cfg.Site.Title,
			Link:        baseURL,
			Description: cfg.Site.Description,
			Language:    cfg.Site.Language,
			PubDate:     pubDate,
			Items:       items,
		},
	}

	body, err := encodeXML(feed)
	return body, lastMod, err
}
