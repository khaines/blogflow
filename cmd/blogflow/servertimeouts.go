package main

import (
	"log/slog"
	"sync"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// serverTimeouts is the set of timeout values the running process bound into
// its listeners. It is a plain value taken once, at startup, so no reload can
// change what the listeners enforce.
type serverTimeouts struct {
	read  time.Duration
	write time.Duration
	idle  time.Duration
}

// serverTimeoutsFrom takes the three timeout values out of a loaded config.
func serverTimeoutsFrom(cfg *config.Config) serverTimeouts {
	return serverTimeouts{
		read:  cfg.Server.ReadTimeout,
		write: cfg.Server.WriteTimeout,
		idle:  cfg.Server.IdleTimeout,
	}
}

// warnServerTimeoutDrift reports that a hot reload changed a timeout the running
// listeners cannot adopt: server.New copies the values into the public and ops
// servers once, at startup, and only a restart re-binds them.
//
// It remembers only the last value reported for each field, so repeated reloads
// of the same value log once. It forgets that value when the field returns to the
// running one, so a timeout changed away, back and away again is reported twice.
// syncTargetDriftWarner instead reports each distinct value once per process.
func warnServerTimeoutDrift(running serverTimeouts, logger *slog.Logger) func(*config.Config) {
	var mu sync.Mutex
	reported := make(map[string]time.Duration)

	return func(newCfg *config.Config) {
		mu.Lock()
		defer mu.Unlock()

		next := serverTimeoutsFrom(newCfg)
		for _, f := range []struct {
			name                string
			running, configured time.Duration
		}{
			{"read_timeout", running.read, next.read},
			{"write_timeout", running.write, next.write},
			{"idle_timeout", running.idle, next.idle},
		} {
			if f.configured == f.running {
				delete(reported, f.name)
				continue
			}
			if last, ok := reported[f.name]; ok && last == f.configured {
				continue
			}
			reported[f.name] = f.configured
			logger.Warn("server."+f.name+" change ignored until restart — server timeouts are fixed at startup",
				"running_"+f.name, f.running,
				"config_"+f.name, f.configured,
			)
		}
	}
}
