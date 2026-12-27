package main

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/config"
)

// startupWarnCountLogger captures WARN lines for counting.
func startupWarnLogger() (*strings.Builder, *slog.Logger) {
	buf := &strings.Builder{}
	return buf, slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func countInsecure(lines string) int {
	return strings.Count(lines, "insecure content repository")
}

func countDrift(lines, field string) int {
	return strings.Count(lines, field+" change ignored until restart")
}

// TestApplyRepoOverride_RefusesBadFlagValues: the --content-repo check is a
// tested function, not six lines inside main, and a refusal returns (nil, err)
// so an ignored error cannot continue with a usable config.
func TestApplyRepoOverride_RefusesBadFlagValues(t *testing.T) {
	tests := []struct {
		name          string
		repo          string
		allowInsecure bool
		wantErr       bool
	}{
		{name: "http without the opt-in", repo: "http://127.0.0.1:1/content.git", wantErr: true},
		{name: "http with the opt-in", repo: "http://127.0.0.1:1/content.git", allowInsecure: true},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http with credentials and the opt-in", repo: "http://u:tok@127.0.0.1:1/content.git",
			allowInsecure: true, wantErr: true,
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http with credentials without the opt-in", repo: "http://u:tok@127.0.0.1:1/content.git",
			wantErr: true,
		},
		{name: "https", repo: "https://github.com/org/content.git"},
		{name: "scp style", repo: "git@github.com:org/content.git"},
		{name: "https with a query", repo: "https://github.com/org/content.git?x", wantErr: true},
		{name: "ftp", repo: "ftp://127.0.0.1/content.git", allowInsecure: true, wantErr: true},
		{name: "local with the opt-in", repo: "/srv/content", allowInsecure: true},
		{name: "local without the opt-in", repo: "/srv/content", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Sync.AllowInsecureRepo = tt.allowInsecure
			cfg.Sync.Repo = "https://github.com/org/from-file.git"
			cfg.Sync.Branch = "file-branch"

			_, logger := startupWarnLogger()
			got, err := applyRepoOverride(cfg, tt.repo, "main", logger)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("applyRepoOverride(%q) = nil error, want refusal", tt.repo)
				}
				if got != nil {
					t.Errorf("a refusal must return a nil config, got %+v", got)
				}
				// The input must not be mutated.
				if cfg.Sync.Repo != "https://github.com/org/from-file.git" || cfg.Sync.Branch != "file-branch" {
					t.Errorf("input config was mutated: repo=%q branch=%q", cfg.Sync.Repo, cfg.Sync.Branch)
				}
				return
			}
			if err != nil {
				t.Fatalf("applyRepoOverride(%q) = %v, want accepted", tt.repo, err)
			}
			if got == nil {
				t.Fatal("expected a config")
			}
			if got.Sync.Repo != tt.repo {
				t.Errorf("Sync.Repo = %q, want the flag value %q", got.Sync.Repo, tt.repo)
			}
			if got.Sync.Branch != "main" {
				t.Errorf("Sync.Branch = %q, want main", got.Sync.Branch)
			}
			// The original stays untouched.
			if cfg.Sync.Repo != "https://github.com/org/from-file.git" {
				t.Errorf("input config was mutated: repo=%q", cfg.Sync.Repo)
			}
		})
	}
}

