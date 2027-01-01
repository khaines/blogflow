package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/gitops"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// publishContentSnapshot builds the search index (when buildSearch is true) for
// a content generation and publishes the content+search snapshot atomically via
// deps. Content and search always share one generation, so a query never mixes
// generations. When buildSearch is false the snapshot's Search is nil and the
// /search route (if it exists) returns 503 until a build is published.
//
// buildSearch reflects the router-build value of search.enabled (fixed for the
// process lifetime), not the possibly-reloaded config value; searchCfg supplies
// the reloadable tunables (caps, limits) for this generation.
func publishContentSnapshot(
	ctx context.Context,
	deps *handlers.Deps,
	idx *content.Index,
	buildSearch bool,
	searchCfg config.SearchConfig,
	logger *slog.Logger,
) {
	gen := deps.NextGeneration()
	if !buildSearch {
		deps.SetSnapshot(gen, idx, nil)
		return
	}

	var oldBytes int64
	if prev := deps.LoadSearch(); prev != nil {
		oldBytes = prev.LogicalBytes()
	}

	start := time.Now()
	si := buildSearchIndexSafe(ctx, idx, searchCfg, gen, logger)
	dur := time.Since(start)

	// A nil index means the build failed (panicked). Publish the new content
	// with Search=nil so the site keeps serving; the registered /search route
	// then returns 503 until a later successful rebuild (design §2.3, §3.2 #15).
	if si == nil {
		deps.SetSnapshot(gen, idx, nil)
		search.RecordRebuildFailure(gen, dur)
		return
	}

	// Publish first so search becomes queryable, then record metrics.
	deps.SetSnapshot(gen, idx, si)
	search.ObserveRebuild(si, dur, si.LogicalBytes()+oldBytes)

	if si.Truncated() {
		logger.Warn("search index truncated",
			"reason", si.TruncationReason(),
			"indexed_docs", si.DocCount(),
			"max_docs", searchCfg.MaxDocs,
			"max_tokens", searchCfg.MaxTokens,
			"max_index_bytes", searchCfg.MaxIndexBytes,
		)
	}
	logger.Info("search index rebuilt",
		"generation", gen,
		"posts", si.DocCount(),
		"tokens", si.TokenCount(),
		"duration", dur,
		"truncated", si.Truncated(),
	)
}

// buildSearchIndexSafe builds the search index and converts a panic into a nil
// result so a search build failure degrades to content-only service instead of
// crashing the reload goroutine — the HTTP recovery middleware does not cover
// this background code path.
func buildSearchIndexSafe(ctx context.Context, idx *content.Index, cfg config.SearchConfig, gen uint64, logger *slog.Logger) (si *search.SearchIndex) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("search index build failed; serving content without search",
				"generation", gen,
				"panic", fmt.Sprint(rec),
			)
			si = nil
		}
	}()
	return search.Build(ctx, idx, cfg, gen)
}

// contentInvalidator is implemented by overlayfs.OverlayFS. A sync can replace
// or remove any file the overlay resolved, including files that were missing
// while the checkout was being swapped, so cached "not in this layer" answers
// recorded against the previous checkout must not outlive it: a cached miss pins
// the path to the embedded defaults for the life of the process.
type contentInvalidator interface {
	InvalidateAll()
}

// contentLayerLocator is implemented by overlayfs.OverlayFS. LayerDir("content")
// returns the directory that the operator's content layer serves, and "" when
// the overlay has no layer of that name: a start without --content builds the
// embedded content into a layer named "defaults", not "content" (see
// contentOverlay in main.go), so "" means "no operator content layer" and the
// missing-directory guard does not apply.
type contentLayerLocator interface {
	LayerDir(string) string
}

