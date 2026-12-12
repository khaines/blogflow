package handlers_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestSearchHandler_OverLongQueryRejectedByByteLength verifies that a query
// far past the rune limit is rejected on its raw byte length, before it is
// NFC-normalized or tokenized (the cheap-request hardening in #313).
func TestSearchHandler_OverLongQueryRejectedByByteLength(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)

	// Well over 4*max_query_length (128 -> 512 bytes) and also far over
	// max_query_terms, so the length check must win.
	long := strings.Repeat("word ", 200_000) // 1 MB
	rec := doSearch(t, deps, "/search?q="+url.QueryEscape(long))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "too long") {
		t.Fatalf("expected the length validation message, got %q", body)
	}
	if strings.Contains(body, "too complex") {
		t.Fatal("over-long query was term-counted before the length check")
	}
	// Only a bounded prefix of the rejected query may be echoed back, so a
	// rejected request cannot force a megabyte-scale render.
	if len(body) > 16*1024 {
		t.Fatalf("rejected-query response is %d bytes; the query echo is not bounded", len(body))
	}
	if !strings.Contains(body, "…") {
		t.Fatal("expected the echoed query to be marked as truncated")
	}
}

// TestSearchHandler_ByteLengthDoesNotRejectMultibyteQueryWithinRuneLimit
// verifies that a query whose byte length exceeds max_query_length (rune limit)
// but whose rune count fits is still served.
func TestSearchHandler_ByteLengthDoesNotRejectMultibyteQueryWithinRuneLimit(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)

	// 128 runes of a 2-byte character = 256 bytes: under 4*128, exactly at the
	// rune limit. Tokenizes to one term => no results, but not a 400.
	q := strings.Repeat("é", 128)
	rec := doSearch(t, deps, "/search?q="+url.QueryEscape(q))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a query within the rune limit (body %q)", rec.Code, rec.Body.String())
	}
}

// TestSearchHandler_RuneLimitStillEnforcedAfterByteCheck verifies the exact
// rune-length validation still applies when the byte pre-check does not fire.
func TestSearchHandler_RuneLimitStillEnforcedAfterByteCheck(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)

	// 129 runes (258 bytes) is over the 128-rune limit but under 512 bytes.
	q := strings.Repeat("é", 129)
	rec := doSearch(t, deps, "/search?q="+url.QueryEscape(q))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %q)", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	if !strings.Contains(rec.Body.String(), "too long") {
		t.Fatal("expected the length validation message")
	}
}

// TestSearchHandler_ComposedQueryServedNormally verifies that a short query in
// decomposed form (which NFC re-composes) is still validated on its normalized
// rune count and served.
func TestSearchHandler_ComposedQueryServedNormally(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)

	// "cafe" + combining acute, decomposed; searches for café.
	rec := doSearch(t, deps, "/search?q="+url.QueryEscape("cafe\u0301"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
}

// TestSearchHandler_EmptyQueryStillLanding verifies the byte pre-check does not
// disturb the empty/whitespace landing form.
func TestSearchHandler_EmptyQueryStillLanding(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)

	for _, target := range []string{"/search", "/search?q=", "/search?q=%20%20"} {
		rec := doSearch(t, deps, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", target, rec.Code)
		}
	}
}

// TestSearchHandler_TooLongQueryEchoIsEscaped verifies the bounded echo is
// still HTML-escaped by the template.
func TestSearchHandler_TooLongQueryEchoIsEscaped(t *testing.T) {
	deps := searchDeps(t, true, sampleCorpus()...)

	q := "<script>" + strings.Repeat("x", 20_000)
	rec := doSearch(t, deps, "/search?q="+url.QueryEscape(q))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>") {
		t.Fatal("rejected query was echoed unescaped")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatal("expected the escaped prefix of the rejected query")
	}
}
