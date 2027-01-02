package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/khaines/blogflow/internal/search"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// maxSearchPage bounds the parsed page number so that computing the offset
// (page-1)*limit cannot overflow int for any parseable input.
const maxSearchPage = 1_000_000

// maxQueryBytesPerRune bounds how many bytes of input one rune of the normalized
// query can cost, so the handler can refuse an over-long query before it
// normalizes it.
//
// A rune's full canonical decomposition has at most 4 code points, and every
// input code point contributes at least one. NFC does not change the canonical
// decomposition, so the input has at most 4 code points for each rune of the
// normalized result. A code point takes at most 4 bytes in UTF-8, which makes 16
// bytes of input per rune: a query longer than 16 × max_query_length bytes
// cannot meet the rune limit, whatever it normalizes to. A test checks the "at
// most 4 code points" premise against the golang.org/x/text tables this build
// uses.
const maxQueryBytesPerRune = 16

// normalizeQuery is the only producer of the normalized query. It refuses a
// query that is too long in bytes before normalizing it - the expensive part -
// and then enforces the rune limit on the result. Both refusals are the same
// answer to the visitor: the query is too long.
//
// The caller passes the trimmed query, so the byte limit applies to what is
// actually searched.
func normalizeQuery(q string, maxRunes int) (normalized string, ok bool) {
	if len(q) > maxQueryBytesPerRune*maxRunes {
		return "", false // never normalized
	}
	normalized = search.NormalizeQuery(q)
	return normalized, search.RuneLen(normalized) <= maxRunes
}