// TestApplyRepoOverride_StartupWarnCounts pins the exact number of exception
// warnings at startup, keyed on the effective repository after the flags.
func TestApplyRepoOverride_StartupWarnCounts(t *testing.T) {
	const (
		httpRepo  = "http://127.0.0.1:1/content.git"
		httpsRepo = "https://github.com/org/content.git"
	)
	tests := []struct {
		name      string
		cfgRepo   string
		flagRepo  string
		wantWarns int
	}{
		{name: "insecure file repo", cfgRepo: httpRepo, wantWarns: 1},
		{name: "insecure file and flag repo", cfgRepo: httpRepo, flagRepo: httpRepo, wantWarns: 1},
		{name: "insecure file repo overridden by https flag", cfgRepo: httpRepo, flagRepo: httpsRepo, wantWarns: 0},
		{name: "secure file repo with insecure flag", cfgRepo: httpsRepo, flagRepo: httpRepo, wantWarns: 1},
		{name: "secure file repo", cfgRepo: httpsRepo, wantWarns: 0},
		{name: "no repo at all", wantWarns: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Sync.AllowInsecureRepo = true // the opt-in that makes any of these acceptable
			cfg.Sync.Repo = tt.cfgRepo

			logs, logger := startupWarnLogger()
			if _, err := applyRepoOverride(cfg, tt.flagRepo, "", logger); err != nil {
				t.Fatalf("applyRepoOverride: %v", err)
			}
			if got := countInsecure(logs.String()); got != tt.wantWarns {
				t.Errorf("startup exception warnings = %d, want %d\n%s", got, tt.wantWarns, logs.String())
			}
			// No URL in any warning line.
			for _, want := range []string{httpRepo, httpsRepo} {
				if want != "" && strings.Contains(logs.String(), want) {
					t.Errorf("a warning line names the URL: %s", logs.String())
				}
			}
		})
	}
}

// TestApplyRepoOverride_RunsWithNoFlags pins that the startup warning is emitted
// for a repository that came from the config file, i.e. without any flag.
func TestApplyRepoOverride_RunsWithNoFlags(t *testing.T) {
	cfg := config.Default()
	cfg.Sync.AllowInsecureRepo = true
	cfg.Sync.Repo = "http://127.0.0.1:1/content.git"

	logs, logger := startupWarnLogger()
	got, err := applyRepoOverride(cfg, "", "", logger)
	if err != nil {
		t.Fatalf("applyRepoOverride: %v", err)
	}
	if got.Sync.Repo != cfg.Sync.Repo {
		t.Errorf("Sync.Repo = %q, want unchanged %q", got.Sync.Repo, cfg.Sync.Repo)
	}
	if n := countInsecure(logs.String()); n != 1 {
		t.Errorf("startup exception warnings = %d, want 1\n%s", n, logs.String())
	}
}

// TestEffectiveSyncTarget pins the single merge rule: a flag wins over the file,
// and an empty branch means "main".
func TestEffectiveSyncTarget(t *testing.T) {
	cfg := config.Default()
	cfg.Sync.Repo = "https://github.com/org/file.git"
	cfg.Sync.Branch = "develop"

	tests := []struct {
		name       string
		flagRepo   string
		flagBranch string
		wantRepo   string
		wantBranch string
	}{
		{name: "no flags", wantRepo: cfg.Sync.Repo, wantBranch: "develop"},
		{name: "repo flag wins", flagRepo: "https://github.com/org/flag.git", wantRepo: "https://github.com/org/flag.git", wantBranch: "develop"},
		{name: "branch flag wins", flagBranch: "main", wantRepo: cfg.Sync.Repo, wantBranch: "main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, branch := effectiveSyncTarget(tt.flagRepo, tt.flagBranch, cfg)
			if repo != tt.wantRepo || branch != tt.wantBranch {
				t.Errorf("got (%q, %q), want (%q, %q)", repo, branch, tt.wantRepo, tt.wantBranch)
			}
		})
	}

	// An empty branch in the config means "main".
	empty := config.Default()
	empty.Sync.Branch = ""
	if _, branch := effectiveSyncTarget("", "", empty); branch != "main" {
		t.Errorf("branch = %q, want main", branch)
	}
}

