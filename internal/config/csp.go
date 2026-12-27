package config

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// CSPList names one of the three operator-configurable Content-Security-Policy
// source lists. The value rules live here and nowhere else: Load calls them to
// stop a bad configuration at startup, and internal/csp calls them to decide
// whether a list is usable at all.
type CSPList int

const (
	// CSPImgSrc is server.csp.img_src (default 'self' https: data:).
	CSPImgSrc CSPList = iota
	// CSPFontSrc is server.csp.font_src (default 'self' https:).
	CSPFontSrc
	// CSPStyleSrc is server.csp.style_src (default 'self').
	CSPStyleSrc
)

const (
	maxCSPSources = 32
	// maxCSPSourceBytes bounds one source expression. Anything longer is not a
	// usable host or scheme and only inflates the header.
	maxCSPSourceBytes = 256
	// maxCSPSerializedBytes bounds the three lists together, because the values
	// are joined into one response header and reverse proxies refuse a header
	// larger than their buffer (nginx proxy_buffer_size defaults to 4k/8k).
	maxCSPSerializedBytes = 1536
)

// field is the site.yaml path, used as the FieldError.Field and in messages.
func (l CSPList) field() string {
	switch l {
	case CSPImgSrc:
		return "server.csp.img_src"
	case CSPFontSrc:
		return "server.csp.font_src"
	default:
		return "server.csp.style_src"
	}
}

// defaults is the historical list, used when the key is absent. It matches the
// policy v0.5.0 sent, so existing blogs keep loading third-party images and
// fonts until an operator narrows it.
func (l CSPList) defaults() []string {
	switch l {
	case CSPImgSrc:
		return []string{"'self'", "https:", "data:"}
	case CSPFontSrc:
		return []string{"'self'", "https:"}
	default:
		return []string{"'self'"}
	}
}

// acceptsNone reports whether the list may be set to 'none' alone. style-src may
// not: the site's own stylesheet comes from 'self', so 'none' would blank the
// theme.
func (l CSPList) acceptsNone() bool { return l != CSPStyleSrc }

// keywords is the set of quoted keywords the list accepts.
func (l CSPList) keywords() []string {
	if l == CSPStyleSrc {
		return []string{"'self'", "'unsafe-inline'"}
	}
	return []string{"'self'", "'none'"}
}

// cspHostSource matches [scheme://]host[:port][/path] on the lower-cased value.
// The scheme is only http or https, because a host source is the only form that
// takes one; anything else a browser would read as a scheme source, and a scheme
// source is matched by cspSchemes below.
var cspHostSource = regexp.MustCompile(`^(?:(https?)://)?(\*|(?:\*\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)*)(?::([0-9]{1,5}|\*))?((?:/(?:[a-z0-9._~@:+-]|%[0-9a-f]{2})+)*/?)$`)

// cspSource is one parsed host source. An empty host means a scheme source.
type cspSource struct{ scheme, host, port, path string }

// cspSchemes is the closed list of schemes a source may use on its own. It is
// closed on purpose: self:, none:, htps:, ws:, javascript: and a bare host with
// a stray colon would otherwise be accepted and match nothing.
var cspSchemes = []string{"http", "https", "data", "blob"}

