package config

import (
	"log/slog"
	"os"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
)

// This file is the single place that decides whether a content-repository URL
// is acceptable. The guarantee it implements:
//
//  1. One source of truth. The transport classification comes from exactly one
//     call to transport.NewEndpoint — the function go-git itself calls to build
//     the endpoint for both clone and fetch — never from a hand-written URL
//     grammar. A go-git upgrade that changes URL parsing therefore changes this
//     classification in the same commit. Further checks (surrounding whitespace,
//     `?` and `#` in the text or in go-git's decoded http(s) path, two scp-style
//     shapes) can only refuse a value, never accept or reclassify one.
//  2. Agreement with dispatch. A value is "secure" only when that endpoint is
//     https or ssh with a host, "plaintext" only when it is http or git with a
//     host, and "local" only when it is file. Anything else is refused.
//  3. Credentials. No credential from the configuration, the environment or a
//     checkout's .git/config is sent over an unencrypted connection: a plaintext
//     URL that carries a username or password, or any plaintext URL while a git
//     token is configured, is refused with or without the development opt-in.
//     A query or fragment can hold a credential too, so a value with one is
//     refused on every transport.
//  4. No echo. No message, FieldError.Value, log attribute or span attribute
//     contains any part of the value. Messages name only the fixed protocol
//     names http, https, ssh, git and file.
//  5. Fail closed. Every path that cannot classify a value refuses it; there is
//     no branch where an error, an unknown protocol or a blank value is treated
//     as acceptable.
//
// The rules are derived from go-git's own URL rules, not copied from them:
// transport.NewEndpoint tries the scp-like form, then a filesystem path, then a
// URL. A value nobody claims becomes a "file" endpoint, which is why a value
// that differs from its trimmed form — a stray space or newline — is refused
// here rather than being silently read as a local path.

// repoURLClass is the transport security class of a repository URL. It is
// unexported on purpose: callers outside this package need the decision
// (CheckRepoURLCredentials), not the classification, and a partial copy of the
// rule is what sent a credential in cleartext before.
type repoURLClass int

const (
	repoURLUnset repoURLClass = iota
	repoURLSecure
	repoURLPlaintext
	repoURLLocal
	repoURLUnsupported
	repoURLMalformed
)

// String returns a short label for tests and log-free diagnostics.
func (c repoURLClass) String() string {
	switch c {
	case repoURLUnset:
		return "unset"
	case repoURLSecure:
		return "secure"
	case repoURLPlaintext:
		return "plaintext"
	case repoURLLocal:
		return "local"
	case repoURLUnsupported:
		return "unsupported"
	case repoURLMalformed:
		return "malformed"
	default:
		return "unknown"
	}
}

// repoURLRefusal is the single reason a value is refused. The order in which
// these are produced is the operator-visible precedence: whitespace, malformed,
// unsupported, credentials in a plaintext URL, query or fragment, a configured
// token, then the opt-in.
type repoURLRefusal int

const (
	refuseNothing repoURLRefusal = iota
	refuseWhitespace
	refuseMalformed
	refuseUnsupported
	refuseUserinfo
	refuseQuery
	refuseToken
	refusePlaintext
	refuseLocal
)

// Operator messages. They are constants so that no part of the input — which may
// hold a token — can ever reach a log line or an error. Only %s is substituted,
// and only with "http" or "git".
const (
	repoURLMsgWhitespace = "is blank, or starts or ends with a space, tab or line break; " +
		"remove the extra whitespace, or leave the value empty if you do not use a content repository"
	repoURLMsgMalformed = "not a valid repository URL (for example a missing host, a bad port, " +
		"or a password that is not percent-encoded); use https://, ssh:// or user@host:path"
	repoURLMsgUnsupported = "the URL scheme is not supported; use https://, ssh:// or user@host:path"
	repoURLMsgUserinfo    = "must not contain a username or password, because %s:// is not encrypted; " +
		"use https://, or ssh:// with BLOGFLOW_GIT_SSH_KEY"
	repoURLMsgQuery = "must not contain ? or # (nor %3F or %23 in an http:// or https:// path); " +
		"in a password, write ? as %3F and # as %23; in a repository name, do the same in an " +
		"ssh:// URL (file:// for a local path); otherwise, remove the first one and everything " +
		"after it; a token belongs in BLOGFLOW_GIT_TOKEN"
	repoURLMsgToken = "%s:// is not encrypted and a git token is configured " +
		"(BLOGFLOW_GIT_TOKEN or BLOGFLOW_GIT_TOKEN_FILE); use https://, " +
		"or unset the token if this repository does not need it"
	repoURLMsgPlaintext = "%s:// is not encrypted and is not allowed; use https://, ssh:// or " +
		"user@host:path (for local development only, BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true allows it)"
	repoURLMsgLocal = "this is read as a local path or file:// URL, which is not allowed; for a " +
		"remote repository, start with https:// or ssh://, or use user@host:path " +
		"(for local development only, BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true allows it)"

	repoURLWarnStartup = "insecure content repository in use, allowed by sync.allow_insecure_repo — development only"
	repoURLWarnReload  = "insecure content repository still in use since startup — development only; " +
		"to stop using it, change the repository URL and restart"
)

