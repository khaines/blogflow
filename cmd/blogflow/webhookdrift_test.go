package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
	"github.com/khaines/blogflow/internal/overlayfs"
)

const (
	runningSecret = "kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk"
	rotatedSecret = "nnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnnn"

	lineStrategy = `level=WARN msg="sync.strategy change ignored until restart — the sync strategy is fixed at startup"`
	linePath     = `level=WARN msg="sync.webhook.path change ignored until restart — webhook settings are fixed at startup"`
	lineIPs      = `level=WARN msg="sync.webhook.allowed_ips change ignored until restart — the old list stays in force until then"`
	lineEvents   = `level=WARN msg="sync.webhook.allowed_events change ignored until restart — webhook settings are fixed at startup"`
	lineBranch   = `level=WARN msg="sync.webhook.branch_filter change ignored until restart — webhook settings are fixed at startup"`
	lineRate     = `level=WARN msg="sync.webhook.rate_limit change ignored until restart — webhook settings are fixed at startup"`
	lineBody     = `level=WARN msg="sync.webhook.max_body_size change ignored until restart — webhook settings are fixed at startup"`
	lineSecret   = `level=WARN msg="sync.webhook.secret change ignored until restart — the old secret stays valid until then, and deliveries signed with the new one are refused"` //nolint:gosec // G101: a log message, not a credential
)

// digest is the hex SHA-256 that the drift comparison holds for a secret.
func digest(secret string) string {
	sum := sha256.Sum256([]byte(secret))

	return hex.EncodeToString(sum[:])
}

// webhookConfig is a running webhook configuration with one setting changed.
func webhookConfig(tweak func(*config.Config)) *config.Config {
	cfg := config.Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Path = "/api/webhook"
	cfg.Sync.Webhook.AllowedIPs = []string{"127.0.0.1"}
	cfg.Sync.Webhook.AllowedEvents = []string{"push"}
	cfg.Sync.Webhook.BranchFilter = "main"
	cfg.Sync.Webhook.RateLimit = 10
	cfg.Sync.Webhook.Secret = runningSecret
	if tweak != nil {
		tweak(cfg)
	}

	return cfg
}

func tighten(c *config.Config) { c.Sync.Webhook.AllowedIPs = []string{"203.0.113.9"} }

func setStrategy(name string) func(*config.Config) {
	return func(c *config.Config) { c.Sync.Strategy = name }
}

func withIPs(ips ...string) func(*config.Config) {
	return func(c *config.Config) { c.Sync.Webhook.AllowedIPs = ips }
}

func withEmptyIPs(c *config.Config) { c.Sync.Webhook.AllowedIPs = []string{} }

func rotate(c *config.Config) { c.Sync.Webhook.Secret = rotatedSecret }

// both applies two changes to one configuration.
func both(a, b func(*config.Config)) func(*config.Config) {
	return func(c *config.Config) { a(c); b(c) }
}

func withEvents(events ...string) func(*config.Config) {
	return func(c *config.Config) { c.Sync.Webhook.AllowedEvents = events }
}

