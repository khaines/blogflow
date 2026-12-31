package gitops

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// The checkout names a git-sync link points at are commit hashes.
const (
	sidecarCommitA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	sidecarCommitB = "8f5f0b4f2f0b6b0e6c8e1f3d5a7b9c1d3e5f7a90"
)

// syncBuffer is a log target that a test can read while the strategy writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func sidecarBufferLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// relinkStub stands in for the overlay: it reports what the layer would do.
type relinkStub struct {
	mu      sync.Mutex
	dir     string
	changed bool
	err     error
	calls   int
}

func (r *relinkStub) set(dir string, changed bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dir, r.changed, r.err = dir, changed, err
}

func (r *relinkStub) relinker() (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.dir, r.changed, r.err
}

func (r *relinkStub) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// reloadCounter counts reloads and can fail a chosen number of them.
type reloadCounter struct {
	mu     sync.Mutex
	calls  int
	failOn int // the call number that fails; 0 for none
}

func (r *reloadCounter) reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.failOn > 0 && r.calls == r.failOn {
		return errors.New("a post stops the reload")
	}
	return nil
}

func (r *reloadCounter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func newStepStrategy(t *testing.T, reloader ContentReloader) (*SidecarStrategy, *relinkStub) {
	t.Helper()
	logger, _ := sidecarBufferLogger()
	stub := &relinkStub{dir: "/data/content/.worktrees/" + sidecarCommitA}
	s := NewSidecarStrategy(reloader, logger)
	s.SetDir("/data/content/current")
	s.SetRelinker(stub.relinker, sidecarCommitA)
	return s, stub
}

func TestSidecarStep_IdleChecksChangeNothing(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	now := time.Now()
	for i := 0; i < 100; i++ {
		s.step(now.Add(time.Duration(i)*time.Second), false)
	}
	if got := reloads.count(); got != 0 {
		t.Fatalf("100 idle checks ran %d reloads, want 0", got)
	}
	if got := stub.callCount(); got != 100 {
		t.Fatalf("the relinker was called %d times, want once per check", got)
	}
}

func TestSidecarStep_ReloadsOncePerSwitch(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	now := time.Now()
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(now, false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("a switch ran %d reloads, want 1", got)
	}
	stub.set("/data/content/.worktrees/"+sidecarCommitB, false, nil)
	s.step(now.Add(time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("an unchanged check after the switch ran a reload; %d reloads", got)
	}
}

func TestSidecarStep_FailedRelinkNeverReloads(t *testing.T) {
	reloads := &reloadCounter{}
	logger, buf := sidecarBufferLogger()
	stub := &relinkStub{err: errors.New("link does not lead to a git-sync checkout in the same place as at startup")}
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir("/data/content/current")
	s.SetRelinker(stub.relinker, sidecarCommitA)

	// The failed-relink arm must not record a success: the gauge stays put.
	gaugeBefore := gaugeValue(t, "sidecar")
	now := time.Now()
	s.step(now, false)
	s.step(now.Add(time.Second), true) // an event while the link cannot be followed
	if got := reloads.count(); got != 0 {
		t.Fatalf("a failed relink ran %d reloads, want 0", got)
	}
	if got := gaugeValue(t, "sidecar"); got != gaugeBefore {
		t.Errorf("the freshness gauge moved from %v to %v on a failed relink; a failed relink must not record a success", gaugeBefore, got)
	}
	log := buf.String()
	const warn = "sidecar sync: cannot follow the link — the old posts and pages stay online until this works; files under /static/ may already come from the new commit"
	if !strings.Contains(log, warn) {
		t.Fatalf("no warning about the link: %s", log)
	}
	if strings.Contains(log, sidecarCommitA) || strings.Contains(log, ".worktrees") {
		t.Fatalf("the warning names a target: %s", log)
	}
}

// TestSidecarStep_TheRelinkFailureNamesTheFailedFlag pins that a relink error
// that names its layer (a LayerRelinkError from the composite relinker) puts
// the flag on the WARN line, while the reason stays the wrapped error's own
// fixed text: a bare sentinel, never prefixed with the flag.
func TestSidecarStep_TheRelinkFailureNamesTheFailedFlag(t *testing.T) {
	for _, flag := range []string{"--theme", "--config", "--content"} {
		t.Run(flag, func(t *testing.T) {
			reloads := &reloadCounter{}
			logger, buf := sidecarBufferLogger()
			s := NewSidecarStrategy(reloads.reload, logger)
			s.SetDir("/data/content/current")
			s.SetRelinker((&relinkStub{err: &LayerRelinkError{Flag: flag, Err: errors.New("no such file or directory")}}).relinker, "")

			now := time.Now()
			s.step(now, false)
			line := ""
			for _, l := range strings.Split(buf.String(), "\n") {
				if strings.Contains(l, "cannot follow the link") {
					line = l
				}
			}
			if !strings.Contains(line, "flag="+flag) || !strings.Contains(line, `reason="no such file or directory"`) {
				t.Fatalf("the warning line = %q, want flag=%s and reason=\"no such file or directory\"", line, flag)
			}
			if !strings.Contains(line, "dir=/data/content/current") {
				t.Fatalf("the warning line = %q, want dir=/data/content/current", line)
			}
			if got := reloads.count(); got != 0 {
				t.Fatalf("a failed relink ran %d reloads, want 0", got)
			}
		})
	}
}

// TestSidecarStep_AMoveOfTheFailedLayerIsANewFailure pins that a failure that
// moves from one layer to another with the same reason is a new failure: a new
// WARN and a new count, not a repeat inside the hour.
func TestSidecarStep_AMoveOfTheFailedLayerIsANewFailure(t *testing.T) {
	reloads := &reloadCounter{}
	logger, buf := sidecarBufferLogger()
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir("/data/content/current")
	stub := &relinkStub{err: &LayerRelinkError{Flag: "--theme", Err: errors.New("no such file or directory")}}
	s.SetRelinker(stub.relinker, "")

	now := time.Now()
	s.step(now, false)
	s.step(now.Add(time.Second), false) // the same layer, the same reason: one WARN
	s.step(now.Add(2*time.Second), false)
	if got := strings.Count(buf.String(), "cannot follow the link —"); got != 1 {
		t.Fatalf("the same layer and reason logged %d warnings, want 1:\n%s", got, buf.String())
	}

	// The failure moves to another layer with the same reason: a new WARN.
	stub.set("", false, &LayerRelinkError{Flag: "--config", Err: errors.New("no such file or directory")})
	s.step(now.Add(3*time.Second), false)
	if got := strings.Count(buf.String(), "cannot follow the link —"); got != 2 {
		t.Fatalf("a move to another layer logged %d warnings, want 2:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "flag=--config") {
		t.Fatalf("the second warning does not name --config:\n%s", buf.String())
	}
}

// TestSidecarStep_PartialFailureThenRecoveryReloadsOnce pins the composite
// relinker's partial failure: a check that relinked a layer and then failed on
// another reloads nothing, and the first good check after it repairs and
// reloads exactly once.
func TestSidecarStep_PartialFailureThenRecoveryReloadsOnce(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	now := time.Now()
	// Content moved, the theme layer failed: nothing reloads.
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, &LayerRelinkError{Flag: "--theme", Err: errors.New("no such file or directory")})
	s.step(now, false)
	if got := reloads.count(); got != 0 {
		t.Fatalf("a partial failure reloaded; %d reloads", got)
	}
	// Every layer is at the new directory and nothing changed since: one reload.
	stub.set("/data/content/.worktrees/"+sidecarCommitB, false, nil)
	s.step(now.Add(time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("the repair did not reload once; %d reloads", got)
	}
	s.step(now.Add(2*time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("an unchanged check after the repair reloaded; %d reloads", got)
	}
}

// TestSidecarStep_NewCheckoutFailureIsNotASilentRepeat pins that a reload that
// fails for a checkout, or after an event, is reported as a new failure: a second
// ERROR line and a second count, not a repeat inside the hour.
func TestSidecarStep_NewCheckoutFailureIsNotASilentRepeat(t *testing.T) {
	for _, row := range []struct {
		name    string
		advance func(s *SidecarStrategy, stub *relinkStub, now time.Time)
	}{
		{"a new checkout", func(s *SidecarStrategy, stub *relinkStub, now time.Time) {
			stub.set("/data/content/.worktrees/"+sidecarCommitB+"/docs", true, nil)
			s.step(now.Add(time.Second), false)
		}},
		{"an event", func(s *SidecarStrategy, stub *relinkStub, now time.Time) {
			stub.set("/data/content/.worktrees/"+sidecarCommitB+"/docs", false, nil)
			s.step(now.Add(time.Second), true)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			var reloads int
			logger, buf := sidecarBufferLogger()
			stub := &relinkStub{dir: "/data/content/.worktrees/" + sidecarCommitA}
			s := NewSidecarStrategy(func() error {
				reloads++
				return errors.New("a post stops the reload")
			}, logger)
			s.SetDir("/data/content/current")
			s.SetRelinker(stub.relinker, sidecarCommitA)
			failed := func() float64 {
				return testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeReloadFailed))
			}

			now := time.Now()
			stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
			s.step(now, false) // the first switch, and a reload that fails
			if got := strings.Count(buf.String(), "level=ERROR"); got != 1 {
				t.Fatalf("the first failed reload was logged at ERROR %d times, want 1: %s", got, buf.String())
			}
			before := failed()

			row.advance(s, stub, now)
			if reloads != 2 {
				t.Fatalf("%s did not reload: %d reloads, want 2", row.name, reloads)
			}
			if got := strings.Count(buf.String(), "level=ERROR"); got != 2 {
				t.Fatalf("the second failed reload was logged at ERROR %d times, want 2: %s", got, buf.String())
			}
			if got := failed() - before; got != 1 {
				t.Fatalf("the second failed reload was counted %v times, want 1", got)
			}
		})
	}
}

func TestSidecarStep_RetriesAFailedReload(t *testing.T) {
	reloads := &reloadCounter{failOn: 1}
	s, stub := newStepStrategy(t, reloads.reload)
	now := time.Now()
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(now, false) // the reload fails
	stub.set("/data/content/.worktrees/"+sidecarCommitB, false, nil)

	s.step(now.Add(10*time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("the same directory was retried after 10 s; %d reloads, want 1", got)
	}
	s.step(now.Add(sidecarRetryEvery+time.Second), false)
	if got := reloads.count(); got != 2 {
		t.Fatalf("the same directory was not retried after the wait; %d reloads, want 2", got)
	}
}

func TestSidecarStep_EventAndSwitchTryAtOnceAfterAFailedReload(t *testing.T) {
	for _, row := range []struct {
		name    string
		advance func(s *SidecarStrategy, stub *relinkStub, now time.Time)
	}{
		{"an event", func(s *SidecarStrategy, stub *relinkStub, now time.Time) {
			// Only the event is new; the layer is where the last check left it.
			stub.set("/data/content/.worktrees/"+sidecarCommitB, false, nil)
			s.step(now.Add(time.Second), true)
		}},
		{"a new target", func(s *SidecarStrategy, stub *relinkStub, now time.Time) {
			stub.set("/data/content/.worktrees/"+sidecarCommitB+"/docs", true, nil)
			s.step(now.Add(time.Second), false)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			reloads := &reloadCounter{failOn: 1}
			s, stub := newStepStrategy(t, reloads.reload)
			now := time.Now()
			stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
			s.step(now, false)
			row.advance(s, stub, now)
			if got := reloads.count(); got != 2 {
				t.Fatalf("%s during the wait did not reload at once; %d reloads, want 2", row.name, got)
			}
		})
	}
}

// TestSidecarStep_RepairedRelinkReloads pins that the first good check after a
// failed relink reloads at once, that the line says so, and that the next switch
// is not reported as a recovery again.
func TestSidecarStep_RepairedRelinkReloads(t *testing.T) {
	reloads := &reloadCounter{}
	logger, buf := sidecarBufferLogger()
	stub := &relinkStub{dir: "/data/content/.worktrees/" + sidecarCommitA}
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir("/data/content/current")
	s.SetRelinker(stub.relinker, sidecarCommitA)

	now := time.Now()
	stub.set("", false, errors.New("no such file or directory"))
	s.step(now, false)
	if got := reloads.count(); got != 0 {
		t.Fatalf("a failed relink reloaded")
	}
	// The link is right again, at the same directory as before.
	stub.set("/data/content/.worktrees/"+sidecarCommitA, false, nil)
	s.step(now.Add(time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("the first good check after a failure did not reload; %d reloads", got)
	}
	if got := strings.Count(buf.String(), "working again"); got != 1 {
		t.Fatalf("the repaired link was reported as a recovery %d times, want 1: %s", got, buf.String())
	}

	// A switch after the recovery is not a recovery.
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(now.Add(2*time.Second), false)
	if got := reloads.count(); got != 2 {
		t.Fatalf("the switch after the recovery did not reload; %d reloads", got)
	}
	if got := strings.Count(buf.String(), "working again"); got != 1 {
		t.Fatalf("a plain switch was reported as a recovery: %s", buf.String())
	}
}

// TestSidecarStep_RepairSkipsAFailedReloadsWait pins that a link that works again
// reloads at once, also when the reload of the same directory failed before the
// link broke: the repair does not wait for the retry. That reload is the recovery,
// and a later one is not.
func TestSidecarStep_RepairSkipsAFailedReloadsWait(t *testing.T) {
	reloads := &reloadCounter{failOn: 1}
	logger, buf := sidecarBufferLogger()
	stub := &relinkStub{dir: "/data/content/.worktrees/" + sidecarCommitA}
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir("/data/content/current")
	s.SetRelinker(stub.relinker, sidecarCommitA)

	now := time.Now()
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(now, false) // the reload fails, and the retry is 30 s away
	stub.set("", false, errors.New("no such file or directory"))
	s.step(now.Add(time.Second), false) // the link is refused
	stub.set("/data/content/.worktrees/"+sidecarCommitB, false, nil)
	s.step(now.Add(2*time.Second), false) // the same directory again
	if got := reloads.count(); got != 2 {
		t.Fatalf("the repaired link waited for the retry; %d reloads, want 2", got)
	}
	if got := strings.Count(buf.String(), "working again"); got != 1 {
		t.Fatalf("the reload after the failure was reported as a recovery %d times, want 1: %s", got, buf.String())
	}

	// The failure is over: the next checkout is not reported as a recovery again.
	stub.set("/data/content/.worktrees/"+sidecarCommitB+"/docs", true, nil)
	s.step(now.Add(3*time.Second), false)
	if got := reloads.count(); got != 3 {
		t.Fatalf("the checkout after the recovery did not reload; %d reloads", got)
	}
	if got := strings.Count(buf.String(), "working again"); got != 1 {
		t.Fatalf("a plain checkout after the recovery was reported as a recovery: %s", buf.String())
	}
}

func TestSidecarStep_CountsAFailureAboutEveryThirtySeconds(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	stub.set("", false, errors.New("no such file or directory"))
	before := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeRelinkFailed))
	now := time.Now()
	for i := 0; i < 29; i++ {
		s.step(now.Add(time.Duration(i)*time.Second), false)
	}
	after29 := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeRelinkFailed))
	if got := after29 - before; got != 1 {
		t.Fatalf("29 checks of one failure counted %v, want 1", got)
	}
	s.step(now.Add(30*time.Second), false)
	after30 := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeRelinkFailed))
	if got := after30 - before; got != 2 {
		t.Fatalf("the failure was counted %v times after 30 s, want 2", got)
	}
}