// SearchHandler returns the handler for GET /search. It is registered only when
// search.enabled was true at router build time; when search is disabled the
// route is not registered and requests fall through to normal 404 handling.
// Go's ServeMux serves HEAD via the GET handler and returns 405 with an
// Allow: GET header for other methods automatically.
//
// The handler owns validation of query rune length and page parameters; the
// search index owns validation of index availability and query term count.
// Response statuses follow the design's API surface:
//
//	200 landing form (empty/whitespace query), inline validation (below min),
//	    results, no-results, and page-overflow pages
//	400 query over max length or over max terms
//	503 route registered but this generation's search index is nil
//	500 template render failure
//
// The query is trimmed once, at the top. From there on only the trimmed value
// is read: for the limits, the search itself, the echoed query, the page title
// and the pagination links. Nothing the handler shows or links to can therefore
// grow with whitespace the client sent, and a whitespace-only query is an empty
// form.
func SearchHandler(deps *Deps) http.HandlerFunc {
	tracer := otel.Tracer("github.com/khaines/blogflow/search")
	return func(w http.ResponseWriter, r *http.Request) {
		// Every answer may show what the visitor searched for, so no browser,
		// proxy or CDN may store any of them. private stands next to no-store
		// because some CDNs do not honour no-store. Set first, so that no
		// return path misses it; http.Error keeps it.
		w.Header().Set("Cache-Control", "private, no-store")
		start := time.Now()
		// Per design §7.3: create a search.Query span. The raw query string is
		// deliberately not attached as an attribute (§5.3). search.duration_ms is
		// set at the end so it is recorded on every return path.
		ctx, span := tracer.Start(r.Context(), "search.Query")
		defer func() {
			span.SetAttributes(attribute.Int64("search.duration_ms", time.Since(start).Milliseconds()))
			span.End()
		}()

		cfg := deps.LoadConfig()
		sc := cfg.Search

		// Trim once, here. After this line nothing reads the value the client
		// sent, only query.
		query := strings.TrimSpace(r.URL.Query().Get("q"))

		data := &SearchData{
			Enabled: true,
			Query:   query,
			Page:    1,
		}
		span.SetAttributes(attribute.Bool("search.enabled", true))

		// Empty or whitespace-only query: render the landing form (200) with an
		// empty input. This is normal navigation rather than a search, so it is
		// not counted in the search query metric.
		if query == "" {
			data.Query = ""
			span.SetAttributes(attribute.Bool("search.landing", true))
			_ = deps.renderSearch(w, r, data, http.StatusOK)
			return
		}

		// Over max length, in bytes or after normalization: reject before
		// tokenizing (400) and echo only a bounded prefix of the query.
		normalized, ok := normalizeQuery(query, sc.MaxQueryLength)
		if !ok {
			setQueryTooLong(data)
			deps.finishSearch(w, r, span, data, http.StatusBadRequest, search.StatusInvalid, start)
			return
		}

		// Below min length: inline accessible validation message (200); do not
		// scan the index.
		queryLen := search.RuneLen(normalized)
		if queryLen < sc.MinQueryLength {
			data.Error = "Please enter at least " + strconv.Itoa(sc.MinQueryLength) + " characters to search."
			deps.finishSearch(w, r, span, data, http.StatusOK, search.StatusInvalid, start)
			return
		}

		// Page parameter: invalid or below 1 clamps to page 1; huge values clamp
		// to maxSearchPage so the offset cannot overflow. Pages beyond the last
		// are not pre-clamped so pagination can expose the true last page.
		page := parseSearchPage(r)
		limit := sc.MaxResults
		if limit < 1 {
			limit = 20
		}
		// Count terms only for queries that passed length validation, so an
		// over-long query is never tokenized (item: no work before validation).
		span.SetAttributes(
			attribute.Int("search.page", page),
			attribute.Int("search.limit", limit),
			attribute.Int("search.query_terms_count", search.CountQueryTerms(normalized)),
		)

		snap := deps.LoadSnapshot()
		var si *search.SearchIndex
		if snap != nil {
			si = snap.Search
		}

		// Route registered but this generation's search index is nil: 503.
		if si == nil {
			logSearchUnavailable(ctx, snapshotGeneration(snap))
			data.Error = "Search is temporarily unavailable. Please try again shortly."
			span.SetStatus(codes.Error, "search index unavailable")
			deps.finishSearch(w, r, span, data, http.StatusServiceUnavailable, search.StatusError, start)
			return
		}
		span.SetAttributes(attribute.Int("search.index_docs", si.DocCount()))

		resp, err := si.Search(ctx, snap.Content, query, search.SearchOptions{
			Limit:  limit,
			Offset: (page - 1) * limit,
		})
		if err != nil {
			switch {
			case errors.Is(err, search.ErrQueryTooComplex):
				data.Error = "Search query is too complex. Please use fewer distinct words."
				deps.finishSearch(w, r, span, data, http.StatusBadRequest, search.StatusInvalid, start)
			case errors.Is(err, search.ErrIndexUnavailable):
				logSearchUnavailable(ctx, snap.Generation)
				data.Error = "Search is temporarily unavailable. Please try again shortly."
				span.SetStatus(codes.Error, err.Error())
				deps.finishSearch(w, r, span, data, http.StatusServiceUnavailable, search.StatusError, start)
			default:
				slog.ErrorContext(r.Context(), "search failed", "error", err)
				span.SetStatus(codes.Error, err.Error())
				search.RecordQuery(search.StatusError, time.Since(start))
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
			return
		}

		populateSearchResults(data, resp)
		span.SetAttributes(
			attribute.Int("search.results_count", resp.Total),
			attribute.Bool("search.zero_results", resp.Total == 0),
		)
		// Record the result-count distribution only when the response actually
		// renders successfully, so it stays consistent with queries_total{ok}.
		if deps.finishSearch(w, r, span, data, http.StatusOK, search.StatusOK, start) {
			search.RecordResults(resp.Total)
		}
	}
}

// maxEchoedQueryRunes bounds how much of a rejected, over-length query is
// echoed back into the validation page. Without it a single multi-megabyte
// ?q= value would still be HTML-escaped and rendered on every rejected
// request, which is the per-request work this validation exists to avoid.
const maxEchoedQueryRunes = 64

// setQueryTooLong marks the template data for an over-length query validation
// failure, echoing only a bounded prefix of the query. Nothing about the query
// is attached to the span: a refusal is counted in
// blogflow_search_queries_total{status="invalid"} like the other invalid
// queries, and the span carries no attribute of its own.
func setQueryTooLong(data *SearchData) {
	data.Error = "Search query is too long. Please shorten it and try again."
	data.Query = truncateQueryEcho(data.Query)
}

// truncateQueryEcho returns at most maxEchoedQueryRunes runes of q, marked with
// an ellipsis when shortened.
func truncateQueryEcho(q string) string {
	n := 0
	for i := range q {
		if n == maxEchoedQueryRunes {
			return q[:i] + "…"
		}
		n++
	}
	return q
}

// finishSearch renders the search page and records the query metric based on
// the actual outcome. If the render fails (500 already written), the request is
// recorded as an error regardless of the intended logical status, so a template
// failure is never counted as a successful search. It returns true when the
// render succeeded so callers can record success-only metrics consistently.
func (d *Deps) finishSearch(w http.ResponseWriter, r *http.Request, span trace.Span, data *SearchData, httpStatus int, logicalStatus string, start time.Time) bool {
	if err := d.renderSearch(w, r, data, httpStatus); err != nil {
		span.SetStatus(codes.Error, "search render failed")
		search.RecordQuery(search.StatusError, time.Since(start))
		return false
	}
	search.RecordQuery(logicalStatus, time.Since(start))
	return true
}

// renderSearch renders the search page with the given SearchData and status.
// It returns any render error after having written a 500 response, so callers
// can record accurate metrics.
//
// The search page deliberately keeps the strict policy from the middleware and
// never gets the Mermaid widening that renderTemplate applies. It is the one
// page that renders text a visitor typed, so widening its style-src would turn
// any escaping bug into a CSS-injection channel on the page most exposed to one.
// The consequence is that a diagram in a search snippet does not render; search
// snippets are plain text, so nothing reaches a browser as mermaid markup today.
//
// SearchHandler sets Cache-Control once, before anything else, so that every
// answer it writes carries it.
func (d *Deps) renderSearch(w http.ResponseWriter, r *http.Request, data *SearchData, status int) error {
	cfg := d.LoadConfig()
	pd := &PageData{
		Site:   cfg.Site,
		Feed:   cfg.Feed,
		Title:  searchTitle(data.Query),
		Search: data,
	}
	// The feed link follows the router-build value, as on every other page
	// (applyRouterState); feed.type and feed.items keep following the config.
	d.applyRouterState(pd)
	// A HEAD response carries no body, so the page is not built for it. A
	// template that parses but fails at execution still answers the success
	// status: CheckTemplate cannot see it. The search page never widens its
	// policy, so no CSP is set here: the strict one from the middleware stands.
	// The check error is returned like the GET branch's render error, so
	// finishSearch records a failed HEAD the same way it records a failed GET.
	if r.Method == http.MethodHead {
		return answerHead(w, r, d, "templates/search.html", status, false)
	}
	// The page is buffered, not streamed into w: a failed render must answer
	// 500 without partial content. One buffer, one copy of the page.
	var buf bytes.Buffer
	if err := d.Theme.Render(r.Context(), &buf, "templates/search.html", pd); err != nil {
		if r.Context().Err() != nil {
			slog.DebugContext(r.Context(), "search render aborted: client disconnected", "error", err)
			return err
		}
		slog.ErrorContext(r.Context(), "template render failed", "template", "templates/search.html", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
	return nil
}

// logSearchUnavailable emits the ERROR log required by design §7.1/§2.5 when
// the search route is registered but the index is unavailable (503).
func logSearchUnavailable(ctx context.Context, generation uint64) {
	slog.ErrorContext(ctx, "search index unavailable", "generation", generation)
}

// snapshotGeneration returns the snapshot's generation, or 0 when nil.
func snapshotGeneration(snap *SiteSnapshot) uint64 {
	if snap == nil {
		return 0
	}
	return snap.Generation
}

// populateSearchResults copies a SearchResponse into template data and computes
// pagination URLs.
func populateSearchResults(data *SearchData, resp search.SearchResponse) {
	data.Executed = true
	data.Results = resp.Results
	data.Total = resp.Total
	data.Page = resp.Page
	data.TotalPages = resp.TotalPages
	data.Truncated = resp.Truncated
	data.HasPrev = resp.Page > 1
	data.HasNext = resp.Page < resp.TotalPages
	if data.HasPrev {
		// On a page beyond the last, target the true last page so the previous
		// link returns readers to real results instead of another empty page.
		prev := resp.Page - 1
		if prev > resp.TotalPages {
			prev = resp.TotalPages
		}
		data.PrevURL = searchPageURL(resp.Query, prev)
	}
	if data.HasNext {
		data.NextURL = searchPageURL(resp.Query, resp.Page+1)
	}
}

// searchTitle returns the page title for a search request.
func searchTitle(query string) string {
	if query == "" {
		return "Search"
	}
	return "Search results for \"" + query + "\""
}

// parseSearchPage reads the ?page= parameter, clamping invalid or below-1 values
// to 1 and very large values to maxSearchPage (to prevent offset overflow).
// Values beyond the last page are intentionally not clamped to the last page.
func parseSearchPage(r *http.Request) int {
	p := r.URL.Query().Get("page")
	if p == "" {
		return 1
	}
	v, err := strconv.Atoi(p)
	if err != nil || v < 1 {
		return 1
	}
	if v > maxSearchPage {
		return maxSearchPage
	}
	return v
}

// searchPageURL builds a canonical /search URL for a page, preserving the query.
func searchPageURL(query string, page int) string {
	u := "/search?q=" + url.QueryEscape(query)
	if page > 1 {
		u += "&page=" + strconv.Itoa(page)
	}
	return u
}