// The webhook handler keeps the values it was built from, so a reload that
// changes one says so: one whole line per changed value, once until the value
// changes again, nothing for another spelling of the same value, and never a
// secret or an address. #317
func TestReloadHandler_StartupScopedWebhookValues(t *testing.T) {
	rows := []struct {
		name    string
		running func(*config.Config)
		reloads []func(*config.Config)
		want    map[string]int
	}{
		{"strategy", nil, []func(*config.Config){setStrategy("watch")}, map[string]int{lineStrategy + ` running_strategy=webhook config_strategy=watch`: 1}},
		{"path", nil, []func(*config.Config){func(c *config.Config) { c.Sync.Webhook.Path = "/hooks/blog" }}, map[string]int{linePath + ` running_webhook_path=/api/webhook config_webhook_path=/hooks/blog`: 1}},
		{"allowed_ips", nil, []func(*config.Config){tighten}, map[string]int{lineIPs: 1}},
		{"allowed_events", nil, []func(*config.Config){withEvents("push", "ping")}, map[string]int{lineEvents + ` running_webhook_allowed_events=push config_webhook_allowed_events=ping,push`: 1}},
		{"branch_filter", nil, []func(*config.Config){func(c *config.Config) { c.Sync.Webhook.BranchFilter = "release" }}, map[string]int{lineBranch + ` running_webhook_branch_filter=main config_webhook_branch_filter=release`: 1}},
		{"rate_limit", nil, []func(*config.Config){func(c *config.Config) { c.Sync.Webhook.RateLimit = 4 }}, map[string]int{lineRate + ` running_webhook_rate_limit=10 config_webhook_rate_limit=4`: 1}},
		{"max_body_size", nil, []func(*config.Config){func(c *config.Config) { c.Sync.Webhook.MaxBodySize = 2048 }}, map[string]int{lineBody + ` running_webhook_max_body_size=1048576 config_webhook_max_body_size=2048`: 1}},
		{"secret", nil, []func(*config.Config){func(c *config.Config) { c.Sync.Webhook.Secret = rotatedSecret }}, map[string]int{lineSecret: 1}},
		{"the same value three times", nil, []func(*config.Config){tighten, tighten, tighten}, map[string]int{lineIPs: 1}},
		{"away, back, away again", nil, []func(*config.Config){tighten, nil, tighten}, map[string]int{lineIPs: 2}},
		{"an address written as a /32", nil, []func(*config.Config){withIPs("127.0.0.1/32")}, nil},
		{"another order, spaces and host bits", withIPs("127.0.0.1", "10.0.0.0/8"), []func(*config.Config){withIPs(" 10.0.0.1/8 ", "127.0.0.1/32")}, nil},
		{"a nil list against an empty one", withIPs(), []func(*config.Config){withEmptyIPs}, nil},
		{"an empty list against a nil one", withEmptyIPs, []func(*config.Config){withIPs()}, nil},
		// An empty allowed_events is refused by validation, so nil against [] cannot
		// reach a running process and is not a drift row.
		{"the events in another order", withEvents("push", "ping"), []func(*config.Config){withEvents("ping", "push")}, nil},
		{"a repeated event", withEvents("push", "ping"), []func(*config.Config){withEvents("push", "ping", "ping")}, nil},
		{"the body cap written as its default", nil, []func(*config.Config){func(c *config.Config) { c.Sync.Webhook.MaxBodySize = gitops.DefaultMaxPayloadSize }}, nil},
		{"watch running, webhook values changed", setStrategy("watch"), []func(*config.Config){both(setStrategy("watch"), tighten)}, nil},
		{"poll running, webhook values changed", setStrategy("poll"), []func(*config.Config){both(setStrategy("poll"), tighten)}, nil},
		{"sidecar running, webhook values changed", setStrategy("sidecar"), []func(*config.Config){both(setStrategy("sidecar"), tighten)}, nil},
		{"webhook running, the file now says watch", nil, []func(*config.Config){both(setStrategy("watch"), both(tighten, rotate))}, map[string]int{lineStrategy + ` running_strategy=webhook config_strategy=watch`: 1}},
		{"watch running, the file now says webhook", setStrategy("watch"), []func(*config.Config){both(setStrategy("webhook"), both(tighten, rotate))}, map[string]int{lineStrategy + ` running_strategy=watch config_strategy=webhook`: 1}},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			logs, logger := driftLogger()
			handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "",
				startupServerConfigFrom(webhookConfig(row.running)), logger)

			for _, reload := range row.reloads {
				handler(webhookConfig(reload))
			}

			total := 0
			for _, n := range row.want {
				total += n
			}
			if got := strings.Count(logs.String(), "change ignored until restart"); got != total {
				t.Fatalf("drift lines = %d, want %d:\n%s", got, total, logs.String())
			}
			for want, n := range row.want {
				if got := countWholeLines(logs.String(), want); got != n {
					t.Errorf("whole line appears %d times, want %d:\n%s\nlog:\n%s", got, n, want, logs.String())
				}
			}

			// No row may print a secret, its digest, or an address.
			for _, bad := range []string{
				runningSecret, rotatedSecret, digest(runningSecret),
				digest(rotatedSecret), "203.0.113.9", "127.0.0.1", "10.0.0.0/8",
			} {
				if strings.Contains(logs.String(), bad) {
					t.Errorf("the lines contain %q:\n%s", bad, logs.String())
				}
			}
		})
	}
}

