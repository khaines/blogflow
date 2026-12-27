package gitops

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-git/go-git/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	leftoverLine = `msg="content sync: the content directory is updated, but`
)

// longPanic is a panic value whose credential crosses the cut of panicText.
var longPanic = "boom in the run " + strings.Repeat("y", maxEchoedRefLen-36) + " https://user:secret@host/x TAIL"

// startPoll must run inside a synctest bubble: the interval and the limit then use
// the fake clock.
func startPoll(t *testing.T, pull pullFunc, rescan ContentReloader) (*PollStrategy, *funcPuller, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	if rescan == nil {
		rescan = func() error { return nil }
	}
	s, err := NewPollStrategy(30*time.Second, rescan, slogTo(logs))
	if err != nil {
		t.Fatal(err)
	}
	puller := &funcPuller{pull: pull}
	s.SetPuller(puller, "https://user:s3cretT0ken@host/x.git", "main", "content")
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, puller, logs
}

// stick makes the removal of the named entries fail until they are freed.
func stick(t *testing.T, names ...string) (free func(name string)) {
	t.Helper()
	stuck := map[string]bool{}
	for _, name := range names {
		stuck[name] = true
	}
	real := vfs.removeAll
	t.Cleanup(func() { vfs.removeAll = real })
	vfs.removeAll = func(name string) error {
		if stuck[filepath.Base(name)] {
			return syscall.EBUSY
		}
		return real(name)
	}
	return func(name string) { delete(stuck, name) }
}

// directPoll is a poll strategy whose ticks the test runs itself.
func directPoll(t *testing.T, p *Puller, url, dest string, rescan ContentReloader) (tick func(), logs *syncBuffer) {
	t.Helper()
	logs = &syncBuffer{}
	s, err := NewPollStrategy(30*time.Second, rescan, slogTo(logs))
	must(t, err)
	s.SetPuller(p, url, "main", dest)
	return func() { s.runOnce(context.Background(), triggerPoll) }, logs
}

func TestPollStrategy_RetriesAFailedRescan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rescans atomic.Int64
		s, _, logs := startPoll(t, func(_ context.Context, call int64) (bool, error) {
			if call == 2 {
				return false, errors.New("down")
			}
			return call == 1, nil
		}, func() error {
			if rescans.Add(1) < 3 {
				return errors.New("scan failed")
			}
			return nil
		})
		defer func() { _ = s.Stop(context.Background()) }()

		// One entry for each tick: the number of rescans after it.
		for tick, want := range []int64{1, 1, 2, 3, 3} {
			time.Sleep(30 * time.Second)
			synctest.Wait()
			if got := rescans.Load(); got != want {
				t.Fatalf("tick %d: rescans = %d, want %d:\n%s", tick+1, got, want, logs.String())
			}
		}
	})
}

func TestPollStrategy_SurvivesAPanic(t *testing.T) {
	for stage, wantRescans := range map[string]int{stagePull: 1, stageReload: 2} {
		synctest.Test(t, func(t *testing.T) {
			rescans := 0
			s, puller, logs := startPoll(t, func(_ context.Context, call int64) (bool, error) {
				if call == 1 && stage == stagePull {
					panic(longPanic)
				}
				return call == 1, nil
			}, func() error {
				if rescans++; rescans == 1 && stage == stageReload {
					panic(longPanic)
				}
				return nil
			})

			time.Sleep(3*30*time.Second + time.Second)
			synctest.Wait()
			must(t, s.Stop(context.Background()))

			out := logs.String()
			if puller.calls.Load() != 3 || rescans != wantRescans {
				t.Errorf("%s: pulls = %d, rescans = %d, want 3 and %d:\n%s", stage, puller.calls.Load(), rescans, wantRescans, out)
			}
			if !strings.Contains(out, "action=run_panicked stage="+stage+" ") || !strings.Contains(out, "goroutine") {
				t.Errorf("%s: no line for the panic:\n%s", stage, out)
			}
			if strings.Contains(out, "user:secret") || strings.Contains(out, "TAIL") {
				t.Errorf("%s: the panic value is not redacted and cut:\n%s", stage, out)
			}
		})
	}
}

