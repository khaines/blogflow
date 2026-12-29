package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

var (
	versionA = tree{"posts/a.md": "a1", "posts/gone.md": "takedown", "posts/en/e.md": "e", "static/gone.css": "old", "readme.md": "r"}
	versionB = tree{"posts/a.md": "a2", "posts/en/e.md": "e", "posts/new.md": "n", "readme.md": "r"}
)

var checkoutShapes = []struct {
	name  string
	depth int
	dirs  []string
}{{"shallow", 1, nil}, {"full", 100, nil}, {"sparse", 1, []string{"posts/en", "static"}}, {"sparse top level", 1, []string{"posts", "static"}}}

// upstreamAndCheckout makes a bare upstream that holds files on main, and a
// trusted checkout of it made by the returned Puller.
func upstreamAndCheckout(t *testing.T, files tree, depth int, dirs ...string) (up *git.Repository, url, dest string, p *Puller) {
	t.Helper()
	url, dest = t.TempDir(), filepath.Join(t.TempDir(), "co")
	up = newRepo(t, url, true)
	must(t, up.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")))
	commitTree(t, up, "main", files)
	p, _ = loggedPuller(t, depth, dirs...)
	pull(t, p, url, "main", dest)
	return up, url, dest, p
}

// TestPull_RepairsCheckoutAtStart covers what a kill leaves behind: a new
// process must end with exactly the files of the branch, without a re-clone.
func TestPull_RepairsCheckoutAtStart(t *testing.T) {
	moveHEAD := func(mode git.ResetMode) func(*testing.T, *git.Repository, string) {
		return func(t *testing.T, repo *git.Repository, _ string) {
			ref, err := repo.Reference("refs/remotes/origin/main", true)
			must(t, err)
			wt, err := repo.Worktree()
			must(t, err)
			must(t, wt.Reset(&git.ResetOptions{Commit: ref.Hash(), Mode: mode}))
		}
	}
	damageIndex := func(damage func([]byte) []byte) func(*testing.T, *git.Repository, string) {
		return func(t *testing.T, repo *git.Repository, dest string) {
			moveHEAD(git.SoftReset)(t, repo, dest)
			index := filepath.Join(dest, ".git", "index")
			b, err := os.ReadFile(index) //nolint:gosec // G304: a temp dir
			must(t, err)
			must(t, os.Remove(index))
			if b = damage(b); b != nil {
				must(t, os.WriteFile(index, b, 0o600))
			}
		}
	}
	states := map[string]func(*testing.T, *git.Repository, string){
		"fetched only":  func(*testing.T, *git.Repository, string) {},
		"HEAD moved":    moveHEAD(git.SoftReset),
		"index written": moveHEAD(git.MixedReset),
		"files cut": func(t *testing.T, repo *git.Repository, dest string) {
			moveHEAD(git.MixedReset)(t, repo, dest)
			for name := range diskFiles(t, dest) {
				must(t, os.WriteFile(filepath.Join(dest, name), nil, 0o600))
			}
		},
		"index empty":    damageIndex(func([]byte) []byte { return []byte{} }),
		"index short":    damageIndex(func(b []byte) []byte { return b[:40] }),
		"index checksum": damageIndex(func(b []byte) []byte { return b[:len(b)-3] }),
		"index zeroed":   damageIndex(func(b []byte) []byte { return make([]byte, len(b)) }),
		"index missing":  damageIndex(func([]byte) []byte { return nil }),
	}
	for _, shape := range checkoutShapes {
		for name, state := range states {
			t.Run(shape.name+"/"+name, func(t *testing.T) {
				up, url, dest, _ := upstreamAndCheckout(t, versionA, shape.depth, shape.dirs...)
				commitTree(t, up, "main", versionB)
				repo, err := git.PlainOpen(dest)
				must(t, err)
				if err := repo.Fetch(&git.FetchOptions{Depth: shape.depth}); err != nil {
					t.Fatal(err)
				}
				state(t, repo, dest)
				writeMarker(t, dest, "kept") // a re-clone would lose it

				p, logs := loggedPuller(t, shape.depth, shape.dirs...)
				if !pull(t, p, url, "main", dest) {
					t.Error("changed = false after a reset")
				}
				if got, want := diskFiles(t, dest), within(versionB, shape.dirs); !maps.Equal(got, want) {
					t.Errorf("files = %v, want %v", got, want)
				}
				assertMarker(t, dest, "kept")
				if !strings.Contains(logs.String(), `level=INFO msg="fetch complete, resetting the checkout"`) {
					t.Error("no INFO line before the reset")
				}
				damaged := strings.HasPrefix(name, "index ") && name != "index written" && name != "index missing"
				if got := strings.Contains(logs.String(), "the git index cannot be read"); got != damaged {
					t.Errorf("index WARN = %v, want %v\n%s", got, damaged, logs)
				}
				if pull(t, p, url, "main", dest) {
					t.Error("changed = true on the quiet pull after the repair")
				}
			})
		}
	}
}

// TestPull_TrustsOnlyACompleteSync checks when a quiet pull resets and when not.
func TestPull_TrustsOnlyACompleteSync(t *testing.T) {
	resets := 0
	realReset, realFetch := resetWorktree, pullFetch
	t.Cleanup(func() { resetWorktree, pullFetch = realReset, realFetch })
	resetWorktree = func(wt *git.Worktree, opts *git.ResetOptions, dirs []string) error {
		resets++
		return realReset(wt, opts, dirs)
	}
	up, url, dest, p := upstreamAndCheckout(t, versionA, 1)
	quiet := func(step string, wantReset bool) {
		t.Helper()
		before := resets
		if changed := pull(t, p, url, "main", dest); changed != wantReset || (resets > before) != wantReset {
			t.Errorf("%s: changed = %v, resets = %d, want a reset: %v", step, changed, resets-before, wantReset)
		}
	}
	fails := func(step string) {
		t.Helper()
		_, err := p.CloneOrPull(context.Background(), url, "main", dest)
		if err == nil {
			t.Fatalf("%s: no error", step)
		}
	}
	gone := filepath.Join(dest, "posts", "gone.md")

	quiet("after the clone", false)
	must(t, os.Remove(gone))
	quiet("a file deleted by hand", false)

	pullFetch = func(*git.Repository, context.Context, *git.FetchOptions) error { return errors.New("down") }
	fails("fetch down")
	pullFetch = realFetch
	quiet("after a failed fetch", false)

	p, _ = loggedPuller(t, 1)
	pullFetch = func(*git.Repository, context.Context, *git.FetchOptions) error { return errors.New("down") }
	fails("fetch down at start")
	pullFetch = realFetch
	quiet("first pull after a failed start", true)
	if _, err := os.Stat(gone); err != nil {
		t.Error("a file deleted by hand did not return at the next start")
	}

	for _, panics := range []bool{false, true} {
		files := tree{"posts/a.md": "panics " + map[bool]string{true: "yes", false: "no"}[panics]}
		commitTree(t, up, "main", files)
		restore := failReset(t, func() error {
			if panics {
				panic("boom")
			}
			return syscall.ENOSPC
		})
		func() {
			defer func() { _ = recover() }()
			fails("failing reset")
		}()
		restore()
		quiet("retry with a quiet remote", true)
		if got := diskFiles(t, dest); !maps.Equal(got, files) {
			t.Errorf("files after the retry = %v, want %v", got, files)
		}
		quiet("after the retry", false)
	}

	// After a failed reset, upstream goes back to the commit trusted before it.
	trusted := p.synced.hash
	commitTree(t, up, "main", tree{"posts/a.md": "half"})
	restore := failReset(t, func() error { return syscall.ENOSPC })
	fails("failing reset")
	restore()
	must(t, up.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", trusted)))
	if !pull(t, p, url, "main", dest) {
		t.Error("the commit trusted before a failed reset was trusted again")
	}

	second := filepath.Join(t.TempDir(), "second")
	pull(t, p, url, "main", second)
	must(t, os.Remove(filepath.Join(second, "posts", "a.md")))
	pull(t, p, url, "main", dest)
	if !pull(t, p, url, "main", second) {
		t.Error("another directory at the same commit was trusted")
	}

	dropRemoteConfig(t, dest)
	if !pull(t, p, url, "main", dest) {
		t.Error("expected a re-clone")
	}
	quiet("after a re-clone", false)

	must(t, os.WriteFile(filepath.Join(dest, ".git", "refs", "heads", "cut"), nil, 0o600))
	if !pull(t, p, url, "main", dest) {
		t.Error("an empty ref file did not lead to a re-clone")
	}
}

// TestPull_FailedCleanupIsRetried: one row for the cleanup before the hard reset,
// one for that after it, and two for a hard reset that fails. Only those two fail
// the pull.
func TestPull_FailedCleanupIsRetried(t *testing.T) {
	for _, stuck := range []string{"media", "en-draft.md", "", "en-old"} {
		up, url, dest, p := upstreamAndCheckout(t, versionA, 1, "posts/en")
		commitTree(t, up, "main", tree{"posts/en/e.md": "e2", "posts/en-draft.md": "d"})
		must(t, os.Mkdir(filepath.Join(dest, "media"), 0o750)) // outside the set
		sibling := filepath.Join(dest, "posts", "en-old")
		restore := func() {}
		free := stick(t, stuck)
		resetFails := stuck == "" || stuck == "en-old" // go-git wrote a sibling first
		if resetFails {
			restore = failReset(t, func() error {
				writeTestFile(t, sibling, "draft")
				return syscall.ENOSPC
			})
		}
		changed, err := p.CloneOrPull(context.Background(), url, "main", dest)
		if !resetFails && (!changed || err != nil) {
			t.Fatalf("%q: changed = %v, err = %v, want a success", stuck, changed, err)
		} else if resetFails && (!errors.Is(err, errAfterFetch) || !errors.Is(err, syscall.ENOSPC)) {
			t.Fatalf("%q: err = %v, want that of the reset", stuck, err)
		}
		if stuck == "media" && diskFiles(t, dest)["posts/en/e.md"] != "e2" {
			t.Error("a failed cleanup stopped the reset")
		}
		if _, err := os.Lstat(sibling); err == nil && stuck == "" {
			t.Error("the sibling stays after a failed reset")
		}
		restore()
		free(stuck)
		if !pull(t, p, url, "main", dest) {
			t.Error("changed = false on the retry")
		}
		if got, want := diskFiles(t, dest), (tree{"posts/en/e.md": "e2"}); !maps.Equal(got, want) {
			t.Errorf("files = %v, want %v", got, want)
		}
	}
}

// TestClone_SparseResetFails: a first sparse clone that fails late leaves no
// prefix sibling, and one that fails early removes none of the files it found.
func TestClone_SparseResetFails(t *testing.T) {
	url := t.TempDir()
	up := newRepo(t, url, true)
	must(t, up.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")))
	for _, late := range []bool{true, false} {
		dest := filepath.Join(t.TempDir(), "co")
		sibling := filepath.Join(dest, "posts-old", "o.md")
		restore := func() {}
		if late {
			commitTree(t, up, "main", tree{"posts/a.md": "a"})
			restore = failReset(t, func() error {
				must(t, os.MkdirAll(filepath.Dir(sibling), 0o750))
				writeTestFile(t, sibling, "draft")
				return syscall.ENOSPC
			})
		} else { // go-git refuses the name while it writes the index
			commitTree(t, up, "main", tree{"posts/.GIT/x": "x"})
			must(t, os.MkdirAll(filepath.Dir(sibling), 0o750))
			writeTestFile(t, sibling, "found there")
		}
		p, _ := loggedPuller(t, 1, "posts")
		changed, err := p.CloneOrPull(context.Background(), url, "main", dest)
		restore()
		if changed || err == nil || !strings.Contains(err.Error(), "gitops: reset "+dest) {
			t.Errorf("late %v: changed = %v, err = %v, want a reset error", late, changed, err)
		}
		if _, err := os.Stat(sibling); (err == nil) == late {
			t.Errorf("late %v: sibling: %v", late, err)
		}
	}
}

// TestPull_TypeChanges: go-git cannot always turn a directory into a file, or
// another entry into a submodule.
func TestPull_TypeChanges(t *testing.T) {
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "keep.md"), "keep")
	link := "->../../../" + filepath.Base(outside) // from posts/ in a checkout
	for _, listed := range []string{"", "-wrong", "absent"} {
		sub, deep := tree{"posts/x": "submodule"}, tree{"posts/x/s": "submodule"}
		for name, files := range map[string]tree{"posts/x": sub, "posts/x/s": deep} {
			if listed != "absent" {
				files[".gitmodules"] = "[submodule \"" + name + listed + "\"]\n\tpath = " + name + "\n\turl = ../x\n"
			}
		}
		states := []tree{
			sub,
			{"posts/x": "f"},
			sub,
			{"posts/x": link},
			sub,
			deep,
			{"posts/x": "f"},
			deep,
			{"posts/x": "->k"},
			{"posts/x/a.md": "a"},
			{"posts/x": "f"},
		}
		for _, dirs := range [][]string{nil, {"posts"}} {
			up, url, dest, p := upstreamAndCheckout(t, tree{"posts/x": "f"}, 1, dirs...)
			// A full checkout leaves these to go-git, which keeps them.
			kept := []string{filepath.Join(dest, "docs", "empty"), filepath.Join(dest, "docs", ".git")}
			for _, name := range kept {
				must(t, os.MkdirAll(name, 0o750))
			}
			for i, files := range states {
				commitTree(t, up, "main", files)
				pull(t, p, url, "main", dest)
				want := within(files, dirs)
				maps.DeleteFunc(want, func(_, content string) bool { return content == "submodule" })
				if got := diskFiles(t, dest); !maps.Equal(got, want) {
					t.Errorf("%q %v step %d: files = %v, want %v", listed, dirs, i, got, want)
				}
			}
			for _, name := range kept {
				if _, err := os.Stat(name); (err == nil) != (dirs == nil) {
					t.Errorf("%v: %s: %v", dirs, name, err)
				}
			}
			// A parent that is a link: nothing below its target is touched.
			must(t, os.RemoveAll(filepath.Join(dest, "posts")))
			must(t, os.Symlink(outside, filepath.Join(dest, "posts")))
			// The index has posts/keep.md, a name that the target holds too.
			commitTree(t, up, "main", tree{"posts/keep.md": "f"})
			pull(t, p, url, "main", dest)
			if got := diskFiles(t, outside); !maps.Equal(got, tree{"keep.md": "keep"}) {
				t.Errorf("%q %v: written or removed outside: %v", listed, dirs, got)
			}
		}
	}
}

// TestCleanCheckout_BadIndexNames: an old index can hold names that no commit
// can bring. The cleanup must end and remove nothing for them.
func TestCleanCheckout_BadIndexNames(t *testing.T) {
	for _, dirs := range [][]string{nil, {"posts"}} {
		_, _, dest, p := upstreamAndCheckout(t, tree{"posts/a.md": "a"}, 1, dirs...)
		repo, err := git.PlainOpen(dest)
		must(t, err)
		idx, err := repo.Storer.Index()
		must(t, err)
		for _, name := range []string{".", "/x"} {
			idx.Add(name).Mode = filemode.Regular
		}
		must(t, repo.Storer.SetIndex(idx))
		must(t, errors.Join(p.cleanCheckout(repo, dest)))
		if got, want := diskFiles(t, dest), (tree{"posts/a.md": "a"}); !maps.Equal(got, want) {
			t.Errorf("%v: files = %v, want %v", dirs, got, want)
		}
		if _, err := git.PlainOpen(dest); err != nil {
			t.Error(err)
		}
	}
}

func TestPull_FollowsBranch(t *testing.T) {
	for _, shape := range checkoutShapes[:3] {
		t.Run(shape.name, func(t *testing.T) {
			spans := setupGitopsTestTracer(t)
			up, url, dest, p := upstreamAndCheckout(t, versionA, shape.depth, shape.dirs...)
			commitTree(t, up, "same", versionA)
			commitTree(t, up, "other", versionB)
			logs := &bytes.Buffer{}
			p.logger = loggerTo(logs)
			head := func() string {
				repo, err := git.PlainOpen(dest)
				must(t, err)
				ref, err := repo.Head()
				must(t, err)
				cfg, err := repo.Config()
				must(t, err)
				return ref.Name().Short() + " " + cfg.Remotes["origin"].Fetch[0].String()
			}
			for _, step := range []struct {
				branch string
				files  tree
			}{{"same", versionA}, {"other", versionB}, {"main", versionA}, {"other", versionB}} {
				if !pull(t, p, url, step.branch, dest) {
					t.Errorf("%s: changed = false", step.branch)
				}
				if got, want := head(), step.branch+" "+fetchRefSpec(step.branch).String(); got != want {
					t.Errorf("HEAD and refspec = %q, want %q", got, want)
				}
				if got, want := diskFiles(t, dest), within(step.files, shape.dirs); !maps.Equal(got, want) {
					t.Errorf("%s: files = %v, want %v", step.branch, got, want)
				}
			}
			if want := `msg="sync.branch changed, switching the checkout" from=main to=same`; !strings.Contains(logs.String(), want) {
				t.Errorf("log misses %q:\n%s", want, logs)
			}
			if !slices.ContainsFunc(spans.GetSpans(), func(s tracetest.SpanStub) bool {
				return slices.Contains(s.Attributes, attribute.String("gitops.branch_switched_from", "main"))
			}) {
				t.Error("no span names the old branch")
			}
			repo, err := git.PlainOpen(dest)
			must(t, err)
			if _, err := repo.Reference("refs/remotes/origin/main", true); err == nil {
				t.Error("the remote ref of the old branch is still there")
			}

			// A plain fetch by the saved config, as v0.6.0 and older do, follows.
			next := commitTree(t, up, "other", tree{"posts/a.md": "a3"})
			must(t, repo.Fetch(&git.FetchOptions{Depth: shape.depth}))
			if ref, err := repo.Reference("refs/remotes/origin/other", true); err != nil || ref.Hash() != next {
				t.Errorf("saved config did not fetch the next commit: %v %v", ref, err)
			}

			before, files := head(), diskFiles(t, dest)
			_, err = p.CloneOrPull(context.Background(), url, "typo", dest)
			if err == nil || !strings.Contains(err.Error(), "check sync.branch") {
				t.Errorf("err = %v, want one that says check sync.branch", err)
			}
			if head() != before || !maps.Equal(diskFiles(t, dest), files) {
				t.Error("a branch that does not exist changed the checkout")
			}

			must(t, repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, next)))
			p.synced = syncedState{}
			pull(t, p, url, "other", dest)
			if want := `from="detached HEAD" to=other`; !strings.Contains(logs.String(), want) {
				t.Errorf("log misses %q", want)
			}
		})
	}
}

