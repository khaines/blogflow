// Package main is the entry point for the blogflow blog engine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/gitops"
	blogotel "github.com/khaines/blogflow/internal/otel"
	"github.com/khaines/blogflow/internal/overlayfs"
	"github.com/khaines/blogflow/internal/server"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func versionString() string {
	return fmt.Sprintf("blogflow version %s (commit: %s, built: %s)", version, commit, date)
}

func main() {
	// Subcommands that must run before flag.Parse
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(runHealthcheck(os.Args[2:]))
		case "version":
			fmt.Println(versionString())
			os.Exit(0)
		}
	}

	// CLI flags
	contentPath := flag.String("content", "", "Path to content directory")
	themePath := flag.String("theme", "", "Path to custom theme directory")
	configPath := flag.String("config", "", "Path to config directory")
	port := flag.Int("port", 0, "HTTP port (overrides config)")
	dev := flag.Bool("dev", false, "Development mode (verbose logging)")
	showVersion := flag.Bool("version", false, "Print version and exit")
	contentRepo := flag.String("content-repo", "", "Git repository URL for content bootstrap (https://, ssh:// or user@host:path)")
	contentBranch := flag.String("content-branch", "", "Branch to clone for content bootstrap (default: main)")
	flag.Parse()

	if *showVersion {
		fmt.Println(versionString())
		os.Exit(0)
	}

	// flag.Parse stops at the first argument that is not a flag, and every flag
	// after it keeps its default. Refuse to start, with the exit code of an
	// unknown flag. An argument can be a URL with a credential, so only the
	// position is printed. healthcheck and version are commands only as the
	// first argument.
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %d after the program name: it is not a flag, "+
			"and BlogFlow would ignore every flag after it. There is no serve command. "+
			"Write --dev or --dev=true, not --dev true.\n", len(os.Args)-flag.NArg())
		os.Exit(2)
	}

	// OpenTelemetry (opt-in via OTEL_TRACES_EXPORTER / OTEL_METRICS_EXPORTER env vars)
	otelShutdown, otelErr := blogotel.Init(context.Background(), "blogflow", version, nil)
	if otelErr != nil {
		// Use stderr directly — logger is not yet created.
		fmt.Fprintf(os.Stderr, "otel init error: %v\n", otelErr)
		os.Exit(1)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := otelShutdown(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "otel shutdown error: %v\n", err)
		}
	}()

	// Logger
	logLevel := slog.LevelInfo
	if *dev {
		logLevel = slog.LevelDebug
	}
	handler := blogotel.TraceHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel}))
	logger := slog.New(handler)
	slog.SetDefault(logger)

	logger.Info("blogflow starting", "version", version)

	// 0. The config directory comes first: the configuration cannot be read from a
	// directory that is not there. With --config missing only the environment can
	// say whether the strategy is sidecar, because the built-in default is watch.
	if ensureDirectory(logger, "config", *configPath, os.Getenv("BLOGFLOW_SYNC_STRATEGY") == "sidecar") {
		logger.Warn("config directory did not exist — BlogFlow created it empty and starts without a site.yaml; if git-sync provides this directory, set BLOGFLOW_SYNC_STRATEGY=sidecar",
			"dir", *configPath)
	}

	// 1. Load configuration (2-layer: config → defaults only)
	var configFS fs.FS
	var configOverlay *overlayfs.OverlayFS
	if *configPath != "" {
		var cfgErr error
		configOverlay, cfgErr = overlayfs.NewFromPaths("", "", *configPath, blogflow.Defaults)
		if cfgErr != nil {
			logger.Error("failed to create config overlay", "error", cfgErr)
			os.Exit(1)
		}
		configFS = configOverlay
	} else {
		configFS = blogflow.Defaults
	}

	cfgLoader := config.NewLoader(configFS, config.WithLogger(logger))
	if _, err := cfgLoader.Load(); err != nil {
		logger.Error("failed to load configuration", "error", err)
		os.Exit(1)
	}
	cfg := cfgLoader.Get()

	// CLI flag overrides. applyRepoOverride runs unconditionally: it applies the
	// content flags and emits the one startup warning for the effective
	// repository, whichever source supplied it.
	if *port > 0 {
		// Copy to avoid mutating the atomic-pointer-backed config
		cfgCopy := *cfg
		cfgCopy.Server.Port = *port
		cfg = &cfgCopy
	}
	overridden, overrideErr := applyRepoOverride(cfg, *contentRepo, *contentBranch, logger)
	if overrideErr != nil {
		logger.Error("invalid --content-repo value", "error", overrideErr)
		os.Exit(1)
	}
	cfg = overridden
	logger.Info("configuration loaded", "port", cfg.Server.Port)

	// 1b. The theme and content directories, now that the strategy is known.
	sidecar := cfg.Sync.Strategy == "sidecar"
	ensureDirectory(logger, "theme", *themePath, sidecar)
	ensureDirectory(logger, "content", *contentPath, sidecar)

	// 2. Build overlay FS for content (theme → content → config → defaults). When
	// --content is empty the defaults layer also mounts the defaults' content tree,
	// so a start without flags serves the built-in About page (see contentOverlay).
	contentOverlay, err := contentOverlay(*themePath, *contentPath, *configPath)
	if err != nil {
		logger.Error("failed to create overlay filesystem", "error", err)
		os.Exit(1)
	}
	if _, metricsErr := contentOverlay.WithOptions(overlayfs.WithMetrics(prometheus.DefaultRegisterer)); metricsErr != nil {
		logger.Warn("overlay FS metrics registration failed", "error", metricsErr)
	}
	logger.Info("overlay filesystem initialized", "layers", contentOverlay.LayerCount())
	warnUnfollowedLinks(sidecar, *themePath, *configPath, *contentPath, contentOverlay, logger)

	// 2b. Content bootstrap: clone repo before scanning
	var (
		bootstrapPuller gitops.PullExecutor
		repoBranch      string
		repoDest        string
	)
	if cfg.Sync.Repo != "" {
		var bootstrapErr error
		bootstrapPuller, repoBranch, repoDest, bootstrapErr = bootstrapContent(cfg, *contentPath, logger)
		if bootstrapErr != nil {
			// The refusal is permanent, so exit instead of serving an empty site as
			// Ready. A transient clone or pull failure still degrades (bootstrap
			// logs it and keeps the existing checkout).
			os.Exit(1)
		}
	}

	// 3. Initialize content pipeline
	renderer := content.NewRenderer()
	scanner := content.NewScanner(renderer, cfg.Content.PostsDir, cfg.Content.PagesDir, cfg.Content.SummaryLength, logger)

	idx, err := scanner.Scan(contentOverlay)
	if err != nil {
		logger.Error("failed to scan content", "error", err)
		os.Exit(1)
	}
	logger.Info("content scanned", "posts", len(idx.Posts), "pages", len(idx.Pages))

	// 4. Initialize theme engine
	themeEngine, err := theme.NewEngine(contentOverlay, theme.WithDateLayout(func() string {
		// Read the loader's current snapshot at render time, not at start:
		// there is no CLI flag for content.date_format (flag overrides copy
		// only Server.Port and the repo fields), so the loader's snapshot is
		// the only source, and a reload publishes a new one that the next
		// render picks up. If a flag is ever added, this wiring moves to
		// deps.LoadConfig().
		return cfgLoader.Get().Content.DateFormat
	}))
	if err != nil {
		logger.Error("failed to initialize theme engine", "error", err)
		os.Exit(1)
	}
	logger.Info("theme engine initialized")

	// 6. Create and configure HTTP server
	srv := server.New(cfg, logger)

	// 7. Build handler dependencies
	deps := handlers.NewDeps(cfg, idx, themeEngine)
	// The static homepage reads one file that configuration names, so it gets the
	// resolved-path rule through a view of the overlay root, without the
	// requested-name and directory rules that belong to the /static/ mount (see
	// internal/server.safeStaticFS for which rule lives where).
	homepageFS, homepageErr := contentOverlay.PublicSub(".")
	if homepageErr != nil {
		logger.Warn("homepage overlay view unavailable — the static homepage falls back to the post list",
			"error", homepageErr)
	} else {
		deps.Overlay = homepageFS
	}
	deps.SetSearchEnabled(cfg.Search.Enabled)
	// The feed link follows the value the router is built with, like search:
	// the /feed.xml route is registered once, below, from this same config.
	deps.SetFeedEnabled(cfg.Feed.Enabled)

	// Build the initial search index (when enabled) and publish the
	// content+search snapshot atomically. Disabled search leaves the gen-0
	// content-only snapshot from NewDeps in place.
	if cfg.Search.Enabled {
		publishContentSnapshot(context.Background(), deps, idx, true, cfg.Search, logger)
		logger.Info("search enabled", "route", "GET /search")
	}

	// Wire config reload → handlers: when config changes, update deps atomically.
	//
	// sync.repo and sync.branch are restart-scoped for the sync path: the pull
	// target and the bootstrap clone are fixed at startup. A reload that changes
	// them is applied to the handlers but not to the puller, so say so instead of
	// letting an operator believe deliveries now fetch the new repository. The
	// comparison uses the same merge rule as startup (a flag wins over the file,
	// an empty branch means "main"), so a reload never reports a change that a
	// restart would not apply.
	runningRepo, runningBranch := effectiveSyncTarget(*contentRepo, *contentBranch, cfg)
	// The other startup-scoped values come from the same cfg that server.New and
	// the bootstrap got, flags included, so a reload is compared with what runs.
	running := startupServerConfigFrom(cfg)
	running.portFromFlag = *port > 0
	cfgLoader.OnChange(newReloadHandler(deps.SetConfig, runningRepo, runningBranch, *contentRepo, *contentBranch, running, logger))

	// 7b. The static asset view. PublicSub holds the resolved-path rule; the
	// requested-name, backup-name, regular-file and error-mapping rules are applied by
	// RegisterRoutes through server.safeStaticFS.
	staticFS, fsErr := contentOverlay.PublicSub("static")
	if fsErr != nil {
		logger.Warn("static directory not available — /static/ routes will 404", "error", fsErr)
		staticFS = nil
	}
	var staticScanner *server.StaticScanner
	if staticFS != nil {
		staticScanner = server.NewStaticScanner(contentOverlay, staticFS, logger)
	}

	// 8. Content reloader for sync strategies. A pull, when the strategy has one,
	// runs on the strategy's own worker (gitops.WebhookStrategy / PollStrategy),
	// never on the request path.
	reloader := newContentReloader(scanner, contentOverlay, deps, cfgLoader, themeEngine, logger)
	if staticScanner != nil {
		// The static check runs after a reload that succeeded, never before it.
		reloader = withStaticScan(reloader, staticScanner.Trigger)
	}

	// 9. Initialize and wire the sync strategy. One unconditional call keeps every
	// wiring decision inside buildSyncStrategy, where it is testable.
	syncStrategy, err := buildSyncStrategy(cfg, reloader,
		newSidecarRelinker(contentOverlay, configOverlay, *themePath, *configPath),
		startupRevision(*contentPath, contentOverlay), bootstrapPuller, repoBranch, repoDest, *contentPath, srv.IPResolver(), logger)
	if err != nil {
		logger.Error("failed to create sync strategy", "error", err)
		os.Exit(1)
	}

	// 10. Register routes
	feedHandler := handlers.NewFeedHandler(deps)
	sitemapHandler := handlers.NewSitemapHandler(deps)

	routeOpts := server.RouteOptions{
		HomeHandler:      handlers.HomeHandler(deps),
		ListHandler:      handlers.ListHandler(deps),
		PostsListHandler: handlers.PostsListHandler(deps),
		PostHandler:      handlers.PostHandler(deps),
		PageHandler:      handlers.PageHandler(deps),
		TagHandler:       handlers.TagHandler(deps),
		FeedHandler:      feedHandler.ServeHTTP,
		SitemapHandler:   sitemapHandler.ServeHTTP,
		StaticFS:         staticFS,
	}
	if cfg.Search.Enabled {
		routeOpts.SearchHandler = handlers.SearchHandler(deps)
	}
	if ws, ok := syncStrategy.(*gitops.WebhookStrategy); ok {
		routeOpts.WebhookHandler = ws.Handler()
	}
	srv.RegisterRoutes(routeOpts)
	srv.SetContentChecker(deps)

	// Report what /static/ refuses: once now, and once after each content reload.
	// It runs in the background so it never delays startup or readiness.
	if staticScanner != nil {
		staticScanner.Trigger()
	}

	// 11. Start sync strategy (non-fatal: a blog with embedded defaults has nothing to watch)
	syncCtx, syncCancel := context.WithCancel(context.Background())
	defer syncCancel()
	if err := syncStrategy.Start(syncCtx); err != nil {
		logger.Warn("sync strategy disabled — content will not auto-reload",
			"strategy", syncStrategy.Name(), "reason", err)
	} else {
		logger.Info("sync strategy started", "strategy", syncStrategy.Name())
	}

	// 12. Graceful shutdown on SIGINT/SIGTERM
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		sig := <-sigCh
		logger.Info("shutdown signal received", "signal", sig)

		srv.SetReady(false)

		syncCancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if stopErr := syncStrategy.Stop(stopCtx); stopErr != nil {
			logger.Error("sync strategy stop error", "error", stopErr)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Shutdown shuts down both the main and ops servers.
		if err := srv.Shutdown(ctx); err != nil {
			logger.Error("shutdown error", "error", err)
		}
	}()

	// 13. Start server and mark ready after bind confirmation
	logger.Info("server starting", "addr", fmt.Sprintf(":%d", cfg.Server.Port))

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	// Start ops server on its dedicated port (no-op when no ops port is configured).
	opsErrCh := make(chan error, 1)
	go func() {
		opsErrCh <- srv.StartOps()
	}()

	// opsStartCh mirrors opsErrCh only when a separate ops
	// port is configured.  A nil channel is never selected, so the
	// readiness wait below naturally ignores it when no ops port is set
	// (where StartOps returns nil immediately).
	var opsStartCh <-chan error
	var opsReadyCh <-chan struct{}
	if cfg.Server.EffectiveOpsPort() > 0 {
		opsStartCh = opsErrCh
		opsReadyCh = srv.OpsReady()
	}

	// Wait for both listeners to bind before the process reports ready: a
	// failed ops bind exits 1 through the same path as before, but never
	// after a "server ready" line. Without an ops port the ops channels are
	// nil and nothing changes.
	if err := waitUntilReady(srv.Ready(), opsReadyCh, errCh, opsStartCh, 5*time.Second); err != nil {
		var failure *startFailure
		if errors.As(err, &failure) {
			logger.Error(failure.what.Error(), "error", failure.err)
			os.Exit(1)
		}
		logger.Error(err.Error())
		os.Exit(1)
	}
	srv.SetReady(true)
	logger.Info("server ready")

	// Wait for both servers to finish (shutdown or error).
	// Using a select ensures that an ops-server failure (e.g. port
	// conflict) is detected immediately rather than going unnoticed until
	// the main server shuts down.
	for errCh != nil || opsErrCh != nil {
		select {
		case err := <-errCh:
			errCh = nil
			if err != nil {
				logger.Error("server error", "error", err)
				os.Exit(1)
			}
		case err := <-opsErrCh:
			opsErrCh = nil
			if err != nil {
				logger.Error("ops server error", "error", err)
				os.Exit(1)
			}
		}
	}
	logger.Info("server stopped")
}

