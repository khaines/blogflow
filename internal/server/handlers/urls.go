package handlers

import "net/url"

// PostPath returns the canonical URL path for a post slug.
//
// Front-matter validation only requires a slug to be a plain path segment (no
// '/', '\', "..", or NUL), so a slug may still contain characters that are not
// legal in a URL path, such as '?', '#', ' ', '<' or '%'. Emitting those raw
// produces a malformed URL: an unescaped '?' truncates the path and pushes the
// remainder into a query string, '#' turns it into a fragment, and a bare '%'
// makes the URL unparseable. Escaping the slug as a single path segment keeps
// the generated URL correct and it still resolves: the router matches on the
// decoded path, so r.PathValue("slug") returns the original slug.
func PostPath(slug string) string {
	return "/posts/" + url.PathEscape(slug)
}

// PagePath returns the canonical URL path for a static page slug.
// The static page route is /pages/{slug}; see PageHandler.
func PagePath(slug string) string {
	return "/pages/" + url.PathEscape(slug)
}