// The interval is fixed at startup, so a reload that changes it says so, where
// it has an effect.
func TestReloadHandler_StartupScopedPollInterval(t *testing.T) {
	const repo = "https://github.com/org/content.git"
	const line = `level=WARN msg="sync.poll_interval change ignored until restart — the interval is fixed at startup"`
	cfg := func(strategy, repo, interval string) *config.Config {
		c := builderConfig(strategy, repo)
		c.Sync.PollInterval = interval
		return c
	}
	change := func(from, to string) string {
		return line + " running_poll_interval=" + from + " config_poll_interval=" + to
	}
	for _, tc := range []struct {
		name    string
		running *config.Config
		reloads []*config.Config
		want    string // the one drift line, or none
	}{
		{"poll", cfg("poll", repo, "5m"), []*config.Config{cfg("poll", repo, "1m"), cfg("poll", repo, "1m"), cfg("poll", repo, "60s")}, change("5m0s", "1m0s")},
		{"webhook", cfg("webhook", repo, "5m"), []*config.Config{cfg("webhook", repo, "1m")}, change("5m0s", "1m0s")},
		{"webhook, added", cfg("webhook", repo, ""), []*config.Config{cfg("webhook", repo, "1m")}, change("none", "1m0s")},
		{"webhook, removed", cfg("webhook", repo, "5m"), []*config.Config{cfg("webhook", repo, "")}, change("5m0s", "none")},
		{"another spelling", cfg("poll", repo, "5m"), []*config.Config{cfg("poll", repo, "300s")}, ""},
		{"watch", cfg("watch", repo, "5m"), []*config.Config{cfg("watch", repo, "1m")}, ""},
		{"sidecar", cfg("sidecar", repo, "5m"), []*config.Config{cfg("sidecar", repo, "1m")}, ""},
		{"webhook without a repo", cfg("webhook", "", "5m"), []*config.Config{cfg("webhook", "", "1m")}, ""},
		{"the strategy changed too", cfg("poll", repo, "5m"), []*config.Config{cfg("webhook", repo, "1m")}, lineStrategy + " running_strategy=poll config_strategy=webhook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, logger := driftLogger()
			handler := newReloadHandler(func(*config.Config) {}, tc.running.Sync.Repo, "main", "", "",
				startupServerConfigFrom(tc.running), logger)
			for _, reload := range tc.reloads {
				handler(reload)
			}

			want := 0
			if tc.want != "" {
				want = 1
				if countWholeLines(logs.String(), tc.want) != 1 {
					t.Errorf("want the line %s, got:\n%s", tc.want, logs.String())
				}
			}
			if got := strings.Count(logs.String(), "change ignored until restart"); got != want {
				t.Errorf("drift lines = %d, want %d:\n%s", got, want, logs.String())
			}
		})
	}
}

// siteFile is a webhook site.yaml for the loader tests.
const siteFile = `sync:
  strategy: webhook
  webhook:
    path: /api/webhook
    allowed_events: [push]
    branch_filter: main
    rate_limit: 10
`

// loaderOver builds a real loader over a config directory, the way main does.
func loaderOver(t *testing.T, yaml string, logger *slog.Logger) *config.Loader {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "site.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFS, err := overlayfs.NewFromPaths("", "", dir, fstest.MapFS{})
	if err != nil {
		t.Fatalf("config overlay: %v", err)
	}

	return config.NewLoader(cfgFS, config.WithLogger(logger))
}

