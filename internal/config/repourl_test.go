package config

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-git/go-git/v5/plumbing/transport"
)

// clearGitCredsEnv removes git credentials from the environment for tests that
// assert a repo URL is accepted. t.Setenv also restores the previous values.
func clearGitCredsEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"BLOGFLOW_GIT_TOKEN",
		"BLOGFLOW_GIT_TOKEN_FILE",
		"BLOGFLOW_GIT_SSH_KEY",
	} {
		t.Setenv(key, "")
	}
}

// repoURLMessages is the closed set of operator messages. Nothing else may ever
// be returned: every refusal is one of these strings, exactly.
func repoURLMessages() []string {
	return []string{
		strings.Replace(repoURLMsgUserinfo, "%s", "http", 1),
		strings.Replace(repoURLMsgUserinfo, "%s", "git", 1),
		strings.Replace(repoURLMsgToken, "%s", "http", 1),
		strings.Replace(repoURLMsgToken, "%s", "git", 1),
		strings.Replace(repoURLMsgPlaintext, "%s", "http", 1),
		strings.Replace(repoURLMsgPlaintext, "%s", "git", 1),
		repoURLMsgLocal,
		repoURLMsgUnsupported,
		repoURLMsgMalformed,
		repoURLMsgWhitespace,
		repoURLMsgQuery,
	}
}

