// Package main is the entry point for the blogflow blog engine.
package main

import (
	"context"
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
	contentRepo := flag.String("content-repo", "", "Git repository URL for content bootstrap")
	contentBranch := flag.String("content-branch", "", "Branch to clone for content bootstrap (default: main)")
	flag.Parse()

	if *showVersion {
		fmt.Println(versionString())
		os.Exit(0)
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

	// 0. Ensure content/theme/config directories exist (bootstrap may create them later)
	for _, dir := range []string{*contentPath, *themePath, *configPath} {
		if dir != "" {
			if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
				logger.Error("could not create required directory", "path", dir, "error", mkErr)
				os.Exit(1)
			}
		}
	}

	// 1. Build overlay FS for content (4-layer: theme → content → config → defaults)
	contentOverlay, err := overlayfs.NewFromPaths(*themePath, *contentPath, *configPath, blogflow.Defaults)
	if err != nil {
		logger.Error("failed to create overlay filesystem", "error", err)
		os.Exit(1)
	}
	if _, metricsErr := contentOverlay.WithOptions(overlayfs.WithMetrics(prometheus.DefaultRegisterer)); metricsErr != nil {
		logger.Warn("overlay FS metrics registration failed", "error", metricsErr)
	}
	logger.Info("overlay filesystem initialized", "layers", contentOverlay.LayerCount())

	// 2. Load configuration (2-layer: config → defaults only)
	var configFS fs.FS
	if *configPath != "" {
		configOverlay, cfgErr := overlayfs.NewFromPaths("", "", *configPath, blogflow.Defaults)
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

	// CLI flag overrides
	if *port > 0 {
		// Copy to avoid mutating the atomic-pointer-backed config
		cfgCopy := *cfg
		cfgCopy.Server.Port = *port
		cfg = &cfgCopy
	}
	if *contentRepo != "" || *contentBranch != "" {
		cfgCopy := *cfg
		if *contentRepo != "" {
			cfgCopy.Sync.Repo = *contentRepo
		}
		if *contentBranch != "" {
			cfgCopy.Sync.Branch = *contentBranch
		}
		cfg = &cfgCopy
	}
	logger.Info("configuration loaded", "port", cfg.Server.Port, "theme", cfg.Theme.Name)

	// 2b. Content bootstrap: clone repo before scanning
	var (
		bootstrapPuller *gitops.Puller
		repoBranch      string
		repoDest        string
	)
	if cfg.Sync.Repo != "" {
		bootstrapPuller, repoBranch, repoDest = bootstrapContent(cfg, *contentPath, logger)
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
	themeEngine, err := theme.NewEngine(contentOverlay)
	if err != nil {
		logger.Error("failed to initialize theme engine", "error", err)
		os.Exit(1)
	}
	logger.Info("theme engine initialized")

	// 5. Initialize render cache (if enabled)
	var renderCache *content.Cache
	if cfg.Cache.Enabled {
		renderCache = content.NewCache(cfg.Cache)
		logger.Info("render cache initialized", "max_entries", cfg.Cache.MaxEntries, "ttl", cfg.Cache.TTL)
	}

	// 6. Create and configure HTTP server
	srv := server.New(cfg, logger)

	// 7. Build handler dependencies
	deps := handlers.NewDeps(cfg, idx, themeEngine)
	deps.Overlay = contentOverlay
	deps.SetSearchEnabled(cfg.Search.Enabled)

	// Build the initial search index (when enabled) and publish the
	// content+search snapshot atomically. Disabled search leaves the gen-0
	// content-only snapshot from NewDeps in place.
	if cfg.Search.Enabled {
		publishContentSnapshot(context.Background(), deps, idx, true, cfg.Search, logger)
		logger.Info("search enabled", "route", "GET /search")
	}

	// Wire config reload → handlers: when config changes, update deps atomically
	cfgLoader.OnChange(func(newCfg *config.Config) {
		deps.SetConfig(newCfg)
		logger.Info("handlers config updated after reload",
			"site_title", newCfg.Site.Title,
			"base_url", newCfg.Site.BaseURL,
		)
	})

	// 8. Content reloader for sync strategies
	reloader := newContentReloader(scanner, contentOverlay, deps, renderCache, cfgLoader, themeEngine, logger)

	// 9. Initialize sync strategy
	syncStrategy, err := gitops.NewStrategy(&cfg.Sync, reloader, logger, srv.IPResolver())
	if err != nil {
		logger.Error("failed to create sync strategy", "error", err)
		os.Exit(1)
	}

	// Wire up content directory for file-watching sync
	if ws, ok := syncStrategy.(*gitops.WatchStrategy); ok && *contentPath != "" {
		ws.SetDirs(*contentPath)
	}

	// Wire up puller for poll sync (reuse bootstrap's Puller to avoid duplicate auth)
	if ps, ok := syncStrategy.(*gitops.PollStrategy); ok && cfg.Sync.Repo != "" {
		if bootstrapPuller != nil {
			ps.SetPuller(bootstrapPuller, cfg.Sync.Repo, repoBranch, repoDest)
		} else {
			logger.Warn("poll sync not activated — git puller unavailable (check auth config)")
		}
	}

	// 10. Register routes
	staticFS, fsErr := fs.Sub(contentOverlay, "static")
	if fsErr != nil {
		logger.Warn("static directory not available — /static/ routes will 404", "error", fsErr)
		staticFS = nil
	}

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
		ws.SetTrustedProxyCIDRs(cfg.Server.TrustedProxyCIDRs)
		ws.SetConfigSource(newWebhookConfigSource(cfgLoader))
		ws.SetSecretSource(newWebhookSecretSource(logger))
		logWebhookSecretSource(logger)
		routeOpts.WebhookHandler = ws.Handler()
	}
	srv.RegisterRoutes(routeOpts)
	srv.SetContentChecker(deps)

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
	// readiness select below naturally ignores it when no ops port is set
	// (where StartOps returns nil immediately).
	var opsStartCh <-chan error
	if cfg.Server.EffectiveOpsPort() > 0 {
		opsStartCh = opsErrCh
	}

	// Wait for listener to bind or an immediate failure
	select {
	case err := <-errCh:
		logger.Error("server failed to start", "error", err)
		os.Exit(1)
	case err := <-opsStartCh:
		logger.Error("ops server failed to start", "error", err)
		os.Exit(1)
	case <-srv.Ready():
		srv.SetReady(true)
		logger.Info("server ready")
	case <-time.After(5 * time.Second):
		logger.Error("server did not become ready within timeout")
		os.Exit(1)
	}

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

// newWebhookConfigSource returns the function the webhook strategy calls on
// every delivery to resolve its non-secret settings (allowed_ips,
// allowed_events, branch_filter, max_body_size). They come from the config
// loader, so a config reload takes effect without a restart.
//
// rate_limit and the route path stay startup-scoped: the per-IP buckets and the
// registered route cannot change under a running handler.
func newWebhookConfigSource(loader *config.Loader) func() config.WebhookConfig {
	return func() config.WebhookConfig {
		return loader.Get().Sync.Webhook
	}
}

// newWebhookSecretSource returns the function the webhook strategy calls on
// every delivery that presents a signature, so the HMAC secret is re-read from
// BLOGFLOW_WEBHOOK_SECRET or the file named by BLOGFLOW_WEBHOOK_SECRET_FILE.
// That is what lets a mounted secret file be rotated without a restart or a
// reload trigger — with a frozen secret, the retired secret would have to sign
// the delivery that switches to the new one.
//
// A read error is surfaced to the handler, which fails closed (503, logged) so a
// secret that was rotated away is never still trusted; GitHub retries the
// delivery, so recovery is automatic once the file is readable again.
func newWebhookSecretSource(logger *slog.Logger) gitops.SecretSource {
	return func() (string, bool, error) {
		return config.ReadWebhookSecret(logger)
	}
}

// logWebhookSecretSource records where the webhook secret comes from at startup
// and nudges operators towards the file-based form when it is supplied as a
// plain environment variable (readable via /proc/<pid>/environ by anything
// sharing the PID namespace).
func logWebhookSecretSource(logger *slog.Logger) {
	if path, ok := os.LookupEnv(config.WebhookSecretFileEnvVar); ok && path != "" {
		logger.Info("webhook secret read from file", "path", path)
		return
	}
	if _, ok := os.LookupEnv(config.WebhookSecretEnvVar); ok {
		logger.Warn("webhook secret comes from an environment variable, which is readable via /proc/<pid>/environ; " +
			"mount it as a 0400 file and set " + config.WebhookSecretFileEnvVar + " instead")
	}
}