// Sentinel startup failures of waitUntilReady. The two listener sentinels wrap
// the listener's own error (which may be nil, as the pre-#508 select logged
// it); errReadyTimeout carries no error field, as before.
var (
	errServerFailed    = errors.New("server failed to start")
	errOpsServerFailed = errors.New("ops server failed to start")
	errReadyTimeout    = errors.New("server did not become ready within timeout")
)

// startFailure is a listener that failed to start: what is the sentinel main
// logs the message of, and err is the error the listener's channel carried
// (possibly nil).
type startFailure struct {
	what error
	err  error
}

func (f *startFailure) Error() string { return f.what.Error() }

// Unwrap returns the sentinel, so errors.Is separates the two listener
// failures from the timeout.
func (f *startFailure) Unwrap() error { return f.what }

// bindingError is one listener's error channel together with the sentinel a
// value from it is wrapped in. A zero bindingError has a nil channel, which a
// select never takes, so a stage that waits on one error channel passes a
// single element.
type bindingError struct {
	sentinel error
	ch       <-chan error
}

// waitBinding waits for one listener to bind, sharing the startup deadline.
// It returns nil when ready closes, the first sentinel-wrapped value any of
// errs delivers (a nil value included, as the pre-#508 select treated it), or
// errReadyTimeout when deadline fires first. waitUntilReady calls it twice —
// once for the public listener, once for the ops listener — with the same
// deadline, so the two stages cannot drift into different time budgets. #508
func waitBinding(ready <-chan struct{}, errs []bindingError, deadline <-chan time.Time) error {
	if len(errs) == 1 {
		select {
		case <-ready:
			return nil
		case <-deadline:
			return errReadyTimeout
		case err := <-errs[0].ch:
			return &startFailure{what: errs[0].sentinel, err: err}
		}
	}
	select {
	case <-ready:
		return nil
	case <-deadline:
		return errReadyTimeout
	case err := <-errs[0].ch:
		return &startFailure{what: errs[0].sentinel, err: err}
	case err := <-errs[1].ch:
		return &startFailure{what: errs[1].sentinel, err: err}
	}
}