// The first run cannot publish a removal or finish it, and no commit follows.
func TestSync_RemovedPostGoesOffline(t *testing.T) {
	for _, row := range []string{"rescan fails once", "entry stuck", "hard reset fails"} {
		for _, strategy := range []string{"poll", "webhook"} {
			t.Run(strategy+"/"+row, func(t *testing.T) {
				up, url, dest, p := upstreamAndCheckout(t, versionA, 1, "posts")
				site := diskFiles(t, dest)
				failRescan := row == "rescan fails once"
				rescan := func() error {
					if failRescan {
						failRescan = false
						return errors.New("scan failed")
					}
					site = diskFiles(t, dest)
					return nil
				}
				var run func()
				if strategy == "poll" {
					run, _ = directPoll(t, p, url, dest, rescan)
				} else {
					h := newWorkerHarness(t)
					h.ws.SetPuller(p, url, "main", dest)
					h.ws.reloader = rescan
					run = func() { h.ws.runOnce(context.Background(), triggerWebhook) }
				}
				commitTree(t, up, "main", versionB)
				restore := func() {}
				switch row {
				case "entry stuck":
					must(t, os.Mkdir(filepath.Join(dest, "media"), 0o750))
					stick(t, "media")
				case "hard reset fails":
					restore = failReset(t, func() error { return syscall.ENOSPC })
				}

				run()
				if _, online := site["posts/gone.md"]; online != (row != "entry stuck") {
					t.Fatalf("after the first run: post online = %v", online)
				}
				restore()
				run()
				if want := within(versionB, []string{"posts"}); !maps.Equal(site, want) {
					t.Errorf("site = %v, want %v", site, want)
				}
			})
		}
	}
}

// A stuck entry fails neither the pull nor the cleanup, and is tried again.
func TestPull_Leftovers(t *testing.T) {
	spans := setupGitopsTestTracer(t)
	up, url, dest, _ := upstreamAndCheckout(t, tree{"posts/a.md": "a", "posts/x": "f"}, 1, "posts")
	p, logs := loggedPuller(t, 1, "posts")
	for _, name := range []string{"media", "mnt"} {
		must(t, os.Mkdir(filepath.Join(dest, name), 0o750))
	}
	commitTree(t, up, "main", tree{"posts/a.md": "a2", "posts/x": "submodule", "posts-old/o.md": "o"})
	free := stick(t, "media", "mnt")
	step := func(name string, wantChanged bool, wantLines int) {
		t.Helper()
		if changed := pull(t, p, url, "main", dest); changed != wantChanged {
			t.Errorf("%s: changed = %v, want %v", name, changed, wantChanged)
		}
		if n := strings.Count(logs.String(), leftoverLine); n != wantLines {
			t.Errorf("%s: %d leftover lines, want %d:\n%s", name, n, wantLines, logs.String())
		}
	}

	step("two stuck", true, 1)
	if got, want := diskFiles(t, dest), (tree{"posts/a.md": "a2"}); !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	for _, s := range spans.GetSpans() {
		if s.Status.Code == codes.Error {
			t.Errorf("span %s has an error status: %s", s.Name, s.Status.Description)
		}
		marked := slices.ContainsFunc(s.Attributes, func(a attribute.KeyValue) bool { return a.Key == "gitops.leftovers" })
		if s.Name == "gitops.pull" && (!marked || len(s.Events) == 0) {
			t.Errorf("leftovers not on the span: attribute %v, events %d", marked, len(s.Events))
		}
	}
	step("again", true, 2)
	free("media")
	step("one freed", true, 3)
	if hasRealDir(filepath.Join(dest, "media")) || !hasRealDir(filepath.Join(dest, "mnt")) {
		t.Error("want the freed entry gone and the stuck one still there")
	}
	realFetch := pullFetch
	t.Cleanup(func() { pullFetch = realFetch })
	pullFetch = func(*git.Repository, context.Context, *git.FetchOptions) error { return errors.New("down") }
	if changed, err := p.CloneOrPull(context.Background(), url, "main", dest); changed || err == nil {
		t.Errorf("failed fetch: changed = %v, err = %v", changed, err)
	}
	pullFetch = realFetch

	free("mnt")
	step("last freed", true, 3)
	if hasRealDir(filepath.Join(dest, "mnt")) {
		t.Error("the last freed entry is still there")
	}
	step("clean", false, 3)
}

