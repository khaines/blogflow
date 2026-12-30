package gitops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// #376: a download that fails repeatedly is backed off. These tests pin the
// gate at the two download sites in CloneOrPull, the reset rules, and the
// deferral error the worker turns into its own log line.

// fakeClock is the p.now seam: tests set it before the first sync and move it
// by hand. NewPuller sets time.Now; replacing it keeps every back-off read on
// the test's clock.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newBackoffPuller(t *testing.T, clk *fakeClock, logs *strings.Builder) *Puller {
	t.Helper()
	p, err := NewPuller(&AuthConfig{Method: AuthNone},
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	p.now = clk.now
	return p
}

// assertDeferredSpan checks the deferral attributes of the last exported batch:
// gitops.download_deferred is set with the remaining wait in milliseconds. The
// attributes carry numbers only; the reason travels in the error.
func assertDeferredSpan(t *testing.T, exp *tracetest.InMemoryExporter, wantWaitMs int64) {
	t.Helper()
	found := false
	for _, s := range exp.GetSpans() {
		if s.Name != "gitops.CloneOrPull" {
			continue
		}
		var deferred, waitMs attribute.Value
		for _, a := range s.Attributes {
			switch string(a.Key) {
			case "gitops.download_deferred":
				deferred = a.Value
			case "gitops.download_deferred_wait_ms":
				waitMs = a.Value
			}
		}
		if deferred.AsInterface() == true && waitMs.AsInt64() == wantWaitMs {
			found = true
		}
	}
	if !found {
		t.Errorf("no CloneOrPull span carries gitops.download_deferred with wait_ms=%d; spans: %s",
			wantWaitMs, spanText(exp))
	}
}

func TestCloneOrPull_DownloadBackoffDefersRepeatedFailures(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)
	exp := setupGitopsTestTracer(t)

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")

	// Attempt 1: the re-clone runs and fails. The window is 60 s from its end.
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("the first failure must not be a deferral")
	}
	if n := strings.Count(logs.String(), "re-cloning repository"); n != 1 {
		t.Fatalf("re-clone attempts = %d, want 1", n)
	}

	// Inside the window: deferred, and no new download starts.
	logs.Reset()
	exp.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral inside the window, got: %v", err)
	}
	if n := strings.Count(logs.String(), "re-cloning repository"); n != 0 {
		t.Fatalf("a deferred sync must not re-clone, got %d attempts", n)
	}
	assertDeferredSpan(t, exp, 60_000)

	// Halfway through the window: still deferred.
	clk.advance(30 * time.Second)
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral halfway through the window, got: %v", err)
	}

	// At expiry the attempt runs again; the second failure doubles the window.
	clk.advance(30 * time.Second)
	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("the attempt at expiry must run, not defer")
	}
	if n := strings.Count(logs.String(), "re-cloning repository"); n != 1 {
		t.Fatalf("re-clone attempts at expiry = %d, want 1", n)
	}
	exp.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral after the second failure, got: %v", err)
	}
	assertDeferredSpan(t, exp, 120_000)
}

// The wait is measured from the END of the failed attempt: a clone that hit
// the time limit then waits one minute, not one minute from its start.
func TestCloneOrPull_DownloadBackoffWaitsFromAttemptEnd(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")

	// The staging-dir call stands in for a slow download: it moves the clock
	// 10 minutes forward, then fails. The window must start at T0+10m.
	origMkdirTemp := vfs.mkdirTemp
	vfs.mkdirTemp = func(string, string) (string, error) {
		clk.advance(10 * time.Minute)
		return "", errors.New("no space left on device")
	}
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatalf("expected the failed re-clone to be reported")
	}
	vfs.mkdirTemp = origMkdirTemp

	// Ten minutes after the attempt STARTED the window is still open (it runs
	// to T0+11m); a start-measured schedule would have expired at T0+60 s.
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral measured from the attempt's end, got: %v", err)
	}

	// One second past the end-measured expiry the attempt runs again.
	clk.advance(61 * time.Second)
	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("the attempt past the end-measured expiry must run, not defer")
	}
	if n := strings.Count(logs.String(), "re-cloning repository"); n != 1 {
		t.Fatalf("re-clone attempts past expiry = %d, want 1", n)
	}
}

