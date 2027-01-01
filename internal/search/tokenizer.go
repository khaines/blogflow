// Package search provides BlogFlow's optional server-side full-text search:
// a lightweight in-memory inverted index built from the content scan, with
// Unicode-aware tokenization, deterministic weighted TF-IDF ranking, and
// on-demand plain-text excerpts. It requires no client-side JavaScript.
//
// The index is immutable once built and is published together with the
// content generation it was derived from, so a query never mixes a search
// index with content from a different generation.
package search

import (
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// normalize applies the canonical v1 search normalization: Unicode NFC
// normalization followed by lower-casing. Query strings and document text are
// normalized identically before tokenization and before any rune-length
// counting so that matching is deterministic and case-insensitive.
func normalize(s string) string {
	return strings.ToLower(norm.NFC.String(s))
}

// isTokenRune reports whether r is part of a token. Tokens are maximal runs of
// letters and digits; everything else (whitespace, punctuation, symbols) is a
// delimiter. CJK text has no spaces between words, so a run of CJK runes is
// kept whole AND expanded into overlapping bigrams (issue #483); see
// isCJKRune and appendCJKBigrams.
func isTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// CJK script ranges for bigram indexing (issue #483). Japanese kana and the
// two CJK ideographic ranges in the BMP. Deliberately NOT in the class:
// U+3005 (々, an iteration mark, not a letter run member), U+309D-U+309E
// (hibakana/vertical kana marks), CJK Extension B and beyond (astral plane),
// CJK Compatibility Ideographs (U+F900-U+FAFF), and halfwidth katakana
// (U+FF66-U+FF9D, which NFC leaves alone and only NFKC would fold - an
// on-record decision, not made here). Hangul is out of scope for this change.
const (
	hiraganaLo, hiraganaHi     = 0x3041, 0x3096
	katakanaLo, katakanaHi     = 0x30A1, 0x30FF
	cjkExtALo, cjkExtAHi       = 0x3400, 0x4DBF
	cjkUnifiedLo, cjkUnifiedHi = 0x4E00, 0x9FFF
)

// isCJKRune reports whether r is in one of the CJK script ranges above.
func isCJKRune(r rune) bool {
	switch {
	case r >= hiraganaLo && r <= hiraganaHi:
		return true
	case r >= katakanaLo && r <= katakanaHi:
		return true
	case r >= cjkExtALo && r <= cjkExtAHi:
		return true
	case r >= cjkUnifiedLo && r <= cjkUnifiedHi:
		return true
	}
	return false
}

// appendCJKBigrams appends the overlapping bigrams of the maximal CJK-class
// segments of term to dst: for a segment of L runes it appends the L-1 pairs
// of adjacent runes. A bigram equal to the whole term is not appended (a
// two-rune CJK run would otherwise be counted twice, doubling its term
// frequency). Terms are walked rune by rune, never by byte, so a window never
// splits a multi-byte rune. No deduplication or sorting happens here.
//
// This is the single expansion function shared by the index side (buildDoc)
// and the query side (queryTerms), so a document term and the query term that
// matches it can never diverge.
func appendCJKBigrams(dst []string, term string) []string {
	prev := rune(-1)
	for _, r := range term {
		if prev >= 0 && isCJKRune(prev) && isCJKRune(r) {
			bg := string(prev) + string(r)
			if bg != term {
				dst = append(dst, bg)
			}
		}
		prev = r
	}
	return dst
}

// expandWithCJKBigrams returns terms with the CJK bigrams of each term's
// CJK-class segments appended. Non-CJK terms are unchanged. The result keeps
// one entry per term occurrence (term frequency semantics on the index side)
// and may contain duplicates; it is not sorted. Callers that need a term set
// dedupe (the query side does, via queryTerms).
func expandWithCJKBigrams(terms []string) []string {
	out := make([]string, 0, len(terms))
	out = append(out, terms...)
	for _, t := range terms {
		out = appendCJKBigrams(out, t)
	}
	return out
}

// tokenizeInto appends the tokens of an already-normalized string to dst and
// returns the extended slice. Splitting is allocation-light and uses no
// regular expressions (ReDoS-safe).
func tokenizeInto(dst []string, normalized string) []string {
	start := -1
	for i, r := range normalized {
		if isTokenRune(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			dst = append(dst, normalized[start:i])
			start = -1
		}
	}
	if start >= 0 {
		dst = append(dst, normalized[start:])
	}
	return dst
}

// tokenizeNormalized splits an already-normalized string into tokens.
func tokenizeNormalized(normalized string) []string {
	return tokenizeInto(nil, normalized)
}

// tokenize normalizes then tokenizes a raw string.
func tokenize(s string) []string {
	return tokenizeNormalized(normalize(s))
}

// parseQueryTerms normalizes, tokenizes, de-duplicates, and lexicographically
// sorts the query's typed terms (the maximal letter/digit runs). Duplicate
// normalized terms are collapsed so that a query like "go go" scores
// identically to "go". Sorting makes score accumulation order deterministic.
// This is the list search.max_query_terms counts, BEFORE CJK bigram
// expansion (issue #483, decision D4).
func parseQueryTerms(q string) []string {
	raw := tokenize(q)
	if len(raw) == 0 {
		return nil
	}
	return dedupeSorted(raw)
}

// queryTerms returns the query's typed terms and its scoring terms: the typed
// terms each expanded with the CJK bigrams of their CJK-class segments, then
// de-duplicated and sorted (rank accumulates contributions in sorted term
// order, and score quantization makes that order observable). Both lists come
// from one function so the max_query_terms cap, the scoring list, and the
// search.query_terms_count span attribute can never disagree.
func queryTerms(q string) (typed, scoring []string) {
	typed = parseQueryTerms(q)
	if typed == nil {
		return nil, nil
	}
	expanded := make([]string, 0, len(typed))
	for _, t := range typed {
		expanded = append(expanded, t)
		expanded = appendCJKBigrams(expanded, t)
	}
	return typed, dedupeSorted(expanded)
}

// dedupeSorted returns the distinct elements of s in lexicographic order.
func dedupeSorted(s []string) []string {
	seen := make(map[string]struct{}, len(s))
	terms := make([]string, 0, len(s))
	for _, t := range s {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		terms = append(terms, t)
	}
	sort.Strings(terms)
	return terms
}

// countRunes returns the number of runes in s. Used for query length limits,
// which are expressed in normalized runes rather than bytes.
func countRunes(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}

// NormalizeQuery trims surrounding whitespace and applies the canonical search
// normalization (Unicode NFC + lower-case). The handler uses it to detect
// empty/whitespace queries and to count query length in normalized runes.
func NormalizeQuery(raw string) string {
	return normalize(strings.TrimSpace(raw))
}

// RuneLen returns the number of runes in s. Exposed so the handler can count
// normalized query length for min/max length validation.
func RuneLen(s string) int {
	return countRunes(s)
}

// CountQueryTerms returns the number of unique normalized typed terms in a raw
// query - the same count search.max_query_terms is checked against, so the
// span attribute and the refusal always report the same number. CJK bigram
// expansion is not counted (decision D4). The handler uses it as a span
// attribute without exposing the raw query.
func CountQueryTerms(q string) int {
	typed, _ := queryTerms(q)
	return len(typed)
}
