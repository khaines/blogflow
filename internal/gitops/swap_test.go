package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/khaines/blogflow/internal/overlayfs"
)

// overlayfsReservedPrefix is the overlay's reserved namespace: everything under
// it is refused and hidden, which is what keeps re-clone scaffolding unpublished.
const overlayfsReservedPrefix = overlayfs.ReservedPrefix

// swapFixture is a content dir holding an old checkout plus a complete staging
// clone of a newer one, ready to be swapped in. The two trees are deliberately
// not subsets of one another: each has a top-level name the other lacks, on both
// sides of a shared name.
type swapFixture struct {
	contentDir  string
	stagingName string
	stagingDir  string
	oldSig      map[string]string
	newSig      map[string]string
	// newRemote is the bare repo the staging clone was built from.
	newRemote string
}

// newBareRepoFromFiles creates a bare repo holding exactly the given files.
func newBareRepoFromFiles(t *testing.T, files map[string]string) string {
	t.Helper()

	srcDir := filepath.Join(t.TempDir(), "src")
	repo, err := git.PlainInit(srcDir, false)
	if err != nil {
		t.Fatalf("init source repo: %v", err)
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	for _, name := range names {
		writeTestFile(t, filepath.Join(srcDir, name), files[name])
		if _, addErr := wt.Add(name); addErr != nil {
			t.Fatalf("add %s: %v", name, addErr)
		}
	}
	if _, err := wt.Commit("initial commit", &git.CommitOptions{Author: testAuthor()}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	bareDir := filepath.Join(t.TempDir(), "bare")
	if _, err := git.PlainClone(bareDir, true, &git.CloneOptions{URL: srcDir}); err != nil {
		t.Fatalf("bare clone: %v", err)
	}

	return bareDir
}

// oldTreeFiles are the files of the previous checkout: an old-only file that
// sorts before every new name, an old-only dir that sorts after every new name,
// and two shared names whose contents differ between the trees.
func oldTreeFiles() map[string]string {
	return map[string]string{
		"README.md":         "# readme old\n",
		"posts/hello.md":    "# Hello old\n",
		"aaa-old-only.md":   "old only\n",
		"zzz-old-dir/k.txt": "old dir\n",
	}
}

// newTreeFiles are the files of the staged clone: a new-only file that sorts
// before the shared names, a new-only file and dir after them, and shared names
// with new contents.
func newTreeFiles() map[string]string {
	return map[string]string{
		"README.md":         "# readme new\n",
		"posts/hello.md":    "# Hello new\n",
		"bbb-new-only.md":   "new only\n",
		"zzz-new-file.md":   "new file\n",
		"zzz-new-dir/k.txt": "new dir\n",
	}
}

// buildSwapFixture builds the fixture in a fresh directory.
func buildSwapFixture(t *testing.T) *swapFixture {
	t.Helper()

	oldRemote := newBareRepoFromFiles(t, oldTreeFiles())
	newRemote := newBareRepoFromFiles(t, newTreeFiles())

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	contentDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), oldRemote, "master", contentDir); err != nil {
		t.Fatalf("clone old checkout: %v", err)
	}
	writeMarker(t, contentDir, "old\n")

	stagingName := recloneStagingPrefix + "fixture"
	stagingDir := filepath.Join(contentDir, stagingName)
	if err := p.clone(context.Background(), newRemote, "master", stagingDir); err != nil {
		t.Fatalf("stage the new clone: %v", err)
	}
	writeMarker(t, stagingDir, "new\n")

	return &swapFixture{
		contentDir:  contentDir,
		stagingName: stagingName,
		stagingDir:  stagingDir,
		oldSig:      servedSignature(t, contentDir),
		newSig:      servedSignature(t, stagingDir),
		newRemote:   newRemote,
	}
}

// copyState copies the fixture into a working directory.
func (f *swapFixture) copyState(t *testing.T) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	copyTree(t, f.contentDir, work)

	return work
}

// withRenameHook installs a wrapper around the seam's rename and returns a
// function that restores it. Tests using it must not run in parallel (it is
// package state).
func withRenameHook(t *testing.T, hook func(orig func(oldpath, newpath string) error, oldpath, newpath string) error) func() {
	t.Helper()
	orig := vfs.rename
	vfs.rename = func(oldpath, newpath string) error { return hook(orig, oldpath, newpath) }
	restore := func() { vfs.rename = orig }
	t.Cleanup(restore)

	return restore
}