// TestValidateRepoURL_LiteralTable is the hand-written expectation for the
// classifier. It is the check that a mapping shared between the classifier and
// the property oracle cannot hide: these expected classes are written out, not
// derived.
func TestValidateRepoURL_LiteralTable(t *testing.T) {
	clearGitCredsEnv(t)

	tests := []struct {
		name      string
		repo      string
		wantClass repoURLClass
		// wantNoOptIn / wantWithOptIn are the accept verdicts.
		wantNoOptIn   bool
		wantWithOptIn bool
		// wantMsg is the exact message for a refusal; checked when non-empty.
		wantMsg string
		// skipWindows marks a row whose class follows the platform because go-git
		// reads it differently on Windows.
		skipWindows bool
	}{
		// --- Secure transports ------------------------------------------------
		{name: "empty is unset", repo: "", wantClass: repoURLUnset, wantNoOptIn: true, wantWithOptIn: true},
		{name: "https", repo: "https://github.com/org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "https uppercase scheme", repo: "HTTPS://github.com/org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "https with userinfo is secure", repo: "https://user:token@github.com/org/content.git",
			wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true,
		},
		{name: "https with port", repo: "https://git.example.com:8443/org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "ssh url", repo: "ssh://git@github.com/org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "scp with user", repo: "git@github.com:org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "scp without user", repo: "github.com:org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "scp with port", repo: "git@github.com:22:org/content.git", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "scp path with at sign is refused", repo: "git@github.com:group/@scope/repo.git", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{
			// go-git reads this as an SSH remote with host "C" on Linux and
			// macOS (and in the container), and as a Windows drive path on
			// Windows. The classifier follows go-git, so the row is
			// platform-dependent and skipped where it differs.
			name: "windows drive path without backslash", repo: "C:/content",
			wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true, skipWindows: true,
		},
		{name: "trailing space on https is refused", repo: "https://github.com/org/content.git ", wantClass: repoURLMalformed, wantMsg: repoURLMsgWhitespace},

		// --- Plaintext --------------------------------------------------------
		{name: "http", repo: "http://git.example.com/org/content.git", wantClass: repoURLPlaintext, wantWithOptIn: true, wantMsg: strings.Replace(repoURLMsgPlaintext, "%s", "http", 1)},
		{name: "http uppercase scheme", repo: "HTTP://git.example.com/org/content.git", wantClass: repoURLPlaintext, wantWithOptIn: true},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http with userinfo", repo: "http://user:secret@git.example.com/org/content.git",
			wantClass: repoURLPlaintext, wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "http", 1),
		},
		{name: "http with user only", repo: "http://token@git.example.com/org/content.git", wantClass: repoURLPlaintext, wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "http", 1)},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http with password only", repo: "http://:secret@git.example.com/org/content.git", wantClass: repoURLPlaintext, wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "http", 1),
		},
		{name: "http with empty userinfo is not credentials", repo: "http://@git.example.com/org/content.git", wantClass: repoURLPlaintext, wantWithOptIn: true},
		{name: "git protocol", repo: "git://git.example.com/org/content.git", wantClass: repoURLPlaintext, wantWithOptIn: true},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "git protocol with userinfo", repo: "git://user:pw@git.example.com/org/content.git", wantClass: repoURLPlaintext, wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "git", 1),
		},

		// --- Local ------------------------------------------------------------
		{name: "file url", repo: "file:///srv/content", wantClass: repoURLLocal, wantWithOptIn: true, wantMsg: repoURLMsgLocal},
		{name: "absolute path", repo: "/srv/content", wantClass: repoURLLocal, wantWithOptIn: true},
		{name: "dot relative path", repo: "./content", wantClass: repoURLLocal, wantWithOptIn: true},
		{name: "bare relative path", repo: "content", wantClass: repoURLLocal, wantWithOptIn: true},
		{name: "windows drive path with backslash", repo: `C:\content`, wantClass: repoURLLocal, wantWithOptIn: true},
		{name: "path with colon", repo: "dir/file:name", wantClass: repoURLLocal, wantWithOptIn: true},

		// --- Malformed --------------------------------------------------------
		{name: "missing host", repo: "https://", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "missing host with path", repo: "https:///x", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "port but no host https", repo: "https://:443/x", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "port but no host http", repo: "http://:8080/x", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "space in value", repo: "not a scheme://host/repo", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "NUL byte mid-value", repo: "https://h/r\x00x", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "leading space", repo: " https://h/r", wantClass: repoURLMalformed, wantMsg: repoURLMsgWhitespace},
		{name: "trailing newline on scp", repo: "git@host:org/repo.git\n", wantClass: repoURLMalformed, wantMsg: repoURLMsgWhitespace},
		{name: "tab prefix", repo: "\thttps://h/r", wantClass: repoURLMalformed, wantMsg: repoURLMsgWhitespace},
		{name: "blank value", repo: "   ", wantClass: repoURLMalformed, wantMsg: repoURLMsgWhitespace},
		// Security S2: a scheme-less value go-git reads as ssh must not smuggle a
		// credential in, as the ssh host (a token typed without https://) or as the
		// user name (user:pw@host:path).
		{name: "scheme-less user password", repo: "user:pw@host:path", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},
		{name: "token typed without scheme", repo: "ghp_example:x-oauth-basic@github.com/org/repo.git", wantClass: repoURLMalformed, wantMsg: repoURLMsgMalformed},

		// --- Query or fragment ------------------------------------------------
		{name: "https query", repo: "https://h/r?x", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "https empty query", repo: "https://h/r?", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "https empty fragment", repo: "https://h/r#", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "https encoded query", repo: "https://h/r%3Fx", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "http encoded query", repo: "http://h/r%3Fx", wantClass: repoURLPlaintext, wantMsg: repoURLMsgQuery},
		{name: "https encoded fragment", repo: "https://h/r%23x", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "unencoded # in a password", repo: "https://u:12#w@h/r", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery}, //nolint:gosec // G101: fixture URL, not a real credential.
		{name: "ssh query", repo: "ssh://git@h/r?x", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "scp fragment", repo: "git@h:r#1", wantClass: repoURLSecure, wantMsg: repoURLMsgQuery},
		{name: "local fragment", repo: "/srv/r#1", wantClass: repoURLLocal, wantMsg: repoURLMsgQuery},
		{name: "http query", repo: "http://h/r?x", wantClass: repoURLPlaintext, wantMsg: repoURLMsgQuery},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http userinfo comes before query", repo: "http://u:p@h/r?x", wantClass: repoURLPlaintext,
			wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "http", 1),
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "encoded ? in a password", repo: "https://u:p%3Fw@h/r", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true,
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "encoded # in a password", repo: "https://u:p%23w@h/r", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true,
		},
		{name: "ssh encoded fragment is a path", repo: "ssh://git@h/r%231", wantClass: repoURLSecure, wantNoOptIn: true, wantWithOptIn: true},
		{name: "file encoded fragment is a path", repo: "file:///srv/r%231", wantClass: repoURLLocal, wantWithOptIn: true},

		// --- Unsupported ------------------------------------------------------
		{name: "ftp", repo: "ftp://git.example.com/org/content.git", wantClass: repoURLUnsupported, wantMsg: repoURLMsgUnsupported},
		{name: "ssh+git is not a go-git client", repo: "ssh+git://host/x", wantClass: repoURLUnsupported, wantMsg: repoURLMsgUnsupported},
		{name: "custom scheme", repo: "a+b://host/x", wantClass: repoURLUnsupported, wantMsg: repoURLMsgUnsupported},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearGitCredsEnv(t)

			if tt.skipWindows && runtime.GOOS == "windows" {
				t.Skip("go-git reads this as a Windows drive path on Windows")
			}

			if got := classifyRepoURL(tt.repo).class; got != tt.wantClass {
				t.Errorf("classifyRepoURL(%q).class = %v, want %v", tt.repo, got, tt.wantClass)
			}

			check := func(allowInsecure, want bool) {
				t.Helper()
				err := ValidateRepoURL("sync.repo", tt.repo, allowInsecure)
				if want && err != nil {
					t.Fatalf("ValidateRepoURL(%q, allowInsecure=%v) = %v, want accepted", tt.repo, allowInsecure, err)
				}
				if !want && err == nil {
					t.Fatalf("ValidateRepoURL(%q, allowInsecure=%v) = nil, want refused", tt.repo, allowInsecure)
				}
				if err == nil {
					return
				}
				var fe *FieldError
				if !errors.As(err, &fe) {
					t.Fatalf("expected *FieldError, got %T", err)
				}
				if fe.Field != "sync.repo" {
					t.Errorf("Field = %q, want sync.repo", fe.Field)
				}
				if fe.Value != "[REDACTED]" {
					t.Errorf("Value = %v, want [REDACTED]", fe.Value)
				}
				if tt.wantMsg != "" && fe.Message != tt.wantMsg {
					t.Errorf("Message = %q, want %q", fe.Message, tt.wantMsg)
				}
				if !containsString(repoURLMessages(), fe.Message) {
					t.Errorf("Message %q is not one of the fixed operator messages", fe.Message)
				}
			}
			check(false, tt.wantNoOptIn)
			check(true, tt.wantWithOptIn)
		})
	}
}