// parseCSPSource reads one source expression. Both the validator and the startup
// hint use it, so the two cannot disagree about what a value means.
func parseCSPSource(v string) (cspSource, bool) {
	v = strings.ToLower(v)
	if s, ok := strings.CutSuffix(v, ":"); ok {
		return cspSource{scheme: s}, slices.Contains(cspSchemes, s)
	}
	m := cspHostSource.FindStringSubmatch(v)
	if m == nil {
		return cspSource{}, false
	}
	src := cspSource{m[1], m[2], m[3], m[4]}
	// A single word is a typo, not a host. Only "*" stands on its own.
	if src.scheme == "" && src.port == "" && src.host != "*" && !strings.Contains(src.host, ".") {
		return src, false
	}
	if src.port != "" && src.port != "*" {
		n, err := strconv.Atoi(src.port)
		if err != nil || n < 1 || n > 65535 {
			return src, false
		}
	}
	// A host whose last label is a number must be a full IPv4 address: 10.0.0 is
	// not one, and a browser never matches it.
	if last := src.host[strings.LastIndex(src.host, ".")+1:]; strings.Trim(last, "0123456789") == "" {
		if a, err := netip.ParseAddr(src.host); err != nil || !a.Is4() {
			return src, false
		}
	}
	// Browsers resolve dot segments before they match, so /a/../b never matches.
	for _, seg := range strings.Split(src.path, "/") {
		if d := strings.ReplaceAll(seg, "%2e", "."); d == "." || d == ".." {
			return src, false
		}
	}
	return src, true
}

// cspSchemeOf returns the scheme a value names, whether it is written as a
// scheme source (https:) or before "://" (https://host).
func cspSchemeOf(v string) (string, bool) {
	if i := strings.Index(v, "://"); i > 0 {
		return v[:i], true
	}
	if s, ok := strings.CutSuffix(v, ":"); ok && !strings.Contains(s, "://") {
		return s, true
	}
	return "", false
}

// cspLooseParts splits a value the way an operator meant it, so a refusal can
// name the mistake instead of falling back to the generic message.
func cspLooseParts(v string) (host, path, port string, hasPort bool) {
	rest := v
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	host = rest
	if i := strings.Index(rest, "/"); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host, port, hasPort = host[:i], host[i+1:], true
	}
	return host, path, port, hasPort
}

// cspAllowedRunes is the character set a source may use. It deliberately has no
// '=', ';', ',', quote, space or newline: a source is concatenated into a header.
// A hash is the exception: cspHash matches it whole, before this check.
const cspAllowedRunes = ":/.-_*'%@~+"

// cspHash matches the hash sources that BlogFlow accepts: the digest of one
// <style> block in base64, with or without its padding.
var cspHash = regexp.MustCompile(`^'(?:sha256-[A-Za-z0-9+/]{43}=?|sha384-[A-Za-z0-9+/]{64}|sha512-[A-Za-z0-9+/]{86}(?:==)?)'$`)

// IsCSPHash reports whether v is a hash source that style_src accepts. A
// relaxed policy drops it, because browsers ignore 'unsafe-inline' next to a
// hash.
func IsCSPHash(v string) bool { return cspHash.MatchString(v) }

// bareKeywords are the CSP keywords that must be quoted. Checked without their
// quotes, in any case, so an operator who wrote self gets a message that says
// what to write instead.
var bareKeywords = []string{"self", "none", "unsafe-inline", "unsafe-eval", "unsafe-hashes"}

