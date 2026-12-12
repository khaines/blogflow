package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// RepoURLClass classifies a sync.repo value by transport security.
type RepoURLClass int

const (
	// RepoURLUnset means no content repository is configured.
	RepoURLUnset RepoURLClass = iota
	// RepoURLSecure is an encrypted transport: https://, ssh:// or the
	// scheme-less scp-style form user@host:path.
	RepoURLSecure
	// RepoURLPlaintext has no transport encryption and cannot carry
	// credentials safely: http:// and git://. It is accepted only when
	// sync.allow_insecure_repo is enabled and no git token is configured.
	RepoURLPlaintext
	// RepoURLLocal reads content from the filesystem: file:// or a bare path.
	// It is accepted only when sync.allow_insecure_repo is enabled.
	RepoURLLocal
)

// String returns a short human-readable label.
func (c RepoURLClass) String() string {
	switch c {
	case RepoURLUnset:
		return "unset"
	case RepoURLSecure:
		return "secure"
	case RepoURLPlaintext:
		return "plaintext"
	case RepoURLLocal:
		return "local"
	default:
		return "unknown"
	}
}

// errRepoURLMalformed is returned for a value that looks like a URL but does
// not parse into something usable (e.g. "https://" or a value with no host).
// It deliberately carries no part of the input: it may contain credentials.
var errRepoURLMalformed = errors.New(
	"repo URL is malformed; use https://, ssh:// or scp-style user@host:path",
)

// unsupportedSchemeError reports a scheme outside the allowlist. The scheme is
// echoed because validSchemeName has accepted it, so it is a bounded token and
// never a URL body that could carry credentials.
type unsupportedSchemeError struct{ scheme string }

func (e *unsupportedSchemeError) Error() string {
	return fmt.Sprintf("unsupported URL scheme %q; use https://, ssh:// or scp-style user@host:path", e.scheme)
}

// inspectRepoURL returns the security class of raw and its lowercased URL
// scheme ("" for scp-style values and local paths).
func inspectRepoURL(raw string) (RepoURLClass, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return RepoURLUnset, "", nil
	}

	sep := strings.Index(raw, "://")
	if sep < 0 {
		// No scheme: either scp-style SSH or a local path.
		if isSCPStyleRepoURL(raw) {
			return RepoURLSecure, "", nil
		}
		return RepoURLLocal, "", nil
	}

	scheme := raw[:sep]
	if !validSchemeName(scheme) {
		return RepoURLUnset, "", errRepoURLMalformed
	}
	scheme = strings.ToLower(scheme)

	switch scheme {
	case "https", "ssh":
		if u, err := url.Parse(raw); err != nil || u.Host == "" {
			return RepoURLUnset, scheme, errRepoURLMalformed
		}
		return RepoURLSecure, scheme, nil
	case "http":
		if u, err := url.Parse(raw); err != nil || u.Host == "" {
			return RepoURLUnset, scheme, errRepoURLMalformed
		}
		return RepoURLPlaintext, scheme, nil
	case "git":
		if u, err := url.Parse(raw); err != nil || u.Host == "" {
			return RepoURLUnset, scheme, errRepoURLMalformed
		}
		return RepoURLPlaintext, scheme, nil
	case "file":
		return RepoURLLocal, scheme, nil
	default:
		return RepoURLUnset, scheme, &unsupportedSchemeError{scheme: scheme}
	}
}

// isSCPStyleRepoURL reports whether raw is the scheme-less scp-style form
// "[user@]host:path" that git treats as an SSH remote. It must not
// false-positive on local filesystem paths such as "content", "./content",
// "/srv/content", "dir/file:name" or the Windows drive path "C:\content".
func isSCPStyleRepoURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	// A Windows drive path looks like "host:path" but is a local path.
	if len(raw) >= 3 && isASCIILetter(raw[0]) && raw[1] == ':' && (raw[2] == '/' || raw[2] == '\\') {
		return false
	}
	userInfo := ""
	if at := strings.LastIndex(raw, "@"); at >= 0 {
		// An empty user ("@host:path") is not scp-style.
		if at == 0 {
			return false
		}
		userInfo, raw = raw[:at], raw[at+1:]
	}
	host, pathPart, ok := strings.Cut(raw, ":")
	if !ok || host == "" || pathPart == "" {
		return false
	}
	if userInfo != "" && strings.ContainsAny(userInfo, "/:") {
		return false
	}
	return !strings.ContainsAny(host, "/\\")
}

