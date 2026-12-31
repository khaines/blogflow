package handlers

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
)

// testState builds a siteState for the cache tests. The snapshot is nil unless
// the test cares about content.
func testState(contentGen, cfgGen uint64) siteState {
	return siteState{
		key:  xmlKey{content: contentGen, config: cfgGen},
		cfg:  config.Default(),
		snap: &SiteSnapshot{Generation: contentGen},
	}
}

// builderOf returns a builder that records the generations it was called with
// and produces a body that names them.
func builderOf(calls *[]xmlKey) xmlBuilder {
	return func(_ context.Context, st siteState) ([]byte, string, error) {
		if calls != nil {
			*calls = append(*calls, st.key)
		}
		return []byte("body-" + itoa(st.key.content) + "-" + itoa(st.key.config)), "application/xml", nil
	}
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// TestLoadSiteState_UsesThePublishedNumbers pins where the key's numbers come
// from: the state that was actually published, not the counters that a reload
// takes a number from before it publishes anything. A reload that is still
// building must not change the key of what is being served.
func TestLoadSiteState_UsesThePublishedNumbers(t *testing.T) {
	t.Parallel()

	d := NewDeps(nil, &content.Index{}, nil)
	d.NextGeneration() // a reload took its number and is still building
	d.cfgGen.Add(1)    // a config reload took its number too

	if got, want := d.loadSiteState().key, (xmlKey{}); got != want {
		t.Fatalf("key = %+v, want the published state's numbers %+v", got, want)
	}
}

// TestXMLCache_ReusesWithinGeneration verifies one build per published state.
func TestXMLCache_ReusesWithinGeneration(t *testing.T) {
	t.Parallel()

	var c xmlCache
	var calls []xmlKey
	build := builderOf(&calls)
	st := testState(3, 1)
	load := func() siteState { return st }

	first, err := c.get(context.Background(), load, build)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	second, err := c.get(context.Background(), load, build)
	if err != nil {
		t.Fatalf("second get: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("builds = %d, want 1", len(calls))
	}
	if first != second {
		t.Fatal("the second request did not return the cached document")
	}
}

// TestXMLCache_InvalidatesOnEitherGeneration verifies that a new content
// generation and a new configuration generation each invalidate the entry.
func TestXMLCache_InvalidatesOnEitherGeneration(t *testing.T) {
	t.Parallel()

	var c xmlCache
	var calls []xmlKey
	build := builderOf(&calls)
	st := testState(3, 1)
	load := func() siteState { return st }

	if _, err := c.get(context.Background(), load, build); err != nil {
		t.Fatalf("get: %v", err)
	}
	st = testState(4, 1) // content reload
	if _, err := c.get(context.Background(), load, build); err != nil {
		t.Fatalf("get after a content reload: %v", err)
	}
	st = testState(4, 2) // config reload
	if _, err := c.get(context.Background(), load, build); err != nil {
		t.Fatalf("get after a config reload: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("builds = %d, want 3 (%v)", len(calls), calls)
	}
}

// TestXMLCache_ConcurrentMissesBuildOnce verifies that a burst against an empty
// cache costs one build.
func TestXMLCache_ConcurrentMissesBuildOnce(t *testing.T) {
	t.Parallel()

	var c xmlCache
	var builds atomic.Int64
	build := func(context.Context, siteState) ([]byte, string, error) {
		builds.Add(1)
		time.Sleep(5 * time.Millisecond)
		return []byte("<doc>slow</doc>"), "application/xml", nil
	}
	st := testState(1, 0)
	load := func() siteState { return st }

	const workers = 32
	docs := make([]*cachedXML, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			doc, err := c.get(context.Background(), load, build)
			if err != nil {
				t.Errorf("get: %v", err)
				return
			}
			docs[i] = doc
		}()
	}
	wg.Wait()

	if got := builds.Load(); got != 1 {
		t.Fatalf("builds = %d, want 1 (concurrent misses must not each rebuild)", got)
	}
	for i, doc := range docs {
		if doc == nil || doc != docs[0] {
			t.Fatalf("worker %d got a different document", i)
		}
	}
}

// TestXMLCache_StateIsReadUnderTheLock pins where the published state is read.
// A request that misses must read it again while it holds the lock, so it builds
// what is published when it starts building rather than what it saw before it
// queued. Reading it once, outside the lock, is the defect: an older request can
// then install a document for a state that is no longer current.
func TestXMLCache_StateIsReadUnderTheLock(t *testing.T) {
	t.Parallel()

	var c xmlCache
	build := builderOf(nil)

	// Seed the cache with an older state, so the next request takes the miss
	// path.
	seeded := testState(4, 0)
	if _, err := c.get(context.Background(), func() siteState { return seeded }, build); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var loads atomic.Int64
	var builtWith atomic.Uint64
	var readOutsideLock atomic.Bool
	load := func() siteState {
		n := loads.Add(1)
		// On the second call the lock must already be held: TryLock succeeding
		// means the state was read outside it.
		if n == 2 && c.mu.TryLock() {
			c.mu.Unlock()
			readOutsideLock.Store(true)
		}
		// First call (the fast path) reports 5, the call under the lock reports
		// 6: the published state moved on while this request was queued.
		if n == 1 {
			return testState(5, 0)
		}
		return testState(6, 0)
	}
	slowBuild := func(_ context.Context, st siteState) ([]byte, string, error) {
		builtWith.Store(st.key.content)
		return []byte("body"), "application/xml", nil
	}

	if _, err := c.get(context.Background(), load, slowBuild); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads = %d, want 2 (one for the fast path, one under the lock)", got)
	}
	if readOutsideLock.Load() {
		t.Fatal("the state was read outside the lock")
	}
	if got := builtWith.Load(); got != 6 {
		t.Fatalf("built from generation %d, want 6 (the state published under the lock)", got)
	}
}

// TestXMLCache_StoresRegardlessOfKeyOrder pins that keys are compared for
// equality only. An overlapping reload can publish 5 after 6 (#317); a request
// for 5 must build and keep its document, and the next request for 5 must be
// served from it. A "never displace a newer document" rule would rebuild on
// every request forever.
func TestXMLCache_StoresRegardlessOfKeyOrder(t *testing.T) {
	t.Parallel()

	var c xmlCache
	var calls []xmlKey
	build := builderOf(&calls)

	if _, err := c.get(context.Background(), func() siteState { return testState(6, 0) }, build); err != nil {
		t.Fatalf("get 6: %v", err)
	}
	doc5, err := c.get(context.Background(), func() siteState { return testState(5, 0) }, build)
	if err != nil {
		t.Fatalf("get 5: %v", err)
	}
	if string(doc5.body) != "body-5-0" {
		t.Fatalf("the request for 5 got %q", doc5.body)
	}
	if _, err := c.get(context.Background(), func() siteState { return testState(5, 0) }, build); err != nil {
		t.Fatalf("second get 5: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("builds = %d, want 2 (6 then 5, and the second request for 5 is cached)", len(calls))
	}
}

// TestXMLCache_FailedBuildIsRetried verifies a failing build leaves no document
// and the next request tries again. There is deliberately no "remember the
// failure" state: a generation whose build failed answers 500, as every version
// before this change did, and the next request for it retries.
func TestXMLCache_FailedBuildIsRetried(t *testing.T) {
	t.Parallel()

	var c xmlCache
	builds := 0
	build := func(context.Context, siteState) ([]byte, string, error) {
		builds++
		return nil, "", errors.New("encode failed")
	}
	st := testState(7, 0)
	for i := 0; i < 3; i++ {
		if _, err := c.get(context.Background(), func() siteState { return st }, build); err == nil {
			t.Fatal("want an error")
		}
	}
	if builds != 3 {
		t.Fatalf("builds = %d, want 3 (each request retries)", builds)
	}
	if doc := c.cur.Load(); doc != nil {
		t.Fatalf("a failing build cached a document: %q", doc.body)
	}
}

// TestXMLCache_BuildPanicReleasesTheLock verifies a panicking builder does not
// wedge the cache: sync.Mutex is released by the deferred Unlock during
// unwinding, so a later request can build again.
func TestXMLCache_BuildPanicReleasesTheLock(t *testing.T) {
	t.Parallel()

	var c xmlCache
	st := testState(1, 0)
	func() {
		defer func() { _ = recover() }()
		_, _ = c.get(context.Background(), func() siteState { return st }, func(context.Context, siteState) ([]byte, string, error) {
			panic("boom in build")
		})
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := c.get(context.Background(), func() siteState { return st }, builderOf(nil)); err != nil {
			t.Errorf("get after panic: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the mutex was not released by the panicking build")
	}
}

// TestETagMatches_ListMembers pins what a member of If-None-Match may be: an
// exact tag, optionally weak, and never a prefix or a substring of one. A
// trailing comma leaves an empty member, which must match nothing.
func TestETagMatches_ListMembers(t *testing.T) {
	t.Parallel()

	const etag = `"41ef8150ebb9145a"`
	for _, header := range []string{etag, `W/` + etag, `"other", ` + etag, `"other",` + etag} {
		if !etagMatches(header, etag) {
			t.Errorf("etagMatches(%q) = false, want a match", header)
		}
	}
	for _, header := range []string{`"41ef8150ebb9145`, `"41ef8150ebb9145a0"`, etag + `"x"`, `"x"` + etag, `"other",`, ``, `W/"41ef8150ebb9145`} {
		if etagMatches(header, etag) {
			t.Errorf("etagMatches(%q) = true, want no match", header)
		}
	}
}

// TestETagMatches_LongHeaderDoesNotAllocate checks that a client cannot make the
// server allocate a slice per comma in If-None-Match: a 100,000-comma header must
// stay under 64 KiB of total allocation.
func TestETagMatches_LongHeaderDoesNotAllocate(t *testing.T) {
	// No t.Parallel(): TotalAlloc is process-wide.
	header := strings.Repeat(`"x",`, 100_000) + `"abc"`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := etagMatches(header, `"abc"`)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if !got {
		t.Fatal("etagMatches did not find the last value of a long header")
	}
	if allocated > 64*1024 {
		t.Fatalf("etagMatches allocated %d bytes for a %d-byte header, want under 64 KiB", allocated, len(header))
	}
}
