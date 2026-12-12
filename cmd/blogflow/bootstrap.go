package main

import (
	"context"
	"log/slog"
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
// Returns the configured Puller (nil on auth/creation failure) plus the
// resolved branch and dest so callers can reuse them (e.g. poll wiring).
//
// Clone failures are logged but non-fatal — the server continues with
// embedded defaults for graceful degradation.
func bootstrapContent(cfg *config.Config, contentPath string, logger *slog.Logger) (puller *gitops.Puller, branch, dest string) {
	repoURL := cfg.Sync.Repo
	branch = cfg.Sync.Branch
	if branch == "" {
		branch = "main"
	}

	dest = contentPath
	if dest == "" {
		dest = "content"
	}

	logger.Info("content bootstrap: cloning repository", "repo", safeRepoURL(repoURL), "branch", branch, "dest", dest)

	authCfg, err := gitops.LoadAuthFromEnv(logger)
	if err != nil {
		logger.Error("content bootstrap: failed to load git auth", "error", err)
		return nil, branch, dest
	}

	// Defence in depth (issue #322): config validation already refuses a
	// plaintext URL when BLOGFLOW_GIT_TOKEN is set, but the flag and the
	// environment can both change after load — never hand a bearer token to a
	// cleartext connection.
	if authCfg.Method == gitops.AuthToken && config.IsPlaintextHTTPRepoURL(repoURL) {
		logger.Error("content bootstrap: refusing to send a git token over a plaintext http:// URL — use https:// or ssh://",
			"repo", safeRepoURL(repoURL))
		return nil, branch, dest
	}

	puller, err = gitops.NewPuller(authCfg, logger, gitops.WithCloneDepth(cfg.Sync.CloneDepth))
	if err != nil {
		logger.Error("content bootstrap: failed to create git puller", "error", err)
		return nil, branch, dest
	}
	puller.SparseDirs = cfg.Sync.SparseDirs

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	changed, err := puller.CloneOrPull(ctx, repoURL, branch, dest)
	if err != nil {
		logger.Error("content bootstrap: clone/pull failed — continuing with defaults",
			"repo", safeRepoURL(repoURL), "error", err)
		return puller, branch, dest
	}

	if changed {
		logger.Info("content bootstrap: repository cloned successfully", "repo", safeRepoURL(repoURL), "branch", branch)
	} else {
		logger.Info("content bootstrap: repository already up to date", "repo", safeRepoURL(repoURL), "branch", branch)
	}
	return puller, branch, dest
}