// TestPull_FailuresKeepHEADReadable: a failing step must not cost the checkout,
// lead to a re-clone or repeat a WARN.
func TestPull_FailuresKeepHEADReadable(t *testing.T) {
	up, url, dest, p := upstreamAndCheckout(t, versionA, 1)
	commitTree(t, up, "other", versionB)
	logs := &bytes.Buffer{}
	p.logger = loggerTo(logs)
	writeMarker(t, dest, "kept")
	failsTwice := func(step, branch string) {
		t.Helper()
		for range 2 {
			if _, err := p.CloneOrPull(context.Background(), url, branch, dest); err == nil ||
				!strings.Contains(err.Error(), "gitops: reset "+dest) {
				t.Errorf("%s: err = %v, want a reset error", step, err)
			}
		}
		assertMarker(t, dest, "kept")
		repo, err := git.PlainOpen(dest)
		must(t, err)
		if _, err := repo.Head(); err != nil {
			t.Errorf("%s: HEAD: %v", step, err)
		}
	}
	deny := func(rel string, mode os.FileMode) func() {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file modes")
		}
		name := filepath.Join(dest, ".git", rel)
		info, err := os.Stat(name)
		must(t, err)
		must(t, os.Chmod(name, mode))
		return func() { must(t, os.Chmod(name, info.Mode())) }
	}

	allow := deny("refs/heads", 0o500)
	failsTwice("refs/heads not writable", "other")
	allow()
	// HEAD never moved, so no switch happened.
	if n := strings.Count(logs.String(), "sync.branch changed"); n != 0 {
		t.Errorf("branch WARN logged %d times", n)
	}

	p.synced = syncedState{}
	allow = deny("index", 0)
	failsTwice("index not readable", "main")
	allow()
	if strings.Contains(logs.String(), "rebuilding") {
		t.Error("a permission error was taken for a broken index")
	}

	// The last: the branch cannot be saved, which is not fatal.
	allow = deny("config", 0o400)
	defer allow()
	for _, branch := range []string{"other", "main", "other"} {
		pull(t, p, url, branch, dest)
	}
	if n := strings.Count(logs.String(), "could not save sync.branch"); n != 1 {
		t.Errorf("config WARN logged %d times:\n%s", n, logs)
	}
}

