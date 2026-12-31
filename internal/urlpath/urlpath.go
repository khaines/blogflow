// Package urlpath builds the URL path of a post, a page or a tag, and
// normalises the base URL that those paths are appended to.
//
// It is the one producer of those paths. The feed, the sitemap, the search
// results, the tag pagination links and the template functions all build them
// here, so a change to the escaping rule cannot make one producer disagree with
// another.
//
// The identities in a feed are not built here: see entryID in
// internal/server/handlers/feed.go, which is frozen at what v0.5.0 wrote.
package urlpath

import (
	"net/url"
	"strings"
	"unicode"
)

// Post returns the URL path of a post: /posts/ plus the slug, encoded as one
// path segment.
//
// A slug may hold characters that are not legal in a URL path, such as '?',
// '#', ' ', '<' or '%'. Emitting those raw produces a malformed URL: an
// unescaped '?' truncates the path and pushes the rest into a query string,
// '#' turns it into a fragment, and a bare '%' makes the URL unparseable.
func Post(slug string) string {
	return "/posts/" + url.PathEscape(slug)
}

// Page returns the URL path of a static page: /pages/ plus the slug, encoded as
// one path segment. The route is /pages/{slug}; see handlers.PageHandler.
func Page(slug string) string {
	return "/pages/" + url.PathEscape(slug)
}

// TagKey returns the key a tag is stored and looked up under. It is trimmed and
// lowercased, which is how the content index builds its tag lists, so `Go`,
// `go` and ` go ` name one tag.
func TagKey(tag string) string {
	return strings.ToLower(strings.TrimSpace(tag))
}

// Tag returns the URL path of a tag page: /tags/ plus the encoded key.
func Tag(tag string) string {
	return "/tags/" + url.PathEscape(TagKey(tag))
}

// UsableTag reports whether a tag can have a working link, so the content scanner keeps it. A tag is kept only
// when its key (TagKey: trimmed and lowercased) is a single path segment a browser can build a request for and
// the router serves: not empty (an empty key has no tag page), not "." or ".." (a URL parser removes a dot
// segment before it builds the request), not "/" (the router's single-segment wildcard does not match a
// segment that decodes to exactly a slash), and every character printable: a control or other non-printing
// character (tab, escape, zero-width space) has no place in a URL a reader, a proxy or a log can carry safely.
//
// A key that holds a slash among other characters ("ci/cd") is fine: the link carries it as %2F and the router
// decodes it back. Kept: " go " (-> go), ".net", "c++", "ci/cd", CJK and Cyrillic tags, "%2F" as literal text.
// Refused: ".", "..", "/", "   ", and a tag whose key holds a tab, an escape or a zero-width space (whitespace at either end is trimmed first, so "go\t" is kept as "go").
func UsableTag(tag string) bool {
	key := TagKey(tag)
	if key == "" || key == "." || key == ".." || key == "/" {
		return false
	}
	for _, r := range key {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// Base returns baseURL without its trailing slashes, so that appending a path
// which starts with "/" gives exactly one slash. v0.5.0 accepted a base_url
// ending in "/" and wrote "//posts/...", which the router answers with a
// redirect instead of the post.
//
// Use it for links only. The identity of a feed entry is frozen at the value
// v0.5.0 wrote and must not be trimmed (see handlers.entryID).
func Base(baseURL string) string {
	return strings.TrimRight(baseURL, "/")
}
