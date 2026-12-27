package gitops

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// PollStrategy periodically pulls from a git remote and reloads content
// when changes are detected. This ensures all replicas eventually sync,
// even when webhook delivery only reaches one pod.
type PollStrategy struct{ syncWorker }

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
	if err := checkPollInterval(interval); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &PollStrategy{newSyncWorker("poll", reloader, logger, interval)}, nil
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
	p.started = true
	p.logger.Info("poll strategy started", "interval", p.interval)
	p.start(ctx)
	return nil
}

// Name returns the strategy name.
func (p *PollStrategy) Name() string { return "poll" }