// TestPull_MissingObjectsChangeNothing: a commit or a tree that is not there
// must not move HEAD or remove a file. go-git takes a missing tree for the end
// of the list, so without the check the reset succeeds and deletes files.
func TestPull_MissingObjectsChangeNothing(t *testing.T) {
	before := tree{"posts/a.md": "a", "posts/en/e.md": "e", "static/s.css": "s"}
	after := tree{"posts/a.md": "a2", "posts/en/e.md": "e2", "static/s.css": "s2"}
	for name, gone := range map[string][]string{"commit": nil, "tree": {"posts"}, "deeper tree": {"posts", "en"}} {
		for _, branch := range []string{"main", "other"} {
			t.Run(name+" on "+branch, func(t *testing.T) {
				_, url, dest, p := upstreamAndCheckout(t, before, 1)
				writeMarker(t, dest, "kept")
				repo, err := git.PlainOpen(dest)
				must(t, err)
				head, err := repo.Head()
				must(t, err)
				// Loose objects in the checkout itself, so that one can go.
				hash := commitTree(t, repo, "upstream", after)
				lost := plumbing.NewHash(strings.Repeat("2", 40))
				if gone == nil {
					hash = lost
				} else {
					commit, err := repo.CommitObject(hash)
					must(t, err)
					root, err := commit.Tree()
					must(t, err)
					entry, err := root.FindEntry(strings.Join(gone, "/"))
					must(t, err)
					lost = entry.Hash
					must(t, os.Remove(filepath.Join(dest, ".git", "objects", lost.String()[:2], lost.String()[2:])))
				}
				real := pullFetch
				t.Cleanup(func() { pullFetch = real })
				pullFetch = func(repo *git.Repository, _ context.Context, _ *git.FetchOptions) error {
					must(t, repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewRemoteReferenceName("origin", branch), hash)))
					return git.NoErrAlreadyUpToDate
				}
				for range 2 {
					_, err := p.CloneOrPull(context.Background(), url, branch, dest)
					if err == nil || !strings.Contains(err.Error(), "gitops: reset "+dest) {
						t.Fatalf("err = %v, want a reset error", err)
					}
				}
				if got := diskFiles(t, dest); !maps.Equal(got, before) {
					t.Errorf("files = %v, want %v", got, before)
				}
				defer func() { // and the next good fetch repairs it
					pullFetch = real
					if branch == "main" {
						pull(t, p, url, branch, dest)
					}
				}()
				assertMarker(t, dest, "kept")
				repo, err = git.PlainOpen(dest)
				must(t, err)
				if now, err := repo.Head(); err != nil || now.Hash() != head.Hash() {
					t.Errorf("HEAD = %v, %v, want %v", now, err, head)
				}
			})
		}
	}
}

