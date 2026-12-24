package handlers

import (
	"strings"
	"testing"
)

// TestNormalizeQuery_ByteBoundAllocatesNothing checks that a 1 MiB query is
// refused without being normalized: the byte check runs first, and normalizing
// is the work it exists to avoid. It also pins the boundary itself.
func TestNormalizeQuery_ByteBoundAllocatesNothing(t *testing.T) {
	// No t.Parallel(): AllocsPerRun is process-wide.
	huge := strings.Repeat("A", 1<<20)

	var normalized string
	var ok bool
	if allocs := testing.AllocsPerRun(100, func() {
		normalized, ok = normalizeQuery(huge, 128)
	}); allocs != 0 {
		t.Fatalf("refusing a 1 MiB query allocates %v times, want 0", allocs)
	}
	if ok {
		t.Fatal("a 1 MiB query was accepted")
	}
	if normalized != "" {
		t.Fatalf("a refused query returned %q, want the empty string", normalized)
	}
}

// TestNormalizeQuery_Boundary pins the two edges of the byte bound at the
// default limit: 16 × 128 = 2048 bytes is the last length that is normalized, and
// one byte more is refused without normalizing.
func TestNormalizeQuery_Boundary(t *testing.T) {
	t.Parallel()

	at := strings.Repeat("a", maxQueryBytesPerRune*128)
	// At the boundary the query is normalized (and then refused for its rune
	// count, which is the second half of the function).
	if normalized, ok := normalizeQuery(at, 128); ok || len(normalized) != len(at) {
		t.Fatalf("%d bytes: ok=%v normalized length=%d, want it normalized and refused on runes", len(at), ok, len(normalized))
	}
	// One byte over and it is refused without being normalized, so nothing comes
	// back.
	over := at + "a"
	if normalized, ok := normalizeQuery(over, 128); ok || normalized != "" {
		t.Fatalf("%d bytes: ok=%v normalized=%q, want a refusal without normalizing", len(over), ok, normalized)
	}
}

// TestNormalizeQuery_RuneLimitStillApplies verifies the second half of the
// function: a query inside the byte bound but over the rune limit is refused
// after normalizing.
func TestNormalizeQuery_RuneLimitStillApplies(t *testing.T) {
	t.Parallel()

	// 129 ASCII runes: inside the byte bound, over the rune limit.
	if _, ok := normalizeQuery(strings.Repeat("a", 129), 128); ok {
		t.Fatal("a 129-rune query was accepted against a limit of 128")
	}
	// 128 decomposed Hangul syllables: 1152 bytes, 128 runes after NFC.
	hangul := strings.Repeat("\u1100\u1161\u11a8", 128)
	normalized, ok := normalizeQuery(hangul, 128)
	if !ok {
		t.Fatalf("%d bytes of decomposed Hangul (%d runes normalized) was refused", len(hangul), len([]rune(normalized)))
	}
}
