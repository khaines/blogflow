package gitops

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// workerSecret is a test-only HMAC secret (the constructor requires >= 32 bytes).
const workerSecret = "test-secret-min-32-bytes-long!!!!" //nolint:gosec // G101: test-only value, not a credential

// pullWaitTimeout bounds how long a test waits for the worker. It is a ceiling
// that fails the test rather than a measurement: no assertion depends on the
// wall clock.
const pullWaitTimeout = 5 * time.Second

// safeGap is a gap short enough to keep the suite quick and long enough that the
// measured spacing is unambiguous.
const safeGap = 50 * time.Millisecond

// safeBuffer is a concurrency-safe log sink: the worker goroutine, the handler
// goroutines and the test all touch it.
type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func newSafeBuffer() *safeBuffer { return &safeBuffer{} }

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.String()
}

// pullEvent is one observation of a pull by the fake puller.
type pullEvent struct {
	start time.Time
	end   time.Time
}

// fakeWorkerPuller is the worker's git puller. It records what the worker did
// with it and can be gated so a test can hold a pull open without sleeping.
type fakeWorkerPuller struct {
	mu       sync.Mutex
	events   []pullEvent
	deadline time.Time
	hasDL    bool
	ctxErr   error
	changed  bool
	err      error
	repos    []string
	branches []string
	dests    []string

	inFlight    atomic.Int32
	maxInFlight atomic.Int32

	// gate holds the pull open until it is closed. entered receives one value
	// per pull start so a test can wait for "in flight" without sleeping.
	gate    chan struct{}
	entered chan struct{}
	// finished receives one value per completed pull.
	finished chan struct{}
	// onCall runs just before the pull returns (after the gate), so a test can
	// mutate the world mid-call — for example cancel the parent context.
	onCall func()
	// panicWith makes the pull panic instead of returning, which is how the
	// runOnce recovery is exercised.
	panicWith any
	// blockOnCtx makes the pull ignore the gate and block until its context ends.
	blockOnCtx bool
	// ignoreCtx makes the pull block on the gate even after its context ends.
	ignoreCtx bool
}

func newFakeWorkerPuller() *fakeWorkerPuller {
	return &fakeWorkerPuller{
		entered:  make(chan struct{}, 64),
		finished: make(chan struct{}, 64),
	}
}

func (f *fakeWorkerPuller) CloneOrPull(ctx context.Context, repoURL, branch, destPath string) (bool, error) {
	start := time.Now()

	cur := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		max := f.maxInFlight.Load()
		if cur <= max || f.maxInFlight.CompareAndSwap(max, cur) {
			break
		}
	}

	f.mu.Lock()
	f.repos = append(f.repos, repoURL)
	f.branches = append(f.branches, branch)
	f.dests = append(f.dests, destPath)
	if dl, ok := ctx.Deadline(); ok {
		f.deadline = dl
		f.hasDL = true
	}
	f.mu.Unlock()

	f.entered <- struct{}{}

	defer func() {
		f.mu.Lock()
		f.events = append(f.events, pullEvent{start: start, end: time.Now()})
		f.mu.Unlock()
		f.finished <- struct{}{}
	}()

	if f.blockOnCtx {
		<-ctx.Done()
		f.mu.Lock()
		f.ctxErr = ctx.Err()
		f.mu.Unlock()

		return false, ctx.Err()
	}

	if f.gate != nil {
		if f.ignoreCtx {
			<-f.gate
		} else {
			select {
			case <-f.gate:
			case <-ctx.Done():
				f.mu.Lock()
				f.ctxErr = ctx.Err()
				f.mu.Unlock()

				return false, ctx.Err()
			}
		}
	}

	if f.onCall != nil {
		f.onCall()
	}

	// Mirror the real contract: a pull whose context is done returns the context
	// error, not a "nothing changed" answer.
	if ctxErr := ctx.Err(); ctxErr != nil {
		f.mu.Lock()
		f.ctxErr = ctxErr
		f.mu.Unlock()

		return false, ctxErr
	}

	f.mu.Lock()
	panicWith, changed, err := f.panicWith, f.changed, f.err
	f.mu.Unlock()

	if panicWith != nil {
		panic(panicWith)
	}

	return changed, err
}