// hasEmbeddedCredentials reports whether raw carries a URL userinfo section
// ("user:token@"). Only scheme:// URLs can; scp-style values cannot. A value
// that cannot be parsed is treated as carrying credentials so nothing is
// assumed safe.
func hasEmbeddedCredentials(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	return u.User != nil
}

// plaintextCredentialsConfigured reports whether a git token is configured in
// the environment (BLOGFLOW_GIT_TOKEN or its _FILE variant). Only presence is
// checked — the value is never read, compared or logged.
func plaintextCredentialsConfigured() bool {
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
// Accepted by default: https://, ssh:// and the scheme-less scp-style
// user@host:path — the encrypted transports.
//
// Refused by default: http:// and git:// (no transport encryption) and local
// sources (file:// or a bare filesystem path). Those are accepted only when
// allowInsecure is true (sync.allow_insecure_repo, for local development).
// Even then a plaintext URL is refused when it embeds credentials or when
// BLOGFLOW_GIT_TOKEN is configured: a bearer token must never cross a
// cleartext connection.
//
// Error values never include the raw URL, which may hold credentials; the
// message names the scheme (a bounded token) and the remediation.
func ValidateRepoURL(field, raw string, allowInsecure bool) error {
	class, scheme, err := inspectRepoURL(raw)
	if err != nil {
		return &FieldError{Field: field, Value: "[REDACTED]", Message: err.Error()}
	}

	switch class {
	case RepoURLUnset, RepoURLSecure:
		return nil
	case RepoURLPlaintext:
		return validatePlaintextRepoURL(field, raw, scheme, allowInsecure)
	case RepoURLLocal:
		if allowInsecure {
			return nil
		}
		return &FieldError{
			Field: field,
			Value: "[REDACTED]",
			Message: "local filesystem paths and file:// URLs are not allowed; use https://, ssh:// or scp-style " +
				"user@host:path (or set sync.allow_insecure_repo: true for local development)",
		}
	default:
		return &FieldError{Field: field, Value: "[REDACTED]", Message: "unsupported repo URL"}
	}
}

// validatePlaintextRepoURL applies the credential rules for http:// and git://.
func validatePlaintextRepoURL(field, raw, scheme string, allowInsecure bool) error {
	if hasEmbeddedCredentials(raw) {
		return &FieldError{
			Field: field,
			Value: "[REDACTED]",
			Message: "must not embed credentials in a plaintext " + scheme +
				":// URL — they would be sent in cleartext; use https:// or ssh://",
		}
	}
	if !allowInsecure {
		return &FieldError{
			Field: field,
			Value: "[REDACTED]",
			Message: scheme + ":// is a plaintext transport and is not allowed; use https://, ssh:// or scp-style " +
				"user@host:path (or set sync.allow_insecure_repo: true for local development)",
		}
	}
	if plaintextCredentialsConfigured() {
		return &FieldError{
			Field: field,
			Value: "[REDACTED]",
			Message: scheme + ":// is a plaintext transport and BLOGFLOW_GIT_TOKEN is configured — refusing to send " +
				"a token in cleartext; use https:// or ssh://",
		}
	}
	return nil
}

// IsPlaintextHTTPRepoURL reports whether raw is an http:// URL — the only
// transport over which go-git would send a configured token unencrypted.
func IsPlaintextHTTPRepoURL(raw string) bool {
	class, scheme, err := inspectRepoURL(raw)
	if err != nil {
		return false
	}
	return class == RepoURLPlaintext && scheme == "http"
}

// validSchemeName reports whether s is a URL scheme per RFC 3986 section 3.1.
func validSchemeName(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// isASCIILetter reports whether c is an ASCII letter.
func isASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
