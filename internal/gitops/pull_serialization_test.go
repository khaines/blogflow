package gitops

import (
	"context"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/khaines/blogflow/internal/config"
)

// The mutex in CloneOrPull is the only thing keeping two go-git operations off
// one worktree — a corrupted checkout is content loss. These tests use the OTel
// spans the puller already emits as the observation point: spans carry real
// start and end times, so "did two pulls overlap?" is answerable without adding
// production instrumentation, and a bypass that never reaches CloneOrPull is
// visible as a missing span.

// sleepOnCloneProcessor widens the window a "gitops.CloneOrPull" span covers, so
// overlap is deterministic rather than a race that a fast local fetch may hide.
// It only touches that span, so the child spans keep their real timing.
type sleepOnCloneProcessor struct{ delay time.Duration }

func (p sleepOnCloneProcessor) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	if p.delay > 0 && s.Name() == "gitops.CloneOrPull" {
		time.Sleep(p.delay)
	}
}

func (p sleepOnCloneProcessor) OnEnd(sdktrace.ReadOnlySpan) {}

func (p sleepOnCloneProcessor) Shutdown(context.Context) error { return nil }

func (p sleepOnCloneProcessor) ForceFlush(context.Context) error { return nil }

// setupSerializationTracer installs a tracer whose spans are captured in memory.
// It restores the previous global provider on cleanup: the provider is package
// state, so tests using it never run in parallel.
func setupSerializationTracer(t *testing.T, delay time.Duration) *tracetest.InMemoryExporter {
	t.Helper()

	previous := otel.GetTracerProvider()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exp),
		sdktrace.WithSpanProcessor(sleepOnCloneProcessor{delay: delay}),
	)
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	})

	return exp
}

// spansNamed returns the recorded spans with the given name, ordered by start.
func spansNamed(exp *tracetest.InMemoryExporter, name string) []tracetest.SpanStub {
	var out []tracetest.SpanStub
	for _, s := range exp.GetSpans() {
		if s.Name == name {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartTime.Before(out[j].StartTime) })

	return out
}

// assertNoOverlap fails when any two of the spans ran at the same time.
func assertNoOverlap(t *testing.T, spans []tracetest.SpanStub, what string) {
	t.Helper()

	for i := 1; i < len(spans); i++ {
		if spans[i].StartTime.Before(spans[i-1].EndTime) {
			t.Fatalf("%s spans overlap: #%d [%s, %s] and #%d [%s, %s]",
				what,
				i-1, spans[i-1].StartTime.Format(time.RFC3339Nano), spans[i-1].EndTime.Format(time.RFC3339Nano),
				i, spans[i].StartTime.Format(time.RFC3339Nano), spans[i].EndTime.Format(time.RFC3339Nano),
			)
		}
	}
}

// serializationRemote builds the fixture's repository: a shared tree plus two
// committed reserved-path entries the swap must leave alone.
func serializationFiles() (files, foreign map[string]string) {
	foreign = map[string]string{
		recloneHoldPrefix + "committed/keep.txt":    "committed hold content\n",
		recloneStagingPrefix + "committed/keep.txt": "committed staging content\n",
	}
	files = map[string]string{
		"README.md":      "# readme\n",
		"posts/hello.md": "# hello\n",
	}
	for name, content := range foreign {
		files[name] = content
	}

	return files, foreign
}

