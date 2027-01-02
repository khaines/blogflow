// Package handlers provides HTTP handlers that connect the content index,
// theme engine, and configuration to serve blog pages.
package handlers

import (
	"bytes"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/csp"
	"github.com/khaines/blogflow/internal/overlayfs"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/theme"
	"github.com/khaines/blogflow/internal/urlpath"
)

// SiteSnapshot bundles the content index and its optional search index for a
// single reload generation. Content and search are published together via one
// atomic pointer store so a request never observes a search index built from a
// different content generation than the one it re-derives excerpts from.
//
// Search is nil when search is disabled (not built) or when this generation's
// search build failed while the content build succeeded (the handler then
// returns 503 until a later successful build swaps in a non-nil Search).
type SiteSnapshot struct {
	Generation uint64
	Content    *content.Index
	Search     *search.SearchIndex
}

// publishedConfig is the configuration a request must read together with the
// generation number that identifies it. The two are one value so that a handler
// that loads the configuration can also name it in a cache key: a reload stores
// a new pair, never a new configuration under an old number.
type publishedConfig struct {
	gen uint64
	cfg *config.Config
}

// Deps holds shared dependencies for all handlers.
// The config is stored as an atomic pointer (with its generation), and the
// content+search snapshot is stored as a single atomic pointer, so background
// reloaders can swap them without racing with HTTP handlers.
type Deps struct {
	config atomic.Pointer[publishedConfig]
	cfgGen atomic.Uint64
	snap   atomic.Pointer[SiteSnapshot]
	gen    atomic.Uint64
	Theme  *theme.Engine

	// Overlay is the layered filesystem (theme → content → config → defaults).
	// Used by HomeHandler to serve static HTML files.
	Overlay fs.FS

	// searchEnabled is the router-build value of search.enabled. It is fixed
	// for the process lifetime (toggling requires a restart/router rebuild) and
	// is surfaced to templates as PageData.Search.Enabled so global search
	// affordances cannot diverge from whether the /search route is registered.
	searchEnabled bool

	// feedEnabled is the router-build value of feed.enabled, for the same
	// reason and the same shape: the /feed.xml route is registered once at
	// startup, so the feed link in the pages follows this value and not the
	// reloaded config. feed.type and feed.items are NOT router-build state:
	// the feed handler reads them from the published config on every request,
	// so only Enabled is overridden here.
	feedEnabled bool

	// staticHTML caches the bytes of the static homepage with the key of the
	// state they were read under. They are served only while that key is the
	// published one, so bytes read before a publish are never served to a
	// request that starts after it.
	staticHTML atomic.Pointer[staticHome]

	// staticHomeWarned limits the homepage fallback warnings to one WARN for
	// each message for each published state (requests that a publish overtook
	// can add a few), so that an unauthenticated visitor to "/" cannot fill the
	// log. Each message has its own slot, so a state that changes which message
	// fires logs the new message too, and an operator can still tell a missing
	// file from a refused one.
	staticHomeWarned homepageWarns

	// inlineCSP and staticCSP are the two policies that replace the middleware's
	// strict one: pages that show a Mermaid diagram from a post or page, and a
	// static: homepage. They are built once, from the startup configuration,
	// because the policy is fixed at startup (server.csp.*, site.base_url,
	// server.tls_terminated). SetConfig does not touch them: a reload that would
	// change the policy logs a warning in cmd/blogflow and a restart applies it.
	// Both are plain strings, so a request never rebuilds or joins a policy.
	inlineCSP string
	staticCSP string
}

// staticHome is the cached static homepage.
type staticHome struct {
	key  xmlKey
	body []byte
}

// warnSlot is one homepage message's once-per-published-state log state: it
// holds the key of the state whose message was last logged.
type warnSlot struct {
	key atomic.Pointer[xmlKey]
}

// first reports whether key is the first published state this slot has logged,
// and claims it. The load-then-CAS lets a publish that overtook a request add a
// few lines without silencing the next state.
func (s *warnSlot) first(key xmlKey) bool {
	last := s.key.Load()
	if last != nil && *last == key {
		return false
	}
	return s.key.CompareAndSwap(last, new(key))
}

