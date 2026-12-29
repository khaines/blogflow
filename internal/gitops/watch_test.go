package gitops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

func watchTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestWatchStrategy_DetectsFileChange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var called atomic.Int32
	reloader := ContentReloader(func() error {
		called.Add(1)
		return nil
	})

	w := NewWatchStrategy(reloader, watchTestLogger(), dir)
	w.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)

	if err := os.WriteFile(filepath.Join(dir, "post.md"), []byte("# Hello"), 0o644); err != nil { //nolint:gosec // G306: test files
		t.Fatal(err)
	}

	waitForCalls(t, &called, 1)
}

// waitForCalls polls until the reloader has been called at least n times.
func waitForCalls(t *testing.T, called *atomic.Int32, n int32) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); called.Load() < n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("reloader called %d times, want >= %d", called.Load(), n)
		}
	}
}

// checkDebounce expects one reload for a burst with gaps just inside the debounce. It ends the loop.
func checkDebounce(t *testing.T, events chan fsnotify.Event, ev fsnotify.Event, debounce time.Duration, calls *atomic.Int32, done <-chan struct{}) {
	t.Helper()
	for range 5 {
		events <- ev
		time.Sleep(debounce - time.Millisecond)
	}
	synctest.Wait()
	if got := calls.Load(); got != 0 {
		t.Errorf("reloader called %d times during the burst, want 0", got)
	}
	for _, wait := range []time.Duration{2 * time.Millisecond, 10 * debounce} {
		time.Sleep(wait)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Errorf("reloader called %d times after the burst, want 1", got)
		}
	}
	close(events)
	<-done
}

func TestWatchStrategy_Debounce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32 // the loop writes it while the test reads
		w := NewWatchStrategy(func() error { calls.Add(1); return nil }, watchTestLogger())
		events := make(chan fsnotify.Event)
		w.watcher = &fsnotify.Watcher{Events: events}
		go w.loop(context.Background())
		checkDebounce(t, events, fsnotify.Event{Name: "post.md", Op: fsnotify.Write}, w.debounce, &calls, w.done)
	})
}

func TestWatchStrategy_IgnoresTempFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var called atomic.Int32
	reloader := ContentReloader(func() error {
		called.Add(1)
		return nil
	})

	w := NewWatchStrategy(reloader, watchTestLogger(), dir)
	w.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)

	_ = os.WriteFile(filepath.Join(dir, ".post.md.swp"), []byte("swap"), 0o644) //nolint:gosec // G306: test files
	_ = os.WriteFile(filepath.Join(dir, "draft.tmp"), []byte("temp"), 0o644)    //nolint:gosec // G306: test files
	_ = os.WriteFile(filepath.Join(dir, "backup.md~"), []byte("backup"), 0o644) //nolint:gosec // G306: test files

	time.Sleep(300 * time.Millisecond)

	if got := called.Load(); got != 0 {
		t.Errorf("reloader called %d times, want 0", got)
	}
}

func TestWatchStrategy_StopClean(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	w := NewWatchStrategy(func() error { return nil }, watchTestLogger(), dir)

	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not exit within 2 seconds")
	}
}

func TestWatchStrategy_StartErrorNoDirs(t *testing.T) {
	t.Parallel()

	w := NewWatchStrategy(func() error { return nil }, watchTestLogger())

	err := w.Start(context.Background())
	if err == nil {
		t.Fatal("expected error when starting with no dirs")
	}
	if got := err.Error(); got != "gitops: watch strategy has no directories configured — call SetDirs before Start" {
		t.Fatalf("unexpected error: %s", got)
	}

	w.SetDirs(filepath.Join(t.TempDir(), "gone"))
	if err := w.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded on a missing directory")
	}

	// After SetDirs, Start should succeed (retryable).
	dir := t.TempDir()
	w.SetDirs(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Start(ctx); err != nil {
		t.Fatalf("Start after SetDirs failed: %v", err)
	}
	defer func() { _ = w.Stop(context.Background()) }()
}

