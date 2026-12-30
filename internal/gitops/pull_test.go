package gitops

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"golang.org/x/crypto/ssh"
)

// newBareRepoWithCommit creates a local bare repo with one commit on "main".
// Returns the bare repo path. Uses t.TempDir() so cleanup is automatic.
func newBareRepoWithCommit(t *testing.T) string {
	t.Helper()

	// Create a non-bare repo, commit a file, then create a bare clone.
	srcDir := filepath.Join(t.TempDir(), "src")
	repo, err := git.PlainInit(srcDir, false)
	if err != nil {
		t.Fatalf("init source repo: %v", err)
	}

	// Write a file and commit it.
	if err := os.WriteFile(filepath.Join(srcDir, "README.md"), []byte("# test\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("README.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err = wt.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "test",
			Email: "test@test.com",
			When:  time.Now(),
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Clone into a bare repo that we can use as a remote.
	bareDir := filepath.Join(t.TempDir(), "bare")
	if _, err := git.PlainClone(bareDir, true, &git.CloneOptions{URL: srcDir}); err != nil {
		t.Fatalf("bare clone: %v", err)
	}

	return bareDir
}

// addCommitToBareRepo pushes a new commit to a bare repo by cloning it,
// committing a file, and pushing back.
func addCommitToBareRepo(t *testing.T, bareDir, filename, content string) {
	t.Helper()

	tmpDir := filepath.Join(t.TempDir(), "push-src")
	repo, err := git.PlainClone(tmpDir, false, &git.CloneOptions{URL: bareDir})
	if err != nil {
		t.Fatalf("clone for push: %v", err)
	}

	if err := os.WriteFile(filepath.Join(tmpDir, filename), []byte(content), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add(filename); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := wt.Commit("add "+filename, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "test",
			Email: "test@test.com",
			When:  time.Now(),
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if err := repo.Push(&git.PushOptions{}); err != nil {
		t.Fatalf("push: %v", err)
	}
}

// generateTempSSHKey writes a PEM-encoded Ed25519 private key to a temp file
// and returns its path.
func generateTempSSHKey(t *testing.T) string {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}

	pemBytes, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}

	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBytes), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}

	return keyPath
}

func TestNewPuller_AuthNone(t *testing.T) {
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.auth != nil {
		t.Fatal("expected nil auth for AuthNone")
	}
}

func TestNewPuller_NilAuthConfig(t *testing.T) {
	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.auth != nil {
		t.Fatal("expected nil auth when authCfg is nil (defaults to AuthNone)")
	}
}

func TestNewPuller_AuthToken(t *testing.T) {
	p, err := NewPuller(&AuthConfig{Method: AuthToken, Token: "ghp_test123"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.auth == nil {
		t.Fatal("expected non-nil auth for AuthToken")
	}
}

func TestNewPuller_AuthSSH(t *testing.T) {
	keyPath := generateTempSSHKey(t)

	p, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: keyPath}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.auth == nil {
		t.Fatal("expected non-nil auth for AuthSSH")
	}
}

func TestNewPuller_AuthSSH_BadPath(t *testing.T) {
	_, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: "/nonexistent/key"}, nil)
	if err == nil {
		t.Fatal("expected error for missing SSH key")
	}
}

func TestCloneOrPull_CloneNew(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "clone-dest")

	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("CloneOrPull (clone): %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on fresh clone")
	}

	// Verify the file was cloned.
	data, err := os.ReadFile(filepath.Join(destDir, "README.md")) //nolint:gosec // G304: test reads known path
	if err != nil {
		t.Fatalf("read cloned file: %v", err)
	}
	if string(data) != "# test\n" {
		t.Fatalf("unexpected content: %q", data)
	}
}