// TestValidateRepoURL_MessagePrecedence pins the order the operator is told
// about: whitespace, malformed, unsupported, credentials in the URL, a query or
// fragment, a configured token, then the opt-in. A token is reported before the opt-in so
// nobody is told to set an opt-in that will then be refused.
func TestValidateRepoURL_MessagePrecedence(t *testing.T) {
	t.Run("token before opt-in", func(t *testing.T) {
		clearGitCredsEnv(t)
		t.Setenv("BLOGFLOW_GIT_TOKEN", "configured")

		err := ValidateRepoURL("sync.repo", "http://git.example.com/org/content.git", false)
		if err == nil {
			t.Fatal("expected a refusal")
		}
		var fe *FieldError
		if !errors.As(err, &fe) {
			t.Fatalf("expected *FieldError, got %T", err)
		}
		if want := strings.Replace(repoURLMsgToken, "%s", "http", 1); fe.Message != want {
			t.Errorf("Message = %q, want the token message %q", fe.Message, want)
		}
	})

	t.Run("query before token", func(t *testing.T) {
		clearGitCredsEnv(t)
		t.Setenv("BLOGFLOW_GIT_TOKEN", "configured")

		var fe *FieldError
		if err := ValidateRepoURL("sync.repo", "http://h/r?x", true); !errors.As(err, &fe) || fe.Message != repoURLMsgQuery {
			t.Errorf("error = %v, want the query message", err)
		}
	})

	t.Run("credentials before token", func(t *testing.T) {
		clearGitCredsEnv(t)
		t.Setenv("BLOGFLOW_GIT_TOKEN", "configured")

		//nolint:gosec // G101: fixture URL, not a real credential.
		err := ValidateRepoURL("sync.repo", "http://u:p@h/r", true)
		var fe *FieldError
		if !errors.As(err, &fe) {
			t.Fatalf("expected *FieldError, got %v", err)
		}
		if want := strings.Replace(repoURLMsgUserinfo, "%s", "http", 1); fe.Message != want {
			t.Errorf("Message = %q, want the credentials message %q", fe.Message, want)
		}
	})

	t.Run("whitespace both ways", func(t *testing.T) {
		clearGitCredsEnv(t)
		for _, value := range []string{"git@host:org/repo.git\n", "   ", " https://h/r"} {
			for _, allowInsecure := range []bool{false, true} {
				err := ValidateRepoURL("sync.repo", value, allowInsecure)
				var fe *FieldError
				if !errors.As(err, &fe) {
					t.Fatalf("%q (allowInsecure=%v): expected *FieldError, got %v", value, allowInsecure, err)
				}
				if fe.Message != repoURLMsgWhitespace {
					t.Errorf("%q (allowInsecure=%v): Message = %q, want %q", value, allowInsecure, fe.Message, repoURLMsgWhitespace)
				}
			}
		}
	})
}

// TestValidateRepoURL_RefusesTokenOverPlaintext covers the "at minimum" rule of
// issue #322 for both token variables and for every plaintext protocol,
// including git://, while https:// and scp-style stay fine.
func TestValidateRepoURL_RefusesTokenOverPlaintext(t *testing.T) {
	for _, key := range []string{"BLOGFLOW_GIT_TOKEN", "BLOGFLOW_GIT_TOKEN_FILE"} {
		t.Run(key, func(t *testing.T) {
			clearGitCredsEnv(t)
			t.Setenv(key, "/var/run/secrets/git-token")

			for _, repo := range []string{
				"http://git.example.com/org/content.git",
				"git://git.example.com/org/content.git",
			} {
				err := ValidateRepoURL("sync.repo", repo, true)
				if err == nil {
					t.Fatalf("expected plaintext + %s to be refused for %q", key, repo)
				}
				if !strings.Contains(err.Error(), "BLOGFLOW_GIT_TOKEN") {
					t.Errorf("error should name the token setting, got: %v", err)
				}
			}

			if err := ValidateRepoURL("sync.repo", "https://git.example.com/org/content.git", false); err != nil {
				t.Errorf("https with token configured should be accepted, got: %v", err)
			}
			if err := ValidateRepoURL("sync.repo", "git@git.example.com:org/content.git", false); err != nil {
				t.Errorf("scp-style with token configured should be accepted, got: %v", err)
			}
		})
	}
}