// ValidateCSPList validates one source list and returns every failure in it.
//
// The order is fixed, and the first failure in an entry wins, so an operator sees
// one message per entry rather than a cascade. Per list: 1 empty or null, 2 more
// than 32 entries, 11 'none' next to another source, 13 'unsafe-inline' next to a
// hash (style_src only). Per entry: 3 longer than 256 bytes, then 5 a nonce and 6
// a malformed hash (style_src only) and 4 the characters (5 and 6 run first so a
// padded hash gets the message that names it), then 7 a quoted keyword, 8 a
// keyword written without quotes, 9 a scheme written without its colon, and 10
// the grammar.
// For style-src, 6 accepts a well-formed hash.
// Over the three lists: 12 their combined size.
// No message and no FieldError.Value carries the refused value: a value can hold
// anything, and a log line or an error page must not echo it back.
func ValidateCSPList(list CSPList, values []string) []FieldError {
	field := list.field()

	// 1. Empty or null.
	if len(values) == 0 {
		msg := "must list at least one source. Remove the key to use the default"
		if list.acceptsNone() {
			msg = "must list at least one source. Remove the key to use the default, or list only 'none', with the single quotes, to allow nothing"
		}
		return []FieldError{{Field: field, Message: msg}}
	}

	// 2. Too many entries: refuse the list and stop, rather than send 33
	// positions of the same complaint.
	if len(values) > maxCSPSources {
		return []FieldError{{
			Field:   field,
			Value:   len(values),
			Message: fmt.Sprintf("has %d sources; the limit is %d", len(values), maxCSPSources),
		}}
	}

	var errs []FieldError
	noneAt := 0
	for i, v := range values {
		pos := i + 1
		if v == "'none'" {
			noneAt = pos
		}
		if msg, ok := checkCSPSource(list, pos, v); !ok {
			errs = append(errs, FieldError{Field: field, Value: pos, Message: msg})
		}
	}

	// 13. 'unsafe-inline' next to a hash: browsers ignore 'unsafe-inline' then, so
	// the list would allow less than the operator wrote.
	if list == CSPStyleSrc && slices.Contains(values, "'unsafe-inline'") && slices.ContainsFunc(values, IsCSPHash) {
		errs = append(errs, FieldError{
			Field:   field,
			Value:   len(values),
			Message: "has 'unsafe-inline' and a hash, and browsers ignore 'unsafe-inline' next to a hash. Keep one of the two",
		})
	}

	// 11. 'none' next to another entry. Browsers ignore it there, so the list
	// would allow more than the operator wrote.
	if noneAt > 0 && len(values) > 1 && list.acceptsNone() {
		errs = append(errs, FieldError{
			Field:   field,
			Value:   len(values),
			Message: "'none' must be the only source, because browsers ignore it next to others. Remove 'none', or remove the other sources",
		})
	}
	return errs
}

// checkCSPSource validates one entry. It returns the message and whether the
// entry is acceptable.
func checkCSPSource(list CSPList, pos int, v string) (string, bool) {
	// 3. Size. The message prints the length, never the value.
	if len(v) > maxCSPSourceBytes {
		return fmt.Sprintf("source %d is longer than %d bytes", pos, maxCSPSourceBytes), false
	}

	// 5 and 6 run first so a hash or a nonce gets the message that names it,
	// rather than the generic one about '='. Both are read only by style-src.
	//
	// The prefix is matched with or without the leading quote, because a shell
	// strips the quotes an operator wrote. A host that merely starts with the
	// letters is not a hash, which is why this is a prefix test on the value.
	lower := strings.ToLower(v)
	bare := strings.TrimPrefix(lower, "'")
	if list == CSPStyleSrc {
		// A nonce has to differ on every response and stand in the page's
		// markup, and BlogFlow sends one header built from configuration.
		if strings.HasPrefix(bare, "nonce-") {
			return fmt.Sprintf("source %d is a nonce, which BlogFlow does not support. Move the styles to a file under static/, or use the hash of the <style> block, or add 'unsafe-inline'", pos), false
		}
		if strings.HasPrefix(bare, "sha256-") || strings.HasPrefix(bare, "sha384-") || strings.HasPrefix(bare, "sha512-") {
			switch {
			case IsCSPHash(v):
				return "", true
			case strings.ContainsAny(v, " ,;\t\r\n"): // check 4 names this mistake
			case !strings.HasPrefix(v, "'") || !strings.HasSuffix(v, "'"):
				return fmt.Sprintf("source %d must be written with the single quotes around the hash. YAML and shells remove them unless double quotes go around the value", pos), false
			default:
				return fmt.Sprintf("source %d is not a hash that BlogFlow accepts. Write 'sha256-, 'sha384- or 'sha512- (the name in lower case), the digest in base64 with + and /, and a closing quote, as Chrome's console prints it for a blocked style block", pos), false
			}
		}
	}

	// 4. Empty, or a character outside the allowed set. It runs after 5 and 6 so
	// a padded hash gets the message that names it. For images and fonts a hash
	// falls through to here, because no directive there uses one.
	if msg, bad := checkCSPCharacters(pos, v); bad {
		return msg, false
	}

	// 7. Anything with a quote must be one of the keywords this list accepts.
	if strings.Contains(v, "'") {
		if list == CSPStyleSrc && lower == "'none'" {
			return "'none' would block the site's own stylesheet. Use 'self'", false
		}
		for _, kw := range list.keywords() {
			if v == kw {
				return "", true
			}
		}
		return otherKeywordMessage(list, pos), false
	}

	// 8. A keyword written without its quotes, with or without a trailing colon
	// (self:, none: and unsafe-inline: are scheme-shaped typos for the keyword).
	bareKeyword := strings.TrimSuffix(lower, ":")
	for _, kw := range bareKeywords {
		if bareKeyword != kw {
			continue
		}
		if list.hasKeyword("'" + kw + "'") {
			return fmt.Sprintf("source %d must be written '%s', with the single quotes. YAML and shells remove them unless double quotes go around the value", pos, kw), false
		}
		return otherKeywordMessage(list, pos), false
	}

	// 9. A scheme written without its colon.
	if slices.Contains(cspSchemes, lower) {
		return fmt.Sprintf("source %d must be written %s:, with a colon", pos, lower), false
	}

	// 10. A scheme or a host source, through the one parser both the validator
	// and the startup hint use.
	if msg := cspSourceProblem(list, pos, lower); msg != "" {
		return msg, false
	}
	return "", true
}