// A successful call clears the back-off: the next failure starts a fresh count
// instead of inheriting a doubled window.
func TestCloneOrPull_DownloadBackoffResetsOnSuccess(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")

	// Attempt 1 fails; the window would run to T0+60 s.
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	}

	// The remote becomes reachable, and the window expires: the re-clone runs
	// and succeeds.
	repo := newRepo(t, missing, false)
	commitTree(t, repo, "master", tree{"recovered.md": "recovered\n"})
	clk.advance(61 * time.Second)
	changed, err := p.CloneOrPull(context.Background(), missing, "master", destDir)
	if err != nil || !changed {
		t.Fatalf("recovery re-clone: changed=%v err=%v", changed, err)
	}

	// The remote goes away again. Without the success reset this failure would
	// inherit the old count and a 120 s window; with it, a fresh 60 s one.
	if err := os.RemoveAll(missing); err != nil {
		t.Fatalf("remove remote: %v", err)
	}
	dropRemoteConfig(t, destDir)
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("the first failure after a success must not be a deferral")
	}
	exp := setupGitopsTestTracer(t)
	_, defErr := p.CloneOrPull(context.Background(), missing, "master", destDir)
	if !errors.Is(defErr, errDownloadDeferred) {
		t.Fatalf("expected a deferral after the new failure, got: %v", defErr)
	}
	// A stale count would carry a doubled window (120 s); the fresh one is 60 s.
	assertDeferredSpan(t, exp, 60_000)
	// A stale count would also carry the old reason; the fresh one names the
	// new failure.
	if !strings.Contains(defErr.Error(), "gone") {
		t.Fatalf("the deferral should name the failed attempt's destination: %v", defErr)
	}
}

// A different repository URL, branch or destination is a different download:
// the stored failure says nothing about it, so the gate resets and the call
// attempts.
func TestCloneOrPull_DownloadBackoffResetsOnChangedTarget(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")
	otherMissing := filepath.Join(t.TempDir(), "also-gone")

	// Failure on (missing, master, destDir); the window covers this exact key.
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	}
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("baseline: expected a deferral, got: %v", err)
	}

	attempts := func() int64 { return int64(strings.Count(logs.String(), "re-cloning repository")) }

	// A different branch: reset, attempt (the re-clone fails again, on the new
	// key), and the window covers the new key.
	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "other", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("a changed branch must reset the gate, not defer")
	}
	if n := attempts(); n != 1 {
		t.Fatalf("re-clone attempts after the branch change = %d, want 1", n)
	}
	if _, err := p.CloneOrPull(context.Background(), missing, "other", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral on the new key, got: %v", err)
	}

	// Back to the original branch: reset again.
	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("changing the branch back must reset the gate, not defer")
	}
	if n := attempts(); n != 1 {
		t.Fatalf("re-clone attempts after the branch switch back = %d, want 1", n)
	}

	// A different repository URL: reset, attempt.
	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), otherMissing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("a changed repository URL must reset the gate, not defer")
	}
	if n := attempts(); n != 1 {
		t.Fatalf("re-clone attempts after the URL change = %d, want 1", n)
	}

	// A different destination: reset, and the first-clone branch attempts.
	otherDest := filepath.Join(t.TempDir(), "content-2")
	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", otherDest); err == nil {
		t.Fatal("expected the failed clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("a changed destination must reset the gate, not defer")
	}
	if n := strings.Count(logs.String(), "cloning repository"); n != 1 {
		t.Fatalf("clone attempts at the new destination = %d, want 1", n)
	}
}

// The first-clone branch is gated too, and a fresh Puller always attempts at
// once: a restart retries immediately.
func TestCloneOrPull_DownloadBackoffFirstClone(t *testing.T) {
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)
	missing := filepath.Join(t.TempDir(), "gone")
	destDir := filepath.Join(t.TempDir(), "content")

	// The first call of a fresh Puller attempts immediately.
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed clone to be reported")
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("a fresh Puller must attempt at once")
	}
	if n := strings.Count(logs.String(), "cloning repository"); n != 1 {
		t.Fatalf("clone attempts = %d, want 1", n)
	}

	logs.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral inside the window, got: %v", err)
	}
	if n := strings.Count(logs.String(), "cloning repository") + strings.Count(logs.String(), "re-cloning repository"); n != 0 {
		t.Fatalf("a deferred first clone must not download, got %d attempts", n)
	}
}