// homepageWarns holds one warnSlot per homepage fallback message. The slots are
// separate so the messages stay separate: an operator must be able to tell a
// missing file from a refused one, and a published state that changes which
// message fires logs the new message too.
type homepageWarns struct {
	refused warnSlot
	missing warnSlot
	page    warnSlot
	overlay warnSlot
}

// NewDeps creates a Deps with the given dependencies.
//
// The two policy strings are built here, once, from cfg. A nil cfg yields the
// default configuration, so the strings are never empty: a header that a handler
// sets is always a complete policy.
func NewDeps(cfg *config.Config, idx *content.Index, themeEngine *theme.Engine) *Deps {
	if cfg == nil {
		cfg = config.Default()
	}
	d := &Deps{
		Theme:     themeEngine,
		inlineCSP: csp.Policy(cfg, csp.InlineStyles),
		staticCSP: csp.Policy(cfg, csp.StaticPage),
	}
	d.config.Store(&publishedConfig{gen: 0, cfg: cfg})
	d.snap.Store(&SiteSnapshot{Generation: 0, Content: idx})
	return d
}

// LoadConfig returns the current config. Safe for concurrent use.
func (d *Deps) LoadConfig() *config.Config {
	if pc := d.config.Load(); pc != nil {
		return pc.cfg
	}
	return config.Default()
}

// loadSiteState returns the published configuration, its generation and the
// content snapshot. It is two atomic loads, not one, and that is enough: each
// generation number is loaded together with the value it names, so the key of a
// body and the values the body is built from always belong to the same publish,
// also when a reload lands between the two loads. A body's key can therefore be
// stale with respect to the newest publish, never wrong for its own inputs.
func (d *Deps) loadSiteState() siteState {
	pc := d.config.Load()
	var cfg *config.Config
	var cfgGen uint64
	if pc != nil {
		cfg, cfgGen = pc.cfg, pc.gen
	} else {
		cfg = config.Default()
	}
	snap := d.snap.Load()
	st := siteState{key: xmlKey{config: cfgGen}, cfg: cfg, snap: snap}
	if snap != nil {
		st.key.content = snap.Generation
	}
	return st
}

// SetConfig atomically replaces the config.
//
// The new configuration gets a new generation number. The XML caches are keyed
// on it and the static homepage is too, so a config reload invalidates them
// without a content reload. The number is bumped here and nowhere else.
//
// The policy strings are deliberately not rebuilt: the Content-Security-Policy
// is fixed at startup for every response shape, so a reload cannot leave one
// page class on an old policy and another on a new one. cmd/blogflow logs a
// warning when a reload would have changed it.
func (d *Deps) SetConfig(cfg *config.Config) {
	if cfg == nil {
		cfg = config.Default()
	}
	d.config.Store(&publishedConfig{gen: d.cfgGen.Add(1), cfg: cfg})
}

// NextGeneration returns the next monotonic snapshot generation. Reloaders call
// it before building a search index so the search index and the snapshot share
// one generation number.
func (d *Deps) NextGeneration() uint64 { return d.gen.Add(1) }

// SetSearchEnabled records the router-build value of search.enabled. Call once
// during wiring, before serving traffic.
func (d *Deps) SetSearchEnabled(v bool) { d.searchEnabled = v }

// SearchEnabled reports whether the /search route is registered.
func (d *Deps) SearchEnabled() bool { return d.searchEnabled }

// SetFeedEnabled records the router-build value of feed.enabled. Call once
// during wiring, before serving traffic, beside SetSearchEnabled.
func (d *Deps) SetFeedEnabled(v bool) { d.feedEnabled = v }

// FeedEnabled reports whether the /feed.xml route is registered.
func (d *Deps) FeedEnabled() bool { return d.feedEnabled }

// applyRouterState applies the router-build state to the page data before it
// is rendered: the search affordance when the handler has not set one, and the
// feed link, which follows the value the router was built with and not the
// reloaded config (the /feed.xml route is fixed at startup). feed.type and
// feed.items keep following the published config. data.Feed is a value copy,
// so setting Enabled does not mutate the shared config.
func (d *Deps) applyRouterState(data *PageData) {
	if data.Search == nil {
		data.Search = &SearchData{Enabled: d.searchEnabled}
	}
	data.Feed.Enabled = d.feedEnabled
}