// TestClone_FailedCloneRemovesStubGit pins the #380 cleanup: when a clone
// fails and the call is what created <dest>/.git, the stub is removed so a
// later start clones the repository afresh instead of failing on the stub
// first. A pre-existing .git is never removed, and no other file on the
// volume is touched.
func TestClone_FailedCloneRemovesStubGit(t *testing.T) {
	t.Parallel()

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	// A failed clone into an existing non-empty directory: no .git is left
	// behind, and the files that were there stay.
	brokenRemote := newBareRepoWithCommit(t)
	if err := os.RemoveAll(brokenRemote); err != nil {
		t.Fatalf("remove remote: %v", err)
	}
	destDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(destDir, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := p.clone(context.Background(), brokenRemote, "master", destDir); err == nil {
		t.Fatal("expected the clone to fail")
	}
	if _, statErr := os.Stat(filepath.Join(destDir, ".git")); !os.IsNotExist(statErr) {
		t.Fatalf("the failed clone left a .git behind (%v)", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, "keep.txt")); statErr != nil {
		t.Fatalf("the failed clone removed an unrelated file: %v", statErr)
	}

	// Control: a pre-existing .git is never removed by a failed clone.
	realRepo := newBareRepoWithCommit(t)
	destWithGit := filepath.Join(t.TempDir(), "seeded-dest")
	if _, err := p.CloneOrPull(context.Background(), realRepo, "master", destWithGit); err != nil {
		t.Fatalf("seed clone: %v", err)
	}
	if err := os.RemoveAll(realRepo); err != nil {
		t.Fatalf("remove remote: %v", err)
	}
	if err := p.clone(context.Background(), realRepo, "master", destWithGit); err == nil {
		t.Fatal("expected the clone to fail")
	}
	if _, statErr := os.Stat(filepath.Join(destWithGit, ".git")); statErr != nil {
		t.Fatalf("a failed clone removed a pre-existing .git: %v", statErr)
	}
}

// TestClone_StubRemovalFailureWarns pins the #380 residual WARN: when the
// stub cleanup itself fails, the empty .git stays on the volume, the clone
// error is returned unchanged, and the WARN names the exact consequence a
// start may face.
func TestClone_StubRemovalFailureWarns(t *testing.T) {
	// NOT parallel: swaps the process-wide vfs seam.
	orig := vfs.removeAll
	var logs strings.Builder
	vfs.removeAll = func(path string) error {
		if strings.Contains(filepath.Base(path), ".git") {
			return errors.New("injected removeAll failure")
		}
		return orig(path)
	}
	t.Cleanup(func() { vfs.removeAll = orig })

	brokenRemote := newBareRepoWithCommit(t)
	if err := os.RemoveAll(brokenRemote); err != nil {
		t.Fatalf("remove remote: %v", err)
	}
	destDir := t.TempDir()
	// go-git initialises the stub only when the target directory is not
	// empty, which is the #380 shape: files on the volume, no checkout.
	if err := os.WriteFile(filepath.Join(destDir, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	p, err := NewPuller(&AuthConfig{Method: AuthNone},
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	cloneErr := p.clone(context.Background(), brokenRemote, "master", destDir)
	if cloneErr == nil {
		t.Fatal("expected the clone to fail")
	}
	if !strings.Contains(cloneErr.Error(), "gitops: clone") {
		t.Fatalf("the clone error must be returned unchanged, got: %v", cloneErr)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, ".git")); statErr != nil {
		t.Fatalf("the failed removal must leave the stub in place: %v", statErr)
	}
	out := logs.String()
	if !strings.Contains(out, "could not remove the .git left by a failed clone; the next start decides from what the directory holds whether a checkout can be served") {
		t.Fatalf("expected the exact WARN text, got:\n%s", out)
	}
	if !strings.Contains(out, "dest="+destDir) {
		t.Errorf("expected the WARN to carry dest, got:\n%s", out)
	}
	if !strings.Contains(out, "injected removeAll failure") {
		t.Errorf("expected the WARN to carry the removal error, got:\n%s", out)
	}
}

func TestCloneOrPull_PullExisting(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "pull-dest")

	// First clone.
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Pull again — should be up-to-date.
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("CloneOrPull (pull): %v", err)
	}
	if changed {
		t.Fatal("expected changed=false when already up-to-date")
	}
}

func TestCloneOrPull_ContextCancel(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	destDir := filepath.Join(t.TempDir(), "cancel-dest")

	_, err = p.CloneOrPull(ctx, bareRepo, "master", destDir)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestCloneOrPull_PullWithNewCommit(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "pull-new-commit")

	// Initial clone.
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Push a second commit to the bare repo.
	addCommitToBareRepo(t, bareRepo, "second.txt", "new content\n")

	// Pull should detect the change.
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("pull after new commit: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after new commit was pushed")
	}

	// Verify the new file is present.
	data, err := os.ReadFile(filepath.Join(destDir, "second.txt")) //nolint:gosec // G304: test reads known path
	if err != nil {
		t.Fatalf("read new file: %v", err)
	}
	if string(data) != "new content\n" {
		t.Fatalf("unexpected content: %q", data)
	}
}

