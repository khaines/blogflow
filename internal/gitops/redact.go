package gitops

import (
	"net/url"
	"regexp"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
)

// userinfoPattern matches the userinfo section of a URL embedded anywhere in
// free text, e.g. "https://user:token@host/…" inside a go-git error message.
// The class admits '@', "?" and "#": unlike in url.Parse, the userinfo
// runs to the last '@' before the path; a password containing an unescaped
// '@' is therefore redacted in full. Whitespace is admitted too, so a
// password with an unescaped space is not cut short; the match stops at a
// path '/', a line break or an unescaped closing quote (a quote escaped as
// \" by %q formatting does not end it).
var userinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^/\r\n"\\]|\\.)*@`)

// ambiguousPattern matches a URL with "?" or "#" before the first "/" and a later
// "@": userinfo and query cannot be told apart, so everything after "://" goes.
var ambiguousPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^/?#"\r\n\\]|\\.)*[?#](?:[^"\r\n\\]|\\.)*@(?:[^"\r\n\\]|\\.)*`)

// queryPattern matches a URL's query or fragment in free text, after group 1. It
// runs to a line break or a raw '"', also in an unquoted URL, spaces included,
// because a server can redirect to anything.
var queryPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://(?:[^?#\r\n"\\]|\\.)*[?#])(?:[^"\r\n\\]|\\.)+`)

// redactCredentials removes userinfo, query and fragment of the "scheme://" URLs.
func redactCredentials(s string) string {
	s = ambiguousPattern.ReplaceAllString(s, "${1}[REDACTED]")
	s = userinfoPattern.ReplaceAllString(s, "${1}[REDACTED]@")
	return queryPattern.ReplaceAllString(s, "${1}[REDACTED]")
}

// redactedError wraps an error so that Error() never exposes URL credentials
// while errors.Is / errors.As still see the original chain.
type redactedError struct{ err error }

func (e *redactedError) Error() string { return redactCredentials(e.err.Error()) }
func (e *redactedError) Unwrap() error { return e.err }

// redactError returns err wrapped so its message has passed redactCredentials.
// go-git includes the full request URL (userinfo included) in transport
// errors, so every error that can originate from a clone or fetch must pass
// through here before it is logged, returned, or recorded on a span.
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
