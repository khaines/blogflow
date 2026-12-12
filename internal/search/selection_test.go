package search

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
)

// selectionCorpus builds a corpus large enough that a page window is smaller
// than the match set, with score ties and out-of-order dates so the tie-break
// chain is exercised by partial selection.
func selectionCorpus(n int) *content.Index {
	idx := mkIndex()
	for i := range n {
		slug := fmt.Sprintf("post-%02d", i)
		// Vary the term frequency so quantized scores differ, and repeat the
		// body "go" count in pairs so many documents tie exactly.
		body := "go topic filler"
		for range i % 4 {
			body += " go"
		}
		p := mkPost(slug, fmt.Sprintf("Title %d", i), nil, date(2026, 1, 1+i%5), body)
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[slug] = p
	}
	return idx
}

// TestRank_PartialSelectionMatchesFullSort verifies that the bounded-heap
// partial selection returns exactly the prefix a full sort would return, for
// windows smaller than, equal to, and larger than the match set.
func TestRank_PartialSelectionMatchesFullSort(t *testing.T) {
	t.Parallel()

	si := Build(context.Background(), selectionCorpus(40), testCfg(), 1)

	full, total := si.rank(parseQueryTerms("go"), 0)
	if total != 40 {
		t.Fatalf("total = %d, want 40", total)
	}
	if len(full) != total {
		t.Fatalf("full sort returned %d of %d matches", len(full), total)
	}

	for _, window := range []int{1, 2, 7, 20, 39, 40, 41, 100} {
		got, gotTotal := si.rank(parseQueryTerms("go"), window)
		if gotTotal != total {
			t.Fatalf("window %d: total = %d, want %d", window, gotTotal, total)
		}
		wantLen := window
		if window >= total {
			wantLen = total
		}
		if len(got) != wantLen {
			t.Fatalf("window %d: len = %d, want %d", window, len(got), wantLen)
		}
		for i := range got {
			if got[i] != full[i] {
				t.Fatalf("window %d: position %d = %+v, want %+v", window, i, got[i], full[i])
			}
		}
	}
}

// TestSearch_PartialSelectionPagination verifies that Search pages through a
// match set correctly when only the paging window is ordered.
func TestSearch_PartialSelectionPagination(t *testing.T) {
	t.Parallel()

	idx := selectionCorpus(25)
	si := Build(context.Background(), idx, testCfg(), 1)

	// Reference ordering from a full sort.
	full, total := si.rank(parseQueryTerms("go"), 0)
	if total != 25 {
		t.Fatalf("total = %d, want 25", total)
	}

	const limit = 5
	seen := make([]string, 0, total)
	for page := 0; page*limit < total; page++ {
		resp, err := si.Search(context.Background(), idx, "go", SearchOptions{Limit: limit, Offset: page * limit})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if resp.Total != total {
			t.Fatalf("page %d: total = %d, want %d", page, resp.Total, total)
		}
		for i, r := range resp.Results {
			wantID := full[page*limit+i].docID
			wantSlug := si.docs[wantID].Slug
			if r.Slug != wantSlug {
				t.Fatalf("page %d result %d = %q, want %q", page, i, r.Slug, wantSlug)
			}
			seen = append(seen, r.Slug)
		}
	}
	if len(seen) != total {
		t.Fatalf("paged through %d results, want %d", len(seen), total)
	}

	// A page far beyond the last match returns no results but exact totals.
	resp, err := si.Search(context.Background(), idx, "go", SearchOptions{Limit: limit, Offset: 500})
	if err != nil {
		t.Fatalf("overflow page: %v", err)
	}
	if len(resp.Results) != 0 {
		t.Fatalf("overflow page returned %d results, want 0", len(resp.Results))
	}
	if resp.Total != total {
		t.Fatalf("overflow page total = %d, want %d", resp.Total, total)
	}
}

// TestRank_EmptyMatchSet covers the no-match and empty-term paths.
func TestRank_EmptyMatchSet(t *testing.T) {
	t.Parallel()

	si := Build(context.Background(), selectionCorpus(3), testCfg(), 1)

	if ranked, total := si.rank(nil, 10); ranked != nil || total != 0 {
		t.Fatalf("empty terms: ranked=%v total=%d, want nil/0", ranked, total)
	}
	if ranked, total := si.rank(parseQueryTerms("absent"), 10); ranked != nil || total != 0 {
		t.Fatalf("no matches: ranked=%v total=%d, want nil/0", ranked, total)
	}
}

