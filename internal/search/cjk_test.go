package search

// Tests for CJK bigram indexing (issue #483): term frequency of two-rune
// runs, index/query term agreement, ranking, and cap truncation at document
// granularity.

import (
	"context"
	"testing"

	"github.com/khaines/blogflow/internal/content"
)

// postingTF returns the stored term frequency of term in field for docID, or
// -1 when the document has no posting for the term.
func postingTF(si *SearchIndex, term string, docID uint32, field uint8) int {
	for _, p := range si.postings[term] {
		if p.DocID == docID && p.Field == field {
			return int(p.TF)
		}
	}
	return -1
}

// TestBuild_CJKTwoRuneRunTermFrequency pins trap 1: a two-rune CJK run's
// bigram equals the whole run and must not be counted twice, so a 2-rune CJK
// word scores one per occurrence exactly like a Latin word does.
func TestBuild_CJKTwoRuneRunTermFrequency(t *testing.T) {
	once := Build(context.Background(), mkIndex(
		mkPost("a", "", nil, date(2026, 1, 1), "東京"),
	), testCfg(), 1)
	if got := postingTF(once, "東京", 0, FieldBody); got != 1 {
		t.Errorf("one 東京 occurrence: TF = %d, want 1", got)
	}

	twice := Build(context.Background(), mkIndex(
		mkPost("a", "", nil, date(2026, 1, 1), "東京 東京"),
	), testCfg(), 1)
	if got := postingTF(twice, "東京", 0, FieldBody); got != 2 {
		t.Errorf("two 東京 occurrences: TF = %d, want 2", got)
	}

	// Control: a Latin word of the same shape scores one per occurrence.
	latin := Build(context.Background(), mkIndex(
		mkPost("a", "", nil, date(2026, 1, 1), "go go"),
	), testCfg(), 1)
	if got := postingTF(latin, "go", 0, FieldBody); got != 2 {
		t.Errorf("control: TF = %d, want 2", got)
	}
}

// TestBuild_CJKTermsAreQueryProducible is the round-trip guarantee: every term
// the index emits for a document field is producible by queryTerms from the
// same text, so an indexed term can never be unreachable from a query built
// from the document's own words (silent total-miss), and a CJK substring of a
// document's run tokenizes to a subset of that document's terms.
func TestBuild_CJKTermsAreQueryProducible(t *testing.T) {
	post := mkPost("a", "東京の塔", []string{"日本語"}, date(2026, 1, 1), "東京タワーは高い。京都も近い。")
	cand := buildDoc(post)

	for name, terms := range map[string][]string{
		"title": tokenize(post.Title),
		"body":  tokenize(post.PlainText()),
	} {
		_, scoring := queryTerms(joinForQuery(terms))
		set := toSet(scoring)
		for _, term := range terms {
			expanded := expandWithCJKBigrams([]string{term})
			for _, e := range expanded {
				if _, ok := cand.terms[e]; !ok {
					t.Errorf("%s: indexed term %q missing", name, e)
				}
				if _, ok := set[e]; !ok {
					t.Errorf("%s: query over the same text does not produce %q", name, e)
				}
			}
		}
	}
	for _, tag := range post.Tags {
		_, scoring := queryTerms(tag)
		set := toSet(scoring)
		for _, term := range expandWithCJKBigrams(tokenize(tag)) {
			if _, ok := cand.terms[term]; !ok {
				t.Errorf("tag: indexed term %q missing", term)
			}
			if _, ok := set[term]; !ok {
				t.Errorf("tag: query does not produce %q", term)
			}
		}
	}

	// A CJK substring of the document's run is a subset of the document's terms.
	_, sub := queryTerms("東京")
	for _, term := range sub {
		if _, ok := cand.terms[term]; !ok {
			t.Errorf("substring query term %q not in document terms", term)
		}
	}
}

// joinForQuery joins tokens with spaces so queryTerms tokenizes them as
// separate runs, the way they were indexed field by field.
func joinForQuery(tokens []string) string {
	out := ""
	for i, t := range tokens {
		if i > 0 {
			out += " "
		}
		out += t
	}
	return out
}

