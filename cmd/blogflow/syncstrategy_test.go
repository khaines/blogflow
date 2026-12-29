package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// builderSecret is a test-only HMAC secret (the constructor needs >= 32 bytes).
const builderSecret = "builder-test-secret-min-32-bytes!" //nolint:gosec // G101: test-only value, not a credential

// reloadCounter records how many times a ContentReloader ran.
type reloadCounter struct {
	mu    sync.Mutex
	calls int
}

func (r *reloadCounter) reload() error {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()

	return nil
}

func (r *reloadCounter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.calls
}

// builderPuller records the pulls the strategy's worker performs.
type builderPuller struct {
	mu      sync.Mutex
	calls   int
	repos   []string
	entered chan struct{}
}

func newBuilderPuller() *builderPuller {
	return &builderPuller{entered: make(chan struct{}, 8)}
}

func (b *builderPuller) CloneOrPull(_ context.Context, repoURL, _, _ string) (bool, error) {
	b.mu.Lock()
	b.calls++
	b.repos = append(b.repos, repoURL)
	b.mu.Unlock()
	b.entered <- struct{}{}

	return false, nil
}

func (b *builderPuller) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.calls
}

// builderIP resolves the client IP from RemoteAddr only.
type builderIP struct{}

func (builderIP) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host == "" {
		return r.RemoteAddr
	}

	return host
}

// logBuffer is a concurrency-safe slog sink: the worker goroutine and the test
// both write to it.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func newLogBuffer() *logBuffer { return &logBuffer{} }

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