// LoadSnapshot returns the current content+search snapshot. Safe for concurrent
// use; the returned snapshot and the maps/slices inside it are immutable.
func (d *Deps) LoadSnapshot() *SiteSnapshot { return d.snap.Load() }

// LoadIndex returns the current content index. Safe for concurrent use.
func (d *Deps) LoadIndex() *content.Index {
	if s := d.snap.Load(); s != nil {
		return s.Content
	}
	return nil
}

// LoadSearch returns the current search index, or nil when search is disabled
// or this generation's search build failed.
func (d *Deps) LoadSearch() *search.SearchIndex {
	if s := d.snap.Load(); s != nil {
		return s.Search
	}
	return nil
}

// SetSnapshot atomically publishes a new content+search generation.
//
// gen must come from NextGeneration(): the XML caches and the static homepage are
// keyed on it and rely on a new publish having a number that no earlier publish used.
func (d *Deps) SetSnapshot(gen uint64, idx *content.Index, si *search.SearchIndex) {
	d.snap.Store(&SiteSnapshot{Generation: gen, Content: idx, Search: si})
}

// SetIndex atomically replaces the content index with a new generation that has
// no search index. Retained for callers that do not build search (e.g. tests).
func (d *Deps) SetIndex(idx *content.Index) {
	d.SetSnapshot(d.NextGeneration(), idx, nil)
}

// PostCount returns the number of posts in the current index.
// Implements server.ContentChecker.
func (d *Deps) PostCount() int {
	if s := d.snap.Load(); s != nil && s.Content != nil {
		return len(s.Content.Posts)
	}
	return 0
}

// PageData is the top-level data passed to all templates.
type PageData struct {
	Site       config.SiteConfig
	Feed       config.FeedConfig
	Post       *content.Post   // single post (post.html)
	Page       *content.Post   // single page (page.html)
	Posts      []*content.Post // post list (list.html)
	Tag        string          // current tag filter
	Title      string          // page title override
	Pagination *Pagination
	Search     *SearchData // search affordance state + search page results
}

// SearchData carries search state to templates. On every page it exposes
// Enabled so the header/nav can render or omit a global search form. On the
// search page it additionally carries the query, results, pagination, and any
// validation message.
type SearchData struct {
	Enabled    bool                  // /search route registered at router build
	Executed   bool                  // a query was run (vs. the landing form)
	Query      string                // echoed, escaped by html/template
	Results    []search.SearchResult // current page of hits
	Total      int
	Page       int
	TotalPages int
	HasPrev    bool
	HasNext    bool
	PrevURL    string
	NextURL    string
	Error      string // accessible validation/unavailable message
	Truncated  bool   // index was truncated by caps
}

// Pagination holds paging metadata for list views.
type Pagination struct {
	CurrentPage int
	TotalPages  int
	HasPrev     bool
	HasNext     bool
	PrevPage    int
	NextPage    int
	PrevURL     string
	NextURL     string
}

// HomeHandler returns a handler for the root route that respects the
// site.homepage configuration:
//   - "post_list" or "": paginated post list
//   - "page:<slug>":     renders a content page through the theme
//   - "static:<path>":   serves a raw HTML file from the overlay FS
func HomeHandler(deps *Deps) http.HandlerFunc {
	listFallback := ListHandler(deps)
	return func(w http.ResponseWriter, r *http.Request) {
		// The static homepage is cached under st.key, so its path must come from
		// the same state.
		st := deps.loadSiteState()
		cfg := st.cfg
		hp := cfg.Site.Homepage
		if hp == "" || hp == "post_list" {
			listFallback(w, r)
			return
		}

		// static:<path> — serve raw HTML from overlay FS, no template wrapping.
		if strings.HasPrefix(hp, "static:") {
			serveStaticHome(w, r, deps, st.key, hp, listFallback)
			return
		}

		slug := strings.TrimPrefix(hp, "page:")
		idx := deps.LoadIndex()
		page, ok := idx.PageBySlug[slug]
		if !ok {
			if deps.staticHomeWarned.page.first(st.key) {
				slog.WarnContext(r.Context(), "homepage page not found, falling back to post list",
					"slug", slug, "homepage", hp)
			}
			listFallback(w, r)
			return
		}

		RecordContentView(r, ContentTypeHome, slug, page.Title, page.Tags)

		data := &PageData{
			Site:  cfg.Site,
			Feed:  cfg.Feed,
			Page:  page,
			Title: page.Title,
		}

		renderTemplate(w, r, deps, "templates/page.html", data, http.StatusOK)
	}
}