// TestReloadHandlerWarnings pins the reload cadence: one exception warning per
// successful reload while the running target is plaintext or local, none when it
// is secure, plus the once-per-value drift warning.
func TestReloadHandlerWarnings(t *testing.T) {
	const (
		httpRepo    = "http://127.0.0.1:1/content.git"
		httpsRepo   = "https://github.com/org/content.git"
		otherHTTPS  = "https://github.com/org/other.git"
		contentRepo = httpRepo
	)

	newCfg := func(repo string, allowInsecure bool) *config.Config {
		cfg := config.Default()
		cfg.Sync.Repo = repo
		cfg.Sync.AllowInsecureRepo = allowInsecure
		return cfg
	}

	t.Run("insecure running target warns on every reload", func(t *testing.T) {
		logs, logger := startupWarnLogger()
		handler := newReloadHandler(func(*config.Config) {}, contentRepo, "main", "", "", startupServerConfigFrom(config.Default()), logger)
		cfg := newCfg(contentRepo, true)
		handler(cfg)
		handler(cfg)
		handler(cfg)
		if got := countInsecure(logs.String()); got != 3 {
			t.Errorf("exception warnings = %d, want 3 (one per reload)\n%s", got, logs.String())
		}
		if got := countDrift(logs.String(), "sync.repo"); got != 0 {
			t.Errorf("drift warnings = %d, want 0 for an unchanged repo\n%s", got, logs.String())
		}
		// No exception line may name the repository.
		for _, value := range []string{contentRepo, "127.0.0.1"} {
			if strings.Contains(logs.String(), value) {
				t.Errorf("a warning line names the URL: %s", logs.String())
			}
		}
	})

	t.Run("url fixed and opt-in dropped", func(t *testing.T) {
		logs, logger := startupWarnLogger()
		handler := newReloadHandler(func(*config.Config) {}, contentRepo, "main", "", "", startupServerConfigFrom(config.Default()), logger)
		fixed := newCfg(httpsRepo, false)
		handler(fixed)
		handler(fixed)
		if got := countInsecure(logs.String()); got != 2 {
			t.Errorf("exception warnings = %d, want 2\n%s", got, logs.String())
		}
		if got := countDrift(logs.String(), "sync.repo"); got != 1 {
			t.Errorf("drift warnings = %d, want 1 (once per distinct value)\n%s", got, logs.String())
		}
		if !strings.Contains(logs.String(), "transport=http") {
			t.Errorf("the drift line should name the running transport:\n%s", logs.String())
		}
	})

	t.Run("insecure flag repo with the opt-in dropped", func(t *testing.T) {
		logs, logger := startupWarnLogger()
		handler := newReloadHandler(func(*config.Config) {}, contentRepo, "main", contentRepo, "", startupServerConfigFrom(config.Default()), logger)
		// The file has no repo and no opt-in; the flag still supplies the target.
		empty := config.Default()
		handler(empty)
		handler(empty)
		if got := countInsecure(logs.String()); got != 2 {
			t.Errorf("exception warnings = %d, want 2\n%s", got, logs.String())
		}
	})

	t.Run("secure running target is silent", func(t *testing.T) {
		logs, logger := startupWarnLogger()
		handler := newReloadHandler(func(*config.Config) {}, httpsRepo, "main", "", "", startupServerConfigFrom(config.Default()), logger)
		handler(newCfg(otherHTTPS, false))
		if got := countInsecure(logs.String()); got != 0 {
			t.Errorf("exception warnings = %d, want 0\n%s", got, logs.String())
		}
	})

	t.Run("flag repo and branch produce no drift warning", func(t *testing.T) {
		logs, logger := startupWarnLogger()
		// The flag supplies both fields; the file names different values.
		handler := newReloadHandler(func(*config.Config) {}, httpsRepo, "main", httpsRepo, "main", startupServerConfigFrom(config.Default()), logger)
		handler(newCfg(otherHTTPS, false)) // file branch is "" -> main after the merge rule
		if got := countDrift(logs.String(), "sync.repo"); got != 0 {
			t.Errorf("sync.repo drift warnings = %d, want 0 when the flag wins\n%s", got, logs.String())
		}
		if got := countDrift(logs.String(), "sync.branch"); got != 0 {
			t.Errorf("sync.branch drift warnings = %d, want 0 when the flag wins\n%s", got, logs.String())
		}
	})

	t.Run("file values drift when no flag is set", func(t *testing.T) {
		logs, logger := startupWarnLogger()
		handler := newReloadHandler(func(*config.Config) {}, httpsRepo, "main", "", "", startupServerConfigFrom(config.Default()), logger)
		handler(newCfg(otherHTTPS, false))
		if got := countDrift(logs.String(), "sync.repo"); got != 1 {
			t.Errorf("sync.repo drift warnings = %d, want 1\n%s", got, logs.String())
		}
	})
}