// topLevelNames lists the served top-level names in destPath.
func topLevelNames(t *testing.T, destPath string) []string {
	t.Helper()

	entries, err := os.ReadDir(destPath)
	if err != nil {
		t.Fatalf("read %s: %v", destPath, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	return names
}

// assertNoScaffolding fails if any reserved-namespace entry is left in destPath,
// or if a swap record survives in the live .git.
func assertNoScaffolding(t *testing.T, destPath string) {
	t.Helper()

	for _, name := range topLevelNames(t, destPath) {
		if hasReservedPrefix(name) {
			t.Errorf("scaffolding %q left behind in %s", name, destPath)
		}
	}
	if _, err := os.Lstat(filepath.Join(destPath, ".git", swapRecordName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("swap record left behind in %s/.git (err=%v)", destPath, err)
	}
}

// writeRecordFile writes a record straight into a .git directory, valid or not.
func writeRecordFile(t *testing.T, gitDir string, data []byte) {
	t.Helper()

	if err := os.MkdirAll(gitDir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", gitDir, err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, swapRecordName), data, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}
}

// makeStagingDir creates a staging-shaped dir (a real .git inside) so a test can
// seed crash states with a predictable name.
func makeStagingDir(t *testing.T, destPath, name string) string {
	t.Helper()

	full := filepath.Join(destPath, name)
	if err := os.MkdirAll(filepath.Join(full, ".git"), 0o750); err != nil {
		t.Fatalf("mkdir staging .git: %v", err)
	}

	return full
}

// At every real rename of a swap at most one served top-level name is missing
// from the content dir: names are parked and re-installed in turn, not parked
// wholesale.
func TestSwapCheckoutKeepsAllButOneNameServed(t *testing.T) {
	f := buildSwapFixture(t)
	work := f.copyState(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	// Names the two trees share are the ones the swap must keep reachable: an
	// old-only name is deliberately removed, and a new-only name does not exist
	// until its turn comes.
	stagedNames := map[string]bool{}
	for _, name := range topLevelNames(t, filepath.Join(work, f.stagingName)) {
		stagedNames[name] = true
	}
	served := map[string]bool{}
	for _, name := range topLevelNames(t, work) {
		if stagedNames[name] {
			served[name] = true
		}
	}

	samples := 0
	restore := withRenameHook(t, func(orig func(string, string) error, oldpath, newpath string) error {
		if err := orig(oldpath, newpath); err != nil {
			return err
		}
		entries, readErr := os.ReadDir(work)
		if readErr != nil {
			t.Fatalf("read %s: %v", work, readErr)
		}
		live := map[string]bool{}
		for _, e := range entries {
			live[e.Name()] = true
		}
		missing := 0
		for name := range served {
			if !live[name] {
				missing++
			}
		}
		samples++
		if missing > 1 {
			t.Errorf("after rename %q -> %q, %d served names are missing from %s (want at most 1)",
				filepath.Base(oldpath), filepath.Base(newpath), missing, work)
		}

		return nil
	})
	defer restore()

	if err := p.swapCheckout(work, filepath.Join(work, f.stagingName)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if samples == 0 {
		t.Fatal("the rename hook was never called: the swap performed no renames")
	}
	if sig := servedSignature(t, work); !equalSignatures(sig, f.newSig) {
		t.Fatalf("after the swap the served tree is %s, want %s", describeSignature(sig), describeSignature(f.newSig))
	}
	assertNoScaffolding(t, work)
}

// T-b: a crash before the record was written (staging .git with no record plus
// an empty holding dir) leaves nothing to recover: both are removed and the
// checkout is untouched.
func TestCloneOrPull_ReclaimsStagingWithNoRecordAndEmptyHold(t *testing.T) {
	repo := newBareRepoWithDirs(t)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")

	staging := makeStagingDir(t, destDir, recloneStagingPrefix+"norecord")
	emptyHold := filepath.Join(destDir, recloneHoldPrefix+"empty")
	if err := os.MkdirAll(emptyHold, 0o750); err != nil {
		t.Fatalf("mkdir empty hold: %v", err)
	}

	changed, err := p.CloneOrPull(context.Background(), repo, "master", destDir)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if changed {
		t.Fatal("expected changed=false, the checkout is up to date")
	}
	for _, dir := range []string{staging, emptyHold} {
		if _, statErr := os.Lstat(dir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("expected %s to be reclaimed: %v", dir, statErr)
		}
	}
	assertMarker(t, destDir, "kept\n")
}

// T-c: a crash after the commit but before cleanup is finished by the next sync:
// the named dirs and the record are removed and the new tree is kept. The
// in-process success path leaves no record behind either.
func TestCloneOrPull_CompletesCommittedSwapCleanup(t *testing.T) {
	newRemoteFiles := newTreeFiles()
	repo := newBareRepoFromFiles(t, newRemoteFiles)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "new\n")

	holdName := recloneHoldPrefix + "committed"
	stagingName := recloneStagingPrefix + "committed"
	writeTestFile(t, filepath.Join(destDir, holdName, "posts", "old-only.md"), "old\n")
	writeTestFile(t, filepath.Join(destDir, holdName, ".git", "blogflow-marker"), "old\n")
	if err := os.MkdirAll(filepath.Join(destDir, stagingName), 0o750); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	writeRecordFile(t, filepath.Join(destDir, ".git"), encodeSwapRecord(swapRecord{
		hold:    holdName,
		staging: stagingName,
		newOnly: []string{"zzz-new-file.md"},
	}))

	before := servedSignature(t, destDir)
	changed, err := p.CloneOrPull(context.Background(), repo, "master", destDir)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if changed {
		t.Fatal("expected changed=false, the checkout is up to date")
	}
	for _, name := range []string{holdName, stagingName} {
		if _, statErr := os.Lstat(filepath.Join(destDir, name)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("expected %s to be reclaimed: %v", name, statErr)
		}
	}
	assertNoScaffolding(t, destDir)
	if after := servedSignature(t, destDir); !equalSignatures(before, after) {
		t.Fatalf("committed cleanup changed the served tree: %s -> %s",
			describeSignature(before), describeSignature(after))
	}

	// The success path leaves no record: run a real swap and look immediately.
	dropRemoteConfig(t, destDir)
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("re-clone: %v", err)
	}
	assertNoScaffolding(t, destDir)
}

// T-d: a content repo that commits reserved-namespace dirs (one holding a fake
// record file) keeps syncing: a normal pull, a takedown commit and a re-clone
// all land, the dirs are left exactly as they are, the overlay hides them, and
// the engine warns once.
func TestCloneOrPull_ForeignReservedDirsAreLeftAlone(t *testing.T) {
	files := map[string]string{
		"posts/hello.md":                         "# Hello\n",
		"README.md":                              "# readme\n",
		recloneHoldPrefix + "aaa/fake-record":    "not our record\n",
		recloneHoldPrefix + "bbb/some-file.txt":  "committed content\n",
		recloneStagingPrefix + "ccc/tracked.txt": "committed content\n",
	}
	repo := newBareRepoFromFiles(t, files)

	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// This simulates leftover state next to a committed reserved dir: the engine
	// must not touch it.
	untracked := filepath.Join(destDir, recloneHoldPrefix+"aaa", "untracked.txt")
	writeTestFile(t, untracked, "untracked\n")

	assertReservedIntact := func(stage string) {
		t.Helper()
		for name, want := range map[string]string{
			recloneHoldPrefix + "aaa/fake-record":    "not our record\n",
			recloneHoldPrefix + "bbb/some-file.txt":  "committed content\n",
			recloneStagingPrefix + "ccc/tracked.txt": "committed content\n",
		} {
			data, readErr := os.ReadFile(filepath.Join(destDir, name)) //nolint:gosec // test reads its own temp dir
			if readErr != nil {
				t.Fatalf("%s: %s is gone: %v", stage, name, readErr)
			}
			if string(data) != want {
				t.Fatalf("%s: %s = %q, want %q", stage, name, data, want)
			}
		}
	}

	// A re-clone runs the swap, which must not park or install them: the live
	// reserved dirs keep their untracked content too.
	dropRemoteConfig(t, destDir)
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("re-clone: %v", err)
	}
	assertReservedIntact("after re-clone")
	if data, readErr := os.ReadFile(untracked); readErr != nil || string(data) != "untracked\n" { //nolint:gosec // G304: test reads its own temp dir
		t.Fatalf("after re-clone: the swap must leave a committed reserved dir untouched: %q, %v", data, readErr)
	}

	// A normal pull lands.
	addCommitToBareRepo(t, repo, "new.md", "new content\n")
	changed, err := p.CloneOrPull(context.Background(), repo, "master", destDir)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true")
	}
	assertReservedIntact("after pull")

	// A takedown commit lands.
	deleteInBareRepo(t, repo, "posts/hello.md")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("takedown pull: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, "posts", "hello.md")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected the takedown commit to land: %v", statErr)
	}
	assertReservedIntact("after takedown")

	// The overlay hides them from anything the site serves.
	ofs, err := overlayfs.NewFromPaths("", destDir, "", nil)
	if err != nil {
		t.Fatalf("overlayfs.NewFromPaths: %v", err)
	}
	entries, err := ofs.ReadDir(".")
	if err != nil {
		t.Fatalf("overlay ReadDir(.): %v", err)
	}
	for _, e := range entries {
		if hasReservedPrefix(e.Name()) {
			t.Errorf("overlay advertised %q", e.Name())
		}
	}
	if _, err := ofs.ReadFile(recloneHoldPrefix + "bbb/some-file.txt"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("overlay ReadFile of a reserved path = %v, want fs.ErrPermission", err)
	}

	if n := strings.Count(logs.String(), "this engine did not create"); n != 1 {
		t.Fatalf("expected exactly one warning naming the reserved paths the engine did not create, got %d:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "content repo commits reserved paths") {
		t.Fatalf("the warning must not claim the content repo committed the paths:\n%s", logs.String())
	}
}

// R3-F02: the committed route tolerates named directories that are already gone.
// Cleanup can be resumed after a crash partway through it, so a missing dir must
// not wedge sync.
func TestCloneOrPull_CommittedRecordToleratesMissingDirs(t *testing.T) {
	tests := []struct {
		name          string
		holdExists    bool
		stagingExists bool
	}{
		{"hold missing", false, true},
		{"staging missing", true, false},
		{"both missing", false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"posts/hello.md": "# Hello\n", "README.md": "# readme\n"}
			repo := newBareRepoFromFiles(t, files)
			p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("new puller: %v", err)
			}
			destDir := filepath.Join(t.TempDir(), "content")
			if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
				t.Fatalf("initial clone: %v", err)
			}
			writeMarker(t, destDir, "new\n")

			holdName := recloneHoldPrefix + "committed"
			stagingName := recloneStagingPrefix + "committed"
			if tt.holdExists {
				writeTestFile(t, filepath.Join(destDir, holdName, "old-only.md"), "old\n")
			}
			if tt.stagingExists {
				if err := os.MkdirAll(filepath.Join(destDir, stagingName), 0o750); err != nil {
					t.Fatalf("mkdir staging: %v", err)
				}
			}
			writeRecordFile(t, filepath.Join(destDir, ".git"), encodeSwapRecord(swapRecord{
				hold:    holdName,
				staging: stagingName,
			}))

			before := servedSignature(t, destDir)
			changed, err := p.CloneOrPull(context.Background(), repo, "master", destDir)
			if err != nil {
				t.Fatalf("a missing named dir must be tolerated, got: %v", err)
			}
			if changed {
				t.Fatal("expected changed=false, the checkout is up to date")
			}
			if _, statErr := os.Lstat(filepath.Join(destDir, ".git", swapRecordName)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected the record to be removed: %v", statErr)
			}
			if sig := servedSignature(t, destDir); !equalSignatures(sig, before) {
				t.Fatalf("cleanup changed the served tree: %s -> %s", describeSignature(before), describeSignature(sig))
			}
			assertNoScaffolding(t, destDir)
		})
	}
}