// TestValidateRepoURL_AllowsLocalWithToken pins the deliberate exemption: a
// local source is accepted with the opt-in even when a token is configured,
// because no credential crosses a wire.
func TestValidateRepoURL_AllowsLocalWithToken(t *testing.T) {
	clearGitCredsEnv(t)
	t.Setenv("BLOGFLOW_GIT_TOKEN", "configured")

	for _, repo := range []string{"file:///srv/content", "/srv/content"} {
		if err := ValidateRepoURL("sync.repo", repo, true); err != nil {
			t.Errorf("local source %q with a token configured should be accepted with the opt-in, got: %v", repo, err)
		}
		if err := ValidateRepoURL("sync.repo", repo, false); err == nil {
			t.Errorf("local source %q should still need the opt-in", repo)
		}
	}
}

// TestValidateRepoURL_ErrorNeverLeaksInput is the leak oracle: markers placed in
// turn in each part of the value must appear in no error, no FieldError.Value and
// no log line. The markers are tokens that occur in no fixed message.
func TestValidateRepoURL_ErrorNeverLeaksInput(t *testing.T) {
	const (
		schemeMarker = "ZqschemeZq"
		userMarker   = "ZquserZq"
		passMarker   = "ZqpassZq"
		hostMarker   = "ZqhostZq"
		pathMarker   = "ZqpathZq"
		queryMarker  = "ZqqueryZq"
	)
	markers := []string{schemeMarker, userMarker, passMarker, hostMarker, pathMarker, queryMarker}

	values := []string{
		schemeMarker + "://" + hostMarker + "/" + pathMarker + "?" + queryMarker,
		"http://" + userMarker + ":" + passMarker + "@" + hostMarker + "/" + pathMarker + "?" + queryMarker,
		"git://" + userMarker + ":" + passMarker + "@" + hostMarker + "/" + pathMarker,
		"https://" + hostMarker + "/" + pathMarker + "?" + queryMarker,
		"ssh://" + userMarker + "@" + hostMarker + "/" + pathMarker,
		" " + "https://" + hostMarker + "/" + pathMarker,
		userMarker + ":" + passMarker + "@" + hostMarker + ":" + pathMarker,
		hostMarker + ":\\" + pathMarker,
	}

	for _, value := range values {
		for _, allowInsecure := range []bool{false, true} {
			logs := &captureHandler{}
			logger := slog.New(logs)

			// The warning helper must not log the value either.
			WarnIfInsecureRepoTransport(logger, "startup", value)
			WarnIfInsecureRepoTransport(logger, "reload", value)

			err := ValidateRepoURL("sync.repo", value, allowInsecure)
			if err == nil {
				continue
			}
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("expected *FieldError, got %T", err)
			}
			if fe.Value != "[REDACTED]" {
				t.Errorf("FieldError.Value = %v, want [REDACTED]", fe.Value)
			}
			// Every refusal must be one of the fixed messages, so nothing from the
			// value can reach the operator through this path at all.
			if !containsString(repoURLMessages(), fe.Message) {
				t.Errorf("message for %q is not one of the fixed operator messages: %q", value, fe.Message)
			}
			if got, ok := fe.Value.(string); ok && strings.Contains(strings.ToLower(got), "zq") {
				t.Errorf("FieldError.Value leaks input: %q", got)
			}
			// Case-insensitive: url.Parse lowercases a scheme, so an echoed scheme
			// marker would come back as "zqschemezq", not "ZqschemeZq".
			containsFold := func(haystack, needle string) bool {
				return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
			}
			for _, m := range markers {
				if containsFold(err.Error(), m) {
					t.Errorf("error for %q leaks %q: %v", value, m, err)
				}
				if containsFold(fe.Message, m) {
					t.Errorf("message for %q leaks %q: %q", value, m, fe.Message)
				}
				if containsFold(logs.String(), m) {
					t.Errorf("log line for %q leaks %q: %s", value, m, logs.String())
				}
			}
		}
	}
}

