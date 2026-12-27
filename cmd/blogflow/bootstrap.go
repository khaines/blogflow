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

// errBootstrapRefusedCredential is the fixed text for the one fatal bootstrap
// refusal. It names no part of the URL and no scheme, because the URL may carry
// a credential and the classification may have failed.
const errBootstrapRefusedCredential = "the content repository URL is not encrypted or could not be checked, " +
	"and a git credential would be sent with it; use https://"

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
// The error is non-nil only for the credential refusal, which is permanent and
// must stop the process: config validation and the --content-repo check refuse
// the same values first, so this guard is the last line of defence and is not
// reachable through the shipped wiring. Auth-load, puller-creation and clone/pull
// failures stay non-fatal and degrade to the existing checkout or the embedded
// defaults, because those can be transient and a site that keeps serving is
// better than a restart loop.
func bootstrapContent(cfg *config.Config, contentPath string, logger *slog.Logger) (gitops.PullExecutor, string, string, error) {
	repoURL := cfg.Sync.Repo
	branch := cfg.Sync.Branch
	if branch == "" {
		branch = "main"
	}

	dest := contentPath
	if dest == "" {
		dest = "content"
	}

	logger.Info("content bootstrap: cloning repository", "repo", safeRepoURL(repoURL), "branch", branch, "dest", dest)

	authCfg, err := gitops.LoadAuthFromEnv(logger)
	if err != nil {
		logger.Error("content bootstrap: failed to load git auth", "error", err)
		return nil, branch, dest, nil
	}

	// Last line of defence for issue #322: never hand a credential to an
	// unencrypted transport. The check covers a configured token and a
	// username/password embedded in the URL, for http:// and git:// alike, and
	// refuses a value it cannot classify. It runs before any network call.
	if credErr := config.CheckRepoURLCredentials(repoURL, authCfg.Method == gitops.AuthToken); credErr != nil {
		refusal := errors.New(errBootstrapRefusedCredential)
		logger.Error("content bootstrap refused; exiting", "error", refusal)
		return nil, branch, dest, refusal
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
	if err != nil {
		// The two outcomes this reports are opposite, so say which one happened:
		// a failed pull keeps the previous checkout (and the site keeps serving
		// it), a failed first clone leaves only the embedded defaults.
		if _, statErr := os.Stat(filepath.Join(dest, ".git")); statErr == nil {
			logger.Error("content bootstrap: pull failed — serving the existing checkout",
				"repo", safeRepoURL(repoURL), "error", err)
		} else {
			logger.Error("content bootstrap: clone failed — no checkout available, serving embedded defaults",
				"repo", safeRepoURL(repoURL), "error", err)
		}
		return p, branch, dest, nil
	}

	if noCheckout != nil {
		logger.Info("content bootstrap: repository cloned successfully", "repo", safeRepoURL(repoURL), "branch", branch)
	} else {
		logger.Info("content bootstrap: repository already up to date", "repo", safeRepoURL(repoURL), "branch", branch)
	}
	return p, branch, dest, nil
}
