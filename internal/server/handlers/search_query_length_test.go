package handlers_test

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
	"golang.org/x/text/unicode/norm"
)

// TestSearchHandler_HugeQueryDoesNotAllocateTheHandler is the same property
// through the real handler: a 1 MiB ?q= must cost less than 512 KiB in total,
// with the whole request and the rendered page included.
func TestSearchHandler_HugeQueryDoesNotAllocateTheHandler(t *testing.T) {
	// No t.Parallel(): TotalAlloc is process-wide.
	deps := searchDeps(t, true, sampleCorpus()...)
	target := "/search?q=" + strings.Repeat("A", 1<<20)

	// Warm up: the first request builds whatever the package caches.
	_ = doSearch(t, deps, target)

	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	handlers.SearchHandler(deps)(rec, req)
	runtime.ReadMemStats(&after)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 512*1024 {
		t.Fatalf("a 1 MiB query allocated %d bytes through the handler, want under 512 KiB", allocated)
	}
}

// TestCanonicalDecompositionsHaveAtMostFourCodePoints guards the premise of the
// byte bound: NFC builds one rune from at most 4 code points, so 16 bytes of
// input per rune is enough. An x/text upgrade that changed this would silently
// make the bound refuse queries the rune limit accepts.
func TestCanonicalDecompositionsHaveAtMostFourCodePoints(t *testing.T) {
	t.Parallel()

	for r := rune(0); r <= 0x10FFFF; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		s := string(r)
		nfd := norm.NFD.String(s)
		if n := len([]rune(nfd)); n > 4 {
			t.Fatalf("U+%04X decomposes into %d code points (%U), more than the 4 the byte bound assumes", r, n, []rune(nfd))
		}
	}
}

// runeOracle is the accept/reject decision of the rune limit alone: trim, NFC,
// lower-case, count runes. It is written out here so the parity test does not
// ask the code under test what the answer should be.
func runeOracle(query string, maxRunes int) (normalized string, accepted bool) {
	normalized = strings.ToLower(norm.NFC.String(strings.TrimSpace(query)))
	return normalized, len([]rune(normalized)) <= maxRunes
}

// TestSearchHandler_AcceptSetMatchesTheRuneLimit sweeps query shapes against the
// rune-only oracle at four configured limits. Every query the rune limit accepts
// must be accepted by the handler: the byte bound may only refuse what the rune
// limit would refuse anyway.
func TestSearchHandler_AcceptSetMatchesTheRuneLimit(t *testing.T) {
	shapes := []struct {
		name  string
		query string
	}{
		{"ascii short", "go"},
		{"ascii at 8", strings.Repeat("a", 8)},
		{"ascii at 16", strings.Repeat("a", 16)},
		{"ascii at 128", strings.Repeat("a", 128)},
		{"ascii over 128", strings.Repeat("a", 129)},
		{"padded 600 spaces", "search" + strings.Repeat(" ", 600)},
		{"lead and trail padding", strings.Repeat(" ", 300) + "search" + strings.Repeat(" ", 300)},
		{"whitespace only 1000", strings.Repeat(" ", 1000)},
		{"decomposed hangul x128", strings.Repeat("\u1100\u1161\u11a8", 128)},
		{"angstrom sign x128", strings.Repeat("\u212b", 128)},
		{"emoji x128", strings.Repeat("😀", 128)},
		{"cjk x128", strings.Repeat("漢", 128)},
		{"combining marks", "e" + strings.Repeat("\u0301", 200)},
		{"combining only", strings.Repeat("\u0301", 500)},
		{"tab and newline", "go\tlang\r\nsearch"},
	}
	for _, limit := range []int{8, 16, 128, 1024} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			deps := searchDeps(t, true, sampleCorpus()...)
			// The handler reads max_query_length from the published config.
			cfg := deps.LoadConfig()
			cfg.Search.MaxQueryLength = limit
			deps.SetConfig(cfg)

			for _, shape := range shapes {
				_, oracleAccepted := runeOracle(shape.query, limit)
				rec := doSearch(t, deps, "/search?q="+url.QueryEscape(shape.query))
				handlerAccepted := rec.Code == http.StatusOK || rec.Code == http.StatusServiceUnavailable
				if oracleAccepted != handlerAccepted {
					t.Errorf("%s (%d bytes): the rune limit %s it, the handler %s it (status %d)",
						shape.name, len(shape.query),
						map[bool]string{true: "accepts", false: "refuses"}[oracleAccepted],
						map[bool]string{true: "accepts", false: "refuses"}[handlerAccepted],
						rec.Code)
				}
			}
		})
	}
}