// TestCheckRepoURLCredentials covers the shared decision used by the bootstrap
// clone and the fetch path.
func TestCheckRepoURLCredentials(t *testing.T) {
	tests := []struct {
		name            string
		repo            string
		tokenConfigured bool
		wantRefused     bool
		wantMsg         string
	}{
		{name: "empty", repo: ""},
		{name: "https", repo: "https://h/r"},
		{name: "ssh", repo: "ssh://git@h/r"},
		{name: "scp", repo: "git@h:r"},
		{name: "local without credentials is fine", repo: "/srv/content"},
		{name: "plain http without credentials is fine", repo: "http://h/r"},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "plain http with userinfo", repo: "http://u:p@h/r", wantRefused: true,
			wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "http", 1),
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "plain http with user only", repo: "http://u@h/r", wantRefused: true,
			wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "http", 1),
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "plain git with userinfo", repo: "git://u:p@h/r", wantRefused: true,
			wantMsg: strings.Replace(repoURLMsgUserinfo, "%s", "git", 1),
		},
		{
			name: "http with a token configured", repo: "http://h/r", tokenConfigured: true, wantRefused: true,
			wantMsg: strings.Replace(repoURLMsgToken, "%s", "http", 1),
		},
		{
			name: "git with a token configured", repo: "git://h/r", tokenConfigured: true, wantRefused: true,
			wantMsg: strings.Replace(repoURLMsgToken, "%s", "git", 1),
		},
		{name: "https with a token configured", repo: "https://h/r", tokenConfigured: true},
		{name: "malformed is refused", repo: "https://", wantRefused: true, wantMsg: repoURLMsgMalformed},
		{name: "unsupported is refused", repo: "ftp://h/r", wantRefused: true, wantMsg: repoURLMsgUnsupported},
		{name: "whitespace is refused", repo: " https://h/r", wantRefused: true, wantMsg: repoURLMsgWhitespace},
		{name: "http query", repo: "http://h/r?x", wantRefused: true, wantMsg: repoURLMsgQuery},
		{name: "https query", repo: "https://h/r?x", wantRefused: true, wantMsg: repoURLMsgQuery},
		{name: "https encoded query", repo: "https://h/r%3Fx", wantRefused: true, wantMsg: repoURLMsgQuery},
		{name: "ssh encoded fragment is a path", repo: "ssh://h/r%23x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckRepoURLCredentials(tt.repo, tt.tokenConfigured)
			if !tt.wantRefused {
				if err != nil {
					t.Fatalf("CheckRepoURLCredentials(%q, token=%v) = %v, want nil", tt.repo, tt.tokenConfigured, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("CheckRepoURLCredentials(%q, token=%v) = nil, want refusal", tt.repo, tt.tokenConfigured)
			}
			if tt.wantMsg != "" && err.Error() != tt.wantMsg {
				t.Errorf("error = %q, want %q", err.Error(), tt.wantMsg)
			}
		})
	}
}

// TestWarnIfInsecureRepoTransport pins both wordings, the single transport
// attribute, and that no URL appears in the line.
func TestWarnIfInsecureRepoTransport(t *testing.T) {
	t.Run("startup plaintext http", func(t *testing.T) {
		logs := &captureHandler{}
		transportName, insecure := WarnIfInsecureRepoTransport(slog.New(logs), "startup", "http://user:secret@h/r")
		if !insecure || transportName != "http" {
			t.Fatalf("got (%q, %v), want (http, true)", transportName, insecure)
		}
		if !strings.Contains(logs.String(), repoURLWarnStartup) {
			t.Errorf("missing startup warning, got: %s", logs.String())
		}
		if !strings.Contains(logs.String(), "transport=http") {
			t.Errorf("missing transport attribute, got: %s", logs.String())
		}
		for _, secret := range []string{"user", "secret", "h/r"} {
			if strings.Contains(logs.String(), secret) {
				t.Errorf("log line leaks %q: %s", secret, logs.String())
			}
		}
	})

	t.Run("reload local", func(t *testing.T) {
		logs := &captureHandler{}
		transportName, insecure := WarnIfInsecureRepoTransport(slog.New(logs), "reload", "/srv/content")
		if !insecure || transportName != "file" {
			t.Fatalf("got (%q, %v), want (file, true)", transportName, insecure)
		}
		if !strings.Contains(logs.String(), repoURLWarnReload) {
			t.Errorf("missing reload warning, got: %s", logs.String())
		}
	})

	t.Run("secure and unset stay silent", func(t *testing.T) {
		for _, value := range []string{"https://h/r", "ssh://git@h/r", "git@h:r", ""} {
			logs := &captureHandler{}
			transportName, insecure := WarnIfInsecureRepoTransport(slog.New(logs), "startup", value)
			if insecure || transportName != "" || logs.String() != "" {
				t.Errorf("%q: got (%q, %v) logs=%s, want silence", value, transportName, insecure, logs.String())
			}
		}
	})
}

