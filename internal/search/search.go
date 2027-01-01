package search

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/urlpath"
	"golang.org/x/text/unicode/norm"
)

// Typed errors returned by Search. The handler maps these to HTTP status codes.
var (
	// ErrIndexUnavailable indicates the route is registered but this
	// generation's search index is nil (build failed). Handler returns 503.
	ErrIndexUnavailable = errors.New("search index unavailable")
	// ErrQueryTooComplex indicates the query has more unique normalized terms
	// than max_query_terms. Handler returns 400.
	ErrQueryTooComplex = errors.New("search query too complex")
)

// Searcher executes a query against a same-generation content index and returns
// a ranked page of results. It exists so the concrete SearchIndex can be
// swapped for an alternative implementation (e.g. a future Bleve-backed index)
// behind a stable boundary, per design §2.5.
//
// Note: the design sketches Search(ctx, *SiteSnapshot, ...); the concrete
// signature takes the same-generation *content.Index directly to avoid an
// import cycle between this package and the handlers package that owns
// SiteSnapshot. The handler always passes snapshot.Content from the same
// atomic snapshot as the SearchIndex, preserving the same-generation guarantee.
type Searcher interface {
	Search(ctx context.Context, src *content.Index, query string, opts SearchOptions) (SearchResponse, error)
}

// Compile-time assertion that *SearchIndex satisfies Searcher.
var _ Searcher = (*SearchIndex)(nil)

// scoreQuantum is the rounding granularity applied to scores before sorting so
// that ranking is reproducible and float noise does not affect tie-breaks.
const scoreQuantum = 1e6

// SearchOptions controls pagination for a query.
type SearchOptions struct { //nolint:revive // name matches the full-text-search design doc; Search prefix is intentional
	Limit  int // per-page window; defaults to cfg.MaxResults when <= 0
	Offset int // (page-1) * Limit
}

// SearchResult is a single ranked hit rendered by the search template. Every
// string field is plain text escaped by html/template; none is template.HTML.
type SearchResult struct { //nolint:revive // name matches the full-text-search design doc; Search prefix is intentional
	Title   string
	Slug    string
	URL     string
	Date    time.Time
	Excerpt string
	Score   float64 // ordering/metadata; not shown by the default result body
	Tags    []string
}

// SearchResponse is the full result of a query for one page.
type SearchResponse struct { //nolint:revive // name matches the full-text-search design doc; Search prefix is intentional
	Query      string
	Results    []SearchResult
	Total      int
	Page       int
	TotalPages int
	Duration   time.Duration
	Truncated  bool
}

// scored is an intermediate (document, quantized score) pair used for ranking.
type scored struct {
	docID     uint32
	quantized float64
}