// TestSearch_CJKWholeRunRanksAboveBigram: for query 東京タワー the document
// holding the whole run ranks above the document that only holds the 東京
// bigram — the whole-run term has a lower document frequency, so its IDF is
// higher (one sentence of explanation lives in design 001's ranking note).
func TestSearch_CJKWholeRunRanksAboveBigram(t *testing.T) {
	idx := mkIndex(
		mkPost("city", "City note", nil, date(2026, 1, 1), "東京 is a city."),
		mkPost("tower", "Tower note", nil, date(2026, 1, 2), "東京タワー is tall."),
	)
	si := Build(context.Background(), idx, testCfg(), 1)
	resp, err := si.Search(context.Background(), idx, "東京タワー", SearchOptions{Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("results = %d, want 2", len(resp.Results))
	}
	if resp.Results[0].Slug != "tower" {
		t.Errorf("rank 1 = %q, want the whole-run document %q", resp.Results[0].Slug, "tower")
	}
}

// TestBuild_CJKMaxTokensTruncationAdmitsWholeDocumentsOnly: a CJK corpus that
// exhausts max_tokens publishes a truncated index with reason max_tokens, and
// admission stays document-granular — every admitted document holds all of
// its terms, and the first refused document holds none of its unique terms.
func TestBuild_CJKMaxTokensTruncationAdmitsWholeDocumentsOnly(t *testing.T) {
	var posts []*content.Post
	for i := 0; i < 30; i++ {
		body := ""
		for j := 0; j < 20; j++ {
			body += "東京タワー京都日本語"
		}
		posts = append(posts, mkPost(
			"post-"+string(rune('a'+i)), "メモ", []string{"技術"},
			date(2026, 1, 1).AddDate(0, 0, -i), body,
		))
	}
	cfg := testCfg()
	cfg.MaxTokens = 60 // small enough to truncate mid-corpus
	si := Build(context.Background(), mkIndex(posts...), cfg, 1)

	if !si.Truncated() {
		t.Fatalf("expected truncation, docs=%d tokens=%d", si.DocCount(), si.TokenCount())
	}
	if si.TruncationReason() != TruncationMaxTokens {
		t.Errorf("reason = %q, want %q", si.TruncationReason(), TruncationMaxTokens)
	}
	if si.DocCount() == 0 || si.DocCount() >= len(posts) {
		t.Fatalf("docs admitted = %d, want between 1 and %d", si.DocCount(), len(posts))
	}

	// Every admitted document is complete: all of its terms are queryable.
	// Build admits in idx.Posts order, so admitted doc i is posts[i].
	for docID := range si.docs {
		cand := buildDoc(posts[docID])
		for term := range cand.terms {
			found := false
			for _, p := range si.postings[term] {
				if int(p.DocID) == docID {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("admitted doc %d is missing term %q: partial document", docID, term)
			}
		}
	}

	// The first refused document contributes none of its postings.
	refused := si.DocCount()
	cand := buildDoc(posts[refused])
	for term := range cand.terms {
		for _, p := range si.postings[term] {
			if int(p.DocID) == refused {
				t.Fatalf("refused doc %d has a posting for %q: partial document", refused, term)
			}
		}
	}
}

// TestSearch_ExpandedTermsAboveCapStillSearch pins decision D4 at the index
// level: a query of 31 typed runs whose CJK expansion pushes the scoring list
// past max_query_terms (32) is still served, and the scoring list is longer
// than the cap. The cap counts the query's typed normalized runs.
func TestSearch_ExpandedTermsAboveCapStillSearch(t *testing.T) {
	idx := mkIndex(mkPost("tower", "Tower", nil, date(2026, 1, 1), "東京タワー is tall."))
	si := Build(context.Background(), idx, testCfg(), 1)

	q := "term0 term1 term2 term3 term4 term5 term6 term7 term8 term9 " +
		"term10 term11 term12 term13 term14 term15 term16 term17 term18 term19 " +
		"term20 term21 term22 term23 term24 term25 term26 term27 term28 term29 東京タワー"
	typed, scoring := queryTerms(q)
	if len(typed) != 31 {
		t.Fatalf("typed = %d, want 31", len(typed))
	}
	if len(scoring) <= 32 {
		t.Fatalf("scoring = %d, want > 32 (expansion must push it past the cap)", len(scoring))
	}
	resp, err := si.Search(context.Background(), idx, q, SearchOptions{Limit: 5})
	if err != nil {
		t.Fatalf("Search with 31 typed runs: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].Slug != "tower" {
		t.Errorf("results = %+v, want the tower post", resp.Results)
	}
}

// TestFirstMatchByte_MixedScriptWholeRunWins pins the earliest-match contract
// of firstMatchByte for a mixed-script term set holding a whole term AND its
// CJK bigram - exactly what queryTerms produces for a query like
// supercalifragilistic東京: the whole-run match begins at offset 0 and must win
// over the bigram window later in the same run.
func TestFirstMatchByte_MixedScriptWholeRunWins(t *testing.T) {
	s := "supercalifragilistic東京 is here"
	if got := firstMatchByte(s, termSet("supercalifragilistic東京", "東京")); got != 0 {
		t.Errorf("firstMatchByte = %d, want 0 (the whole-run match begins at offset 0)", got)
	}
	// Control: with only the bigram in the term set, the window match is the
	// match, at its own offset inside the run.
	if got := firstMatchByte(s, termSet("東京")); got != 20 {
		t.Errorf("firstMatchByte (bigram only) = %d, want 20", got)
	}
}