func builderLogger(buf io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// deliverSignedPush sends one correctly signed push delivery through the
// webhook handler the strategy exposes.
func deliverSignedPush(t *testing.T, strategy gitops.Strategy) int {
	t.Helper()

	ws, ok := strategy.(*gitops.WebhookStrategy)
	if !ok {
		t.Fatalf("strategy is %T, want *gitops.WebhookStrategy", strategy)
	}

	payload, err := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	mac := hmac.New(sha256.New, []byte(builderSecret))
	mac.Write(payload)

	req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", "push")
	req.RemoteAddr = "192.0.2.130:1234"

	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	return rec.Code
}

func builderConfig(strategy, repo string) *config.Config {
	cfg := config.Default()
	cfg.Sync.Strategy = strategy
	cfg.Sync.Repo = repo
	cfg.Sync.Branch = "main"
	cfg.Sync.Webhook = config.WebhookConfig{
		Path:         "/hooks/git",
		Secret:       builderSecret,
		BranchFilter: "main",
	}

	return cfg
}

// TestBuildSyncStrategy_WebhookWiring pins the arm F05/F12 care about: with a
// repo, a puller and --content, a delivery drives the wired puller.
func TestBuildSyncStrategy_WebhookWiring(t *testing.T) {
	puller := newBuilderPuller()
	logs := newLogBuffer()

	strategy, err := buildSyncStrategy(
		builderConfig("webhook", "https://example.com/repo.git"),
		func() error { return nil }, nil, "",
		puller, "main", "/data/content", "/data/content", builderIP{}, builderLogger(logs),
	)
	if err != nil {
		t.Fatalf("buildSyncStrategy: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if startErr := strategy.Start(ctx); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = strategy.Stop(stopCtx)
	})

	if code := deliverSignedPush(t, strategy); code != http.StatusOK {
		t.Fatalf("delivery status = %d, want 200", code)
	}

	select {
	case <-puller.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the wired puller was never called: the delivery did not reach the worker")
	}

	if got := puller.callCount(); got != 1 {
		t.Fatalf("pulls = %d, want 1", got)
	}
	puller.mu.Lock()
	defer puller.mu.Unlock()
	if puller.repos[0] != "https://example.com/repo.git" {
		t.Errorf("pull repo = %q, want the configured sync.repo", puller.repos[0])
	}
}

// TestBuildSyncStrategy_ArmsTable covers every wiring arm. The behaviour under
// test is whether a delivery reaches the puller, not which function was called.
func TestBuildSyncStrategy_ArmsTable(t *testing.T) {
	const repo = "https://example.com/repo.git"

	tests := []struct {
		name        string
		strategy    string
		repo        string
		puller      bool
		contentPath string
		wantPull    bool
		wantLog     string
		wantLevel   string
	}{
		{
			name: "webhook wired", strategy: "webhook", repo: repo, puller: true,
			contentPath: "/data/content", wantPull: true, wantLog: "webhook sync will pull from git",
		},
		{
			name: "webhook no puller warns", strategy: "webhook", repo: repo,
			contentPath: "/data/content", wantPull: false,
			wantLog: "git puller unavailable", wantLevel: "level=WARN",
		},
		{
			name: "webhook no repo does not pull", strategy: "webhook", repo: "",
			puller: true, contentPath: "/data/content", wantPull: false,
		},
		{
			name: "webhook without --content errors", strategy: "webhook", repo: repo, puller: true,
			contentPath: "", wantPull: false,
			wantLog: "--content is not set, so a pulled checkout would not be served", wantLevel: "level=ERROR",
		},
		{
			name: "poll without --content errors", strategy: "poll", repo: repo, puller: true,
			contentPath: "", wantPull: false,
			wantLog: "--content is not set, so a pulled checkout would not be served", wantLevel: "level=ERROR",
		},
		{
			name: "watch does not pull", strategy: "watch", repo: repo, puller: true,
			contentPath: "/data/content", wantPull: false,
		},
		{
			name: "sidecar does not pull", strategy: "sidecar", repo: repo, puller: true,
			contentPath: "/data/content", wantPull: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := builderConfig(tc.strategy, tc.repo)
			if tc.strategy == "poll" {
				cfg.Sync.PollInterval = "30s"
			}
			logs := newLogBuffer()
			puller := newBuilderPuller()

			var pull gitops.PullExecutor
			if tc.puller {
				pull = puller
			}

			strategy, err := buildSyncStrategy(cfg, func() error { return nil }, nil, "",
				pull, "main", tc.contentPath, tc.contentPath, builderIP{}, builderLogger(logs))
			if err != nil {
				t.Fatalf("buildSyncStrategy: %v", err)
			}

			// Only the webhook arm can be driven by a delivery; the poll arm is
			// checked on its puller wiring below instead.
			if tc.strategy == "webhook" {
				ctx, cancel := context.WithCancel(context.Background())
				if startErr := strategy.Start(ctx); startErr != nil {
					cancel()
					t.Fatalf("Start: %v", startErr)
				}
				if code := deliverSignedPush(t, strategy); code != http.StatusOK {
					cancel()
					t.Fatalf("delivery status = %d, want 200", code)
				}

				if tc.wantPull {
					select {
					case <-puller.entered:
					case <-time.After(5 * time.Second):
						t.Fatal("expected the delivery to reach the wired puller")
					}
				} else {
					if got := puller.callCount(); got != 0 {
						t.Errorf("pulls = %d, want 0 (this arm must not pull)", got)
					}
				}

				stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = strategy.Stop(stopCtx)
				stopCancel()
				cancel()
			}

			if tc.wantLog != "" {
				out := logs.String()
				if !strings.Contains(out, tc.wantLog) {
					t.Errorf("expected log %q, got:\n%s", tc.wantLog, out)
				}
				if tc.wantLevel != "" && !strings.Contains(out, tc.wantLevel) {
					t.Errorf("expected %s, got:\n%s", tc.wantLevel, out)
				}
			}
		})
	}
}

