package main

import (
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/config"
)

const (
	linePort    = `level=WARN msg="server.port change ignored until restart — the listeners are fixed at startup"`
	lineOpsPort = `level=WARN msg="server.ops_port change ignored until restart — the listeners are fixed at startup"`
	lineHSTS    = `level=WARN msg="Strict-Transport-Security change ignored until restart — it is fixed at startup from server.tls_terminated and server.hsts_max_age"`
	lineDepth   = `level=WARN msg="sync.clone_depth change ignored until restart — the git puller is fixed at startup"`
	lineDirs    = `level=WARN msg="sync.sparse_dirs change ignored until restart — the git puller is fixed at startup"`

	hstsDefault = `"max-age=63072000; includeSubDomains"`
)

// startupRow is a running configuration, the reloads that follow, and every
// drift line that they must write.
type startupRow struct {
	name    string
	running func(*config.Config)
	reloads []func(*config.Config)
	want    []string
}

// runStartupRows sends each row's reloads through the production handler. base is
// applied to the running configuration and to every reloaded one.
func runStartupRows(t *testing.T, base func(*config.Config), rows []startupRow) {
	t.Helper()
	build := func(tweak func(*config.Config)) *config.Config {
		cfg := config.Default()
		base(cfg)
		if tweak != nil {
			tweak(cfg)
		}
		return cfg
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			logs, logger := driftLogger()
			running := build(row.running)
			handler := newReloadHandler(func(*config.Config) {}, running.Sync.Repo, "main", "", "",
				startupServerConfigFrom(running), logger)

			for _, reload := range row.reloads {
				handler(build(reload))
			}

			if got := strings.Count(logs.String(), "change ignored until restart"); got != len(row.want) {
				t.Errorf("drift lines = %d, want %d:\n%s", got, len(row.want), logs.String())
			}
			for _, want := range row.want {
				if countWholeLines(logs.String(), want) != 1 {
					t.Errorf("want this line once:\n%s\nlog:\n%s", want, logs.String())
				}
			}
		})
	}
}

// A reload cannot move a listener or change the HSTS header, so it says so: once
// per value, and only when a restart would change something. #413
func TestReloadHandler_StartupScopedListenerValues(t *testing.T) {
	port := func(c *config.Config) { c.Server.Port = 8081 }
	ops := func(n int) func(*config.Config) { return func(c *config.Config) { c.Server.OpsPort = n } }
	alias := func(n int) func(*config.Config) { return func(c *config.Config) { c.Server.MetricsPort = n } }
	tls := func(c *config.Config) { c.Server.TLSTerminated = true }
	maxAge := func(c *config.Config) { c.Server.HSTSMaxAge = 0 }
	one := func(f func(*config.Config)) []func(*config.Config) { return []func(*config.Config){f} }

	// With an https base_url, tls_terminated changes no Content-Security-Policy.
	runStartupRows(t, func(c *config.Config) { c.Site.BaseURL = "https://localhost" }, []startupRow{
		{"port, three reloads", nil, []func(*config.Config){port, port, port}, []string{linePort + ` running_port=8080 config_port=8081`}},
		{"ops_port", ops(9090), one(ops(9091)), []string{lineOpsPort + ` running_ops_port=9090 config_ops_port=9091`}},
		{"metrics_port", alias(9090), one(alias(9091)), []string{lineOpsPort + ` running_ops_port=9090 config_ops_port=9091`}},
		{"metrics_port renamed to ops_port", alias(9090), one(ops(9090)), nil},
		{"TLS on", nil, one(tls), []string{lineHSTS + ` running_hsts=none config_hsts=` + hstsDefault}},
		{"TLS off", tls, one(nil), []string{lineHSTS + ` running_hsts=` + hstsDefault + ` config_hsts=none`}},
		{"max-age with TLS", tls, one(func(c *config.Config) { tls(c); maxAge(c) }), []string{lineHSTS + ` running_hsts=` + hstsDefault + ` config_hsts="max-age=0; includeSubDomains"`}},
		{"max-age without TLS", nil, one(maxAge), nil},
	})
}

// The puller keeps the depth and the directory list it was built with. Another
// spelling of the same list is not a change, and without a repository there is
// no puller. #413
func TestReloadHandler_StartupScopedPullerValues(t *testing.T) {
	depth := func(c *config.Config) { c.Sync.CloneDepth = 3 }
	dirs := func(list ...string) func(*config.Config) {
		return func(c *config.Config) { c.Sync.SparseDirs = list }
	}
	one := func(f func(*config.Config)) []func(*config.Config) { return []func(*config.Config){f} }

	runStartupRows(t, func(c *config.Config) { c.Sync.Repo = "https://localhost/org/content.git" }, []startupRow{
		{"clone_depth", nil, one(depth), []string{lineDepth + ` running_clone_depth=1 config_clone_depth=3`}},
		{"sparse_dirs", nil, one(dirs("posts", "pages")), []string{lineDirs + ` running_sparse_dirs="" config_sparse_dirs=pages,posts`}},
		{"the same list written differently", dirs("pages", "posts/drafts"), one(dirs("./posts/drafts/", "pages", ".", "pages")), nil},
		{"an empty list against none", nil, one(dirs()), nil},
	})
	runStartupRows(t, func(*config.Config) {}, []startupRow{
		{"no repository", nil, one(func(c *config.Config) { depth(c); dirs("posts")(c) }), nil},
	})
}

