package gitops

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
)

// pollPullTimeout bounds one poll pull. Not derived from the interval, which may
// be 30 s; longer than the startup's 2 minutes, so a tick can finish its clone.
const pollPullTimeout = 10 * time.Minute

// PollStrategy periodically pulls from a git remote and reloads content
// when changes are detected. This ensures all replicas eventually sync,
// even when webhook delivery only reaches one pod.
type PollStrategy struct {
	puller   PullExecutor
	reloader ContentReloader
	logger   *slog.Logger
	interval time.Duration
	repoURL  string
	branch   string
	destPath string
	cancel   context.CancelFunc
	stopOnce sync.Once
	stopErr  error
	done     chan struct{}
	mu       sync.Mutex
	started  bool

	reloadPending bool // rescan after the next good pull; only the loop uses it
}

// PullExecutor makes a content directory match a branch of a repository.
type PullExecutor interface {
	// CloneOrPull clones repoURL into destPath, or updates the checkout there.
	//
	//   - true, nil: it cloned or reset the checkout, also without a new commit.
	//     All files of the commit are in place, limited to the configured
	//     directories. Publish them.
	//   - false, nil: it changed no content file.
	//   - false, err: do not publish. The files can be a mix of two commits. If
	//     they changed, the next call that succeeds returns true.
	//
	// changed is never true with an error. The end of ctx stops the download, and
	// the call then returns an error; a call that is past it finishes as if ctx had
	// not ended.
	//
	// true, nil can leave behind an entry that does not belong there, such as an
	// empty mount point, if only the cleanup around the reset failed to remove it:
	// the puller logs an ERROR that names it, and the next call whose download
	// succeeds tries again. An entry that the reset itself cannot delete is an
	// error, and so is one left in the new clone of a re-clone.
	//
	// The puller does not know whether the caller published. A caller whose
	// publish failed must remember that: the next call can return false, nil.
	CloneOrPull(ctx context.Context, repoURL, branch, destPath string) (changed bool, err error)
}

// panicText redacts before it cuts: a cut could take the "@" of a credential.
func panicText(rec any) string { return truncatedEcho(redactCredentials(fmt.Sprint(rec))) }

// NewPollStrategy creates a poll-based sync strategy.
// The puller and repo details can be wired after construction via SetPuller.
func NewPollStrategy(interval time.Duration, reloader ContentReloader, logger *slog.Logger) (*PollStrategy, error) {
	if reloader == nil {
		return nil, fmt.Errorf("gitops: poll strategy requires a content reloader")
	}
	if interval < 30*time.Second {
		return nil, fmt.Errorf("gitops: poll interval must be >= 30s, got %s", interval)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &PollStrategy{
		reloader: reloader,
		logger:   logger,
		interval: interval,
		done:     make(chan struct{}),
	}, nil
}

// SetPuller configures the git puller and repo details. Must be called before Start.
func (p *PollStrategy) SetPuller(puller PullExecutor, repoURL, branch, destPath string) {
	p.puller = puller
	p.repoURL = repoURL
	p.branch = branch
	p.destPath = destPath
}

// Start begins periodic polling in a background goroutine.
func (p *PollStrategy) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return fmt.Errorf("gitops: poll strategy already started")
	}
	if p.puller == nil {
		return fmt.Errorf("gitops: poll strategy has no puller configured — call SetPuller before Start")
	}
	ctx, p.cancel = context.WithCancel(ctx) //nolint:gosec // G118: cancel is stored and called in Stop()
	p.started = true
	p.logger.Info("poll strategy started", "interval", p.interval)
	go p.loop(ctx)
	return nil
}

// Stop cancels polling and waits for the loop, bounded by ctx: an unpacking pull
// does not see the cancel (#397). A second call returns the first result.
func (p *PollStrategy) Stop(ctx context.Context) error {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		started := p.started
		cancel := p.cancel
		p.mu.Unlock()

		if started {
			cancel()
			select {
			case <-p.done:
			case <-ctx.Done():
				p.stopErr = ctx.Err()
				p.logger.Warn("poll sync: the in-flight pull did not finish inside the stop budget",
					"action", "poll_pull_abandoned",
					"repo", SanitizeURL(p.repoURL),
					"error", ctx.Err(),
				)
			}
		}
		p.logger.Info("poll strategy stopped")
	})

	return p.stopErr
}

// Name returns the strategy name.
func (p *PollStrategy) Name() string { return "poll" }

// NewPollStrategyForTest creates a PollStrategy with no minimum interval
// guard. Intended for unit tests that need sub-second tick intervals.
func NewPollStrategyForTest(interval time.Duration, reloader ContentReloader, logger *slog.Logger) (*PollStrategy, error) {
	if reloader == nil {
		return nil, fmt.Errorf("gitops: poll strategy requires a content reloader")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &PollStrategy{
		reloader: reloader,
		logger:   logger,
		interval: interval,
		done:     make(chan struct{}),
	}, nil
}

func (p *PollStrategy) loop(ctx context.Context) {
	defer close(p.done)

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.tick(ctx)
		}
	}
}

func (p *PollStrategy) tick(ctx context.Context) {
	p.logger.Debug("poll tick: pulling content")

	stage := stagePull // recover per run, not around the loop: polling goes on
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		p.reloadPending = true
		p.logger.Error("poll sync: the run panicked — still serving the previous content; BlogFlow tries again at the next interval",
			"action", "run_panicked", "stage", stage,
			"panic", panicText(rec), "stack", string(debug.Stack()),
		)
	}()

	pullCtx, cancel := context.WithTimeout(ctx, pollPullTimeout)
	defer cancel()

	changed, err := p.puller.CloneOrPull(pullCtx, p.repoURL, p.branch, p.destPath)
	if err != nil {
		// A cancelled parent is a shutdown, not a failed sync.
		if ctx.Err() != nil {
			p.logger.Info("poll pull cancelled — shutting down", "error", err)
			return
		}
		p.logger.Error("poll pull failed", "error", err)
		return
	}

	if !changed && !p.reloadPending {
		p.logger.Debug("poll tick: no changes")
		return
	}

	if changed {
		p.logger.Info("poll tick: content changed, reloading")
	} else {
		p.logger.Info("poll tick: nothing new, reloading because an earlier run failed")
	}
	stage = stageReload
	if err := p.reloader(); err != nil {
		p.reloadPending = true
		p.logger.Error("poll content reload failed", "error", err)
		return
	}
	p.reloadPending = false
}