// TestCloneOrPull_CloneOverFiles: a full clone keeps what the directory held.
func TestCloneOrPull_CloneOverFiles(t *testing.T) {
	_, url, _, _ := upstreamAndCheckout(t, tree{"posts/a.md": "a"}, 1)
	dest := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dest, "posts"), 0o750))
	writeTestFile(t, filepath.Join(dest, "posts", "gone.md"), "a removed post")
	p, _ := loggedPuller(t, 1)
	pull(t, p, url, "main", dest)
	if got, want := diskFiles(t, dest), (tree{"posts/a.md": "a"}); !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// resetTo runs the production reset on a checkout that has no upstream.
func resetTo(t testing.TB, p *Puller, repo *git.Repository, dir string, files tree) error {
	t.Helper()
	hash := commitTree(t, repo, "master", files)
	return p.resetCheckout(trace.SpanFromContext(context.Background()), repo, dir, "master", hash)
}

// TestResetCheckout_SparseFuzz compares the files on disk with the target tree
// after random commits, sparse_dirs, lost indexes and files deleted by hand.
func TestResetCheckout_SparseFuzz(t *testing.T) {
	sets := [][]string{nil, {"posts"}, {"posts/en"}, {"docs/en", "posts"}, {"posts", "docs"}, {"docs/posts"}}
	for seed := range int64(600) {
		r := rand.New(rand.NewSource(seed)) //nolint:gosec // G404: seeds must repeat
		dir := t.TempDir()
		repo := newRepo(t, dir, false)
		p, _ := loggedPuller(t, 1, sets[1+r.Intn(len(sets)-1)]...)
		for step := range 4 {
			if seed%2 == 1 && r.Intn(3) == 0 {
				p.SparseDirs = sets[r.Intn(len(sets))]
			}
			if r.Intn(4) == 0 {
				_ = os.Remove(filepath.Join(dir, ".git", "index"))
			}
			if names := slices.Sorted(maps.Keys(diskFiles(t, dir))); len(names) > 0 && r.Intn(3) == 0 {
				name := names[r.Intn(len(names))]
				must(t, os.Remove(filepath.Join(dir, name)))
				// and the directories that it leaves empty
				for d := filepath.Dir(name); d != "." && os.Remove(filepath.Join(dir, d)) == nil; d = filepath.Dir(d) {
				}
			}
			files := randomTree(r)
			if err := resetTo(t, p, repo, dir, files); err != nil {
				t.Fatalf("seed %d step %d dirs %v tree %v: %v", seed, step, p.SparseDirs, files, err)
			}
			want := within(files, p.SparseDirs)
			maps.DeleteFunc(want, func(_, content string) bool { return content == "submodule" })
			if got := diskFiles(t, dir); !maps.Equal(got, want) {
				t.Fatalf("seed %d step %d dirs %v tree %v: files = %v, want %v", seed, step, p.SparseDirs, files, got, want)
			}
		}
	}
}