// waitUntilReady blocks until both configured listeners are bound, one fails
// to start, or timeout elapses — one shared deadline for the whole wait.
// "server ready" is reported only when it returns nil: with an ops port set,
// the ops listener must be bound (or its failure seen) before the process
// reports ready, so a restart loop can never log ready for a process whose
// ops port failed to bind. #508
//
// publicErr and opsErr carry the listeners' own errors (buffered, cap 1); a
// value from either channel in the startup window is a failure, as the
// pre-#508 select treated it, including nil. opsReady and opsErr are nil when
// no ops port is configured: the wait then ends when the public listener is
// bound, exactly as before. Both stages are waitBinding, so the ops listener's
// error branch — the real-world ordering where the public listener binds first
// and the ops bind fails a moment later — is the same code the readiness tests
// pin.
func waitUntilReady(publicReady, opsReady <-chan struct{}, publicErr, opsErr <-chan error, timeout time.Duration) error {
	deadline := time.After(timeout)
	// Stage 1: the public listener. An ops bind failure that arrives now is
	// caught here too, exactly as the single pre-#508 select caught it.
	if err := waitBinding(publicReady, []bindingError{
		{errServerFailed, publicErr},
		{errOpsServerFailed, opsErr},
	}, deadline); err != nil {
		return err
	}
	if opsReady == nil && opsErr == nil {
		return nil // no ops port: the public listener alone is what waits
	}
	// Stage 2: the public listener is bound; wait for the ops listener on the
	// same deadline. This is the ordering #508 is about: a failed ops bind is
	// seen before the process reports ready, never after.
	return waitBinding(opsReady, []bindingError{
		{errOpsServerFailed, opsErr},
	}, deadline)
}

