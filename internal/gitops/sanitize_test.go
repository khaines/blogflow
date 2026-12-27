package gitops

import (
	"log/slog"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// This file is the contract for SanitizeURL. The guarantee is fail-closed: for a
// value that the config check accepts, the output never contains any part of its
// credential, query or fragment, nor an scp-style user other than "git"; anything that cannot be proven safe is redacted. The exact table pins the shapes
// operators see; the property test pins the guarantee over every input shape we know
// of; the fuzz targets are the same oracles over arbitrary input, and CI runs their
// seeds only (never -fuzz).

// sanitizeUnchangedCarries is every input that carries no credential, query or
// fragment, so it has to come back byte for byte.
var sanitizeUnchangedCarries = []string{
	"https://github.com/org/repo.git",
	"git@h:o/r.git",
	"ssh://h/r%231.git",
	"/srv/repo",
	"./repo",
	`C:\a`,
	"file:///srv/repo",
	"host:path",
	"",
}

// sanitizeStrippedCarries maps a hierarchical URL whose userinfo, query or
// fragment must be cleared to its exact expected output. The scheme, host and port
// stay readable, which is what makes a log line usable.
var sanitizeStrippedCarries = map[string]string{ //nolint:gosec // G101: test fixtures, not credentials
	"https://tok@h/o/r.git":                  "https://h/o/r.git",
	"https://u:p@h/o/r.git?access_token=x#f": "https://h/o/r.git",
	"ssh://git@h:22/o/r.git":                 "ssh://h:22/o/r.git",
	"https://h/r?":                           "https://h/r",
	"https://h/r#":                           "https://h/r",
	"https://h/r?access_token=x":             "https://h/r",
	"https://h/r#frag":                       "https://h/r",
	"https://h/r%3Faccess_token=x":           "https://h/r",
	"http://h/r%23x":                         "http://h/r",
	"deploy@h:o/r.git":                       "[REDACTED]@h:o/r.git",
	"Git@h:o/r.git":                          "[REDACTED]@h:o/r.git",
	"github_x@h:o/r.git":                     "[REDACTED]@h:o/r.git",
	"mygit@h:o/r.git":                        "[REDACTED]@h:o/r.git",
}

// sanitizeRedactedCarries is every input the function cannot prove safe, so it
// returns the fixed placeholder and keeps nothing of the input. Several of these are
// unusual local paths or host:path strings that over-redaction costs readability
// on; that cost is deliberate, see the SanitizeURL doc comment.
var sanitizeRedactedCarries = []string{ //nolint:gosec // G101: test fixtures, not credentials
	// An unscpable password, with and without a stray delimiter in it.
	"user:pw@h:o/r.git",
	"user:p#w@h:o/r.git",
	"user:pa?ss@h:o/r.git",
	"user:p/w@h:o/r.git",
	"user:pw@h:o/r@x",
	"git@h:o/r.git?x=S",
	"user:/pw@h:o/r",
	// Local and host:path strings that carry an "@".
	`C:\a@b`,
	"/srv/a:b@c",
	"./a:b@c",
	"@",
	"x:@",
	"git@[::1]:o/r",
	// A leading space defeats the hierarchical parse.
	" https://u:pw@h/r",
}

// sanitizeAmbiguousCarries are the "scheme://" shapes whose userinfo cannot be
// located, so the scheme is kept and the rest replaced by the placeholder.
var sanitizeAmbiguousCarries = []string{ //nolint:gosec // G101: test fixtures, not credentials
	"https://u:bad%zz" + testSecret + "@github.com/o/r.git",
	"https://u:p@ss%zz" + testSecret + "@github.com/o/r.git",
	// A userinfo-looking authority with no userinfo: the scheme is kept, the rest
	// is redacted. Branch 1 is unchanged by the contract, and its own oracle only
	// requires the placeholder suffix.
	"https://user:12#w@host",
	"https://user:12?x@host",
}

// TestSanitizeURL_Table pins the exact output for the shapes an operator sees:
// what stays readable, what is stripped, and what is redacted.
func TestSanitizeURL_Table(t *testing.T) {
	t.Parallel()

	for _, in := range sanitizeUnchangedCarries {
		if got := SanitizeURL(in); got != in {
			t.Errorf("SanitizeURL(%q) = %q, want it unchanged", in, got)
		}
	}

	for in, want := range sanitizeStrippedCarries {
		if got := SanitizeURL(in); got != want {
			t.Errorf("SanitizeURL(%q) = %q, want %q", in, got, want)
		}
	}

	for _, in := range sanitizeRedactedCarries {
		if got := SanitizeURL(in); got != unparseableURLPlaceholder {
			t.Errorf("SanitizeURL(%q) = %q, want exactly the placeholder %q", in, got, unparseableURLPlaceholder)
		}
	}

	for _, in := range append(sanitizeAmbiguousCarries, ambiguousCredentialURLs...) {
		got := SanitizeURL(in)
		if strings.Contains(got, testSecret) {
			t.Errorf("SanitizeURL(%q) leaked the credential: %q", in, got)
		}
		if !strings.HasSuffix(got, unparseableURLPlaceholder) {
			t.Errorf("SanitizeURL(%q) = %q, want it to end in %q", in, got, unparseableURLPlaceholder)
		}
	}

	const userinfoSecret = "SECRETUSERINFO"
	if got, want := SanitizeURL("https://u:"+userinfoSecret+"@github.com/o/r.git"), "https://github.com/o/r.git"; got != want {
		t.Errorf("SanitizeURL(userinfo URL) = %q, want %q", got, want)
	}
}

// secretMarkerPunct and secretMarkerDigit are the two marker characters the
// property test uses. Neither appears in any sanitizeTemplate, so a marker that
// survives into the output is always a leak.
const (
	secretMarkerPunct = "Q"
	secretMarkerDigit = "7"
)

// sanitizeTemplate is one input shape with the secret at a single position. %s is
// replaced by the secret.
type sanitizeTemplate struct {
	name  string
	input string
	// shape seeds the fuzz target.
	shape uint8
}

// sanitizeTemplates are the positions a secret can occupy: password, token as
// user, password, query and fragment, over hierarchical, scp, local-path, file and
// Windows-path bases, and combinations. None contains a marker character.
var sanitizeTemplates = []sanitizeTemplate{
	{"password", "https://u:%s@h/o/r.git", 'a'},
	{"password http", "http://u:%s@h/o/r.git", 'b'},
	{"password ssh", "ssh://git:%s@h/o/r.git", 'c'},
	{"password ssh port", "ssh://git:%s@h:22/o/r.git", 'd'},
	{"password scheme relative", "//u:%s@h/x", 'e'},
	{"token as user", "https://%s@h/o/r.git", 'f'},
	{"scp password", "user:%s@h:o/r.git", 'g'},
	{"query", "https://h/o/r.git?access_token=%s", 'h'},
	{"query ssh", "ssh://git@h/o/r.git?access_token=%s", 'i'},
	{"query scp", "git@h:o/r.git?access_token=%s", 'j'},
	{"query local path", "/srv/repo?access_token=%s", 'k'},
	{"query file url", "file:///srv/repo?access_token=%s", 'l'},
	{"query windows path", `C:\repos\blog?access_token=%s`, 'm'},
	{"fragment", "https://h/o/r.git#%s", 'n'},
	{"fragment ssh", "ssh://git@h/o/r.git#%s", 'o'},
	{"fragment scp", "git@h:o/r.git#%s", 'p'},
	{"fragment local path", "/srv/repo#%s", 'q'},
	{"fragment file url", "file:///srv/repo#%s", 'r'},
	{"fragment windows path", `C:\repos\blog#%s`, 's'},
	{"after @ in path", "https://h/o/r.git@%s", 't'},
	{"password and query", "https://u:%s@h/o/r.git?access_token=%s", 'u'},
	{"leading space", " https://u:%s@h/o/r.git", 'v'},
	{"trailing space", "https://u:%s@h/o/r.git ", 'w'},
	{"scp path with @", "user:%s@h:o/r@x", 'x'},
	// "_" keeps a secret with "://" from reading as a scheme, which is shown.
	{"token as scp user", "_%s@h:o/r.git", 'y'},
}

// sanitizeOracle asserts every part of the guarantee for one (input, output)
// pair: no marker character may survive, only a provably secret-free shape may be
// returned verbatim, and the branch decides the exact output.
func sanitizeOracle(t *testing.T, raw, out string) {
	t.Helper()

	// Oracle 1 catches a prefix or suffix leak: strip the placeholders (which
	// contain no marker character) and require that no marker is left.
	stripped := strings.ReplaceAll(out, unparseableURLPlaceholder, "")
	stripped = strings.ReplaceAll(stripped, "[REDACTED]", "")
	if strings.Contains(stripped, secretMarkerPunct) || strings.Contains(stripped, secretMarkerDigit) {
		t.Fatalf("SanitizeURL(%q) = %q still carries a marker character from the secret", raw, out)
	}

	gitRemote := strings.HasPrefix(raw, "git@") && scpRemote.MatchString(raw)
	if out == raw && strings.ContainsAny(raw, "@?#") && !gitRemote {
		t.Fatalf("SanitizeURL(%q) returned the input unchanged", raw)
	}

	// Oracle 3 pins fail-closed: the branch decides the exact output.
	u, err := url.Parse(raw)

	switch {
	case ambiguousForTest(raw):
		if !strings.HasSuffix(out, unparseableURLPlaceholder) {
			t.Fatalf("SanitizeURL(%q) = %q, want an ambiguous-scheme placeholder", raw, out)
		}
	case hierarchicalURL(raw, u, err):
		if !strings.ContainsAny(raw, "@?#") {
			if out != raw {
				t.Fatalf("SanitizeURL(%q) = %q, want it unchanged", raw, out)
			}
			return
		}
		reparsed, reparseErr := url.Parse(out)
		if reparseErr != nil {
			t.Fatalf("SanitizeURL(%q) = %q, which does not parse: %v", raw, out, reparseErr)
		}
		if reparsed.User != nil || reparsed.RawQuery != "" || reparsed.Fragment != "" || reparsed.ForceQuery {
			t.Fatalf("SanitizeURL(%q) = %q still carries userinfo, query or fragment", raw, out)
		}
	case scpRemote.MatchString(raw):
		want := raw
		if !gitRemote {
			_, rest, _ := strings.Cut(raw, "@")
			want = "[REDACTED]@" + rest
		}
		if out != want {
			t.Fatalf("SanitizeURL(%q) = %q, want %q", raw, out, want)
		}
	case strings.ContainsAny(raw, "@?#"):
		if out != unparseableURLPlaceholder {
			t.Fatalf("SanitizeURL(%q) = %q, want exactly the placeholder", raw, out)
		}
	default:
		if out != raw {
			t.Fatalf("SanitizeURL(%q) = %q, want it unchanged", raw, out)
		}
	}
}

// ambiguousForTest re-derives the first branch so the oracle cannot drift from the
// guard it is checking.
func ambiguousForTest(raw string) bool {
	_, ok := ambiguousSchemeURL(raw)
	return ok
}

// secretsUpTo returns every non-empty string of up to max characters drawn from
// chars, deterministically.
func secretsUpTo(chars []string, max int) []string {
	out := make([]string, 0, 1024)
	level := []string{""}
	for range max {
		next := make([]string, 0, len(level)*len(chars))
		for _, prefix := range level {
			for _, c := range chars {
				next = append(next, prefix+c)
			}
		}
		out = append(out, next...)
		level = next
	}

	return out
}

// TestSanitizeURL_NeverLeaksSecret is the deterministic property test that pins
// the guarantee in CI: every secret of length 1-4 over two alphabets, in every
// position a secret can occupy, checked against the oracles. Nothing is random and
// no template contains a marker character.
func TestSanitizeURL_NeverLeaksSecret(t *testing.T) {
	t.Parallel()

	for _, alphabet := range [][]string{
		{"Q", "/", "?", "#", "@", ":", "%", " ", "`"},
		{"7", "/", "?", "#", "@", ":"},
	} {
		for _, tmpl := range sanitizeTemplates {
			if strings.ContainsAny(tmpl.input, secretMarkerPunct+secretMarkerDigit) {
				continue
			}
			for _, secret := range secretsUpTo(alphabet, 4) {
				raw := strings.ReplaceAll(tmpl.input, "%s", secret)
				sanitizeOracle(t, raw, SanitizeURL(raw))
			}
		}
	}
}

// FuzzSanitizeURL fuzzes a shape plus a secret over the same oracles as the
// property test. CI runs the seeds only (plain `go test`); it is never run with
// -fuzz in CI.
func FuzzSanitizeURL(f *testing.F) {
	for _, tmpl := range sanitizeTemplates {
		for _, secret := range []string{secretMarkerPunct, secretMarkerDigit, secretMarkerPunct + "/?", "?", "/", ":"} {
			f.Add(tmpl.shape, []byte(secret))
		}
	}

	f.Fuzz(func(t *testing.T, shape uint8, secret []byte) {
		input := "https://u:%s@h/o/r.git" //nolint:gosec // G101: a template, not a credential
		for _, tmpl := range sanitizeTemplates {
			if tmpl.shape == shape {
				input = tmpl.input
				break
			}
		}
		raw := strings.ReplaceAll(input, "%s", string(secret))
		sanitizeOracle(t, raw, SanitizeURL(raw))
	})
}

// FuzzSanitizeURLRaw fuzzes arbitrary strings: it must never panic, and it may
// only echo an input that carries "@", "?" or "#" when that input is a
// password-less scp remote of the user "git". CI runs the seeds only.
func FuzzSanitizeURLRaw(f *testing.F) {
	for _, in := range sanitizeUnchangedCarries {
		f.Add(in)
	}
	for in := range sanitizeStrippedCarries {
		f.Add(in)
	}
	for _, in := range sanitizeRedactedCarries {
		f.Add(in)
	}
	for _, in := range sanitizeAmbiguousCarries {
		f.Add(in)
	}
	for _, in := range ambiguousCredentialURLs {
		f.Add(in)
	}

	// Oracle 2 only: an arbitrary input has no marker to look for, so the property
	// is that a string carrying "@", "?" or "#" is never echoed unless it is a
	// password-less scp remote of the user "git". (A marker check here would flag a plain "7", which
	// is a legitimate unchanged input.)
	f.Fuzz(func(t *testing.T, raw string) {
		out := SanitizeURL(raw)
		gitRemote := strings.HasPrefix(raw, "git@") && scpRemote.MatchString(raw)
		if out == raw && strings.ContainsAny(raw, "@?#") && !gitRemote {
			t.Fatalf("SanitizeURL(%q) returned the input unchanged", raw)
		}
	})
}

// TestWarnRemoteOverride_DedupesOnRawURLs pins the warn-once key: two distinct
// credentialed remotes must each be reported, which a key built from the sanitized
// URL cannot do, and no raw credential may reach the log line.
func TestWarnRemoteOverride_DedupesOnRawURLs(t *testing.T) {
	t.Parallel()

	logs := &strings.Builder{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("NewPuller: %v", err)
	}

	destPath := filepath.Join(t.TempDir(), "content")
	persisted := "https://u:pw-old@h/o/r.git" //nolint:gosec // G101: test fixtures, not credentials
	first := "https://u:pw-one@h/o/r.git"     //nolint:gosec // G101: test fixtures, not credentials
	second := "https://u:pw-two@h/o/r.git"    //nolint:gosec // G101: test fixtures, not credentials

	p.warnRemoteOverride(destPath, persisted, first, false, false)
	p.warnRemoteOverride(destPath, persisted, first, false, false)
	p.warnRemoteOverride(destPath, persisted, second, false, false)

	if got, want := strings.Count(logs.String(), "sync.repo no longer matches"), 2; got != want {
		t.Fatalf("warned %d times for two distinct remotes, want %d; log:\n%s", got, want, logs.String())
	}
	for _, secret := range []string{"pw-one", "pw-two", "pw-old"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log line leaked a credential (%q): %s", secret, logs.String())
		}
	}
}

