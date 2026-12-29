package main

import (
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// buildSyncStrategy constructs the configured sync strategy and wires into it
// everything that depends on startup state: the shared git puller (reused from
// bootstrap so a second set of credentials is never loaded), the watch
// directories, and the webhook worker's pull target.
//
// It is the only place those decisions are made, so main() has no branching of
// its own and every arm is testable. The arms are:
//
//	webhook + repo + puller + --content   -> pulls before rescanning, also on
//	                                         sync.poll_interval when it is set
//	webhook + repo + no puller            -> Warn: deliveries only rescan the local disk
//	webhook + repo + no --content         -> Error: a pull would land outside the served overlay
//	webhook + no repo                     -> untouched (deliveries rescan the local disk)
//	poll + repo + puller + --content      -> pulls on its interval
//	poll + repo + no puller / no --content-> Warn / Error, as above
//	watch                                 -> watches --content when it is set
//	sidecar + --content                   -> follows the git-sync links in --content,
//	                                         --theme and --config, relinking before each
//	                                         reload (see newSidecarRelinker)
//	sidecar + no --content                -> Error: git-sync's link is not served or followed
//
// The "no --content" arms cannot be reached from main: bootstrapContent
// refuses a start with a repository and no --content before the strategy is
// built. They stay as guards for direct callers of buildSyncStrategy.
func buildSyncStrategy(
	cfg *config.Config,
	reloader gitops.ContentReloader,
	relinker gitops.ContentRelinker,
	startRevision string,
	puller gitops.PullExecutor,
	branch, dest, contentPath string,
	resolver gitops.IPResolver,
	logger *slog.Logger,
) (gitops.Strategy, error) {
	if logger == nil {
		logger = slog.Default()
	}

	strategy, err := gitops.NewStrategy(&cfg.Sync, reloader, logger, resolver)
	if err != nil {
		return nil, err
	}

	switch s := strategy.(type) {
	case *gitops.WatchStrategy:
		warnIgnoredPollInterval(cfg, "after the start, BlogFlow does not pull; it reacts to file changes in the content directory", logger)
		if contentPath != "" {
			s.SetDirs(contentPath)
		}
	case *gitops.WebhookStrategy:
		warnWebhookAllowlistWithoutProxy(cfg, logger)
		if p := wirePullTarget(cfg, puller, branch, dest, contentPath, logger); p != nil {
			s.SetPuller(p, cfg.Sync.Repo, branch, dest)
			warnBranchFilterMismatch(cfg, branch, logger)
		} else {
			warnIgnoredPollInterval(cfg, "BlogFlow does not pull from git: sync.repo or --content is not set, or the git credentials could not be loaded", logger)
		}
	case *gitops.PollStrategy:
		if p := wirePullTarget(cfg, puller, branch, dest, contentPath, logger); p != nil {
			s.SetPuller(p, cfg.Sync.Repo, branch, dest)
		}
	case *gitops.SidecarStrategy:
		warnIgnoredPollInterval(cfg, "git-sync decides when to pull; set its --period instead", logger)
		if contentPath == "" {
			logger.Error("sync will not follow git-sync — --content is not set, so the site does not show your content; set --content to git-sync's link (for example --content=/data/content/current)",
				"strategy", "sidecar")
			break
		}
		s.SetDir(contentPath)
		s.SetRelinker(relinker, startRevision)
	}

	return strategy, nil
}

// warnIgnoredPollInterval says, once at startup, that a set sync.poll_interval
// starts no pull in this process, so an operator does not wait for one.
func warnIgnoredPollInterval(cfg *config.Config, effect string, logger *slog.Logger) {
	if cfg.Sync.PollInterval == "" {
		return
	}
	logger.Warn("sync.poll_interval is ignored",
		"strategy", cfg.Sync.Strategy,
		"poll_interval", cfg.Sync.PollInterval,
		"effect", effect,
	)
}

// The two effects of a branch_filter that differs from the branch BlogFlow
// pulls, one per setup. The deployment guide carries the operator rule and
// quotes both; syncstrategy_test.go asserts them verbatim.
const (
	branchFilterNoPullEffect   = "a push to the pulled branch starts no pull, so the site shows it only after a restart or a delivery that starts a pull"
	branchFilterIntervalEffect = "a push to the pulled branch starts no pull; BlogFlow picks it up on the next pull on sync.poll_interval that succeeds, which can be more than one interval later"
)

// warnBranchFilterMismatch says, once at startup, that the webhook branch
// filter is set and differs from the branch BlogFlow pulls: a push to the
// pulled branch then starts no pull. It runs only where a puller is wired;
// the no-pull arms already warn through wirePullTarget, and with no repo
// there is no sync.branch to differ from.
func warnBranchFilterMismatch(cfg *config.Config, branch string, logger *slog.Logger) {
	filter := cfg.Sync.Webhook.BranchFilter
	if filter == "" || filter == branch {
		return
	}

	effect := branchFilterNoPullEffect
	if cfg.Sync.PollInterval != "" {
		effect = branchFilterIntervalEffect
	}
	logger.Warn("sync.webhook.branch_filter differs from the branch BlogFlow pulls",
		"strategy", cfg.Sync.Strategy,
		"branch_filter", filter,
		"branch", branch,
		"effect", effect,
	)
}

// webhookAllowlistHint is a hint: a direct connection is correct as it is.
const webhookAllowlistHint = "correct if your Git provider connects to BlogFlow directly; behind a proxy, allowed_ips is compared with the proxy's address, so the list refuses every delivery or, if it contains that address, admits everyone who comes through the proxy. List the proxy in server.trusted_proxy_cidrs. If you cannot, put the proxy's address in allowed_ips and limit the webhook path at the proxy. See Client IP resolution in the deployment guide"

// warnWebhookAllowlistWithoutProxy logs one WARN at startup when a webhook
// allowlist is set and no proxy is trusted: behind a proxy the list then refuses
// every delivery or admits everyone the proxy forwards.
func warnWebhookAllowlistWithoutProxy(cfg *config.Config, logger *slog.Logger) {
	if cfg.Sync.Strategy != "webhook" || len(cfg.Sync.Webhook.AllowedIPs) == 0 || len(cfg.Server.TrustedProxyCIDRs) > 0 {
		return
	}

	logger.Warn("webhook allowed_ips without a trusted proxy", "hint", webhookAllowlistHint)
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
		// while every sync still reported success. main cannot reach this arm:
		// bootstrapContent refuses that start first. It stays as a guard for
		// direct callers of buildSyncStrategy.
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

// startupRevision is the commit hash of the checkout that the startup scan read.
// It comes from the directory the content layer serves, so a switch after the
// scan cannot make the start line name a commit whose posts are not online.
func startupRevision(contentPath string, ofs *overlayfs.OverlayFS) string {
	if contentPath == "" || ofs == nil {
		return ""
	}
	return overlayfs.CheckoutRevision(contentPath, ofs.LayerDir("content"))
}

// newSidecarRelinker returns the relinker for the sidecar strategy: it points
// every directory layer that a git-sync link feeds at the directory its
// configured path leads to now. Theme and config are relinked first and
// content last, so a failure in either never moves the content layer and no
// reload runs: the first error stops the walk. The two config steps are
// separate layers over one directory, so the first may move before the
// second fails; both steps read the same path.
// The returned dir is the content layer's; changed is the OR of the relinks
// that completed, so the tick after a partial failure still reloads.
//
// A layer whose flag is not set is not asked for: NewFromPaths omits it, and
// RelinkLayer would refuse the name. configOverlay is the configuration's own
// overlay, the one cfgLoader reads site.yaml through; it is relinked alongside
// the content overlay's config layer, which serves the files that configuration
// names per request (the static: homepage among them).
//
// Exactly one goroutine may call the returned function: the sidecar strategy's
// loop. A relink that lands while a reload is reading the layers would be
// reported as unchanged by the next check and never applied.
func newSidecarRelinker(contentOverlay, configOverlay *overlayfs.OverlayFS, themePath, configPath string) gitops.ContentRelinker {
	type step struct {
		overlay *overlayfs.OverlayFS
		name    string
		flag    string
	}
	var steps []step
	if themePath != "" {
		steps = append(steps, step{contentOverlay, "theme", "--theme"})
	}
	if configPath != "" && configOverlay != nil {
		steps = append(steps,
			step{contentOverlay, "config", "--config"},
			step{configOverlay, "config", "--config"},
		)
	}
	steps = append(steps, step{contentOverlay, "content", "--content"})

	return func() (string, bool, error) {
		changed := false
		for _, s := range steps {
			_, ch, err := s.overlay.RelinkLayer(s.name)
			if err != nil {
				return contentOverlay.LayerDir("content"), changed, &gitops.LayerRelinkError{Flag: s.flag, Err: err}
			}
			changed = changed || ch
		}
		return contentOverlay.LayerDir("content"), changed, nil
	}
}

// warnUnfollowedLinks says which paths keep the directory they have at startup,
// so that an operator does not wait for a switch that is not followed.
//
// With --content set, the sidecar strategy follows the git-sync links in
// --theme and --config too (newSidecarRelinker), so those paths are not
// reported. Without --content no relinker is wired and nothing is followed,
// so a theme or config directory that goes through a checkout is reported.
// For --content, a link is reported when the path leads to no checkout,
// because no switch of it would be followed.
func warnUnfollowedLinks(sidecar bool, themePath, configPath, contentPath string, ofs *overlayfs.OverlayFS, logger *slog.Logger) {
	if !sidecar {
		return
	}
	if contentPath == "" {
		for _, p := range []struct{ flag, dir string }{{"--theme", themePath}, {"--config", configPath}} {
			if p.dir == "" || !throughCheckout(p.dir) {
				continue
			}
			logger.Warn("git-sync updates are not followed for this directory — restart BlogFlow after each update, or move the directory out of the git-sync checkout",
				"flag", p.flag, "dir", p.dir)
		}
		return
	}
	if startupRevision(contentPath, ofs) != "" || !throughLink(contentPath) {
		return
	}
	logger.Warn("links in the --content path are read only at startup — they do not lead to a git-sync checkout; if you switch one, restart BlogFlow, or the old content stays online, including removed posts",
		"dir", contentPath)
}

// throughCheckout reports whether p resolves through a link to a checkout.
func throughCheckout(p string) bool {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	return overlayfs.CheckoutRevision(p, resolved) != ""
}

// throughLink reports whether p, or a directory above it, is a link.
func throughLink(p string) bool {
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return false
	}
	return resolved != filepath.Clean(abs)
}
