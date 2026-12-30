package gitops

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// syncPullTimeout bounds one pull of the worker. It does not follow the interval,
// which may be 30 s: a pull that is cut off starts again from zero, so the limit
// has to fit the longest clone.
const syncPullTimeout = 10 * time.Minute

// webhookMinPullGap is the minimum spacing between the start of a pull and that
// of a next one which a delivery asks for. A delivery is acknowledged before its
// pull runs, so without a floor a caller who captures one signed body could drive
// a fetch per request. This is a rate cap, not replay protection: a captured
// delivery can still cause fetches, just no faster than this.
var webhookMinPullGap = 10 * time.Second

// Run stages, used by runOnce's recover to decide which outcome a panic counts
// under. They are plain strings so they can go straight into the log.
const (
	stagePull   = "pull"
	stageReload = "reload"
)

// syncWorker is the single goroutine that pulls and rescans for a strategy.
type syncWorker struct {
	name     string // the strategy: it starts each log message
	reloader ContentReloader
	logger   *slog.Logger
	interval time.Duration // 0: the worker starts no pull by itself

	// Pull target. Written by SetPuller before Start and read afterwards.
	puller   PullExecutor
	repoURL  string
	branch   string
	destPath string

	deliveries chan struct{} // capacity 1: coalesces, never queues
	done       chan struct{} // closed when the worker returns

	mu       sync.Mutex
	started  bool
	cancel   context.CancelFunc
	stopErr  error
	stopOnce sync.Once

	// reloadPending means the disk may already be ahead of what is published: a
	// rescan failed or panicked, or a pull failed after its hard reset had moved
	// the working tree. The next run reloads even when the pull reports no change,
	// and a successful rescan clears it. Owned by the worker goroutine.
	reloadPending bool
}

func newSyncWorker(name string, reloader ContentReloader, logger *slog.Logger, interval time.Duration) syncWorker {
	return syncWorker{name: name, reloader: reloader, logger: logger, interval: interval, done: make(chan struct{})}
}

// SetPuller wires the git puller and the pull target. When a puller is set, a
// webhook delivery enqueues a pull instead of rescanning synchronously. Must be
// called before Start.
func (w *syncWorker) SetPuller(puller PullExecutor, repoURL, branch, destPath string) {
	w.puller = puller
	w.repoURL = repoURL
	w.branch = branch
	w.destPath = destPath
}

// start runs the worker in the background. The caller holds w.mu.
func (w *syncWorker) start(ctx context.Context) {
	ctx, w.cancel = context.WithCancel(ctx) //nolint:gosec // G118: cancel is stored and called in Stop()
	go w.loop(ctx)
}

// Stop cancels the worker and waits for it, bounded by the caller's context —
// main passes its existing 5s stop budget, so there is no second budget here.
// Idempotent via sync.Once; a second call returns the first call's result.
func (w *syncWorker) Stop(ctx context.Context) error {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		started := w.started
		cancel := w.cancel
		w.mu.Unlock()

		if cancel != nil {
			cancel()
		}

		if started && cancel != nil {
			select {
			case <-w.done:
			case <-ctx.Done():
				w.stopErr = ctx.Err()
				w.logger.Warn(w.name+" sync: the in-flight pull did not finish inside the stop budget",
					"action", w.name+"_pull_abandoned",
					"repo", logSafeRepoURL(w.repoURL),
					"error", ctx.Err(),
				)
			}
		}

		w.logger.Info(w.name + " strategy stopped")
	})

	return w.stopErr
}

// loop owns every pull and rescan after the start. A delivery starts one and, if
// an interval is set, so does its end: it counts from the end of the last run, so
// a slow or failing pull is never followed at once by the next one.
func (w *syncWorker) loop(ctx context.Context) {
	defer close(w.done)

	var lastStart time.Time
	for {
		if ctx.Err() != nil {
			return
		}

		var due <-chan time.Time
		if w.interval > 0 {
			due = time.After(w.interval) // a run ends each turn of the loop
		}

		trigger := triggerPoll
		select {
		case <-ctx.Done():
			return
		case <-due:
		case <-w.deliveries:
			trigger = triggerWebhook
			// The interval is at least 30s, so only a delivery can be too early.
			if !w.awaitPullGap(ctx, lastStart) {
				return
			}
		}
		// select picks at random when more than one case is ready.
		if ctx.Err() != nil {
			return
		}

		// Take before the pull, never after it started: a delivery that comes
		// later may name a commit that this fetch does not see.
		select {
		case <-w.deliveries:
			trigger = triggerWebhook
		default:
		}

		lastStart = time.Now()
		w.runOnce(ctx, trigger)
	}
}