// serveStaticHome reads a static HTML file from the overlay FS and writes it
// directly to the response. The content is cached and only re-read after a
// content or configuration publish. key and hp must come from one state.
func serveStaticHome(w http.ResponseWriter, r *http.Request, deps *Deps, key xmlKey, hp string, fallback http.HandlerFunc) {
	if cached := deps.staticHTML.Load(); cached != nil && cached.key == key {
		setStaticHomeHeaders(w, deps)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(cached.body)
		return
	}

	filePath := strings.TrimPrefix(hp, "static:")
	if deps.Overlay == nil {
		if deps.staticHomeWarned.overlay.first(key) {
			slog.WarnContext(r.Context(), "static homepage: overlay FS not configured, falling back to post list",
				"path", filePath, "homepage", hp)
		}
		fallback(w, r)
		return
	}

	data, err := fs.ReadFile(deps.Overlay, filePath)
	if err != nil {
		if overlayfs.IsRefusal(err) {
			// Refused by the resolved-path rule: the configured path is, or goes
			// through, a link to a hidden file or directory. Warn once for each
			// published state (see staticHomeWarned), because every visitor to
			// "/" would otherwise log the same line.
			if deps.staticHomeWarned.refused.first(key) {
				slog.WarnContext(r.Context(), "static homepage refused, falling back to post list",
					"path", filePath, "homepage", hp)
			}
			fallback(w, r)
			return
		}
		// Not a refusal: the file is missing, unreadable, or the filesystem
		// faulted. An unreadable file must not be reported as refused. Warn once
		// for each published state, as the refusal above does, so that every
		// visitor to "/" does not log the same line.
		if deps.staticHomeWarned.missing.first(key) {
			slog.WarnContext(r.Context(), "static homepage file not found, falling back to post list",
				"path", filePath, "homepage", hp, "error", err)
		}
		fallback(w, r)
		return
	}

	deps.staticHTML.Store(&staticHome{key: key, body: data})

	setStaticHomeHeaders(w, deps)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

// setStaticHomeHeaders replaces the strict default policy with the relaxed one a
// static homepage needs. Such a page is hand-written operator HTML that may
// carry its own inline <style>/<script>, load its own files from /static/, and
// use anything from an https:, data: or blob: address, so the strict theme
// policy (which allows no inline scripts or styles and little from other
// addresses) would break it. The relaxed policy still
// forbids plugins/objects, <base> rewriting and cross-origin framing, and keeps
// the configurable img-src and font-src lists, which every page of the site
// shares. Its form-action allows 'self', https: and mailto:, so a form may post
// to another site over https or open a mail client; only an http:// target
// elsewhere is blocked.
func setStaticHomeHeaders(w http.ResponseWriter, deps *Deps) {
	w.Header().Set("Content-Security-Policy", deps.staticCSP)
	// A hand-written landing page may have a sign-in or payment button that
	// opens the provider's window and waits for its answer, so the pop-up has to
	// keep its reference to this page. Measured in Chrome: a pop-up keeps that
	// reference while it stays on the other site, or shows only this homepage.
	// It loses it when it shows anything else on this blog, or when it moves
	// between this blog and another site, in either direction. With
	// Cross-Origin-Opener-Policy: same-origin (the floor every other response
	// carries) a pop-up that stays on the other site loses it too.
	// same-origin-allow-popups avoids that, and still isolates this page from
	// other sites that open it. It is set here and nowhere else.
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
}

// PostsListHandler returns a handler for /posts (paginated post list).
// This provides a dedicated post-list route that works regardless of
// the homepage configuration.
func PostsListHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := deps.LoadConfig()
		idx := deps.LoadIndex()
		perPage := cfg.Content.PostsPerPage

		page := queryInt(r, "page", 1)
		if page < 1 {
			page = 1
		}

		paged, pag := paginate(idx.Posts, page, perPage)
		setPageURLs(pag, postsPageURL)

		RecordContentView(r, ContentTypePostsList, "", "Posts", nil)

		data := &PageData{
			Site:       cfg.Site,
			Feed:       cfg.Feed,
			Posts:      paged,
			Title:      "Posts",
			Pagination: pag,
		}

		renderTemplate(w, r, deps, "templates/list.html", data, http.StatusOK)
	}
}

