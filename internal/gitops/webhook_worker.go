package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"
)

// webhookPullTimeout bounds one pull performed by the webhook worker. It matches
// the bootstrap clone budget. It is a var so a test can shorten it; the worker
// is the only reader.
var webhookPullTimeout = 2 * time.Minute

// webhookMinPullGap is the minimum spacing between the starts of two consecutive
// webhook pulls. A delivery is acknowledged before its pull runs, so without a
// floor a caller who captures one signed body could drive a fetch per request.
// This is a rate cap, not replay protection: a captured delivery can still cause
// fetches, just no faster than this.
var webhookMinPullGap = 10 * time.Second

// Run stages, used by runOnce's recover to decide which outcome a panic counts
// under. They are plain strings so they can go straight into the log.
const (
	stagePull   = "pull"
	stageReload = "reload"
)

// workerLoop is the single goroutine that owns every webhook-triggered pull and
// rescan. It mirrors PollStrategy.loop: a delivery signals it, and it does the
// work off the request path.
func (w *WebhookStrategy) workerLoop(ctx context.Context) {
	defer close(w.done)

	var lastStart time.Time
	for {
		if ctx.Err() != nil {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-w.trigger:
		}

		// The trigger is off the channel before the pull starts, so a delivery
		// that arrives from here on is a new trigger rather than a lost one.
		if !w.awaitPullGap(ctx, lastStart) {
			return
		}
		if ctx.Err() != nil {
			return
		}

		lastStart = time.Now()
		w.runOnce(ctx)
	}
}

// awaitPullGap waits out the remainder of webhookMinPullGap measured from the
// previous pull start. It reports false when ctx is done, so the worker stops
// instead of starting a new run.
func (w *WebhookStrategy) awaitPullGap(ctx context.Context, lastStart time.Time) bool {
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
// line and the sync metrics rather than a return value: the delivery that
// triggered it was already acknowledged. The line with outcome= means that the
// run is fully recorded, so the metric comes before the log line.
func (w *WebhookStrategy) runOnce(ctx context.Context) {
	start := time.Now()
	repo := SanitizeURL(w.repoURL)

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
			recordSyncPull(triggerWebhook, syncOutcomeReloadFailed, dur)
			w.logger.ErrorContext(ctx, "webhook sync: the rescan panicked — still serving the previous content; fix the content error and push again",
				"outcome", syncOutcomeReloadFailed,
				"action", "run_panicked",
				"stage", stage,
				"duration_ms", dur.Milliseconds(),
				"repo", repo,
				"branch", w.branch,
				"panic", fmt.Sprint(rec),
				"stack", stack,
			)

			return
		}

		// The panic may have happened after the pull already checked out new
		// content, so the disk can be ahead of what is published. A rescan is
		// idempotent: republish on the next run even if that run sees no change.
		w.reloadPending = true

		recordSyncPull(triggerWebhook, syncOutcomePullFailed, dur)
		w.logger.ErrorContext(ctx, "webhook sync: the pull panicked — still serving the current content; push again or redeliver to retry",
			"outcome", syncOutcomePullFailed,
			"action", "run_panicked",
			"stage", stage,
			"duration_ms", dur.Milliseconds(),
			"checkout_present", w.checkoutPresent(),
			"repo", repo,
			"branch", w.branch,
			"panic", fmt.Sprint(rec),
			"stack", stack,
		)
	}()

	pullCtx, cancel := context.WithTimeout(ctx, webhookPullTimeout)
	changed, err := func() (bool, error) {
		// cancel in a deferred call so a panicking pull cannot leave the pull
		// context alive until the timeout fires.
		defer cancel()

		return w.puller.CloneOrPull(pullCtx, w.repoURL, w.branch, w.destPath)
	}()
	pullDur := time.Since(start)

	// err is checked before changed on purpose: the clone path returns
	// (true, err), and a cancelled or timed-out pull is an error, not a change.
	if err != nil {
		// A cancelled *parent* means the process is shutting down (Stop, SIGTERM),
		// not that the sync failed: no site state changed, so it is not counted as
		// a pull failure. A pull deadline with a live parent stays a failure.
		if ctx.Err() != nil {
			w.logger.InfoContext(ctx, "webhook sync: pull cancelled — shutting down",
				"action", "pull_cancelled",
				"stage", stagePull,
				"duration_ms", pullDur.Milliseconds(),
				"repo", repo,
				"branch", w.branch,
				"error", err,
			)

			return
		}

		// The error can arrive after the pull's hard reset already moved the
		// working tree (a sparse-cleanup or post-reset Head failure), so the disk
		// may hold content this run never published. Rescan on the next run, which
		// is idempotent when nothing moved.
		w.reloadPending = true

		checkoutPresent := w.checkoutPresent()
		args := []any{
			"outcome", syncOutcomePullFailed,
			"action", "rescan_skipped",
			"duration_ms", pullDur.Milliseconds(),
			"checkout_present", checkoutPresent,
			"repo", repo,
			"branch", w.branch,
			"error", err,
		}
		recordSyncPull(triggerWebhook, syncOutcomePullFailed, pullDur)
		if checkoutPresent {
			w.logger.WarnContext(ctx, "webhook sync: pull failed — still serving the current content; push again or redeliver to retry", args...)
		} else {
			w.logger.ErrorContext(ctx, "webhook sync: pull failed and there is no checkout to serve — the site has no content; check the remote and the credentials, then push again", args...)
		}

		return
	}

	// An unchanged pull only reloads when a previous run left the disk ahead of
	// what is published: a rescan that failed or panicked, or a pull that failed
	// after its hard reset had already moved the tree.
	if !changed && !w.reloadPending {
		recordSyncPull(triggerWebhook, syncOutcomeUnchanged, pullDur)
		w.logger.InfoContext(ctx, "webhook sync: already up to date — nothing to reload",
			"outcome", syncOutcomeUnchanged,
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
		recordSyncPull(triggerWebhook, syncOutcomeReloadFailed, pullDur)
		w.logger.ErrorContext(ctx, "webhook sync: pulled new content but the rescan failed — still serving the previous content; fix the content error and push again",
			"outcome", syncOutcomeReloadFailed,
			"action", "rescan_failed",
			"duration_ms", pullDur.Milliseconds(),
			"repo", repo,
			"branch", w.branch,
			"error", reloadErr,
		)

		return
	}
	w.reloadPending = false

	recordSyncPull(triggerWebhook, syncOutcomeChanged, pullDur)
	w.logger.InfoContext(ctx, "webhook sync: content updated",
		"outcome", syncOutcomeChanged,
		"action", "published",
		"duration_ms", pullDur.Milliseconds(),
		"repo", repo,
		"branch", w.branch,
	)
}

// checkoutPresent reports whether destPath still holds a usable checkout. It is
// what separates "the pull failed but the last good checkout still serves from a
// Warn" from "there is nothing to serve from an Error".
func (w *WebhookStrategy) checkoutPresent() bool {
	if w.destPath == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(w.destPath, ".git"))

	return err == nil
}

// enqueuePull hands the worker a coalescing trigger. It never blocks: a trigger
// that arrives while one is already pending is folded into it, so a burst of
// deliveries costs one pull, and a trigger that arrives during a pull costs one
// more.
func (w *WebhookStrategy) enqueuePull() {
	select {
	case w.trigger <- struct{}{}:
	default:
	}
}
