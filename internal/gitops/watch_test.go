package gitops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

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

	// The zero above proves nothing on its own: a watcher that never armed
	// would also call zero times. A real post must reload exactly once, and
	// stay at one after the debounce has run its course.
	writePost(t, dir, "real.md")
	for deadline := time.Now().Add(2 * time.Second); called.Load() < 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("reloader called %d times after a real post, want 1", called.Load())
		}
	}
	if got := called.Load(); got != 1 {
		t.Errorf("reloader called %d times, want exactly 1", got)
	}
	time.Sleep(2 * w.debounce)
	if got := called.Load(); got != 1 {
		t.Errorf("reloader called %d times after 2x the debounce, want still 1", got)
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

// --- #465: a directory that moves out, and renames with subdirectories ---

// moveOut moves dir to dest outside the watched root, the way a move to the
// Trash does.
func moveOut(t *testing.T, dir, dest string) {
	t.Helper()
	if err := os.Rename(dir, dest); err != nil {
		t.Fatal(err)
	}
}

// quiet sleeps past the debounce and asserts the reload count is unchanged.
func quiet(t *testing.T, debounce time.Duration, called *atomic.Int32, want int32) {
	t.Helper()
	time.Sleep(2*debounce + 150*time.Millisecond)
	if got := called.Load(); got != want {
		t.Fatalf("reloader called %d times, want %d", got, want)
	}
}

// A directory that holds a watched file and moves out of the content
// directory reloads once: its posts answer 404 after the rescan.
func TestWatchStrategy_DirectoryMovedOut(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "moveout/post.md")
	w, called := startWatchHandle(t, dir, 50*time.Millisecond)

	moveOut(t, filepath.Join(dir, "moveout"), filepath.Join(outside, "moveout"))
	waitForCalls(t, called, 1)
	quiet(t, w.debounce, called, 1)

	// The old path leaves the watch set.
	if slices.Contains(w.watcher.WatchList(), filepath.Join(dir, "moveout")) {
		t.Error("the moved-out directory is still watched")
	}
}

// startWatchHandle starts a watch strategy on dir like startWatch, and returns
// the strategy too, for the tests that inspect the watcher.
func startWatchHandle(t *testing.T, dir string, debounce time.Duration) (*WatchStrategy, *atomic.Int32) {
	t.Helper()
	called := new(atomic.Int32)
	w := NewWatchStrategy(func() error { called.Add(1); return nil }, watchTestLogger(), dir)
	w.debounce = debounce
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Stop(context.Background()) })
	return w, called
}

// The same for a nested directory: the file is recorded under a subdirectory
// of the moved one.
func TestWatchStrategy_NestedDirectoryMovedOut(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "a/sub/post.md")
	called := startWatch(t, dir, 50*time.Millisecond)

	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a"))
	waitForCalls(t, called, 1)
	quiet(t, 50*time.Millisecond, called, 1)
}

// Moving out an empty directory gives no reload.
func TestWatchStrategy_MovesOutEmptyDirectory(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	called := startWatch(t, dir, 50*time.Millisecond)

	moveOut(t, filepath.Join(dir, "empty"), filepath.Join(outside, "empty"))
	quiet(t, 50*time.Millisecond, called, 0)
}

// A sibling that shares the moved directory's name prefix keeps its watch and
// its record: posts/ab is not posts/a.
func TestWatchStrategy_MovedOutDirectoryPrefixSibling(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "posts/a/x.md")
	writePost(t, dir, "posts/ab/y.md")
	called := startWatch(t, dir, 50*time.Millisecond)

	moveOut(t, filepath.Join(dir, "posts", "a"), filepath.Join(outside, "a"))
	waitForCalls(t, called, 1)

	// The sibling still watches and still reloads.
	writePost(t, dir, "posts/ab/z.md")
	waitForCalls(t, called, 2)

	// And it still holds a record of its own file, so moving it out reloads.
	moveOut(t, filepath.Join(dir, "posts", "ab"), filepath.Join(outside, "ab"))
	waitForCalls(t, called, 3)
}

// The record follows the events: a post written after the start, then its
// directory moved out, reloads on the move.
func TestWatchStrategy_MoveOutAfterPostWritten(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "a"), 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	called := startWatch(t, dir, 50*time.Millisecond)

	writePost(t, dir, "a/post.md")
	waitForCalls(t, called, 1) // the write itself

	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a"))
	waitForCalls(t, called, 2) // and the move, judged against the recorded file
	quiet(t, 50*time.Millisecond, called, 2)
}