func (f *fakeWorkerPuller) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.events)
}

func (f *fakeWorkerPuller) started() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]time.Time, 0, len(f.events))
	for _, e := range f.events {
		out = append(out, e.start)
	}

	return out
}

func (f *fakeWorkerPuller) setPanic(v any) {
	f.mu.Lock()
	f.panicWith = v
	f.mu.Unlock()
}

func (f *fakeWorkerPuller) setResult(changed bool, err error) {
	f.mu.Lock()
	f.changed = changed
	f.err = err
	f.mu.Unlock()
}

// reloadRecorder counts reloader invocations and can fail on demand.
type reloadRecorder struct {
	mu    sync.Mutex
	calls int
	err   error
	onRun func()
}

func (r *reloadRecorder) reload() error {
	r.mu.Lock()
	r.calls++
	err := r.err
	hook := r.onRun
	r.mu.Unlock()

	if hook != nil {
		hook()
	}

	return err
}

func (r *reloadRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.calls
}

func (r *reloadRecorder) setErr(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

// workerHarness wires a WebhookStrategy with a puller and a reload recorder.
type workerHarness struct {
	ws      *WebhookStrategy
	puller  *fakeWorkerPuller
	reloads *reloadRecorder
	logs    *safeBuffer
}

func newWorkerHarness(t *testing.T, opts ...func(*fakeWorkerPuller)) *workerHarness {
	t.Helper()

	h := &workerHarness{
		puller:  newFakeWorkerPuller(),
		reloads: &reloadRecorder{},
		logs:    newSafeBuffer(),
	}
	for _, opt := range opts {
		opt(h.puller)
	}

	logger := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path:         "/hooks/git",
		Secret:       workerSecret,
		BranchFilter: "main",
	}, h.reloads.reload, logger, fixedIP("192.0.2.10"))
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}
	ws.SetPuller(h.puller, "https://example.com/repo.git", "main", t.TempDir())
	h.ws = ws

	return h
}

// start runs the strategy with a cancelable context and stops it on cleanup.
func (h *workerHarness) start(t *testing.T) context.CancelFunc {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	if err := h.ws.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), pullWaitTimeout)
		defer stopCancel()
		_ = h.ws.Stop(stopCtx)
	})

	return cancel
}

// deliver serves one correctly signed delivery and returns its status code.
func (h *workerHarness) deliver(t *testing.T, ip string) int {
	t.Helper()

	payload, err := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-"+ip)
	req.RemoteAddr = ip + ":1234"

	rec := httptest.NewRecorder()
	h.ws.Handler().ServeHTTP(rec, req)

	return rec.Code
}

func signWorkerPayload(payload []byte) string {
	mac := hmac.New(sha256.New, []byte(workerSecret))
	mac.Write(payload)

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// waitEntered blocks until a pull has started.
func (h *workerHarness) waitEntered(t *testing.T) {
	t.Helper()

	select {
	case <-h.puller.entered:
	case <-time.After(pullWaitTimeout):
		t.Fatal("timed out waiting for a pull to start")
	}
}

// waitFinished blocks until n more pulls have completed.
func (h *workerHarness) waitFinished(t *testing.T, n int) {
	t.Helper()

	for range n {
		select {
		case <-h.puller.finished:
		case <-time.After(pullWaitTimeout):
			t.Fatalf("timed out waiting for pull completion (have %d, want %d)", h.puller.callCount(), n)
		}
	}
}

// waitForSyncRuns waits until the worker has completed n runs. Every run emits
// exactly one line carrying outcome=; the gap-deferral Debug line does not.
func waitForSyncRuns(t *testing.T, buf *safeBuffer, n int) {
	t.Helper()

	deadline := time.Now().Add(pullWaitTimeout)
	for time.Now().Before(deadline) {
		if strings.Count(buf.String(), "outcome=") >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %d webhook sync runs; log:\n%s", n, buf.String())
}

// waitForLogSubstring waits until the buffer contains sub. Use it for runs that
// deliberately emit no outcome label (a shutdown cancellation).
func waitForLogSubstring(t *testing.T, buf *safeBuffer, sub string) {
	t.Helper()

	deadline := time.Now().Add(pullWaitTimeout)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), sub) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %q in the log:\n%s", sub, buf.String())
}

