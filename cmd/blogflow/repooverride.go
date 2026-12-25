package main

import (
	"log/slog"

	"github.com/khaines/blogflow/internal/config"
)

// applyRepoOverride applies the --content-repo and --content-branch flags to a
// copy of cfg, validates the repository URL with the same allowlist as
// sync.repo, and logs the development-opt-in warning for the repository the
// process will actually use.
//
// It runs even when neither flag is set, because this is the only place that
// knows the effective repository after the flags: emitting the warning from
// config.Load instead would name the file's value before the flag overrode it,
// and would fire again on every reload.
//
// On refusal it returns (nil, err) so a caller that ignores the error cannot go
// on with a usable config, and cfg itself is never mutated. The caller logs and
// exits; the message is built from fixed text and never contains the URL.
func applyRepoOverride(cfg *config.Config, repo, branch string, logger *slog.Logger) (*config.Config, error) {
	out := *cfg
	if repo != "" {
		if err := config.ValidateRepoURL("--content-repo", repo, cfg.Sync.AllowInsecureRepo); err != nil {
			return nil, err
		}
		out.Sync.Repo = repo
	}
	if branch != "" {
		out.Sync.Branch = branch
	}

	// Exactly one startup warning, keyed on the effective repository: an
	// accepted plaintext or local value is only possible because the opt-in is
	// on, so the class alone is enough to decide.
	config.WarnIfInsecureRepoTransport(logger, "startup", out.Sync.Repo)

	return &out, nil
}

// newReloadHandler builds the config-reload callback main registers. It exists
// so the wiring itself is tested: a reload must update the handlers, log one
// exception warning while the process is still pulling an unencrypted or local
// repository, and warn once per distinct value when a restart-scoped field
// changed. The exception warning is keyed on the running repository only: the
// reloaded opt-in cannot take effect until a restart, so keying on it would go
// silent in exactly the window where the process keeps pulling the old target.
//
// runningServer is what the process read at startup — the listener timeouts, the
// port and health flags, the content security policy, the trusted proxies, and the
// sync strategy with its webhook settings — passed in rather than read back, so
// this package needs no accessor on it.
func newReloadHandler(setConfig func(*config.Config), runningRepo, runningBranch, flagRepo, flagBranch string, runningServer startupServerConfig, logger *slog.Logger) func(*config.Config) {
	if logger == nil {
		logger = slog.Default()
	}
	warnSyncDrift := syncTargetDriftWarner(runningRepo, runningBranch, flagRepo, flagBranch, logger)
	warnStartupDrift := warnStartupServerDrift(runningServer, logger)

	return func(newCfg *config.Config) {
		setConfig(newCfg)
		logger.Info("handlers config updated after reload",
			"site_title", newCfg.Site.Title,
			"base_url", newCfg.Site.BaseURL,
		)
		transportName, insecure := config.WarnIfInsecureRepoTransport(logger, "reload", runningRepo)
		warnSyncDrift(newCfg, transportName, insecure)
		warnStartupDrift(newCfg)
	}
}

// effectiveSyncTarget returns the repository and branch a (re)started process
// would pull from, given the flag values and a loaded config. It is the one
// merge rule: a flag wins over the file, and an empty branch means "main". The
// startup path and the reload-and-restart comparison both use it, so a reload
// can never report a change that a restart would not apply.
func effectiveSyncTarget(flagRepo, flagBranch string, cfg *config.Config) (repo, branch string) {
	repo, branch = cfg.Sync.Repo, cfg.Sync.Branch
	if flagRepo != "" {
		repo = flagRepo
	}
	if flagBranch != "" {
		branch = flagBranch
	}
	if branch == "" {
		branch = "main"
	}
	return repo, branch
}
