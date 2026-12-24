package search

import (
	"context"
	"fmt"
	"html/template"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
// match set correctly. It checks the pages, not the window: a full sort produces
// the same pages, so this test cannot see whether the bounded selection is
// wired in at all (TestSearch_PartialSelectionIsWired does).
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

// TestSearch_ExcerptComesFromTheCurrentBody verifies that an excerpt is built
// from the same-generation content index and that a rebuilt index with a
// different body is used for the excerpt: nothing about the body text outlives
// the index it came from.
func TestSearch_ExcerptComesFromTheCurrentBody(t *testing.T) {
	t.Parallel()

	cfg := testCfg()
	first := mkIndex(mkPost("solo", "Solo", nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		"<p>The <em>overlay</em> filesystem merges layers.</p>"))
	si := Build(context.Background(), first, cfg, 1)
	resp, err := si.Search(context.Background(), first, "overlay", SearchOptions{Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("results = %d, want 1", len(resp.Results))
	}
	if !strings.Contains(resp.Results[0].Excerpt, "overlay filesystem") {
		t.Fatalf("excerpt = %q, want the first generation's text", resp.Results[0].Excerpt)
	}

	// A new generation with a different body for the same slug.
	second := mkIndex(mkPost("solo", "Solo", nil, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		"<p>The <em>overlay</em> layer is replaced now.</p>"))
	si2 := Build(context.Background(), second, cfg, 2)
	resp2, err := si2.Search(context.Background(), second, "overlay", SearchOptions{Limit: 5})
	if err != nil {
		t.Fatalf("Search after reload: %v", err)
	}
	if len(resp2.Results) != 1 {
		t.Fatalf("results after reload = %d, want 1", len(resp2.Results))
	}
	if !strings.Contains(resp2.Results[0].Excerpt, "replaced now") {
		t.Fatalf("excerpt after reload = %q, want the new generation's text", resp2.Results[0].Excerpt)
	}
}

// TestFirstMatchByte_Unicode verifies the token scan on text with multi-byte
// runes. The expected offsets come from strings.Index, an independent reader of
// the same string, not from the scan itself.
func TestFirstMatchByte_Unicode(t *testing.T) {
	t.Parallel()

	s := "αβγ café 漢字 overlay"
	for _, term := range []string{"café", "overlay", "αβγ", "漢字"} {
		if got, want := firstMatchByte(s, termSet(term)), strings.Index(s, term); got != want {
			t.Errorf("firstMatchByte(%q) = %d, want %d", term, got, want)
		}
	}
	if got := firstMatchByte(s, termSet("absent")); got != -1 {
		t.Errorf("no-match offset = %d, want -1", got)
	}
	// An offset that is not a rune boundary would make the window start inside a
	// character.
	for _, term := range []string{"café", "overlay"} {
		at := firstMatchByte(s, termSet(term))
		if at < 0 || !utf8.RuneStart(s[at]) {
			t.Errorf("firstMatchByte(%q) = %d, which is not the start of a rune", term, at)
		}
	}
}

// TestSearch_PartialSelectionIsWired is the wiring proof for the bounded
// selection: it goes through Search, not through rank, and compares the bytes a
// first page costs with the bytes ranking every match costs. A full sort for both
// answers makes the first page as expensive as the last offset.
func TestSearch_PartialSelectionIsWired(t *testing.T) {
	// No t.Parallel(): TotalAlloc is process-wide.
	const n = 3000 // every post holds "go", so every post matches
	posts := make([]*content.Post, 0, n)
	for i := 0; i < n; i++ {
		p := &content.Post{Slug: fmt.Sprintf("p%05d", i), Content: template.HTML("<p>go</p>")} //nolint:gosec // test data
		p.Title = "go"
		p.Date = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i)
		posts = append(posts, p)
	}
	idx, cfg := mkIndex(posts...), testCfg()
	si := Build(context.Background(), idx, cfg, 1)
	ctx := context.Background()
	at := func(offset int) uint64 {
		return bytesPerRun(func() {
			if resp, err := si.Search(ctx, idx, "go", SearchOptions{Limit: 1, Offset: offset}); err != nil || resp.Total != n {
				t.Fatalf("Offset %d: Total = %d (err %v), want %d", offset, resp.Total, err, n)
			}
		})
	}
	// Offset n is past the end: it ranks every match and builds no result.
	if page1, last := at(0), at(n); page1+n*16/2 > last {
		t.Fatalf("the first page costs %d bytes against %d for the last offset: the window is not bounded", page1, last)
	}
}