// A directory created after the start, with a post in a subdirectory of it:
// the settle walk records the file under the new directory, and moving the
// directory out reloads.
func TestWatchStrategy_MoveOutSettledSubdirectory(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	called := startWatch(t, dir, 50*time.Millisecond)

	if err := os.MkdirAll(filepath.Join(dir, "a", "sub"), 0o750); err != nil { //nolint:gosec // G301: test directories
		t.Fatal(err)
	}
	writePost(t, dir, "a/sub/post.md")
	waitForCalls(t, called, 1) // the settle walk found the file

	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a"))
	waitForCalls(t, called, 2) // the move, judged against the walked record
	quiet(t, 50*time.Millisecond, called, 2)
}

// A watched file that was removed leaves no record: moving its (now empty)
// directory out gives no further reload. The removal itself reloads once.
func TestWatchStrategy_MoveOutAfterWatchedFileRemoved(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "a/post.md")
	called := startWatch(t, dir, 50*time.Millisecond)

	if err := os.Remove(filepath.Join(dir, "a", "post.md")); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, called, 1) // the removal itself

	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a"))
	quiet(t, 50*time.Millisecond, called, 1) // the directory held no watched file any more
}

// After a directory moved out, editing a file it took with it starts no
// further reload: the watch itself is gone, not just the record.
func TestWatchStrategy_MovedOutFileNoLongerTriggers(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "a/post.md")
	called := startWatch(t, dir, 50*time.Millisecond)

	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a"))
	waitForCalls(t, called, 1)

	moved := filepath.Join(outside, "a", "post.md")
	if err := os.WriteFile(moved, []byte("# Edited outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	quiet(t, 50*time.Millisecond, called, 1)
}

// The Linux shape of #465: a directory with subdirectories renamed inside the
// content directory. The subdirectories' old-path watches are dropped, and a
// directory created later under the new path reloads.
func TestWatchStrategy_RenamedDirectorySubdirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writePost(t, dir, "posts/a/sub/first.md")
	// The product's debounce: the new watches must last, as in
	// TestWatchStrategy_RenamedDirectoryStaysWatched.
	w, called := startWatchHandle(t, dir, 500*time.Millisecond)

	if err := os.Rename(filepath.Join(dir, "posts", "a"), filepath.Join(dir, "posts", "b")); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, called, 1)
	time.Sleep(time.Second) // the rename is done reloading

	// The old path leaves the watch set, with its subdirectories: they would
	// otherwise keep their old-path watches and accumulate across renames.
	// The new path is watched.
	list := w.watcher.WatchList()
	for _, gone := range []string{
		filepath.Join(dir, "posts", "a"),
		filepath.Join(dir, "posts", "a", "sub"),
	} {
		if slices.Contains(list, gone) {
			t.Errorf("the renamed directory is still watched under its old path %q: %v", gone, list)
		}
	}
	for _, kept := range []string{
		filepath.Join(dir, "posts", "b"),
		filepath.Join(dir, "posts", "b", "sub"),
	} {
		if !slices.Contains(list, kept) {
			t.Errorf("the renamed directory is not watched under its new path %q: %v", kept, list)
		}
	}

	// A write into the renamed subdirectory reloads.
	writePost(t, dir, "posts/b/sub/second.md")
	waitForCalls(t, called, 2)

	// And a directory created in that subdirectory reloads too: this is the
	// case that kept its old-path watch before the fix.
	if err := os.Mkdir(filepath.Join(dir, "posts", "b", "sub", "deep"), 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	time.Sleep(2 * 500 * time.Millisecond) // the new directory is watched
	writePost(t, dir, "posts/b/sub/deep/third.md")
	waitForCalls(t, called, 3)

	// The deep directory is watched under the new path.
	if !slices.Contains(w.watcher.WatchList(), filepath.Join(dir, "posts", "b", "sub", "deep")) {
		t.Error("the new deep directory is not watched")
	}
}

// --- #466: a watched directory that is a symlink ---

// A watched directory that is a link is followed at the start: a file written
// after startup reloads.
func TestWatchStrategy_SymlinkedRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(filepath.Join(real, "posts"), 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	called := new(atomic.Int32)
	logger, buf := sidecarBufferLogger()
	w := NewWatchStrategy(func() error { called.Add(1); return nil }, logger, link)
	w.debounce = 50 * time.Millisecond
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Stop(context.Background()) })

	if !strings.Contains(buf.String(), "watch directory is a link") {
		t.Errorf("the start did not say the watched directory is a link: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "dir="+link) {
		t.Errorf("the start did not name the configured directory: %s", buf.String())
	}
	// The target is the resolved string; on macOS the temp root itself sits
	// under a symlinked parent, so the resolved path can differ from the raw
	// one. Both are compared through EvalSymlinks, the contract itself.
	wantTarget, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "target="+wantTarget) {
		t.Errorf("the start did not name the resolved target %q: %s", wantTarget, buf.String())
	}

	writePost(t, real, "posts/late.md")
	waitForCalls(t, called, 1)
}

