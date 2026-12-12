package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// cachedXML is one fully serialized XML response body plus the validators
// derived from it. It is immutable once built.
type cachedXML struct {
	// gen and cfg identify the inputs the body was built from. A cached
	// document is only reused for an exact (generation, config) match, so a
	// content reload (new snapshot generation) or a config reload (new
	// published *config.Config) invalidates it automatically.
	gen     uint64
	cfg     *config.Config
	body    []byte
	etag    string
	lastMod time.Time
}

// xmlCache caches the serialized body of one anonymous XML route (feed in a
// given format, sitemap) per snapshot generation. Feed and sitemap requests are
// unauthenticated and unrate-limited, so without this every request would
// rebuild, XML-encode and SHA-256 the whole document (up to 50k URLs).
//
// The cached document is keyed on the snapshot generation plus the published
// config pointer. Config reloads store a new *config.Config, so pointer
// identity is an exact "config changed" test without hashing. A miss rebuilds;
// concurrent misses are serialized on mu so a burst costs one build.
type xmlCache struct {
	mu  sync.Mutex
	cur atomic.Pointer[cachedXML]
}

// get returns the cached document for (gen, cfg), building it via build on a
// miss. build must be deterministic for the given generation and config so the
// cached ETag stays stable across requests.
func (c *xmlCache) get(gen uint64, cfg *config.Config, build func() (body []byte, lastMod time.Time, err error)) (*cachedXML, error) {
	if doc := c.cur.Load(); doc != nil && doc.gen == gen && doc.cfg == cfg {
		return doc, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Another request may have built it while we waited for the lock.
	if doc := c.cur.Load(); doc != nil && doc.gen == gen && doc.cfg == cfg {
		return doc, nil
	}

	body, lastMod, err := build()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	doc := &cachedXML{
		gen:     gen,
		cfg:     cfg,
		body:    body,
		etag:    fmt.Sprintf(`"%x"`, sum[:8]),
		lastMod: lastMod,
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
// (Cache-Control, ETag, Last-Modified) and handles conditional requests
// (If-None-Match, If-Modified-Since) by returning 304 Not Modified.
func writeCachedXML(w http.ResponseWriter, r *http.Request, contentType string, doc *cachedXML) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("ETag", doc.etag)
	if !doc.lastMod.IsZero() {
		w.Header().Set("Last-Modified", doc.lastMod.UTC().Format(http.TimeFormat))
	}

	// Conditional: If-None-Match takes precedence (RFC 7232 §3.2).
	// When present, If-Modified-Since MUST be ignored (RFC 7232 §3.3).
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		if etagMatches(inm, doc.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		// ETag did not match — serve fresh response; skip If-Modified-Since.
	} else if !doc.lastMod.IsZero() {
		// Conditional: If-Modified-Since (only when If-None-Match is absent).
		if ims := r.Header.Get("If-Modified-Since"); ims != "" {
			if t, err := http.ParseTime(ims); err == nil {
				if !doc.lastMod.UTC().Truncate(time.Second).After(t.UTC()) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}

	_, _ = w.Write(doc.body)
}

// etagMatches reports whether the If-None-Match header value matches the
// given ETag. It handles the wildcard "*" and comma-separated lists of ETags
// per RFC 7232 §3.2.
func etagMatches(inmHeader, etag string) bool {
	if strings.TrimSpace(inmHeader) == "*" {
		return true
	}
	for _, field := range strings.Split(inmHeader, ",") {
		field = strings.TrimSpace(field)
		// Strip weak prefix for comparison (RFC 7232 §2.3.2 weak comparison).
		field = strings.TrimPrefix(field, "W/")
		if field == etag {
			return true
		}
	}
	return false
}