// A damaged local object store is repaired in place by the ordinary fetch, not
// by a re-clone: the fetch re-downloads the objects, the worktree is hard-reset
// from the remote, and the checkout is never deleted. The marker written into
// .git only survives that path — a delete-then-re-clone (the #311 regression)
// or a re-clone swap would replace .git and lose it.
func TestCloneOrPull_CorruptObjectsRepairedInPlace(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "corrupt-dest")

	// Initial clone.
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeTestFile(t, filepath.Join(destDir, ".git", "blogflow-marker"), "kept\n")

	// Damage the object store, then push a new commit to the bare repo.
	if err := os.RemoveAll(filepath.Join(destDir, ".git", "objects")); err != nil {
		t.Fatalf("corrupt repo: %v", err)
	}
	addCommitToBareRepo(t, bareRepo, "new.txt", "content")

	// Deterministic outcome on go-git 5.19.3: the fetch repairs the object store
	// and the new upstream content lands.
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("a damaged object store is repaired by the fetch, not by a re-clone: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after the upstream commit")
	}

	for name, want := range map[string]string{
		"README.md": "# test\n",
		"new.txt":   "content",
	} {
		data, readErr := os.ReadFile(filepath.Join(destDir, name)) //nolint:gosec // G304: test reads known path
		if readErr != nil {
			t.Fatalf("read %s: %v", name, readErr)
		}
		if string(data) != want {
			t.Fatalf("%s = %q, want %q", name, data, want)
		}
	}

	if _, statErr := os.Stat(filepath.Join(destDir, ".git", "blogflow-marker")); statErr != nil {
		t.Fatalf("checkout was replaced instead of repaired in place (.git marker gone): %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, ".git")); statErr != nil {
		t.Fatalf("checkout lost its .git dir: %v", statErr)
	}
}