// The ops listener keeps its address. Another spelling of it is not a change. #421
func TestReloadHandler_StartupScopedOpsHost(t *testing.T) {
	const line = `level=WARN msg="server.ops_host change ignored until restart — the listeners are fixed at startup"`
	host := func(h string) func(*config.Config) { return func(c *config.Config) { c.Server.OpsHost = h } }
	one := func(f func(*config.Config)) []func(*config.Config) { return []func(*config.Config){f} }

	runStartupRows(t, func(c *config.Config) { c.Server.OpsPort = 9090 }, []startupRow{
		{"changed, three reloads", host("127.0.0.1"), []func(*config.Config){host("::1"), host("::1"), host("::1")}, []string{line + ` running_ops_host=127.0.0.1 config_ops_host=::1`}},
		{"added", nil, one(host("127.0.0.1")), []string{line + ` running_ops_host="every address" config_ops_host=127.0.0.1`}},
		{"removed", host("127.0.0.1"), one(nil), []string{line + ` running_ops_host=127.0.0.1 config_ops_host="every address"`}},
		{"another spelling", host("::1"), one(host("0:0:0:0:0:0:0:1")), nil},
		{"mapped", host("127.0.0.1"), one(host("::ffff:127.0.0.1")), nil},
		{":: against none", nil, one(host("::")), nil},
		{"removed with the port", host("127.0.0.1"), one(func(c *config.Config) { c.Server.OpsPort = 0 }), []string{lineOpsPort + ` running_ops_port=9090 config_ops_port=0`}},
		{"added with the port", func(c *config.Config) { c.Server.OpsPort = 0 }, one(host("127.0.0.1")), []string{lineOpsPort + ` running_ops_port=0 config_ops_port=9090`}},
	})
}

// The content scanner keeps the directories and the summary length it was
// built with, and the /feed.xml route keeps its registration: a reload that
// changes one of them logs the line once, and a reload that changes only
// feed.type or feed.items — which a reload does apply — logs nothing. #502
func TestReloadHandler_StartupScopedContentAndFeed(t *testing.T) {
	const linePosts = `level=WARN msg="content.posts_dir change ignored until restart — the content scanner is built at startup"`
	const linePages = `level=WARN msg="content.pages_dir change ignored until restart — the content scanner is built at startup"`
	const lineSummary = `level=WARN msg="content.summary_length change ignored until restart — the content scanner is built at startup"`
	const lineFeed = `level=WARN msg="feed.enabled change ignored until restart — the /feed.xml route is fixed at startup"`
	one := func(f func(*config.Config)) []func(*config.Config) { return []func(*config.Config){f} }

	runStartupRows(t, func(*config.Config) {}, []startupRow{
		{"posts_dir", nil, one(func(c *config.Config) { c.Content.PostsDir = "articles" }), []string{linePosts + ` running_content.posts_dir=posts config_content.posts_dir=articles`}},
		{"posts_dir changed away, back and away again", func(c *config.Config) { c.Content.PostsDir = "articles" }, []func(*config.Config){func(c *config.Config) { c.Content.PostsDir = "posts" }, func(c *config.Config) { c.Content.PostsDir = "writing" }}, []string{linePosts + ` running_content.posts_dir=articles config_content.posts_dir=posts`, linePosts + ` running_content.posts_dir=articles config_content.posts_dir=writing`}},
		{"posts_dir spelled the same", nil, one(func(c *config.Config) { c.Content.PostsDir = "posts/" }), nil},
		{"pages_dir", nil, one(func(c *config.Config) { c.Content.PagesDir = "about" }), []string{linePages + ` running_content.pages_dir=pages config_content.pages_dir=about`}},
		{"summary_length", nil, one(func(c *config.Config) { c.Content.SummaryLength = 300 }), []string{lineSummary + ` running_content.summary_length=200 config_content.summary_length=300`}},
		{"feed.enabled off", nil, one(func(c *config.Config) { c.Feed.Enabled = false }), []string{lineFeed + ` running_feed_enabled=true config_feed_enabled=false`}},
		{"feed.enabled on", func(c *config.Config) { c.Feed.Enabled = false }, one(func(c *config.Config) { c.Feed.Enabled = true }), []string{lineFeed + ` running_feed_enabled=false config_feed_enabled=true`}},
		{"feed.type and feed.items only — a reload applies them", nil, one(func(c *config.Config) { c.Feed.Type = "rss"; c.Feed.Items = 50 }), nil},
	})
}

// The /static/ route keeps the header value it was built with. #425
func TestReloadHandler_StartupScopedResourcePolicy(t *testing.T) {
	const line = `level=WARN msg="server.cross_origin_resource_policy change ignored until restart — the header of /static/ is fixed at startup"`
	policy := func(v string) func(*config.Config) {
		return func(c *config.Config) { c.Server.CrossOriginResourcePolicy = v }
	}
	one := func(f func(*config.Config)) []func(*config.Config) { return []func(*config.Config){f} }

	runStartupRows(t, func(*config.Config) {}, []startupRow{
		{"changed, three reloads", nil, []func(*config.Config){policy("cross-origin"), policy("cross-origin"), policy("cross-origin")}, []string{line + ` running_cross_origin_resource_policy=same-origin config_cross_origin_resource_policy=cross-origin`}},
		{"back to the default", policy("same-site"), one(nil), []string{line + ` running_cross_origin_resource_policy=same-site config_cross_origin_resource_policy=same-origin`}},
		{"unchanged", policy("cross-origin"), one(policy("cross-origin")), nil},
		{"unset against same-origin", policy(""), one(nil), nil},
	})
}