func TestSidecarStep_LogsAFailureOnceAnHour(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	logger, buf := sidecarBufferLogger()
	s.logger = logger
	stub.set("", false, errors.New("no such file or directory"))
	now := time.Now()
	s.step(now, false)
	s.step(now.Add(time.Second), false)
	if got := strings.Count(buf.String(), "level=WARN"); got != 1 {
		t.Fatalf("the first failure was logged at WARN %d times, want 1: %s", got, buf.String())
	}
	s.step(now.Add(sidecarRetryEvery+time.Second), false)
	if got := strings.Count(buf.String(), "level=DEBUG"); got != 1 {
		t.Fatalf("the repeat after 30 s was not logged at DEBUG: %s", buf.String())
	}
	s.step(now.Add(sidecarWarnEvery+time.Second), false)
	if got := strings.Count(buf.String(), "level=WARN"); got != 2 {
		t.Fatalf("the lasting failure was logged at WARN %d times after an hour, want 2", got)
	}
}

func TestSidecarStep_WorkingAgainOnlyAfterASuccessfulReload(t *testing.T) {
	reloads := &reloadCounter{failOn: 1}
	s, stub := newStepStrategy(t, reloads.reload)
	logger, buf := sidecarBufferLogger()
	s.logger = logger
	now := time.Now()

	stub.set("", false, errors.New("no such file or directory"))
	s.step(now, false)
	// The link works again, but the reload fails: no recovery line and no revision.
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(now.Add(time.Second), false)
	if strings.Contains(buf.String(), "working again") {
		t.Fatalf("a recovery was logged although the reload failed: %s", buf.String())
	}
	if strings.Contains(buf.String(), "revision=") {
		t.Fatalf("a failed reload logged a revision: %s", buf.String())
	}
	s.step(now.Add(sidecarRetryEvery+2*time.Second), false)
	log := buf.String()
	if !strings.Contains(log, "sidecar sync: working again, content updated") {
		t.Fatalf("no recovery line after the reload worked: %s", log)
	}
	if !strings.Contains(log, "revision="+sidecarCommitB) {
		t.Fatalf("the recovery line has no revision of the new checkout: %s", log)
	}
}

