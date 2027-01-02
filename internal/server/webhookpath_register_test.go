package server

import (
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/khaines/blogflow/internal/config"
)

// webhookPathConfig returns a config with the webhook strategy and the given
// path, passing every other webhook check, for the route-registration test.
func webhookPathConfig(path string) *config.Config {
	cfg := config.Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
	cfg.Sync.Webhook.Path = path
	return cfg
}

// The route registration panics on a pattern the router's parser refuses: an
// unclean path or a malformed wildcard. This test registers every accepted form
// of the sync.webhook.path rule through the real RegisterRoutes and requires no
// panic — the accepted set is closed, so nothing outside it can reach here.
// The refused forms are proved at the config layer (config.Validate refuses
// them, exactly one sync.webhook.path error): if the form check were removed,
// /{1x} would be accepted here and panic at registration, and the refused
// rows of that table would fail. #503
//
// The eight /.well-known forms of the security.txt route are in the accepted
// list: they must keep starting and receiving deliveries.
func TestRegisterRoutes_AcceptedWebhookPathsDoNotPanic(t *testing.T) {
	noop := func(http.ResponseWriter, *http.Request) {}
	accepted := []string{
		"/", "/api/webhook", "/.well-known/", "/.well-known", "/.well-known/{x}",
		"/.well-known/{x...}", "/{x...}", "/.well-known/security.txt", "/static/security.txt",
		"/x/", "/a_b-c~d", "/hook.txt", "/{y}", "/healthz-hook",
	}
	for _, path := range accepted {
		t.Run(path, func(t *testing.T) {
			cfg := webhookPathConfig(path)
			// The config layer accepts every form this test registers.
			if err := config.Validate(cfg); err != nil {
				t.Fatalf("config.Validate refused the form this test registers as accepted: %v", err)
			}
			s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			opts := RouteOptions{
				HomeHandler:      noop,
				ListHandler:      noop,
				PostsListHandler: noop,
				PostHandler:      noop,
				PageHandler:      noop,
				TagHandler:       noop,
				FeedHandler:      noop,
				SitemapHandler:   noop,
				WebhookHandler:   noop,
			}
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("RegisterRoutes panicked for path %q: %v", path, r)
				}
			}()
			s.RegisterRoutes(opts)
		})
	}
}

// The refused forms of the rule never reach route registration: config.Validate
// refuses each one with exactly one sync.webhook.path error. This is the bite
// for the form check — remove it and /{1x} (which panics the router's pattern
// parser, "bad wildcard name") becomes accepted here. #503
func TestRegisterRoutes_RefusedWebhookPathsAreRefusedByValidate(t *testing.T) {
	refused := []string{
		"/hook{x}", "//hook", "/hooks/../blog", "/hook?a=1", "/hook%zz", "/healthz/{$}",
		"/a//b", "/a/./b", "/a/..", "/{1x}", "/{-x}", "/{}", "/{$}",
		"/a/{x}/b", "/a/{x}/", "/{x}{y}", "/a b",
		"/%2568ealthz", "/healthz%3Fx", "/healthz%2F", "/hook+a", "/hook:x", "/wéb",
	}
	for _, path := range refused {
		t.Run(path, func(t *testing.T) {
			err := config.Validate(webhookPathConfig(path))
			if err == nil {
				t.Fatalf("path %q was accepted, want refused", path)
			}
			cfgErr, ok := err.(*config.ConfigError)
			if !ok {
				t.Fatalf("path %q: error is %T, want *config.ConfigError", path, err)
			}
			n := 0
			for _, fe := range cfgErr.Errors {
				if fe.Field == "sync.webhook.path" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("path %q: %d errors for sync.webhook.path, want exactly 1", path, n)
			}
		})
	}
}
