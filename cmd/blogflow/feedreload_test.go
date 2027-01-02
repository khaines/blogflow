package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// The feed link follows the value the router was built with, in both
// directions and on both pages that carry it: a reload that changes
// feed.enabled must not move the link while the /feed.xml route stays where
// it was. The reload runs through the production config-reload handler
// (newReloadHandler, which calls deps.SetConfig), as main wires it. #502
func TestReloadHandler_FeedLinkFollowsTheRouter(t *testing.T) {
	for _, routerFeed := range []bool{true, false} {
		t.Run(map[bool]string{true: "router on", false: "router off"}[routerFeed], func(t *testing.T) {
			cfg := config.Default()
			cfg.Search.Enabled = true
			cfg.Feed.Enabled = routerFeed

			eng, err := theme.NewEngine(blogflow.Defaults)
			if err != nil {
				t.Fatalf("theme engine: %v", err)
			}
			idx := &content.Index{}
			deps := handlers.NewDeps(cfg, idx, eng)
			deps.SetSearchEnabled(true)
			deps.SetFeedEnabled(routerFeed)
			si := search.Build(context.Background(), idx, cfg.Search, 1)
			deps.SetSnapshot(1, idx, si)

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			handler := newReloadHandler(deps.SetConfig, "", "main", "", "",
				startupServerConfigFrom(cfg), logger)

			// A reload carrying the opposite feed.enabled, through the
			// production handler.
			reloaded := *cfg
			reloaded.Feed.Enabled = !routerFeed
			handler(&reloaded)

			// The published config now disagrees with the router; the link
			// must not.
			for _, route := range []struct {
				name string
				path string
				srv  http.Handler
			}{
				{"home", "/", handlers.HomeHandler(deps)},
				{"search", "/search?q=", handlers.SearchHandler(deps)},
			} {
				rec := httptest.NewRecorder()
				route.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route.path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: status = %d, want 200:\n%s", route.name, rec.Code, rec.Body.String())
				}
				hasLink := strings.Contains(rec.Body.String(), `href="/feed.xml"`)
				if hasLink != routerFeed {
					t.Errorf("%s: feed link present = %v, want the router value %v", route.name, hasLink, routerFeed)
				}
			}
		})
	}
}
