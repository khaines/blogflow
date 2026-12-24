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
