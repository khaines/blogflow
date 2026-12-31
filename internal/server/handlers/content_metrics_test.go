package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/khaines/blogflow/internal/content"
)

// spanFromRecorder starts a span, runs fn with the span's context injected
// into the request, and returns the finished span for attribute assertions.
func spanFromRecorder(t *testing.T, r *http.Request, fn func(*http.Request)) tracetest.SpanStub {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	ctx, span := tp.Tracer("test").Start(r.Context(), "test-span")

	fn(r.WithContext(ctx))

	span.End()
	stubs := exporter.GetSpans()
	if len(stubs) == 0 {
		t.Fatal("expected at least one span")
	}
	return stubs[0]
}

func TestRecordContentView_PostCounter(t *testing.T) {
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePost, "hello"))

	req := httptest.NewRequest(http.MethodGet, "/posts/hello", nil)
	RecordContentView(req, ContentTypePost, "hello", "Hello World", []string{"go", "blog"})

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePost, "hello"))
	if after-before != 1 {
		t.Errorf("expected counter to increment by 1, got delta %f", after-before)
	}
}

func TestRecordContentView_PageCounter(t *testing.T) {
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePage, "about"))

	req := httptest.NewRequest(http.MethodGet, "/pages/about", nil)
	RecordContentView(req, ContentTypePage, "about", "About Me", nil)

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePage, "about"))
	if after-before != 1 {
		t.Errorf("expected counter to increment by 1, got delta %f", after-before)
	}
}

func TestRecordContentView_TagCounter(t *testing.T) {
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeTag, "golang"))

	req := httptest.NewRequest(http.MethodGet, "/tags/golang", nil)
	RecordContentView(req, ContentTypeTag, "golang", "", nil)

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeTag, "golang"))
	if after-before != 1 {
		t.Errorf("expected counter to increment by 1, got delta %f", after-before)
	}
}

func TestRecordContentView_ListCounter(t *testing.T) {
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeList, ""))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	RecordContentView(req, ContentTypeList, "", "Posts", nil)

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeList, ""))
	if after-before != 1 {
		t.Errorf("expected counter to increment by 1, got delta %f", after-before)
	}
}

func TestRecordContentView_PostsListCounter(t *testing.T) {
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePostsList, ""))

	req := httptest.NewRequest(http.MethodGet, "/posts", nil)
	RecordContentView(req, ContentTypePostsList, "", "Posts", nil)

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePostsList, ""))
	if after-before != 1 {
		t.Errorf("expected counter to increment by 1, got delta %f", after-before)
	}
}

func TestRecordContentView_HomeCounter(t *testing.T) {
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeHome, "welcome"))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	RecordContentView(req, ContentTypeHome, "welcome", "Welcome", nil)

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypeHome, "welcome"))
	if after-before != 1 {
		t.Errorf("expected counter to increment by 1, got delta %f", after-before)
	}
}

func TestRecordContentView_MultipleIncrements(t *testing.T) {
	// Use a unique slug to avoid interference from other tests.
	slug := "multi-test-post"
	before := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePost, slug))

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/posts/"+slug, nil)
		RecordContentView(req, ContentTypePost, slug, "Multi Test", nil)
	}

	after := testutil.ToFloat64(contentViewsTotal.WithLabelValues(ContentTypePost, slug))
	if after-before != 5 {
		t.Errorf("expected counter to increment by 5, got delta %f", after-before)
	}
}

func TestRecordContentView_SpanAttributes_Post(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/posts/hello", nil)
	stub := spanFromRecorder(t, req, func(r *http.Request) {
		RecordContentView(r, ContentTypePost, "hello-span", "Hello Span", []string{"go", "testing"})
	})

	assertAttr(t, stub.Attributes, "content.type", ContentTypePost)
	assertAttr(t, stub.Attributes, "content.slug", "hello-span")
	assertAttr(t, stub.Attributes, "content.title", "Hello Span")
	assertSliceAttr(t, stub.Attributes, "content.tags", []string{"go", "testing"})
}

func TestRecordContentView_SpanAttributes_NoTags(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/pages/about", nil)
	stub := spanFromRecorder(t, req, func(r *http.Request) {
		RecordContentView(r, ContentTypePage, "about-span", "About Span", nil)
	})

	assertAttr(t, stub.Attributes, "content.type", ContentTypePage)
	assertAttr(t, stub.Attributes, "content.slug", "about-span")
	assertAttr(t, stub.Attributes, "content.title", "About Span")
	assertNoAttr(t, stub.Attributes, "content.tags")
}

