package gitops

// #521: the server's answer that a failed pull writes into the log and the
// spans is bounded, and a raw quote no longer ends the redaction.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	transport "github.com/go-git/go-git/v5/plumbing/transport"
)

// The bounds are documented (the redact.go comment and the CHANGELOG speak of
// a fixed length, never of a number); pin them so a change is a decision.
func TestBoundedErrorText_ConstantsPinned(t *testing.T) {
	if maxErrorTextHead != 256 || maxErrorTextTail != 256 || maxErrorTextBytes != 1024 {
		t.Fatalf("bounds changed from the pinned 256/256/1024: head=%d tail=%d limit=%d",
			maxErrorTextHead, maxErrorTextTail, maxErrorTextBytes)
	}
	if got, want := omissionMarker(1), "…[1 byte omitted]…"; got != want {
		t.Errorf("omissionMarker(1) = %q, want %q", got, want)
	}
	if got, want := omissionMarker(12345), "…[12345 bytes omitted]…"; got != want {
		t.Errorf("omissionMarker(12345) = %q, want %q", got, want)
	}
	// The keep-checkout destination budget is derived, not chosen: the fixed
	// framing plus the budget plus a 64-byte reserve fits the head, so the
	// inner message's start sits inside the head.
	framing := len(keepCheckoutFraming) - len("%s") - len("%v")
	if framing != 56 {
		t.Errorf("the keep-checkout framing is %d bytes, want 56", framing)
	}
	if keepCheckoutDestBudget != maxErrorTextHead-framing-64 {
		t.Errorf("the destination budget is %d, want %d", keepCheckoutDestBudget, maxErrorTextHead-framing-64)
	}
	if keepCheckoutDestBudget != 136 {
		t.Errorf("the destination budget changed from the pinned 136: %d", keepCheckoutDestBudget)
	}
}

func TestBoundedErrorText_Shape(t *testing.T) {
	// Below the limit: printable text is unchanged, no marker.
	small := strings.Repeat("a", maxErrorTextBytes)
	if got := boundedErrorText(small); got != small {
		t.Fatal("a message at the limit must be unchanged")
	}

	big := "HEAD" + strings.Repeat("x", 5000) + "TAIL"
	got := boundedErrorText(big)
	if len(got) > maxErrorTextBytes {
		t.Fatalf("bounded text is %d bytes, over the limit %d", len(got), maxErrorTextBytes)
	}
	if !strings.HasPrefix(got, "HEAD") {
		t.Error("the head is not kept")
	}
	if !strings.HasSuffix(got, "TAIL") {
		t.Error("the tail is not kept")
	}
	if n := strings.Count(got, "bytes omitted"); n != 1 {
		t.Errorf("the marker appears %d times, want once", n)
	}
	// The count is the bytes omitted from the input, and kept + omitted = input.
	omitted := len(big) - maxErrorTextHead - maxErrorTextTail
	if !strings.Contains(got, fmt.Sprintf("…[%d bytes omitted]…", omitted)) {
		t.Errorf("the marker does not state the omitted count %d: %q", omitted, got)
	}
	// Idempotent: the deferral path bounds the composed text a second time.
	if again := boundedErrorText(got); again != got {
		t.Error("boundedErrorText is not idempotent")
	}
}

func TestBoundedErrorText_RuneBoundary(t *testing.T) {
	// Two-byte runes positioned so the head cut (byte 256) and the tail start
	// (length-256) both land on a continuation byte.
	s := strings.Repeat("a", 255) + "é" + strings.Repeat("x", 600) + "é" + strings.Repeat("b", 255)
	if len(s) <= maxErrorTextBytes {
		t.Fatal("test input must be over the limit")
	}
	got := boundedErrorText(s)
	if !utf8.ValidString(got) {
		t.Fatal("the bounded text is not valid UTF-8")
	}
	if len(got) > maxErrorTextBytes {
		t.Fatalf("bounded text is %d bytes, over the limit %d", len(got), maxErrorTextBytes)
	}
	kept := 255 + 255 // both cuts step back one continuation byte
	omitted := len(s) - kept
	if !strings.Contains(got, fmt.Sprintf("…[%d bytes omitted]…", omitted)) {
		t.Errorf("omitted count = want %d in %q", omitted, got)
	}
	if !strings.HasPrefix(got, strings.Repeat("a", 255)) || !strings.HasSuffix(got, strings.Repeat("b", 255)) {
		t.Error("the kept ends are wrong")
	}
}

