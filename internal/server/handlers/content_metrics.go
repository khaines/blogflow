package handlers

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/khaines/blogflow/internal/content"
)

// Content type constants for the blogflow_content_views_total metric.
const (
	ContentTypePost      = "post"
	ContentTypePage      = "page"
	ContentTypeTag       = "tag"
	ContentTypeList      = "list"
	ContentTypePostsList = "posts_list"
	ContentTypeHome      = "home"
)

var contentViewsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "blogflow_content_views_total",
		Help: "Total content views by type and slug.",
	},
	[]string{"type", "slug"},
)

func init() {
	prometheus.MustRegister(contentViewsTotal)
}

// RecordContentView increments the content views counter and annotates the
// active OTel span with content metadata. Call after a successful content
// lookup, before template rendering. The counter records that content was
// found and matched to the request — not that the response was delivered.
//
// contentType is one of the ContentType* constants.
// slug is the content identifier (empty for list and posts_list views;
// the page slug for home-as-page views).
// title is the human-readable content title (empty for tags and lists).
// tags is the content item's tag list; pass nil for content types where
// tagging is not meaningful (tag views, list views).
//
// Cardinality note: each unique (type, slug) pair creates one Prometheus time
// series. For typical blogs (< 1000 posts) this is well within Prometheus
// comfort. For larger sites, consider scrape-time aggregation or rely on
// OTel span attributes for per-slug drill-down.
func RecordContentView(r *http.Request, contentType, slug, title string, tags []string) {
	contentViewsTotal.WithLabelValues(contentType, slug).Inc()

	span := trace.SpanFromContext(r.Context())
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("content.type", contentType),
			attribute.String("content.slug", slug),
			attribute.String("content.title", title),
		)
		if len(tags) > 0 {
			span.SetAttributes(attribute.StringSlice("content.tags", tags))
		}
	}
}

// PruneContentViews drops the series of content that the published index no longer holds, so a removed or
// renamed post, page or tag does not keep its slug in /metrics until the process restarts. A removed slug can
// hold a person's name, and /metrics has no authentication of its own. The deleted slugs are never logged:
// keeping them out of the process is the point. A panic is logged and swallowed: pruning must never fail a
// reload.
//
// Call it after a successful scan has published its new snapshot (the reloader calls it after
// publishContentSnapshot returns, before it reports the reload); a failed scan must not call it — the previous
// index is still serving, so its slugs are still live. The list types keep their empty-slug series; the home
// series stays only while its page is in the index. A request already serving can re-add a dropped series
// until the next prune or restart; each replica prunes its own counter.
//
// A new ContentType* constant must be added to the live set below, or its series are dropped on every reload.
func PruneContentViews(idx *content.Index, homepage string) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Default().Error("content view series pruning failed; removed slugs may stay in /metrics until the next successful reload or restart",
				"panic", fmt.Sprint(rec),
			)
		}
	}()
	pruneContentViewsFor(contentViewsTotal, idx, homepage)
}

// pruneContentViewsFor builds the live set from idx and homepage and prunes vec
// to it. The vec parameter lets the unit tests pass a fresh CounterVec and
// exercise the live-set construction below, not only the deleter in
// pruneContentViews.
func pruneContentViewsFor(vec *prometheus.CounterVec, idx *content.Index, homepage string) {
	live := make(map[string]bool, len(idx.BySlug)+len(idx.PageBySlug)+len(idx.ByTag)+2)
	for slug := range idx.BySlug {
		live[ContentTypePost+"\x00"+slug] = true
	}
	for slug := range idx.PageBySlug {
		live[ContentTypePage+"\x00"+slug] = true
	}
	for tag := range idx.ByTag {
		live[ContentTypeTag+"\x00"+tag] = true
	}
	if home, ok := strings.CutPrefix(homepage, "page:"); ok {
		if _, exists := idx.PageBySlug[home]; exists {
			live[ContentTypeHome+"\x00"+home] = true
		}
	}
	live[ContentTypeList+"\x00"] = true
	live[ContentTypePostsList+"\x00"] = true
	pruneContentViews(vec, live)
}

// pruneContentViews collects the current series of vec and deletes every series not in live. Collect holds the
// vector's read lock for the whole walk and DeleteLabelValues needs its write lock, so the collect runs in a
// goroutine that closes ch when it returns, and the deletes happen only after that — deleting mid-collect
// deadlocks once one send blocks. The vec parameter lets the unit tests pass a fresh CounterVec.
func pruneContentViews(vec *prometheus.CounterVec, live map[string]bool) {
	ch := make(chan prometheus.Metric)
	var collected []prometheus.Metric
	go func() {
		defer close(ch)
		// A panic inside Collect would otherwise end the process: the recover in
		// PruneContentViews covers the calling goroutine, not this one.
		defer func() {
			if rec := recover(); rec != nil {
				slog.Default().Error("content view series pruning failed; removed slugs may stay in /metrics until the next successful reload or restart",
					"panic", fmt.Sprint(rec),
				)
			}
		}()
		vec.Collect(ch)
	}()
	for m := range ch {
		collected = append(collected, m)
	}
	for _, m := range collected {
		var dm dto.Metric
		if err := m.Write(&dm); err != nil {
			continue
		}
		var ctype, slug string
		for _, lp := range dm.GetLabel() {
			switch lp.GetName() {
			case "type":
				ctype = lp.GetValue()
			case "slug":
				slug = lp.GetValue()
			}
		}
		if !live[ctype+"\x00"+slug] {
			vec.DeleteLabelValues(ctype, slug)
		}
	}
}
