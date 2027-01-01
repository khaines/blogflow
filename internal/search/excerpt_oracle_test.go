package search

// The oracle in this file is the makeExcerpt and the token scan of 55b1255, the
// version before this change, copied (names suffixed, and its whitespace folding
// written inline). makeExcerpt was rewritten to stop converting the whole body to
// []rune, and the rewrite is only allowed to be faster: the output must stay
// byte-identical to the version it replaced, for every body shape, so excerpts on
// a live site do not change with a performance change.
//
// Scope of that claim (issue #483): the comparisons in this file run with term
// sets that hold no CJK bigram terms. The bigram window rule added for #483
// changes the output only when the term set holds a CJK term of at least two
// runes that occurs as a two-rune window inside a run; that rule is pinned
// separately by TestMakeExcerpt_CJKBigramCentersOnMatch (excerpt_test.go) and
// TestMakeExcerpt_CJKBodyWithCJKTerms below, not against this oracle.

import (
	"html/template"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/khaines/blogflow/internal/content"
)

// makeExcerptMain is the implementation of 55b1255.
func makeExcerptMain(plain string, termSet map[string]struct{}, length int) string {
	if length <= 0 {
		return ""
	}
	display := strings.Join(strings.Fields(norm.NFC.String(plain)), " ")
	if display == "" {
		return ""
	}
	runes := []rune(display)
	total := len(runes)

	matchRune := firstMatchRuneIndexMain(runes, termSet)
	var startRune int
	if matchRune < 0 {
		startRune = 0
	} else {
		startRune = matchRune - length/2
		if startRune < 0 {
			startRune = 0
		}
	}
	endRune := startRune + length
	if endRune > total {
		endRune = total
		if startRune > endRune-length {
			startRune = endRune - length
		}
		if startRune < 0 {
			startRune = 0
		}
	}

	var b strings.Builder
	if startRune > 0 {
		b.WriteString("…")
	}
	b.WriteString(string(runes[startRune:endRune]))
	if endRune < total {
		b.WriteString("…")
	}
	return b.String()
}

// firstMatchRuneIndexMain is the rune-slice scan of 55b1255.
func firstMatchRuneIndexMain(runes []rune, termSet map[string]struct{}) int {
	if len(termSet) == 0 {
		return -1
	}
	start := -1
	for i, r := range runes {
		if isTokenRune(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			if _, ok := termSet[strings.ToLower(string(runes[start:i]))]; ok {
				return start
			}
			start = -1
		}
	}
	if start >= 0 {
		if _, ok := termSet[strings.ToLower(string(runes[start:]))]; ok {
			return start
		}
	}
	return -1
}

// bytesPerRun: TotalAlloc is process-wide, so callers never use t.Parallel().
func bytesPerRun(f func()) uint64 {
	f() // warm up
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before := m.TotalAlloc
	for range 20 {
		f()
	}
	runtime.ReadMemStats(&m)
	return (m.TotalAlloc - before) / 20
}