// R3-F04: a committed reserved-path entry stays in the staging dir (the swap skips
// it), so the success path must remove that dir with RemoveAll. A single unlink
// fails "directory not empty" and leaves one unreclaimable dir per re-clone.
func TestCloneOrPull_SuccessRemovesStagingHoldingCommittedReservedEntry(t *testing.T) {
	files := map[string]string{
		"posts/hello.md":                       "# Hello\n",
		"README.md":                            "# readme\n",
		recloneStagingPrefix + "x/keep.txt":    "committed\n",
		recloneHoldPrefix + "y/keep-other.txt": "committed\n",
	}
	repo := newBareRepoFromFiles(t, files)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Force a re-clone, twice: a leaked staging dir would accumulate.
	for attempt := 1; attempt <= 2; attempt++ {
		dropRemoteConfig(t, destDir)
		if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
			t.Fatalf("attempt %d: re-clone: %v", attempt, err)
		}
		entries, readErr := os.ReadDir(destDir)
		if readErr != nil {
			t.Fatalf("read %s: %v", destDir, readErr)
		}
		for _, entry := range entries {
			name := entry.Name()
			if !hasReservedPrefix(name) {
				continue
			}
			if name != recloneStagingPrefix+"x" && name != recloneHoldPrefix+"y" {
				t.Fatalf("attempt %d: re-clone left engine scaffolding %q behind", attempt, name)
			}
		}
		if _, statErr := os.Lstat(filepath.Join(destDir, ".git", swapRecordName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("attempt %d: record left behind: %v", attempt, statErr)
		}
	}
}