// A set sync.poll_interval that starts no pull gets one WARN that says why.
func TestBuildSyncStrategy_PollIntervalIgnored(t *testing.T) {
	const repo = "https://github.com/org/content.git"
	const noPull = `effect="BlogFlow does not pull from git: sync.repo or --content is not set, or the git credentials could not be loaded"`
	for _, tc := range []struct {
		name, strategy, repo, content, interval string
		puller                                  bool
		effect                                  string // empty: no WARN
	}{
		{"watch", "watch", "", "/data/content", "5m", false, `effect="after the start, BlogFlow does not pull; it reacts to file changes in the content directory"`},
		{"watch without the key", "watch", "", "/data/content", "", false, ""},
		{"sidecar", "sidecar", "", "/data/content", "5m", false, `effect="git-sync decides when to pull; set its --period instead"`},
		{"webhook without a repo", "webhook", "", "/data/content", "5m", true, noPull},
		{"webhook without a puller", "webhook", repo, "/data/content", "5m", false, noPull},
		{"webhook without --content", "webhook", repo, "", "5m", true, noPull},
		{"webhook that pulls", "webhook", repo, "/data/content", "5m", true, ""},
		{"poll", "poll", repo, "/data/content", "5m", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := builderConfig(tc.strategy, tc.repo)
			cfg.Sync.PollInterval = tc.interval
			var puller gitops.PullExecutor
			if tc.puller {
				puller = newBuilderPuller()
			}
			logs := newLogBuffer()

			if _, err := buildSyncStrategy(cfg, func() error { return nil }, nil, "", puller, "main", "/data/content", tc.content, builderIP{}, builderLogger(logs)); err != nil {
				t.Fatalf("buildSyncStrategy: %v", err)
			}

			var lines []string
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "sync.poll_interval is ignored") {
					lines = append(lines, line)
				}
			}
			if tc.effect == "" {
				if len(lines) != 0 {
					t.Errorf("unexpected WARN:\n%s", logs.String())
				}
				return
			}
			want := `level=WARN msg="sync.poll_interval is ignored" strategy=` + tc.strategy + ` poll_interval=5m ` + tc.effect
			if len(lines) != 1 || !strings.Contains(lines[0], want) {
				t.Errorf("lines = %q, want one with %q", lines, want)
			}
		})
	}
}

// A branch_filter that differs from the branch BlogFlow pulls gets one WARN
// at startup, with the two effect texts; every arm without a puller, and
// every configuration that matches, gets none.
func TestBuildSyncStrategy_BranchFilterMismatch(t *testing.T) {
	const repo = "https://github.com/org/content.git"
	const noInterval = "a push to the pulled branch starts no pull, so the site shows it only after a restart or a delivery that starts a pull"
	const withInterval = "a push to the pulled branch starts no pull; BlogFlow picks it up on the next pull on sync.poll_interval that succeeds, which can be more than one interval later"

	for _, tc := range []struct {
		name, strategy, repo, interval, filter, branch string
		puller, cfgBranchDiffers                       bool
		effect                                         string // empty: no WARN
	}{
		{name: "mismatch without an interval", strategy: "webhook", repo: repo, filter: "main", branch: "trunk", puller: true, effect: noInterval},
		{name: "mismatch with an interval", strategy: "webhook", repo: repo, interval: "5m", filter: "main", branch: "trunk", puller: true, effect: withInterval},
		{name: "equal values", strategy: "webhook", repo: repo, filter: "trunk", branch: "trunk", puller: true},
		{name: "empty filter", strategy: "webhook", repo: repo, filter: "", branch: "trunk", puller: true},
		{name: "no puller", strategy: "webhook", repo: repo, filter: "main", branch: "trunk"},
		{name: "no repo", strategy: "webhook", filter: "main", branch: "trunk", puller: true},
		{name: "poll strategy", strategy: "poll", repo: repo, interval: "5m", filter: "main", branch: "trunk", puller: true},
		// The comparison uses the branch that is really pulled, not cfg.Sync.Branch:
		// the file names trunk, the pull target is main, and the filter matches the
		// pull target.
		{name: "file branch differs, filter matches the pulled branch", strategy: "webhook", repo: repo, filter: "main", branch: "main", puller: true, cfgBranchDiffers: true},
		// A flag-driven match does not warn: --content-branch wins, and the filter
		// equals the flag value.
		{name: "flag-driven match", strategy: "webhook", repo: repo, filter: "develop", branch: "develop", puller: true},
		{name: "flag-driven mismatch", strategy: "webhook", repo: repo, filter: "main", branch: "develop", puller: true, effect: noInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := builderConfig(tc.strategy, tc.repo)
			cfg.Sync.PollInterval = tc.interval
			cfg.Sync.Webhook.BranchFilter = tc.filter
			if tc.cfgBranchDiffers {
				cfg.Sync.Branch = "trunk"
			}
			var puller gitops.PullExecutor
			if tc.puller {
				puller = newBuilderPuller()
			}
			logs := newLogBuffer()

			if _, err := buildSyncStrategy(cfg, func() error { return nil }, nil, "", puller, tc.branch, "/data/content", "/data/content", builderIP{}, builderLogger(logs)); err != nil {
				t.Fatalf("buildSyncStrategy: %v", err)
			}

			var lines []string
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "sync.webhook.branch_filter differs from the branch BlogFlow pulls") {
					lines = append(lines, line)
				}
			}
			if tc.effect == "" {
				if len(lines) != 0 {
					t.Errorf("unexpected WARN:\n%s", logs.String())
				}

				return
			}
			want := `level=WARN msg="sync.webhook.branch_filter differs from the branch BlogFlow pulls" strategy=` +
				tc.strategy + ` branch_filter=` + tc.filter + ` branch=` + tc.branch + ` effect="` + tc.effect + `"`
			if len(lines) != 1 || !strings.Contains(lines[0], want) {
				t.Errorf("lines = %q, want one with %q", lines, want)
			}
		})
	}
}

