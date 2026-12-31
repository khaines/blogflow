package handlers

import (
	"context"
	"encoding/xml"
	"log/slog"
	"net/http"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/urlpath"
)

// Sitemap XML structures per sitemaps.org protocol.

// URLSet represents the root element of a sitemap.
type URLSet struct {
	XMLName xml.Name `xml:"urlset"`
	XMLNS   string   `xml:"xmlns,attr"`
	URLs    []URL    `xml:"url"`
}

// URL represents a URL entry in a sitemap.
type URL struct {
	Loc        string `xml:"loc"`
	LastMod    string `xml:"lastmod,omitempty"`
	ChangeFreq string `xml:"changefreq,omitempty"`
	Priority   string `xml:"priority,omitempty"`
}

// SitemapHandler serves a sitemap.xml from the content index.
//
// The document is built once per published state - one content+search
// generation and one configuration generation - and its bytes and ETag are
// reused until one of them changes, so anonymous requests cannot force repeated
// XML encoding and hashing of up to 50k URLs.
type SitemapHandler struct {
	deps  *Deps
	cache xmlCache
}

// NewSitemapHandler creates a SitemapHandler backed by the shared Deps.
func NewSitemapHandler(deps *Deps) *SitemapHandler {
	return &SitemapHandler{deps: deps}
}

func (h *SitemapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	doc, err := h.cache.get(r.Context(), h.deps.loadSiteState, buildSitemap)
	if err != nil {
		slog.ErrorContext(r.Context(), "XML encode failed", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	writeCachedXML(w, r, doc)
}

func buildSitemap(ctx context.Context, st siteState) ([]byte, string, error) {
	const contentType = "application/xml; charset=utf-8"

	var idx *content.Index
	if st.snap != nil {
		idx = st.snap.Content
	}
	if idx == nil {
		idx = &content.Index{}
	}
	baseURL := urlpath.Base(st.cfg.Site.BaseURL)

	// Derive homepage lastmod from the most recent post.
	homeURL := URL{Loc: baseURL + "/", ChangeFreq: "daily", Priority: "1.0"}
	if len(idx.Posts) > 0 && !idx.Posts[0].Date.IsZero() {
		homeURL.LastMod = idx.Posts[0].Date.UTC().Format("2006-01-02")
	}
	urls := []URL{homeURL}

	for _, p := range idx.Posts {
		u := URL{
			Loc:        baseURL + urlpath.Post(p.Slug),
			ChangeFreq: "weekly",
			Priority:   "0.8",
		}
		if !p.Date.IsZero() {
			u.LastMod = p.Date.UTC().Format("2006-01-02")
		}
		urls = append(urls, u)
	}

	for _, p := range idx.Pages {
		u := URL{
			Loc:        baseURL + urlpath.Page(p.Slug),
			ChangeFreq: "monthly",
			Priority:   "0.6",
		}
		if !p.Date.IsZero() {
			u.LastMod = p.Date.UTC().Format("2006-01-02")
		}
		urls = append(urls, u)
	}

	const maxURLs = 50_000
	if len(urls) > maxURLs {
		slog.WarnContext(ctx, "sitemap truncated", "total", len(urls), "max", maxURLs)
		urls = urls[:maxURLs]
	}

	sitemap := URLSet{
		XMLNS: "http://www.sitemaps.org/schemas/sitemap/0.9",
		URLs:  urls,
	}

	body, err := encodeXML(sitemap)
	return body, contentType, err
}
