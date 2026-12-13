package gitops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// This file holds the exhaustive crash harness for the re-clone swap and the
// sweep. It replaces the earlier one-level "crash at every rename" test, which
// could not see the cleanup steps where three review rounds' worth of defects
// lived.
//
// The model: every mutating filesystem operation in the swap, the in-process
// rollback, the sweep, the restore and the record code goes through the vfs seam
// (fsops.go). The harness enumerates two levels:
//
//	k1: crash or error at every swap operation (cleanup and rollback included)
//	k2: for the resulting state, crash at every sweep operation
//
// and then lets the engine converge. A crash is modelled as "the operation
// happened, then the process died": the seam performs the operation, freezes, and
// every later mutation is a no-op, so the on-disk state is exactly what a kill
// would leave. An error is the operation failing while the deferred cleanup runs
// as it does in production.

var (
	// errHarnessCrash unwinds a swap that is frozen at a crash point.
	errHarnessCrash = errors.New("harness: process killed")
	// errHarnessError is the failure an injected operation returns.
	errHarnessError = errors.New("harness: injected operation failure")
)

type opMode int

const (
	opNormal opMode = iota // perform the operation
	opCount                // count only, perform the operation
	opCrash                // perform the operation, then freeze and unwind
	opError                // fail the operation
)

// opRecorder wraps the seam, counts mutations and, when asked, crashes or fails
// at one of them.
type opRecorder struct {
	at     int
	mode   opMode
	count  int
	frozen bool
}

// install replaces the package seam for the duration of the test.
func (r *opRecorder) install(t *testing.T) func() {
	t.Helper()

	orig := vfs
	t.Cleanup(func() { vfs = orig })
	vfs = fsOps{
		rename: func(oldpath, newpath string) error {
			return r.step(func() error { return orig.rename(oldpath, newpath) })
		},
		remove: func(path string) error {
			return r.step(func() error { return orig.remove(path) })
		},
		removeAll: func(path string) error {
			return r.step(func() error { return orig.removeAll(path) })
		},
		mkdirTemp: func(dir, pattern string) (string, error) {
			var created string
			err := r.step(func() error {
				path, mkErr := orig.mkdirTemp(dir, pattern)
				created = path

				return mkErr
			})
			if err != nil {
				return "", err
			}

			return created, nil
		},
		writeFile: func(path string, data []byte, perm os.FileMode) error {
			return r.step(func() error { return orig.writeFile(path, data, perm) })
		},
		syncDir: func(dir string) error {
			return r.step(func() error { return orig.syncDir(dir) })
		},
	}

	return func() { vfs = orig }
}

// step implements the crash and error semantics for one mutation.
func (r *opRecorder) step(op func() error) error {
	r.count++
	if r.frozen {
		// A killed process performs no further mutation.
		return nil
	}
	if r.at == 0 || r.count != r.at {
		return op()
	}
	if r.mode == opError {
		return errHarnessError
	}
	if err := op(); err != nil {
		return err
	}
	r.frozen = true

	return errHarnessCrash
}

// harnessFixture is the state a swap starts from. Both trees carry committed
// reserved-path entries ("foreign" dirs the content repo contains): the swap must
// skip them and the sweep must leave them exactly as they are.
type harnessFixture struct {
	contentDir  string
	stagingName string
	oldSig      map[string]string
	newSig      map[string]string
	foreign     map[string]string
	downRemote  string
	newRemote   string
	logs        *strings.Builder
	puller      *Puller
}

// harnessForeign are the committed reserved-path entries both trees contain.
func harnessForeign() map[string]string {
	return map[string]string{
		recloneHoldPrefix + "committed/keep.txt":    "committed hold content\n",
		recloneStagingPrefix + "committed/keep.txt": "committed staging content\n",
	}
}

func harnessTreeFiles(old bool) map[string]string {
	files := harnessForeign()
	shared := map[string]string{
		"README.md":      "# readme\n",
		"posts/hello.md": "# Hello\n",
	}
	for name, content := range shared {
		files[name] = content
	}
	if old {
		files["aaa-old-only.md"] = "old only\n"
		files["zzz-old-dir/k.txt"] = "old dir\n"

		return files
	}
	files["bbb-new-only.md"] = "new only\n"
	files["zzz-new-file.md"] = "new file\n"
	files["zzz-new-dir/k.txt"] = "new dir\n"

	return files
}