// With sync.poll_interval, the wired webhook strategy pulls without a delivery,
// and its start line says how often.
func TestBuildSyncStrategy_WebhookPullsOnInterval(t *testing.T) {
	for _, interval := range []string{"30s", ""} {
		synctest.Test(t, func(t *testing.T) {
			cfg := builderConfig("webhook", "https://github.com/org/content.git")
			cfg.Sync.PollInterval = interval
			puller, logs := newBuilderPuller(), newLogBuffer()
			strategy, err := buildSyncStrategy(cfg, func() error { return nil }, nil, "", puller, "main", "/data/content", "/data/content", builderIP{}, builderLogger(logs))
			if err != nil {
				t.Fatalf("buildSyncStrategy: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer func() {
				cancel()
				_ = strategy.Stop(context.Background())
			}()
			if err := strategy.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}

			time.Sleep(31 * time.Second)
			synctest.Wait()

			want, field := 0, false
			if interval != "" {
				want, field = 1, true
			}
			if got := puller.callCount(); got != want {
				t.Errorf("interval %q: pulls = %d, want %d", interval, got, want)
			}
			if got := strings.Contains(logs.String(), "branch=main poll_interval=30s"); got != field || strings.Contains(logs.String(), "poll_interval=0s") {
				t.Errorf("interval %q: start line:\n%s", interval, logs.String())
			}
		})
	}
}

// TestBuildSyncStrategy_WatchSetsDirs pins the watch arm.
func TestBuildSyncStrategy_WatchSetsDirs(t *testing.T) {
	strategy, err := buildSyncStrategy(builderConfig("watch", ""), func() error { return nil },
		nil, "", nil, "main", "", "/data/content", builderIP{}, builderLogger(io.Discard))
	if err != nil {
		t.Fatalf("buildSyncStrategy: %v", err)
	}
	if _, ok := strategy.(*gitops.WatchStrategy); !ok {
		t.Fatalf("strategy is %T, want *gitops.WatchStrategy", strategy)
	}
}