// TestSearchHandler_LongComposedQueriesAreAccepted pins long inputs that
// normalize inside the rune limit, so they must be served, as on 55b1255:
// three-code-point groups, decomposed Hangul, U+212B and padding.
func TestSearchHandler_LongComposedQueriesAreAccepted(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)
	cases := []struct {
		name  string
		query string
	}{
		// 100 × (U+1611E U+1611E U+1611F) = 1,200 bytes.
		{"three-code-point groups", strings.Repeat("\U0001611E\U0001611E\U0001611F", 100)},
		{"decomposed hangul", strings.Repeat("\u1100\u1161\u11a8", 128)},
		{"angstrom sign", strings.Repeat("\u212b", 128)},
		{"padded ascii", "search" + strings.Repeat(" ", 600)},
	}
	for _, tc := range cases {
		_, oracleAccepted := runeOracle(tc.query, 128)
		if !oracleAccepted {
			t.Fatalf("%s: the fixture is not inside the rune limit (%d normalized runes), so it cannot prove anything",
				tc.name, len([]rune(strings.ToLower(norm.NFC.String(strings.TrimSpace(tc.query))))))
		}
		rec := doSearch(t, deps, "/search?q="+url.QueryEscape(tc.query))
		if rec.Code != http.StatusOK {
			t.Errorf("%s (%d bytes) = %d, want 200: the rune limit accepts it", tc.name, len(tc.query), rec.Code)
		}
	}
}

// paddingCorpus is three posts that all match "common", so a page with a small
// max_results has both a next and a previous link: those links carry the query,
// and they are the part of the page the trimming must reach.
func paddingCorpus() []*content.Post {
	return []*content.Post{
		mkSearchPost("one", "One", nil, 3, "<p>A common body one.</p>"),
		mkSearchPost("two", "Two", nil, 2, "<p>A common body two.</p>"),
		mkSearchPost("three", "Three", nil, 1, "<p>A common body three.</p>"),
	}
}

// uniqueTerms returns n distinct terms separated by spaces: inside
// max_query_length at n=34 and over max_query_terms (32).
func uniqueTerms(n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "w%d ", i)
	}
	return strings.TrimSpace(sb.String())
}

// paddingCases are the query shapes whose bodies must not grow with the
// whitespace a client sends. Every branch of the handler is represented: the
// landing form, results with a next and with a previous link, no results, past
// the last page, a too-short query, both length refusals, a term-count refusal
// and an unavailable index.
func paddingCases(t *testing.T) []struct {
	name   string
	target string
	deps   *handlers.Deps
} {
	t.Helper()
	deps := searchDeps(t, true, paddingCorpus()...)
	unavailable := searchDeps(t, false, paddingCorpus()...)
	return []struct {
		name   string
		target string
		deps   *handlers.Deps
	}{
		{"landing", "/search", deps},
		{"empty query", "/search?q=", deps},
		{"results page 1 with a next link", "/search?q=common", deps},
		{"results page 2 with a previous link", "/search?q=common&page=2", deps},
		{"no results", "/search?q=zzzznotfound", deps},
		{"past the last page", "/search?q=common&page=99", deps},
		{"too short", "/search?q=a", deps},
		{"refused for its rune count", "/search?q=" + strings.Repeat("A", 1000), deps},
		{"refused for its byte length", "/search?q=" + strings.Repeat("B", 5000), deps},
		{"too many terms", "/search?q=" + url.QueryEscape(uniqueTerms(34)), deps},
		{"search index unavailable", "/search?q=common", unavailable},
	}
}

// TestSearchHandler_PaddingDoesNotChangeTheBody verifies that trailing spaces do
// not change what the page shows: the query is trimmed once, at the top, and
// nothing below it reads the value the client sent.
func TestSearchHandler_PaddingDoesNotChangeTheBody(t *testing.T) {
	// Padding goes on both sides, and one round mixes the whitespace a client can
	// send: spaces, a tab, a newline and an ideographic space. Trimming only the
	// ASCII space leaves the rest in the echoed query and in the page links.
	paddings := []string{
		strings.Repeat(" ", 600) + "%s" + strings.Repeat(" ", 600),
		strings.Repeat(" ", 100_000) + "%s" + strings.Repeat(" ", 100_000),
		"\t\n\u3000 %s \u3000\n\t",
	}
	for _, tc := range paddingCases(t) {
		want := doSearch(t, tc.deps, tc.target).Body.String()
		for _, padding := range paddings {
			padded, err := url.Parse(tc.target)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			q := padded.Query()
			q.Set("q", strings.ReplaceAll(padding, "%s", q.Get("q")))
			padded.RawQuery = q.Encode()
			rec := doSearch(t, tc.deps, padded.String())
			if rec.Body.String() != want {
				t.Errorf("%s + %q: body differs from the unpadded one (%d bytes against %d), first difference at %d",
					tc.name, padding[:min(len(padding), 20)], rec.Body.Len(), len(want), firstDifference(rec.Body.String(), want))
			}
		}
	}
}