// buildHarnessFixture builds the old checkout plus a complete staging clone of
// the new one.
func buildHarnessFixture(t *testing.T) *harnessFixture {
	t.Helper()

	oldRemote := newBareRepoFromFiles(t, harnessTreeFiles(true))
	newRemote := newBareRepoFromFiles(t, harnessTreeFiles(false))

	logs := &strings.Builder{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	contentDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), oldRemote, "master", contentDir); err != nil {
		t.Fatalf("clone old checkout: %v", err)
	}
	writeMarker(t, contentDir, "old\n")

	stagingName := recloneStagingPrefix + "harness"
	stagingDir := filepath.Join(contentDir, stagingName)
	if err := p.clone(context.Background(), newRemote, "master", stagingDir); err != nil {
		t.Fatalf("stage the new clone: %v", err)
	}
	writeMarker(t, stagingDir, "new\n")

	return &harnessFixture{
		contentDir:  contentDir,
		stagingName: stagingName,
		oldSig:      servedSignature(t, contentDir),
		newSig:      servedSignature(t, stagingDir),
		foreign:     harnessForeign(),
		downRemote:  filepath.Join(t.TempDir(), "gone"),
		newRemote:   newRemote,
		logs:        logs,
		puller:      p,
	}
}

// copyState copies the fixture into a working directory.
func (f *harnessFixture) copyState(t *testing.T) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	copyTree(t, f.contentDir, work)

	return work
}

// assertForeignIntact fails unless every committed reserved entry is unchanged.
func (f *harnessFixture) assertForeignIntact(t *testing.T, destPath, stage string) {
	t.Helper()
	names := make([]string, 0, len(f.foreign))
	for name := range f.foreign {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(destPath, name)); err != nil {
			t.Fatalf("%s: committed reserved entry %q is gone: %v", stage, name, err)
		}
		data, err := os.ReadFile(filepath.Join(destPath, name)) //nolint:gosec // test reads its own temp dir
		if err != nil {
			t.Fatalf("%s: read %q: %v", stage, name, err)
		}
		if string(data) != f.foreign[name] {
			t.Fatalf("%s: committed reserved entry %q = %q, want %q", stage, name, data, f.foreign[name])
		}
	}
}

// assertNoEngineScaffolding fails if the engine left anything of its own behind:
// a reserved entry other than the committed foreign ones, or a swap record.
func (f *harnessFixture) assertNoEngineScaffolding(t *testing.T, destPath, stage string) {
	t.Helper()
	foreignTop := map[string]bool{}
	for name := range f.foreign {
		top, _, _ := strings.Cut(name, "/")
		foreignTop[top] = true
	}
	entries, err := os.ReadDir(destPath)
	if err != nil {
		t.Fatalf("%s: read %s: %v", stage, destPath, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if hasReservedPrefix(name) && !foreignTop[name] {
			t.Errorf("%s: engine scaffolding %q left behind in %s", stage, name, destPath)
		}
	}
	if _, statErr := os.Lstat(filepath.Join(destPath, ".git", swapRecordName)); statErr == nil {
		t.Errorf("%s: swap record left behind in %s/.git", stage, destPath)
	}
}

// assertExactTree fails unless the served tree is exactly the old or the new one.
func (f *harnessFixture) assertExactTree(t *testing.T, destPath, stage string) {
	t.Helper()
	sig := servedSignature(t, destPath)
	if !equalSignatures(sig, f.oldSig) && !equalSignatures(sig, f.newSig) {
		t.Fatalf("%s: served tree %s is neither the old %s nor the new %s checkout",
			stage, describeSignature(sig), describeSignature(f.oldSig), describeSignature(f.newSig))
	}
	f.assertForeignIntact(t, destPath, stage)
	f.assertNoEngineScaffolding(t, destPath, stage)
}

// assertNoRefusal fails if err is one of the loud stops. A crash or an error must
// never produce one: they come only from a seeded tamper or ambiguity state.
func assertNoRefusal(t *testing.T, err error, stage string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, refusal := range []string{"refusing", "invalid swap record", "swap records"} {
		if strings.Contains(err.Error(), refusal) {
			t.Fatalf("%s: a crash or error point must not refuse, got: %v", stage, err)
		}
	}
}

// assertNoToleratedOrphan fails if the sweep took the tolerated
// "record present, hold dir missing" path, which no crash may reach.
func (f *harnessFixture) assertNoToleratedOrphan(t *testing.T, stage string) {
	t.Helper()
	if strings.Contains(f.logs.String(), "holding dir that is not there") {
		t.Fatalf("%s: a crash or error point produced the tamper-shaped orphan-record state", stage)
	}
}

// countSwapOps reports how many seam operations a full, successful swap performs.
func (f *harnessFixture) countSwapOps(t *testing.T) int {
	t.Helper()
	work := f.copyState(t)
	rec := &opRecorder{mode: opCount}
	restore := rec.install(t)
	if err := f.puller.swapCheckout(work, filepath.Join(work, f.stagingName)); err != nil {
		t.Fatalf("counting swap: %v", err)
	}
	restore()

	return rec.count
}

// crashSwap runs the swap with a crash or an error at operation at, and returns
// the directory holding the frozen state.
func (f *harnessFixture) crashSwap(t *testing.T, at int, mode opMode) string {
	t.Helper()
	work := f.copyState(t)
	rec := &opRecorder{at: at, mode: mode}
	restore := rec.install(t)
	_ = f.puller.swapCheckout(work, filepath.Join(work, f.stagingName))
	restore()

	return work
}

// countSweepOps reports how many seam operations the sweep performs on a copy of
// dir. It counts on a copy: the sweep mutates the tree it runs on, and the
// enumeration below must start from the state the crash left.
func (f *harnessFixture) countSweepOps(t *testing.T, dir string) int {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "count")
	copyTree(t, dir, scratch)

	rec := &opRecorder{mode: opCount}
	restore := rec.install(t)
	_, _ = f.puller.CloneOrPull(context.Background(), f.downRemote, "master", scratch)
	restore()

	return rec.count
}

