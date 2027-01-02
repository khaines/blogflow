package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/csp"
	"github.com/khaines/blogflow/internal/gitops"
	"github.com/khaines/blogflow/internal/server"
)

// unlogged is a value warnStartupServerDrift compares but prints no fields for.
type unlogged string

// startupWebhookConfig is what the webhook handler was built from at startup.
type startupWebhookConfig struct {
	path          string
	allowedIPs    unlogged
	allowedEvents string // sorted, without duplicates, joined with ","
	branchFilter  string
	rateLimit     int
	maxBodySize   int64
	secret        unlogged
}

// startupServerConfig is the set of values that the running process read once,
// at startup, and that no reload can change: what server.New binds into its
// listeners, route table and headers, and what the git puller and the sync
// strategy were built from.
//
// csp and hsts are header values, composed once from several settings, so each
// is compared as a whole rather than field by field.
//
// A field here is compared only if warnStartupServerDrift has a row for it.
type startupServerConfig struct {
	read           time.Duration
	write          time.Duration
	idle           time.Duration
	metricsPublic  bool
	privateHealth  bool
	csp            string
	trustedProxies string
	syncStrategy   string
	webhook        startupWebhookConfig
	port           int
	portFromFlag   bool // --port: a restart ignores server.port
	opsPort        int
	opsHost        string
	hsts           string
	resourcePolicy string // Cross-Origin-Resource-Policy of /static/
	pulls          bool   // a content repository is set, so a start builds a puller
	cloneDepth     int
	sparseDirs     string
	pollInterval   string // parsed: 5m and 300s are one value
	postsDir       string // cleaned: posts and posts/ are one value
	pagesDir       string // cleaned: pages and pages/ are one value
	summaryLength  int
	feedEnabled    bool // feed.enabled only: the /feed.xml route is fixed at startup
}

// startupServerConfigFrom takes those values out of a loaded config.
func startupServerConfigFrom(cfg *config.Config) startupServerConfig {
	return startupServerConfig{
		read:           cfg.Server.ReadTimeout,
		write:          cfg.Server.WriteTimeout,
		idle:           cfg.Server.IdleTimeout,
		metricsPublic:  cfg.Server.MetricsPublic,
		privateHealth:  cfg.Server.PrivateHealth,
		csp:            csp.Policy(cfg, csp.Strict),
		trustedProxies: canonicalNetworks(cfg.Server.TrustedProxyCIDRs),
		syncStrategy:   cfg.Sync.Strategy,
		webhook:        startupWebhookConfigFrom(cfg),
		port:           cfg.Server.Port,
		opsPort:        cfg.Server.EffectiveOpsPort(),
		opsHost:        cmp.Or(cfg.Server.OpsBindHost(), "every address"),
		hsts:           cmp.Or(server.HSTSHeader(cfg), "none"),
		resourcePolicy: cfg.Server.StaticResourcePolicy(),
		pulls:          cfg.Sync.Repo != "",
		cloneDepth:     cfg.Sync.CloneDepth,
		sparseDirs:     canonicalSparseDirs(cfg.Sync.SparseDirs),
		pollInterval:   canonicalInterval(cfg.Sync.PollInterval),
		postsDir:       path.Clean(cfg.Content.PostsDir),
		pagesDir:       path.Clean(cfg.Content.PagesDir),
		summaryLength:  cfg.Content.SummaryLength,
		feedEnabled:    cfg.Feed.Enabled,
	}
}

// canonicalInterval renders sync.poll_interval in one form, "none" when it is not
// set. Validation refuses a value that does not parse.
func canonicalInterval(value string) string {
	d, err := time.ParseDuration(value)
	if err != nil {
		return "none"
	}
	return d.String()
}

// canonicalSparseDirs renders sync.sparse_dirs cleaned, without "." entries,
// sorted and without duplicates, so another spelling of the same entries is not a
// change.
func canonicalSparseDirs(dirs []string) string {
	var out []string
	for _, d := range dirs {
		if d = path.Clean(d); d != "." {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), ",")
}