func TestSidecarStrategy_StartLogsTheStartupRevision(t *testing.T) {
	logger, buf := sidecarBufferLogger()
	s := NewSidecarStrategy(func() error { return errors.New("a post stops the reload") }, logger)
	s.SetDir("/data/content/current")
	// The scan read commit A; the link has already moved to B.
	s.SetRelinker(func() (string, bool, error) {
		return "/data/content/.worktrees/" + sidecarCommitB, true, nil
	}, sidecarCommitA)
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		log := buf.String()
		if strings.Contains(log, "sidecar sync: content reload failed") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	log := buf.String()
	if !strings.Contains(log, "sidecar strategy started") || !strings.Contains(log, "revision="+sidecarCommitA) {
		t.Fatalf("the start line does not name the checkout the scan read: %s", log)
	}
	if strings.Contains(log, "content updated") {
		t.Fatalf("a switch was reported as published although the reload failed: %s", log)
	}
}

// sidecarOverlay builds an overlay whose content layer is dir/current.
func sidecarOverlay(t *testing.T, root string) *overlayfs.OverlayFS {
	t.Helper()
	ofs, err := overlayfs.NewFromPaths("", filepath.Join(root, "current"), "",
		fstest.MapFS{"posts/a.md": {Data: []byte("DEFAULT")}})
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	return ofs
}

