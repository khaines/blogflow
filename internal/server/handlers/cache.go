package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/khaines/blogflow/internal/config"
)

// xmlKey identifies the published state a cached XML body or the static
// homepage was built from: the content+search generation and the configuration
// generation.
//
// The two numbers are compared for equality only, never by size. An overlapping
// reload can publish generation 5 after generation 6 (#317), so a key has no
// total order; "the document I hold is newer" is not a fact this cache can
// establish.
type xmlKey struct {
	content uint64
	config  uint64
}

// cachedXML is one fully serialized XML response body plus the validators and
// the content type derived from it. It is immutable once built.
//
// It holds no snapshot and no configuration, so a superseded *config.Config -
// and the webhook secret in it - cannot stay reachable through the cache.
type cachedXML struct {
	key         xmlKey
	body        []byte
	etag        string
	contentType string
}

// siteState is one consistent view of what an anonymous XML route reads: the
// key that describes it, the configuration it was published with, and the
// content snapshot. Every body is built from one such value and stored under its
// key, so the key always describes the body it names.
type siteState struct {
	key  xmlKey
	cfg  *config.Config
	snap *SiteSnapshot
}

// xmlBuilder serializes the document for st and returns it with its content
// type. ctx is for logging only: it names the request that happened to meet
// the cache miss. The body, the content type and the ETag must be a function
// of st alone — the body is cached and served to later requests — and the
// build must not abort on ctx cancellation, for the same reason.
type xmlBuilder func(ctx context.Context, st siteState) (body []byte, contentType string, err error)

// xmlCache caches the serialized body of one anonymous XML route (the feed, the
// sitemap) per published state. Feed and sitemap requests are unauthenticated
// and unrate-limited, so without this every request would rebuild, XML-encode
// and SHA-256 the whole document (up to 50k URLs).
//
// Normally one build happens per published state: a burst of requests that meet
// an empty cache costs one build, and every later request for the same state
// reads the cached bytes. A build is not coalesced across states and a build
// that fails is not remembered (the next request tries again), so "one build per
// state" is the normal case, not a guarantee.
type xmlCache struct {
	mu  sync.Mutex
	cur atomic.Pointer[cachedXML]
}

// get returns the cached document for the state load reports, building it via
// build on a miss. load must return the published state as one value; build must
// be deterministic for it, so the cached ETag stays stable. ctx is handed to
// build for logging only; it never changes the document.
//
// The fast path compares the published key without taking the lock. On a miss
// the state is read again under the lock, so a request never builds from a state
// that was already replaced when it took the lock. A reload can still publish
// during the build. The stored document is then out of date, but its key no
// longer matches, so the next request builds again.
func (c *xmlCache) get(ctx context.Context, load func() siteState, build xmlBuilder) (*cachedXML, error) {
	if doc := c.cur.Load(); doc != nil && doc.key == load().key {
		return doc, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Another request may have built it, or a reload may have published a
	// different state, while we waited for the lock.
	st := load()
	if doc := c.cur.Load(); doc != nil && doc.key == st.key {
		return doc, nil
	}

	body, contentType, err := build(ctx, st)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	doc := &cachedXML{
		key:         st.key,
		body:        body,
		etag:        fmt.Sprintf(`"%x"`, sum[:8]),
		contentType: contentType,
	}
	c.cur.Store(doc)
	return doc, nil
}

// encodeXML serialises v as an indented XML document with the standard header.
func encodeXML(v any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeCachedXML writes a cached XML document with HTTP caching headers
// (Cache-Control, ETag) and answers a conditional request with 304 Not Modified
// when the client's entity tag matches.
//
// There is deliberately no Last-Modified header. The only date these documents
// could offer is the newest post's, and comparing it to If-Modified-Since told
// clients "not modified" for a body that had changed: an edited post keeps its
// date, and a post added with an older date does not move the newest one. A
// client that sends only a date therefore gets the whole document (an exact
// ETag still saves it), and no cache in front can compare the wrong date.
func writeCachedXML(w http.ResponseWriter, r *http.Request, doc *cachedXML) {
	w.Header().Set("Content-Type", doc.contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("ETag", doc.etag)

	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, doc.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	_, _ = w.Write(doc.body)
}

// etagMatches reports whether the If-None-Match header value matches the given
// ETag. It handles the wildcard "*" and comma-separated lists of ETags per
// RFC 7232 §3.2.
//
// It iterates the header with strings.SplitSeq so a client cannot make the
// server allocate a slice per comma.
func etagMatches(inmHeader, etag string) bool {
	if strings.TrimSpace(inmHeader) == "*" {
		return true
	}
	for field := range strings.SplitSeq(inmHeader, ",") {
		field = strings.TrimSpace(field)
		// Strip weak prefix for comparison (RFC 7232 §2.3.2 weak comparison).
		field = strings.TrimPrefix(field, "W/")
		if field == etag {
			return true
		}
	}
	return false
}