func setWebhookGap(t *testing.T, d time.Duration) {
	t.Helper()

	orig := webhookMinPullGap
	webhookMinPullGap = d
	t.Cleanup(func() { webhookMinPullGap = orig })
}

func setWebhookTimeout(t *testing.T, d time.Duration) {
	t.Helper()

	orig := webhookPullTimeout
	webhookPullTimeout = d
	t.Cleanup(func() { webhookPullTimeout = orig })
}

// TestWebhookWorker_HandlerEnqueuesOnly pins I1 and I6: with a puller wired the
// handler answers 200 without doing any work, and the pull happens elsewhere.
func TestWebhookWorker_HandlerEnqueuesOnly(t *testing.T) {
	gate := make(chan struct{})
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.gate = gate })
	h.start(t)

	if code := h.deliver(t, "192.0.2.20"); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}

	// The delivery returned before the pull could finish: the gate is still shut.
	h.waitEntered(t)
	if h.reloads.count() != 0 {
		t.Fatalf("reloads = %d while the pull was still in flight, want 0", h.reloads.count())
	}

	close(gate)
	h.waitFinished(t, 1)

	if got := h.puller.callCount(); got != 1 {
		t.Fatalf("pulls = %d, want 1", got)
	}
	if !strings.Contains(h.logs.String(), "webhook delivery accepted") {
		t.Errorf("expected a 'webhook delivery accepted' log line, got:\n%s", h.logs.String())
	}
}

// TestWebhookWorker_NoPullerRescansInline pins the arm the panel required to stay
// byte-for-byte: without a puller a delivery reloads synchronously.
func TestWebhookWorker_NoPullerRescansInline(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(newSafeBuffer(), nil))
	reloads := &reloadRecorder{}
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, BranchFilter: "main",
	}, reloads.reload, logger, fixedIP("192.0.2.10"))
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}

	payload, _ := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
	req.Header.Set("X-GitHub-Event", "push")
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if reloads.count() != 1 {
		t.Fatalf("reloads = %d, want 1 (no puller means a synchronous rescan)", reloads.count())
	}
}

// TestWebhookWorker_PullsBeforeRescan pins F06: the pull happens before the
// rescan, and the rescan observes what the pull produced.
func TestWebhookWorker_PullsBeforeRescan(t *testing.T) {
	setWebhookGap(t, 0)

	dest := t.TempDir()
	var mu sync.Mutex
	var order []string
	seenPosts := -1

	logs := newSafeBuffer()
	logger := slog.New(slog.NewTextHandler(logs, nil))
	puller := newFakeWorkerPuller()
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, BranchFilter: "main",
	}, func() error {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, "rescan")
		entries, _ := os.ReadDir(filepath.Join(dest, "posts"))
		seenPosts = len(entries)

		return nil
	}, logger, fixedIP("192.0.2.10"))
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}

	// The pull is what creates the content the rescan then finds.
	ws.puller = puller
	ws.repoURL = "https://example.com/repo.git"
	ws.branch = "main"
	ws.destPath = dest

	puller.changed = false
	ws.puller = pullExecutorFunc(func(context.Context, string, string, string) (bool, error) {
		mu.Lock()
		order = append(order, "pull")
		mu.Unlock()
		if mkErr := os.MkdirAll(filepath.Join(dest, "posts"), 0o750); mkErr != nil {
			return false, mkErr
		}
		if wErr := os.WriteFile(filepath.Join(dest, "posts", "hello.md"), []byte("# hello\n"), 0o600); wErr != nil {
			return false, wErr
		}

		return true, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ws.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ws.enqueuePull()
	waitForSyncRuns(t, logs, 1)
	cancel()

	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(order) != "[pull rescan]" {
		t.Fatalf("order = %v, want [pull rescan]", order)
	}
	if seenPosts != 1 {
		t.Fatalf("rescan saw %d posts, want 1 (it must read what the pull wrote)", seenPosts)
	}
}

// pullExecutorFunc adapts a function to PullExecutor.
type pullExecutorFunc func(ctx context.Context, repoURL, branch, destPath string) (changed bool, err error)

func (f pullExecutorFunc) CloneOrPull(ctx context.Context, repoURL, branch, destPath string) (bool, error) {
	return f(ctx, repoURL, branch, destPath)
}

// TestWebhookWorker_UnchangedSkipsRescan pins I4's unchanged arm.
func TestWebhookWorker_UnchangedSkipsRescan(t *testing.T) {
	setWebhookGap(t, 0)
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = false })
	h.start(t)

	h.deliver(t, "192.0.2.21")
	waitForSyncRuns(t, h.logs, 1)

	if got := h.reloads.count(); got != 0 {
		t.Fatalf("reloads = %d for an unchanged pull, want 0", got)
	}
	if !strings.Contains(h.logs.String(), "already up to date") {
		t.Errorf("expected an 'already up to date' log line, got:\n%s", h.logs.String())
	}
	if want := 1.0; testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomeUnchanged)) < want {
		t.Errorf("unchanged outcome was not counted")
	}
}