// newBareRepoWithDirs creates a local bare repo with files in multiple directories
// (posts/, pages/, scripts/, and a root README.md). Useful for sparse checkout tests.
func newBareRepoWithDirs(t *testing.T) string {
	t.Helper()

	srcDir := filepath.Join(t.TempDir(), "src")
	repo, err := git.PlainInit(srcDir, false)
	if err != nil {
		t.Fatalf("init source repo: %v", err)
	}

	// Create directory structure with files.
	files := map[string]string{
		"README.md":         "# root readme\n",
		"posts/hello.md":    "# Hello\n",
		"pages/about.md":    "# About\n",
		"scripts/deploy.sh": "#!/bin/sh\necho deploy\n",
		"static/style.css":  "body { color: #333; }\n",
	}

	for name, content := range files {
		fullPath := filepath.Join(srcDir, name)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(fullPath), err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err = wt.Commit("initial commit with dirs", &git.CommitOptions{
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

func TestCloneOrPull_SparseClone(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	p.SparseDirs = []string{"posts", "pages"}

	destDir := filepath.Join(t.TempDir(), "sparse-clone")

	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("CloneOrPull (sparse clone): %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on fresh sparse clone")
	}

	// Verify sparse dirs are present.
	if _, err := os.Stat(filepath.Join(destDir, "posts", "hello.md")); err != nil {
		t.Fatalf("expected posts/hello.md to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "pages", "about.md")); err != nil {
		t.Fatalf("expected pages/about.md to exist: %v", err)
	}

	// Verify excluded dirs are absent.
	if _, err := os.Stat(filepath.Join(destDir, "scripts", "deploy.sh")); !os.IsNotExist(err) {
		t.Fatal("expected scripts/deploy.sh to be absent in sparse checkout")
	}
	if _, err := os.Stat(filepath.Join(destDir, "static", "style.css")); !os.IsNotExist(err) {
		t.Fatal("expected static/style.css to be absent in sparse checkout")
	}
}

func TestCloneOrPull_FullCloneWhenSparseDirsEmpty(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	// SparseDirs is nil — full checkout expected.

	destDir := filepath.Join(t.TempDir(), "full-clone")

	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("CloneOrPull (full clone): %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on fresh clone")
	}

	// All files should be present.
	for _, path := range []string{"README.md", "posts/hello.md", "pages/about.md", "scripts/deploy.sh", "static/style.css"} {
		if _, err := os.Stat(filepath.Join(destDir, path)); err != nil {
			t.Fatalf("expected %s to exist in full checkout: %v", path, err)
		}
	}
}

func TestCloneOrPull_PullWithSparseDirs(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	p.SparseDirs = []string{"posts", "pages"}

	destDir := filepath.Join(t.TempDir(), "sparse-pull")

	// Initial sparse clone.
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial sparse clone: %v", err)
	}

	// Push a new commit with files in both sparse and non-sparse dirs.
	addCommitToBareRepo(t, bareRepo, "posts/new-post.md", "# New\n")

	// Pull should detect the change and maintain sparse state.
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("sparse pull: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after new commit")
	}

	// New post in sparse dir should be present.
	if _, err := os.Stat(filepath.Join(destDir, "posts", "new-post.md")); err != nil {
		t.Fatalf("expected posts/new-post.md to exist after pull: %v", err)
	}

	// Excluded dirs should still be absent.
	if _, err := os.Stat(filepath.Join(destDir, "scripts", "deploy.sh")); !os.IsNotExist(err) {
		t.Fatal("expected scripts/deploy.sh to remain absent after sparse pull")
	}
}

func TestCloneOrPull_RejectsPathTraversal(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	cases := []struct {
		name string
		dirs []string
	}{
		{"dotdot", []string{"../etc"}},
		{"absolute", []string{"/etc/passwd"}},
		{"embedded dotdot", []string{"posts/../../etc"}},
		{"bare dotdot", []string{".."}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
			if err != nil {
				t.Fatalf("new puller: %v", err)
			}
			p.SparseDirs = tc.dirs

			destDir := filepath.Join(t.TempDir(), "traversal-"+tc.name)
			_, err = p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
			if err == nil {
				t.Fatal("expected error for path-traversal sparse dir")
			}
		})
	}
}

func TestCloneOrPull_SparseTrailingSlashNormalized(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	// Trailing slash should be normalized to "posts".
	p.SparseDirs = []string{"posts/", "pages/"}

	destDir := filepath.Join(t.TempDir(), "trailing-slash")

	_, err = p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("CloneOrPull with trailing slash sparse dirs: %v", err)
	}

	if _, err := os.Stat(filepath.Join(destDir, "posts", "hello.md")); err != nil {
		t.Fatalf("expected posts/hello.md to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "scripts", "deploy.sh")); !os.IsNotExist(err) {
		t.Fatal("expected scripts/ to be absent in sparse checkout")
	}
}

func TestCloneOrPull_CloneDepthDefault(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	// Default depth is 1 (no WithCloneDepth option).
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "depth-default")
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on fresh clone")
	}

	// Verify it's a shallow clone (depth=1 → single commit).
	repo, err := git.PlainOpen(destDir)
	if err != nil {
		t.Fatalf("open cloned repo: %v", err)
	}
	iter, err := repo.Log(&git.LogOptions{})
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	count := 0
	iter.ForEach(func(_ *object.Commit) error { //nolint:errcheck,gosec // counting commits
		count++
		return nil
	})
	if count != 1 {
		t.Fatalf("expected 1 commit for depth=1 clone, got %d", count)
	}
}