// excerptBodies returns one plain-text body per shape the oracle must agree on:
// an empty body, bodies shorter than the window, a match at the start, in the
// middle and at the very end, no match at all, multi-byte text, combining marks,
// a body with runs of whitespace, and odd rune lengths around the window size.
func excerptBodies() map[string]string {
	const filler = "alpha bravo charlie delta echo foxtrot golf hotel india juliett kilo lima "
	return map[string]string{
		"empty":            "",
		"one word":         "search",
		"shorter than win": "search alpha bravo",
		"exact window":     strings.Repeat("a", 200),
		"match at start":   "search " + strings.Repeat(filler, 20),
		"match in middle":  strings.Repeat(filler, 10) + " search " + strings.Repeat(filler, 10),
		"match at end":     strings.Repeat(filler, 20) + " search",
		"no match":         strings.Repeat(filler, 12),
		"multi-byte":       strings.Repeat("東京 café ", 30) + "search" + strings.Repeat(" naïve", 40),
		"combining marks":  strings.Repeat("e\u0301", 300) + " search",
		"whitespace runs":  strings.Repeat("alpha \t\n  ", 100) + "search",
		"surrogate pair":   strings.Repeat("😀 ", 150) + "search",
		"odd length 199":   strings.Repeat("x", 199) + " search",
		"odd length 201":   strings.Repeat("x", 201) + " search",
		// Bodies that are not valid UTF-8: invalid bytes inside the window,
		// before the match, and exactly at a window edge.
		"invalid in window":    "alpha bravo search \xff\xfe charlie",
		"invalid before match": "\xff\xfe\xff " + strings.Repeat("alpha ", 30) + "search",
		"invalid at the cut":   strings.Repeat("alpha ", 200) + "\xff" + strings.Repeat("alpha ", 200) + "search",
		"truncated sequence":   strings.Repeat("alpha ", 200) + "\xe2\x82" + " search",
		"truncated at the end": strings.Repeat("alpha ", 40) + "\xe2\x82",
		// Whitespace folding and window edges: a lone tab, newline and
		// no-break space fold to one space; a leading or trailing space is
		// trimmed; a body one rune past the window still gets its trailing
		// ellipsis.
		"lone tab":             "alpha\tsearch",
		"lone newline":         "alpha\nsearch",
		"lone no-break space":  "alpha\u00a0search",
		"leading space":        " search",
		"trailing space":       "search ",
		"one rune past window": strings.Repeat("a", 201),

		"window ends short": strings.Repeat("ab ", 100) + "search " + strings.Repeat("y", 92),
	}
}

// TestMakeExcerptMatchesTheReplacedImplementation compares the shipped excerpt
// against the one it replaced, byte for byte, over the shape table and over
// generated bodies. The oracle is a copy of the old code, not a second caller of
// the new one.
func TestMakeExcerptMatchesTheReplacedImplementation(t *testing.T) {
	t.Parallel()

	terms := map[string]struct{}{"search": {}}
	lengths := []int{0, 1, 2, 20, 64, 200, 201, 200_000}
	for name, body := range excerptBodies() {
		for _, length := range lengths {
			got := makeExcerpt(body, terms, length)
			want := makeExcerptMain(body, terms, length)
			if got != want {
				t.Fatalf("%s (length %d):\n got %q\nwant %q", name, length, got, want)
			}
		}
	}

	// Generated bodies: words drawn from a fixed sequence, matches placed
	// anywhere, odd lengths. A plain counter keeps the run reproducible and
	// avoids pulling a random source into a test.
	vocab := []string{"alpha", "search", "café", "naïve", "東京", "post", "body", "text", "word", "rank", "😀"}
	for i := 0; i < 200; i++ {
		var sb strings.Builder
		words := (i*37 + 11) % 600
		for w := 0; w < words; w++ {
			if w > 0 {
				sb.WriteString(" ")
			}
			sb.WriteString(vocab[(i*13+w*7)%len(vocab)])
		}
		body := sb.String()
		length := []int{1, 5, 20, 64, 199, 200, 250}[i%7]
		if got, want := makeExcerpt(body, terms, length), makeExcerptMain(body, terms, length); got != want {
			t.Fatalf("generated body %d (length %d):\n got %q\nwant %q", i, length, got, want)
		}
	}
}

// TestMakeExcerptDoesNotGrowWithTheBody locks the property the rewrite exists
// for: for a body that is already NFC and needs no folding, the bytes an excerpt
// costs barely move as the body grows. It counts TotalAlloc rather than
// allocations, because a []rune copy of the whole body is one allocation for a
// small body and for a large one, and would pass an allocation count.
func TestMakeExcerptDoesNotGrowWithTheBody(t *testing.T) {
	// No t.Parallel(): TotalAlloc is process-wide.
	terms := map[string]struct{}{"search": {}}

	large := strings.Repeat("alpha bravo charlie delta echo ", 1500) + "search" // ~48 KiB
	if got := bytesPerRun(func() { _ = makeExcerpt(large, terms, 200) }); got > 8*1024 {
		t.Fatalf("a 48 KiB body at length 200 costs %d bytes per excerpt, want under 8 KiB", got)
	}
	// Short bodies must not be charged the window they could have had.
	short := "one short search"
	if got := bytesPerRun(func() { _ = makeExcerpt(short, terms, 1000) }); got > 512 {
		t.Fatalf("a short body at length 1000 costs %d bytes per excerpt, want under 512", got)
	}
}