// TestRank_WindowOnePicksTheBestDocument exercises the smallest heap window.
func TestRank_WindowOnePicksTheBestDocument(t *testing.T) {
	t.Parallel()

	si := Build(context.Background(), selectionCorpus(10), testCfg(), 1)
	full, _ := si.rank(parseQueryTerms("go"), 0)
	got, total := si.rank(parseQueryTerms("go"), 1)
	if total != 10 {
		t.Fatalf("total = %d, want 10", total)
	}
	if len(got) != 1 || got[0] != full[0] {
		t.Fatalf("window 1 = %+v, want %+v", got, full[0])
	}
}

// TestExcerptCaching_PlainTextReused verifies the post plain text is computed
// once and reused, so excerpts over the same post do not re-strip the body.
func TestExcerptCaching_PlainTextReused(t *testing.T) {
	t.Parallel()

	p := mkPost("cached", "Cached", nil, date(2026, 2, 1), "<p>hello <strong>world</strong></p>")
	first := p.PlainText()
	if first != "hello world" {
		t.Fatalf("PlainText = %q, want %q", first, "hello world")
	}
	// Replacing the HTML after the first call must not change the cached text:
	// the value is derived once per post and treated as immutable.
	p.Content = `<p>mutated</p>`
	if got := p.PlainText(); got != first {
		t.Fatalf("PlainText recomputed after cache: %q, want %q", got, first)
	}
}

// TestSearch_ExcerptUsesCachedPlainText verifies excerpts still come from the
// same-generation content index after the caching change.
func TestSearch_ExcerptUsesCachedPlainText(t *testing.T) {
	t.Parallel()

	idx := mkIndex(mkPost("solo", "Solo", nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		"<p>The <em>overlay</em> filesystem merges layers.</p>"))
	cfg := testCfg()
	si := Build(context.Background(), idx, cfg, 1)

	resp, err := si.Search(context.Background(), idx, "overlay", SearchOptions{Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("results = %d, want 1", len(resp.Results))
	}
	got := resp.Results[0].Excerpt
	if want := "The overlay filesystem merges layers."; got != want {
		t.Fatalf("excerpt = %q, want %q", got, want)
	}
}

// TestMakeExcerpt_WhitespaceFastPath checks the fast path for text that already
// needs no folding produces no leading/trailing space artifacts.
func TestMakeExcerpt_WhitespaceFastPath(t *testing.T) {
	t.Parallel()

	if got := makeExcerpt("plain text here", termSet("text"), 200); got != "plain text here" {
		t.Fatalf("excerpt = %q", got)
	}
	if got := collapseWhitespace("no folding needed"); got != "no folding needed" {
		t.Fatalf("collapseWhitespace = %q", got)
	}
	if got := collapseWhitespace("  folded\t\ntext "); got != "folded text" {
		t.Fatalf("collapseWhitespace = %q", got)
	}
	if got := collapseWhitespace("trailing "); got != "trailing" {
		t.Fatalf("collapseWhitespace = %q", got)
	}
}

// TestRuneSlice verifies rune-index slicing clamps like a rune-slice would.
func TestRuneSlice(t *testing.T) {
	t.Parallel()

	const s = "aé漢b"
	tests := []struct {
		start, end int
		want       string
	}{
		{0, 4, "aé漢b"},
		{0, 0, ""},
		{1, 3, "é漢"},
		{3, 4, "b"},
		{2, 99, "漢b"},
		{-2, 2, "aé"},
		{4, 5, ""},
		{3, 1, ""},
	}
	for _, tt := range tests {
		if got := runeSlice(s, tt.start, tt.end); got != tt.want {
			t.Errorf("runeSlice(%d,%d) = %q, want %q", tt.start, tt.end, got, tt.want)
		}
	}
}

// TestFirstMatchRuneIndex_Unicode verifies the string-based token scan matches
// a rune-slice scan on text with multi-byte runes.
func TestFirstMatchRuneIndex_Unicode(t *testing.T) {
	t.Parallel()

	s := "αβγ café 漢字 overlay"
	if got, want := firstMatchRuneIndex(s, termSet("café")), 4; got != want {
		t.Errorf("firstMatchRuneIndex = %d, want %d", got, want)
	}
	if got, want := firstMatchRuneIndex(s, termSet("overlay")), 12; got != want {
		t.Errorf("firstMatchRuneIndex = %d, want %d", got, want)
	}
	if got := firstMatchRuneIndex(s, termSet("absent")); got != -1 {
		t.Errorf("no-match index = %d, want -1", got)
	}
}

// TestSearchConfigUnchanged guards that the top-k change did not alter the
// config surface the index relies on.
func TestSearchConfigUnchanged(t *testing.T) {
	t.Parallel()

	c := config.Default().Search
	if c.MaxResults <= 0 || c.ExcerptLength <= 0 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}
