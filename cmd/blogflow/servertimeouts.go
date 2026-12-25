package main

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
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

// startupServerConfig is the set of startup-scoped values the running process
// read once, at startup, and bound into its listeners and its route table: the
// three timeouts (bound by server.New), which ports serve what (MetricsPublic),
// whether the health endpoints are private (PrivateHealth), the trusted proxies,
// and the sync strategy with its webhook settings. No reload can change them.
//
// csp is the strict policy the process sends, composed once from the startup
// configuration; server.csp.*, site.base_url and server.tls_terminated all feed
// it, so it is compared as a whole rather than field by field.
//
// Adding a field here is what makes a reload warn about it: see
// warnStartupServerDrift. #413 tracks the remaining server.* fields.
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
	}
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

		for _, f := range []struct {
			name                string
			message             string
			running, configured any
		}{
			{"read_timeout", "server.read_timeout change ignored until restart — server timeouts are fixed at startup", running.read, next.read},
			{"write_timeout", "server.write_timeout change ignored until restart — server timeouts are fixed at startup", running.write, next.write},
			{"idle_timeout", "server.idle_timeout change ignored until restart — server timeouts are fixed at startup", running.idle, next.idle},
			{"metrics_public", "server.metrics_public change ignored until restart — /metrics exposure is fixed at startup", running.metricsPublic, next.metricsPublic},
			{"private_health", "server.private_health change ignored until restart — health endpoint exposure is fixed at startup", running.privateHealth, next.privateHealth},
			{"trusted_proxy_cidrs", "server.trusted_proxy_cidrs change ignored until restart — a proxy that you removed stays trusted until then", running.trustedProxies, next.trustedProxies},
			// The policy has no server.* name of its own: it is composed from
			// three server.csp lists, site.base_url and server.tls_terminated.
			{"csp", cspDriftMessage, running.csp, next.csp},
			{"strategy", "sync.strategy change ignored until restart — the sync strategy is fixed at startup", running.syncStrategy, next.syncStrategy},
			{"webhook_path", "sync.webhook.path change ignored until restart — webhook settings are fixed at startup", running.webhook.path, next.webhook.path},
			{"webhook_allowed_ips", "sync.webhook.allowed_ips change ignored until restart — the old list stays in force until then", running.webhook.allowedIPs, next.webhook.allowedIPs},
			{"webhook_allowed_events", "sync.webhook.allowed_events change ignored until restart — webhook settings are fixed at startup", running.webhook.allowedEvents, next.webhook.allowedEvents},
			{"webhook_branch_filter", "sync.webhook.branch_filter change ignored until restart — webhook settings are fixed at startup", running.webhook.branchFilter, next.webhook.branchFilter},
			{"webhook_rate_limit", "sync.webhook.rate_limit change ignored until restart — webhook settings are fixed at startup", running.webhook.rateLimit, next.webhook.rateLimit},
			{"webhook_max_body_size", "sync.webhook.max_body_size change ignored until restart — webhook settings are fixed at startup", running.webhook.maxBodySize, next.webhook.maxBodySize},
			{"webhook_secret", "sync.webhook.secret change ignored until restart — the old secret stays valid until then, and deliveries signed with the new one are refused", running.webhook.secret, next.webhook.secret},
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