// TestSwapCrashHarness is the two-level exhaustive harness: a crash or an error at
// every swap operation, then a crash at every sweep operation of the resulting
// state, then convergence. Every combination must satisfy invariants I2, I3 and
// I4: no refusal, an exact old or new tree, no engine scaffolding, no record, and
// a later sync against a reachable remote succeeding.
func TestSwapCrashHarness(t *testing.T) {
	f := buildHarnessFixture(t)
	swapOps := f.countSwapOps(t)
	if swapOps < 15 {
		t.Fatalf("expected the swap to perform many operations, got %d", swapOps)
	}

	combinations := 0
	refusals := 0
	start := time.Now()

	checkState := func(t *testing.T, dir, stage string) {
		t.Helper()
		f.logs.Reset()

		// Two sync attempts must converge: the first may finish an interrupted
		// sweep, the second runs with nothing left to do.
		for attempt := 1; attempt <= 2; attempt++ {
			_, err := f.puller.CloneOrPull(context.Background(), f.downRemote, "master", dir)
			if err != nil && containsAny(err.Error(), "refusing", "invalid swap record", "swap records") {
				refusals++
				t.Errorf("%s attempt %d: crash state refused instead of progressing: %v", stage, attempt, err)
			}
			assertNoRefusal(t, err, fmt.Sprintf("%s attempt %d", stage, attempt))
		}

		f.assertNoToleratedOrphan(t, stage)
		f.assertExactTree(t, dir, stage)

		// A later sync against a reachable remote must succeed and deliver the
		// new content. The .git marker is excluded here: a pull updates the
		// worktree through whatever .git it already has, so the marker only
		// reflects whether the crash left the old or the new .git in place.
		if _, err := f.puller.CloneOrPull(context.Background(), f.newRemote, "master", dir); err != nil {
			t.Fatalf("%s: a later sync against the reachable remote failed: %v", stage, err)
		}
		if got, want := contentSignature(servedSignature(t, dir)), contentSignature(f.newSig); !equalSignatures(got, want) {
			t.Fatalf("%s: after the reachable sync the content is %s, want %s",
				stage, describeSignature(got), describeSignature(want))
		}
		f.assertNoEngineScaffolding(t, dir, stage+" reachable")
	}

	for k1 := 1; k1 <= swapOps; k1++ {
		for _, mode := range []opMode{opCrash, opError} {
			state := f.crashSwap(t, k1, mode)
			mode := mode
			k1 := k1

			t.Run(fmt.Sprintf("swap_%s_%02d", modeName(mode), k1), func(t *testing.T) {
				sweepOps := f.countSweepOps(t, state)
				t.Logf("state swap %s@%d: sweepOps=%d", modeName(mode), k1, sweepOps)
				if sweepOps == 0 {
					// Nothing left for the sweep: the state after the crash is
					// already final.
					combinations++
					checkState(t, state, fmt.Sprintf("swap %s@%d", modeName(mode), k1))

					return
				}
				for k2 := 1; k2 <= sweepOps; k2++ {
					combinations++
					dir := filepath.Join(t.TempDir(), "sweep")
					copyTree(t, state, dir)

					rec := &opRecorder{at: k2, mode: opCrash}
					restore := rec.install(t)
					_, _ = f.puller.CloneOrPull(context.Background(), f.downRemote, "master", dir)
					restore()

					stage := fmt.Sprintf("swap %s@%d sweep crash@%d", modeName(mode), k1, k2)
					checkState(t, dir, stage)
				}
			})
		}
	}

	t.Logf("harness: %d swap operations, %d combinations, %s, refusals=%d",
		swapOps, combinations, time.Since(start), refusals)
}