// repoURLInfo is the unexported classification of one value.
type repoURLInfo struct {
	class       repoURLClass
	protocol    string // "http", "https", "ssh", "git" or "file" only; "" otherwise
	hasUserinfo bool   // a username or password was present in the URL
	refusal     repoURLRefusal
}

// repoURLCredentialError is returned by CheckRepoURLCredentials. Its text is one
// of the fixed messages above.
type repoURLCredentialError struct{ message string }

func (e *repoURLCredentialError) Error() string { return e.message }

// classifyRepoURL classifies raw from go-git's own endpoint. It never returns an
// error: every failure mode is carried as a refusal on the returned value, so no
// caller can mistake "could not classify" for "acceptable".
func classifyRepoURL(raw string) repoURLInfo {
	if raw == "" {
		// Empty means "no content repository", and no layer passes it to go-git.
		return repoURLInfo{class: repoURLUnset}
	}
	// Refuse surrounding whitespace before asking go-git, because go-git reads
	// such a value as a filesystem path (or fails to parse it), never as the
	// remote the operator typed.
	if raw != strings.TrimSpace(raw) {
		return repoURLInfo{class: repoURLMalformed, refusal: refuseWhitespace}
	}

	ep, err := transport.NewEndpoint(raw)
	if err != nil {
		// The error text contains the whole value, so it is dropped, not wrapped.
		return repoURLInfo{class: repoURLMalformed, refusal: refuseMalformed}
	}

	switch ep.Protocol {
	case "https", "ssh":
		if ep.Host == "" {
			return repoURLInfo{class: repoURLMalformed, refusal: refuseMalformed}
		}
		// A scheme-less value that go-git reads as ssh can smuggle a credential in:
		// with "token:x-oauth-basic@host" the token becomes the ssh HOST, and with
		// "user:pw@host:path" it becomes the user name. Either way it is dialled and
		// can appear in a dial error, so both shapes are refused.
		if !hasURLScheme(raw) && (strings.Contains(ep.User, ":") || strings.Contains(ep.Path, "@")) {
			return repoURLInfo{class: repoURLMalformed, refusal: refuseMalformed}
		}
		return repoURLInfo{class: repoURLSecure, protocol: ep.Protocol}
	case "http", "git":
		if ep.Host == "" {
			return repoURLInfo{class: repoURLMalformed, refusal: refuseMalformed}
		}
		info := repoURLInfo{
			class:       repoURLPlaintext,
			protocol:    ep.Protocol,
			hasUserinfo: ep.User != "" || ep.Password != "",
		}
		if info.hasUserinfo {
			info.refusal = refuseUserinfo
		}
		return info
	case "file":
		return repoURLInfo{class: repoURLLocal, protocol: "file"}
	default:
		// ssh+git:// and git+ssh:// land here too: go-git has no client for
		// them, so they are refused like any other unknown protocol.
		return repoURLInfo{class: repoURLUnsupported, refusal: refuseUnsupported}
	}
}

// decideRepoURL classifies raw and applies the transport-independent credential
// rules: no query or fragment, and no token over an unencrypted transport. The
// development opt-in is applied by ValidateRepoURL, the only caller that has it.
func decideRepoURL(raw string, tokenConfigured bool) repoURLInfo {
	info := classifyRepoURL(raw)
	if info.refusal == refuseNothing && hasQueryOrFragment(raw) {
		info.refusal = refuseQuery
	}
	if info.refusal == refuseNothing && info.class == repoURLPlaintext && tokenConfigured {
		info.refusal = refuseToken
	}
	return info
}

// hasQueryOrFragment looks in raw and in go-git's decoded http(s) path, which go
// into the request URL; a local path's ep.Path holds the working directory.
func hasQueryOrFragment(raw string) bool {
	if strings.ContainsAny(raw, "?#") {
		return true
	}
	ep, err := transport.NewEndpoint(raw)
	return err == nil && (ep.Protocol == "http" || ep.Protocol == "https") && strings.ContainsAny(ep.Path, "?#")
}

// hasURLScheme reports whether raw begins with "scheme://", mirroring the rule
// go-git uses to tell a URL from an scp-style remote or a local path.
func hasURLScheme(raw string) bool {
	if i := strings.IndexByte(raw, ':'); i > 0 {
		return strings.HasPrefix(raw[i:], "://")
	}
	return false
}

