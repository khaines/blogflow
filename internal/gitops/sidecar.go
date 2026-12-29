package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/khaines/blogflow/internal/overlayfs"
)

const defaultSidecarDir = "/data/content"

const (
	// sidecarCheckEvery is how often the content path is resolved again while a
	// relinker is set.
	sidecarCheckEvery = time.Second
	// sidecarRetryEvery is how long a failed reload of the same directory waits
	// before it is tried again.
	sidecarRetryEvery = 30 * time.Second
	// sidecarWarnEvery is how often a lasting failure is logged at its first level
	// again (WARN for a relink, ERROR for a reload); in between it is logged at
	// DEBUG every sidecarRetryEvery.
	sidecarWarnEvery = time.Hour
)

// failureLog paces the lines of one failing operation: the first failure, a new
// reason, then once an hour, with a DEBUG line in between and a count about every
// 30 seconds while it lasts. A relink failure is logged at WARN and a reload
// failure at ERROR.
type failureLog struct {
	reason     string
	warnedAt   time.Time
	debuggedAt time.Time
	countedAt  time.Time
}

// counted reports whether the failure is counted now.
func (f *failureLog) counted(now time.Time, reason string) bool {
	if f.reason != reason || now.Sub(f.countedAt) >= sidecarRetryEvery {
		f.countedAt = now
		return true
	}
	return false
}

// logged reports whether the failure is logged now, and whether at the level of a
// first failure or at DEBUG; neither when it was already said.
func (f *failureLog) logged(now time.Time, reason string) (warn, debug bool) {
	switch {
	case f.reason != reason || now.Sub(f.warnedAt) >= sidecarWarnEvery:
		f.reason = reason
		f.warnedAt = now
		f.debuggedAt = now
		return true, false
	case now.Sub(f.debuggedAt) >= sidecarRetryEvery:
		f.debuggedAt = now
		return false, true
	}
	return false, false
}

// LayerRelinkError names the flag whose layer failed a relink. Error keeps the
// wrapped error's own text, so the reason a caller logs stays the fixed,
// path-free sentinel; Unwrap keeps errors.Is and errors.As working on the cause.
type LayerRelinkError struct {
	// Flag is the command-line flag of the layer that failed: --content,
	// --theme or --config.
	Flag string
	Err  error
}

func (e *LayerRelinkError) Error() string { return e.Err.Error() }

func (e *LayerRelinkError) Unwrap() error { return e.Err }

// SidecarStrategy watches for git-sync sidecar symlink swaps.
// git-sync atomically swaps a symlink in a shared volume; this strategy
// detects that swap, points the content layer at the new checkout and triggers a
// content reload.
type SidecarStrategy struct {
	reloader ContentReloader
	relinker ContentRelinker
	// startRevision is the commit hash of the checkout that the startup scan
	// read. It is never taken from a later relink.
	startRevision string
	logger        *slog.Logger
	dir           string
	debounce      time.Duration
	watcher       *fsnotify.Watcher
	// tick replaces the internal ticker in tests; Start makes a ticker when it is
	// nil and a relinker is set.
	tick     <-chan time.Time
	mu       sync.Mutex
	started  bool
	stopOnce sync.Once
	done     chan struct{}

	// pending is a reload that is owed: the layer changed, an event fired, or a
	// failure was repaired. retryAt holds off a repeated reload of the same
	// directory. currentDir is the directory the layer serves after the last
	// relink.
	pending    bool
	retryAt    time.Time
	currentDir string
	relinkFail failureLog
	reloadFail failureLog
}

// NewSidecarStrategy creates a new sidecar-based sync strategy.
// The watched directory defaults to /data/content; call SetDir to override.
func NewSidecarStrategy(reloader ContentReloader, logger *slog.Logger) *SidecarStrategy {
	return &SidecarStrategy{
		reloader: reloader,
		logger:   logger,
		dir:      defaultSidecarDir,
		debounce: 500 * time.Millisecond,
		done:     make(chan struct{}),
	}
}

// SetDir configures the directory to watch for symlink swaps.
// Must be called before Start.
func (w *SidecarStrategy) SetDir(dir string) { w.dir = dir }

// SetRelinker configures the callback that points the content layer at the
// directory the content path leads to now. startRevision is the commit hash of
// the checkout that the startup scan read, and empty when the path names no
// checkout. Must be called before Start.
func (w *SidecarStrategy) SetRelinker(relinker ContentRelinker, startRevision string) {
	w.relinker = relinker
	w.startRevision = startRevision
}

