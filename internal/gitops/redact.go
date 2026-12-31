package gitops

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
)

// The bound on the error text a redactedError prints (#521).
//
// The printable filter (the webhook echo's filter, so control characters,
// bidi overrides and invalid UTF-8 cannot reach a log line) runs at every
// length, before the bound. maxErrorTextBytes is the length at which a
// message is cut: at or below it the text is not cut, and printable-only
// text at or below the limit is returned unchanged, the filter being the
// identity on printable text. Above it the message keeps its first
// maxErrorTextHead bytes and its last maxErrorTextTail bytes, with the
// omission marker between them. The cut runs after the redaction and the
// filter, never before: a cut taken first could remove the "@" of a
// credential or the closing quote of a formatted URL and expose what the
// redaction would have removed.
//
// Why both ends. go-git's NewErr (transport/http/common.go) formats a failed
// HTTP request as "<sentinel>: <the server's answer>" — sentinel FIRST, the
// answer after — while a dial, handshake or transport error instead ends with
// its cause ("… connect: connection refused"). The head keeps the operation,
// the URL host and a leading sentinel; the tail keeps a trailing cause. A cut
// from one end alone would lose one of the two.
//
// The headroom above maxErrorTextHead+maxErrorTextTail is deliberate: the
// deferral path stores the bounded reason and deferDownload re-wraps the
// composed deferred text (framing of roughly 110 bytes) in redactError again,
// so the limit must stay above N + M + len(marker) + ~250 bytes or the second
// pass would cut the already-bounded text a second time. The Error()-path
// substitution keeps a byte per CR, LF or CRLF the old filter dropped —
// unbounded in the number of them — so a message just under the limit can
// cross the cut; fail-closed, consistent with #542.
const (
	maxErrorTextBytes = 1024 // the whole message stays at or below this
	maxErrorTextHead  = 256  // bytes kept from the start
	maxErrorTextTail  = 256  // bytes kept from the end
)

// omissionMarker is the confirmed marker contract: exactly "…[N bytes
// omitted]…" ("…[1 byte omitted]…" for one byte), N the count of bytes
// omitted from the filtered text in decimal. It is plain fixed text, appears
// once between the kept head and the kept tail, and is never itself cut.
func omissionMarker(omitted int) string {
	if omitted == 1 {
		return "…[1 byte omitted]…"
	}
	return fmt.Sprintf("…[%d bytes omitted]…", omitted)
}

// boundedErrorText bounds an ALREADY-redacted error message: see the constants
// above. It does not redact; the caller passes redactCredentials output. The
// printable filter runs at every length, before the bound; the cut lands on a
// UTF-8 rune boundary at both ends, so the result is valid UTF-8, and the
// omitted count plus the kept bytes equals the length of the FILTERED text,
// which can be shorter than the input (a dropped control character) or
// longer (an invalid UTF-8 byte becomes a three-byte U+FFFD).
func boundedErrorText(s string) string {
	// The filter runs before the length check, so a message at or below the
	// limit is cleaned too. The check stays after the filter: filtering can
	// grow the text — each invalid UTF-8 byte becomes a three-byte U+FFFD —
	// so a sub-limit input can cross the limit and be cut, and a filtered
	// text that shrank back under it is returned whole.
	s = printableOnly(s)
	if len(s) <= maxErrorTextBytes {
		return s
	}

	head := maxErrorTextHead
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tail := len(s) - maxErrorTextTail
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}

	kept := s[:head] + s[tail:]
	return s[:head] + omissionMarker(len(s)-len(kept)) + s[tail:]
}