// sidecarCheckout writes one post into a checkout.
func sidecarCheckout(t *testing.T, root, commit, body string) {
	t.Helper()
	dir := filepath.Join(root, ".worktrees", commit, "posts")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sidecarSwitch(t *testing.T, root, commit string) {
	t.Helper()
	link := filepath.Join(root, "current")
	tmp := link + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(".worktrees/"+commit, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

// TestSidecarStep_PublishDuringReload pins the decision: the reload that races a
// switch may publish what it read, and the next check repairs it.
func TestSidecarStep_PublishDuringReload(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "content")
	sidecarCheckout(t, root, sidecarCommitA, "A")
	sidecarSwitch(t, root, sidecarCommitA)
	ofs := sidecarOverlay(t, root)

	logger, _ := sidecarBufferLogger()
	s := NewSidecarStrategy(nil, logger)
	s.SetDir(filepath.Join(root, "current"))
	s.SetRelinker(func() (string, bool, error) { return ofs.RelinkLayer("content") }, sidecarCommitA)

	var published []string
	s.reloader = func() error {
		first, _ := fs.ReadFile(ofs, "posts/a.md")
		if len(published) == 0 {
			sidecarCheckout(t, root, sidecarCommitB, "B")
			sidecarSwitch(t, root, sidecarCommitB)
			_ = os.RemoveAll(filepath.Join(root, ".worktrees", sidecarCommitA))
		}
		second, _ := fs.ReadFile(ofs, "posts/a.md")
		published = append(published, string(first)+"|"+string(second))
		return nil
	}

	now := time.Now()
	s.step(now, true) // an event: relink (no change) and reload, which switches mid-run
	if len(published) != 1 {
		t.Fatalf("reloads = %v, want one", published)
	}
	if published[0] != "A|DEFAULT" {
		t.Fatalf("the racing reload read %q, want the checkout it started in and then the defaults", published[0])
	}
	s.step(now.Add(time.Second), false)
	body, err := fs.ReadFile(ofs, "posts/a.md")
	if err != nil || string(body) != "B" {
		t.Fatalf("the next check served %q, %v; want B", body, err)
	}
	if len(published) != 2 {
		t.Fatalf("the next check did not reload: %v", published)
	}
}

// TestSidecarLoop_FollowsASwitchBeforeStart drives the loop through an injected
// tick: the switch happens before Start and is followed at the first check.
func TestSidecarLoop_FollowsASwitchBeforeStart(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "content")
	sidecarCheckout(t, root, sidecarCommitA, "A")
	sidecarSwitch(t, root, sidecarCommitA)
	ofs := sidecarOverlay(t, root)

	// The switch happens while the overlay and the strategy are being built.
	sidecarCheckout(t, root, sidecarCommitB, "B")
	sidecarSwitch(t, root, sidecarCommitB)
	_ = os.RemoveAll(filepath.Join(root, ".worktrees", sidecarCommitA))

	reloaded := make(chan struct{}, 4)
	logger, _ := sidecarBufferLogger()
	s := NewSidecarStrategy(func() error { reloaded <- struct{}{}; return nil }, logger)
	s.SetDir(filepath.Join(root, "current"))
	s.SetRelinker(func() (string, bool, error) { return ofs.RelinkLayer("content") }, sidecarCommitA)
	ticks := make(chan time.Time)
	s.tick = ticks

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch before Start was not followed")
	}
	if body, err := fs.ReadFile(ofs, "posts/a.md"); err != nil || string(body) != "B" {
		t.Fatalf("after the first check: %q, %v; want B", body, err)
	}
}