// A stuck file where a submodule entry comes, without sparse dirs.
func TestPull_LeftoverInAFullCheckout(t *testing.T) {
	up, url, dest, _ := upstreamAndCheckout(t, tree{"posts/a.md": "a", "posts/x": "f"}, 1)
	p, logs := loggedPuller(t, 1)
	commitTree(t, up, "main", tree{
		"posts/a.md": "a2", "posts/x": "submodule",
		".gitmodules": "[submodule \"posts/x\"]\n\tpath = posts/x\n\turl = ../x\n",
	})
	stick(t, "x")
	if !pull(t, p, url, "main", dest) || !strings.Contains(logs.String(), leftoverLine) {
		t.Errorf("want a change and a leftover line:\n%s", logs.String())
	}
}

func TestClone_SparseLeftover(t *testing.T) {
	_, url, _, _ := upstreamAndCheckout(t, versionA, 1)
	dest := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dest, "media"), 0o750))
	stick(t, "media")
	p, logs := loggedPuller(t, 1, "posts")
	for n := 1; n <= 2; n++ {
		if !pull(t, p, url, "main", dest) {
			t.Errorf("pull %d: changed = false", n)
		}
		if got := strings.Count(logs.String(), leftoverLine); got != n {
			t.Errorf("pull %d: %d leftover lines, want %d:\n%s", n, got, n, logs.String())
		}
	}
}

// Leftovers in a staging directory would go live, so the re-clone fails.
func TestReclone_SparseLeftoverFails(t *testing.T) {
	up, url, dest, _ := upstreamAndCheckout(t, tree{"posts/a.md": "a"}, 1, "posts")
	p, logs := loggedPuller(t, 1, "posts")
	commitTree(t, up, "main", tree{"posts/a.md": "a2", "posts-old/o.md": "o"})
	dropRemoteConfig(t, dest)
	stick(t, "posts-old")
	if changed, err := p.CloneOrPull(context.Background(), url, "main", dest); changed || !errors.Is(err, syscall.EBUSY) {
		t.Errorf("changed = %v, err = %v, want the re-clone to fail", changed, err)
	}
	if got, want := diskFiles(t, dest), (tree{"posts/a.md": "a"}); !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if strings.Contains(logs.String(), leftoverLine) {
		t.Errorf("leftover line for a re-clone:\n%s", logs.String())
	}
}

// A cleanup that could not look may have left anything: the pull fails.
func TestPull_BlindCleanupFails(t *testing.T) {
	for _, row := range []string{"unreadable index", "directory without read permission"} {
		t.Run(row, func(t *testing.T) {
			if os.Getuid() == 0 {
				t.Skip("root can list every directory")
			}
			up, url, dest, p := upstreamAndCheckout(t, versionA, 1, "posts/en", "z")
			// "z" is read after "posts": its success must not hide the failure.
			files := maps.Clone(versionB)
			files["z/f"] = "f"
			commitTree(t, up, "main", files)
			rescans := 0
			tick, logs := directPoll(t, p, url, dest, func() error { rescans++; return nil })
			p.logger = slogTo(logs)
			real := resetWorktree
			t.Cleanup(func() { resetWorktree = real })
			resetWorktree = func(wt *git.Worktree, opts *git.ResetOptions, dirs []string) error {
				must(t, real(wt, opts, dirs))
				if row == "unreadable index" {
					writeTestFile(t, filepath.Join(dest, ".git", "index"), "damaged")
					return nil
				}
				posts := filepath.Join(dest, "posts")
				t.Cleanup(func() { _ = os.Chmod(posts, 0o750) }) //nolint:gosec // G302: a temp dir
				return os.Chmod(posts, 0o300)                    //nolint:gosec // G302: a temp dir
			}

			tick()
			if rescans != 0 || !strings.Contains(logs.String(), `msg="poll sync: pull failed`) {
				t.Errorf("rescans = %d, want a failed pull:\n%s", rescans, logs.String())
			}
			if strings.Contains(logs.String(), leftoverLine) {
				t.Errorf("leftover line:\n%s", logs.String())
			}
		})
	}
}