// TestResetCheckout_SparseCleanup covers what the fuzz does not draw.
func TestResetCheckout_SparseCleanup(t *testing.T) {
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "keep.md"), "keep")
	dir := t.TempDir()
	repo := newRepo(t, dir, false)
	files := tree{
		"posts/published/p.md":     "p",
		"posts/published/link.md":  "->p.md",
		"posts/published/sub":      "submodule",
		"posts/published-old/o.md": "o",
		"posts/drafts/d.md":        "d",
		"other-sub":                "submodule",
	}
	want := tree{"posts/published/p.md": "p", "posts/published/link.md": "->p.md"}
	p, _ := loggedPuller(t, 1, "posts/published")
	check := func(step string) {
		t.Helper()
		must(t, resetTo(t, p, repo, dir, files))
		if got := diskFiles(t, dir); !maps.Equal(got, want) {
			t.Errorf("%s: files = %v, want %v", step, got, want)
		}
		if got := diskFiles(t, outside); !maps.Equal(got, tree{"keep.md": "keep"}) {
			t.Errorf("%s: a symlink was followed: %v", step, got)
		}
	}

	// Where a parent directory belongs.
	writeTestFile(t, filepath.Join(dir, "posts"), "a file")
	check("file named posts")
	must(t, os.RemoveAll(filepath.Join(dir, "posts")))
	must(t, os.Symlink(outside, filepath.Join(dir, "posts")))
	check("symlink named posts")
	must(t, os.RemoveAll(filepath.Join(dir, "posts")))
	must(t, os.MkdirAll(filepath.Join(dir, "excluded"), 0o750))
	must(t, os.Symlink("excluded", filepath.Join(dir, "posts")))
	check("symlink to an excluded directory")

	// Empty, because the reset itself deletes files that are not in the commit.
	must(t, os.MkdirAll(filepath.Join(dir, ".blogflow-old-1"), 0o750))
	writeTestFile(t, filepath.Join(dir, "posts", "published", "sub", "inside.md"), "i")
	// A .git below the top has no protection.
	must(t, os.MkdirAll(filepath.Join(dir, "posts", ".git"), 0o750))
	writeTestFile(t, filepath.Join(dir, "posts", ".git", "c"), "c")
	writeTestFile(t, filepath.Join(dir, "posts", "published", "untracked.md"), "u")
	must(t, os.MkdirAll(filepath.Join(dir, "posts", "drafts"), 0o750))
	writeTestFile(t, filepath.Join(dir, "posts", "drafts", "d.md"), "excluded file already on disk")
	must(t, os.Symlink(outside, filepath.Join(dir, "posts", "drafts", "out")))
	must(t, os.Symlink(outside, filepath.Join(dir, "posts", "published", "out")))
	check("leftovers")
	if _, err := os.Lstat(filepath.Join(dir, "posts", ".git")); err == nil {
		t.Error("posts/.git is still there")
	}
	if _, err := os.Stat(filepath.Join(dir, "posts", "published", "sub")); err != nil {
		t.Error("the submodule's directory is gone")
	}
	if _, err := os.Stat(filepath.Join(dir, ".blogflow-old-1")); err != nil {
		t.Error("the reserved directory is gone")
	}
	// The cleanup itself, on a link that the reset never saw.
	repo2, err := git.PlainOpen(dir)
	must(t, err)
	must(t, os.RemoveAll(filepath.Join(dir, "posts", "published")))
	must(t, os.Symlink(outside, filepath.Join(dir, "posts", "published")))
	// On a case-sensitive disk, .GIT is another entry than .git. It stays,
	// although go-git then refuses to reset.
	_, statErr := os.Stat(filepath.Join(dir, ".GIT"))
	caseSensitive := statErr != nil
	if caseSensitive {
		must(t, os.MkdirAll(filepath.Join(dir, ".GIT"), 0o750))
	}
	must(t, errors.Join(p.cleanCheckout(repo2, dir)))
	if got := diskFiles(t, outside); !maps.Equal(got, tree{"keep.md": "keep"}) {
		t.Errorf("the cleanup followed a symlink: %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".GIT")); caseSensitive && err != nil {
		t.Error("the top-level .GIT is gone")
	}
}