// TestWebhookWorker_ReloadPending pins I4's reloadPending arm: a rescan that
// failed is retried on the next run even when the pull finds nothing new.
func TestWebhookWorker_ReloadPending(t *testing.T) {
	setWebhookGap(t, 0)
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = true })
	h.start(t)

	h.reloads.setErr(errors.New("rescan boom"))
	h.deliver(t, "192.0.2.22")
	waitForSyncRuns(t, h.logs, 1)

	if got := h.reloads.count(); got != 1 {
		t.Fatalf("reloads = %d, want 1", got)
	}

	// The next pull finds nothing new, but the previous rescan never published.
	h.reloads.setErr(nil)
	h.puller.setResult(false, nil)
	h.deliver(t, "192.0.2.23")
	waitForSyncRuns(t, h.logs, 2)

	if got := h.reloads.count(); got != 2 {
		t.Fatalf("reloads = %d after an unchanged pull with a pending reload, want 2", got)
	}

	// With nothing pending, an unchanged pull no longer reloads.
	h.deliver(t, "192.0.2.24")
	waitForSyncRuns(t, h.logs, 3)

	if got := h.reloads.count(); got != 2 {
		t.Fatalf("reloads = %d, want 2 (a successful rescan clears the pending flag)", got)
	}
}

// TestWebhookWorker_PullErrorSkipsRescan pins the F01 residual: a failed pull
// publishes nothing, and the log level follows whether a checkout survives.
func TestWebhookWorker_PullErrorSkipsRescan(t *testing.T) {
	t.Run("checkout present is a Warn", func(t *testing.T) {
		setWebhookGap(t, 0)
		h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.err = errors.New("remote unreachable") })
		// destPath is a fresh temp dir: create its .git so the checkout counts.
		if err := os.MkdirAll(filepath.Join(h.ws.destPath, ".git"), 0o750); err != nil {
			t.Fatalf("mkdir .git: %v", err)
		}
		h.start(t)

		h.deliver(t, "192.0.2.25")
		waitForSyncRuns(t, h.logs, 1)

		if got := h.reloads.count(); got != 0 {
			t.Fatalf("reloads = %d after a failed pull, want 0", got)
		}
		out := h.logs.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "still serving the current content") {
			t.Errorf("expected a WARN about still serving, got:\n%s", out)
		}
		if !strings.Contains(out, "checkout_present=true") {
			t.Errorf("expected checkout_present=true, got:\n%s", out)
		}

		// A pull can fail after its hard reset already moved the tree: the next
		// unchanged run must republish (R3-F02).
		h.puller.setResult(false, nil)
		heartbeat(t, h)
		waitForSyncRuns(t, h.logs, 2)
		if got := h.reloads.count(); got != 1 {
			t.Fatalf("reloads = %d after a failed pull and an unchanged run, want 1", got)
		}
	})

	t.Run("no checkout is an Error", func(t *testing.T) {
		setWebhookGap(t, 0)
		h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.err = errors.New("remote unreachable") })
		h.start(t)

		h.deliver(t, "192.0.2.26")
		waitForSyncRuns(t, h.logs, 1)

		out := h.logs.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Errorf("expected an ERROR when no checkout survives, got:\n%s", out)
		}
		if !strings.Contains(out, "checkout_present=false") {
			t.Errorf("expected checkout_present=false, got:\n%s", out)
		}

		h.puller.setResult(false, nil)
		heartbeat(t, h)
		waitForSyncRuns(t, h.logs, 2)
		if got := h.reloads.count(); got != 1 {
			t.Fatalf("reloads = %d after a failed pull and an unchanged run, want 1", got)
		}
	})
}