// TestPuller_SerializesConcurrentPullsAgainstOneContentDir is the carry-forward
// acceptance criterion: webhook-style and poll-style pulls against one content
// directory are serialized, one of them repairs a checkout through the re-clone
// path, and the crash-harness invariants still hold afterwards.
func TestPuller_SerializesConcurrentPullsAgainstOneContentDir(t *testing.T) {
	const callers = 4
	const spanWindow = 60 * time.Millisecond

	exp := setupSerializationTracer(t, spanWindow)

	files, foreign := serializationFiles()
	remote := newBareRepoFromFiles(t, files)
	dest := filepath.Join(t.TempDir(), "content")

	logger := slog.New(slog.NewTextHandler(newSafeBuffer(), nil))
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("NewPuller: %v", err)
	}
	if _, err := p.CloneOrPull(context.Background(), remote, "master", dest); err != nil {
		t.Fatalf("bootstrap clone: %v", err)
	}
	oldSig := servedSignature(t, dest)

	// Seed the re-clone path: the checkout loses its remote configuration, which
	// only a fresh clone repairs, and the remote has moved on meanwhile.
	addCommitToBareRepo(t, remote, "bbb-new-only.md", "new only\n")
	probe := filepath.Join(t.TempDir(), "probe")
	if _, err := p.CloneOrPull(context.Background(), remote, "master", probe); err != nil {
		t.Fatalf("probe clone: %v", err)
	}
	newSig := servedSignature(t, probe)
	dropRemoteConfig(t, dest)

	exp.Reset()

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = p.CloneOrPull(context.Background(), remote, "master", dest)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: CloneOrPull = %v, want nil (serialized pulls must all succeed)", i, err)
		}
	}

	top := spansNamed(exp, "gitops.CloneOrPull")
	if len(top) != callers {
		t.Fatalf("gitops.CloneOrPull spans = %d, want %d (one per call, i.e. no call bypassed the serialiser)", len(top), callers)
	}
	assertNoOverlap(t, top, "gitops.CloneOrPull")

	// The child spans nest (a re-clone contains a clone), so each family is
	// checked separately: siblings must never overlap, whatever contains them.
	clones := spansNamed(exp, "gitops.clone")
	pulls := spansNamed(exp, "gitops.pull")
	reclones := spansNamed(exp, "gitops.reclone")
	if len(reclones) < 1 {
		t.Fatal("no gitops.reclone span: the seeded repair did not take the re-clone path")
	}
	if total := len(clones) + len(pulls) + len(reclones); total < callers {
		t.Fatalf("child gitops spans = %d, want at least %d", total, callers)
	}
	assertNoOverlap(t, clones, "gitops.clone")
	assertNoOverlap(t, pulls, "gitops.pull")
	assertNoOverlap(t, reclones, "gitops.reclone")

	f := &harnessFixture{foreign: foreign, oldSig: oldSig, newSig: newSig}
	f.assertExactTree(t, dest, "after concurrent pulls")
	f.assertForeignIntact(t, dest, "after concurrent pulls")
	f.assertNoEngineScaffolding(t, dest, "after concurrent pulls")
}

// TestWebhookWorker_CoexistsWithDirectPull puts the webhook worker and a second
// caller of the same Puller on one content directory at the same time. They share one
// Puller, so the serialiser covers both; a second Puller on the same dest would
// overlap and this test fails.
func TestWebhookWorker_CoexistsWithDirectPull(t *testing.T) {
	const spanWindow = 60 * time.Millisecond

	exp := setupSerializationTracer(t, spanWindow)

	files, _ := serializationFiles()
	remote := newBareRepoFromFiles(t, files)
	dest := filepath.Join(t.TempDir(), "content")

	logs := newSafeBuffer()
	logger := slog.New(slog.NewTextHandler(logs, nil))
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("NewPuller: %v", err)
	}
	if _, err := p.CloneOrPull(context.Background(), remote, "master", dest); err != nil {
		t.Fatalf("bootstrap clone: %v", err)
	}

	// Bootstrap hands the same *Puller to every path, and that is the only
	// reason the worker and a second caller cannot overlap.
	shared := p
	directPuller := p

	reloads := &reloadRecorder{}
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, BranchFilter: "main",
	}, reloads.reload, logger, fixedIP("192.0.2.110"))
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}
	ws.SetPuller(shared, remote, "master", dest)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if startErr := ws.Start(ctx); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	t.Cleanup(func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), pullWaitTimeout)
		defer stopCancel()
		_ = ws.Stop(stopCtx)
	})

	exp.Reset()

	var wg sync.WaitGroup
	var directErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		// A second caller of the same Puller, on the same destination.
		_, directErr = directPuller.CloneOrPull(context.Background(), remote, "master", dest)
	}()
	go func() {
		defer wg.Done()
		ws.enqueuePull()
	}()
	wg.Wait()

	if directErr != nil {
		t.Fatalf("direct pull = %v, want nil", directErr)
	}
	waitForSyncRuns(t, logs, 1)

	top := spansNamed(exp, "gitops.CloneOrPull")
	if len(top) != 2 {
		t.Fatalf("gitops.CloneOrPull spans = %d, want 2 (worker plus direct pull)", len(top))
	}
	assertNoOverlap(t, top, "gitops.CloneOrPull")
	if got := reloads.count(); got > 1 {
		t.Fatalf("reloads = %d, want at most 1", got)
	}
}