// TestSidecarLoop_EventBelowALinkedParentReloads pins that the watcher still
// fires when only a directory above the content path is a link.
func TestSidecarLoop_EventBelowALinkedParentReloads(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(base, "real")
	root := filepath.Join(real, "content")
	sidecarCheckout(t, root, sidecarCommitA, "A")
	sidecarSwitch(t, root, sidecarCommitA)
	linked := filepath.Join(base, "linked")
	if err := os.Symlink(real, linked); err != nil {
		t.Fatal(err)
	}

	reloaded := make(chan struct{}, 4)
	logger, _ := sidecarBufferLogger()
	s := NewSidecarStrategy(func() error { reloaded <- struct{}{}; return nil }, logger)
	s.SetDir(filepath.Join(linked, "content"))
	// As in production: a relinker is set, and this path names no checkout, so
	// every check reports no change and only events reload.
	s.SetRelinker(func() (string, bool, error) { return "", false, nil }, "")
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	if err := os.WriteFile(filepath.Join(root, "probe"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("an event below a linked parent did not reload")
	}
	_ = s.Stop(context.Background())
}

// TestSidecarStrategy_StartNeedsAWatchOrARelinker pins that a watcher that
// cannot be armed is fatal only when there is no relinker: the relinker checks
// the git-sync links once a second, also when the content path names no
// checkout.
func TestSidecarStrategy_StartNeedsAWatchOrARelinker(t *testing.T) {
	logger, buf := sidecarBufferLogger()
	reloads := &reloadCounter{}
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir(filepath.Join(t.TempDir(), "not-there"))
	if err := s.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded with no watch and no relinker")
	}
	if strings.Contains(buf.String(), "sidecar strategy started") {
		t.Fatalf("the start line was logged although the start failed: %s", buf.String())
	}

	// A relinker with no checkout still follows a switch of a theme or config
	// link, so the failed watch is a warning, not a fault.
	logger2, buf2 := sidecarBufferLogger()
	s2 := NewSidecarStrategy(reloads.reload, logger2)
	s2.SetDir(filepath.Join(t.TempDir(), "not-there"))
	s2.SetRelinker(func() (string, bool, error) { return "", false, nil }, "")
	if err := s2.Start(context.Background()); err != nil {
		t.Fatalf("Start with a relinker and no watch: %v", err)
	}
	t.Cleanup(func() { _ = s2.Stop(context.Background()) })
	const warn = "cannot watch the content directory for changes — BlogFlow checks the git-sync links once a second instead"
	if !strings.Contains(buf2.String(), warn) {
		t.Fatalf("no warning about the watch: %s", buf2.String())
	}
	if !strings.Contains(buf2.String(), "sidecar strategy started") {
		t.Fatalf("no start line after the watch warning: %s", buf2.String())
	}
}