// A link that leads nowhere, a link to a regular file, and a plain file path
// all fail Start, naming the configured path.
func TestWatchStrategy_SymlinkedRootRefused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	broken := filepath.Join(root, "broken")
	if err := os.Symlink(filepath.Join(root, "gone"), broken); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil { //nolint:gosec // G306: test files
		t.Fatal(err)
	}
	toFile := filepath.Join(root, "tofile")
	if err := os.Symlink(file, toFile); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, dir, want string }{
		{"broken link", broken, broken},
		{"link to a file", toFile, "not a directory"},
		{"plain file", file, "not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := NewWatchStrategy(func() error { return nil }, watchTestLogger(), tc.dir)
			err := w.Start(context.Background())
			if err == nil {
				t.Fatal("Start succeeded on a watched path that is not a directory")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

// --- #514: a panic during a reload ---

// A panicking reload does not end the strategy: the loop survives and the
// next change reloads again. The test binary itself fails if the recover is
// removed.
func TestWatchStrategy_ReloadPanicIsRecovered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var called atomic.Int32
	w := NewWatchStrategy(func() error {
		called.Add(1)
		panic("the rescan exploded")
	}, watchTestLogger(), dir)
	w.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	writePost(t, dir, "first.md")
	waitForCalls(t, &called, 1)

	// The loop is still alive: a second change reloads again.
	writePost(t, dir, "second.md")
	waitForCalls(t, &called, 2)
}

// The panic line carries the stage, the action, the redacted panic value and
// a bounded stack, through the real log handler.
func TestWatchStrategy_ReloadPanicLogsRedacted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	logger, buf := sidecarBufferLogger()
	w := NewWatchStrategy(func() error {
		panic("rescan failed for https://u:secret@host/p?token=abc123")
	}, logger, dir)
	w.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	writePost(t, dir, "post.md")

	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(buf.String(), "reload_panicked"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no panic line within 5 s: %s", buf.String())
		}
	}

	line := buf.String()
	for _, want := range []string{"action=reload_panicked", "stage=reload", "[REDACTED]", "stack="} {
		if !strings.Contains(line, want) {
			t.Errorf("the panic line lacks %q: %s", want, line)
		}
	}
	for _, forbidden := range []string{"secret@host", "token=abc123"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("the panic line carries %q unredacted: %s", forbidden, line)
		}
	}
}

// panicStackText redacts before it cuts, keeps whole lines where it can, and
// never exceeds the bound.
func TestPanicStackText(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("github.com/khaines/blogflow.internal/gitops.Test.func1()\n", 500)
	got := panicStackText(long)
	if len(got) > maxPanicStackBytes {
		t.Errorf("the bounded stack is %d bytes, want at most %d", len(got), maxPanicStackBytes)
	}
	// The cut keeps whole lines: it ends after a line, not inside one.
	if !strings.HasSuffix(got, "func1()") {
		t.Errorf("the bounded stack does not end at a line boundary: %q", got[len(got)-20:])
	}
	redacted := panicStackText("frame https://u:secret@host/p?token=abc123\nframe\n")
	if strings.Contains(redacted, "secret@host") || strings.Contains(redacted, "token=abc123") {
		t.Errorf("the stack was not redacted before the cut: %q", redacted)
	}

	// One long line with no newline: the cut lands on a rune boundary, so a
	// multi-byte rune straddling the bound is dropped whole.
	oneLine := strings.Repeat("x", maxPanicStackBytes-1) + "\u00e9" + strings.Repeat("y", 100)
	got = panicStackText(oneLine)
	if !utf8.ValidString(got) {
		t.Errorf("the bounded stack is not valid UTF-8: %q", got)
	}
	if len(got) != maxPanicStackBytes-1 {
		t.Errorf("the bounded stack is %d bytes, want %d: the straddling rune must be dropped whole", len(got), maxPanicStackBytes-1)
	}
}

// --- D2: a failed reload waits for the next event ---

// After a failed reload the next event reloads: the loop survived, and nothing
// is tried again on its own.
func TestWatchStrategy_FailedReloadThenNextEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var calls atomic.Int32
	w := NewWatchStrategy(func() error {
		if calls.Add(1) == 1 {
			return errors.New("a post stops the reload")
		}
		return nil
	}, watchTestLogger(), dir)
	w.debounce = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	writePost(t, dir, "first.md")
	waitForCalls(t, &calls, 1) // the failing reload

	// Nothing is tried again without a new event.
	quiet(t, w.debounce, &calls, 1)

	writePost(t, dir, "second.md")
	waitForCalls(t, &calls, 2) // the next event reloads
}

