package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fsnotify/fsnotify"
)

// watchedExtensions are the file extensions that trigger a content reload.
var watchedExtensions = map[string]bool{
	".md":   true,
	".html": true,
	".css":  true,
	".yaml": true,
}

// WatchStrategy monitors filesystem directories for changes using fsnotify.
// On change, it debounces events and calls the ContentReloader.
type WatchStrategy struct {
	reloader ContentReloader
	logger   *slog.Logger
	dirs     []string
	debounce time.Duration
	watcher  *fsnotify.Watcher
	mu       sync.Mutex
	started  bool
	stopOnce sync.Once
	done     chan struct{}

	// watchDirs and watchFiles record what the watcher watches: every
	// directory an Add succeeded on, and every watched file an event named.
	// fsnotify may have dropped a watch before a move event arrives, and
	// WatchList() cannot say whether a moved path was a directory, so the
	// strategy keeps its own record and judges a Rename or Remove against
	// it. Created by NewWatchStrategy so the record is never nil; Start
	// re-creates them so a retried Start begins from an empty record. Owned
	// by Start and the loop goroutine, which is also who reads them.
	watchDirs  map[string]struct{}
	watchFiles map[string]struct{}
}

// NewWatchStrategy creates a file watcher strategy.
// dirs are the directories to recursively watch for changes.
func NewWatchStrategy(reloader ContentReloader, logger *slog.Logger, dirs ...string) *WatchStrategy {
	return &WatchStrategy{
		reloader:   reloader,
		logger:     logger,
		dirs:       dirs,
		debounce:   500 * time.Millisecond,
		done:       make(chan struct{}),
		watchDirs:  make(map[string]struct{}),
		watchFiles: make(map[string]struct{}),
	}
}

// errNotDirectory refuses a watched path that is a regular file.
var errNotDirectory = errors.New("not a directory")

// SetDirs configures the directories to watch. Must be called before Start
// when the strategy is constructed without directories (e.g. via the factory).
func (w *WatchStrategy) SetDirs(dirs ...string) { w.dirs = dirs }

// Start begins watching the filesystem for content changes.
// It returns promptly; background work runs in a separate goroutine.
// Start may be retried after a transient failure (e.g. missing dirs).
func (w *WatchStrategy) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.started {
		return nil
	}

	if len(w.dirs) == 0 {
		return fmt.Errorf("gitops: watch strategy has no directories configured — call SetDirs before Start")
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("gitops: create watcher: %w", err)
	}

	// A retried Start begins from an empty record: the closed watcher of the
	// failed attempt left nothing behind that a later event could name.
	w.watchDirs = make(map[string]struct{})
	w.watchFiles = make(map[string]struct{})

	for _, dir := range w.dirs {
		target, err := w.resolveDir(dir)
		if err != nil {
			_ = watcher.Close()
			return fmt.Errorf("gitops: watch %q: %w", dir, err)
		}
		if _, err := w.addRecursive(watcher, target, nil); err != nil {
			_ = watcher.Close()
			return fmt.Errorf("gitops: watch %q: %w", dir, err)
		}
	}
	w.watcher = watcher
	w.started = true
	go w.loop(ctx)
	return nil
}

// resolveDir returns the directory to watch for dir, following a symlinked
// watched directory once, at Start: the recursive walk does not follow a link
// root, and a site that never updates is worse than a restart when the link
// is replaced. The single resolved string is what gets watched, recorded and
// logged, so record keys match the event paths fsnotify reports. A missing
// directory is left to addRecursive, which reports it as before.
func (w *WatchStrategy) resolveDir(dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return dir, nil
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.IsDir() {
			return "", errNotDirectory
		}
		return dir, nil
	}

	target, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	info, err = os.Stat(target)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errNotDirectory
	}
	if target != dir {
		w.logger.Info("watch directory is a link; watching the directory it leads to",
			"dir", dir, "target", target)
	}
	return target, nil
}

// Stop gracefully shuts down the filesystem watcher.
func (w *WatchStrategy) Stop(ctx context.Context) error {
	w.mu.Lock()
	watcher := w.watcher
	w.mu.Unlock()

	var stopErr error
	w.stopOnce.Do(func() {
		if watcher == nil {
			return
		}
		if err := watcher.Close(); err != nil {
			stopErr = fmt.Errorf("gitops: close watcher: %w", err)
		}
		select {
		case <-w.done:
		case <-ctx.Done():
			stopErr = ctx.Err()
		}
	})
	return stopErr
}