// Start begins watching for sidecar symlink swaps.
// It returns promptly; background work runs in a separate goroutine.
func (w *SidecarStrategy) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.started {
		return nil
	}

	if w.dir == "" {
		return fmt.Errorf("gitops: sidecar strategy has no directory configured — call SetDir before Start")
	}

	// Without a watcher, the once-a-second check of the relinker keeps the site
	// current: it follows a switch of any git-sync link the relinker covers, also
	// when the content path names no checkout. So a watcher that cannot be armed
	// is fatal only when there is no relinker at all, the same as for the
	// strategies without one.
	followsSwitch := w.relinker != nil

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		if !followsSwitch {
			return fmt.Errorf("gitops: create sidecar watcher: %w", err)
		}
		w.logger.Warn("cannot watch the content directory for changes — BlogFlow checks the git-sync links once a second instead",
			"dir", w.dir, "reason", errnoText(err))
		watcher = nil
	}

	if watcher != nil {
		if addErr := watcher.Add(w.dir); addErr != nil {
			if !followsSwitch {
				_ = watcher.Close()
				return fmt.Errorf("gitops: sidecar watch %q: %w", w.dir, addErr)
			}
			w.logger.Warn("cannot watch the content directory for changes — BlogFlow checks the git-sync links once a second instead",
				"dir", w.dir, "reason", errnoText(addErr))
		}
	}

	startAttrs := []any{"dir", w.dir}
	if w.startRevision != "" {
		startAttrs = append(startAttrs, "revision", w.startRevision)
	}
	w.logger.Info("sidecar strategy started", startAttrs...)

	w.watcher = watcher
	w.started = true
	go w.loop(ctx)
	return nil
}

// Stop gracefully shuts down the sidecar watcher.
func (w *SidecarStrategy) Stop(ctx context.Context) error {
	w.mu.Lock()
	watcher := w.watcher
	w.mu.Unlock()

	if watcher == nil {
		return nil
	}

	var stopErr error
	w.stopOnce.Do(func() {
		if err := watcher.Close(); err != nil {
			stopErr = fmt.Errorf("gitops: close sidecar watcher: %w", err)
		}
		select {
		case <-w.done:
		case <-ctx.Done():
			stopErr = ctx.Err()
		}
		w.logger.Info("sidecar strategy stopped")
	})
	return stopErr
}

// Name returns the strategy name.
func (w *SidecarStrategy) Name() string { return "sidecar" }

// isSymlinkEvent returns true for events that signal an atomic symlink swap.
func isSymlinkEvent(op fsnotify.Op) bool {
	return op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0
}

func (w *SidecarStrategy) loop(ctx context.Context) {
	defer close(w.done)

	var (
		timer  *time.Timer
		timerC <-chan time.Time
	)
	tick := w.tick
	if tick == nil && w.relinker != nil {
		ticker := time.NewTicker(sidecarCheckEvery)
		defer ticker.Stop()
		tick = ticker.C
	}
	if w.relinker != nil {
		// The first check reconciles a switch that happened before Start.
		w.step(time.Now(), false)
	}

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return

		case event, ok := <-w.events():
			if !ok {
				return
			}

			if !isSymlinkEvent(event.Op) {
				continue
			}

			w.logger.Debug("symlink event detected", "op", event.Op, "path", event.Name)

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

		case err, ok := <-w.errors():
			if !ok {
				return
			}
			w.logger.Error("sidecar watcher error", "err", err)

		case <-timerC:
			w.step(time.Now(), true)
			timer = nil
			timerC = nil

		case <-tick:
			w.step(time.Now(), false)
		}
	}
}

// events returns the watcher's event channel, or nil so that the select waits for
// the other cases.
func (w *SidecarStrategy) events() <-chan fsnotify.Event {
	if w.watcher == nil {
		return nil
	}
	return w.watcher.Events
}

// errors returns the watcher's error channel, or nil.
func (w *SidecarStrategy) errors() <-chan error {
	if w.watcher == nil {
		return nil
	}
	return w.watcher.Errors
}

// errnoText reduces a watcher error to the errno text, without a path.
func errnoText(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil {
		return pathErr.Err.Error()
	}
	return err.Error()
}

// step is the only place that relinks and reloads. inPlace is true for a
// debounced watcher event. Without a relinker an event reloads; with one it does
// not reload while the relink fails.
func (w *SidecarStrategy) step(now time.Time, inPlace bool) {
	if w.relinker == nil {
		if inPlace {
			w.logger.Info("sidecar sync: content directory changed, reloading", "dir", w.dir)
			w.reload(now, false, false, true)
		}
		return
	}

	dir, changed, err := w.relinker()
	if err != nil {
		w.noteRelinkFailure(now, err)
		return
	}
	w.currentDir = dir
	repaired := w.relinkFail.reason != ""
	if repaired {
		w.relinkFail = failureLog{}
	}

	if changed || inPlace || repaired {
		w.pending = true
	}
	if !w.pending {
		return
	}
	if w.reloadFail.reason != "" && !repaired && !changed && !inPlace && now.Before(w.retryAt) {
		return
	}
	freshFailure := changed || inPlace

	if inPlace && !changed {
		w.logger.Info("sidecar sync: content directory changed, reloading", "dir", w.dir)
	}
	w.reload(now, changed, repaired, freshFailure)
}