// A rotation replaces the file; the process sees it and reports only that the
// value it started with is stale. A file that is too short fails the whole
// reload. #327
func TestLoader_SecretFileRotation(t *testing.T) {
	dir := t.TempDir()
	// replace writes the file the way an operator does: a rename
	// over the same path, not a different path.
	replace := func(path, value string) {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(value+"\n"), 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	short := filepath.Join(dir, "short")
	replace(short, "short")
	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", "")

	t.Run("a rotation is reported", func(t *testing.T) {
		file := filepath.Join(dir, "running")
		replace(file, runningSecret)
		t.Setenv("BLOGFLOW_WEBHOOK_SECRET_FILE", file)
		logs, logger := driftLogger()
		loader := loaderOver(t, siteFile, logger)
		if _, err := loader.Load(); err != nil {
			t.Fatalf("load: %v", err)
		}
		running := startupServerConfigFrom(loader.Get())

		replace(file, rotatedSecret)
		next, err := loader.Reload()
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		warnStartupServerDrift(running, logger)(next)

		if got := countWholeLines(logs.String(), lineSecret); got != 1 {
			t.Errorf("the secret line appears %d times, want 1:\n%s", got, logs.String())
		}
		for _, bad := range []string{runningSecret, rotatedSecret} {
			if strings.Contains(logs.String(), bad) {
				t.Errorf("the log contains %q", bad)
			}
		}
		// A later print of this struct must not show the key, so it holds a digest.
		if printed := fmt.Sprintf("%+v", startupServerConfigFrom(next)); strings.Contains(printed, rotatedSecret) {
			t.Errorf("the printed value contains the secret: %s", printed)
		}
	})

	t.Run("a bad file never falls back to the variable", func(t *testing.T) {
		bad := filepath.Join(dir, "bad")
		if err := os.MkdirAll(filepath.Join(bad, "adir"), 0o750); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"missing", "empty", "adir", "short", "unreadable"} {
			path := filepath.Join(bad, name)
			if name != "missing" && name != "adir" {
				replace(path, map[string]string{
					"empty": "", "adir": "", "short": strings.Repeat("s", 31),
					"unreadable": runningSecret,
				}[name])
			}
			if name == "unreadable" {
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
				if os.Geteuid() == 0 {
					continue // a root user reads anything
				}
			}
			t.Setenv("BLOGFLOW_WEBHOOK_SECRET", runningSecret)
			t.Setenv("BLOGFLOW_WEBHOOK_SECRET_FILE", path)
			if _, err := loaderOver(t, siteFile, slog.New(slog.DiscardHandler)).Load(); err == nil {
				t.Errorf("%s: a bad file fell back to the variable", name)
			} else if strings.Contains(err.Error(), runningSecret) {
				t.Errorf("%s: the error holds the variable's secret", name)
			}
		}
	})

	t.Run("a file that is too short fails the reload", func(t *testing.T) {
		good := filepath.Join(dir, "good")
		replace(good, runningSecret)
		t.Setenv("BLOGFLOW_WEBHOOK_SECRET_FILE", good)
		logs, logger := driftLogger()
		loader := loaderOver(t, siteFile, logger)
		if _, err := loader.Load(); err != nil {
			t.Fatalf("load: %v", err)
		}
		running := startupServerConfigFrom(loader.Get())

		t.Setenv("BLOGFLOW_WEBHOOK_SECRET_FILE", short)
		if _, err := loader.Reload(); err == nil || !strings.Contains(err.Error(), "must be >= 32 bytes") {
			t.Fatalf("a five-byte file must fail the reload, got %v", err)
		}
		if got := loader.Get().Sync.Webhook.Secret; got != runningSecret {
			t.Error("the running secret changed")
		}
		warnStartupServerDrift(running, logger)(loader.Get())
		if got := strings.Count(logs.String(), "change ignored until restart"); got != 0 {
			t.Errorf("drift lines = %d, want 0", got)
		}
	})
}

// An allowlist with no trusted proxy gets one hint at startup, because BlogFlow
// cannot see whether a proxy forwards the requests. #320
func TestBuildSyncStrategy_WarnsAboutAnAllowlistWithoutAProxy(t *testing.T) {
	cases := []struct {
		name  string
		tweak func(*config.Config)
		want  bool
	}{
		{"webhook, allowlist, no proxy", nil, true},
		{"a listed proxy", func(c *config.Config) { c.Server.TrustedProxyCIDRs = []string{"10.0.0.0/8"} }, false},
		{"no allowlist", func(c *config.Config) { c.Sync.Webhook.AllowedIPs = nil }, false},
		{"the watch strategy", func(c *config.Config) { c.Sync.Strategy = "watch" }, false},
	}
	for _, c := range cases {
		logs, logger := driftLogger()
		if _, err := buildSyncStrategy(webhookConfig(c.tweak), func() error { return nil }, nil, "", nil, "main", "", "", builderIP{}, logger); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := strings.Contains(logs.String(), "webhook allowed_ips without a trusted proxy"); got != c.want {
			t.Errorf("%s: warned=%v, want %v:\n%s", c.name, got, c.want, logs.String())
		}
		if strings.Contains(logs.String(), "127.0.0.1") {
			t.Errorf("%s: the line prints an address", c.name)
		}
		if c.want && !strings.Contains(logs.String(), "correct if your Git provider connects to BlogFlow directly") {
			t.Errorf("%s: the line does not say that a direct connection is correct", c.name)
		}
	}
}