// The stored reason is redacted where it is stored, and the deferral embeds it
// as text: a wrapped chain would let errors.Is see the old failure's sentinels
// through a call that downloaded nothing.
func TestDownloadDeferredErrorRedactsStoredReason(t *testing.T) {
	const secret = "UNITSENTINEL"
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	p.now = func() time.Time { return time.Unix(0, 0) }
	failing := fmt.Errorf("clone %s: %w", "ssh://git:"+secret+"@127.0.0.1:1/r.git", plumbing.ErrObjectNotFound)
	if strings.Contains(redactError(failing).Error(), secret) {
		// The fixture proves nothing if redaction never sees the secret.
		t.Fatalf("redaction does not touch the fixture: %v", redactError(failing))
	}

	p.recordDownloadFailureLocked("u", "b", "d", time.Unix(0, 0), failing)
	err = p.downloadDeferredLocked("u", "b", "d")
	if err == nil {
		t.Fatal("expected a deferral inside the window")
	}
	if !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected the deferral sentinel, got: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the deferral leaked the credential: %v", err)
	}
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		t.Fatal("the deferral must not wrap the old failure's sentinels")
	}
}

// End to end: a forced re-clone failure whose URL carries a sentinel, then a
// deferred sync. The sentinel must not appear in the returned error, the logs
// or any span.
func TestCloneOrPull_DownloadDeferredRedactsCredential(t *testing.T) {
	const secret = "INTEGSENTINEL"
	repoA := newBareRepoWithCommit(t)
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	exp := setupGitopsTestTracer(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repoA, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)

	secretURL := "ssh://git:" + secret + "@127.0.0.1:1/r.git"
	if _, err := p.CloneOrPull(context.Background(), secretURL, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	}
	if strings.Contains(spanText(exp), secret) {
		t.Fatalf("the failed re-clone leaked the credential into a span")
	}
	exp.Reset()
	logs.Reset()
	_, defErr := p.CloneOrPull(context.Background(), secretURL, "master", destDir)
	if !errors.Is(defErr, errDownloadDeferred) {
		t.Fatalf("expected a deferral, got: %v", defErr)
	}

	if strings.Contains(defErr.Error(), secret) {
		t.Errorf("the deferral leaked the credential: %v", defErr)
	}
	if strings.Contains(logs.String(), secret) {
		t.Errorf("the logs leaked the credential:\n%s", logs.String())
	}
	if strings.Contains(spanText(exp), secret) {
		t.Errorf("a span leaked the credential: %s", spanText(exp))
	}
}

// The worker turns a deferral into its own line: action=download_deferred, the
// next attempt named, and no "tries again within sync.poll_interval" promise —
// that suffix is false for up to an hour. pull_failed keeps counting. The line
// also says whether a checkout is there to serve: a deferred first clone has
// none, and that is an ERROR, like the generic no-checkout path. A stub .git
// left by a killed clone is no checkout either, and takes the same ERROR arm.
func TestSyncWorker_DeferralLine(t *testing.T) {
	for _, arm := range []struct {
		name         string
		seed         string // "real", "stub" or "none": what the content dir holds
		wantLevel    slog.Level
		wantFragment string
		wantPresent  string
	}{
		{"checkout serves", "real", slog.LevelWarn, "still serving the current content", "true"},
		{"stub .git is no checkout", "stub", slog.LevelError, "there is no checkout to serve", "false"},
		{"no checkout", "none", slog.LevelError, "there is no checkout to serve", "false"},
	} {
		t.Run(arm.name, func(t *testing.T) {
			var attrs map[string]string
			var message string
			var level slog.Level
			logger := slog.New(lineHandler{seen: func(r slog.Record, a map[string]string) {
				attrs, message, level = a, r.Message, r.Level
			}})

			w := newSyncWorker("poll", func() error { return nil }, logger, time.Minute)
			next := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			dest := t.TempDir()
			switch arm.seed {
			case "real":
				seedCheckout(t, dest)
			case "stub":
				must(t, os.Mkdir(filepath.Join(dest, ".git"), 0o750))
			}
			w.SetPuller(&funcPuller{pull: func(context.Context, int64) (bool, error) {
				return false, &downloadDeferredError{reason: "no space left on device", nextTry: next, wait: time.Hour}
			}}, "https://example.com/repo.git", "main", dest)

			before := syncCounts(t, syncOutcomePullFailed)
			w.runOnce(context.Background(), "poll")
			after := syncCounts(t, syncOutcomePullFailed)

			if after[2]-before[2] != 1 {
				t.Errorf("pull_failed count moved by %v, want 1", after[2]-before[2])
			}
			if attrs["action"] != "download_deferred" {
				t.Errorf("action = %q, want download_deferred", attrs["action"])
			}
			if attrs["outcome"] != syncOutcomePullFailed || attrs["trigger"] != "poll" {
				t.Errorf("outcome=%q trigger=%q, want %s/poll", attrs["outcome"], attrs["trigger"], syncOutcomePullFailed)
			}
			if attrs["next_attempt"] != next.Format(time.RFC3339) {
				t.Errorf("next_attempt = %q, want %q", attrs["next_attempt"], next.Format(time.RFC3339))
			}
			if attrs["checkout_present"] != arm.wantPresent {
				t.Errorf("checkout_present = %q, want %q", attrs["checkout_present"], arm.wantPresent)
			}
			if level != arm.wantLevel {
				t.Errorf("level = %v, want %v", level, arm.wantLevel)
			}
			if !strings.Contains(message, arm.wantFragment) {
				t.Errorf("message = %q, want it to carry %q", message, arm.wantFragment)
			}
			if strings.Contains(message, "sync.poll_interval") {
				t.Errorf("the deferral line must not promise a retry within sync.poll_interval: %q", message)
			}
		})
	}
}