// Name returns the strategy name.
func (w *WatchStrategy) Name() string { return "watch" }

func (w *WatchStrategy) loop(ctx context.Context) {
	defer close(w.done)

	var (
		timer  *time.Timer
		timerC <-chan time.Time
	)
	var newDirs []string
	var reloadDue bool

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			_ = w.watcher.Close()
			return

		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}

			// A directory that moved out can keep delivering events: on macOS
			// the backend follows the moved inode and reports under the old
			// path, and its Remove cannot dissociate a path that no longer
			// exists. An event whose directory no longer exists is stale: the
			// directory's own event has already carried its content out. On
			// Linux the moved watch is removed before later events can arrive.
			name := filepath.Clean(event.Name)
			if d, err := os.Stat(filepath.Dir(name)); err != nil || !d.IsDir() {
				w.logger.Debug("event for a directory that no longer exists", "op", event.Op, "path", event.Name)
				continue
			}

			// A new directory is watched only when the timer fires: fsnotify can
			// still be setting up its own watch on it, and can overwrite ours.
			newDir := event.Op&fsnotify.Create != 0 && isNewDir(event.Name)
			if newDir {
				newDirs = append(newDirs, event.Name)
			}

			// The record follows the events, so a directory that moves out is
			// judged against the watched files it held at that time.
			movedDir := false
			switch {
			case event.Op&(fsnotify.Remove|fsnotify.Rename) != 0:
				if _, ok := w.watchDirs[name]; ok {
					movedDir = w.watchedFileUnder(name)
					w.forgetDir(name)
					if movedDir {
						reloadDue = true
					}
				} else if isWatchedFile(event.Name) {
					delete(w.watchFiles, name)
				}
			case event.Op&fsnotify.Create != 0 && !newDir && isWatchedFile(event.Name):
				w.watchFiles[name] = struct{}{}
			}

			if isWatchedFile(event.Name) {
				w.logger.Debug("file event", "op", event.Op, "path", event.Name)
				reloadDue = true
			} else if !newDir && !movedDir {
				continue
			}

			if timer == nil {
				timer = time.NewTimer(w.debounce)
				timerC = timer.C
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(w.debounce)
			}

		case err, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			w.logger.Error("watcher error", "err", err)

		case <-timerC:
			timer, timerC = nil, nil
			due := w.settle(newDirs) || reloadDue
			newDirs, reloadDue = nil, false
			if !due {
				continue
			}
			w.logger.Info("content change detected, reloading")
			rec, stack, err := reloadRecovered(w.reloader)
			switch {
			case rec != nil:
				// Recovered for this reload, not around the loop: a panicking
				// reload must not end BlogFlow, and the previous content stays.
				w.logger.Error("watch sync: the reload panicked — still serving the previous content; fix the content error",
					"action", "reload_panicked",
					"stage", stageReload,
					"panic", panicText(rec),
					"stack", panicStackText(stack),
				)
			case err != nil:
				w.logger.Error("reload failed", "err", err)
			default:
				// No success log line here: the record is the signal.
				RecordSyncSuccess("watch")
			}
		}
	}
}

// isNewDir reports whether path is, or links to, a directory whose name is not ignored.
func isNewDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir() && !isIgnoredDir(filepath.Base(path))
}

// settle watches the new directories; files already in one send no event.
func (w *WatchStrategy) settle(dirs []string) (reload bool) {
	for _, dir := range dirs {
		found, _ := w.addRecursive(w.watcher, dir, w.logger) // no error when tolerant
		reload = reload || found
	}
	return reload
}