// R3-F05: a park failure undoes the entries already installed before it puts the
// parked ones back; otherwise the restore fails "file exists" and a mixed tree is
// served for a sync interval.
func TestSwapCheckoutParkFailureUndoesInstalledEntries(t *testing.T) {
	f := buildSwapFixture(t)
	work := f.copyState(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	// .git is parked last, so by then every new-only name has been installed.
	restore := withRenameHook(t, func(orig func(string, string) error, oldpath, newpath string) error {
		if filepath.Base(oldpath) == ".git" && filepath.Dir(oldpath) == work {
			return errors.New("injected park failure")
		}

		return orig(oldpath, newpath)
	})
	defer restore()

	err = p.swapCheckout(work, filepath.Join(work, f.stagingName))
	if err == nil {
		t.Fatal("expected the injected park failure to be reported")
	}
	if !strings.Contains(err.Error(), "park existing entry \".git\"") {
		t.Fatalf("error does not name the failed park: %v", err)
	}
	if strings.Contains(err.Error(), "file exists") {
		t.Fatalf("the rollback collided with an installed entry: %v", err)
	}
	if sig := servedSignature(t, work); !equalSignatures(sig, f.oldSig) {
		t.Fatalf("after the failed park the served tree is %s, want the previous checkout %s",
			describeSignature(sig), describeSignature(f.oldSig))
	}
	assertNoScaffolding(t, work)
}

// R3-F07: the writer and the reader share one validator, and the writer rejects an
// invalid record before the first rename instead of leaving a record the reader
// would refuse forever.
func TestWriteSwapRecordValidatesBeforeWriting(t *testing.T) {
	stagingDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stagingDir, ".git"), 0o750); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}

	invalid := []swapRecord{
		{hold: "posts", staging: recloneStagingPrefix + "s"},                                           // hold outside the namespace
		{hold: recloneHoldPrefix + "h", staging: recloneStagingPrefix + "s", newOnly: []string{"a/b"}}, // nested name
		{hold: recloneHoldPrefix + "h", staging: recloneStagingPrefix + "s", newOnly: []string{".."}},  // traversal
	}
	for _, rec := range invalid {
		if err := writeSwapRecord(stagingDir, rec); err == nil {
			t.Fatalf("expected %+v to be rejected before writing", rec)
		}
		if _, statErr := os.Lstat(filepath.Join(stagingDir, ".git", swapRecordName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("an invalid record must not be written: %v", statErr)
		}
	}

	// A name with a backslash is legal on Linux and macOS: it must round-trip.
	if err := writeSwapRecord(stagingDir, swapRecord{
		hold:    recloneHoldPrefix + "h",
		staging: recloneStagingPrefix + "s",
		newOnly: []string{"a\\b"},
	}); err != nil {
		t.Fatalf("a backslash name must be accepted: %v", err)
	}
}

// Security (R3-F07): a backslash name is one element on Linux and macOS, so
// recovery removes exactly it and nothing else.
func TestRestoreParkedCheckoutBackslashName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash is a separator on windows")
	}

	destDir := t.TempDir()
	holdDir := filepath.Join(destDir, recloneHoldPrefix+"h")
	if err := os.MkdirAll(holdDir, 0o750); err != nil {
		t.Fatalf("mkdir hold: %v", err)
	}
	writeTestFile(t, filepath.Join(destDir, `a\b`), "installed new\n")
	writeTestFile(t, filepath.Join(destDir, "a"), "old sibling\n")

	if err := restoreParkedCheckout(destDir, holdDir, []string{`a\b`}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(destDir, `a\b`)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the new-only backslash name to be removed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(destDir, "a")); err != nil || string(data) != "old sibling\n" { //nolint:gosec // G304: test reads its own temp dir
		t.Fatalf("the sibling must survive: %q, %v", data, err)
	}
}

// Security (R3-F07): "..\\x" is one literal element on Linux, so removing it never
// reaches outside the content dir.
func TestRestoreParkedCheckoutBackslashTraversalStaysInside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash is a separator on windows")
	}

	parent := t.TempDir()
	destDir := filepath.Join(parent, "content")
	holdDir := filepath.Join(destDir, recloneHoldPrefix+"h")
	if err := os.MkdirAll(holdDir, 0o750); err != nil {
		t.Fatalf("mkdir hold: %v", err)
	}
	sentinel := filepath.Join(parent, "x")
	writeTestFile(t, sentinel, "outside\n")
	writeTestFile(t, filepath.Join(destDir, `..\x`), "inside only\n")

	if err := restoreParkedCheckout(destDir, holdDir, []string{`..\x`}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(destDir, `..\x`)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the literal name to be removed: %v", err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "outside\n" { //nolint:gosec // G304: test reads its own temp dir
		t.Fatalf("a backslash name must never remove anything outside the content dir: %q, %v", data, err)
	}
}