// TestValidate_SyncRepoWiring verifies the allowlist is reachable through the
// normal Config.Validate path and that the opt-in field is honoured.
func TestValidate_SyncRepoWiring(t *testing.T) {
	clearGitCredsEnv(t)

	cfg := Default()
	cfg.Sync.Repo = "http://git.example.com/org/content.git"

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for plaintext sync.repo")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field != "sync.repo" {
			continue
		}
		found = true
		if fe.Value != "[REDACTED]" {
			t.Errorf("sync.repo Value = %v, want [REDACTED]", fe.Value)
		}
	}
	if !found {
		t.Fatalf("expected a sync.repo field error, got: %v", err)
	}

	// Same config with the development opt-in enabled passes validation...
	cfg.Sync.AllowInsecureRepo = true
	if err := Validate(cfg); err != nil {
		t.Fatalf("expected no error with sync.allow_insecure_repo, got: %v", err)
	}

	// ...but a local path is still refused without it.
	cfg.Sync.AllowInsecureRepo = false
	cfg.Sync.Repo = "/srv/content"
	if err := Validate(cfg); err == nil {
		t.Fatal("expected validation error for local path sync.repo")
	}

	// Startup and reload both come through Validate, so both refuse a query.
	cfg.Sync.Repo = "https://h/r?x"
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), repoURLMsgQuery) {
		t.Fatalf("Validate() = %v, want the query refusal", err)
	}

	// A secure URL is always fine.
	cfg.Sync.Repo = "git@github.com:org/content.git"
	if err := Validate(cfg); err != nil {
		t.Fatalf("expected scp-style repo to validate, got: %v", err)
	}
}

// TestLoad_AllowInsecureRepoEnvOverride proves, through the real Load path, that
// a local source is refused without the opt-in and accepted with it. Both halves
// assert the identity of the error, so unwiring ValidateRepoURL from Validate
// fails this test rather than being papered over by an unrelated failure.
func TestLoad_AllowInsecureRepoEnvOverride(t *testing.T) {
	clearGitCredsEnv(t)
	t.Setenv("BLOGFLOW_SYNC_REPO", "file:///srv/content")

	// Unset (not set-but-empty) so LookupEnv reports no override at all: an
	// empty string is now treated as unset too, but the negative half must not
	// depend on that.
	prior, had := os.LookupEnv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO")
	if err := os.Unsetenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", prior)
			return
		}
		_ = os.Unsetenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO")
	})

	_, err := NewLoader(fstest.MapFS{}).Load()
	if err == nil {
		t.Fatal("expected file:// repo to fail validation without the opt-in")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("expected *ConfigError from the validation layer, got %T: %v", err, err)
	}
	repoErrs := 0
	for _, fe := range cfgErr.Errors {
		if fe.Field != "sync.repo" {
			continue
		}
		repoErrs++
		if fe.Message != repoURLMsgLocal {
			t.Errorf("sync.repo message = %q, want the local-path message %q", fe.Message, repoURLMsgLocal)
		}
	}
	if repoErrs != 1 {
		t.Fatalf("expected exactly one sync.repo error, got %d in %v", repoErrs, err)
	}

	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", "true")
	cfg, err := NewLoader(fstest.MapFS{}).Load()
	if err != nil {
		t.Fatalf("expected file:// repo to load with BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true: %v", err)
	}
	if !cfg.Sync.AllowInsecureRepo {
		t.Error("expected Sync.AllowInsecureRepo to be true")
	}
	if cfg.Sync.Repo != "file:///srv/content" {
		t.Errorf("Sync.Repo = %q, want file:///srv/content", cfg.Sync.Repo)
	}
}

// TestLoad_AllowInsecureRepoInvalidEnv ensures an unparseable bool still fails.
func TestLoad_AllowInsecureRepoInvalidEnv(t *testing.T) {
	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", "yes-please")
	if _, err := NewLoader(fstest.MapFS{}).Load(); err == nil {
		t.Fatal("expected error for unparseable BLOGFLOW_SYNC_ALLOW_INSECURE_REPO")
	}
}

// TestLoad_AllowInsecureRepoEmptyEnvMeansUnset pins F13: a chart or Compose file
// that renders the optional value as empty must not turn the opt-in into a parse
// failure, and must leave a value from the file in place.
func TestLoad_AllowInsecureRepoEmptyEnvMeansUnset(t *testing.T) {
	clearGitCredsEnv(t)
	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", "")

	// No repo and no opt-in: nothing to refuse.
	cfg, err := NewLoader(fstest.MapFS{}).Load()
	if err != nil {
		t.Fatalf("empty BLOGFLOW_SYNC_ALLOW_INSECURE_REPO must mean unset, got: %v", err)
	}
	if cfg.Sync.AllowInsecureRepo {
		t.Error("empty env var must not enable the opt-in")
	}

	// A file value of true survives an empty env var.
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("sync:\n  repo: \"file:///srv/content\"\n  allow_insecure_repo: true\n")},
	}
	cfg, err = NewLoader(fsys).Load()
	if err != nil {
		t.Fatalf("expected the file's opt-in to apply, got: %v", err)
	}
	if !cfg.Sync.AllowInsecureRepo {
		t.Error("expected the file's allow_insecure_repo: true to survive an empty env var")
	}

	// A whitespace-only value is still invalid.
	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", " ")
	if _, err := NewLoader(fstest.MapFS{}).Load(); err == nil {
		t.Fatal("expected whitespace-only BLOGFLOW_SYNC_ALLOW_INSECURE_REPO to fail")
	}
}