// Search executes query against the index and returns the requested page of
// ranked results. src is the same-generation content index used only to
// re-derive excerpts for the current page; passing a different generation
// would break the same-generation excerpt guarantee and must not happen.
//
// Search validates only what the index owns: index availability and query term
// count. Query rune-length and page bounds are validated by the handler.
func (si *SearchIndex) Search(ctx context.Context, src *content.Index, query string, opts SearchOptions) (SearchResponse, error) {
	start := time.Now()
	if si == nil {
		return SearchResponse{}, ErrIndexUnavailable
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = si.cfg.MaxResults
	}
	if limit <= 0 {
		limit = 20
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	typed, terms := queryTerms(query)
	if len(typed) > si.cfg.MaxQueryTerms {
		// The cap counts the query's typed normalized runs BEFORE CJK bigram
		// expansion (decision D4): expansion is bounded by max_query_length and
		// must not turn a legitimate CJK query into a 400.
		return SearchResponse{}, ErrQueryTooComplex
	}

	resp := SearchResponse{
		Query:     query,
		Truncated: si.truncated,
		Duration:  0,
	}

	// Only the documents up to the end of the requested page need to be in
	// ranked order. Compute the window size defensively so offset+limit cannot
	// overflow; a non-positive or oversized window falls back to a full sort.
	window := offset + limit
	if window < offset {
		window = 0
	}

	ranked, total := si.rank(terms, window)
	resp.Total = total
	resp.TotalPages = totalPages(resp.Total, limit)
	resp.Page = offset/limit + 1

	if offset < resp.Total {
		end := offset + limit
		if end > resp.Total {
			end = resp.Total
		}
		if end > len(ranked) {
			end = len(ranked)
		}
		termSet := toSet(terms)
		page := ranked[offset:end]
		resp.Results = make([]SearchResult, 0, len(page))
		for _, s := range page {
			doc := si.docs[s.docID]
			resp.Results = append(resp.Results, si.buildResult(doc, s.quantized, src, termSet))
		}
	}

	resp.Duration = time.Since(start)
	return resp, nil
}

// rank scores all documents matching any query term and returns the best
// `window` of them (or all of them when window <= 0 or window >= the number of
// matches) in ranked order: quantized score descending, then Date descending,
// then Slug ascending. It also returns the total number of matches so paging
// metadata stays exact.
//
// Selection is partial: a bounded heap keeps only the best `window` candidates,
// so a query that matches every document no longer sorts the whole corpus. Only
// the window that can actually be paged through is ordered. When the window
// covers every match the ordering is identical to a full sort.
func (si *SearchIndex) rank(terms []string, window int) ([]scored, int) {
	if len(terms) == 0 {
		return nil, 0
	}
	n := len(si.docs)
	scores := make(map[uint32]float64)

	// Accumulate contributions in sorted term order for reproducibility.
	for _, t := range terms {
		postings := si.postings[t]
		if len(postings) == 0 {
			continue
		}
		idf := si.idf(n, si.docFreq[t])
		for _, p := range postings {
			scores[p.DocID] += idf * fieldWeight(p.Field) * float64(p.TF)
		}
	}

	total := len(scores)
	if total == 0 {
		return nil, 0
	}

	// Full-sort path: everything that matched fits in the paging window.
	if window <= 0 || window >= total {
		ranked := make([]scored, 0, total)
		for id, sc := range scores {
			ranked = append(ranked, scored{docID: id, quantized: quantize(sc)})
		}
		si.sortRanked(ranked)
		return ranked, total
	}

	// Partial-selection path: keep the best `window` in a heap whose root is
	// the worst kept candidate, so a better candidate displaces it in O(log k).
	heap := make(worstFirstHeap, 0, window)
	for id, sc := range scores {
		cand := scored{docID: id, quantized: quantize(sc)}
		if len(heap) < window {
			heap = append(heap, cand)
			if len(heap) == window {
				heapify(heap, si)
			}
			continue
		}
		if si.betterThan(cand, heap[0]) {
			heap[0] = cand
			siftDown(heap, 0, si)
		}
	}

	ranked := heap
	si.sortRanked(ranked)
	return ranked, total
}

// sortRanked orders ranked in place, best first.
func (si *SearchIndex) sortRanked(ranked []scored) {
	sort.Slice(ranked, func(i, j int) bool {
		return si.betterThan(ranked[i], ranked[j])
	})
}

// betterThan reports whether a ranks ahead of b: higher quantized score, then
// more recent date, then lexicographically smaller slug (slugs are unique, so
// this is a total order and the ranking is reproducible).
func (si *SearchIndex) betterThan(a, b scored) bool {
	if a.quantized != b.quantized {
		return a.quantized > b.quantized
	}
	da, db := si.docs[a.docID].Date, si.docs[b.docID].Date
	if !da.Equal(db) {
		return da.After(db)
	}
	return si.docs[a.docID].Slug < si.docs[b.docID].Slug
}

// worstFirstHeap is a bounded max-heap on "worstness": element 0 is the worst
// kept candidate, which is the one a better candidate replaces.
type worstFirstHeap []scored

func heapify(h worstFirstHeap, si *SearchIndex) {
	for i := len(h)/2 - 1; i >= 0; i-- {
		siftDown(h, i, si)
	}
}

func siftDown(h worstFirstHeap, root int, si *SearchIndex) {
	n := len(h)
	for {
		worst := root
		left := 2*root + 1
		right := left + 1
		// "Worse" means the smaller candidate by the ranking order.
		if left < n && si.betterThan(h[worst], h[left]) {
			worst = left
		}
		if right < n && si.betterThan(h[worst], h[right]) {
			worst = right
		}
		if worst == root {
			return
		}
		h[root], h[worst] = h[worst], h[root]
		root = worst
	}
}

// idf computes the inverse document frequency for a term:
//
//	idf(t) = ln(1 + (N+1)/(df+1))
func (si *SearchIndex) idf(n, df int) float64 {
	return math.Log(1 + float64(n+1)/float64(df+1))
}

// buildResult assembles a SearchResult, re-deriving the excerpt from the
// same-generation content index.
func (si *SearchIndex) buildResult(doc SearchDoc, score float64, src *content.Index, termSet map[string]struct{}) SearchResult {
	var excerpt string
	if src != nil {
		if post, ok := src.BySlug[doc.Slug]; ok && post != nil {
			excerpt = makeExcerpt(post.PlainText(), termSet, si.cfg.ExcerptLength)
		}
	}
	tags := make([]string, len(doc.Tags))
	copy(tags, doc.Tags)
	return SearchResult{
		Title:   doc.Title,
		Slug:    doc.Slug,
		URL:     urlpath.Post(doc.Slug),
		Date:    doc.Date,
		Excerpt: excerpt,
		Score:   score,
		Tags:    tags,
	}
}

// makeExcerpt returns a plain-text excerpt of up to length runes, centered on
// the first query-term match. When no term matches, the leading runes are used.
// The result is NFC-normalized and whitespace-collapsed, with ellipses marking
// truncation. It never contains HTML markup.
//
// The window is found by stepping runes outwards from the match, never by
// converting the body to []rune and never by counting its runes first. After the
// NFC and whitespace checks, which read the whole body, finding the window costs
// the scan up to the match plus at most three window-lengths. The body is never
// copied to a []rune. Text that is not NFC or needs whitespace folding is copied
// once or more, and ToLower allocates for each word with a capital letter. The
// window is written rune by rune, so a body that is not valid UTF-8 comes out
// with U+FFFD in place of each bad byte, exactly as a []rune conversion would
// produce.
func makeExcerpt(plain string, termSet map[string]struct{}, length int) string {
	if length <= 0 {
		return ""
	}
	// Skip normalization and whitespace collapse when they would change nothing.
	// Rendered post text normally ends in a newline, so it is usually collapsed.
	display := plain
	if !norm.NFC.IsNormalString(display) {
		display = norm.NFC.String(display)
	}
	display = collapseWhitespace(display)
	if display == "" {
		return ""
	}

	start := 0
	if match := firstMatchByte(display, termSet); match > 0 {
		start = backRunes(display, match, length/2)
	}
	end, have := forwardRunes(display, start, length)
	if have < length {
		// The body ends inside the window: slide the window back so the excerpt
		// shows the last length runes instead of a short tail at the end.
		start = backRunes(display, start, length-have)
		end, _ = forwardRunes(display, start, length)
	}

	var b strings.Builder
	b.Grow(end - start + 2*len("…"))
	if start > 0 {
		b.WriteString("…")
	}
	for _, r := range display[start:end] {
		b.WriteRune(r)
	}
	if end < len(display) {
		b.WriteString("…")
	}
	return b.String()
}

// firstMatchByte returns the byte offset at which the first match begins, or
// -1 if none. Two matching rules run in one left-to-right pass, mirroring the
// index's term semantics: a term matches as a whole token run (case-insensitive,
// compared after ToLower, which is needed only for scripts with case), and a
// CJK-class term of at least two runes additionally matches as a two-rune window
// inside a run (issue #483). The window match is deferred to the end of the
// token run that holds it, so a whole-run term and a bigram of the same run
// resolve to the earlier (whole-run) offset, and the earliest match across runs
// keeps its ordering. The window comparison uses the original bytes of display
// directly - inside a CJK segment every rune is case-invariant and display is
// already NFC - with one map lookup per adjacent pair, never a per-term
// substring search, and never on a lowercased copy whose byte length could
// differ from the original. The returned offset is always a rune boundary of s.
// It never copies any part of the body except the whole-run token it
// lower-cases to compare.
func firstMatchByte(s string, termSet map[string]struct{}) int {
	if len(termSet) == 0 {
		return -1
	}
	runStart := -1
	prevRune := rune(-1)
	prevStart := -1
	windowMatch := -1 // first two-rune window match seen in the current run
	for i, r := range s {
		if isTokenRune(r) {
			// Two-rune CJK window starting at prevStart, when prev and r are
			// adjacent CJK runes of the same run.
			if windowMatch < 0 && isCJKRune(r) && isCJKRune(prevRune) && prevStart >= 0 {
				if _, ok := termSet[s[prevStart:i+utf8.RuneLen(r)]]; ok {
					windowMatch = prevStart
				}
			}
			if runStart < 0 {
				runStart = i
			}
		} else if runStart >= 0 {
			if at, ok := resolveRunMatch(runStart, s[runStart:i], termSet, windowMatch); ok {
				return at
			}
			runStart = -1
			windowMatch = -1
		}
		prevRune = r
		prevStart = i
	}
	if runStart >= 0 {
		if at, ok := resolveRunMatch(runStart, s[runStart:], termSet, windowMatch); ok {
			return at
		}
	}
	return -1
}

// resolveRunMatch resolves one token run's match at its end: the whole-run term
// wins when it matches (its offset is never after the window's, so it is the
// smaller of the two), else the first window match seen in the run, else no
// match.
func resolveRunMatch(runStart int, run string, termSet map[string]struct{}, windowMatch int) (int, bool) {
	if _, ok := termSet[strings.ToLower(run)]; ok {
		return runStart, true
	}
	if windowMatch >= 0 {
		return windowMatch, true
	}
	return 0, false
}

// backRunes returns the byte offset n runes before at, clamped to the start of
// the string.
func backRunes(s string, at, n int) int {
	if at <= 0 {
		return 0
	}
	if n <= 0 {
		return at
	}
	i := at
	for n > 0 && i > 0 {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
		n--
	}
	return i
}

// forwardRunes advances up to n runes from at and returns the byte offset it
// reached and the number of runes it could advance (fewer than n when the string
// ends first).
func forwardRunes(s string, at, n int) (offset, advanced int) {
	i := at
	for advanced < n && i < len(s) {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
		advanced++
	}
	return i, advanced
}

// collapseWhitespace replaces runs of Unicode whitespace with single spaces and
// trims the ends. It returns s unchanged when no folding is needed.
func collapseWhitespace(s string) string {
	if !needsWhitespaceFolding(s) {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

// needsWhitespaceFolding reports whether collapseWhitespace would change s:
// leading or trailing whitespace, repeated spaces, or any non-space whitespace
// character.
func needsWhitespaceFolding(s string) bool {
	inSpace := false
	for i, r := range s {
		if !unicode.IsSpace(r) {
			inSpace = false
			continue
		}
		if i == 0 || inSpace || r != ' ' {
			return true
		}
		inSpace = true
	}
	return inSpace
}

// quantize rounds a score to the fixed ranking granularity.
func quantize(score float64) float64 {
	return math.Round(score*scoreQuantum) / scoreQuantum
}

// totalPages returns the number of pages for total results at the given limit,
// never less than 1.
func totalPages(total, limit int) int {
	if limit <= 0 {
		return 1
	}
	pages := (total + limit - 1) / limit
	if pages < 1 {
		return 1
	}
	return pages
}

// toSet builds a set from a term slice.
func toSet(terms []string) map[string]struct{} {
	set := make(map[string]struct{}, len(terms))
	for _, t := range terms {
		set[t] = struct{}{}
	}
	return set
}
