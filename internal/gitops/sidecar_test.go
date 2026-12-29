package gitops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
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