// startupWebhookConfigFrom takes those values out of a loaded config.
func startupWebhookConfigFrom(cfg *config.Config) startupWebhookConfig {
	w := cfg.Sync.Webhook
	bodyLimit := w.MaxBodySize
	if bodyLimit <= 0 {
		bodyLimit = gitops.DefaultMaxPayloadSize // the same limit, written differently
	}

	digest := sha256.Sum256([]byte(w.Secret))           // never the key: a line must not print it
	events := append([]string(nil), w.AllowedEvents...) // sorted on a copy, never in place
	sort.Strings(events)

	return startupWebhookConfig{
		path:          w.Path,
		allowedIPs:    unlogged(canonicalNetworks(w.AllowedIPs)),
		allowedEvents: strings.Join(slices.Compact(events), ","),
		branchFilter:  w.BranchFilter,
		rateLimit:     w.RateLimit,
		maxBodySize:   bodyLimit,
		secret:        unlogged(hex.EncodeToString(digest[:])),
	}
}

// canonicalNetworks renders an address list in the one form the server enforces,
// so another spelling of the same list (10.0.0.1 and 10.0.0.1/32, host bits,
// order, duplicates, spaces, nil versus []) is not a change. A list the resolver
// refuses falls back to the joined raw entries; validation refuses such a list
// wherever the list is enforced (allowed_ips only with the webhook strategy).
func canonicalNetworks(list []string) string {
	resolver, err := server.NewClientIPResolver(list)
	if err != nil {
		return strings.Join(list, ",")
	}

	return resolver.TrustedProxies()
}

// cspDriftMessage is the one warning for a reload that would have changed the
// Content-Security-Policy. It is not prefixed with server.* because the policy
// also depends on site.base_url and server.tls_terminated.
const cspDriftMessage = "Content-Security-Policy change ignored until restart — it is fixed at startup from server.csp.*, site.base_url and server.tls_terminated"