func TestRecordContentView_SpanAttributes_EmptySlug(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	stub := spanFromRecorder(t, req, func(r *http.Request) {
		RecordContentView(r, ContentTypeList, "", "Posts", nil)
	})

	assertAttr(t, stub.Attributes, "content.type", ContentTypeList)
	assertAttr(t, stub.Attributes, "content.slug", "")
	assertAttr(t, stub.Attributes, "content.title", "Posts")
	assertNoAttr(t, stub.Attributes, "content.tags")
}

func TestRecordContentView_NoopSpan(t *testing.T) {
	// When OTel is not configured, SpanFromContext returns a no-op span.
	// RecordContentView must not panic in this case.
	req := httptest.NewRequest(http.MethodGet, "/posts/safe", nil)
	RecordContentView(req, ContentTypePost, "safe", "Safe Post", []string{"test"})
	// No panic = pass. Counter still increments.
}

// assertAttr checks that the attribute list contains the given key with the
// expected string value.
func assertAttr(t *testing.T, attrs []attribute.KeyValue, key, want string) {
	t.Helper()
	for _, a := range attrs {
		if string(a.Key) == key {
			if got := a.Value.AsString(); got != want {
				t.Errorf("attribute %s = %q, want %q", key, got, want)
			}
			return
		}
	}
	t.Errorf("attribute %s not found", key)
}

// assertSliceAttr checks that the attribute list contains the given key with
// the expected string slice value.
func assertSliceAttr(t *testing.T, attrs []attribute.KeyValue, key string, want []string) {
	t.Helper()
	for _, a := range attrs {
		if string(a.Key) == key {
			got := a.Value.AsStringSlice()
			if len(got) != len(want) {
				t.Errorf("attribute %s has %d elements, want %d", key, len(got), len(want))
				return
			}
			for i := range got {
				if got[i] != want[i] {
					t.Errorf("attribute %s[%d] = %q, want %q", key, i, got[i], want[i])
				}
			}
			return
		}
	}
	t.Errorf("attribute %s not found", key)
}

// assertNoAttr checks that the attribute key is not present.
func assertNoAttr(t *testing.T, attrs []attribute.KeyValue, key string) {
	t.Helper()
	for _, a := range attrs {
		if string(a.Key) == key {
			t.Errorf("attribute %s should not be present, got %v", key, a.Value)
			return
		}
	}
}

// newTestViews returns a fresh CounterVec for the prune tests: they run
// against their own vector, never the registered contentViewsTotal, and never
// in parallel with the tests of this package that record views on it.
func newTestViews(t *testing.T) *prometheus.CounterVec {
	t.Helper()
	return prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "test_content_views_total"},
		[]string{"type", "slug"},
	)
}

// pruneKey is the live-set key format of PruneContentViews.
func pruneKey(contentType, slug string) string { return contentType + "\x00" + slug }

// TestPruneContentViews keeps one row per ContentType* constant: the live
// series of that type survives the prune, and a stale series of the same type
// does not — including the home series of a page that is no longer in the
// index and the list types, which live under the empty slug.
func TestPruneContentViews(t *testing.T) {
	for _, row := range []struct{ contentType, slug string }{
		{ContentTypePost, "hello"},
		{ContentTypePage, "about"},
		{ContentTypeTag, "go"},
		{ContentTypeList, ""},
		{ContentTypePostsList, ""},
		{ContentTypeHome, "about"},
	} {
		vec := newTestViews(t)
		vec.WithLabelValues(row.contentType, row.slug).Inc()
		vec.WithLabelValues(row.contentType, "stale").Inc()
		pruneContentViews(vec, map[string]bool{pruneKey(row.contentType, row.slug): true})

		// One series left proves the stale one went; reading the live one
		// proves it was not modified (reading a missing series recreates it
		// at zero, which fails the value check below).
		if got := testutil.CollectAndCount(vec); got != 1 {
			t.Errorf("%s/%q: %d series survived, want 1", row.contentType, row.slug, got)
			continue
		}
		if got := testutil.ToFloat64(vec.WithLabelValues(row.contentType, row.slug)); got != 1 {
			t.Errorf("%s/%q: the live series = %v, want 1", row.contentType, row.slug, got)
		}
	}
}

