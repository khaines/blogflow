package gitops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func sidecarTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestSidecarStrategy_SymlinkSwapTriggersReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create initial symlink target and symlink.
	target1 := filepath.Join(dir, "repo-v1")
	if err := os.Mkdir(target1, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current")
	if err := os.Symlink(target1, link); err != nil {
		t.Fatal(err)
	}

	var called atomic.Int32
	reloader := ContentReloader(func() error {
		called.Add(1)
		return nil
	})

	s := NewSidecarStrategy(reloader, sidecarTestLogger())
	s.SetDir(dir)
	s.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)

	// Simulate atomic symlink swap (remove old, create new).
	target2 := filepath.Join(dir, "repo-v2")
	if err := os.Mkdir(target2, 0o750); err != nil {
		t.Fatal(err)
	}
	newLink := filepath.Join(dir, "current.tmp")
	if err := os.Symlink(target2, newLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(newLink, link); err != nil {
		t.Fatal(err)
	}

	waitForCalls(t, &called, 1)
}

func TestSidecarStrategy_Debounce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32 // the loop writes it while the test reads
		s := NewSidecarStrategy(func() error { calls.Add(1); return nil }, sidecarTestLogger())
		events := make(chan fsnotify.Event)
		s.watcher = &fsnotify.Watcher{Events: events}
		go s.loop(context.Background())
		checkDebounce(t, events, fsnotify.Event{Name: "current", Op: fsnotify.Create}, s.debounce, &calls, s.done)
	})
}

func TestSidecarStrategy_ContextCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	s := NewSidecarStrategy(func() error { return nil }, sidecarTestLogger())
	s.SetDir(dir)

	ctx, cancel := context.WithCancel(context.Background())

	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	cancel()

	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not exit after context cancel")
	}

	// Stop should be safe even after context cancel.
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarStrategy_StopIdempotent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	s := NewSidecarStrategy(func() error { return nil }, sidecarTestLogger())
	s.SetDir(dir)

	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// First stop.
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not exit within 2 seconds")
	}

	// Second stop should not error.
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarStrategy_StopBeforeStart(t *testing.T) {
	t.Parallel()

	s := NewSidecarStrategy(func() error { return nil }, sidecarTestLogger())

	// Stop without Start should be safe.
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarStrategy_Name(t *testing.T) {
	t.Parallel()

	s := NewSidecarStrategy(func() error { return nil }, sidecarTestLogger())
	if got := s.Name(); got != "sidecar" {
		t.Errorf("Name() = %q, want %q", got, "sidecar")
	}
}

func TestSidecarStrategy_StartErrorNoDir(t *testing.T) {
	t.Parallel()

	s := NewSidecarStrategy(func() error { return nil }, sidecarTestLogger())
	s.SetDir("")

	err := s.Start(context.Background())
	if err == nil {
		t.Fatal("expected error when starting with empty dir")
	}
}

// A successful sidecar reload moves the freshness gauge; a failed one does not.
// Not parallel: the gauge is global.
func TestSidecarStrategy_ReloadMovesFreshnessGauge(t *testing.T) {
	before := gaugeValue(t, "sidecar")
	s := NewSidecarStrategy(func() error { return nil }, sidecarTestLogger())
	s.reload(time.Now(), false, false, false)
	after := gaugeValue(t, "sidecar")
	if !(after > before) {
		t.Errorf("the freshness gauge is %v after a successful reload, want more than %v", after, before)
	}

	s2 := NewSidecarStrategy(func() error { return errors.New("boom") }, sidecarTestLogger())
	s2.reload(time.Now(), false, false, false)
	if got := gaugeValue(t, "sidecar"); got != after {
		t.Errorf("the freshness gauge moved from %v to %v on a failed reload", after, got)
	}
}

// A panic during a sidecar reload is recovered for that reload: it is counted
// as a failed reload, tried again after the wait, and the log carries the
// redacted panic value and the stack on the ERROR line only. The test binary
// itself fails if the recover is removed.
func TestSidecarStrategy_ReloadPanicIsRecoveredCountedAndRetried(t *testing.T) {
	var calls atomic.Int32
	logger, buf := sidecarBufferLogger()
	s := NewSidecarStrategy(func() error {
		calls.Add(1)
		panic("rescan failed for https://u:secret@host/p?token=abc123")
	}, logger)
	s.SetDir("/data/content/current")
	stub := &relinkStub{}
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.SetRelinker(stub.relinker, sidecarCommitA)

	now := time.Now()
	failedBefore := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeReloadFailed))

	s.step(now, false) // the layer changed: the reload panics
	if got := calls.Load(); got != 1 {
		t.Fatalf("the panicking reload ran %d times, want 1", got)
	}
	line := buf.String()
	for _, want := range []string{"action=reload_panicked", "stage=reload", "[REDACTED]", "stack="} {
		if !strings.Contains(line, want) {
			t.Errorf("the panic line lacks %q: %s", want, line)
		}
	}
	for _, forbidden := range []string{"secret@host", "token=abc123"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("the log carries %q unredacted: %s", forbidden, line)
		}
	}
	if got := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeReloadFailed)) - failedBefore; got != 1 {
		t.Errorf("the panic was counted %v times, want 1", got)
	}

	// An event during a lasting panic is a new failure: the stored failureLog
	// is reset, so the same panic logs at ERROR again and counts again.
	s.step(now.Add(time.Second), true)
	if got := calls.Load(); got != 2 {
		t.Fatalf("the in-place event did not reload after the panic; %d reloads, want 2", got)
	}
	line = buf.String()
	if got := strings.Count(line, "level=ERROR"); got != 2 {
		t.Errorf("the in-place panic was logged at ERROR %d times, want 2: %s", got, line)
	}
	if got := strings.Count(line, "action=reload_panicked"); got != 2 {
		t.Errorf("the in-place panic line lacks action=reload_panicked %d times, want 2: %s", got, line)
	}
	if got := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeReloadFailed)) - failedBefore; got != 2 {
		t.Errorf("the in-place panic was counted %v times, want 2", got)
	}

	// Inside the wait, the same directory is not tried again. The layer is
	// where the last check left it: only the wait stands between now and a
	// retry.
	stub.set("/data/content/.worktrees/"+sidecarCommitB, false, nil)
	s.step(now.Add(10*time.Second), false)
	if got := calls.Load(); got != 2 {
		t.Fatalf("the same directory was retried after 10 s; %d reloads, want 2", got)
	}

	// After the wait it is tried again: the same panic is paced like any other
	// failure, and the DEBUG repeat carries the stored, redacted reason only.
	s.step(now.Add(sidecarRetryEvery+time.Second), false)
	if got := calls.Load(); got != 3 {
		t.Fatalf("the wait did not end in a retry; %d reloads, want 3", got)
	}
	line = buf.String()
	if got := strings.Count(line, "level=ERROR"); got != 2 {
		t.Errorf("the repeated panic was logged at ERROR %d times, want 2: %s", got, line)
	}
	if !strings.Contains(line, "content reload still failing") {
		t.Errorf("the repeat was not logged at DEBUG: %s", line)
	}
	if !strings.Contains(line, "https://[REDACTED]@host/p?[REDACTED]") {
		t.Errorf("the stored reason is not the redacted panic text: %s", line)
	}
	for _, forbidden := range []string{"secret@host", "token=abc123"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("the log carries %q unredacted: %s", forbidden, line)
		}
	}
	if got := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeReloadFailed)) - failedBefore; got != 3 {
		t.Errorf("the retried panic was counted %v times in total, want 3", got)
	}
}