func TestBoundedErrorText_ControlCharsFiltered(t *testing.T) {
	// Over the limit: the printable filter runs before the cut.
	s := "HEAD" + strings.Repeat("x", 2000) + "\x1b[31mTAIL"
	if got := boundedErrorText(s); strings.ContainsRune(got, '\x1b') {
		t.Errorf("a control character survived the bound: %q", got)
	}
	// Below the limit the filter runs too, with the webhook echo's semantics:
	// non-printable runes are dropped, an invalid UTF-8 byte becomes U+FFFD,
	// and the growth the expansion can cause stays bounded. Convention: whole-
	// string equality for bare literals; strings.Contains is for text arriving
	// through CloneOrPull/go-git, whose framing must not be pinned here.
	ordinary := "clone https://git.example.com/o/r.git failed: authorization failed"
	tests := []struct{ name, in, want string }{
		{"NUL dropped", "ok\x00end", "okend"},
		{"ESC dropped, the rest kept", "a\x1b[31mb", "a[31mb"},
		{"bidi override dropped", "ok\u202End", "oknd"},
		{"invalid byte becomes U+FFFD", "ok\xffend", "ok\ufffdend"},
		{"printable text at the limit unchanged", strings.Repeat("a", maxErrorTextBytes), strings.Repeat("a", maxErrorTextBytes)},
		// The shrink pin: an over-limit input whose non-printables drop it
		// back under the limit comes back whole — the check after the filter stays.
		{"over-limit input shrinks back under", strings.Repeat("a\x00", 600), strings.Repeat("a", 600)},
		// The ordinary control: bare printable text comes back byte for byte.
		{"ordinary text unchanged", ordinary, ordinary},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := boundedErrorText(tt.in)
			if got != tt.want || !utf8.ValidString(got) {
				t.Errorf("boundedErrorText(%q) = %q, want %q (valid UTF-8: %v)", tt.in, got, tt.want, utf8.ValidString(got))
			}
		})
	}
	// The invalid-byte expansion can grow a sub-limit input past the limit
	// (two invalid bytes: 1022 raw, 1026 filtered): it is cut like any other,
	// and never over the limit.
	grow := strings.Repeat("a", maxErrorTextBytes-4) + "\xff\xff"
	if got := boundedErrorText(grow); len(got) > maxErrorTextBytes || !strings.Contains(got, "bytes omitted") {
		t.Errorf("the growth-case text is %d bytes, over the limit or uncut: %q", len(got), got)
	}
}

// A short server answer carrying a terminal escape: the escape is dropped and
// the printable remainder survives in the error text that reaches the log, the
// stored deferral reason and the spans.
func TestRedactedError_ShortAnswerControlCharsFiltered(t *testing.T) {
	body := "\x1b[1mboom"
	srv := answer403Server(t, body)
	p := discardPuller(t)
	_, err := p.CloneOrPull(context.Background(), srv.URL+"/o/r.git", "master", filepath.Join(t.TempDir(), "dst"))
	if err == nil {
		t.Fatal("expected a failed clone")
	}
	text := err.Error()
	if strings.ContainsRune(text, '\x1b') {
		t.Errorf("a terminal escape survived into the error text: %q", text)
	}
	if !strings.Contains(text, "[1mboom") {
		t.Errorf("the printable remainder of the answer did not survive: %q", text)
	}
}