// TestWebhookWorker_RealPullerFailureKeepsSite is the F02 fix: the real puller,
// with the origin removed, must not empty the site and must not trigger a rescan.
func TestWebhookWorker_RealPullerFailureKeepsSite(t *testing.T) {
	for _, tc := range []struct {
		name            string
		checkoutPresent bool
	}{
		{name: "checkout present", checkoutPresent: true},
		{name: "checkout absent", checkoutPresent: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWebhookGap(t, 0)

			bare := newBareRepoFromFiles(t, map[string]string{"posts/hello.md": "# hello\n"})
			dest := t.TempDir()
			logs := newSafeBuffer()
			logger := slog.New(slog.NewTextHandler(logs, nil))

			p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
			if err != nil {
				t.Fatalf("NewPuller: %v", err)
			}
			if tc.checkoutPresent {
				if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
					t.Fatalf("bootstrap clone: %v", err)
				}
			}

			postsBefore := countPosts(t, dest)
			if tc.checkoutPresent && postsBefore != 1 {
				t.Fatalf("setup: posts = %d, want 1", postsBefore)
			}

			reloads := &reloadRecorder{}
			reloads.onRun = func() {}
			ws, wsErr := NewWebhookStrategy(config.WebhookConfig{
				Path: "/hooks/git", Secret: workerSecret, BranchFilter: "main",
			}, reloads.reload, logger, fixedIP("192.0.2.27"))
			if wsErr != nil {
				t.Fatalf("NewWebhookStrategy: %v", wsErr)
			}
			ws.SetPuller(p, bare, "master", dest)

			// Take the origin away: the fetch fails, and so would a re-clone.
			if err := os.Rename(bare, bare+".gone"); err != nil {
				t.Fatalf("rename origin: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if startErr := ws.Start(ctx); startErr != nil {
				t.Fatalf("Start: %v", startErr)
			}
			ws.enqueuePull()
			waitForSyncRuns(t, logs, 1)
			cancel()

			if got := reloads.count(); got != 0 {
				t.Errorf("reloads = %d after a real failed pull, want 0", got)
			}
			if got := countPosts(t, dest); got != postsBefore {
				t.Errorf("posts after a failed pull = %d, want %d", got, postsBefore)
			}
		})
	}
}

func countPosts(t *testing.T, dest string) int {
	t.Helper()

	entries, err := os.ReadDir(filepath.Join(dest, "posts"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatalf("read posts: %v", err)
	}

	return len(entries)
}

// TestWebhookWorker_CoalescesConcurrentDeliveries is the carry-forward
// "coalesce, don't queue" AC: deliveries that arrive during a pull fold into one
// more pull, and every delivery is answered while the first is still running.
func TestWebhookWorker_CoalescesConcurrentDeliveries(t *testing.T) {
	setWebhookGap(t, 0)

	gate := make(chan struct{})
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.gate = gate })
	h.start(t)

	if code := h.deliver(t, "192.0.2.30"); code != http.StatusOK {
		t.Fatalf("first delivery status = %d, want 200", code)
	}
	h.waitEntered(t) // the first pull is now in flight and blocked

	// Nine more deliveries while the pull is held open. Each must complete
	// without waiting for the pull.
	done := make(chan struct{}, 9)
	for i := range 9 {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			if code := h.deliver(t, fmt.Sprintf("192.0.2.%d", 40+i)); code != http.StatusOK {
				t.Errorf("concurrent delivery status = %d, want 200", code)
			}
		}(i)
	}
	for range 9 {
		select {
		case <-done:
		case <-time.After(pullWaitTimeout):
			t.Fatal("a delivery blocked on the in-flight pull (the handler must not wait for it)")
		}
	}

	close(gate)
	h.waitFinished(t, 2)

	// Give the worker a moment to prove it does not run a third pull: the
	// cap-1 channel held every trigger that arrived during the run.
	time.Sleep(safeGap)

	if got := h.puller.callCount(); got != 2 {
		t.Fatalf("pulls = %d, want 2 (the in-flight one plus exactly one coalesced)", got)
	}
	if got := h.puller.maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent pulls = %d, want 1", got)
	}
	if got := h.reloads.count(); got != 0 {
		t.Fatalf("reloads = %d for unchanged pulls, want 0", got)
	}
}

