package main

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/csp"
	"github.com/khaines/blogflow/internal/server"
)

// startupServerConfig is the set of server.* values the running process read
// once, at startup, and bound into its listeners and its route table: the three
// timeouts (bound by server.New), which ports serve what (MetricsPublic), and
// whether the health endpoints are private (PrivateHealth). It is a plain value
// taken once, so no reload can change what the process does.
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
		trustedProxies: trustedProxiesFrom(cfg),
	}
}

// trustedProxiesFrom renders the trusted-proxy list in the one form the server
// enforces and logs, through the same resolver server.New builds. Comparing this
// string means a different spelling of the same list — 10.0.0.1 and 10.0.0.1/32,
// host bits, order, duplicates, surrounding spaces, nil versus [] — never reads
// as a change. A list the resolver refuses falls back to the joined raw entries
// instead of panicking; server.New refuses the same list a moment later.
func trustedProxiesFrom(cfg *config.Config) string {
	resolver, err := server.NewClientIPResolver(cfg.Server.TrustedProxyCIDRs)
	if err != nil {
		return strings.Join(cfg.Server.TrustedProxyCIDRs, ",")
	}
	return resolver.TrustedProxies()
}

// cspDriftMessage is the one warning for a reload that would have changed the
// Content-Security-Policy. It is not prefixed with server.* because the policy
// also depends on site.base_url and server.tls_terminated.
const cspDriftMessage = "Content-Security-Policy change ignored until restart — it is fixed at startup from server.csp.*, site.base_url and server.tls_terminated"

// warnStartupServerDrift reports that a hot reload changed a value the running
// process cannot adopt: server.New copies the timeouts into both listeners and
// builds the route table and the public-path guard once, at startup, and only a
// restart applies a change.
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
		} {
			if f.configured == f.running {
				delete(reported, f.name)
				continue
			}
			if last, ok := reported[f.name]; ok && last == f.configured {
				continue
			}
			reported[f.name] = f.configured
			logger.Warn(f.message,
				"running_"+f.name, f.running,
				"config_"+f.name, f.configured,
			)
		}
	}
}