// repoURLRefusalMessage renders the fixed operator message for a refusal.
func repoURLRefusalMessage(refusal repoURLRefusal, protocol string) string {
	switch refusal {
	case refuseNothing:
		return ""
	case refuseWhitespace:
		return repoURLMsgWhitespace
	case refuseMalformed:
		return repoURLMsgMalformed
	case refuseUnsupported:
		return repoURLMsgUnsupported
	case refuseUserinfo:
		return strings.Replace(repoURLMsgUserinfo, "%s", protocol, 1)
	case refuseQuery:
		return repoURLMsgQuery
	case refuseToken:
		return strings.Replace(repoURLMsgToken, "%s", protocol, 1)
	case refusePlaintext:
		return strings.Replace(repoURLMsgPlaintext, "%s", protocol, 1)
	case refuseLocal:
		return repoURLMsgLocal
	}
	return ""
}

// tokenConfigured reports whether a git token is configured in the environment
// (BLOGFLOW_GIT_TOKEN or its _FILE variant). Only presence is tested: the value
// is never stored on the config, compared, or logged.
//
// Two known divergences from gitops.LoadAuthFromEnv are deliberate and both fail
// closed: an SSH key plus a stray token refuses a plaintext URL that go-git would
// have fetched without the token, and a BLOGFLOW_GIT_TOKEN_FILE that cannot be
// read refuses a plaintext URL before the auth load itself fails. Neither can let
// a credential cross a plaintext transport.
func tokenConfigured() bool {
	for _, key := range []string{"BLOGFLOW_GIT_TOKEN", "BLOGFLOW_GIT_TOKEN_FILE"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

// ValidateRepoURL checks a content-repository URL against the transport
// allowlist and returns a *FieldError naming field when it is unacceptable.
//
// Accepted: https://, ssh:// and the scheme-less scp-style user@host:path.
// Refused by default: http:// and git:// (no transport encryption) and local
// sources (file:// or a filesystem path). Those are accepted only when
// allowInsecure is true (sync.allow_insecure_repo, local development). Even then
// a plaintext URL is refused when it carries a username or password or when a
// git token is configured: a credential must never cross a cleartext connection.
//
// Error values never include the raw URL, which may hold credentials; see the
// guarantee at the top of this file.
func ValidateRepoURL(field, raw string, allowInsecure bool) error {
	info := decideRepoURL(raw, tokenConfigured())
	refusal := info.refusal
	if refusal == refuseNothing {
		switch info.class {
		case repoURLPlaintext:
			if !allowInsecure {
				refusal = refusePlaintext
			}
		case repoURLLocal:
			if !allowInsecure {
				refusal = refuseLocal
			}
		case repoURLUnset, repoURLSecure, repoURLUnsupported, repoURLMalformed:
			// Nothing to add: the credential rule already decided, or the value
			// is accepted as-is (unset/secure) or refused above.
		}
	}
	if refusal == refuseNothing {
		return nil
	}
	return &FieldError{
		Field:   field,
		Value:   "[REDACTED]",
		Message: repoURLRefusalMessage(refusal, info.protocol),
	}
}

// CheckRepoURLCredentials reports whether raw may carry a credential to the
// transport it names. It refuses a plaintext URL that contains a username or
// password, a plaintext URL while tokenConfigured is true, any value with a
// query or fragment, and any value that cannot be classified (blank-surrounded,
// malformed or an unsupported scheme).
//
// It is the shared decision for callers that hand a URL to go-git outside config
// validation: the bootstrap clone, and the pull path's check of the URL a checkout
// was cloned from. Those callers pass what they know about the credential
// (bootstrap passes whether a token is configured) rather than re-deriving the rule.
//
// The fetch path never refuses the configured URL; internal/gitops uses this check
// on it only to decide about the saved origin. Every shipped caller validates the
// configured URL first — ValidateRepoURL at config load, and again for
// --content-repo in cmd/blogflow — so no unvalidated URL reaches go-git.
func CheckRepoURLCredentials(raw string, tokenConfigured bool) error {
	info := decideRepoURL(raw, tokenConfigured)
	if info.refusal == refuseNothing {
		return nil
	}
	return &repoURLCredentialError{message: repoURLRefusalMessage(info.refusal, info.protocol)}
}

// WarnIfInsecureRepoTransport logs one operator warning when raw is a plaintext
// or local source, i.e. when the development opt-in is what makes the running
// configuration acceptable, and reports what it found so a caller can annotate a
// related line (the restart-scope warning names the same transport). source
// selects the wording: "startup" for the process's effective repository,
// "reload" for the target a running process is still using. The only attribute
// is the transport; the value is never logged.
func WarnIfInsecureRepoTransport(logger *slog.Logger, source, raw string) (transportName string, insecure bool) {
	if logger == nil {
		logger = slog.Default()
	}
	info := classifyRepoURL(raw)
	if info.class != repoURLPlaintext && info.class != repoURLLocal {
		return "", false
	}
	message := repoURLWarnStartup
	if source == "reload" {
		message = repoURLWarnReload
	}
	logger.Warn(message, "transport", info.protocol)
	return info.protocol, true
}
