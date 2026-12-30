package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
)

// newLocalBareRepo creates a bare repo with one commit on "master" for testing.
func newLocalBareRepo(t *testing.T) string {
	t.Helper()

	srcDir := filepath.Join(t.TempDir(), "src")
	repo, err := git.PlainInit(srcDir, false)
	if err != nil {
		t.Fatalf("init source repo: %v", err)
	}

	postContent := "---\ntitle: Bootstrap Test\ndate: 2024-01-01T00:00:00Z\n---\nBootstrap content\n"
	if err := os.MkdirAll(filepath.Join(srcDir, "posts"), 0o750); err != nil {
		t.Fatalf("mkdir posts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "posts", "test.md"), []byte(postContent), 0o600); err != nil {
		t.Fatalf("write post: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("posts/test.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := wt.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "test",
			Email: "test@test.com",
			When:  time.Now(),
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	bareDir := filepath.Join(t.TempDir(), "bare")
	if _, err := git.PlainClone(bareDir, true, &git.CloneOptions{URL: srcDir}); err != nil {
		t.Fatalf("bare clone: %v", err)
	}

	return bareDir
}

func TestBootstrapContent_ClonesRepo(t *testing.T) {
	t.Parallel()

	bareRepo := newLocalBareRepo(t)
	destDir := filepath.Join(t.TempDir(), "content")

	cfg := config.Default()
	cfg.Sync.Repo = bareRepo
	cfg.Sync.Branch = "master"

	logger := slog.Default()

	puller, branch, dest, err := bootstrapContent(cfg, destDir, logger)
	if err != nil {
		t.Fatalf("bootstrapContent returned an error: %v", err)
	}
	if puller == nil {
		t.Fatal("expected non-nil puller after successful bootstrap")
	}
	if branch != "master" {
		t.Errorf("expected branch %q, got %q", "master", branch)
	}
	if dest != destDir {
		t.Errorf("expected dest %q, got %q", destDir, dest)
	}

	// Verify the cloned content exists.
	postPath := filepath.Join(destDir, "posts", "test.md")
	data, err := os.ReadFile(postPath) //nolint:gosec // G304: test reads known path
	if err != nil {
		t.Fatalf("expected cloned post file at %s: %v", postPath, err)
	}
	if len(data) == 0 {
		t.Fatal("cloned post file is empty")
	}
}

func TestBootstrapContent_CloneFailureIsNonFatal(t *testing.T) {
	t.Parallel()

	destDir := filepath.Join(t.TempDir(), "content")

	cfg := config.Default()
	cfg.Sync.Repo = "https://invalid.example.com/nonexistent/repo.git"
	cfg.Sync.Branch = "main"

	logger := slog.Default()

	// Should not panic — clone failure is logged but non-fatal. It must not
	// return an error: only the credential refusal is fatal.
	puller, _, _, bootErr := bootstrapContent(cfg, destDir, logger)
	if bootErr != nil {
		t.Fatalf("a failed clone must stay non-fatal, got error: %v", bootErr)
	}
	// Puller may be non-nil (auth succeeded) even if clone failed, or nil if auth failed.
	_ = puller

	// Dest dir may or may not exist; the important thing is no panic/crash.
	if _, err := os.Stat(filepath.Join(destDir, ".git")); err == nil {
		t.Error("did not expect a .git dir after a failed clone")
	}
}

func TestBootstrapContent_DefaultBranch(t *testing.T) {
	t.Parallel()

	bareRepo := newLocalBareRepo(t)
	destDir := filepath.Join(t.TempDir(), "content")

	cfg := config.Default()
	cfg.Sync.Repo = bareRepo
	cfg.Sync.Branch = "" // should default to "main"

	logger := slog.Default()

	// "main" branch doesn't exist in our test repo (it uses "master"),
	// so this should fail gracefully.
	_, branch, _, err := bootstrapContent(cfg, destDir, logger)
	if err != nil {
		t.Fatalf("a missing branch is a clone failure, not the fatal refusal: %v", err)
	}
	if branch != "main" {
		t.Errorf("expected default branch %q, got %q", "main", branch)
	}

	// Non-fatal: server would continue.
}

func TestBootstrapContent_RefusesWithoutContentPath(t *testing.T) {
	for _, strategy := range []string{"poll", "webhook", "watch", "sidecar"} {
		t.Run(strategy, func(t *testing.T) {
			// NOT parallel: os.Chdir is process-global.
			bareRepo := newLocalBareRepo(t)

			tmpDir := t.TempDir()
			origDir, err := os.Getwd()
			if err != nil {
				t.Fatalf("getwd: %v", err)
			}
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatalf("chdir: %v", err)
			}
			t.Cleanup(func() { _ = os.Chdir(origDir) })

			cfg := config.Default()
			cfg.Sync.Repo = bareRepo
			cfg.Sync.Branch = "master"
			cfg.Sync.Strategy = strategy

			buf := &lockedBuffer{}
			logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			puller, branch, dest, err := bootstrapContent(cfg, "", logger)
			if !errors.Is(err, errBootstrapNoContentPath) {
				t.Fatalf("bootstrapContent returned %v, want errBootstrapNoContentPath", err)
			}
			if puller != nil {
				t.Errorf("puller = %v, want an untyped nil", puller)
			}
			if branch != "master" || dest != "" {
				t.Errorf("branch/dest = %q/%q, want master/\"\"", branch, dest)
			}

			log := buf.String()
			if n := strings.Count(log, "content bootstrap refused; exiting"); n != 1 {
				t.Errorf("the refusal was logged %d times, want 1:\n%s", n, log)
			}
			if !strings.Contains(log, errBootstrapNoContentPath.Error()) {
				t.Errorf("the refusal does not carry the fix:\n%s", log)
			}
			if !strings.Contains(log, "strategy="+strategy) {
				t.Errorf("the refusal does not name the strategy:\n%s", log)
			}
			if strings.Contains(log, "content bootstrap: syncing repository") {
				t.Errorf("a bootstrap sync line was logged before the refusal:\n%s", log)
			}
			if _, err := os.Stat(filepath.Join(tmpDir, "content")); !os.IsNotExist(err) {
				t.Errorf("a content directory was created in the working directory (%v)", err)
			}
		})
	}
}

// TestBootstrapContent_RefusalEchoesNoValue pins that the refusal names the
// settings, never the repository value: a token typed into the repository
// setting must reach neither the log raw nor redacted.
func TestBootstrapContent_RefusalEchoesNoValue(t *testing.T) {
	const tokenURL = "https://oauth2:ghp_TOKENSHAPED1234@github.com/example/content.git" //nolint:gosec // G101: a fake credential that the output must not repeat

	cfg := config.Default()
	cfg.Sync.Repo = tokenURL
	cfg.Sync.Strategy = "webhook"

	buf := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	_, _, _, err := bootstrapContent(cfg, "", logger)
	if !errors.Is(err, errBootstrapNoContentPath) {
		t.Fatalf("bootstrapContent returned %v, want errBootstrapNoContentPath", err)
	}
	log := buf.String()
	for _, leak := range []string{tokenURL, "ghp_TOKENSHAPED1234", safeRepoURL(tokenURL)} {
		if strings.Contains(log, leak) {
			t.Errorf("the refusal echoes a repository value:\n%s", log)
		}
	}
}

// TestMainRefusesBootstrapWithoutContent is the end-to-end proof of the
// refusal: the real binary exits 1 with one ERROR before any clone, and the
// two controls — the same repository with --content, and no repository at all —
// start and serve.
func TestMainRefusesBootstrapWithoutContent(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	bareRepo := newLocalBareRepo(t)

	baseEnv := []string{
		"BLOGFLOW_SYNC_STRATEGY=poll",
		"BLOGFLOW_SYNC_POLL_INTERVAL=1h",
		"BLOGFLOW_SYNC_BRANCH=master",
		"BLOGFLOW_SYNC_REPO=" + bareRepo,
		"BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true",
	}
	// The base environment without any inherited BLOGFLOW_*/OTEL_* setting;
	// the rows append what they need on top (envWithout would strip them too).
	base := envWithout(os.Environ(), "BLOGFLOW_", "OTEL_")

	t.Run("a repository without --content exits before the clone", func(t *testing.T) {
		workDir := t.TempDir()
		//nolint:gosec // G204: the binary was built by this test
		cmd := exec.Command(bin)
		cmd.Dir = workDir
		cmd.Env = append(base, baseEnv...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected a non-zero exit, got success:\n%s", out)
		}
		if code := cmd.ProcessState.ExitCode(); code != 1 {
			t.Errorf("exit code = %d, want 1\n%s", code, out)
		}
		if n := strings.Count(string(out), "content bootstrap refused; exiting"); n != 1 {
			t.Errorf("the refusal was logged %d times, want 1:\n%s", n, out)
		}
		if !strings.Contains(string(out), errBootstrapNoContentPath.Error()) {
			t.Errorf("the refusal does not carry the fix:\n%s", out)
		}
		if strings.Contains(string(out), "content bootstrap: syncing repository") {
			t.Errorf("a bootstrap sync line was logged:\n%s", out)
		}
		// The exit must precede buildSyncStrategy: the kept guard's ERROR line
		// is absent, and nothing landed in the working directory.
		if strings.Contains(string(out), "sync will not pull from git — --content is not set") {
			t.Errorf("the strategy arm logged instead of the refusal:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(workDir, "content")); !os.IsNotExist(err) {
			t.Errorf("a content directory was created (%v)\n%s", err, out)
		}
	})

	t.Run("the same repository with --content starts and serves", func(t *testing.T) {
		port := freePort(t)
		workDir := t.TempDir()
		//nolint:gosec // G204: the binary was built by this test
		cmd := exec.Command(bin, "--content", filepath.Join(workDir, "content"), "--port", fmt.Sprint(port))
		cmd.Dir = workDir
		cmd.Env = append(base, baseEnv...)
		log := &lockedBuffer{}
		cmd.Stdout = log
		cmd.Stderr = log
		if err := cmd.Start(); err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if sidecarMainProbe(port, "/healthz") == http.StatusOK {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if sidecarMainProbe(port, "/healthz") != http.StatusOK {
			t.Fatalf("the server never answered; log:\n%s", log.String())
		}
		if !strings.Contains(log.String(), "content bootstrap: repository cloned successfully") {
			t.Fatalf("the bootstrap did not clone; log:\n%s", log.String())
		}
		if status, body := sidecarMainGet(t, port, "/posts/test"); status != http.StatusOK || !strings.Contains(body, "Bootstrap content") {
			t.Fatalf("the cloned post did not serve: %d %q; log:\n%s", status, body, log.String())
		}
	})

	t.Run("no repository and no --content starts", func(t *testing.T) {
		port := freePort(t)
		//nolint:gosec // G204: the binary was built by this test
		cmd := exec.Command(bin, "--port", fmt.Sprint(port))
		cmd.Env = envWithout(os.Environ(), "BLOGFLOW_", "OTEL_")
		log := &lockedBuffer{}
		cmd.Stdout = log
		cmd.Stderr = log
		if err := cmd.Start(); err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if sidecarMainProbe(port, "/healthz") == http.StatusOK {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("the server never answered; log:\n%s", log.String())
	})
}

func TestBootstrapContent_PullExisting(t *testing.T) {
	t.Parallel()

	bareRepo := newLocalBareRepo(t)
	destDir := filepath.Join(t.TempDir(), "content")

	cfg := config.Default()
	cfg.Sync.Repo = bareRepo
	cfg.Sync.Branch = "master"

	logger := slog.Default()

	// First clone.
	_, _, _, _ = bootstrapContent(cfg, destDir, logger)

	// Second call should pull (not re-clone) and succeed.
	_, _, _, _ = bootstrapContent(cfg, destDir, logger)

	postPath := filepath.Join(destDir, "posts", "test.md")
	if _, err := os.Stat(postPath); err != nil {
		t.Fatalf("expected post file after pull: %v", err)
	}
}

// The bootstrap failure log must say which of the two opposite outcomes
// happened: a failed pull keeps the previous checkout and the site keeps
// serving it, while a failed first clone leaves only the embedded defaults.
func TestBootstrapContent_LogDistinguishesKeptCheckout(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	repo, err := git.PlainInit(srcDir, false)
	if err != nil {
		t.Fatalf("init source repo: %v", err)
	}
	postContent := "---\ntitle: Bootstrap Test\ndate: 2024-01-01T00:00:00Z\n---\nBootstrap content\n"
	if mkErr := os.MkdirAll(filepath.Join(srcDir, "posts"), 0o750); mkErr != nil {
		t.Fatalf("mkdir posts: %v", mkErr)
	}
	if writeErr := os.WriteFile(filepath.Join(srcDir, "posts", "test.md"), []byte(postContent), 0o600); writeErr != nil {
		t.Fatalf("write post: %v", writeErr)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("posts/test.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := wt.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@test.com", When: time.Now()},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	bareRepo := filepath.Join(t.TempDir(), "bare")
	if _, err := git.PlainClone(bareRepo, true, &git.CloneOptions{URL: srcDir}); err != nil {
		t.Fatalf("bare clone: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "content")

	logs := &bufferLogger{}
	cfg := config.Default()
	cfg.Sync.Repo = bareRepo
	cfg.Sync.Branch = "master"

	// Seed the checkout, then break the remote so the next pull fails.
	_, _, _, _ = bootstrapContent(cfg, destDir, logs.logger())
	if !strings.Contains(logs.String(), "repository cloned successfully") {
		t.Fatalf("expected the seeding clone to succeed, got: %s", logs.String())
	}
	logs.Reset()
	// A start on an existing checkout resets it, and still clones nothing.
	_, _, _, _ = bootstrapContent(cfg, destDir, logs.logger())
	if got := logs.String(); !strings.Contains(got, "repository already up to date") || strings.Contains(got, "cloned successfully") {
		t.Fatalf("expected a start on a checkout to say up to date, got: %s", got)
	}
	if got := logs.String(); !strings.Contains(got, "content bootstrap: syncing repository") || strings.Contains(got, "content bootstrap: cloning repository") {
		t.Fatalf("a start on an existing checkout must log the sync line, not a clone line (#496): %s", got)
	}
	logs.Reset()
	if err := os.RemoveAll(bareRepo); err != nil {
		t.Fatalf("remove remote: %v", err)
	}

	_, _, _, _ = bootstrapContent(cfg, destDir, logs.logger())
	if got := logs.String(); !strings.Contains(got, "serving the existing checkout") {
		t.Fatalf("expected the failed pull to report the existing checkout, got: %s", got)
	} else if strings.Contains(got, "no checkout to serve") {
		t.Fatalf("a failed pull must not claim there is no checkout to serve: %s", got)
	}
	// The kept checkout is what the site serves: its files are still there.
	if _, statErr := os.Stat(filepath.Join(destDir, "posts", "test.md")); statErr != nil {
		t.Errorf("the failed pull must keep the checkout's files: %v", statErr)
	}

	// A first clone that fails has no checkout to serve: the line names what
	// the site serves instead, and must not name a checkout or the embedded
	// defaults alone.
	freshLogs := &bufferLogger{}
	_, _, _, _ = bootstrapContent(cfg, filepath.Join(t.TempDir(), "fresh"), freshLogs.logger())
	if got := freshLogs.String(); !strings.Contains(got, "no checkout to serve") || strings.Contains(got, "serving embedded defaults") {
		t.Fatalf("expected a failed first clone to report what the site serves, got: %s", got)
	}
}

// TestBootstrapContent_FailedCloneLeavesNoCheckoutClaim pins #380: a content
// directory that holds files but no checkout, with a remote that cannot be
// reached, must not have its start reported as "pull failed — serving the
// existing checkout". The failed clone leaves no .git behind, every start
// reports what the site serves, and once the remote is fixed the same
// directory clones.
func TestBootstrapContent_FailedCloneLeavesNoCheckoutClaim(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	repo, err := git.PlainInit(srcDir, false)
	if err != nil {
		t.Fatalf("init source repo: %v", err)
	}
	postContent := "---\ntitle: Bootstrap Test\ndate: 2024-01-01T00:00:00Z\n---\nBootstrap content\n"
	if mkErr := os.MkdirAll(filepath.Join(srcDir, "posts"), 0o750); mkErr != nil {
		t.Fatalf("mkdir posts: %v", mkErr)
	}
	if writeErr := os.WriteFile(filepath.Join(srcDir, "posts", "test.md"), []byte(postContent), 0o600); writeErr != nil {
		t.Fatalf("write post: %v", writeErr)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("posts/test.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := wt.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@test.com", When: time.Now()},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	bareRepo := filepath.Join(t.TempDir(), "bare")
	if _, err := git.PlainClone(bareRepo, true, &git.CloneOptions{URL: srcDir}); err != nil {
		t.Fatalf("bare clone: %v", err)
	}

	// Break the remote, then put files on the volume without a checkout.
	if err := os.RemoveAll(bareRepo); err != nil {
		t.Fatalf("remove remote: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if err := os.MkdirAll(filepath.Join(destDir, "posts"), 0o750); err != nil {
		t.Fatalf("mkdir posts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "posts", "test.md"), []byte(postContent), 0o600); err != nil {
		t.Fatalf("write post: %v", err)
	}

	cfg := config.Default()
	cfg.Sync.Repo = bareRepo
	cfg.Sync.Branch = "master"

	logs := &bufferLogger{}
	for start := 1; start <= 2; start++ {
		logs.Reset()
		_, _, _, _ = bootstrapContent(cfg, destDir, logs.logger())
		got := logs.String()
		if !strings.Contains(got, "no checkout to serve") {
			t.Fatalf("start %d: expected the line to say there is no checkout to serve, got: %s", start, got)
		}
		if strings.Contains(got, "serving the existing checkout") {
			t.Fatalf("start %d: a directory without a checkout must not be reported as an existing one: %s", start, got)
		}
		if _, statErr := os.Stat(filepath.Join(destDir, ".git")); !os.IsNotExist(statErr) {
			t.Fatalf("start %d: the failed clone left a .git behind (%v)", start, statErr)
		}
	}

	// The remote is fixed: the same directory clones, and says so.
	if _, err := git.PlainClone(bareRepo, true, &git.CloneOptions{URL: srcDir}); err != nil {
		t.Fatalf("re-clone bare: %v", err)
	}
	logs.Reset()
	_, _, _, _ = bootstrapContent(cfg, destDir, logs.logger())
	if got := logs.String(); !strings.Contains(got, "repository cloned successfully") || strings.Contains(got, "already up to date") {
		t.Fatalf("expected the fixed remote to clone into the directory, got: %s", got)
	}
}

// TestBootstrapContent_StubCheckoutArm pins the start-log arm for a leftover
// stub .git: an empty .git directory on the volume. A stub is no checkout — a
// clone killed before the cleanup in (*Puller).clone() can run leaves it — so
// the start must take the no-checkout arm and say there is no checkout to
// serve, not claim an existing one.
func TestBootstrapContent_StubCheckoutArm(t *testing.T) {
	t.Parallel()

	brokenRemote := filepath.Join(t.TempDir(), "no-such-repo.git")
	destDir := filepath.Join(t.TempDir(), "content")
	postContent := "---\ntitle: Bootstrap Test\ndate: 2024-01-01T00:00:00Z\n---\nBootstrap content\n"
	if err := os.MkdirAll(filepath.Join(destDir, ".git"), 0o750); err != nil {
		t.Fatalf("mkdir stub .git: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(destDir, "posts"), 0o750); err != nil {
		t.Fatalf("mkdir posts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "posts", "test.md"), []byte(postContent), 0o600); err != nil {
		t.Fatalf("write post: %v", err)
	}

	cfg := config.Default()
	cfg.Sync.Repo = brokenRemote
	cfg.Sync.Branch = "master"

	logs := &bufferLogger{}
	_, _, _, _ = bootstrapContent(cfg, destDir, logs.logger())
	got := logs.String()
	if !strings.Contains(got, "clone failed — no checkout to serve") {
		t.Fatalf("a leftover stub .git must take the no-checkout arm, got: %s", got)
	}
	if strings.Contains(got, "serving the existing checkout") {
		t.Fatalf("a leftover stub .git must not be reported as an existing checkout: %s", got)
	}
}

// bufferLogger collects log output for assertions.
type bufferLogger struct {
	buf strings.Builder
}

func (b *bufferLogger) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&b.buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func (b *bufferLogger) String() string { return b.buf.String() }

func (b *bufferLogger) Reset() { b.buf.Reset() }

// TestBootstrapContent_RefusesURLCredentialsOverPlaintext is the F03/S1 guard:
// a credential embedded in a plaintext URL is never sent, and the refusal is
// fatal. The plaintext server must receive no request at all.
func TestBootstrapContent_RefusesURLCredentialsOverPlaintext(t *testing.T) {
	// NOT parallel: configures process-wide environment variables.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", "")
	t.Setenv("BLOGFLOW_GIT_TOKEN", "")

	// A plaintext server that records every request it receives.
	requests := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path + " authz=" + r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	tests := []struct {
		name string
		repo string
	}{
		{name: "http user and password", repo: "http://u-plain:pw-plain@" + addr + "/r"},
		{name: "http token as user", repo: "http://tok-plain@" + addr + "/r"},
		{name: "http password only", repo: "http://:pw-plain@" + addr + "/r"},
		{name: "git user and password", repo: "git://u-plain:pw-plain@" + addr + "/r"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			destDir := filepath.Join(t.TempDir(), "content")
			cfg := config.Default()
			cfg.Sync.Repo = tt.repo
			cfg.Sync.AllowInsecureRepo = true

			logs := &bufferLogger{}
			puller, branch, dest, err := bootstrapContent(cfg, destDir, logs.logger())
			if err == nil {
				t.Fatal("expected a fatal refusal, got nil error")
			}
			if puller != nil {
				t.Error("expected an untyped nil puller with the refusal")
			}
			if branch != "main" {
				t.Errorf("expected branch %q, got %q", "main", branch)
			}
			if dest != destDir {
				t.Errorf("expected dest %q, got %q", destDir, dest)
			}
			if got := logs.String(); !strings.Contains(got, "content bootstrap refused; exiting") {
				t.Errorf("expected the bootstrap refusal log line, got: %s", got)
			}
			// The fatal error must name no part of the URL at all; the
			// informational "syncing repository" line runs first and logs the
			// sanitized URL, so only the credential markers are checked there.
			for _, part := range []string{"u-plain", "pw-plain", "tok-plain", addr, "/r"} {
				if strings.Contains(err.Error(), part) {
					t.Errorf("refusal error leaks %q: %v", part, err)
				}
			}
			for _, secret := range []string{"u-plain", "pw-plain", "tok-plain"} {
				if strings.Contains(logs.String(), secret) {
					t.Errorf("refusal log leaks %q: %s", secret, logs.String())
				}
			}
			if _, statErr := os.Stat(filepath.Join(destDir, ".git")); statErr == nil {
				t.Error("did not expect a clone")
			}
			select {
			case got := <-requests:
				t.Errorf("the plaintext server was contacted: %s", got)
			default:
			}
		})
	}
}

// TestBootstrapContent_RefusesUnclassifiableWithToken pins the fail-closed half
// of the guard: a value the rule cannot classify is refused when a token is
// configured, so an unparseable URL is never handed a credential.
func TestBootstrapContent_RefusesUnclassifiableWithToken(t *testing.T) {
	// NOT parallel: configures process-wide environment variables.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", "")
	t.Setenv("BLOGFLOW_GIT_TOKEN", "test-token-value")

	for _, repo := range []string{"https://", "https://:443/x", "ssh+git://127.0.0.1:1/r", "https://h/r\x00x"} {
		t.Run(repo, func(t *testing.T) {
			cfg := config.Default()
			cfg.Sync.Repo = repo
			cfg.Sync.AllowInsecureRepo = true

			puller, _, _, err := bootstrapContent(cfg, filepath.Join(t.TempDir(), "content"), slog.Default())
			if err == nil {
				t.Fatalf("expected a fatal refusal for the unclassifiable value %q", repo)
			}
			if puller != nil {
				t.Error("expected an untyped nil puller with the refusal")
			}
		})
	}
}

// TestBootstrapContent_RefusesTokenOverPlaintextHTTP covers the token half of the
// same guard: with BLOGFLOW_GIT_TOKEN configured, an http URL is refused even
// with the development opt-in.
func TestBootstrapContent_RefusesTokenOverPlaintextHTTP(t *testing.T) {
	// NOT parallel: configures process-wide environment variables.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", "")
	t.Setenv("BLOGFLOW_GIT_TOKEN", "test-token-value")

	destDir := filepath.Join(t.TempDir(), "content")

	cfg := config.Default()
	cfg.Sync.Repo = "http://127.0.0.1:1/org/content.git"
	cfg.Sync.AllowInsecureRepo = true

	puller, branch, dest, err := bootstrapContent(cfg, destDir, slog.Default())
	if err == nil {
		t.Fatal("expected a fatal refusal when a token would cross plaintext http")
	}
	if puller != nil {
		t.Error("expected nil puller when a token would cross plaintext http")
	}
	if branch != "main" {
		t.Errorf("expected branch %q, got %q", "main", branch)
	}
	if dest != destDir {
		t.Errorf("expected dest %q, got %q", destDir, dest)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, ".git")); statErr == nil {
		t.Error("did not expect a clone when a token would cross plaintext http")
	}
}

// The refusal is gitops.ErrRepoURLRefused, and its log line says why.
func TestBootstrapContent_RefusalSaysWhy(t *testing.T) {
	// NOT parallel: configures process-wide environment variables.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", "")
	t.Setenv("BLOGFLOW_GIT_TOKEN", "test-token-value")
	cfg := config.Default()
	cfg.Sync.Repo = "http://127.0.0.1:1/org/content.git"
	cfg.Sync.AllowInsecureRepo = true
	logs := newLogBuffer()

	_, _, _, err := bootstrapContent(cfg, filepath.Join(t.TempDir(), "content"), builderLogger(logs))
	if !errors.Is(err, gitops.ErrRepoURLRefused) {
		t.Fatalf("err = %v, want gitops.ErrRepoURLRefused", err)
	}
	const reason = "gitops: the content repository URL is refused: http:// is not encrypted"
	want := `level=ERROR msg="content bootstrap refused; exiting" error=` + strconv.Quote(err.Error())
	if !strings.HasPrefix(err.Error(), reason) || !strings.Contains(logs.String(), want) {
		t.Errorf("want %s with the reason, got:\n%s", want, logs.String())
	}
}

// A URL that only the parse check refuses degrades, as any failed clone does.
func TestBootstrapContent_AmbiguousURLIsNotFatal(t *testing.T) {
	// NOT parallel: configures process-wide environment variables.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", "")
	t.Setenv("BLOGFLOW_GIT_TOKEN", "")
	cfg := config.Default()
	cfg.Sync.Repo = "https://u:12/x@host/r.git"

	puller, _, _, err := bootstrapContent(cfg, filepath.Join(t.TempDir(), "content"), slog.Default())
	if err != nil {
		t.Fatalf("err = %v, want none", err)
	}
	if puller == nil {
		t.Error("expected the puller")
	}
}

// TestBootstrapContent_FailedAuthLoadStaysNonFatal pins the F08 boundary: only
// the credential refusal is fatal. A missing SSH key still degrades.
func TestBootstrapContent_FailedAuthLoadStaysNonFatal(t *testing.T) {
	// NOT parallel: configures process-wide environment variables.
	t.Setenv("BLOGFLOW_GIT_SSH_KEY", filepath.Join(t.TempDir(), "missing-deploy-key"))
	t.Setenv("BLOGFLOW_GIT_TOKEN", "")

	destDir := filepath.Join(t.TempDir(), "content")
	cfg := config.Default()
	cfg.Sync.Repo = "https://127.0.0.1:1/org/content.git"

	puller, branch, dest, err := bootstrapContent(cfg, destDir, slog.Default())
	if err != nil {
		t.Fatalf("a failed auth load must stay non-fatal, got: %v", err)
	}
	if puller != nil {
		t.Error("expected a nil puller when auth could not be loaded")
	}
	if branch != "main" || dest != destDir {
		t.Errorf("got branch=%q dest=%q, want main and %q", branch, dest, destDir)
	}
}

// TestBootstrapContent_FreshnessGauge: a startup pull that succeeds sets the
// freshness gauge for the configured strategy — checked with two strategies —
// and leaves the pull counters alone; one that fails leaves the gauge absent.
// Not parallel: the gauge and the counters are global.
func TestBootstrapContent_FreshnessGauge(t *testing.T) {
	gauge := func(strategy string) (float64, bool) {
		return syncSeries(t, "blogflow_sync_last_success_timestamp_seconds", map[string]string{"strategy": strategy})
	}
	pullCount := func(outcome string) float64 {
		v, ok := syncSeries(t, "blogflow_sync_pull_total", map[string]string{"trigger": "poll", "outcome": outcome})
		if !ok {
			t.Fatalf("no series for outcome %q", outcome)
		}
		return v
	}

	// A startup pull that succeeds: the gauge for the configured strategy moves,
	// the counters do not.
	cfgSuccess := config.Default()
	cfgSuccess.Sync.Repo = newLocalBareRepo(t)
	cfgSuccess.Sync.Branch = "master"
	cfgSuccess.Sync.Strategy = "poll"

	changedBefore, unchangedBefore := pullCount("changed"), pullCount("unchanged")
	pollBefore, _ := gauge("poll")
	if _, _, _, err := bootstrapContent(cfgSuccess, filepath.Join(t.TempDir(), "content"), slog.Default()); err != nil {
		t.Fatalf("bootstrapContent returned an error: %v", err)
	}
	v, ok := gauge("poll")
	if !ok || v <= pollBefore {
		t.Fatal("a successful startup pull did not move the poll gauge")
	}
	if now := float64(time.Now().Unix()); v < now-60 || v > now+60 {
		t.Errorf("the gauge is %v, not within 60 s of now", v)
	}
	if changedBefore != pullCount("changed") || unchangedBefore != pullCount("unchanged") {
		t.Error("the startup pull moved the pull counters")
	}

	// The record names the configured strategy: a second startup pull with
	// another strategy moves that strategy's gauge and leaves the poll gauge alone.
	cfgSidecar := config.Default()
	cfgSidecar.Sync.Repo = newLocalBareRepo(t)
	cfgSidecar.Sync.Branch = "master"
	cfgSidecar.Sync.Strategy = "sidecar"
	sidecarBefore, _ := gauge("sidecar")
	if _, _, _, err := bootstrapContent(cfgSidecar, filepath.Join(t.TempDir(), "content"), slog.Default()); err != nil {
		t.Fatalf("bootstrapContent returned an error: %v", err)
	}
	v2, ok := gauge("sidecar")
	if !ok || v2 <= sidecarBefore {
		t.Fatal("a successful startup pull did not move the sidecar gauge")
	}
	if got, _ := gauge("poll"); got != v {
		t.Errorf("the poll gauge moved to %v, want %v", got, v)
	}

	// A startup pull that fails moves no gauge. The source is a path that does
	// not exist, so the failure needs no network, and the comparison is before
	// and after, not an existence check: other tests bootstrap with the default
	// strategy and move gauges of their own.
	cfgFailed := config.Default()
	cfgFailed.Sync.Repo = filepath.Join(t.TempDir(), "does-not-exist")
	cfgFailed.Sync.Branch = "main"
	cfgFailed.Sync.Strategy = "webhook"
	failedBefore, _ := gauge("webhook")
	if _, _, _, err := bootstrapContent(cfgFailed, filepath.Join(t.TempDir(), "content"), slog.Default()); err != nil {
		t.Fatalf("a failed clone must stay non-fatal, got: %v", err)
	}
	if got, _ := gauge("webhook"); got != failedBefore {
		t.Errorf("a failed startup pull moved the gauge to %v, want %v", got, failedBefore)
	}
}