// TestSearchHandler_WhitespaceOnlyIsTheLandingBody verifies that a whitespace-only
// query is the landing page, byte for byte, and not a page that echoes the
// whitespace.
func TestSearchHandler_WhitespaceOnlyIsTheLandingBody(t *testing.T) {
	deps := searchDeps(t, true, paddingCorpus()...)
	landing := doSearch(t, deps, "/search").Body.String()
	for _, spaces := range []int{0, 600, 100_000, 340_000} {
		query := strings.Repeat(" ", spaces)
		rec := doSearch(t, deps, "/search?q="+url.QueryEscape(query))
		if rec.Code != http.StatusOK {
			t.Errorf("%d spaces: status = %d, want 200", spaces, rec.Code)
			continue
		}
		if rec.Body.String() != landing {
			t.Errorf("%d spaces: the body is not the landing page (%d bytes against %d)", spaces, rec.Body.Len(), len(landing))
		}
	}
}

// TestSearchHandler_RefusedBodyIsBounded verifies that a refused query cannot
// make the page large: the echo is 64 runes plus an ellipsis, so a refused body
// may exceed the landing body by at most about 2 KiB, however long the query was.
func TestSearchHandler_RefusedBodyIsBounded(t *testing.T) {
	deps := searchDeps(t, true, paddingCorpus()...)
	landing := doSearch(t, deps, "/search").Body.Len()
	cases := []struct {
		name  string
		query string
	}{
		{"refused for its rune count", strings.Repeat("A", 1000)},
		{"refused for its byte length", "search" + strings.Repeat("B", 5000)},
		{"refused for its byte length, multi-byte", strings.Repeat("é", 3000)},
	}
	for _, tc := range cases {
		rec := doSearch(t, deps, "/search?q="+url.QueryEscape(tc.query))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", tc.name, rec.Code)
		}
		if growth := rec.Body.Len() - landing; growth > 2048 {
			t.Fatalf("%s (%d bytes): the body grew by %d bytes over the landing page, want at most 2048",
				tc.name, len(tc.query), growth)
		}
		if echoed := truncateEchoForTest(tc.query); !strings.Contains(rec.Body.String(), html.EscapeString(echoed)) {
			t.Fatalf("%s: the page does not show the 64-rune echo %q", tc.name, echoed)
		}
	}
}

// truncateEchoForTest writes out the documented echo: the first 64 runes and an
// ellipsis, so the test does not ask the handler what it should have shown.
func truncateEchoForTest(q string) string {
	n := 0
	for i := range q {
		if n == 64 {
			return q[:i] + "…"
		}
		n++
	}
	return q
}

// TestSearchHandler_TooManyTermsEchoesTheWholeTrimmedQuery keeps the second 400
// distinct from the length refusal: a query refused for its number of different
// words is short enough to show in full, and it is the trimmed query that is
// shown.
func TestSearchHandler_TooManyTermsEchoesTheWholeTrimmedQuery(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)
	// 34 unique two-letter terms: 101 runes, inside max_query_length, over the
	// 32-term limit, so the term count is what refuses it.
	var sb strings.Builder
	for i := 0; i < 34; i++ {
		fmt.Fprintf(&sb, "t%d ", i)
	}
	query := sb.String() + strings.Repeat(" ", 300)
	rec := doSearch(t, deps, "/search?q="+url.QueryEscape(query))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "too complex") {
		t.Fatalf("body is not the term-count message: %s", firstBytes(rec.Body.String(), 200))
	}
	if !strings.Contains(rec.Body.String(), "t33") {
		t.Fatal("the whole trimmed query is not echoed for a term-count refusal")
	}
}

// firstDifference returns the index of the first byte where a and b differ, or
// -1 when one is a prefix of the other.
func firstDifference(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return n
	}
	return -1
}

func firstBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