// #376: the schedule saturates at the one-hour cap and the exponent is clamped:
// failures 1–9 wait 60 s, 2, 4, 8, 16 and 32 minutes, then the cap; failure 20
// and failure 100 still wait the cap. An unclamped shift would overflow
// time.Duration and yield a garbage wait.
func TestDownloadBackoffScheduleSaturates(t *testing.T) {
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return end }

	// The ladder, written out: no formula restates the production shift.
	wants := []time.Duration{
		60 * time.Second, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour, time.Hour,
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for fail := 1; fail <= 100; fail++ {
		p.recordDownloadFailureLocked("u", "b", "d", end, errors.New("boom"))
		want := wants[min(fail-1, len(wants)-1)]
		if got := p.dlNotBefore.Sub(end); got != want {
			t.Fatalf("failure %d: wait = %v, want %v", fail, got, want)
		}
	}
}

// One end-to-end saturated deferral: with the count seeded at nine failures,
// the next deferral reports the one-hour window.
func TestCloneOrPull_DownloadBackoffSaturatesEndToEnd(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)
	exp := setupGitopsTestTracer(t)

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")

	p.mu.Lock()
	for range 9 {
		p.recordDownloadFailureLocked(missing, "master", destDir, clk.t, errors.New("boom"))
	}
	p.mu.Unlock()

	exp.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral, got: %v", err)
	}
	assertDeferredSpan(t, exp, 3_600_000)
}

// #376: a pre-flight refusal is a config error and never a deferral: it reaches
// the caller as itself, and it changes neither the failure count nor the
// window — the next call inside the window still reports the original wait.
func TestCloneOrPull_PreflightRefusalsNotDeferred(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)
	var logs strings.Builder
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newBackoffPuller(t, clk, &logs)
	exp := setupGitopsTestTracer(t)

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")

	// An active window for (missing, master, destDir): one recorded failure.
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); err == nil {
		t.Fatal("expected the failed re-clone to be reported")
	}

	// A refused URL: the refusal, not a deferral.
	if _, err := p.CloneOrPull(context.Background(), "", "master", destDir); !errors.Is(err, ErrRepoURLRefused) {
		t.Fatalf("expected the refusal, got: %v", err)
	} else if errors.Is(err, errDownloadDeferred) {
		t.Fatal("a refused URL must not be deferred")
	}
	// An invalid branch name: the branch error, not a deferral.
	_, err := p.CloneOrPull(context.Background(), missing, "not a branch", destDir)
	if err == nil || !strings.Contains(err.Error(), "check sync.branch") {
		t.Fatalf("expected the branch error, got: %v", err)
	}
	if errors.Is(err, errDownloadDeferred) {
		t.Fatal("an invalid branch must not be deferred")
	}

	// The refusals changed nothing: inside the window the next call still
	// reports the original wait.
	exp.Reset()
	if _, err := p.CloneOrPull(context.Background(), missing, "master", destDir); !errors.Is(err, errDownloadDeferred) {
		t.Fatalf("expected a deferral inside the window, got: %v", err)
	}
	assertDeferredSpan(t, exp, 60_000)
}