// TestWebhookWorker_TriggerDuringPullIsPulledAfter pins I3: the trigger is taken
// off the channel before the pull, so a delivery accepted mid-pull is followed by
// a pull that starts after the one in flight.
func TestWebhookWorker_TriggerDuringPullIsPulledAfter(t *testing.T) {
	setWebhookGap(t, 0)

	gate := make(chan struct{})
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.gate = gate })
	h.start(t)

	h.deliver(t, "192.0.2.60")
	h.waitEntered(t)
	h.deliver(t, "192.0.2.61") // accepted while the first pull is in flight

	close(gate)
	h.waitFinished(t, 2)

	starts := h.puller.started()
	if len(starts) != 2 {
		t.Fatalf("pull starts = %d, want 2", len(starts))
	}
	if !starts[1].After(starts[0]) {
		t.Fatalf("second pull started at %v, not after the first at %v", starts[1], starts[0])
	}
}

// TestWebhookWorker_GapBetweenPullStarts pins I7.
func TestWebhookWorker_GapBetweenPullStarts(t *testing.T) {
	setWebhookGap(t, safeGap)
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = true })
	h.start(t)

	for i := range 4 {
		if code := h.deliver(t, fmt.Sprintf("192.0.2.%d", 70+i)); code != http.StatusOK {
			t.Fatalf("delivery status = %d, want 200", code)
		}
		waitForSyncRuns(t, h.logs, i+1)
	}

	starts := h.puller.started()
	if len(starts) < 2 {
		t.Fatalf("pull starts = %d, want at least 2 for the gap to be observable", len(starts))
	}
	// The worker guarantees the gap between its own stamps; the fake stamps a few
	// microseconds later, so allow a small margin rather than micro-flaking.
	const tolerance = 5 * time.Millisecond
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap < safeGap-tolerance {
			t.Fatalf("pull starts %d and %d are %s apart, want >= %s (tolerance %s)", i-1, i, gap, safeGap, tolerance)
		}
	}
}

// TestWebhook_ReplayedBodyWithRotatedDeliveryIDsAndIPsIsBounded pins the F13
// ruling: one captured signed body replayed with a fresh delivery ID and IP each
// time still cannot drive more than one pull per webhookMinPullGap.
func TestWebhook_ReplayedBodyWithRotatedDeliveryIDsAndIPsIsBounded(t *testing.T) {
	const gap = 200 * time.Millisecond
	setWebhookGap(t, gap)

	h := newWorkerHarness(t)
	h.start(t)

	const replays = 5
	begin := time.Now()
	for i := range replays {
		// A new delivery ID and a new source IP each time: nothing in the handler
		// distinguishes a replay from a real push.
		payload, _ := json.Marshal(map[string]string{"ref": "refs/heads/main"})
		req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
		req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("replay-%d", i))
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:5555", i+1)

		rec := httptest.NewRecorder()
		h.ws.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("replay %d status = %d, want 200", i, rec.Code)
		}
	}
	elapsed := time.Since(begin)

	// Let the last deferred pull run.
	time.Sleep(gap)
	h.ws.mu.Lock()
	cancel := h.ws.cancel
	h.ws.mu.Unlock()
	cancel()
	<-h.ws.done

	starts := h.puller.started()
	// The bound: a pull per gap, plus the one that may start immediately.
	limit := int(elapsed/gap) + 2
	if len(starts) > limit {
		t.Fatalf("%d pull starts for %d replays over %s with a %s gap, want at most %d", len(starts), replays, elapsed, gap, limit)
	}
	if len(starts) == 0 {
		t.Fatal("no pull ran at all: the gap must defer, not drop")
	}
	// The fake stamps a little after the worker's own stamp, so allow a small margin.
	const tolerance = 5 * time.Millisecond
	for i := 1; i < len(starts); i++ {
		if d := starts[i].Sub(starts[i-1]); d < gap-tolerance {
			t.Fatalf("pull starts %d and %d are %s apart, want >= %s (tolerance %s)", i-1, i, d, gap, tolerance)
		}
	}
}