// ListHandler returns a handler for the home page (paginated post list).
// Route: GET /{$} and GET /page/{page}
func ListHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := deps.LoadConfig()
		idx := deps.LoadIndex()
		perPage := cfg.Content.PostsPerPage

		page, pathBased := parsePage(r)
		if page < 0 {
			NotFoundHandler(deps)(w, r)
			return
		}

		// /page/1 duplicates /; redirect for canonical URLs.
		if pathBased && page == 1 {
			http.Redirect(w, r, "/", http.StatusMovedPermanently)
			return
		}

		// For path-based requests, return 404 for out-of-range pages.
		if pathBased && !validPage(len(idx.Posts), page, perPage) {
			NotFoundHandler(deps)(w, r)
			return
		}

		paged, pag := paginate(idx.Posts, page, perPage)
		setPageURLs(pag, listPageURL)

		RecordContentView(r, ContentTypeList, "", "Posts", nil)

		data := &PageData{
			Site:       cfg.Site,
			Feed:       cfg.Feed,
			Posts:      paged,
			Title:      "Posts",
			Pagination: pag,
		}

		renderTemplate(w, r, deps, "templates/list.html", data, http.StatusOK)
	}
}

// PostHandler returns a handler for a single post page.
// Route: GET /posts/{slug}
func PostHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")

		idx := deps.LoadIndex()
		post, ok := idx.BySlug[slug]
		if !ok {
			NotFoundHandler(deps)(w, r)
			return
		}

		RecordContentView(r, ContentTypePost, slug, post.Title, post.Tags)

		cfg := deps.LoadConfig()
		data := &PageData{
			Site:  cfg.Site,
			Feed:  cfg.Feed,
			Post:  post,
			Title: post.Title,
		}

		renderTemplate(w, r, deps, "templates/post.html", data, http.StatusOK)
	}
}

// PageHandler returns a handler for a static page.
// Route: GET /pages/{slug}
func PageHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")

		idx := deps.LoadIndex()
		page, ok := idx.PageBySlug[slug]
		if !ok {
			NotFoundHandler(deps)(w, r)
			return
		}

		RecordContentView(r, ContentTypePage, slug, page.Title, page.Tags)

		cfg := deps.LoadConfig()
		data := &PageData{
			Site:  cfg.Site,
			Feed:  cfg.Feed,
			Page:  page,
			Title: page.Title,
		}

		renderTemplate(w, r, deps, "templates/page.html", data, http.StatusOK)
	}
}

// TagHandler returns a handler for tag-filtered post listings.
// Route: GET /tags/{tag}
func TagHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The index stores one entry per tag, trimmed and lowercased, so the
		// requested spelling is reduced to that key once, here. Everything
		// below (the lookup, the metric, the title and the pagination links)
		// then agrees on one value, and /tags/Go serves the same page as
		// /tags/go.
		tag := urlpath.TagKey(r.PathValue("tag"))

		idx := deps.LoadIndex()
		posts, ok := idx.ByTag[tag]
		if !ok || len(posts) == 0 {
			NotFoundHandler(deps)(w, r)
			return
		}

		RecordContentView(r, ContentTypeTag, tag, "", nil)

		cfg := deps.LoadConfig()
		page := queryInt(r, "page", 1)
		perPage := cfg.Content.PostsPerPage

		paged, pag := paginate(posts, page, perPage)
		setPageURLs(pag, func(p int) string { return tagPageURL(tag, p) })

		data := &PageData{
			Site:       cfg.Site,
			Feed:       cfg.Feed,
			Posts:      paged,
			Tag:        tag,
			Title:      "Posts tagged \"" + tag + "\"",
			Pagination: pag,
		}

		renderTemplate(w, r, deps, "templates/list.html", data, http.StatusOK)
	}
}

