package main

import (
	"log/slog"
	"sync"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
)

// buildSyncStrategy constructs the configured sync strategy and wires into it
// everything that depends on startup state: the shared git puller (reused from
// bootstrap so a second set of credentials is never loaded), the watch
// directories, and the webhook worker's pull target.
//
// It is the only place those decisions are made, so main() has no branching of
// its own and every arm is testable. The arms are:
//
//	webhook + repo + puller + --content   -> pulls before rescanning
//	webhook + repo + no puller            -> Warn: deliveries only rescan the local disk
//	webhook + repo + no --content         -> Error: a pull would land outside the served overlay
//	webhook + no repo                     -> untouched (deliveries rescan the local disk)
//	poll + repo + puller + --content      -> pulls on its interval
//	poll + repo + no puller / no --content-> Warn / Error, as above
//	watch                                 -> watches --content when it is set
//	sidecar                               -> untouched (the sidecar owns the pull)
func buildSyncStrategy(
	cfg *config.Config,
	reloader gitops.ContentReloader,
	puller gitops.PullExecutor,
	branch, dest, contentPath string,
	resolver gitops.IPResolver,
	logger *slog.Logger,
) (gitops.Strategy, error) {
	if logger == nil {
		logger = slog.Default()
	}

	// sync.poll_interval is only meaningful for strategy: poll. Every other
	// strategy runs exactly one mechanism, so a configured interval is silently
	// ignored — say so once, at startup, rather than let an operator believe the
	// other replicas converge.
	if cfg.Sync.PollInterval != "" && cfg.Sync.Strategy != "poll" {
		logger.Warn("sync.poll_interval is ignored with this sync strategy — only the pod that receives a delivery updates; use the sidecar strategy for multiple replicas",
			"strategy", cfg.Sync.Strategy,
			"poll_interval", cfg.Sync.PollInterval,
		)
	}

	strategy, err := gitops.NewStrategy(&cfg.Sync, reloader, logger, resolver)
	if err != nil {
		return nil, err
	}

	switch s := strategy.(type) {
	case *gitops.WatchStrategy:
		if contentPath != "" {
			s.SetDirs(contentPath)
		}
	case *gitops.WebhookStrategy:
		if p := wirePullTarget(cfg, puller, branch, dest, contentPath, logger); p != nil {
			s.SetPuller(p, cfg.Sync.Repo, branch, dest)
		}
	case *gitops.PollStrategy:
		if p := wirePullTarget(cfg, puller, branch, dest, contentPath, logger); p != nil {
			s.SetPuller(p, cfg.Sync.Repo, branch, dest)
		}
	}

	return strategy, nil
}

// wirePullTarget decides whether a strategy may pull. It returns the puller to
// use, or nil when the strategy must not pull, logging why at startup. Every
// no-pull arm is a loud degrade, so an operator can tell "nothing to pull" from
// "pulling but not serving" from logs alone.
func wirePullTarget(
	cfg *config.Config,
	puller gitops.PullExecutor,
	branch, dest, contentPath string,
	logger *slog.Logger,
) gitops.PullExecutor {
	if cfg.Sync.Repo == "" {
		return nil
	}
	if puller == nil {
		logger.Warn("sync will not pull from git — git puller unavailable (check auth config)",
			"strategy", cfg.Sync.Strategy,
			"effect", noPullEffect(cfg.Sync.Strategy),
		)

		return nil
	}
	if contentPath == "" {
		// The served overlay only has a content layer when --content is set; a
		// pull into the working directory would be fetched and then never served,
		// while every sync still reported success.
		logger.Error("sync will not pull from git — --content is not set, so a pulled checkout would not be served; set --content to the content volume (for example --content=/data/content)",
			"strategy", cfg.Sync.Strategy,
			"effect", noPullEffect(cfg.Sync.Strategy),
			"repo", safeRepoURL(cfg.Sync.Repo),
			"dest", dest,
		)

		return nil
	}

	logger.Info(cfg.Sync.Strategy+" sync will pull from git",
		"repo", safeRepoURL(cfg.Sync.Repo), "branch", branch, "dest", dest)

	return puller
}

// noPullEffect says what an operator loses when a strategy cannot pull. The
// wording differs because the strategies fail differently: a webhook deployment
// stops receiving pushes, a poll deployment stops polling.
func noPullEffect(strategy string) string {
	switch strategy {
	case "poll":
		return "periodic pulls are disabled; the site only changes when the content directory does"
	case "webhook":
		return "deliveries only rescan the local disk, so a push never reaches the site"
	default:
		return "the site only changes when the content directory does"
	}
}

// syncTargetDriftWarner reports, once per distinct configured value, that a hot
// reload changed a sync field the running process cannot apply. The pull target is
// captured at startup; only a restart re-points it.
//
// The comparison applies the same merge rule as startup to the reloaded config
// (a flag wins over the file and an empty branch means "main"), so a difference
// here is exactly what a restart would change. With --content-repo or --content-branch set, the flag still wins
// after a restart, so a file value that differs — or is missing — is not drift and
// is not reported. The transport arguments annotate the line when the repository
// the process is still pulling is unencrypted or local; the exception warning
// logged immediately before this one carries the same transport.
func syncTargetDriftWarner(runningRepo, runningBranch, flagRepo, flagBranch string, logger *slog.Logger) func(*config.Config, string, bool) {
	var mu sync.Mutex
	reported := make(map[string]bool)

	return func(newCfg *config.Config, transportName string, insecure bool) {
		mu.Lock()
		defer mu.Unlock()

		repo, branch := effectiveSyncTarget(flagRepo, flagBranch, newCfg)

		if repo != runningRepo {
			key := "repo\x00" + repo
			if !reported[key] {
				reported[key] = true
				args := []any{
					"running_repo", safeRepoURL(runningRepo),
					"config_repo", safeRepoURL(repo),
				}
				if insecure {
					args = append(args, "running_transport", transportName)
				}
				logger.Warn("sync.repo change ignored until restart — the pull target is fixed at startup", args...)
			}
		}

		if branch != runningBranch {
			key := "branch\x00" + branch
			if !reported[key] {
				reported[key] = true
				args := []any{
					"running_branch", runningBranch,
					"config_branch", branch,
				}
				logger.Warn("sync.branch change ignored until restart — the pull target is fixed at startup", args...)
			}
		}
	}
}