// TestSyncTargetDriftWarner pins F16: a hot reload that changes a restart-scoped
// sync field is reported once per distinct configured value.
func TestSyncTargetDriftWarner(t *testing.T) {
	logs := newLogBuffer()
	warn := syncTargetDriftWarner("https://example.com/old.git", "main", "", "", builderLogger(logs))

	cfg := builderConfig("webhook", "https://example.com/new.git")
	cfg.Sync.Branch = "develop"
	warn(cfg, "", false)

	out := logs.String()
	if !strings.Contains(out, "sync.repo change ignored until restart") {
		t.Errorf("expected the sync.repo warning, got:\n%s", out)
	}
	if !strings.Contains(out, "running_repo=https://example.com/old.git") ||
		!strings.Contains(out, "config_repo=https://example.com/new.git") {
		t.Errorf("expected running_repo/config_repo fields, got:\n%s", out)
	}
	if !strings.Contains(out, "sync.branch change ignored until restart") ||
		!strings.Contains(out, "running_branch=main") ||
		!strings.Contains(out, "config_branch=develop") {
		t.Errorf("expected the sync.branch warning with both fields, got:\n%s", out)
	}

	// The same configured value is not reported twice.
	warn(cfg, "", false)
	if got := strings.Count(logs.String(), "sync.repo change ignored until restart"); got != 1 {
		t.Errorf("sync.repo warning emitted %d times, want 1 (once per distinct value)", got)
	}

	// A different value is reported.
	cfg2 := builderConfig("webhook", "https://example.com/third.git")
	warn(cfg2, "", false)
	if got := strings.Count(logs.String(), "sync.repo change ignored until restart"); got != 2 {
		t.Errorf("sync.repo warning emitted %d times after a new value, want 2", got)
	}

	// Credentials embedded in sync.repo are redacted.
	logs3 := newLogBuffer()
	warn3 := syncTargetDriftWarner("https://example.com/old.git", "main", "", "", builderLogger(logs3))
	leaky := builderConfig("webhook", "https://x-access-token:SECRET@example.com/new.git")
	warn3(leaky, "", false)
	if strings.Contains(logs3.String(), "SECRET") {
		t.Errorf("sync.repo warning leaked a credential:\n%s", logs3.String())
	}
}