// TestCloneOrPull_SparseCloneHoldsOnlyTheSet: go-git matches by string prefix.
func TestCloneOrPull_SparseCloneHoldsOnlyTheSet(t *testing.T) {
	files := tree{"posts/a.md": "a", "posts-old/o.md": "o"}
	up, url, dest, p := upstreamAndCheckout(t, files, 1, "posts")
	if got, want := diskFiles(t, dest), (tree{"posts/a.md": "a"}); !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}

	// The reset writes no excluded directory, so there is nothing to remove.
	commitTree(t, up, "main", tree{"posts/a.md": "a2", "drafts/d.md": "d"})
	var removed []string
	real := vfs.removeAll
	t.Cleanup(func() { vfs.removeAll = real })
	vfs.removeAll = func(name string) error {
		if filepath.Base(name) != ".gitmodules" {
			removed = append(removed, name)
		}
		return real(name)
	}
	pull(t, p, url, "main", dest)
	if len(removed) != 0 {
		t.Errorf("removed after the reset: %v", removed)
	}
}

// #512: building the error of a cleanup in which many entries fail must not
// cost more than the named few: the message names at most the first five and
// carries the total.
func TestBoundedCleanupErrors_BoundedBuild(t *testing.T) {
	errs := make([]error, 20000)
	for i := range errs {
		errs[i] = fmt.Errorf("remove entry%05d: injected", i)
	}
	start := time.Now()
	err := boundedCleanupErrors(errs)
	msg := err.Error()
	build := time.Since(start)
	if build >= 100*time.Millisecond {
		t.Errorf("building the error for 20,000 failures took %v, want under 100 ms", build)
	}
	if len(msg) > 1024 {
		t.Errorf("the message is %d bytes, want a bounded message", len(msg))
	}
	for _, name := range []string{"entry00000", "entry00004"} {
		if !strings.Contains(msg, name) {
			t.Errorf("the message does not name %s: %s", name, msg)
		}
	}
	if strings.Contains(msg, "entry00005") {
		t.Errorf("the message names more than the first five: %s", msg)
	}
	if !strings.Contains(msg, "and 19995 more") {
		t.Errorf("the message does not carry the total: %s", msg)
	}
}