// contentOverlay builds the content overlay: the theme, content and config
// layers over the defaults layer (overlayfs.NewFromPaths). When --content is
// empty, the defaults layer is a nested overlay that mounts the defaults'
// content tree above the embedded defaults, so a start without flags serves
// the built-in About page at /pages/about. To the outer overlay the nested
// overlay is one layer named "defaults", and the operator layers still come
// first. When --content is set, the embedded defaults pass through unchanged:
// the defaults' content tree is not mounted at the overlay root, so with the
// default posts and pages directories the scanner does not walk the built-in
// page and a site with content of its own does not show it; a
// content.pages_dir that names content/pages reaches the file in the defaults
// layer.
func contentOverlay(themePath, contentPath, configPath string) (*overlayfs.OverlayFS, error) {
	defaults := fs.FS(blogflow.Defaults)
	if contentPath == "" {
		sub, err := fs.Sub(blogflow.Defaults, "content")
		if err != nil {
			return nil, fmt.Errorf("embedded content defaults: %w", err)
		}
		defaults = overlayfs.NewOverlayFS(sub, blogflow.Defaults)
	}
	return overlayfs.NewFromPaths(themePath, contentPath, configPath, defaults)
}

// ensureDirectory makes a directory the run was given exist, and reports whether
// it created it.
//
// With the sidecar strategy it creates none of them: git-sync creates the link in
// --content, and a real directory in its place stops git-sync from publishing. A
// missing one is an ERROR that names it, and the process exits. Every other
// strategy creates it.
//
// A stat error other than "no such file or directory", such as a permission
// error, is left to the code that reads the directory: that error names the
// fault, and creating a directory would fail for the same reason.
func ensureDirectory(logger *slog.Logger, flagName, dir string, sidecar bool) (created bool) {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(dir); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if !sidecar {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			logger.Error("could not create required directory", "path", dir, "error", err)
			os.Exit(1)
		}
		return true
	}
	message := flagName + " directory not found — BlogFlow does not create it with the sidecar strategy"
	hint := "if git-sync creates this directory, start BlogFlow after the first sync; otherwise create it yourself"
	if flagName == "content" {
		message = "content directory not found — git-sync must create it before BlogFlow starts"
		hint = "in Kubernetes, run git-sync with --one-time in an init container; elsewhere, start BlogFlow again when the directory exists"
	}
	logger.Error(message, "dir", dir, "strategy", "sidecar", "hint", hint)
	os.Exit(1)
	return false
}