// cspSourceProblem names what is wrong with a source the grammar refuses, or
// returns "" when the source is acceptable. The three mistakes worth their own
// message are an underscore in a host (browsers ignore the source), a "*" in a
// path (browsers read it literally) and a port that does not exist; everything
// else gets the generic message.
func cspSourceProblem(list CSPList, pos int, v string) string {
	host, path, port, hasPort := cspLooseParts(v)
	if strings.Contains(host, "_") {
		return fmt.Sprintf("source %d has an underscore in its host, and browsers ignore such a source. Use a wildcard for that part, such as https://*.example.com", pos)
	}
	if strings.Contains(path, "*") {
		return fmt.Sprintf("source %d has a * in its path, which browsers do not read as a wildcard. To allow a folder, end the path with /, such as https://images.example.com/photos/", pos)
	}
	if hasPort && port != "*" && port != "" && strings.Trim(port, "0123456789") == "" {
		if n, err := strconv.Atoi(port); err == nil && (n < 1 || n > 65535) {
			return fmt.Sprintf("source %d has a port that does not exist. Use a number from 1 to 65535, or leave the port out", pos)
		}
	}
	// A scheme, written either on its own (https:) or before "://"
	// (https://host). Both forms are refused when the scheme is not one of the
	// four: htps://, ws:// and ftp:// are the typos and the protocols an
	// operator reaches for, and they match nothing.
	if scheme, ok := cspSchemeOf(v); ok {
		if !slices.Contains(cspSchemes, scheme) {
			if list == CSPStyleSrc {
				return fmt.Sprintf("source %d is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://styles.example.com", pos)
			}
			return fmt.Sprintf("source %d is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://images.example.com", pos)
		}
		// A bare scheme source is complete in itself; a scheme before "://"
		// still has a host to parse.
		if !strings.Contains(v, "://") {
			return ""
		}
	}
	if _, ok := parseCSPSource(v); !ok {
		return fmt.Sprintf("source %d is not a valid source. Use a scheme such as https:, or a host such as https://images.example.com", pos)
	}
	return ""
}