// The redaction order through the real Error() path: the substitution step
// (printableErrorText — the probe against the deleted form, then the filter)
// runs BEFORE redactCredentials, so a control character or a line separator
// inside a URL cannot hide the URL from the patterns. Whole-string equality:
// bare literals.
func TestRedactedError_ControlSplitURLsAreRedacted(t *testing.T) {
	// The cut discriminator's input and exact output: a control-split
	// credential straddling the head cut of an over-limit message —
	// redacted whole, never a fragment.
	cutIn := "https:\x00//user:SECRET@" + strings.Repeat("h", 300) + "/" + strings.Repeat("x", 800)
	cutWant := "https://[REDACTED]@" + strings.Repeat("h", 237) + omissionMarker(608) + strings.Repeat("x", 256)
	tests := []struct{ name, in, want string }{
		{"NUL-split scheme", "https:\x00//user:SECRET@host/r", "https://[REDACTED]@host/r"},
		{"newline-split userinfo", "https://user:SE\nCRET@host/r", "https://[REDACTED]@host/r"},
		// A CR, LF or CRLF becomes a space, or is dropped when the text is
		// redacted — here the secret forces the drop — so the query match runs
		// to the end of the message: the split fragment is swallowed, not left.
		{"query-split swallowed whole", "Get \"https://host/r?access_token=SE\nCRET tail\": 403", "Get \"https://host/r?[REDACTED]"},
		// The accepted over-redaction: a query URL early in a multi-line error
		// swallows the lines after it. A restore-the-next-line edit fails here.
		{"multi-line query swallows following lines", "fetch failed: see https://host/r?token=abc\nsecond line of the error", "fetch failed: see https://host/r?[REDACTED]"},
		{"control-split credential over the limit", cutIn, cutWant},
		// The Error()-path legibility transform (#543): a CR, LF or CRLF becomes
		// a single space when the deleted form has nothing to redact.
		{"two-line join becomes one space", "remove posts/old.md: permission denied\nread /data/content/private: permission denied", "remove posts/old.md: permission denied read /data/content/private: permission denied"},
		{"CRLF becomes one space", "one\r\ntwo", "one two"},
		// The fail-closed probe: the deleted form has something to redact, so
		// the glued form wins and the credential never reaches the spaced form.
		{"newline-split scheme returns the glued form", "https:\n//user:SECRET@host/r", "https://[REDACTED]@host/r"},
		// Dropping the newline joins the two slashes into "://", so the
		// deleted form carries real userinfo and the probe fires.
		{"slash-split scheme returns the glued form", "https:/\n/user:pw@host", "https://[REDACTED]@host"},
		// The probe's query and fragment arms: these rows kill a probe
		// narrowed to userinfoPattern.MatchString(deleted) — under that mutant
		// the spaced form is returned and queryPattern cannot match it, so
		// both rows fail with the token in the clear.
		{"scheme-split query stays redacted", "https:\n//host/r?token=SECRET", "https://host/r?[REDACTED]"},
		{"scheme-split fragment stays redacted", "https:\n//host/r#SECRET", "https://host/r#[REDACTED]"},
		// The spaced form can gain a match the deleted form lacks (the
		// transform's doc states the reasoning).
		{"trailing line break after ? is still redacted", "fetch https://h/r?\n", "fetch https://h/r?[REDACTED]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactError(errors.New(tt.in)).Error(); got != tt.want {
				t.Errorf("redactError(%q).Error() = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// The bound runs on the SPACED text, not the deleted form: a mutant that
// bounded the deleted form would leave this message uncut (900 bytes), and
// the omitted count is the sharpest pin — 200 line breaks cross the limit by
// 200 bytes: 1100 raw, 900 deleted, 1100 spaced; the cut keeps 256+256 and
// omits 588. Not a table row: a 537-byte literal would bloat it.
func TestRedactedError_SpacedTextIsCut(t *testing.T) {
	in := strings.Repeat("a\n", 200) + strings.Repeat("a", 700)
	text := redactError(errors.New(in)).Error()
	if len(text) > maxErrorTextBytes {
		t.Fatalf("the text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
	}
	if n := strings.Count(text, "bytes omitted"); n != 1 {
		t.Fatalf("the marker appears %d times, want once", n)
	}
	if !strings.Contains(text, omissionMarker(588)) {
		t.Errorf("the text does not carry the omitted count 588: %d bytes", len(text))
	}
	if !strings.HasSuffix(text, strings.Repeat("a", 256)) {
		t.Error("the trailing a-run is not readable")
	}
}

// A raw quote typed into a URL must not end the redaction. One row per
// pattern: reverting any one of the three changes fails this test.
func TestRedactCredentials_RawQuoteDoesNotEndRedaction(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{
			"query",
			`dial failed: remote error: redirect to https://git.example.com/r?foo="bar&token=SUPERSECRET rest`,
			`dial failed: remote error: redirect to https://git.example.com/r?[REDACTED]`,
		},
		{
			"userinfo",
			`Get "https://u:p"w@host/r": EOF`,
			`Get "https://[REDACTED]@host/r": EOF`,
		},
		{
			"ambiguous",
			`remote: https://a?x="SEC@h/r`,
			`remote: https://[REDACTED]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactCredentials(tt.in); got != tt.want {
				t.Errorf("redactCredentials(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
}

// answer403Server answers every request with a 403 and the given body.
func answer403Server(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// hugeBody403Server answers with a 60 KB body that ends with ENDMARKER — the
// shape the bounded-error tests fail against.
func hugeBody403Server(t *testing.T) *httptest.Server {
	return answer403Server(t, strings.Repeat("x", 60_000)+"ENDMARKER")
}

// largeInner403Server answers with a 999-byte body: the composed inner
// message (the sentinel plus the body) is 1021 bytes — under the cut, so the
// bound returns it unchanged, and the re-bound is what bounds the composed
// keep-checkout line.
func largeInner403Server(t *testing.T) *httptest.Server {
	return answer403Server(t, strings.Repeat("x", 990)+"ENDMARKER")
}

// discardPuller returns a puller whose logs go nowhere.
func discardPuller(t *testing.T) *Puller {
	t.Helper()
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// existingCheckout clones a bare repository into dest, so a later CloneOrPull
// against a different remote fails with that checkout kept.
func existingCheckout(t *testing.T, p *Puller, dest string) {
	t.Helper()
	bare := newBareRepoWithCommit(t)
	if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
		t.Fatalf("first clone: %v", err)
	}
}

// keepCheckoutFailure fails a pull against a 403 server carrying the body,
// with the checkout at dest kept, and returns the server's URL and the error.
func keepCheckoutFailure(t *testing.T, dest string, srv *httptest.Server) (string, error) {
	t.Helper()
	p := discardPuller(t)
	existingCheckout(t, p, dest)
	_, err := p.CloneOrPull(context.Background(), srv.URL+"/o/r.git", "master", dest)
	return srv.URL, err
}

func TestRedactedError_ClonePathBoundsWholeLine(t *testing.T) {
	srv := hugeBody403Server(t)
	exp := setupGitopsTestTracer(t)
	p := discardPuller(t)
	_, err := p.CloneOrPull(context.Background(), srv.URL+"/o/r.git", "main", filepath.Join(t.TempDir(), "dst"))
	if err == nil {
		t.Fatal("expected a failed clone")
	}
	text := err.Error()
	if len(text) > maxErrorTextBytes {
		t.Fatalf("the error text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
	}
	if !errors.Is(err, transport.ErrAuthorizationFailed) {
		t.Errorf("errors.Is lost the sentinel through the bound: %v", err)
	}
	if !strings.Contains(text, "authorization failed") {
		t.Error("the sentinel is not readable")
	}
	if !strings.Contains(text, "ENDMARKER") {
		t.Error("the end of the server's answer is not readable")
	}
	if strings.Contains(text, strings.Repeat("x", 1000)) {
		t.Error("the body is still in the error text")
	}
	if n := strings.Count(text, "bytes omitted"); n != 1 {
		t.Errorf("the marker appears %d times, want once", n)
	}
	spans := spanText(exp)
	if strings.Contains(spans, strings.Repeat("x", 1000)) {
		t.Error("a span carries the unbounded body")
	}
	if !strings.Contains(spans, "bytes omitted") {
		t.Error("no span carries the bounded text")
	}
}

// The keep-checkout message with long destinations. The re-bound in
// CloneOrPull is load-bearing: the inner message can be up to the limit un
// cut (a server answer below the cut threshold), so the composed line can
// exceed the limit even with the elided destination. The elision is head
// hygiene — it keeps the inner message's start inside the head — and the
// re-bound is the bound on the whole line.
func TestKeepCheckoutError_LongDestinations(t *testing.T) {
	t.Run("short destination", func(t *testing.T) {
		_, err := keepCheckoutFailure(t, filepath.Join(t.TempDir(), "dst"), hugeBody403Server(t))
		if err == nil {
			t.Fatal("expected a failed pull")
		}
		if !errors.Is(err, errCheckoutKept) {
			t.Errorf("errors.Is lost errCheckoutKept through the bound: %v", err)
		}
		text := err.Error()
		if len(text) > maxErrorTextBytes {
			t.Fatalf("the error text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
		}
		if !strings.Contains(text, "authorization failed") {
			t.Error("the inner sentinel is not readable")
		}
		if strings.Contains(text, strings.Repeat("x", 1000)) {
			t.Error("the body is still in the error text")
		}
	})

	t.Run("long last element", func(t *testing.T) {
		baseDir := t.TempDir()
		longElem := strings.Repeat("d", 250)
		_, err := keepCheckoutFailure(t, filepath.Join(baseDir, longElem), hugeBody403Server(t))
		if err == nil {
			t.Fatal("expected a failed pull")
		}
		if !errors.Is(err, errCheckoutKept) {
			t.Fatalf("errors.Is lost errCheckoutKept: %v", err)
		}
		text := err.Error()
		if len(text) > maxErrorTextBytes {
			t.Fatalf("the error text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
		}
		if strings.Contains(text, strings.Repeat("x", 1000)) {
			t.Error("the body is still in the error text")
		}
		// The elision keeps the last element, capped to the budget, and drops
		// the long directory part.
		elem := "/" + longElem
		keep := keepCheckoutDestBudget - len("…")
		want := "…" + elem[len(elem)-keep:]
		if !strings.Contains(text, want) {
			t.Error("the destination is not elided to its capped last element")
		}
		if len(want) != keepCheckoutDestBudget {
			t.Errorf("the capped element is %d bytes, want %d", len(want), keepCheckoutDestBudget)
		}
		if strings.Contains(text, baseDir) {
			t.Error("the directory part of the destination is still in the message")
		}
	})

	t.Run("long path, short last element", func(t *testing.T) {
		exp := setupGitopsTestTracer(t)
		longDir := strings.Repeat("seg/", 75) // 300 bytes of directory
		// The 999-byte body keeps the inner message un cut, so the composed
		// text is over the limit and genuinely cut — the head logic below is
		// exercised, not skipped.
		url, err := keepCheckoutFailure(t, filepath.Join(t.TempDir(), longDir, "dst"), largeInner403Server(t))
		if err == nil {
			t.Fatal("expected a failed pull")
		}
		text := err.Error()
		// The elided destination: the last element stays, the long directory part is gone.
		if !strings.Contains(text, "…/dst") {
			t.Error("the destination is not elided to its last element")
		}
		if strings.Contains(text, strings.Repeat("seg/", 10)) {
			t.Error("the long directory part is still in the message")
		}
		// The inner sentinel is in the head, not in the omitted middle.
		if i := strings.Index(text, "authorization failed"); i < 0 || i >= maxErrorTextHead {
			t.Errorf("the sentinel is not in the head (index %d of %d): %.120s", i, maxErrorTextHead, text)
		}
		// The host is readable on the pull span.
		if !strings.Contains(spanText(exp), SanitizeURL(url)) {
			t.Error("the pull span does not carry the repository URL")
		}
		if len(text) > maxErrorTextBytes {
			t.Fatalf("the error text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
		}
		if n := strings.Count(text, "bytes omitted"); n != 1 {
			t.Errorf("the composed text is not cut (marker count %d): %d bytes", n, len(text))
		}
	})
}

// The destination budget is in FILTERED bytes (#543): a destination at the
// budget that carries an invalid byte grows past it under the printable
// filter, so the filter runs at the top of keepCheckoutDest and the rendered
// destination still fits the budget after the filter. Removing that line
// fails this test: the raw destination is kept and filters to budget+2.
func TestKeepCheckoutDest_InvalidByte(t *testing.T) {
	dest := strings.Repeat("a", keepCheckoutDestBudget-1) + "\xff"
	if got := printableOnly(keepCheckoutDest(dest)); len(got) > keepCheckoutDestBudget {
		t.Errorf("the filtered destination is %d bytes, over the budget %d: %q", len(got), keepCheckoutDestBudget, got)
	}
}

// The re-bound is load-bearing: the inner message can be up to the limit un
// cut (a server answer below the cut threshold), so the composed keep-checkout
// line can exceed the limit even with the elided destination. Reverting the
// re-bound in CloneOrPull fails this test.
func TestKeepCheckoutError_LargeInnerBounded(t *testing.T) {
	srv := largeInner403Server(t)
	dest := filepath.Join(t.TempDir(), strings.Repeat("seg/", 50), "content")
	_, err := keepCheckoutFailure(t, dest, srv)
	if err == nil {
		t.Fatal("expected a failed pull")
	}
	text := err.Error()
	if len(text) > maxErrorTextBytes {
		t.Fatalf("the error text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
	}
	if n := strings.Count(text, "bytes omitted"); n != 1 {
		t.Errorf("the marker appears %d times, want once", n)
	}
	if i := strings.Index(text, "authorization failed"); i < 0 || i >= maxErrorTextHead {
		t.Errorf("the sentinel is not in the head (index %d of %d)", i, maxErrorTextHead)
	}
	if !strings.Contains(text, "ENDMARKER") {
		t.Error("the answer's end is not readable")
	}
	if !errors.Is(err, errCheckoutKept) {
		t.Error("errors.Is lost errCheckoutKept")
	}
	if !errors.Is(err, transport.ErrAuthorizationFailed) {
		t.Error("errors.Is lost the sentinel")
	}
	// The fixture really exercises the re-bound: the un-rebounded
	// keep-checkout text is over the limit.
	var kc *keepCheckoutError
	if !errors.As(err, &kc) {
		t.Fatal("errors.As lost keepCheckoutError")
	}
	if len(kc.Error()) <= maxErrorTextBytes {
		t.Fatalf("the fixture does not exercise the re-bound: the un-rebounded text is %d bytes", len(kc.Error()))
	}
}

// The destination budget boundary: at the budget the full destination is
// kept, over it the destination is elided, and for every destination the
// sentinel sits fully inside the head of the cut text. Reverting the budget
// to a larger value fails the elision assertions.
func TestKeepCheckoutError_DestBudgetBoundaries(t *testing.T) {
	srv := largeInner403Server(t)
	for _, n := range []int{keepCheckoutDestBudget - 1, keepCheckoutDestBudget, keepCheckoutDestBudget + 1} {
		base := t.TempDir()
		if n-len(base)-1 <= 0 {
			t.Fatalf("the temp dir (%d bytes) is too long for a %d-byte destination", len(base), n)
		}
		dest := filepath.Join(base, strings.Repeat("p", n-len(base)-1))
		if len(dest) != n {
			t.Fatalf("the destination is %d bytes, want %d", len(dest), n)
		}
		_, err := keepCheckoutFailure(t, dest, srv)
		if err == nil {
			t.Fatal("expected a failed pull")
		}
		text := err.Error()
		if len(text) > maxErrorTextBytes {
			t.Fatalf("a %d-byte destination: the text is %d bytes, over the limit", n, len(text))
		}
		sentinel := "authorization failed: "
		i := strings.Index(text, sentinel)
		if i < 0 {
			t.Fatal("the sentinel is not readable")
		}
		if i+len(sentinel) > maxErrorTextHead {
			t.Errorf("a %d-byte destination: the sentinel is not fully inside the head (index %d)", n, i)
		}
		if n <= keepCheckoutDestBudget {
			if !strings.Contains(text, dest) {
				t.Errorf("a %d-byte destination is not kept whole", n)
			}
		} else {
			if !strings.Contains(text, "…") {
				t.Errorf("a %d-byte destination is not elided", n)
			}
			if strings.Contains(text, base) {
				t.Errorf("a %d-byte destination is not elided: the base is still in the text", n)
			}
		}
	}

	t.Run("long last element is capped", func(t *testing.T) {
		base := t.TempDir()
		longElem := strings.Repeat("d", 250)
		_, err := keepCheckoutFailure(t, filepath.Join(base, longElem), largeInner403Server(t))
		if err == nil {
			t.Fatal("expected a failed pull")
		}
		text := err.Error()
		elem := "/" + longElem
		keep := keepCheckoutDestBudget - len("…")
		want := "…" + elem[len(elem)-keep:]
		if !strings.Contains(text, want) {
			t.Error("the destination element is not capped to the budget")
		}
		if len(want) != keepCheckoutDestBudget {
			t.Errorf("the capped element is %d bytes, want %d", len(want), keepCheckoutDestBudget)
		}
		sentinel := "authorization failed: "
		if i := strings.Index(text, sentinel); i < 0 || i+len(sentinel) > maxErrorTextHead {
			t.Errorf("the sentinel is not fully inside the head (index %d)", i)
		}
	})
}

// The whole recorded line, not only err.Error(): the sync worker's
// pull-failed line with a real puller against a huge answer.
func TestSyncWorker_PullFailedLineBounded(t *testing.T) {
	srv := hugeBody403Server(t)

	logs := &strings.Builder{}
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	w := newSyncWorker("poll", func() error { return nil }, slog.New(slog.NewTextHandler(logs, nil)), 0)
	dest := t.TempDir()
	w.SetPuller(p, srv.URL+"/o/r.git", "main", dest)

	w.runOnce(context.Background(), "poll")

	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "action=rescan_skipped") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no pull-failed line in:\n%s", logs.String())
	}
	if len(line) > 2048 {
		t.Fatalf("the whole line is %d bytes:\n%s", len(line), line)
	}
	if !strings.Contains(line, "bytes omitted") {
		t.Error("the line does not carry the bounded error")
	}
	if strings.Contains(line, strings.Repeat("x", 1000)) {
		t.Error("the line carries the unbounded body")
	}
}

// The stored deferral reason: the huge failure's bounded reason is stored,
// and a deferred tick replays it bounded, with the reason's tail and the
// next-attempt time readable, and exactly one marker — the second
// redaction+bound pass must not cut the already-bounded text.
func TestDownloadDeferred_BoundedStoredReason(t *testing.T) {
	srv := hugeBody403Server(t)
	p := discardPuller(t)
	url := srv.URL + "/o/r.git"
	dest := filepath.Join(t.TempDir(), "dst")
	if _, err := p.CloneOrPull(context.Background(), url, "main", dest); err == nil {
		t.Fatal("the first attempt should fail")
	}

	_, err := p.CloneOrPull(context.Background(), url, "main", dest)
	if err == nil {
		t.Fatal("expected a deferral")
	}
	var deferred *downloadDeferredError
	if !errors.As(err, &deferred) {
		t.Fatalf("errors.As lost downloadDeferredError: %v", err)
	}
	if !errors.Is(err, errDownloadDeferred) {
		t.Error("errors.Is lost errDownloadDeferred")
	}
	text := err.Error()
	if len(text) > maxErrorTextBytes {
		t.Fatalf("the deferred text is %d bytes, over the limit %d", len(text), maxErrorTextBytes)
	}
	if !strings.Contains(text, "ENDMARKER") {
		t.Error("the stored reason's tail is gone")
	}
	if !strings.Contains(text, "next attempt no earlier than") {
		t.Error("the next-attempt time is gone")
	}
	if n := strings.Count(text, "bytes omitted"); n != 1 {
		t.Errorf("the marker appears %d times, want once (the second pass must not cut)", n)
	}
}

// The worker's deferral line with a reason at its maximum size: the line
// stays bounded and carries the reason's tail, the fixed text and the next
// attempt — and no second marker from the re-wrap.
func TestSyncWorker_DeferralLineBounded(t *testing.T) {
	reason := boundedErrorText("HEAD" + strings.Repeat("x", 5000) + "ENDMARKER")
	if len(reason) < maxErrorTextHead {
		t.Fatalf("the reason is not at its maximum size: %d bytes", len(reason))
	}

	logs := &strings.Builder{}
	w := newSyncWorker("poll", func() error { return nil }, slog.New(slog.NewTextHandler(logs, nil)), 0)
	next := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	dest := t.TempDir()
	// The stub .git takes the ERROR arm ("there is no checkout to serve"),
	// the longer of the two deferral lines: the bound must hold there too.
	must(t, os.Mkdir(filepath.Join(dest, ".git"), 0o750))
	w.SetPuller(&funcPuller{pull: func(context.Context, int64) (bool, error) {
		return false, &downloadDeferredError{reason: reason, nextTry: next, wait: time.Hour}
	}}, "https://example.com/repo.git", "main", dest)

	w.runOnce(context.Background(), "poll")

	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "action=download_deferred") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no deferral line in:\n%s", logs.String())
	}
	if len(line) > 2048 {
		t.Fatalf("the whole line is %d bytes:\n%s", len(line), line)
	}
	if !strings.Contains(line, "gitops: download deferred after repeated failures") {
		t.Error("the line does not carry the sentinel text")
	}
	if !strings.Contains(line, "next_attempt") {
		t.Error("the line does not name the next attempt")
	}
	if !strings.Contains(line, "ENDMARKER") {
		t.Error("the stored reason's tail is gone from the line")
	}
	if n := strings.Count(line, "bytes omitted"); n != 1 {
		t.Errorf("the marker appears %d times in the line, want once", n)
	}
}

// The connect-refused shape, run for real: go-git's client error carries the
// URL's query (go puts ?service=git-upload-pack on every info/refs request),
// and under the raw-quote rule the cause after the closing quote is swallowed
// with it. The host and the operation stay in the head; this is the accepted
// trade-off, pinned.
func TestRedactedError_ConnectRefusedShape(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	must(t, ln.Close())

	p := discardPuller(t)
	url := fmt.Sprintf("https://127.0.0.1:%d/o/r.git", port)
	_, err = p.CloneOrPull(context.Background(), url, "main", filepath.Join(t.TempDir(), "dst"))
	if err == nil {
		t.Fatal("expected a failed clone")
	}
	text := err.Error()
	t.Logf("connect-refused error text: %s", text)
	if !strings.Contains(text, "127.0.0.1") {
		t.Error("the host is not readable")
	}
	if !strings.Contains(text, `Get "https://`) {
		t.Error("the operation and the quoted URL are not readable")
	}
	if strings.Contains(text, "connection refused") {
		t.Error("the cause survived the raw-quote rule; the pinned trade-off changed")
	}
}