// newContentReloader builds a ContentReloader that reloads config, theme
// templates, and content (in that order), and after a successful content scan
// drops the view series of content the new index no longer holds.
// Config and theme reload failures are logged but do not prevent content
// from being served — partial reload is better than no reload.
// A site started with --content fails the reload when the content directory
// is missing at the start of the reload, disappears during it, or cannot be
// checked, and the previous content stays online; a start without --content
// has no content layer and is not guarded.
//
// Reloads never overlap, so the snapshot published last comes from the reload that
// started last among those that succeeded; one reloader belongs to one Deps.
func newContentReloader(
	scanner *content.Scanner,
	fsys fs.FS,
	deps *handlers.Deps,
	cfgLoader *config.Loader,
	themeEngine *theme.Engine,
	logger *slog.Logger,
) gitops.ContentReloader {
	// Production passes the *overlayfs.OverlayFS itself (see main.go). Warn at
	// build time if that ever stops being true: a silent type-assertion miss
	// would leave the invalidation below unwired with nothing to show for it.
	invalidator, ok := fsys.(contentInvalidator)
	if !ok {
		logger.Warn("content filesystem does not support cache invalidation; " +
			"a path that missed during a sync may keep resolving to the embedded defaults until restart")
	}
	locator, okLoc := fsys.(contentLayerLocator)
	if !okLoc {
		logger.Warn("content filesystem does not report the content layer directory; " +
			"a content directory that is missing at a reload will not stop the reload")
	}

	// The state of the content directory. Both guard call sites format their
	// error from the classification, so neither sniffs the other's error text.
	const (
		contentDirOK = iota
		contentDirMissing
		contentDirNotDirectory
		contentDirStatError
	)

	// contentDirGuard classifies the directory that the operator's content
	// layer serves now: contentDirOK with dir "" when the overlay has no such
	// layer (a start without --content); otherwise the directory and what is
	// wrong with it — contentDirMissing when it is not there, contentDirNotDirectory
	// when the path is not a directory, contentDirStatError (with the OS error)
	// when it cannot be checked. The directory is read from the locator at each
	// call, never captured: a sidecar relink installs a new directory
	// mid-process, and the check after a scan must stat the directory that is
	// current then.
	contentDirGuard := func() (dir string, class int, statErr error) {
		if locator == nil {
			return "", contentDirOK, nil
		}
		dir = locator.LayerDir("content")
		if dir == "" {
			return "", contentDirOK, nil
		}
		info, err := os.Stat(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return dir, contentDirMissing, nil
			}
			return dir, contentDirStatError, err
		}
		if !info.IsDir() {
			return dir, contentDirNotDirectory, nil
		}
		return dir, contentDirOK, nil
	}

	var mu sync.Mutex

	return func() error {
		mu.Lock()
		defer mu.Unlock()

		// 0. Drop cached layer misses before anything resolves through fsys: the
		// theme reload and the content scan below both read the new checkout, and
		// a miss observed while the checkout was being swapped would otherwise
		// pin the path to a lower layer.
		if invalidator != nil {
			invalidator.InvalidateAll()
		}

		// 1. Config reload — may affect content scanning behaviour.
		if cfgLoader != nil {
			if _, err := cfgLoader.Reload(); err != nil {
				gitops.RecordReloadError("config")
				logger.Error("config reload failed", "error", err)
			} else {
				logger.Info("config reloaded")
			}
		}

		// 2. Theme reload — re-parse templates from the overlay FS.
		if themeEngine != nil {
			if err := themeEngine.Reload(); err != nil {
				gitops.RecordReloadError("theme")
				logger.Error("theme reload failed", "error", err)
			} else {
				logger.Info("theme reloaded")
			}
		}

		// 2b. The content directory guard, before the scan: a scan of a missing
		// content directory can answer "no content" — or whatever another layer
		// answers, such as a theme's own `pages/` directory under the default
		// `content.pages_dir` — and that answer would be published over a site
		// that has content. The content scan is not run when the guard fails;
		// the theme reload above may already have read through fsys.
		if dir, class, statErr := contentDirGuard(); class != contentDirOK {
			switch class {
			case contentDirMissing:
				return fmt.Errorf("content reload: content directory not found: %s", dir)
			case contentDirNotDirectory:
				return fmt.Errorf("content reload: content directory is not a directory: %s", dir)
			default:
				return fmt.Errorf("content reload: content directory: %w", statErr)
			}
		}

		// 3. Content rescan.
		newIdx, err := scanner.Scan(fsys)
		if err != nil {
			return fmt.Errorf("content reload: %w", err)
		}

		// 3b. The content directory guard, after the scan: a directory that
		// disappeared during the scan leaves the scan's answer untrustworthy —
		// another layer may have answered for the posts or pages the content
		// directory held — so the scan result is not published. A directory that
		// cannot be checked fails the reload the same way, with the OS error.
		if dir, class, statErr := contentDirGuard(); class != contentDirOK {
			if class == contentDirStatError {
				return fmt.Errorf("content reload: content directory %s: %w", dir, statErr)
			}
			return fmt.Errorf("content reload: content directory %s disappeared during the scan", dir)
		}

		// 4. Rebuild search (if enabled at router build) and publish the
		// content+search snapshot atomically. search.enabled is restart-scoped:
		// route registration never changes at runtime, so we build based on the
		// router-build value while honoring reloaded search tunables.
		var searchCfg config.SearchConfig
		if cfgLoader != nil {
			cfg := cfgLoader.Get()
			searchCfg = cfg.Search
			if cfg.Search.Enabled != deps.SearchEnabled() {
				logger.Warn("search.enabled change ignored until restart",
					"router_enabled", deps.SearchEnabled(),
					"config_enabled", cfg.Search.Enabled,
				)
			}
		}
		publishContentSnapshot(context.Background(), deps, newIdx, deps.SearchEnabled(), searchCfg, logger)

		// 5. Drop the view series of content the new snapshot no longer holds. A
		// failed scan returned above, so a failed rescan prunes nothing; the
		// prune runs after the publish so a just-indexed slug is never dropped.
		handlers.PruneContentViews(newIdx, deps.LoadConfig().Site.Homepage)

		logger.Info("content reloaded", "posts", len(newIdx.Posts), "pages", len(newIdx.Pages))
		return nil
	}
}