// TestHierarchicalURL_Predicate pins the branch-2 predicate directly. The
// no-userinfo-but-"@" condition is defence in depth: ambiguousSchemeURL already
// catches every end-to-end input that reaches it, so a test through SanitizeURL
// alone could not tell whether the condition is there. Testing the predicate is what
// makes its removal observable.
func TestHierarchicalURL_Predicate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{"plain https", "https://h/o/r.git", true},
		{"userinfo", "https://u:p@h/o/r.git", true},
		{"ssh with userinfo and port", "ssh://git@h:22/o/r.git", true},
		{"no host", "file:///srv/repo", false},
		{"opaque", "host:path", false},
		{"empty", "", false},
		// The tightening: no userinfo, but an "@" in the string.
		{"no userinfo but @", "https://user:12#w@host", false},
		{"no userinfo but @ in query", "https://user:12?x@host", false},
		{"@ after the path", "https://h/o/r.git@x", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			u, err := url.Parse(tc.raw)
			if got := hierarchicalURL(tc.raw, u, err); got != tc.want {
				t.Fatalf("hierarchicalURL(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestSanitizeURL_IsPure checks that the function keeps no state: the same input
// gives the same answer whatever order the inputs are visited in, which is what lets
// it run on the worker goroutine.
func TestSanitizeURL_IsPure(t *testing.T) {
	t.Parallel()

	inputs := make([]string, 0, 64)
	inputs = append(inputs, sanitizeUnchangedCarries...)
	inputs = append(inputs, sanitizeRedactedCarries...)
	for in := range sanitizeStrippedCarries {
		inputs = append(inputs, in)
	}
	sort.Strings(inputs)

	want := make(map[string]string, len(inputs))
	for _, in := range inputs {
		want[in] = SanitizeURL(in)
	}

	results := make([]string, len(inputs))
	done := make(chan int, len(inputs))
	for i, in := range inputs {
		go func(i int, in string) {
			results[i] = SanitizeURL(in)
			done <- i
		}(i, in)
	}
	for range inputs {
		<-done
	}

	for i, in := range inputs {
		if results[i] != want[in] {
			t.Errorf("SanitizeURL(%q) = %q concurrently, want %q", in, results[i], want[in])
		}
	}
}