// T-e: an invalid record is a loud stop: nothing is touched and no clone starts.
func TestCloneOrPull_InvalidSwapRecordRefuses(t *testing.T) {
	// valid is a well-formed record used as the base for the broken variants.
	valid := swapRecord{hold: recloneHoldPrefix + "h", staging: recloneStagingPrefix + "s"}
	validBytes := encodeSwapRecord(valid)

	tests := []struct {
		name string
		data []byte
	}{
		{"bad magic", append([]byte("not-a-record\n"), validBytes[len(swapRecordMagic)+1:]...)},
		{"no sentinel", []byte(swapRecordMagic + "\n" + valid.hold + "\x00" + valid.staging + "\x00")},
		{"truncated", validBytes[:len(validBytes)-2]},
		{"parent traversal", encodeSwapRecord(swapRecord{hold: valid.hold, staging: valid.staging, newOnly: []string{"../x"}})},
		{"git entry", encodeSwapRecord(swapRecord{hold: valid.hold, staging: valid.staging, newOnly: []string{".git"}})},
		{"reserved name", encodeSwapRecord(swapRecord{hold: valid.hold, staging: valid.staging, newOnly: []string{".BLOGFLOW-old-y"}})},
		{"nested name", encodeSwapRecord(swapRecord{hold: valid.hold, staging: valid.staging, newOnly: []string{"a/b"}})},
		{"hold outside namespace", encodeSwapRecord(swapRecord{hold: "posts", staging: valid.staging})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newBareRepoWithDirs(t)
			p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("new puller: %v", err)
			}
			destDir := filepath.Join(t.TempDir(), "content")
			if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
				t.Fatalf("initial clone: %v", err)
			}
			writeMarker(t, destDir, "kept\n")

			staging := makeStagingDir(t, destDir, recloneStagingPrefix+"broken")
			writeRecordFile(t, filepath.Join(destDir, ".git"), tt.data)

			_, err = p.CloneOrPull(context.Background(), repo, "master", destDir)
			if err == nil {
				t.Fatal("expected the invalid record to be refused")
			}
			if !strings.Contains(err.Error(), "invalid swap record") {
				t.Fatalf("expected an invalid-record error, got: %v", err)
			}
			if _, statErr := os.Lstat(staging); statErr != nil {
				t.Fatalf("an invalid record must not touch the scaffolding: %v", statErr)
			}
			if _, statErr := os.Lstat(filepath.Join(destDir, ".git", swapRecordName)); statErr != nil {
				t.Fatalf("an invalid record must be left in place: %v", statErr)
			}
			assertMarker(t, destDir, "kept\n")
		})
	}
}

// T-f: more than one record is a loud stop: nothing is touched, no clone starts.
func TestCloneOrPull_MultipleSwapRecordsRefuse(t *testing.T) {
	repo := newBareRepoWithDirs(t)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")

	stagingA := makeStagingDir(t, destDir, recloneStagingPrefix+"a")
	stagingB := makeStagingDir(t, destDir, recloneStagingPrefix+"b")
	writeRecordFile(t, filepath.Join(stagingA, ".git"), encodeSwapRecord(swapRecord{
		hold: recloneHoldPrefix + "a", staging: recloneStagingPrefix + "a",
	}))
	writeRecordFile(t, filepath.Join(stagingB, ".git"), encodeSwapRecord(swapRecord{
		hold: recloneHoldPrefix + "b", staging: recloneStagingPrefix + "b",
	}))

	_, err = p.CloneOrPull(context.Background(), repo, "master", destDir)
	if err == nil {
		t.Fatal("expected two records to be refused")
	}
	if !strings.Contains(err.Error(), "swap records") || !strings.Contains(err.Error(), recloneStagingPrefix+"a") || !strings.Contains(err.Error(), recloneStagingPrefix+"b") {
		t.Fatalf("error should name both records, got: %v", err)
	}
	for _, dir := range []string{stagingA, stagingB} {
		if _, statErr := os.Lstat(dir); statErr != nil {
			t.Fatalf("a refusal must not touch %s: %v", dir, statErr)
		}
	}
	assertMarker(t, destDir, "kept\n")
}

// T-g: a swap the process did not finish is rolled back on the next call, and
// the pull that follows removes content deleted upstream.
func TestCloneOrPull_RollsBackInterruptedSwapThenPulls(t *testing.T) {
	repo := newBareRepoWithDirs(t)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "old\n")

	// Seed the state of a process killed mid-swap: every live entry parked, the
	// complete new clone still in the staging dir with its record.
	holdName := recloneHoldPrefix + "interrupted"
	stagingName := recloneStagingPrefix + "interrupted"
	hold := filepath.Join(destDir, holdName)
	if err := os.MkdirAll(hold, 0o750); err != nil {
		t.Fatalf("mkdir hold: %v", err)
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	for _, e := range entries {
		if isScaffoldingName(e.Name()) {
			continue
		}
		if mvErr := os.Rename(filepath.Join(destDir, e.Name()), filepath.Join(hold, e.Name())); mvErr != nil {
			t.Fatalf("park %s: %v", e.Name(), mvErr)
		}
	}
	staging := filepath.Join(destDir, stagingName)
	if err := p.clone(context.Background(), repo, "master", staging); err != nil {
		t.Fatalf("stage clone: %v", err)
	}
	writeRecordFile(t, filepath.Join(staging, ".git"), encodeSwapRecord(swapRecord{
		hold:    holdName,
		staging: stagingName,
		newOnly: []string{"extra-new.md"},
	}))
	writeTestFile(t, filepath.Join(destDir, "extra-new.md"), "newly installed\n")
	writeMarker(t, staging, "new\n")

	// A file the restored checkout still contains is deleted upstream.
	deleteInBareRepo(t, repo, "posts/hello.md")

	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("rollback + pull: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, "posts", "hello.md")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected the deleted-upstream file to be gone after the pull: %v", statErr)
	}
	assertCheckoutServes(t, destDir, map[string]string{"README.md": "# root readme\n"})
	if _, statErr := os.Stat(filepath.Join(destDir, "extra-new.md")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected the new-only name of an uncommitted swap to be removed: %v", statErr)
	}
}