// TestSidecarStrategy_StartSurvivesAFailedWatchWithACheckout pins that Start
// succeeds, warns and logs the start line when the watcher cannot be armed and the
// path names a checkout.
func TestSidecarStrategy_StartSurvivesAFailedWatchWithACheckout(t *testing.T) {
	logger, buf := sidecarBufferLogger()
	reloads := &reloadCounter{}
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir(filepath.Join(t.TempDir(), "not-there"))
	s.SetRelinker(func() (string, bool, error) { return "", false, nil }, sidecarCommitA)
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start with a checkout and no watch: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	if !strings.Contains(buf.String(), "cannot watch the content directory for changes — BlogFlow checks the git-sync links once a second instead") {
		t.Fatalf("no warning about the watch: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "sidecar strategy started") {
		t.Fatalf("no start line after the watch warning: %s", buf.String())
	}
}

// TestSidecarStep_RepairTriesAtOnceThenWaits pins both sides of a repair: the
// first good check after a failure reloads at once, and when that reload fails
// the same directory waits sidecarRetryEvery.
func TestSidecarStep_RepairTriesAtOnceThenWaits(t *testing.T) {
	reloads := &reloadCounter{failOn: 1}
	s, stub := newStepStrategy(t, reloads.reload)
	now := time.Now()
	stub.set("", false, errors.New("no such file or directory"))
	s.step(now, false) // refused link: nothing reloads
	if got := reloads.count(); got != 0 {
		t.Fatalf("a refused link reloaded")
	}
	// The link is good again at the same directory: one reload at once.
	stub.set("/data/content/.worktrees/"+sidecarCommitA, false, nil)
	s.step(now.Add(time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("the repair did not reload at once; %d reloads", got)
	}
	// That reload failed, so the same directory waits.
	s.step(now.Add(2*time.Second), false)
	if got := reloads.count(); got != 1 {
		t.Fatalf("the failed reload was repeated inside the wait; %d reloads", got)
	}
	s.step(now.Add(sidecarRetryEvery+2*time.Second), false)
	if got := reloads.count(); got != 2 {
		t.Fatalf("the wait did not end in a retry; %d reloads", got)
	}
}

// TestSidecarStep_AReasonChangeIsCountedAndLogged pins that a failure with a new
// reason is counted and logged again, although the previous one already was.
func TestSidecarStep_AReasonChangeIsCountedAndLogged(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	logger, buf := sidecarBufferLogger()
	s.logger = logger
	now := time.Now()
	stub.set("", false, errors.New("no such file or directory"))
	s.step(now, false)
	before := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeRelinkFailed))
	stub.set("", false, errors.New("permission denied"))
	s.step(now.Add(time.Second), false)
	after := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeRelinkFailed))
	if got := after - before; got != 1 {
		t.Fatalf("a new reason was counted %v times, want 1", got)
	}
	if got := strings.Count(buf.String(), "level=WARN"); got != 2 {
		t.Fatalf("a new reason was logged at WARN %d times, want 2: %s", got, buf.String())
	}
}