// warnStartupServerDrift reports that a hot reload changed a value the running
// process cannot adopt: server.New copies the timeouts into both listeners and
// builds the route table and the public-path guard once, at startup, and the sync
// strategy is built from its settings once too, so only a restart applies a
// change.
//
// It remembers only the last value reported for each field, so repeated reloads
// of the same value log once. It forgets that value when the field returns to the
// running one, so a value changed away, back and away again is reported twice.
// syncTargetDriftWarner instead reports each distinct value once per process.
func warnStartupServerDrift(running startupServerConfig, logger *slog.Logger) func(*config.Config) {
	var mu sync.Mutex
	reported := make(map[string]any)

	return func(newCfg *config.Config) {
		mu.Lock()
		defer mu.Unlock()

		next := startupServerConfigFrom(newCfg)

		if running.syncStrategy != "webhook" || next.syncStrategy != "webhook" {
			next.webhook = running.webhook
		}
		if running.portFromFlag {
			next.port = running.port
		}
		if running.opsPort == 0 || next.opsPort == 0 {
			next.opsHost = running.opsHost // the ops_port line reports it
		}
		if !running.pulls {
			next.cloneDepth, next.sparseDirs = running.cloneDepth, running.sparseDirs
		}
		// Only poll, and webhook with a repository, run on an interval. A changed
		// strategy has its own line.
		if next.syncStrategy != running.syncStrategy ||
			running.syncStrategy != "poll" && (running.syncStrategy != "webhook" || !running.pulls) {
			next.pollInterval = running.pollInterval
		}

		for _, f := range []struct {
			name                string
			message             string
			running, configured any
		}{
			{"read_timeout", "server.read_timeout change ignored until restart — server timeouts are fixed at startup", running.read, next.read},
			{"write_timeout", "server.write_timeout change ignored until restart — server timeouts are fixed at startup", running.write, next.write},
			{"idle_timeout", "server.idle_timeout change ignored until restart — server timeouts are fixed at startup", running.idle, next.idle},
			{"port", "server.port change ignored until restart — the listeners are fixed at startup", running.port, next.port},
			{"ops_port", "server.ops_port change ignored until restart — the listeners are fixed at startup", running.opsPort, next.opsPort},
			{"ops_host", "server.ops_host change ignored until restart — the listeners are fixed at startup", running.opsHost, next.opsHost},
			{"metrics_public", "server.metrics_public change ignored until restart — /metrics exposure is fixed at startup", running.metricsPublic, next.metricsPublic},
			{"private_health", "server.private_health change ignored until restart — health endpoint exposure is fixed at startup", running.privateHealth, next.privateHealth},
			{"trusted_proxy_cidrs", "server.trusted_proxy_cidrs change ignored until restart — a proxy that you removed stays trusted until then", running.trustedProxies, next.trustedProxies},
			{"hsts", "Strict-Transport-Security change ignored until restart — it is fixed at startup from server.tls_terminated and server.hsts_max_age", running.hsts, next.hsts},
			{"cross_origin_resource_policy", "server.cross_origin_resource_policy change ignored until restart — the header of /static/ is fixed at startup", running.resourcePolicy, next.resourcePolicy},
			// The policy has no server.* name of its own: it is composed from
			// three server.csp lists, site.base_url and server.tls_terminated.
			{"csp", cspDriftMessage, running.csp, next.csp},
			{"strategy", "sync.strategy change ignored until restart — the sync strategy is fixed at startup", running.syncStrategy, next.syncStrategy},
			{"poll_interval", "sync.poll_interval change ignored until restart — the interval is fixed at startup", running.pollInterval, next.pollInterval},
			{"clone_depth", "sync.clone_depth change ignored until restart — the git puller is fixed at startup", running.cloneDepth, next.cloneDepth},
			{"sparse_dirs", "sync.sparse_dirs change ignored until restart — the git puller is fixed at startup", running.sparseDirs, next.sparseDirs},
			{"webhook_path", "sync.webhook.path change ignored until restart — webhook settings are fixed at startup", running.webhook.path, next.webhook.path},
			{"webhook_allowed_ips", "sync.webhook.allowed_ips change ignored until restart — the old list stays in force until then", running.webhook.allowedIPs, next.webhook.allowedIPs},
			{"webhook_allowed_events", "sync.webhook.allowed_events change ignored until restart — webhook settings are fixed at startup", running.webhook.allowedEvents, next.webhook.allowedEvents},
			{"webhook_branch_filter", "sync.webhook.branch_filter change ignored until restart — webhook settings are fixed at startup", running.webhook.branchFilter, next.webhook.branchFilter},
			{"webhook_rate_limit", "sync.webhook.rate_limit change ignored until restart — webhook settings are fixed at startup", running.webhook.rateLimit, next.webhook.rateLimit},
			{"webhook_max_body_size", "sync.webhook.max_body_size change ignored until restart — webhook settings are fixed at startup", running.webhook.maxBodySize, next.webhook.maxBodySize},
			{"webhook_secret", "sync.webhook.secret change ignored until restart — the old secret stays valid until then, and deliveries signed with the new one are refused", running.webhook.secret, next.webhook.secret},
			{"content.posts_dir", "content.posts_dir change ignored until restart — the content scanner is built at startup", running.postsDir, next.postsDir},
			{"content.pages_dir", "content.pages_dir change ignored until restart — the content scanner is built at startup", running.pagesDir, next.pagesDir},
			{"content.summary_length", "content.summary_length change ignored until restart — the content scanner is built at startup", running.summaryLength, next.summaryLength},
			// feed.enabled only: the /feed.xml route is fixed at startup and the
			// page link follows the router-build value, while feed.type and
			// feed.items are read from the published config on every feed request
			// and do change on a reload.
			{"feed_enabled", "feed.enabled change ignored until restart — the /feed.xml route is fixed at startup", running.feedEnabled, next.feedEnabled},
		} {
			if f.configured == f.running {
				delete(reported, f.name)
				continue
			}
			if last, ok := reported[f.name]; ok && last == f.configured {
				continue
			}
			reported[f.name] = f.configured

			args := []any{"running_" + f.name, f.running, "config_" + f.name, f.configured}
			if _, quiet := f.configured.(unlogged); quiet {
				args = nil
			}

			logger.Warn(f.message, args...)
		}
	}
}