// A swap that fails while installing must restore the previous checkout and
// leave no scaffolding behind; the install-phase rollback is a real path.
func TestSwapCheckoutInstallFailureRollsBack(t *testing.T) {
	f := buildSwapFixture(t)
	work := f.copyState(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	restore := withRenameHook(t, func(orig func(string, string) error, oldpath, newpath string) error {
		if strings.HasPrefix(oldpath, filepath.Join(work, f.stagingName)+string(filepath.Separator)) &&
			filepath.Base(oldpath) == "posts" {
			return errors.New("injected install failure")
		}

		return orig(oldpath, newpath)
	})
	defer restore()

	err = p.swapCheckout(work, filepath.Join(work, f.stagingName))
	if err == nil {
		t.Fatal("expected the injected install failure to be reported")
	}
	if !strings.Contains(err.Error(), "install new entry") {
		t.Fatalf("error does not name the failed install: %v", err)
	}

	if sig := servedSignature(t, work); !equalSignatures(sig, f.oldSig) {
		t.Fatalf("after the failed install the served tree is %s, want the previous checkout %s",
			describeSignature(sig), describeSignature(f.oldSig))
	}
	assertNoScaffolding(t, work)
}

// When the rollback itself fails the holding dir and its record are kept, named
// in the error and logged, and the next sync finishes the restore.
func TestSwapCheckoutRollbackFailureKeepsHoldingDir(t *testing.T) {
	f := buildSwapFixture(t)
	work := f.copyState(t)

	var logs strings.Builder
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	failRestores := true
	restore := withRenameHook(t, func(orig func(string, string) error, oldpath, newpath string) error {
		if strings.HasPrefix(oldpath, filepath.Join(work, f.stagingName)+string(filepath.Separator)) &&
			filepath.Base(oldpath) == "posts" {
			return errors.New("injected install failure")
		}
		if failRestores && strings.Contains(filepath.Base(filepath.Dir(oldpath)), recloneHoldPrefix) {
			return errors.New("injected restore failure")
		}

		return orig(oldpath, newpath)
	})
	defer restore()

	err = p.swapCheckout(work, filepath.Join(work, f.stagingName))
	if err == nil {
		t.Fatal("expected the failed rollback to be reported")
	}

	holdDir := ""
	for _, name := range topLevelNames(t, work) {
		if strings.HasPrefix(name, recloneHoldPrefix) {
			holdDir = filepath.Join(work, name)
		}
	}
	if holdDir == "" {
		t.Fatal("expected the holding dir to be retained after a failed rollback")
	}
	if !strings.Contains(err.Error(), holdDir) {
		t.Errorf("error does not name the holding dir %s: %v", holdDir, err)
	}
	if !strings.Contains(logs.String(), holdDir) {
		t.Errorf("expected the retained holding dir to be logged, got: %s", logs.String())
	}

	// The record survives inside the retained staging dir, so the next sync can
	// finish the restore.
	rec, ok, recErr := readSwapRecord(filepath.Join(work, f.stagingName, ".git"))
	if recErr != nil || !ok {
		t.Fatalf("expected the swap record to be kept with the retained checkout: ok=%v err=%v", ok, recErr)
	}
	if rec.hold != filepath.Base(holdDir) {
		t.Fatalf("record hold = %q, want %q", rec.hold, filepath.Base(holdDir))
	}

	// With the injected failure gone, recovery finishes.
	failRestores = false
	downRemote := filepath.Join(t.TempDir(), "gone")
	if _, err := p.CloneOrPull(context.Background(), downRemote, "master", work); err == nil {
		t.Fatal("expected the unreachable remote to be reported after the restore")
	}
	if sig := servedSignature(t, work); !equalSignatures(sig, f.oldSig) {
		t.Fatalf("after recovery the served tree is %s, want the previous checkout %s",
			describeSignature(sig), describeSignature(f.oldSig))
	}
	assertNoScaffolding(t, work)
}

// A failed restore during the sweep is loud, keeps the holding dir and its
// record, and starts no clone.
func TestCloneOrPull_RestoreFailureIsLoudAndKeepsHoldingDir(t *testing.T) {
	repo := newBareRepoWithDirs(t)
	var logs strings.Builder
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "old\n")

	holdName := recloneHoldPrefix + "interrupted"
	stagingName := recloneStagingPrefix + "interrupted"
	hold := filepath.Join(destDir, holdName)
	if err := os.MkdirAll(hold, 0o750); err != nil {
		t.Fatalf("mkdir hold: %v", err)
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	for _, e := range entries {
		if isScaffoldingName(e.Name()) {
			continue
		}
		if mvErr := os.Rename(filepath.Join(destDir, e.Name()), filepath.Join(hold, e.Name())); mvErr != nil {
			t.Fatalf("park %s: %v", e.Name(), mvErr)
		}
	}
	staging := filepath.Join(destDir, stagingName)
	if err := p.clone(context.Background(), repo, "master", staging); err != nil {
		t.Fatalf("stage clone: %v", err)
	}
	writeRecordFile(t, filepath.Join(staging, ".git"), encodeSwapRecord(swapRecord{hold: holdName, staging: stagingName}))

	restore := withRenameHook(t, func(orig func(string, string) error, oldpath, newpath string) error {
		if strings.Contains(filepath.Base(filepath.Dir(oldpath)), recloneHoldPrefix) {
			return errors.New("injected restore failure")
		}

		return orig(oldpath, newpath)
	})
	defer restore()

	_, err = p.CloneOrPull(context.Background(), repo, "master", destDir)
	if err == nil {
		t.Fatal("expected the failed restore to be reported")
	}
	if !strings.Contains(err.Error(), hold) {
		t.Errorf("error does not name the holding dir %s: %v", hold, err)
	}
	if _, statErr := os.Stat(hold); statErr != nil {
		t.Fatalf("expected the holding dir to be retained: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, ".git")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("no clone may be attempted while the parked checkout is unrestored: %v", statErr)
	}
	if !strings.Contains(logs.String(), hold) {
		t.Errorf("expected the retained holding dir to be logged, got: %s", logs.String())
	}
}

// A foreign reserved entry (a symlink) is never followed and never removed.
func TestCloneOrPull_ForeignScaffoldingSymlinkNotTouched(t *testing.T) {
	repo := newBareRepoWithDirs(t)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")

	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, ".git", "config"), "outside\n")
	link := filepath.Join(destDir, recloneHoldPrefix+"link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if _, statErr := os.Lstat(link); statErr != nil {
		t.Fatalf("a foreign reserved symlink must be left alone: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(outside, ".git", "config")); statErr != nil {
		t.Fatalf("the symlink target must not be touched: %v", statErr)
	}
	assertMarker(t, destDir, "kept\n")
}

// T-h: the record round-trips names that are not valid UTF-8, at unit level with
// byte strings. JSON would replace them, which is why the format is NUL fields.
func TestSwapRecordRoundTripsNonUTF8Names(t *testing.T) {
	weird := string([]byte{0xff, 0xfe, 'x', 0x80})
	rec := swapRecord{
		hold:    recloneHoldPrefix + "h",
		staging: recloneStagingPrefix + "s",
		newOnly: []string{weird, "plain.md", "sp ace.md", "new\nline.md"},
	}

	got, err := decodeSwapRecord(encodeSwapRecord(rec))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.hold != rec.hold || got.staging != rec.staging || len(got.newOnly) != len(rec.newOnly) {
		t.Fatalf("round-trip = %+v, want %+v", got, rec)
	}
	for i := range rec.newOnly {
		if got.newOnly[i] != rec.newOnly[i] {
			t.Fatalf("name %d = %q, want %q", i, got.newOnly[i], rec.newOnly[i])
		}
	}
	if err := validateSwapRecord(got); err != nil {
		t.Fatalf("a non-UTF-8 checkout name must still validate: %v", err)
	}
}

// T-h integration variant, Linux only: APFS rejects these names, so the crash
// recovery of a swap that installs one is exercised on Linux CI.
func TestSwapCheckoutNonUTF8NameLinuxOnly(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the filesystem rejects non-UTF-8 names on " + runtime.GOOS)
	}

	f := buildSwapFixture(t)
	work := f.copyState(t)
	weird := string([]byte{0xff, 0xfe, 'x'})
	writeTestFile(t, filepath.Join(work, f.stagingName, weird), "weird\n")
	f.newSig = servedSignature(t, filepath.Join(work, f.stagingName))

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	if err := p.swapCheckout(work, filepath.Join(work, f.stagingName)); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if sig := servedSignature(t, work); !equalSignatures(sig, f.newSig) {
		t.Fatalf("after the swap the served tree is %s, want %s", describeSignature(sig), describeSignature(f.newSig))
	}
	assertNoScaffolding(t, work)
}