// The tolerant path reports a directory the watcher could not take at WARN:
// content in it will not start a reload. The same failure at Start is fatal,
// not a silent success.
func TestWatchStrategy_UnwatchableDirectoryWarns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	closed, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}

	logger, buf := sidecarBufferLogger()
	w := NewWatchStrategy(func() error { return nil }, logger)
	w.watcher = closed
	if reload := w.settle([]string{dir}); reload {
		t.Error("settle of an unwatchable directory reported a reload")
	}
	line := buf.String()
	if got := strings.Count(line, "could not watch new directory"); got != 1 {
		t.Fatalf("the failed Add was logged %d times, want exactly 1: %s", got, line)
	}
	if !strings.Contains(line, "level=WARN") {
		t.Errorf("the failed Add was not logged at WARN: %s", line)
	}
	if !strings.Contains(line, "path="+dir) {
		t.Errorf("the WARN does not name the path: %s", line)
	}
	if !strings.Contains(line, "err=") {
		t.Errorf("the WARN does not carry the error: %s", line)
	}

	// The same failure with no tolerance is an error, not a silent success.
	// Start's own error wrapper for a failed add is pinned by
	// TestWatchStrategy_StartErrorNoDirs.
	if _, err := w.addRecursive(closed, dir, nil); err == nil {
		t.Fatal("addRecursive succeeded although no directory could be watched")
	}
}

// The separator in watchedFileUnder and forgetDir: an empty directory whose
// name is a prefix of a watched sibling's is judged against no file of the
// sibling, and does not take the sibling's watch down with it.
func TestWatchStrategy_MovedOutEmptyDirectoryWithPrefixSibling(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "posts/ab/y.md")
	if err := os.Mkdir(filepath.Join(dir, "posts", "a"), 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	called := startWatch(t, dir, 50*time.Millisecond)

	// The empty sibling moves out: no reload.
	moveOut(t, filepath.Join(dir, "posts", "a"), filepath.Join(outside, "a"))
	quiet(t, 50*time.Millisecond, called, 0)

	// The sibling still reloads on its own file...
	writePost(t, dir, "posts/ab/z.md")
	waitForCalls(t, called, 1)
	// ...and moving it out reloads once, judged against its own file.
	moveOut(t, filepath.Join(dir, "posts", "ab"), filepath.Join(outside, "ab"))
	waitForCalls(t, called, 2)
}

// An event for a directory that no longer exists is stale: on macOS the
// backend follows a moved directory and keeps reporting under its old path,
// and its Remove cannot dissociate a gone path. The filter is
// platform-independent, so the test feeds the event directly.
func TestWatchStrategy_StaleEventOfGoneDirectory(t *testing.T) {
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
		logger, buf := sidecarBufferLogger()
		w := NewWatchStrategy(func() error { reloads.Add(1); return nil }, logger)
		w.watcher = watcher
		go w.loop(context.Background())

		gone := filepath.Join(root, "gone")
		events <- fsnotify.Event{Name: filepath.Join(gone, "post.md"), Op: fsnotify.Write}
		time.Sleep(2 * w.debounce)
		synctest.Wait()
		if got := reloads.Load(); got != 0 {
			t.Errorf("reloads = %d, want 0 for an event whose directory is gone", got)
		}
		if got := watcher.WatchList(); len(got) != 0 {
			t.Errorf("watched %v, want nothing", got)
		}
		if !strings.Contains(buf.String(), "event for a directory that no longer exists") {
			t.Errorf("the stale event was not logged at DEBUG: %s", buf.String())
		}
		close(events)
		<-w.done
	})
}

// The record's files are deleted when their directory moves out: a directory
// moved out twice carries no stale file record the second time.
func TestWatchStrategy_MovedOutDirectoryTwice(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writePost(t, dir, "a/post.md")
	called := startWatch(t, dir, 50*time.Millisecond)

	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a"))
	waitForCalls(t, called, 1)

	// The directory comes back empty and moves out again: its old file record
	// is gone, so the second move gives no reload.
	if err := os.Mkdir(filepath.Join(dir, "a"), 0o750); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	time.Sleep(2*50*time.Millisecond + 150*time.Millisecond) // the new directory is watched
	moveOut(t, filepath.Join(dir, "a"), filepath.Join(outside, "a2"))
	quiet(t, 50*time.Millisecond, called, 1)
}