// reload runs the reloader and records the outcome. afterSwitch is true when the
// layer is at a new directory; it and a recovery both make the line name a
// revision. A panic is recovered for this one reload: it is a failed reload
// like any other, counted and tried again, with the redacted panic value and
// the stack on the ERROR line.
func (w *SidecarStrategy) reload(now time.Time, afterSwitch, afterFailure, freshFailure bool) {
	rec, stack, err := reloadRecovered(w.reloader)
	if err != nil {
		if rec != nil {
			// The reason carries only the redacted panic text, because
			// failureLog stores it and re-logs it at DEBUG while the failure
			// lasts. The raw panic value never becomes an error.
			err = fmt.Errorf("reload panicked: %s", panicText(rec))
			if freshFailure {
				w.reloadFail = failureLog{}
			}
			w.noteReloadFailure(now, err,
				"stage", stageReload,
				"action", "reload_panicked",
				"panic", panicText(rec),
				"stack", panicStackText(stack),
			)
			return
		}
		// With a relinker the reload is still owed: the same directory is tried
		// again after sidecarRetryEvery, and a new one at once. Without one, the
		// next event reloads.
		if freshFailure {
			// A new checkout or an event: this is a new failure, not a repeat.
			w.reloadFail = failureLog{}
		}
		w.noteReloadFailure(now, err)
		return
	}

	workingAgain := afterFailure || w.reloadFail.reason != ""
	w.reloadFail = failureLog{}
	w.pending = false
	w.retryAt = time.Time{}
	recordReload(reloadOutcomeOK)
	RecordSyncSuccess("sidecar")

	revision := overlayfs.CheckoutRevision(w.dir, w.currentDir)
	switch {
	case workingAgain:
		w.logger.Info("sidecar sync: working again, content updated", w.revisionAttrs(revision)...)
	case afterSwitch:
		w.logger.Info("sidecar sync: content updated", w.revisionAttrs(revision)...)
	}
}

// revisionAttrs builds the attributes of an INFO line, with revision when the
// content path names a checkout.
func (w *SidecarStrategy) revisionAttrs(revision string) []any {
	attrs := []any{"dir", w.dir}
	if revision != "" {
		attrs = append(attrs, "revision", revision)
	}
	return attrs
}

// noteRelinkFailure reports a relink that failed or was refused. The previous
// checkout keeps serving and nothing is reloaded. When the error is a
// LayerRelinkError, the flag it names joins the line, and the failure identity
// is the flag with the reason: a failure that moves from one layer to another
// with the same reason is a new failure, logged and counted again. The reason
// itself stays the wrapped error's own fixed, path-free text.
func (w *SidecarStrategy) noteRelinkFailure(now time.Time, err error) {
	reason := err.Error()
	key := reason
	flag := ""
	var layerErr *LayerRelinkError
	if errors.As(err, &layerErr) && layerErr.Flag != "" {
		flag = layerErr.Flag
		key = flag + "\x00" + reason
	}
	if w.relinkFail.counted(now, key) {
		recordReload(reloadOutcomeRelinkFailed)
	}
	warn, debug := w.relinkFail.logged(now, key)
	attrs := []any{"dir", w.dir}
	if flag != "" {
		attrs = append(attrs, "flag", flag)
	}
	attrs = append(attrs, "reason", reason)
	switch {
	case warn:
		w.logger.Warn("sidecar sync: cannot follow the link — the old posts and pages stay online until this works; files under /static/ may already come from the new commit", attrs...)
	case debug:
		w.logger.Debug("sidecar sync: still cannot follow the link", attrs...)
	}
	w.pending = false
}

// noteReloadFailure reports a reload that failed. The previous content keeps
// serving, and with a relinker the same directory is tried again after
// sidecarRetryEvery. extra joins the ERROR line only (a panic and its stack);
// a DEBUG repeat of a lasting failure does not carry them again.
func (w *SidecarStrategy) noteReloadFailure(now time.Time, err error, extra ...any) {
	reason := err.Error()
	if w.reloadFail.counted(now, reason) {
		recordReload(reloadOutcomeReloadFailed)
	}
	warn, debug := w.reloadFail.logged(now, reason)
	attrs := []any{"dir", w.dir, "err", err}
	if warn {
		attrs = append(attrs, extra...)
	}
	switch {
	case warn:
		w.logger.Error("sidecar sync: content reload failed — the old posts and pages stay online until this works", attrs...)
	case debug:
		w.logger.Debug("sidecar sync: content reload still failing", "dir", w.dir, "err", err)
	}
	w.retryAt = now.Add(sidecarRetryEvery)
}