func TestWatchStrategy_ContextCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	w := NewWatchStrategy(func() error { return nil }, watchTestLogger(), dir)

	ctx, cancel := context.WithCancel(context.Background())

	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}

	cancel()

	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not exit after context cancel")
	}

	// Stop should be safe even after context cancel.
	if err := w.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestWatchStrategy_RecursiveSubdir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var called atomic.Int32
	reloader := ContentReloader(func() error {
		called.Add(1)
		return nil
	})

	w := NewWatchStrategy(reloader, watchTestLogger(), dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	sub := filepath.Join(dir, "posts")
	if err := os.Mkdir(sub, 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}

	// Directory creation must not trigger the reloader by itself, also not after
	// the debounce.
	time.Sleep(2 * w.debounce)
	if got := called.Load(); got != 0 {
		t.Fatalf("reloader called %d times after mkdir, want 0", got)
	}

	if err := os.WriteFile(filepath.Join(sub, "new-post.md"), []byte("# New Post"), 0o644); err != nil { //nolint:gosec // G306: test files
		t.Fatal(err)
	}
	waitForCalls(t, &called, 1)
}

// startWatch starts a watch strategy on dir and counts its reloads.
func startWatch(t *testing.T, dir string, debounce time.Duration) *atomic.Int32 {
	t.Helper()
	called := new(atomic.Int32)
	w := NewWatchStrategy(func() error { called.Add(1); return nil }, watchTestLogger(), dir)
	w.debounce = debounce
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Stop(context.Background()) })
	return called
}

// writePost writes a post below root, with the directories it needs.
func writePost(t *testing.T, root, name string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("# Post"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A directory that is moved in sends one event, and none for what is in it.
func TestWatchStrategy_DirectoryMovedIn(t *testing.T) {
	t.Parallel()
	dir, src := t.TempDir(), t.TempDir()
	writePost(t, src, "new/sub/post.md")
	called := startWatch(t, dir, 50*time.Millisecond)

	if err := os.Rename(filepath.Join(src, "new"), filepath.Join(dir, "new")); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, called, 1)
}

func TestWatchStrategy_RenamedDirectoryStaysWatched(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writePost(t, dir, "posts/a.md")
	// The new watch must last, so use the product's debounce.
	called := startWatch(t, dir, 500*time.Millisecond)

	if err := os.Rename(filepath.Join(dir, "posts"), filepath.Join(dir, "articles")); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, called, 1)
	time.Sleep(time.Second) // longer than the debounce: the rename is done reloading
	before := called.Load()
	writePost(t, dir, "articles/b.md")
	waitForCalls(t, called, before+1)
}

// A new directory waits a full debounce, also with a running timer; each window stands alone.
func TestWatchStrategy_NewDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	watcher, err := fsnotify.NewWatcher() // outside the bubble, or the clock can stop
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = watcher.Close() }()
	synctest.Test(t, func(t *testing.T) {
		events := make(chan fsnotify.Event)
		watcher.Events, watcher.Errors = events, make(chan error)
		var reloads atomic.Int32
		w := NewWatchStrategy(func() error { reloads.Add(1); return nil }, watchTestLogger())
		w.watcher = watcher
		go w.loop(context.Background())

		a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
		create := func(dir string) {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			events <- fsnotify.Event{Name: dir, Op: fsnotify.Create}
		}
		check := func(after time.Duration, wantReloads int32, watched ...string) {
			time.Sleep(after)
			synctest.Wait()
			got := watcher.WatchList()
			slices.Sort(got)
			if n := reloads.Load(); n != wantReloads || !slices.Equal(got, watched) {
				t.Errorf("reloads = %d, watched %v; want %d, %v", n, got, wantReloads, watched)
			}
		}

		events <- fsnotify.Event{Name: "post.md", Op: fsnotify.Write}
		time.Sleep(w.debounce - time.Millisecond)
		writePost(t, a, "post.md")
		create(a)
		create(b)
		check(w.debounce-time.Millisecond, 0)
		check(2*time.Millisecond, 1, a, b)
		create(c)
		check(2*w.debounce, 1, a, b, c)
		close(events)
		<-w.done
	})
}