// The scaffolding prefixes must stay inside the namespace overlayfs refuses to
// serve, or the "never published" guarantee is only a comment.
func TestReclonePrefixesAreReserved(t *testing.T) {
	if reservedNamespacePrefix != overlayfsReservedPrefix {
		t.Fatalf("gitops reserved prefix %q != overlayfs %q", reservedNamespacePrefix, overlayfsReservedPrefix)
	}
	for _, prefix := range []string{recloneStagingPrefix, recloneHoldPrefix} {
		if !strings.HasPrefix(prefix, overlayfsReservedPrefix) {
			t.Errorf("scaffolding prefix %q is outside the overlay's reserved namespace %q", prefix, overlayfsReservedPrefix)
		}
	}
}

// The record lives inside a .git directory, which a content repo cannot commit
// and the overlay never serves.
func TestSwapRecordPathIsUnwritableByContent(t *testing.T) {
	if !strings.HasPrefix(swapRecordName, "blogflow") || strings.ContainsAny(swapRecordName, `/\`) {
		t.Fatalf("swapRecordName %q must be a single plain element", swapRecordName)
	}
	if _, err := fmt.Sscanf(swapRecordMagic, "%s", new(string)); err != nil {
		t.Fatalf("magic line %q is malformed: %v", swapRecordMagic, err)
	}
}

// R4-F01: the sweep keeps the swap record when a removal inside it fails, so the
// next sync retries instead of leaking the previous checkout as a foreign dir.
//
// (a) committed route with a non-empty holding dir; (b) restore route, where the
// leftover after the record is gone must still be reclaimed by the next sync.
func TestCloneOrPull_KeepsRecordWhenRemovalFails(t *testing.T) {
	injectRemoveAllFailure := func(t *testing.T, match string) func() {
		t.Helper()
		orig := vfs.removeAll
		vfs.removeAll = func(path string) error {
			if strings.Contains(filepath.Base(path), match) {
				return errors.New("injected removeAll failure")
			}

			return orig(path)
		}
		restore := func() { vfs.removeAll = orig }
		t.Cleanup(restore)

		return restore
	}

	t.Run("committed record with a non-empty hold dir", func(t *testing.T) {
		repo := newBareRepoWithDirs(t)
		p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("new puller: %v", err)
		}
		destDir := filepath.Join(t.TempDir(), "content")
		if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
			t.Fatalf("initial clone: %v", err)
		}
		writeMarker(t, destDir, "new\n")

		holdName := recloneHoldPrefix + "committed"
		stagingName := recloneStagingPrefix + "committed"
		writeTestFile(t, filepath.Join(destDir, holdName, "old-only.md"), "old\n")
		if err := os.MkdirAll(filepath.Join(destDir, stagingName), 0o750); err != nil {
			t.Fatalf("mkdir staging: %v", err)
		}
		writeRecordFile(t, filepath.Join(destDir, ".git"), encodeSwapRecord(swapRecord{
			hold:    holdName,
			staging: stagingName,
		}))
		before := servedSignature(t, destDir)

		restore := injectRemoveAllFailure(t, holdName)
		if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
			t.Fatalf("a failed cleanup must not stop the sync: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(destDir, ".git", swapRecordName)); statErr != nil {
			t.Fatalf("the record must survive a failed removal: %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(destDir, holdName)); statErr != nil {
			t.Fatalf("the holding dir must survive a failed removal: %v", statErr)
		}

		// Injection off: the next sync finishes the job.
		restore()
		if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
			t.Fatalf("recovery sync: %v", err)
		}
		assertNoScaffolding(t, destDir)
		if sig := servedSignature(t, destDir); !equalSignatures(sig, before) {
			t.Fatalf("cleanup changed the served tree: %s -> %s", describeSignature(before), describeSignature(sig))
		}
	})

	t.Run("staging record", func(t *testing.T) {
		repo := newBareRepoWithDirs(t)
		p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("new puller: %v", err)
		}
		destDir := filepath.Join(t.TempDir(), "content")
		if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
			t.Fatalf("initial clone: %v", err)
		}
		writeMarker(t, destDir, "old\n")

		holdName := recloneHoldPrefix + "restore"
		stagingName := recloneStagingPrefix + "restore"
		if err := os.MkdirAll(filepath.Join(destDir, holdName), 0o750); err != nil {
			t.Fatalf("mkdir hold: %v", err)
		}
		staging := filepath.Join(destDir, stagingName)
		if err := p.clone(context.Background(), repo, "master", staging); err != nil {
			t.Fatalf("stage clone: %v", err)
		}
		writeRecordFile(t, filepath.Join(staging, ".git"), encodeSwapRecord(swapRecord{
			hold: holdName, staging: stagingName,
		}))
		before := servedSignature(t, destDir)

		// Fail-once injection: the sweep retries a failed removal within the same
		// sync (the disposable-names pass), so an every-time failure would let the
		// retry mask a swallowed first error. Failing once pins the first sync's
		// own outcome (#378).
		origRemoveAll := vfs.removeAll
		var failedOnce bool
		vfs.removeAll = func(path string) error {
			if !failedOnce && strings.Contains(filepath.Base(path), stagingName) {
				failedOnce = true
				return errors.New("injected removeAll failure")
			}

			return origRemoveAll(path)
		}
		t.Cleanup(func() { vfs.removeAll = origRemoveAll })
		_, err = p.CloneOrPull(context.Background(), repo, "master", destDir)

		// #378: the restore route reports the failed removal instead of swallowing
		// it. The record went first on this route, so it is already gone; the
		// staging dir stays for the next sync, which reclaims it as a disposable
		// shape (a staging .git with no record).
		if err == nil {
			t.Fatal("the first sync must report the failed removal, not converge silently")
		}
		assertNoRefusal(t, err, "restore route removal failure")
		if _, statErr := os.Lstat(filepath.Join(staging, ".git", swapRecordName)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("the record must be gone after the first sync: %v", statErr)
		}
		if _, statErr := os.Lstat(staging); statErr != nil {
			t.Fatalf("the staging dir must survive the first sync for the next one to reclaim: %v", statErr)
		}

		// The record went first on this route, so the leftovers are the disposable
		// shapes: the next sync removes them.
		if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
			t.Fatalf("recovery sync: %v", err)
		}
		assertNoScaffolding(t, destDir)
		if sig := servedSignature(t, destDir); !equalSignatures(sig, before) {
			t.Fatalf("cleanup changed the served tree: %s -> %s", describeSignature(before), describeSignature(sig))
		}
	})
}

// R4-F02: a double fault (the swap fails, then removing the staging dir fails)
// must not produce the tamper-grade "record present, hold dir missing" shape.
func TestSwapCheckoutDoubleFaultKeepsHoldingDir(t *testing.T) {
	f := buildSwapFixture(t)
	work := f.copyState(t)

	var logs strings.Builder
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	origRemoveAll := vfs.removeAll
	vfs.removeAll = func(path string) error {
		if strings.Contains(filepath.Base(path), f.stagingName) {
			return errors.New("injected staging removal failure")
		}

		return origRemoveAll(path)
	}
	restoreRemoveAll := func() { vfs.removeAll = origRemoveAll }

	restoreRename := withRenameHook(t, func(orig func(string, string) error, oldpath, newpath string) error {
		if filepath.Base(oldpath) == ".git" && filepath.Dir(oldpath) == work {
			return errors.New("injected park failure")
		}

		return orig(oldpath, newpath)
	})

	err = p.swapCheckout(work, filepath.Join(work, f.stagingName))
	if err == nil {
		t.Fatal("expected the injected park failure to be reported")
	}
	restoreRemoveAll()
	// The sweep must finish from this state; clear the hook first.
	restoreRename()

	// No tolerated-orphan alarm: the engine must never produce that shape.
	if _, err := p.CloneOrPull(context.Background(), filepath.Join(t.TempDir(), "gone"), "master", work); err == nil {
		t.Fatal("expected the unreachable remote to be reported")
	}
	if strings.Contains(logs.String(), "holding dir that is not there") {
		t.Fatalf("a double fault produced the tamper-grade orphan alarm:\n%s", logs.String())
	}
	if sig := servedSignature(t, work); !equalSignatures(sig, f.oldSig) {
		t.Fatalf("after the double fault the served tree is %s, want the previous checkout %s",
			describeSignature(sig), describeSignature(f.oldSig))
	}

	// Convergence: one more sync against a reachable remote finishes it.
	if _, err := p.CloneOrPull(context.Background(), f.newRemote, "master", work); err != nil {
		t.Fatalf("recovery sync: %v", err)
	}
	// A pull updates the worktree through the existing .git, so compare the
	// served content, not the .git marker.
	if got, want := contentSignature(servedSignature(t, work)), contentSignature(f.newSig); !equalSignatures(got, want) {
		t.Fatalf("after recovery the served content is %s, want %s", describeSignature(got), describeSignature(want))
	}
	assertNoScaffolding(t, work)
}