// TestMakeExcerpt_CJKTermCountDoesNotGrowCost pins that the bigram window scan
// added for issue #483 costs one pass with one map lookup per adjacent CJK rune
// pair and no per-term work: an excerpt over a large CJK body stays as cheap
// with 1,000 terms as with 1. The allocation checks pin memory; the elapsed
// ratio pins the work, because a per-term substring scan allocates nothing and
// would pass the allocation check alone - at 1,000 terms it is roughly two
// dozen times slower on this body, while one pass with map lookups stays near
// parity.
func TestMakeExcerpt_CJKTermCountDoesNotGrowCost(t *testing.T) {
	// No t.Parallel(): TotalAlloc and elapsed time are process-wide.
	// No whitespace in the body (folding copies the whole body - pre-existing
	// behaviour this test does not pin), and the only matching term sits at the
	// very end, so the scan runs a full pass.
	body := strings.Repeat("東京タワー京都日本語。", 2500) + "検索" // ~25K runes, ~75 KiB

	small := map[string]struct{}{"検索": {}}
	many := make(map[string]struct{}, 1000)
	for i := range 1000 {
		a := rune(0x4E00 + (i*7)%1000)
		b := rune(0x4E00 + (i*7+3)%1000)
		many[string(a)+string(b)] = struct{}{}
	}
	many["検索"] = struct{}{}

	if got := bytesPerRun(func() { _ = makeExcerpt(body, small, 200) }); got > 8*1024 {
		t.Fatalf("a 75 KiB CJK body at length 200 with 1 term costs %d bytes per excerpt, want under 8 KiB", got)
	}
	if got := bytesPerRun(func() { _ = makeExcerpt(body, many, 200) }); got > 8*1024 {
		t.Fatalf("the same body with 1,000 terms costs %d bytes per excerpt, want under 8 KiB", got)
	}

	const iters = 20
	elapsed := func(terms map[string]struct{}) time.Duration {
		start := time.Now()
		for range iters {
			_ = makeExcerpt(body, terms, 200)
		}
		return time.Since(start)
	}
	one := elapsed(small)
	manyT := elapsed(many)
	if ratio := float64(manyT) / float64(one); ratio > 8 {
		t.Fatalf("the 1,000-term excerpt took %.2fx the 1-term excerpt (%v vs %v over %d runs); the scan must not grow with the term count", ratio, manyT, one, iters)
	}
}

// TestMakeExcerpt_CJKBodyWithCJKTerms pins the bigram window rule against a CJK
// body and a CJK term set: the excerpt centers on the window match instead of
// falling back to the leading window, and the output stays valid NFC-folded
// plain text with no markup.
func TestMakeExcerpt_CJKBodyWithCJKTerms(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("Intro note about the visit. ", 20) + "東京タワーは高い。" + strings.Repeat(" More notes here. ", 20)
	got := makeExcerpt(body, termSet("東京"), 60)
	if !strings.Contains(got, "東京") {
		t.Fatalf("excerpt %q does not contain the window match", got)
	}
	if strings.HasPrefix(got, "Intro") {
		t.Errorf("excerpt fell back to the leading window: %q", got)
	}
	if got != collapseWhitespace(got) && strings.Contains(got, "  ") {
		t.Errorf("excerpt whitespace not collapsed: %q", got)
	}
}

// TestPlainTextExcerptFromRenderedHTML runs the whole path the search page uses:
// a post whose rendered HTML holds markup and entities, stripped by PlainText and
// then excerpted, on both implementations.
func TestPlainTextExcerptFromRenderedHTML(t *testing.T) {
	t.Parallel()

	p := &content.Post{Content: template.HTML(`<p>The <strong>search</strong> index &amp; the excerpt path.</p>`)} //nolint:gosec // test data
	body := p.PlainText()
	if !strings.Contains(body, "search index & the excerpt path") {
		t.Fatalf("PlainText = %q", body)
	}
	terms := map[string]struct{}{"search": {}}
	if got, want := makeExcerpt(body, terms, 40), makeExcerptMain(body, terms, 40); got != want {
		t.Fatalf("excerpt:\n got %q\nwant %q", got, want)
	}
}
