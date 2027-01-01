package search

import (
	"reflect"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lowercase", "Go Internals", "go internals"},
		{"unicode nfc + fold", "CAFÉ", "café"},
		{"already normal", "overlay filesystem", "overlay filesystem"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalize(tt.in); got != tt.want {
				t.Errorf("normalize(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestTokenize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"simple", "go go search", []string{"go", "go", "search"}},
		{"punctuation delimiters", "hello, world! foo-bar", []string{"hello", "world", "foo", "bar"}},
		{"mixed case", "Go INTERNALS", []string{"go", "internals"}},
		{"digits kept", "go1.26 release", []string{"go1", "26", "release"}},
		{"empty", "", nil},
		{"only delimiters", "  --  ", nil},
		{"leading/trailing delims", "!go!", []string{"go"}},
		{"unicode accent folded to single token", "café au lait", []string{"café", "au", "lait"}},
		// tokenize yields maximal runs only; CJK bigrams are appended by the
		// expansion step (expandWithCJKBigrams), on both the index and the
		// query side (issue #483).
		{"cjk run kept whole (bigrams come from expansion)", "東京", []string{"東京"}},
		{"cjk run with latin stays one run", "Go1.26東京タワー", []string{"go1", "26東京タワー"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tokenize(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tokenize(%q) = %#v, want %#v", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseQueryTerms_DedupeAndSort(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"dedupe repeated", "go go", []string{"go"}},
		{"sort lexicographically", "search go", []string{"go", "search"}},
		{"dedupe and sort", "Go SEARCH go search", []string{"go", "search"}},
		{"empty", "   ", nil},
		{"punctuation only", "!!! ???", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseQueryTerms(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseQueryTerms(%q) = %#v, want %#v", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeQueryAndRuneLen(t *testing.T) {
	// Trimming + normalization is what the handler counts for length limits.
	if got := NormalizeQuery("   Hello World   "); got != "hello world" {
		t.Errorf("NormalizeQuery trim/normalize = %q", got)
	}
	if got := NormalizeQuery("   \t\n "); got != "" {
		t.Errorf("NormalizeQuery whitespace-only = %q, want empty", got)
	}
	// Rune length counts runes, not bytes (é is one rune, two bytes).
	if got := RuneLen("café"); got != 4 {
		t.Errorf("RuneLen(café) = %d, want 4", got)
	}
	if got := RuneLen("東京"); got != 2 {
		t.Errorf("RuneLen(東京) = %d, want 2", got)
	}
}

// TestIsCJKRune_Boundaries pins the four script ranges of issue #483 at their
// edges, including the code points deliberately outside the class.
func TestIsCJKRune_Boundaries(t *testing.T) {
	tests := []struct {
		r    rune
		want bool
	}{
		{0x3040, false}, {0x3041, true}, {0x3096, true}, {0x3097, false}, // Hiragana edges
		{0x30A0, false}, {0x30A1, true}, {0x30FF, true}, {0x3100, false}, // Katakana edges
		{0x4DBF, true}, {0x4DC0, false}, {0x4E00, true}, {0x9FFF, true}, {0xA000, false}, // Ext A / Unified edges
		{0x3005, false},                  // 々 iteration mark: deliberately outside
		{0x309D, false}, {0x309E, false}, // hibakana marks: outside
		{0x20BB7, false},                 // CJK Ext B (astral): outside
		{0xF900, false}, {0xFAFF, false}, // compatibility ideographs: outside
		{0xFF66, false}, {0xFF9D, false}, // halfwidth katakana: outside (NFKC question, on record)
		{0xAC00, false}, {0xD7A3, false}, // Hangul: out of scope for this change
	}
	for _, tt := range tests {
		if got := isCJKRune(tt.r); got != tt.want {
			t.Errorf("isCJKRune(%#U) = %v, want %v", tt.r, got, tt.want)
		}
	}
}

// TestExpandWithCJKBigrams pins the single expansion function shared by the
// index and the query side.
func TestExpandWithCJKBigrams(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		// A two-rune CJK run's bigram equals the whole run and is NOT re-added:
		// one term, one term frequency (trap: double TF).
		{"two-rune run emits no duplicate", []string{"東京"}, []string{"東京"}},
		{"four-rune run emits whole plus bigrams", []string{"東京タワー"}, []string{"東京タワー", "東京", "京タ", "タワ", "ワー"}},
		{"non-CJK unchanged", []string{"café", "go1"}, []string{"café", "go1"}},
		{"mixed run: CJK segment inside", []string{"東京2026"}, []string{"東京2026", "東京"}},
		{"mixed run: latin then CJK", []string{"café東京"}, []string{"café東京", "東京"}},
		{"astral run outside the class", []string{"\U00020BB7"}, []string{"\U00020BB7"}},
		{"each occurrence expanded", []string{"東京", "東京"}, []string{"東京", "東京"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := expandWithCJKBigrams(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("expandWithCJKBigrams(%#v) = %#v, want %#v", tt.in, got, tt.want)
			}
		})
	}
}

// TestQueryTerms_GoldenTokenSets pins the literal scoring-term sets for
// non-CJK, CJK and mixed inputs. The non-CJK rows are the invariance proof:
// expansion must not touch them (issue #483 acceptance criterion 3).
func TestQueryTerms_GoldenTokenSets(t *testing.T) {
	tests := []struct {
		q       string
		typed   []string
		scoring []string
	}{
		{"café", []string{"café"}, []string{"café"}},
		{"go1.26", []string{"26", "go1"}, []string{"26", "go1"}},
		{"привет мир", []string{"мир", "привет"}, []string{"мир", "привет"}},
		{"!!! ???", nil, nil},
		{"東京2026", []string{"東京2026"}, []string{"東京", "東京2026"}},
		{"café東京", []string{"café東京"}, []string{"café東京", "東京"}},
		{"Go1.26東京タワー", []string{"26東京タワー", "go1"}, []string{"26東京タワー", "go1", "タワ", "ワー", "京タ", "東京"}},
		{"東京", []string{"東京"}, []string{"東京"}},
		{"タワー", []string{"タワー"}, []string{"タワ", "タワー", "ワー"}},
		{"東京タワー", []string{"東京タワー"}, []string{"タワ", "ワー", "京タ", "東京", "東京タワー"}},
		{"日本語", []string{"日本語"}, []string{"日本", "日本語", "本語"}},
	}
	for _, tt := range tests {
		t.Run(tt.q, func(t *testing.T) {
			typed, scoring := queryTerms(tt.q)
			if !reflect.DeepEqual(typed, tt.typed) {
				t.Errorf("queryTerms(%q) typed = %#v, want %#v", tt.q, typed, tt.typed)
			}
			if !reflect.DeepEqual(scoring, tt.scoring) {
				t.Errorf("queryTerms(%q) scoring = %#v, want %#v", tt.q, scoring, tt.scoring)
			}
		})
	}
}

// TestCountQueryTerms_CountsTypedBeforeExpansion pins that the span attribute
// and the max_query_terms refusal share one counting rule: the query's typed
// normalized runs, before CJK bigram expansion (decision D4).
func TestCountQueryTerms_CountsTypedBeforeExpansion(t *testing.T) {
	if got := CountQueryTerms("東京タワー"); got != 1 {
		t.Errorf("CountQueryTerms(東京タワー) = %d, want 1 (typed runs, not expanded)", got)
	}
	if got := CountQueryTerms("go search 東京"); got != 3 {
		t.Errorf("CountQueryTerms = %d, want 3", got)
	}
}

// TestQueryTerms_ExpansionBound pins the expansion bound as a function of the
// query's normalized runes: a query of at most max_query_length runes yields at
// most that many unique scoring terms, because a typed run of L runes
// contributes at most L terms (the whole run plus at most L-1 distinct
// bigrams). Config validation allows max_query_length up to 1024, so the
// expansion bound is at most 1024 terms at the largest allowed setting.
func TestQueryTerms_ExpansionBound(t *testing.T) {
	// A single 128-rune CJK run with a diverse alphabet: every bigram distinct
	// would give exactly 128 terms; duplicates only lower the count.
	alphabet := []rune("東京タワー日本語日本語日本")
	var sb strings.Builder
	for i := 0; i < 128; i++ {
		sb.WriteRune(alphabet[(i*7+i/5)%len(alphabet)])
	}
	_, scoring := queryTerms(sb.String())
	if len(scoring) > 128 {
		t.Errorf("128-rune CJK run yielded %d scoring terms, want <= 128", len(scoring))
	}
	if len(scoring) < 2 {
		t.Fatalf("128-rune CJK run yielded %d scoring terms, want bigrams", len(scoring))
	}
	// A mixed-script 128-rune query (runs separated by spaces) stays under the
	// same bound.
	mixed := strings.Repeat("東京a café go ", 18)
	mixedStr := string([]rune(mixed)[:128]) // cut on a rune boundary
	typed, scoring := queryTerms(mixedStr)
	if len(typed)+len(scoring) < 2 {
		t.Fatalf("mixed query produced no terms")
	}
	if len(scoring) > RuneLen(mixedStr) {
		t.Errorf("mixed %d-rune query yielded %d scoring terms, want <= rune count", RuneLen(mixedStr), len(scoring))
	}
}