// printableOnly keeps only printable runes, so control and format characters
// (terminal escapes, bidi overrides, zero-width joiners) never reach the line
// or the header, and an invalid UTF-8 byte becomes U+FFFD. Callers: the
// webhook echo (truncatedEcho) and the bounded error text (boundedErrorText),
// each at every length before their cut; the failed-pull error text
// (printableErrorText), before redaction — twice, once for the probe and once
// for the spaced form; and keepCheckoutDest, before its budget check, so the
// elision arithmetic is in filtered bytes.
func printableOnly(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// userinfoPattern matches the userinfo section of a URL embedded anywhere in
// free text, e.g. "https://user:token@host/…" inside a go-git error message.
// The class admits '@', "?" and "#": unlike in url.Parse, the userinfo
// runs to the last '@' before the path; a password containing an unescaped
// '@' is therefore redacted in full. Whitespace is admitted too, so a
// password with an unescaped space is not cut short; the match stops at a
// path '/' or a line break. A raw '"' does not end the match (#521): the
// cost is that text after the closing quote of a %q-formatted URL is
// swallowed to the end of the line as well.
var userinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^/\r\n\\]|\\.)*@`)

// ambiguousPattern matches a URL with "?" or "#" before the first "/" and a later
// "@": userinfo and query cannot be told apart, so everything after "://" goes.
// A raw '"' does not end the match (#521), as in the other two patterns.
var ambiguousPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^/?#\r\n\\]|\\.)*[?#](?:[^\r\n\\]|\\.)*@(?:[^\r\n\\]|\\.)*`)

// queryPattern matches a URL's query or fragment in free text, after group 1.
// It runs to a line break, spaces included, because a server can redirect to
// anything — true for the raw-input callers, panicText and panicStackText,
// which redact unfiltered text. For redactedError text the line breaks are
// replaced by a space (dropped where redaction needs it), so the match runs
// to the end of the message. A raw '"' does not end the match (#521): a
// quote typed into an unquoted URL must not end the redaction and leave the
// text after it in the clear; the cost is that the text after the closing
// quote of a %q-formatted URL is swallowed to the end of the line as well. An
// escaped \" (the %q form of a quote inside the URL) still does not end it,
// via \\".
var queryPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://(?:[^?#\r\n\\]|\\.)*[?#])(?:[^\r\n\\]|\\.)+`)

// redactCredentials removes userinfo, query and fragment of the "scheme://" URLs.
func redactCredentials(s string) string {
	s = ambiguousPattern.ReplaceAllString(s, "${1}[REDACTED]")
	s = userinfoPattern.ReplaceAllString(s, "${1}[REDACTED]@")
	return queryPattern.ReplaceAllString(s, "${1}[REDACTED]")
}

// redactedError wraps an error so that Error() never exposes URL credentials
// and stays bounded, while errors.Is / errors.As still see the original chain.
type redactedError struct{ err error }

// Error returns the redacted, bounded text, in the order filter → redact →
// bound/cut, and the order is load-bearing: a control character inside a URL
// hides the URL from the three redaction patterns, and the filter would
// reassemble the credential into one contiguous string with no redaction over
// it; the filter step (printableErrorText) runs first, so the patterns see
// the URL. In that step a CR, LF or CRLF becomes a single space in the common
// case, and is dropped in the fallback where the deleted form has something
// to redact — so a query match still runs to the END OF THE MESSAGE: a query
// URL early in a multi-line error swallows the lines after it, and a stored
// deferral reason ending with a query-redacted URL takes the same swallow on
// the second pass: the "; next attempt no earlier than <time>" tail is lost
// from the error text, while the worker still names the time in its separate
// next_attempt and retry_in_ms log fields. The substitution and the filter
// are part of the redacted-text contract: any new carrier of error text must
// route through redactError. The panic paths are raw-input carriers outside
// this contract: `panicText` redacts and then filters — the order #557 tracks
// — while `panicStackText` redacts and bounds the stack without the printable
// filter; the stack carries no panic value and no server text, and #557
// triaged it as not needing one. The filter inside boundedErrorText is then
// the identity on this text. Unwrap is untouched, so the sentinel chain still
// works through it, and the text is not memoised: Error may run concurrently.
func (e *redactedError) Error() string {
	return boundedErrorText(redactCredentials(printableErrorText(e.err.Error())))
}