// TestWebhook_VerifiedBudget429EnqueuesNothing pins I6's budget arm.
func TestWebhook_VerifiedBudget429EnqueuesNothing(t *testing.T) {
	setWebhookGap(t, 0)

	puller := newFakeWorkerPuller()
	reloads := &reloadRecorder{}
	logger := slog.New(slog.NewTextHandler(newSafeBuffer(), nil))
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, BranchFilter: "main", RateLimit: 1,
	}, reloads.reload, logger, fixedIP("192.0.2.80"))
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}
	ws.SetPuller(puller, "https://example.com/repo.git", "main", t.TempDir())

	payload, _ := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	serve := func() int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
		req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
		req.Header.Set("X-GitHub-Event", "push")
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		return rec.Code
	}

	// No worker is running, so the cap-1 trigger channel is the visible state of
	// "did this delivery enqueue a pull?". Drain the accepted delivery's trigger
	// first, exactly as the worker would, so the 429 is the only thing that can
	// put one back.
	serve()
	if got := len(ws.trigger); got != 1 {
		t.Fatalf("queued triggers after an accepted delivery = %d, want 1", got)
	}
	<-ws.trigger

	if code := serve(); code != http.StatusTooManyRequests {
		t.Fatalf("second delivery status = %d, want 429", code)
	}
	if got := len(ws.trigger); got != 0 {
		t.Fatalf("queued triggers after a 429 = %d, want 0 (a rejected delivery must not enqueue a pull)", got)
	}
	if got := puller.callCount(); got != 0 {
		t.Fatalf("pulls = %d, want 0", got)
	}
	if got := reloads.count(); got != 0 {
		t.Fatalf("reloads = %d, want 0", got)
	}
}

// TestWebhookWorker_PullBudget pins F14: the pull carries a deadline derived from
// webhookPullTimeout, and a pull that outlives it is reported as pull_failed.
func TestWebhookWorker_PullBudget(t *testing.T) {
	t.Run("deadline is the budget", func(t *testing.T) {
		setWebhookGap(t, 0)
		budget := 750 * time.Millisecond
		setWebhookTimeout(t, budget)

		h := newWorkerHarness(t)
		h.start(t)

		h.deliver(t, "192.0.2.90")
		h.waitFinished(t, 1)

		h.puller.mu.Lock()
		defer h.puller.mu.Unlock()
		if !h.puller.hasDL {
			t.Fatal("the pull context carried no deadline")
		}
		if remaining := time.Until(h.puller.deadline); remaining > budget || remaining < budget/2 {
			t.Fatalf("deadline is %s away, want about %s", remaining, budget)
		}
	})

	t.Run("an over-budget pull fails without hanging", func(t *testing.T) {
		setWebhookGap(t, 0)
		setWebhookTimeout(t, 60*time.Millisecond)

		h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.blockOnCtx = true })
		h.start(t)

		h.deliver(t, "192.0.2.91")
		h.waitFinished(t, 1)

		h.puller.mu.Lock()
		ctxErr := h.puller.ctxErr
		h.puller.mu.Unlock()
		if !errors.Is(ctxErr, context.DeadlineExceeded) {
			t.Fatalf("pull ctx error = %v, want DeadlineExceeded", ctxErr)
		}
		if got := h.reloads.count(); got != 0 {
			t.Fatalf("reloads = %d after an abandoned pull, want 0", got)
		}
	})
}