func TestWatchStrategy_Settle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		files   []string
		dirs    []string
		locked  string // a directory that cannot be read
		want    bool
		watched []string
	}{
		{name: "empty", dirs: []string{"."}, watched: []string{"."}},
		{name: "other files", files: []string{"notes.txt"}, dirs: []string{"."}, watched: []string{"."}},
		{name: "ignored", files: []string{"node_modules/x.md"}, dirs: []string{"."}, watched: []string{"."}},
		{name: "directory named like a post", files: []string{"x.md/notes.txt"}, dirs: []string{"."}, watched: []string{".", "x.md"}},
		{name: "missing", dirs: []string{"gone"}},
		{name: "nested post", files: []string{"a/post.md", "z/notes.txt"}, dirs: []string{"."}, want: true, watched: []string{".", "a", "z"}},
		{name: "post, then none", files: []string{"a/post.md", "z/notes.txt"}, dirs: []string{"a", "z"}, want: true, watched: []string{"a", "z"}},
		{name: "unreadable, then readable", files: []string{"a/notes.txt", "z/notes.txt"}, locked: "a", dirs: []string{"."}, want: true, watched: []string{".", "z"}},
		{name: "missing, then a post", files: []string{"a/post.md"}, dirs: []string{"gone", "a"}, want: true, watched: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, f := range tc.files {
				writePost(t, root, f)
			}
			if tc.locked != "" {
				if os.Geteuid() == 0 {
					t.Skip("root reads every directory")
				}
				locked := filepath.Join(root, tc.locked)
				if err := os.Chmod(locked, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: so that it can be removed
			}
			watcher, err := fsnotify.NewWatcher()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = watcher.Close() }()
			w := NewWatchStrategy(func() error { return nil }, watchTestLogger())
			w.watcher = watcher

			dirs, want := []string{}, []string{}
			for _, d := range tc.dirs {
				dirs = append(dirs, filepath.Join(root, d))
			}
			for _, d := range tc.watched {
				want = append(want, filepath.Join(root, d))
			}
			if got := w.settle(dirs); got != tc.want {
				t.Errorf("settle = %v, want %v", got, tc.want)
			}
			got := watcher.WatchList()
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("watched %v, want %v", got, want)
			}
		})
	}
}

func TestWatchStrategy_ConcurrentStartStop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	w := NewWatchStrategy(func() error { return nil }, watchTestLogger(), dir)

	// Run with -race to detect the data race on w.watcher.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Start(context.Background())
	}()
	_ = w.Stop(context.Background())
	<-done
}

// A successful watch reload moves the freshness gauge; a failed one does not.
// Not parallel: the gauge is global.
func TestWatchStrategy_ReloadMovesFreshnessGauge(t *testing.T) {
	before := gaugeValue(t, "watch")
	dir := t.TempDir()

	// The first reload succeeds and the second fails, so one test drives both arms.
	var calls atomic.Int32
	w := NewWatchStrategy(ContentReloader(func() error {
		if calls.Add(1) > 1 {
			return errors.New("boom")
		}
		return nil
	}), watchTestLogger(), dir)
	w.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)

	if err := os.WriteFile(filepath.Join(dir, "post.md"), []byte("# Hello"), 0o644); err != nil { //nolint:gosec // G306: test files
		t.Fatal(err)
	}
	waitForCalls(t, &calls, 1)

	after := gaugeValue(t, "watch")
	if !(after > before) {
		t.Errorf("the freshness gauge is %v after a successful reload, want more than %v", after, before)
	}

	// The failed reload does not move it: the record is on the success arm only.
	if err := os.WriteFile(filepath.Join(dir, "second.md"), []byte("# Second"), 0o644); err != nil { //nolint:gosec // G306: test files
		t.Fatal(err)
	}
	waitForCalls(t, &calls, 2)
	if got := gaugeValue(t, "watch"); got != after {
		t.Errorf("the freshness gauge moved from %v to %v on a failed reload", after, got)
	}
}