// TestLoad_WebhookSecretBytesUnchanged pins that trimming the git token did not
// touch the shared env reader: a webhook secret with surrounding whitespace is
// an HMAC key and must load byte for byte.
func TestLoad_WebhookSecretBytesUnchanged(t *testing.T) {
	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", "  secret-with-padding  \n")
	cfg, err := NewLoader(fstest.MapFS{}).Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if want := "  secret-with-padding  \n"; cfg.Sync.Webhook.Secret != want {
		t.Errorf("webhook secret = %q, want %q (unchanged bytes)", cfg.Sync.Webhook.Secret, want)
	}
}

// repoURLVerdict is one generated case's outcome, compared across axis values.
type repoURLVerdict struct {
	protocol    string
	class       repoURLClass
	hasUserinfo bool
	noOptIn     bool
	withOptIn   bool
}

// TestClassifyRepoURLAgreesWithGoGit is the deterministic property test: the
// classifier and the accept verdict are checked against go-git's own endpoint for
// a fixed cartesian product of URL shapes. Every axis value must matter — a value
// that changes nothing in any generated case is a decorative axis entry and fails
// the test by name.
func TestClassifyRepoURLAgreesWithGoGit(t *testing.T) {
	axes := map[string][]string{
		// The control value for each axis is recorded in controls below.
		"scheme":   {"", "https://", "ssh://", "http://", "git://", "file://", "ftp://", "SSH://", "ssh+git://"},
		"userinfo": {"", "user@", "user:pw@", "@", ":"},
		"host":     {"host", ""},
		"sep":      {"/", ":", ":\\"},
		"path":     {"x", "\\x", "a/b", "x@y"},
		"affix":    {"", " ", "\t", "\n"},
	}
	controls := map[string]string{
		"scheme":   "",
		"userinfo": "",
		"host":     "host",
		"sep":      "/",
		"path":     "x",
		"affix":    "",
	}

	// expectations derives the class and the accept verdicts from go-git's own
	// endpoint, never from our classifier.
	expectations := func(value string) repoURLVerdict {
		v := repoURLVerdict{}
		if value == "" {
			v.class = repoURLUnset
			v.noOptIn, v.withOptIn = true, true
			return v
		}
		if value != strings.TrimSpace(value) {
			v.class = repoURLMalformed
			return v
		}
		ep, err := transport.NewEndpoint(value)
		if err != nil {
			v.class = repoURLMalformed
			return v
		}
		switch ep.Protocol {
		case "https", "ssh":
			if ep.Host == "" {
				v.class = repoURLMalformed
				return v
			}
			if !hasURLScheme(value) && (strings.Contains(ep.User, ":") || strings.Contains(ep.Path, "@")) {
				// The S2 policy layer: a scheme-less value go-git reads as ssh
				// must not smuggle a credential in as the ssh user or host.
				v.class = repoURLMalformed
				return v
			}
			v.class = repoURLSecure
			v.protocol = ep.Protocol
			v.noOptIn, v.withOptIn = true, true
			return v
		case "http", "git":
			if ep.Host == "" {
				v.class = repoURLMalformed
				return v
			}
			v.class = repoURLPlaintext
			v.protocol = ep.Protocol
			v.hasUserinfo = ep.User != "" || ep.Password != ""
			v.withOptIn = !v.hasUserinfo
			return v
		case "file":
			v.class = repoURLLocal
			v.protocol = "file"
			v.withOptIn = true
			return v
		default:
			v.class = repoURLUnsupported
			return v
		}
	}

	build := func(scheme, userinfo, host, sep, path, affix string) string {
		return affix + scheme + userinfo + host + sep + path + affix
	}

	type key struct{ scheme, userinfo, host, sep, path, affix string }
	verdictOf := make(map[key]repoURLVerdict)

	for _, scheme := range axes["scheme"] {
		for _, userinfo := range axes["userinfo"] {
			for _, host := range axes["host"] {
				for _, sep := range axes["sep"] {
					for _, path := range axes["path"] {
						for _, affix := range axes["affix"] {
							k := key{scheme, userinfo, host, sep, path, affix}
							value := build(scheme, userinfo, host, sep, path, affix)

							want := expectations(value)
							got := classifyRepoURL(value)
							if got.class != want.class {
								t.Fatalf("%q: class = %v, want %v (go-git endpoint decides)",
									value, got.class, want.class)
							}
							if got.protocol != want.protocol {
								t.Fatalf("%q: protocol = %q, want %q", value, got.protocol, want.protocol)
							}
							if got.hasUserinfo != want.hasUserinfo {
								t.Fatalf("%q: hasUserinfo = %v, want %v", value, got.hasUserinfo, want.hasUserinfo)
							}
							if accepted := ValidateRepoURL("sync.repo", value, false) == nil; accepted != want.noOptIn {
								t.Fatalf("%q: accepted without the opt-in = %v, want %v", value, accepted, want.noOptIn)
							}
							if accepted := ValidateRepoURL("sync.repo", value, true) == nil; accepted != want.withOptIn {
								t.Fatalf("%q: accepted with the opt-in = %v, want %v", value, accepted, want.withOptIn)
							}
							verdictOf[k] = repoURLVerdict{
								protocol:    got.protocol,
								class:       got.class,
								hasUserinfo: got.hasUserinfo,
								noOptIn:     want.noOptIn,
								withOptIn:   want.withOptIn,
							}
						}
					}
				}
			}
		}
	}

	// Every axis value must matter: substituting the control value must change
	// one of (protocol, class, userinfo, accepted) in at least one case.
	for _, axis := range []string{"scheme", "userinfo", "host", "sep", "path", "affix"} {
		control := controls[axis]
		for _, value := range axes[axis] {
			if value == control {
				continue
			}
			matters := false
			for k, v := range verdictOf {
				var controlKey key
				switch axis {
				case "scheme":
					controlKey = key{control, k.userinfo, k.host, k.sep, k.path, k.affix}
				case "userinfo":
					controlKey = key{k.scheme, control, k.host, k.sep, k.path, k.affix}
				case "host":
					controlKey = key{k.scheme, k.userinfo, control, k.sep, k.path, k.affix}
				case "sep":
					controlKey = key{k.scheme, k.userinfo, k.host, control, k.path, k.affix}
				case "path":
					controlKey = key{k.scheme, k.userinfo, k.host, k.sep, control, k.affix}
				case "affix":
					controlKey = key{k.scheme, k.userinfo, k.host, k.sep, k.path, control}
				}
				if cv, ok := verdictOf[controlKey]; ok && cv != v {
					matters = true
					break
				}
			}
			if !matters {
				t.Errorf("axis %q value %q never changes the outcome; it is decorative — "+
					"remove it or move the case to the literal table", axis, value)
			}
		}
	}
}

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// captureHandler is a slog handler that records formatted lines for assertions.
type captureHandler struct {
	buf bytes.Buffer
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.buf.WriteString(r.Level.String())
	h.buf.WriteString(" ")
	h.buf.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		h.buf.WriteString(" ")
		h.buf.WriteString(a.Key)
		h.buf.WriteString("=")
		h.buf.WriteString(a.Value.String())
		return true
	})
	h.buf.WriteString("\n")
	return nil
}