// watchedFileUnder reports whether a watched file is recorded at or under dir.
// The separator keeps a sibling such as posts/ab from matching posts/a.
func (w *WatchStrategy) watchedFileUnder(dir string) bool {
	prefix := filepath.Clean(dir) + string(filepath.Separator)
	for f := range w.watchFiles {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

// forgetDir drops the watch and the record for dir and every recorded
// directory under it. A directory that moved out keeps its watches under the
// old path on Linux: they never fire again for the moved directory, and a
// directory created later under the new path would keep its old-path watches
// forever. watcher.Remove errors are ignored (the watch may already be gone);
// the record is what BlogFlow controls, and it goes either way.
func (w *WatchStrategy) forgetDir(dir string) {
	dir = filepath.Clean(dir)
	prefix := dir + string(filepath.Separator)
	for d := range w.watchDirs {
		if d == dir || strings.HasPrefix(d, prefix) {
			_ = w.watcher.Remove(d)
		}
	}
	for d := range w.watchDirs {
		if d == dir || strings.HasPrefix(d, prefix) {
			delete(w.watchDirs, d)
		}
	}
	for f := range w.watchFiles {
		if strings.HasPrefix(f, prefix) {
			delete(w.watchFiles, f)
		}
	}
}

// addRecursive watches each directory under root (but no ignored one) before it lists it, and
// records what it watches. It reports a watched file or, with tolerant set, that something
// could not be read.
func (w *WatchStrategy) addRecursive(watcher *fsnotify.Watcher, root string, tolerant *slog.Logger) (found bool, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil && tolerant == nil:
			return err
		case err != nil:
			// What vanished needs no reload; anything else may hold content.
			found = found || !errors.Is(err, fs.ErrNotExist)
		case !d.IsDir():
			if isWatchedFile(path) {
				w.watchFiles[filepath.Clean(path)] = struct{}{}
				found = true
			}
		case isIgnoredDir(filepath.Base(path)):
			return filepath.SkipDir
		default:
			if err := watcher.Add(path); err != nil {
				if tolerant == nil {
					return err
				}
				// Content in a directory the watcher could not take will not
				// start a reload: an operator has to see that, e.g. at the
				// inotify limit.
				tolerant.Warn("could not watch new directory", "path", path, "err", err)
			} else {
				w.watchDirs[filepath.Clean(path)] = struct{}{}
			}
		}
		return nil
	})
	return found, err
}

// errReloadPanicked stands in for the error a panicking reload would have
// returned; the log line carries the redacted panic value and the stack.
var errReloadPanicked = errors.New("reload panicked")

// reloadRecovered runs the reloader. A panic is recovered here — for this one
// reload, not around the strategy's loop — so a panicking reload cannot end
// BlogFlow; the caller logs rec and stack. The error the helper returns is
// errReloadPanicked and is never built from rec. A caller that stores the
// error — the sidecar strategy does: failureLog keeps the reason and re-logs
// it while the failure lasts — must build it only from panicText(rec), and a
// caller that logs the panic must use panicText for the value and
// panicStackText for the stack.
func reloadRecovered(fn ContentReloader) (rec any, stack string, err error) {
	defer func() {
		if r := recover(); r != nil {
			rec = r
			stack = string(debug.Stack())
			err = errReloadPanicked
		}
	}()
	return nil, "", fn()
}

// maxPanicStackBytes bounds the stack attribute of a panic log line: a deep
// panic trace is log text without a limit otherwise.
const maxPanicStackBytes = 4096

// panicStackText redacts and then bounds the stack, the way panicText does for
// the panic value: redaction first, so the cut never splits a credential. It
// keeps whole lines where it can.
func panicStackText(stack string) string {
	s := redactCredentials(stack)
	if len(s) <= maxPanicStackBytes {
		return s
	}
	if cut := strings.LastIndexByte(s[:maxPanicStackBytes], '\n'); cut > 0 {
		return s[:cut]
	}
	cut := maxPanicStackBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// isWatchedFile returns true if the file should trigger a reload.
func isWatchedFile(name string) bool {
	if isIgnoredFile(name) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	return watchedExtensions[ext]
}

// isIgnoredFile returns true for temporary/swap files and .git paths.
func isIgnoredFile(name string) bool {
	base := filepath.Base(name)
	if strings.HasSuffix(base, "~") {
		return true
	}
	ext := filepath.Ext(base)
	if ext == ".swp" || ext == ".tmp" {
		return true
	}
	return containsDotGit(name)
}

// ignoredDirs lists directory base names that should never be watched.
var ignoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"__pycache__":  true,
	".cache":       true,
	".idea":        true,
	".vscode":      true,
	"dist":         true,
	"_site":        true,
}

// isIgnoredDir returns true for directories that should not be watched.
func isIgnoredDir(name string) bool {
	return ignoredDirs[name]
}

// containsDotGit checks if any path component is ".git".
func containsDotGit(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".git" {
			return true
		}
	}
	return false
}