// checkCSPCharacters reports the first character problem in v, and whether there
// was one. Spaces, commas and semicolons get their own message because they are
// the mistakes an operator makes when copying a list between site.yaml and an
// environment variable.
func checkCSPCharacters(pos int, v string) (string, bool) {
	if v == "" {
		return fmt.Sprintf("source %d is empty. Remove it, or give it a value", pos), true
	}
	if strings.ContainsAny(v, " ,;\t\r\n") {
		return fmt.Sprintf("source %d must be a single source, without spaces, commas or semicolons. In site.yaml, write each source as its own list item. In the environment variable, put a comma between sources", pos), true
	}
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune(cspAllowedRunes, r):
		default:
			return fmt.Sprintf("source %d contains a character that is not allowed, such as a double quote, a question mark or a letter outside ASCII. Use a form such as https://images.example.com", pos), true
		}
	}
	return "", false
}

// hasKeyword reports whether the list accepts kw, quotes included.
func (l CSPList) hasKeyword(kw string) bool {
	for _, k := range l.keywords() {
		if k == kw {
			return true
		}
	}
	return false
}

func otherKeywordMessage(list CSPList, pos int) string {
	if list == CSPStyleSrc {
		return fmt.Sprintf("source %d is not a keyword that this list accepts. Use 'self', 'unsafe-inline', or a host such as https://styles.example.com", pos)
	}
	return fmt.Sprintf("source %d is not a keyword that this list accepts. Use 'self', a scheme such as https:, or a host such as https://images.example.com", pos)
}

// ValidateCSPSources validates the three lists and their combined size.
func ValidateCSPSources(c CSPConfig) []FieldError {
	var errs []FieldError
	for _, l := range []struct {
		list   CSPList
		values []string
	}{
		{CSPImgSrc, c.ImgSrc},
		{CSPFontSrc, c.FontSrc},
		{CSPStyleSrc, c.StyleSrc},
	} {
		errs = append(errs, ValidateCSPList(l.list, l.values)...)
	}

	// 12. The three lists together become one header.
	total := CSPSerializedBytes(c)
	if total > maxCSPSerializedBytes {
		errs = append(errs, FieldError{
			Field:   "server.csp",
			Value:   total,
			Message: fmt.Sprintf("the source lists are %d bytes together; the limit is %d, because reverse proxies limit the size of response headers. Use fewer or shorter sources, for example https://*.example.com for several hosts", total, maxCSPSerializedBytes),
		})
	}
	return errs
}

// CSPSerializedBytes is the space the three lists take in the header, in bytes.
func CSPSerializedBytes(c CSPConfig) int {
	return len(strings.Join(c.ImgSrc, " ")) + len(strings.Join(c.FontSrc, " ")) + len(strings.Join(c.StyleSrc, " "))
}

// EffectiveCSPSources returns the list a policy must use: the documented default
// when the key is absent, 'self' when the list breaks any rule, and the list
// itself otherwise.
//
// "Absent" is nil and nothing else. An empty non-nil list is a list the operator
// wrote, and the validator refuses it, so the restrictive fallback applies: a
// Config built without Load (a CLI override, an embedder, a test) must never
// degrade to something wider than what the operator wrote.
func EffectiveCSPSources(list CSPList, values []string) []string {
	if values == nil {
		return list.defaults()
	}
	if len(ValidateCSPList(list, values)) > 0 {
		return []string{"'self'"}
	}
	return values
}

// AllowsAnyHost reports whether one of the two lists allows images or fonts from
// any host, which is the case the startup hint is about. It reads the same parse
// the validator uses, so the hint cannot claim a restriction the validator does
// not see, or stay silent about one it does.
func AllowsAnyHost(c CSPConfig) bool {
	for _, values := range [][]string{
		EffectiveCSPSources(CSPImgSrc, c.ImgSrc),
		EffectiveCSPSources(CSPFontSrc, c.FontSrc),
	} {
		for _, v := range values {
			src, ok := parseCSPSource(v)
			if !ok {
				continue
			}
			if src.host == "*" {
				return true
			}
			if src.host == "" && (src.scheme == "http" || src.scheme == "https") {
				return true
			}
		}
	}
	return false
}