func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }
func (h *captureHandler) String() string                       { return h.buf.String() }

// TestRepoURLClassUnchangedByCredentialStrip pins the interaction with
// internal/gitops: the pull path rewrites an http(s) URL that carries userinfo
// into the same URL without it (and passes the credential as auth), so the
// transport class must not depend on the userinfo it removes. The refusal for the
// original value happens before that rewrite.
func TestRepoURLClassUnchangedByCredentialStrip(t *testing.T) {
	strip := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.User == nil {
			return raw
		}
		u.User = nil
		return u.String()
	}
	for _, raw := range []string{
		"https://u:p@h/r", //nolint:gosec // G101: fixture URL, not a real credential.
		"http://u:p@h/r",  //nolint:gosec // G101: fixture URL, not a real credential.
		"http://u@h/r",    //nolint:gosec // G101: fixture URL, not a real credential.
		"https://u@h/r",   //nolint:gosec // G101: fixture URL, not a real credential.
		"ssh://u:p@h/r",   //nolint:gosec // G101: fixture URL, not a real credential.
		"https://h/r",
		"http://h/r",
	} {
		if got, want := classifyRepoURL(strip(raw)).class, classifyRepoURL(raw).class; got != want {
			t.Errorf("class of %q after stripping userinfo = %v, want %v", raw, got, want)
		}
	}

	// The credential itself is still refused on a plaintext transport, i.e. the
	// decision is taken on the value as configured, not on the rewritten one.
	//nolint:gosec // G101: fixture URL, not a real credential.
	if err := ValidateRepoURL("sync.repo", "http://u:p@h/r", true); err == nil {
		t.Error("expected the credentialed plaintext URL to be refused before any rewrite")
	}
}