// #512: a full checkout in which the first cleanup's removal fails and the
// reset after it succeeds: the leftover is accepted, and the ERROR names the
// entry the cleanup could not remove. The commit's other file is updated.
func TestPull_LeftoverWhenRemovalFailsInFullCheckout(t *testing.T) {
	up, url, dest, _ := upstreamAndCheckout(t, tree{"posts/a.md": "a", "posts/x": "f"}, 1)
	p, logs := loggedPuller(t, 1)
	commitTree(t, up, "main", tree{
		"posts/a.md": "a2", "posts/x": "submodule",
		".gitmodules": "[submodule \"posts/x\"]\n\tpath = posts/x\n\turl = ../x\n",
	})
	// The removal fails on BlogFlow's seam only; go-git's own calls still
	// replace the entry, so the reset succeeds and the leftover is accepted.
	stick(t, "x")

	if !pull(t, p, url, "main", dest) {
		t.Fatal("the accepted leftover must still publish the update")
	}
	out := logs.String()
	if !strings.Contains(out, "cleanup_incomplete") {
		t.Errorf("the leftover must be reported at ERROR:\n%s", out)
	}
	if !strings.Contains(out, "posts/x") {
		t.Errorf("the error must name the entry the cleanup could not remove:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(dest, "posts", "a.md")) //nolint:gosec // G304: fixture path inside the test's own temp dir
	must(t, err)
	if got, want := string(data), "a2"; got != want {
		t.Errorf("posts/a.md = %q, want %q: the commit's file was not updated", got, want)
	}
}

// #512 on a real checkout with seven failed removals: the cleanup's error
// goes through the bounded helper and names the first five plus the total.
func TestCleanCheckout_BoundedMessageSevenFailures(t *testing.T) {
	files := tree{"README.md": "r"}
	for i := range 7 {
		files[fmt.Sprintf("x%d", i)] = "f"
	}
	_, _, dest, p := upstreamAndCheckout(t, files, 1)
	// The xN entries are out of the sparse set, so the cleanup removes them.
	p.SparseDirs = []string{"posts"}
	var names []string
	for i := range 7 {
		names = append(names, fmt.Sprintf("x%d", i))
	}
	stick(t, names...)

	repo, err := git.PlainOpen(dest)
	must(t, err)
	left, unread := p.cleanCheckout(repo, dest)
	if left == nil {
		t.Fatal("the seven stuck removals must be reported")
	}
	if unread != nil {
		t.Errorf("unexpected unread error: %v", unread)
	}
	msg := left.Error()
	for _, name := range []string{"x0", "x4", "and 2 more"} {
		if !strings.Contains(msg, name) {
			t.Errorf("the message does not carry %q: %s", name, msg)
		}
	}
	for _, name := range []string{"x5", "x6"} {
		if strings.Contains(msg, name) {
			t.Errorf("the message names %q beyond the first five: %s", name, msg)
		}
	}
}

// #512: a directory the cleanup cannot read is reported. The reset itself
// also fails on any unreadable directory (go-git's diff walk cannot list it),
// so the reporting is pinned here, at the cleanup: a dropped error of reading
// a directory fails this test.
func TestCleanCheckout_UnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory; the fixture needs a non-root process")
	}
	_, _, dest, p := upstreamAndCheckout(t, tree{"posts/a.md": "a", "README.md": "r"}, 1)
	repo, err := git.PlainOpen(dest)
	must(t, err)
	// Traversable but not readable: the cleanup's ReadDir fails.
	must(t, os.Chmod(filepath.Join(dest, "posts"), 0o111))                  //nolint:gosec // G302: the test makes the directory traversable-but-unreadable
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dest, "posts"), 0o750) }) //nolint:gosec // G302: the cleanup restores the directory's mode

	left, unread := p.cleanCheckout(repo, dest)
	if unread == nil {
		t.Fatal("the unreadable directory must be reported")
	}
	if left != nil {
		t.Errorf("nothing was removed, so no failed removal is expected: %v", left)
	}
}