// NotFoundHandler returns a handler that renders the 404 page.
func NotFoundHandler(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := deps.LoadConfig()
		data := &PageData{
			Site:  cfg.Site,
			Feed:  cfg.Feed,
			Title: "Page Not Found",
		}

		renderTemplate(w, r, deps, "templates/404.html", data, http.StatusNotFound)
	}
}

// paginate returns a page slice and pagination metadata for the given posts.
func paginate(posts []*content.Post, page, perPage int) ([]*content.Post, *Pagination) {
	// perPage == 0 disables pagination: return all posts on a single page.
	if perPage == 0 {
		return posts, &Pagination{CurrentPage: 1, TotalPages: 1}
	}
	if perPage < 0 {
		perPage = 10
	}
	total := len(posts)
	totalPages := int(math.Ceil(float64(total) / float64(perPage)))
	if totalPages < 1 {
		totalPages = 1
	}
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * perPage
	end := start + perPage
	if end > total {
		end = total
	}
	return posts[start:end], &Pagination{
		CurrentPage: page,
		TotalPages:  totalPages,
		HasPrev:     page > 1,
		HasNext:     page < totalPages,
		PrevPage:    page - 1,
		NextPage:    page + 1,
	}
}

// parsePage extracts the page number from the request. It checks the path
// value first (/page/{page}), then falls back to the ?page= query parameter.
// Returns (-1, true) if a path value is present but invalid.
func parsePage(r *http.Request) (int, bool) {
	if p := r.PathValue("page"); p != "" {
		v, err := strconv.Atoi(p)
		if err != nil || v < 1 {
			return -1, true
		}
		return v, true
	}
	return queryInt(r, "page", 1), false
}

// validPage reports whether page is within the valid range for the given
// total post count and per-page size.
func validPage(totalPosts, page, perPage int) bool {
	if perPage <= 0 {
		return page == 1
	}
	totalPages := int(math.Ceil(float64(totalPosts) / float64(perPage)))
	if totalPages < 1 {
		totalPages = 1
	}
	return page >= 1 && page <= totalPages
}

// listPageURL returns the canonical URL for a page in the main post list.
func listPageURL(page int) string {
	if page <= 1 {
		return "/"
	}
	return "/page/" + strconv.Itoa(page)
}

// postsPageURL returns the canonical URL for a page in the /posts list.
func postsPageURL(page int) string {
	if page <= 1 {
		return "/posts"
	}
	return "/posts?page=" + strconv.Itoa(page)
}

// tagPageURL returns the URL for a page in a tag-filtered listing.
func tagPageURL(tag string, page int) string {
	if page <= 1 {
		return urlpath.Tag(tag)
	}
	return urlpath.Tag(tag) + "?page=" + strconv.Itoa(page)
}

// setPageURLs populates PrevURL/NextURL on a Pagination using the given
// URL-building function.
func setPageURLs(pag *Pagination, urlFunc func(int) string) {
	if pag.HasPrev {
		pag.PrevURL = urlFunc(pag.PrevPage)
	}
	if pag.HasNext {
		pag.NextURL = urlFunc(pag.NextPage)
	}
}