// awaitPullGap waits out the remainder of webhookMinPullGap measured from the
// previous pull start. It reports false when ctx is done, so the worker stops
// instead of starting a new run.
func (w *syncWorker) awaitPullGap(ctx context.Context, lastStart time.Time) bool {
	if lastStart.IsZero() {
		return true
	}

	wait := webhookMinPullGap - time.Since(lastStart)
	if wait <= 0 {
		return true
	}

	w.logger.DebugContext(ctx, "webhook sync: pull deferred by the minimum gap",
		"action", "pull_deferred",
		"wait_ms", wait.Milliseconds(),
	)

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// runOnce performs one pull-and-rescan. It reports its outcome through the log
// line and the sync metrics rather than a return value: a delivery that asked for
// it was already acknowledged. trigger is triggerWebhook if a delivery waited for
// this run, else triggerPoll. The line with outcome= means that the run is fully
// recorded, so the metric comes before the log line.
func (w *syncWorker) runOnce(ctx context.Context, trigger string) {
	start := time.Now()
	repo := logSafeRepoURL(w.repoURL)

	// This runs on a background goroutine now, where net/http no longer recovers
	// for us: before the pull moved off the request path, a panic in the pull or
	// the rescan killed one request; here it would kill the process. Recover per
	// run, not around the loop, so the worker survives and keeps serving later
	// triggers. The stage decides which outcome the run is counted under.
	stage := stagePull
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		dur := time.Since(start)
		stack := string(debug.Stack())

		if stage == stageReload {
			w.reloadPending = true
			recordSyncPull(trigger, syncOutcomeReloadFailed, dur)
			w.logger.ErrorContext(ctx, w.name+" sync: the rescan panicked — still serving the previous content; fix the content error"+w.next(" and push again"),
				"outcome", syncOutcomeReloadFailed,
				"trigger", trigger,
				"action", "run_panicked",
				"stage", stage,
				"duration_ms", dur.Milliseconds(),
				"repo", repo,
				"branch", w.branch,
				"panic", panicText(rec),
				"stack", stack,
			)

			return
		}

		// The panic may have happened after the pull already checked out new
		// content, so the disk can be ahead of what is published. A rescan is
		// idempotent: republish on the next run even if that run sees no change.
		w.reloadPending = true

		recordSyncPull(trigger, syncOutcomePullFailed, dur)
		// The message and the attribute answer the same question once: a panic
		// that left no usable checkout has nothing to serve, and the line says
		// so. The level is an ERROR either way — a panic is never a serve.
		present := w.checkoutPresent()
		msg := "the pull panicked — still serving the current content"
		if !present {
			msg = "the pull panicked and there is no checkout to serve"
		}
		w.logger.ErrorContext(ctx, w.name+" sync: "+msg+w.next("; push again or redeliver to retry"),
			"outcome", syncOutcomePullFailed,
			"trigger", trigger,
			"action", "run_panicked",
			"stage", stage,
			"duration_ms", dur.Milliseconds(),
			"checkout_present", present,
			"repo", repo,
			"branch", w.branch,
			"panic", panicText(rec),
			"stack", stack,
		)
	}()

	pullCtx, cancel := context.WithTimeout(ctx, syncPullTimeout)
	changed, err := func() (bool, error) {
		// cancel in a deferred call so a panicking pull cannot leave the pull
		// context alive until the timeout fires.
		defer cancel()

		return w.puller.CloneOrPull(pullCtx, w.repoURL, w.branch, w.destPath)
	}()
	pullDur := time.Since(start)

	// err is checked first: a failed pull is never a change.
	if err != nil {
		// A cancelled *parent* means the process is shutting down (Stop, SIGTERM),
		// not that the sync failed: no site state changed, so it is not counted as
		// a pull failure. A pull deadline with a live parent stays a failure.
		if ctx.Err() != nil {
			w.logger.InfoContext(ctx, w.name+" sync: pull cancelled — shutting down",
				"trigger", trigger,
				"action", "pull_cancelled",
				"stage", stagePull,
				"duration_ms", pullDur.Milliseconds(),
				"repo", repo,
				"branch", w.branch,
				"error", err,
			)

			return
		}

		// A download BlogFlow skipped inside a back-off window: the line names
		// the next attempt instead of promising a retry within sync.poll_interval.
		var deferred *downloadDeferredError
		if errors.As(err, &deferred) {
			w.reloadPending = true
			recordSyncPull(trigger, syncOutcomePullFailed, pullDur)
			checkoutPresent := w.checkoutPresent()
			args := []any{
				"outcome", syncOutcomePullFailed,
				"trigger", trigger,
				"action", "download_deferred",
				"duration_ms", pullDur.Milliseconds(),
				"checkout_present", checkoutPresent,
				"next_attempt", deferred.nextTry.UTC().Format(time.RFC3339),
				"retry_in_ms", deferred.wait.Milliseconds(),
				"repo", repo,
				"branch", w.branch,
				"error", err,
			}
			if checkoutPresent {
				w.logger.WarnContext(ctx, w.name+" sync: download deferred after repeated failures — still serving the current content; push again after the time named, or restart BlogFlow to retry at once", args...)
			} else {
				w.logger.ErrorContext(ctx, w.name+" sync: download deferred after repeated failures and there is no checkout to serve; check the remote, the credentials and the content volume, then push again after the time named or restart BlogFlow to retry at once", args...)
			}

			return
		}

		// The error can arrive after the pull's hard reset already moved the
		// working tree (a reset that failed halfway), so the disk may hold content
		// this run never published. Rescan after the next pull that succeeds,
		// which is idempotent when nothing moved.
		w.reloadPending = true

		checkoutPresent := w.checkoutPresent()
		args := []any{
			"outcome", syncOutcomePullFailed,
			"trigger", trigger,
			"action", "rescan_skipped",
			"duration_ms", pullDur.Milliseconds(),
			"checkout_present", checkoutPresent,
			"repo", repo,
			"branch", w.branch,
			"error", err,
		}
		recordSyncPull(trigger, syncOutcomePullFailed, pullDur)
		if checkoutPresent {
			w.logger.WarnContext(ctx, w.name+" sync: pull failed — still serving the current content"+w.next("; push again or redeliver to retry"), args...)
		} else {
			w.logger.ErrorContext(ctx, w.name+" sync: pull failed and there is no checkout to serve; check the remote and the credentials"+w.next(", then push again"), args...)
		}

		return
	}

	// An unchanged pull only reloads when a previous run left the disk ahead of
	// what is published: a rescan that failed or panicked, or a pull that failed
	// after its hard reset had already moved the tree.
	if !changed && !w.reloadPending {
		recordSyncPull(trigger, syncOutcomeUnchanged, pullDur)
		RecordSyncSuccess(w.name)
		level := slog.LevelInfo
		if trigger == triggerPoll {
			level = slog.LevelDebug // one line at each interval would fill the log
		}
		w.logger.Log(ctx, level, w.name+" sync: already up to date — nothing to reload",
			"outcome", syncOutcomeUnchanged,
			"trigger", trigger,
			"action", "no_change",
			"duration_ms", pullDur.Milliseconds(),
			"repo", repo,
			"branch", w.branch,
		)

		return
	}

	stage = stageReload
	if reloadErr := w.reloader(); reloadErr != nil {
		w.reloadPending = true
		recordSyncPull(trigger, syncOutcomeReloadFailed, pullDur)
		w.logger.ErrorContext(ctx, w.name+" sync: pulled new content but the rescan failed — still serving the previous content; fix the content error"+w.next(" and push again"),
			"outcome", syncOutcomeReloadFailed,
			"trigger", trigger,
			"action", "rescan_failed",
			"duration_ms", pullDur.Milliseconds(),
			"repo", repo,
			"branch", w.branch,
			"error", reloadErr,
		)

		return
	}
	w.reloadPending = false

	recordSyncPull(trigger, syncOutcomeChanged, pullDur)
	RecordSyncSuccess(w.name)
	args := []any{
		"outcome", syncOutcomeChanged,
		"trigger", trigger,
		"action", "published",
		"duration_ms", pullDur.Milliseconds(),
		"repo", repo,
		"branch", w.branch,
	}
	// The revision is the last attribute; a checkout that cannot be read adds nothing.
	if revision := headRevision(w.destPath); revision != "" {
		args = append(args, "revision", revision)
	}
	w.logger.InfoContext(ctx, w.name+" sync: content updated", args...)
}

