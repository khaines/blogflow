package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
)

// safeRepoURL returns a sanitized repo URL safe for logging.
func safeRepoURL(raw string) string { return gitops.SanitizeURL(raw) }

// bootstrapContent clones (or pulls) the configured content repository into
// the content directory before the first content scan. This solves the
// cold-start problem for webhook deployments where no content exists until
// the first push event.
//
// Returns the configured puller plus the resolved branch and dest so callers can
// reuse them (the webhook worker and the poll strategy). The return type is the
// interface, not *gitops.Puller, on purpose: every failure path must hand back an
// **untyped** nil. A nil *gitops.Puller returned as gitops.PullExecutor is a
// non-nil interface holding a nil pointer, so every downstream `== nil` check
// says "there is a puller" and the first pull dereferences nil.
//
// errBootstrapNoContentPath refuses a start that would clone the content
// repository into a directory the served overlay does not read. The text names
// the settings at fault and the fix, and carries no value: the fault is the
// missing flag, not the repository URL.
var errBootstrapNoContentPath = errors.New("BlogFlow will not start — a content repository is set (sync.repo, BLOGFLOW_SYNC_REPO or --content-repo) but --content is not; the clone would land in a directory that the site does not serve. Set --content (for example --content=/data/content, or --content=/data/content/current with git-sync), or remove the repository setting")

// The error is non-nil only for the two permanent refusals, both of which must
// stop the process: a content repository set without --content
// (errBootstrapNoContentPath), and CloneOrPull refusing the repository URL
// (gitops.ErrRepoURLRefused). Config validation and the --content-repo check
// refuse the same URL values first. Auth-load, puller-creation and clone/pull
// failures stay non-fatal and degrade to the existing checkout or the embedded
// defaults, because those can be transient and a site that keeps serving is
// better than a restart loop.
func bootstrapContent(cfg *config.Config, contentPath string, logger *slog.Logger) (gitops.PullExecutor, string, string, error) {
	repoURL := cfg.Sync.Repo
	branch := cfg.Sync.Branch
	if branch == "" {
		branch = "main"
	}

	// Before any clone line and any auth load: a clone into the working
	// directory would be fetched, reported as successful and never served.
	// The one ERROR names the settings and the fix, and no repository value.
	if contentPath == "" {
		logger.Error("content bootstrap refused; exiting", "error", errBootstrapNoContentPath, "strategy", cfg.Sync.Strategy)
		return nil, branch, "", errBootstrapNoContentPath
	}

	dest := contentPath

	logger.Info("content bootstrap: syncing repository", "repo", safeRepoURL(repoURL), "branch", branch, "dest", dest)

	authCfg, err := gitops.LoadAuthFromEnv(logger)
	if err != nil {
		logger.Error("content bootstrap: failed to load git auth", "error", err)
		return nil, branch, dest, nil
	}

	p, pullerErr := gitops.NewPuller(authCfg, logger, gitops.WithCloneDepth(cfg.Sync.CloneDepth))
	if pullerErr != nil {
		logger.Error("content bootstrap: failed to create git puller", "error", pullerErr)
		return nil, branch, dest, nil
	}
	p.SparseDirs = cfg.Sync.SparseDirs

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Read before the call: CloneOrPull reports a reset as a change, at every start.
	_, noCheckout := os.Stat(filepath.Join(dest, ".git"))
	_, err = p.CloneOrPull(ctx, repoURL, branch, dest)
	if errors.Is(err, gitops.ErrRepoURLRefused) {
		logger.Error("content bootstrap refused; exiting", "error", err)
		return nil, branch, dest, err
	}
	if err != nil {
		// The two outcomes this reports are opposite, so say which one happened:
		// a failed pull keeps the previous checkout (and the site keeps serving
		// it), a failed clone has no checkout to serve: the site shows the files
		// the content directory holds, or the built-in pages if it is empty.
		// A .git that cannot serve — a stub left by a killed clone, a repository
		// whose HEAD reads no commit — is the second outcome, not the first.
		if gitops.HasCheckout(dest) {
			logger.Error("content bootstrap: pull failed — serving the existing checkout",
				"repo", safeRepoURL(repoURL), "error", err)
		} else {
			logger.Error("content bootstrap: clone failed — no checkout to serve; the site serves the files in the content directory, or the built-in pages if there are none",
				"repo", safeRepoURL(repoURL), "error", err)
		}
		return p, branch, dest, nil
	}

	// The startup pull is not counted in the pull counters, but it did publish
	// content: record it on the freshness gauge before the log line.
	gitops.RecordSyncSuccess(cfg.Sync.Strategy)

	if noCheckout != nil {
		logger.Info("content bootstrap: repository cloned successfully", "repo", safeRepoURL(repoURL), "branch", branch)
	} else {
		logger.Info("content bootstrap: repository already up to date", "repo", safeRepoURL(repoURL), "branch", branch)
	}
	return p, branch, dest, nil
}