func TestCloneOrPull_CloneDepth10(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	// Add more commits to the bare repo so depth=10 is meaningful.
	for i := 0; i < 4; i++ {
		addCommitToBareRepo(t, bareRepo, fmt.Sprintf("file%d.txt", i), fmt.Sprintf("content %d", i))
	}

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil, WithCloneDepth(10))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "depth-10")
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on fresh clone")
	}

	// With 5 commits total and depth=10, all 5 should be visible.
	repo, err := git.PlainOpen(destDir)
	if err != nil {
		t.Fatalf("open cloned repo: %v", err)
	}
	iter, err := repo.Log(&git.LogOptions{})
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	count := 0
	iter.ForEach(func(_ *object.Commit) error { //nolint:errcheck,gosec // counting commits
		count++
		return nil
	})
	if count != 5 {
		t.Fatalf("expected 5 commits for depth=10 clone (only 5 exist), got %d", count)
	}
}

func TestCloneOrPull_NoTagsFetched(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	// Create a tag in the bare repo.
	bareGit, err := git.PlainOpen(bareRepo)
	if err != nil {
		t.Fatalf("open bare repo: %v", err)
	}
	head, err := bareGit.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	_, err = bareGit.CreateTag("v1.0.0", head.Hash(), nil)
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "no-tags")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("clone: %v", err)
	}

	// Verify no tags were fetched.
	clonedRepo, err := git.PlainOpen(destDir)
	if err != nil {
		t.Fatalf("open cloned repo: %v", err)
	}
	tags, err := clonedRepo.Tags()
	if err != nil {
		t.Fatalf("tags: %v", err)
	}
	tagCount := 0
	tags.ForEach(func(_ *plumbing.Reference) error { //nolint:errcheck,gosec // counting tags
		tagCount++
		return nil
	})
	if tagCount != 0 {
		t.Fatalf("expected 0 tags with NoTags, got %d", tagCount)
	}
}

func TestCloneOrPull_PullNoTagsFetched(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "pull-no-tags")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Add a tag and a new commit to the bare repo *after* initial clone.
	addCommitToBareRepo(t, bareRepo, "tagged.txt", "tagged content\n")
	bareGit, err := git.PlainOpen(bareRepo)
	if err != nil {
		t.Fatalf("open bare repo: %v", err)
	}
	head, err := bareGit.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if _, err := bareGit.CreateTag("v2.0.0", head.Hash(), nil); err != nil {
		t.Fatalf("create tag: %v", err)
	}

	// Pull — should fetch new commit but NOT the tag.
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after new commit")
	}

	clonedRepo, err := git.PlainOpen(destDir)
	if err != nil {
		t.Fatalf("open cloned repo: %v", err)
	}
	tags, err := clonedRepo.Tags()
	if err != nil {
		t.Fatalf("tags: %v", err)
	}
	tagCount := 0
	tags.ForEach(func(_ *plumbing.Reference) error { //nolint:errcheck,gosec // counting tags
		tagCount++
		return nil
	})
	if tagCount != 0 {
		t.Fatalf("expected 0 tags after pull with NoTags, got %d", tagCount)
	}
}

func TestWithCloneDepth_ClampsInvalid(t *testing.T) {
	for _, depth := range []int{0, -1, -100} {
		p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil, WithCloneDepth(depth))
		if err != nil {
			t.Fatalf("new puller with depth %d: %v", depth, err)
		}
		if p.depth != 1 {
			t.Errorf("WithCloneDepth(%d): got depth %d, want 1", depth, p.depth)
		}
	}
}

func TestCloneOrPull_PullRespectsDepth(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil, WithCloneDepth(10))
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "pull-depth")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Push a new commit.
	addCommitToBareRepo(t, bareRepo, "new.txt", "new content\n")

	// Pull should succeed and detect the change.
	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after new commit")
	}

	// Verify the new file is present.
	data, err := os.ReadFile(filepath.Join(destDir, "new.txt")) //nolint:gosec // G304: test reads known path
	if err != nil {
		t.Fatalf("read new file: %v", err)
	}
	if string(data) != "new content\n" {
		t.Fatalf("unexpected content: %q", data)
	}
}