// renderTemplate renders the named template into a buffer, then writes
// the response. If rendering fails the client receives a 500 error
// without any partial content. It applies the router-build state first
// (applyRouterState): the search affordance state (PageData.Search.Enabled)
// when a handler has not set it, and the feed link (PageData.Feed.Enabled),
// which follows the value the router was built with.
func renderTemplate(w http.ResponseWriter, r *http.Request, deps *Deps, name string, data *PageData, statusCode int) {
	deps.applyRouterState(data)
	// A HEAD response carries no body, so the page is not built for it. A
	// template that parses but fails at execution still answers the success
	// status: CheckTemplate cannot see it. The error is already handled inside
	// answerHead: logged and answered with a 500, or — on client cancellation —
	// logged at debug with no response written, as the GET branch does. This
	// route has nothing to record from it.
	if r.Method == http.MethodHead {
		_ = answerHead(w, r, deps, name, statusCode, routeHasDiagram(data))
		return
	}
	engine := deps.Theme
	// The page is buffered, not streamed into w: a failed render must answer
	// 500 without partial content, and the CSP decision below reads the whole
	// page before the header is written. One buffer, one copy of the page.
	var buf bytes.Buffer
	if err := engine.Render(r.Context(), &buf, name, data); err != nil {
		if r.Context().Err() != nil {
			slog.DebugContext(r.Context(), "render aborted: client disconnected", "template", name, "error", err)
			return
		}
		slog.ErrorContext(r.Context(), "template render failed", "template", name, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	// Only a page that shows a Mermaid diagram needs inline styles:
	// mermaid.js writes the diagram's CSS into a <style> element while it draws,
	// in the browser, so the rule text does not exist when the header is sent and
	// its hash cannot be known in advance. A nonce would have to match a value
	// that changes with every response, and BlogFlow sends none. Every other page
	// keeps the strict policy from securityHeadersMiddleware. showsDiagram
	// decides from the posts, not from markup in the page.
	if showsDiagram(buf.Bytes(), data) {
		w.Header().Set("Content-Security-Policy", deps.inlineCSP)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = buf.WriteTo(w)
}

// showsDiagram reports whether the response shows a Mermaid diagram of a post or
// page. The route's post or page counts by its body. A listed post counts if the
// template printed its body.
func showsDiagram(page []byte, data *PageData) bool {
	if routeHasDiagram(data) {
		return true
	}
	for _, p := range data.Posts {
		// A body longer than the page was not printed. This test comes first because
		// the other two read, and the last one copies, the whole body.
		if len(p.Content) <= len(page) && p.HasMermaid() && bytes.Contains(page, []byte(p.Content)) {
			return true
		}
	}
	return false
}

// routeHasDiagram reports whether the route's own post or page holds a Mermaid
// diagram. It reads the post bodies, not the finished page, so a HEAD request
// can decide the policy without building one. HasMermaid on a large post costs
// up to ~75 ms of CPU per call; GET pays it too, and it is not memory.
func routeHasDiagram(data *PageData) bool {
	for _, p := range []*content.Post{data.Post, data.Page} {
		if p != nil && p.HasMermaid() {
			return true
		}
	}
	return false
}

// answerHead answers a HEAD request with the status and headers a GET of the
// same route sends, without building the page: a HEAD response carries no
// body, so the memory a GET spends on the page is not spent. It checks the
// template first, so a missing or unparseable page template answers 500
// exactly as GET does. A template that parses but fails at execution still
// answers the success status: that failure is only known while building the
// page (the residual CheckTemplate documents).
//
// inlineStyle widens the policy only when the caller has already decided the
// route's own post or page shows a Mermaid diagram (routeHasDiagram). A list
// route's diagram check reads the finished page, so HEAD on a list keeps the
// strict policy: a response with no body enforces no policy, and a HEAD
// answer is never wider than the GET's. renderSearch passes false: the search
// page never widens.
//
// The template-check error is returned after it is logged and the 500 is
// written — the shape renderSearch's GET branch returns — so a caller that
// records metrics from the render result classifies a failed HEAD the same
// way as a failed GET. On client cancellation it is returned after a debug
// log with no response written, as the GET branch does.
func answerHead(w http.ResponseWriter, r *http.Request, deps *Deps, name string, statusCode int, inlineStyle bool) error {
	if err := deps.Theme.CheckTemplate(r.Context(), name); err != nil {
		if r.Context().Err() != nil {
			slog.DebugContext(r.Context(), "render aborted: client disconnected", "template", name, "error", err)
			return err
		}
		slog.ErrorContext(r.Context(), "template render failed", "template", name, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return err
	}
	if inlineStyle {
		w.Header().Set("Content-Security-Policy", deps.inlineCSP)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(statusCode)
	return nil
}

// queryInt reads an integer query parameter with a default value.
func queryInt(r *http.Request, key string, defaultVal int) int {
	s := r.URL.Query().Get(key)
	if s == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return defaultVal
	}
	return v
}