// TestWebhookWorker_CancelStopsRun pins I5's cancellation arm with the real
// budget, not a shortened one.
func TestWebhookWorker_CancelStopsRun(t *testing.T) {
	setWebhookGap(t, 0)

	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.blockOnCtx = true })
	cancel := h.start(t)

	h.deliver(t, "192.0.2.92")
	h.waitEntered(t)

	cancel()

	select {
	case <-h.ws.done:
	case <-time.After(pullWaitTimeout):
		t.Fatal("the worker did not stop after its context was cancelled")
	}

	h.puller.mu.Lock()
	ctxErr := h.puller.ctxErr
	h.puller.mu.Unlock()
	if !errors.Is(ctxErr, context.Canceled) {
		t.Fatalf("pull ctx error = %v, want Canceled", ctxErr)
	}
	if got := h.reloads.count(); got != 0 {
		t.Fatalf("reloads = %d after cancellation, want 0", got)
	}
}

// TestWebhookWorker_StopHonoursItsContext pins I5's stop budget.
func TestWebhookWorker_StopHonoursItsContext(t *testing.T) {
	setWebhookGap(t, 0)

	gate := make(chan struct{})
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.gate = gate; p.ignoreCtx = true })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.ws.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		// Unblock the pull so its goroutine can finish after the test.
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	h.deliver(t, "192.0.2.93")
	h.waitEntered(t)

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stopCancel()

	err := h.ws.Stop(stopCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop error = %v, want DeadlineExceeded", err)
	}
	if !strings.Contains(h.logs.String(), "webhook_pull_abandoned") {
		t.Errorf("expected action=webhook_pull_abandoned, got:\n%s", h.logs.String())
	}
}

// TestWebhookWorker_StopArmReturnsImmediately covers the two arms where Stop must
// not wait: Start never ran, and Start ran without a puller.
func TestWebhookWorker_StopArmReturnsImmediately(t *testing.T) {
	t.Run("never started", func(t *testing.T) {
		h := newWorkerHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), pullWaitTimeout)
		defer cancel()

		if err := h.ws.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})

	t.Run("started without a puller", func(t *testing.T) {
		logger := slog.New(slog.NewTextHandler(newSafeBuffer(), nil))
		ws, err := NewWebhookStrategy(config.WebhookConfig{
			Path: "/hooks/git", Secret: workerSecret,
		}, func() error { return nil }, logger, fixedIP("192.0.2.94"))
		if err != nil {
			t.Fatalf("NewWebhookStrategy: %v", err)
		}
		if err := ws.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), pullWaitTimeout)
		defer cancel()
		if err := ws.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// TestObserveWebhookPull_Outcomes pins the metric contract for every outcome.
func TestObserveWebhookPull_Outcomes(t *testing.T) {
	setWebhookGap(t, 0)

	before := map[string]float64{}
	for _, outcome := range syncOutcomes {
		before[outcome] = testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, outcome))
	}

	// changed
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = true })
	h.start(t)
	h.deliver(t, "192.0.2.100")
	waitForSyncRuns(t, h.logs, 1)

	// unchanged is covered by a second, unchanged run on a fresh harness.
	h2 := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = false })
	h2.start(t)
	h2.deliver(t, "192.0.2.101")
	waitForSyncRuns(t, h2.logs, 1)

	// pull_failed
	h3 := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.err = errors.New("nope") })
	h3.start(t)
	h3.deliver(t, "192.0.2.102")
	waitForSyncRuns(t, h3.logs, 1)

	// reload_failed
	h4 := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = true })
	h4.reloads.setErr(errors.New("rescan boom"))
	h4.start(t)
	h4.deliver(t, "192.0.2.103")
	waitForSyncRuns(t, h4.logs, 1)

	for _, outcome := range syncOutcomes {
		got := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, outcome))
		if got != before[outcome]+1 {
			t.Errorf("blogflow_sync_pull_total{trigger=webhook,outcome=%q} = %v, want %v", outcome, got, before[outcome]+1)
		}
	}
}