// TestBootstrapThenBuildSyncStrategy_NoPullerIsUntypedNil is the composition test
// for R2-F01: it mirrors main's two calls in the same order with the same
// argument order, forces bootstrapContent down its auth-failure path, and then
// builds a strategy from the result. A typed-nil *gitops.Puller handed to
// gitops.PullExecutor would pass every `== nil` check downstream and panic on the
// first pull, so the nil must survive the hand-off as an untyped nil.
func TestBootstrapThenBuildSyncStrategy_NoPullerIsUntypedNil(t *testing.T) {
	// LoadAuthFromEnv reads BLOGFLOW_GIT_SSH_KEY first and validates the path, so
	// a missing key takes the auth-failure branch before any network work.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", filepath.Join(t.TempDir(), "missing-deploy-key"))

	contentDir := t.TempDir()

	t.Run("webhook arm does not panic and rescans locally", func(t *testing.T) {
		cfg := builderConfig("webhook", "https://example.com/repo.git")
		logs := newLogBuffer()
		logger := builderLogger(logs)

		pe, branch, dest, _ := bootstrapContent(cfg, contentDir, logger)

		if !strings.Contains(logs.String(), "failed to load git auth") {
			t.Fatalf("expected the auth-failure branch, got:\n%s", logs.String())
		}
		if pe != nil {
			t.Fatalf("bootstrapContent returned a non-nil puller (%T) after an auth failure; a typed nil here defeats every `== nil` check downstream", pe)
		}
		if branch != "main" || dest != contentDir {
			t.Fatalf("bootstrapContent returns branch=%q dest=%q, want main and %q", branch, dest, contentDir)
		}

		reloads := &reloadCounter{}
		strategy, err := buildSyncStrategy(cfg, reloads.reload, nil, "", pe, branch, dest, contentDir, builderIP{}, logger)
		if err != nil {
			t.Fatalf("buildSyncStrategy: %v", err)
		}

		if !strings.Contains(logs.String(), "git puller unavailable") {
			t.Errorf("expected the 'git puller unavailable' WARN, got:\n%s", logs.String())
		}
		if strings.Contains(logs.String(), "will pull from git") {
			t.Errorf("must not claim it will pull without a puller, got:\n%s", logs.String())
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if startErr := strategy.Start(ctx); startErr != nil {
			t.Fatalf("Start: %v", startErr)
		}

		// The bug reproduced here: a typed nil reached SetPuller and the first
		// pull dereferenced it in an unrecovered goroutine.
		if code := deliverSignedPush(t, strategy); code != http.StatusOK {
			t.Fatalf("delivery status = %d, want 200", code)
		}
		if got := reloads.count(); got != 1 {
			t.Fatalf("reloads = %d, want 1 (with no puller a delivery rescans inline)", got)
		}

		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if stopErr := strategy.Stop(stopCtx); stopErr != nil {
			t.Fatalf("Stop: %v", stopErr)
		}
	})

	t.Run("poll arm starts without a puller", func(t *testing.T) {
		cfg := builderConfig("poll", "https://example.com/repo.git")
		cfg.Sync.PollInterval = "30s"
		logs := newLogBuffer()
		logger := builderLogger(logs)

		pe, branch, dest, _ := bootstrapContent(cfg, contentDir, logger)
		if pe != nil {
			t.Fatalf("bootstrapContent returned a non-nil puller (%T) after an auth failure", pe)
		}

		strategy, err := buildSyncStrategy(cfg, func() error { return nil }, nil, "", pe, branch, dest, contentDir, builderIP{}, logger)
		if err != nil {
			t.Fatalf("buildSyncStrategy: %v", err)
		}

		out := logs.String()
		if !strings.Contains(out, "git puller unavailable") {
			t.Errorf("expected the 'git puller unavailable' WARN, got:\n%s", out)
		}
		if strings.Contains(out, "will pull from git") {
			t.Errorf("must not claim it will pull without a puller, got:\n%s", out)
		}

		// PollStrategy.Start refuses to run without a puller rather than
		// dereferencing a typed nil on the first tick.
		if startErr := strategy.Start(context.Background()); startErr == nil {
			t.Fatal("PollStrategy.Start succeeded with no puller; it must refuse")
		} else if !strings.Contains(startErr.Error(), "no puller configured") {
			t.Fatalf("Start error = %v, want a missing-puller error", startErr)
		}
	})
}

// sidecarRelinkVolume builds a content volume with two checkouts, each holding
// posts, configuration and theme, and a link that names the first one.
// missing names a directory the second checkout does not have: "theme",
// "config", or "" when both are present, as a commit that dropped one would.
func sidecarRelinkVolume(t *testing.T, missing string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(base, "content")
	for commit, body := range map[string]string{sidecarMainCommitA: "A", sidecarMainCommitB: "B"} {
		root := filepath.Join(volume, ".worktrees", commit)
		hasConfig := missing != "config" || commit != sidecarMainCommitB
		hasTheme := missing != "theme" || commit != sidecarMainCommitB
		dirs := []string{"posts"}
		if hasConfig {
			dirs = append(dirs, "config")
		}
		if hasTheme {
			dirs = append(dirs, "theme/static/css", "theme/templates/partials")
		}
		for _, dir := range dirs {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "posts", "hello.md"),
			[]byte("---\ntitle: \"Hello "+body+"\"\nslug: \"hello\"\ndate: 2026-01-01\n---\n\n"+body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if hasConfig {
			if err := os.WriteFile(filepath.Join(root, "config", "site.yaml"),
				[]byte("site:\n  title: \"Config "+body+"\"\n  base_url: \"http://localhost:8080\"\ncontent:\n  posts_dir: posts\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if hasTheme {
			if err := os.WriteFile(filepath.Join(root, "theme", "static", "css", "theme.css"), []byte("/* theme "+body+" */\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Symlink(".worktrees/"+sidecarMainCommitA, filepath.Join(volume, "current")); err != nil {
		t.Fatal(err)
	}
	return volume
}

// TestNewSidecarRelinker exercises the composite relinker against real overlays:
// the layer order, the flags each relink carries, the partial failure that moves
// nothing, and the recovery that follows it.
func TestNewSidecarRelinker(t *testing.T) {
	// build makes the two overlays for a row: the content overlay with the
	// layers the flags name, and the configuration overlay when --config is set.
	build := func(t *testing.T, volume, themePath, configPath string) (*overlayfs.OverlayFS, *overlayfs.OverlayFS) {
		t.Helper()
		content := filepath.Join(volume, "current")
		co, err := overlayfs.NewFromPaths(themePath, content, configPath, nil)
		if err != nil {
			t.Fatalf("content overlay: %v", err)
		}
		var kco *overlayfs.OverlayFS
		if configPath != "" {
			kco, err = overlayfs.NewFromPaths("", "", configPath, nil)
			if err != nil {
				t.Fatalf("config overlay: %v", err)
			}
		}
		return co, kco
	}
	at := func(dir, commit string) bool { return strings.Contains(dir, commit) }

	t.Run("all three paths through the link", func(t *testing.T) {
		volume := sidecarRelinkVolume(t, "")
		content := filepath.Join(volume, "current")
		co, kco := build(t, volume, filepath.Join(content, "theme"), filepath.Join(content, "config"))
		relinker := newSidecarRelinker(co, kco, filepath.Join(content, "theme"), filepath.Join(content, "config"))

		sidecarMainPublish(t, volume, sidecarMainCommitB, sidecarMainCommitA)
		dir, changed, err := relinker()
		if err != nil || !changed {
			t.Fatalf("relink = (%q, %v, %v), want changed and no error", dir, changed, err)
		}
		if !at(dir, sidecarMainCommitB) || dir != co.LayerDir("content") {
			t.Fatalf("dir = %q, want the content layer at %s", dir, sidecarMainCommitB)
		}
		for name, layerDir := range map[string]string{
			"content/theme":  co.LayerDir("theme"),
			"content/config": co.LayerDir("config"),
			"config/config":  kco.LayerDir("config"),
		} {
			if !at(layerDir, sidecarMainCommitB) {
				t.Errorf("layer %s = %q, want %s", name, layerDir, sidecarMainCommitB)
			}
		}
	})

	t.Run("no --theme", func(t *testing.T) {
		volume := sidecarRelinkVolume(t, "")
		content := filepath.Join(volume, "current")
		configPath := filepath.Join(content, "config")
		co, kco := build(t, volume, "", configPath)
		relinker := newSidecarRelinker(co, kco, "", configPath)

		sidecarMainPublish(t, volume, sidecarMainCommitB, sidecarMainCommitA)
		_, changed, err := relinker()
		if err != nil || !changed {
			t.Fatalf("relink changed = %v, err = %v; want changed and no error", changed, err)
		}
		if !at(co.LayerDir("content"), sidecarMainCommitB) || !at(kco.LayerDir("config"), sidecarMainCommitB) {
			t.Fatalf("content or config did not follow: %q %q", co.LayerDir("content"), kco.LayerDir("config"))
		}
	})

	t.Run("no --config", func(t *testing.T) {
		volume := sidecarRelinkVolume(t, "")
		content := filepath.Join(volume, "current")
		themePath := filepath.Join(content, "theme")
		co, kco := build(t, volume, themePath, "")
		relinker := newSidecarRelinker(co, kco, themePath, "")

		sidecarMainPublish(t, volume, sidecarMainCommitB, sidecarMainCommitA)
		_, changed, err := relinker()
		if err != nil || !changed {
			t.Fatalf("relink changed = %v, err = %v; want changed and no error", changed, err)
		}
		if !at(co.LayerDir("content"), sidecarMainCommitB) || !at(co.LayerDir("theme"), sidecarMainCommitB) {
			t.Fatalf("content or theme did not follow: %q %q", co.LayerDir("content"), co.LayerDir("theme"))
		}
	})

	t.Run("a theme outside a checkout is a no-op", func(t *testing.T) {
		volume := sidecarRelinkVolume(t, "")
		content := filepath.Join(volume, "current")
		plain := filepath.Join(t.TempDir(), "plain-theme")
		if err := os.MkdirAll(plain, 0o750); err != nil {
			t.Fatal(err)
		}
		co, kco := build(t, volume, plain, filepath.Join(content, "config"))
		relinker := newSidecarRelinker(co, kco, plain, filepath.Join(content, "config"))
		before := co.LayerDir("theme")

		sidecarMainPublish(t, volume, sidecarMainCommitB, sidecarMainCommitA)
		_, changed, err := relinker()
		if err != nil {
			t.Fatalf("relink: %v", err)
		}
		if !changed || !at(co.LayerDir("content"), sidecarMainCommitB) {
			t.Fatal("content did not follow")
		}
		if co.LayerDir("theme") != before {
			t.Fatalf("the plain theme moved from %q to %q", before, co.LayerDir("theme"))
		}
	})

	// A directory missing from the new commit fails the relink with its flag:
	// the theme step runs first and moves nothing; the config step runs after
	// the theme relinked, so changed is true together with the error. Both recover.
	for _, row := range []struct {
		missing, wantFlag      string
		themeMoved, changedErr bool
	}{
		{"theme", "--theme", false, false},
		{"config", "--config", true, true},
	} {
		t.Run(row.missing+" missing from the new commit", func(t *testing.T) {
			volume := sidecarRelinkVolume(t, row.missing)
			content := filepath.Join(volume, "current")
			themePath := filepath.Join(content, "theme")
			configPath := filepath.Join(content, "config")
			co, kco := build(t, volume, themePath, configPath)
			relinker := newSidecarRelinker(co, kco, themePath, configPath)

			sidecarMainPublish(t, volume, sidecarMainCommitB, "")
			dir, changed, err := relinker()
			var layerErr *gitops.LayerRelinkError
			if err == nil || !errors.As(err, &layerErr) || layerErr.Flag != row.wantFlag {
				t.Fatalf("err = %v (%T), want a LayerRelinkError for %s", err, err, row.wantFlag)
			}
			if changed != row.changedErr || at(co.LayerDir("theme"), sidecarMainCommitB) != row.themeMoved {
				t.Errorf("changed = %v (want %v), theme layer = %q (want moved = %v)", changed, row.changedErr, co.LayerDir("theme"), row.themeMoved)
			}
			if dir != co.LayerDir("content") || at(co.LayerDir("config"), sidecarMainCommitB) || at(kco.LayerDir("config"), sidecarMainCommitB) || at(co.LayerDir("content"), sidecarMainCommitB) {
				t.Errorf("dir = %q or a config/content layer moved: %q %q %q", dir, co.LayerDir("config"), kco.LayerDir("config"), co.LayerDir("content"))
			}

			// The directory appears in the new commit: the next check moves everything.
			if err := os.MkdirAll(filepath.Join(volume, ".worktrees", sidecarMainCommitB, row.missing, "templates", "partials"), 0o750); err != nil {
				t.Fatal(err)
			}
			if dir, changed, err = relinker(); err != nil || !changed {
				t.Fatalf("the recovery relink = (%q, %v, %v), want changed and no error", dir, changed, err)
			}
			if !at(co.LayerDir("theme"), sidecarMainCommitB) || !at(co.LayerDir("content"), sidecarMainCommitB) || !at(co.LayerDir("config"), sidecarMainCommitB) || !at(kco.LayerDir("config"), sidecarMainCommitB) {
				t.Fatalf("the recovery did not move every layer: %q %q %q %q", co.LayerDir("theme"), co.LayerDir("content"), co.LayerDir("config"), kco.LayerDir("config"))
			}
		})
	}

	// With no theme or config configured, a link that leads nowhere fails the content step, and the failure carries the content flag.
	t.Run("a dangling link fails the content step", func(t *testing.T) {
		volume := sidecarRelinkVolume(t, "")
		co, kco := build(t, volume, "", "")
		sidecarMainPublish(t, volume, strings.Repeat("9", 40), "")
		_, _, err := newSidecarRelinker(co, kco, "", "")()
		var layerErr *gitops.LayerRelinkError
		if !errors.As(err, &layerErr) || layerErr.Flag != "--content" {
			t.Fatalf("err = %v (%T), want a LayerRelinkError for --content", err, err)
		}
	})
}