// lineBreakReplacer: CR, LF or CRLF to a single space (#543); CRLF first, so
// it maps to one space.
var lineBreakReplacer = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// printableErrorText is the Error()-path legibility transform (#543), used
// only by redactedError.Error(): a CR, LF or CRLF becomes a single space, so
// joined multi-line errors stay readable, and the result still passes the
// printable filter. printableOnly is deliberately unchanged: the webhook echo
// (#457) pins its drop. The probe is fail-closed: a space is admitted inside
// all three redaction pattern classes and only breaks the contiguous
// scheme:// prefix, so a match the spaced form loses is one the deleted form
// still has; the deleted form is checked first — if it has anything to
// redact, the credential-exposing deletion wins and the glued form is
// returned, as today's filter leaves it; otherwise the spaced form is
// returned, and a space satisfies queryPattern's one-character minimum, so
// the spaced form can gain a match the deleted form lacks — over-redaction,
// which fails closed (the claim is one-directional, not a two-way subset).
func printableErrorText(raw string) string {
	deleted := printableOnly(raw)
	if redactCredentials(deleted) != deleted {
		return deleted
	}
	return printableOnly(lineBreakReplacer.Replace(raw))
}
func (e *redactedError) Unwrap() error { return e.err }

// redactError returns err wrapped so its message has passed redactCredentials
// and is bounded by boundedErrorText. go-git includes the full request URL
// (userinfo included) in transport errors, so every error that can carry a
// server or transport answer must pass through here before it is logged,
// returned, or recorded on a span.
func redactError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*redactedError); ok {
		return err
	}
	return &redactedError{err: err}
}

// splitHTTPCredentials removes userinfo from an http(s) repo URL and returns
// it as BasicAuth so the credential is never handed to go-git as part of the
// URL (where it would appear in errors and be persisted in .git/config).
// Non-HTTP URLs and URLs without userinfo are returned unchanged with nil auth.
func splitHTTPCredentials(raw string) (string, transport.AuthMethod) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw, nil
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "https" {
		return raw, nil
	}
	pass, _ := u.User.Password()
	auth := &http.BasicAuth{Username: u.User.Username(), Password: pass}
	u.User = nil
	return u.String(), auth
}

// updateSavedRemotes brings the checkout's saved remote URLs up to date in one
// write. When newOrigin is non-empty it makes the origin's URL list exactly that
// one entry: both go-git versions fetch URLs[0], and replacing the whole list is the
// only shape they write back unchanged. A second url entry is dropped from the list
// deliberately — nothing fetches from it, and keeping it lets go-git reorder the
// list so a different URL ends up in position 0. An operator's pushurl line is left
// where it is: go-git keeps that option in .git/config and reads it back into the
// URL list, so it survives a rewrite that cleans the origin. When scrub is true,
// credentials are removed from every remote's http(s) URL entries, origin's
// included.
//
// The caller verifies the result by reading the config back: go-git writes the
// pre-rewrite URLs when an insteadOf rule matches, and a pushurl keeps its own line,
// so a successful write can still leave a credential on disk.
func updateSavedRemotes(repo *git.Repository, newOrigin string, scrub bool) (bool, error) {
	cfg, err := repo.Config()
	if err != nil {
		return false, err
	}
	changed := false
	if newOrigin != "" {
		if rc, ok := cfg.Remotes["origin"]; ok {
			if len(rc.URLs) != 1 || rc.URLs[0] != newOrigin {
				rc.URLs = []string{newOrigin}
				changed = true
			}
		}
	}
	if scrub {
		for _, rc := range cfg.Remotes {
			for i, u := range rc.URLs {
				if clean, auth := splitHTTPCredentials(u); auth != nil {
					rc.URLs[i] = clean
					changed = true
				}
			}
		}
	}
	if !changed {
		return false, nil
	}
	return true, repo.SetConfig(cfg)
}