// headCommit opens the repository at dir and returns the commit its HEAD
// points at. An empty dir is refused: PlainOpen("") would open the process's
// own directory. It returns the first error it meets — an unreadable
// repository, a HEAD that does not resolve, or a commit object that does not
// read.
func headCommit(dir string) (*object.Commit, error) {
	if dir == "" {
		return nil, errors.New("gitops: empty checkout path")
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return nil, err
	}
	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	return repo.CommitObject(head.Hash())
}

// headRevision returns the commit hash that the checkout at dir has checked
// out, in full hex, or "" when the checkout cannot be read.
func headRevision(dir string) string {
	commit, err := headCommit(dir)
	if err != nil {
		return ""
	}
	return commit.Hash.String()
}

// HasCheckout reports whether dir holds a checkout BlogFlow can serve: the
// repository opens, HEAD resolves to a commit, and that commit's object
// reads. It is what separates "the sync failed but the last good checkout
// still serves" from "there is nothing to serve", and it defines "can be
// served" by those three checks alone. It promises nothing more: it inspects
// no working tree (a sparse or interrupted checkout whose files are absent
// still counts), it reads no index and no tree objects, and it reflects local
// state only. It is NOT the clone-vs-pull routing check — a stub .git must
// keep routing to the pull path so its repair can run. It is a failure-path
// predicate: callers ask it when a sync has failed, never in a hot loop.
func HasCheckout(dir string) bool {
	_, err := headCommit(dir)
	return err == nil
}

// checkoutPresent reports whether destPath still holds a usable checkout.
func (w *syncWorker) checkoutPresent() bool {
	return HasCheckout(w.destPath)
}

// next ends a line about a failed run with how the next try comes: by itself
// with an interval, else by hand.
func (w *syncWorker) next(byHand string) string {
	if w.interval > 0 {
		return "; BlogFlow tries again within sync.poll_interval"
	}

	return byHand
}

// enqueuePull tells the worker of a delivery. It never blocks: a delivery that
// arrives while one is already waiting is folded into it, so a burst of
// deliveries costs one pull, and a delivery that arrives during a pull costs one
// more.
func (w *WebhookStrategy) enqueuePull() {
	select {
	case w.deliveries <- struct{}{}:
	default:
	}
}