// prunedSeriesKeys returns the set of "type\x00slug" keys a fresh gather of vec
// holds. It gathers through a temporary registry so reading the keys never
// recreates a series the way testutil.ToFloat64 does.
func prunedSeriesKeys(t *testing.T, vec *prometheus.CounterVec) map[string]bool {
	t.Helper()
	reg := prometheus.NewRegistry()
	if err := reg.Register(vec); err != nil {
		t.Fatalf("registering the test vector: %v", err)
	}
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering the test vector: %v", err)
	}
	keys := make(map[string]bool)
	for _, f := range fams {
		for _, m := range f.GetMetric() {
			var ctype, slug string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "type":
					ctype = lp.GetValue()
				case "slug":
					slug = lp.GetValue()
				}
			}
			keys[ctype+"\x00"+slug] = true
		}
	}
	return keys
}

// TestPruneContentViewsForLiveSet exercises the live-set construction of
// PruneContentViews through pruneContentViewsFor — one live and one stale series
// per ContentType* constant. The stale series of each type is gone and the live
// series survives. Removing a live-set row from pruneContentViewsFor (the
// BySlug, PageBySlug or ByTag loop, the home row, or either list row) drops that
// type's live series and fails this test; TestPruneContentViews keeps the
// deleter itself pinned.
func TestPruneContentViewsForLiveSet(t *testing.T) {
	idx := &content.Index{
		BySlug:     map[string]*content.Post{"live-post": {Slug: "live-post"}},
		PageBySlug: map[string]*content.Post{"live-page": {Slug: "live-page"}, "home-page": {Slug: "home-page"}},
		ByTag:      map[string][]*content.Post{"live-tag": {{Slug: "live-post"}}},
	}
	homepage := "page:home-page"

	vec := newTestViews(t)
	live := [][2]string{
		{ContentTypePost, "live-post"},
		{ContentTypePage, "live-page"},
		{ContentTypeTag, "live-tag"},
		{ContentTypeList, ""},
		{ContentTypePostsList, ""},
		{ContentTypeHome, "home-page"},
	}
	for _, lv := range live {
		vec.WithLabelValues(lv[0], lv[1]).Inc()   // the live series of the type
		vec.WithLabelValues(lv[0], "stale").Inc() // a stale series of the same type
	}

	pruneContentViewsFor(vec, idx, homepage)

	keys := prunedSeriesKeys(t, vec)
	for _, lv := range live {
		if keys[pruneKey(lv[0], "stale")] {
			t.Errorf("%s: the stale series survived the prune", lv[0])
		}
		if !keys[pruneKey(lv[0], lv[1])] {
			t.Errorf("%s/%q: the live series is gone", lv[0], lv[1])
		}
	}
	if got := len(keys); got != len(live) {
		t.Errorf("%d series survived, want %d", got, len(live))
	}
}

// TestPruneThenRecordResidual pins the delete-then-count residual: a series
// the prune dropped comes back, at zero, when content of that slug is served
// again — a slug that comes back starts at zero.
func TestPruneThenRecordResidual(t *testing.T) {
	vec := newTestViews(t)
	vec.WithLabelValues(ContentTypePost, "gone").Inc()
	pruneContentViews(vec, map[string]bool{})
	if got := testutil.CollectAndCount(vec); got != 0 {
		t.Fatalf("%d series survived the prune, want 0", got)
	}
	vec.WithLabelValues(ContentTypePost, "gone").Inc()
	if got := testutil.ToFloat64(vec.WithLabelValues(ContentTypePost, "gone")); got != 1 {
		t.Errorf("the series that came back = %v, want 1", got)
	}
}

// TestPruneManySeriesNoDeadlock: Collect holds the vector's read lock for the
// whole walk and DeleteLabelValues needs its write lock, so a prune that
// deleted while the collect was still sending deadlocks once one send blocks —
// one series does not hang, so the vector holds many stale series.
func TestPruneManySeriesNoDeadlock(t *testing.T) {
	vec := newTestViews(t)
	for i := range 60 {
		vec.WithLabelValues(ContentTypePost, fmt.Sprintf("post-%d", i)).Inc()
	}
	done := make(chan struct{})
	go func() {
		pruneContentViews(vec, map[string]bool{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pruning deadlocked on a many-series vector")
	}
	if got := testutil.CollectAndCount(vec); got != 0 {
		t.Errorf("%d series survived, want 0", got)
	}
}