// TestSidecarStep_ReloadOutcomeIsCounted pins the ok outcome.
func TestSidecarStep_ReloadOutcomeIsCounted(t *testing.T) {
	reloads := &reloadCounter{}
	s, stub := newStepStrategy(t, reloads.reload)
	before := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeOK))
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(time.Now(), false)
	if got := testutil.ToFloat64(syncReloadTotal.WithLabelValues("sidecar", reloadOutcomeOK)) - before; got != 1 {
		t.Fatalf("a published reload counted ok %v times, want 1", got)
	}
}

// TestSidecarStep_NoRevisionWithoutAPublish pins that a reload that fails after a
// switch logs no revision.
func TestSidecarStep_NoRevisionWithoutAPublish(t *testing.T) {
	reloads := &reloadCounter{failOn: 1}
	s, stub := newStepStrategy(t, reloads.reload)
	logger, buf := sidecarBufferLogger()
	s.logger = logger
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)
	s.step(time.Now(), false)
	if strings.Contains(buf.String(), "revision=") {
		t.Fatalf("a failed reload named a revision: %s", buf.String())
	}
}

// TestSidecarStep_ContentUpdatedLineEndsInRevision pins the ordered attribute
// contract of the sidecar "content updated" line: revisionAttrs puts revision
// last. Both sidecar lines share revisionAttrs, so this single pin is
// deliberate; a reorder must fail it. The message match is exact — the
// "working again, content updated" line contains this message as a substring
// and must not satisfy it. Not parallel: the gauge is global.
func TestSidecarStep_ContentUpdatedLineEndsInRevision(t *testing.T) {
	captured := 0
	var keys []string
	var revision string
	logger := slog.New(captureHandler{seen: func(r slog.Record) {
		if r.Message != "sidecar sync: content updated" {
			return
		}
		captured++
		keys = nil
		revision = ""
		r.Attrs(func(a slog.Attr) bool {
			keys = append(keys, a.Key)
			if a.Key == "revision" {
				revision = a.Value.String()
			}
			return true
		})
	}})

	reloads := &reloadCounter{}
	stub := &relinkStub{dir: "/data/content/.worktrees/" + sidecarCommitA}
	s := NewSidecarStrategy(reloads.reload, logger)
	s.SetDir("/data/content/current")
	s.SetRelinker(stub.relinker, sidecarCommitA)
	stub.set("/data/content/.worktrees/"+sidecarCommitB, true, nil)

	s.step(time.Now(), false)

	if captured != 1 {
		t.Fatalf("captured %d %q lines, want 1", captured, "sidecar sync: content updated")
	}
	if revision != sidecarCommitB {
		t.Errorf("revision = %q, want %q", revision, sidecarCommitB)
	}
	last := ""
	if len(keys) > 0 {
		last = keys[len(keys)-1]
	}
	if last != "revision" {
		t.Errorf("the last attribute is %q on keys %v, want revision last", last, keys)
	}
}