// contentSignature drops the .git marker, leaving the files the site serves.
func contentSignature(sig map[string]string) map[string]string {
	out := make(map[string]string, len(sig))
	for name, content := range sig {
		if name == ".git-marker" {
			continue
		}
		out[name] = content
	}

	return out
}

func modeName(mode opMode) string {
	if mode == opCrash {
		return "crash"
	}

	return "error"
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}

	return false
}

// TestCloneOrPull_ToleratesOrphanSwapRecord covers the seeded tamper state the
// sweep may not refuse: a staging record naming a holding dir that is gone.
//
// With the remote down nothing is deleted and the situation is loud; with the
// remote reachable the next syncs converge on the new tree.
func TestCloneOrPull_ToleratesOrphanSwapRecord(t *testing.T) {
	repo := newBareRepoWithDirs(t)
	newRepo := newBareRepoWithDirs(t)
	addCommitToBareRepo(t, newRepo, "added.md", "added\n")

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

	stagingName := recloneStagingPrefix + "orphan"
	staging := filepath.Join(destDir, stagingName)
	if err := p.clone(context.Background(), repo, "master", staging); err != nil {
		t.Fatalf("stage clone: %v", err)
	}
	writeRecordFile(t, filepath.Join(staging, ".git"), encodeSwapRecord(swapRecord{
		hold:    recloneHoldPrefix + "gone",
		staging: stagingName,
		newOnly: []string{"added.md"},
	}))

	before := servedSignature(t, destDir)
	tolerated := setupGitopsTestTracer(t)

	// Remote down: loud, no refusal, no live name deleted, record gone.
	_, err = p.CloneOrPull(context.Background(), filepath.Join(t.TempDir(), "gone"), "master", destDir)
	if err != nil && containsAny(err.Error(), "refusing", "invalid swap record", "swap records") {
		t.Fatalf("an orphan record must be tolerated, not refused: %v", err)
	}
	if !strings.Contains(logs.String(), "holding dir that is not there") {
		t.Fatalf("expected the tolerated orphan record to be logged at Error, got: %s", logs.String())
	}
	if _, statErr := os.Lstat(staging); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected the record-backed staging dir to be removed: %v", statErr)
	}
	if sig := servedSignature(t, destDir); !equalSignatures(sig, before) {
		t.Fatalf("a tolerated orphan record must delete no live name: %s -> %s",
			describeSignature(before), describeSignature(sig))
	}
	orphanSpan := false
	for _, s := range tolerated.GetSpans() {
		for _, a := range s.Attributes {
			if string(a.Key) == "gitops.tolerated_orphan_record" && a.Value.AsBool() {
				orphanSpan = true
			}
		}
	}
	if !orphanSpan {
		t.Error("expected the gitops.tolerated_orphan_record span attribute")
	}

	// Remote reachable: converges within two calls to exactly the new tree.
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := p.CloneOrPull(context.Background(), newRepo, "master", destDir); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	assertCheckoutServes(t, destDir, map[string]string{"added.md": "added\n"})
}
