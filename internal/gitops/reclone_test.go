package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// assertNoRecloneDirs fails if re-clone scaffolding was left in destPath.
func assertNoRecloneDirs(t *testing.T, destPath string) {
	t.Helper()

	entries, err := os.ReadDir(destPath)
	if err != nil {
		t.Fatalf("read %s: %v", destPath, err)
	}
	for _, e := range entries {
		name := e.Name()
		if isScaffoldingName(name) {
			t.Errorf("re-clone left %q behind in %s", name, destPath)
		}
	}
}

// assertCheckoutServes fails unless every wanted file is readable from the
// checkout with the expected content and no scaffolding is left behind.
func assertCheckoutServes(t *testing.T, destPath string, want map[string]string) {
	t.Helper()

	for name, content := range want {
		data, err := os.ReadFile(filepath.Join(destPath, name)) //nolint:gosec // test reads its own temp dir
		if err != nil {
			t.Fatalf("checkout no longer serves %s: %v", name, err)
		}
		if string(data) != content {
			t.Fatalf("%s = %q, want %q", name, data, content)
		}
	}
	if _, err := os.Stat(filepath.Join(destPath, ".git")); err != nil {
		t.Fatalf("checkout lost its .git dir: %v", err)
	}
	assertNoRecloneDirs(t, destPath)
}

// setOriginURL rewrites the persisted remote URL of the checkout at destPath.
func setOriginURL(t *testing.T, destPath, url string) {
	t.Helper()

	repo, err := git.PlainOpen(destPath)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	cfg.Remotes["origin"] = &gitconfig.RemoteConfig{
		Name:  "origin",
		URLs:  []string{url},
		Fetch: cfg.Remotes["origin"].Fetch,
	}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

// dropRemoteConfig removes .git/config, which makes go-git's fetch fail with
// ErrRemoteNotFound: a local repository error that only a fresh clone repairs.
func dropRemoteConfig(t *testing.T, destPath string) {
	t.Helper()

	if err := os.Remove(filepath.Join(destPath, ".git", "config")); err != nil {
		t.Fatalf("remove .git/config: %v", err)
	}
}

// writeMarker writes a marker inside .git that only survives when the checkout
// is repaired in place. A delete-then-re-clone (or a re-clone swap) recreates
// .git and loses it.
func writeMarker(t *testing.T, destPath, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(destPath, ".git", "blogflow-marker"), content)
}

// assertMarker fails unless the .git marker still has the expected content.
func assertMarker(t *testing.T, destPath, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(destPath, ".git", "blogflow-marker")) //nolint:gosec // test reads its own temp dir
	if err != nil {
		t.Fatalf("checkout was replaced instead of being kept in place (.git marker gone): %v", err)
	}
	if string(data) != want {
		t.Fatalf(".git marker = %q, want %q", data, want)
	}
}

// servedSignature returns the files a request could be served from destPath:
// every top-level entry except re-clone scaffolding, plus the .git marker that
// distinguishes the previous checkout from a re-cloned one.
func servedSignature(t *testing.T, destPath string) map[string]string {
	t.Helper()

	sig := make(map[string]string)
	err := filepath.WalkDir(destPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(destPath, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		for _, elem := range strings.Split(rel, "/") {
			if strings.HasPrefix(elem, ".blogflow-") {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if rel == ".git" {
			return fs.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // test reads its own temp dir
		if readErr != nil {
			return readErr
		}
		sig[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("signature of %s: %v", destPath, err)
	}
	// The .git marker is the only .git content that tells the two checkouts apart.
	if data, err := os.ReadFile(filepath.Join(destPath, ".git", "blogflow-marker")); err == nil { //nolint:gosec // test reads its own temp dir
		sig[".git-marker"] = string(data)
	}
	return sig
}

func equalSignatures(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func describeSignature(sig map[string]string) string {
	keys := make([]string, 0, len(sig))
	for k := range sig {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, sig[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// copyTree copies a directory tree into dst, preserving file contents.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()

	if err := os.MkdirAll(dst, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dst, err)
	}
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // test copies its own temp dir
		if readErr != nil {
			return readErr
		}
		if mkErr := os.MkdirAll(filepath.Dir(target), 0o750); mkErr != nil {
			return mkErr
		}
		return os.WriteFile(target, data, 0o600) //nolint:gosec // G703: test copies its own temp tree
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// deleteInBareRepo commits the removal of filename to the bare repo.
func deleteInBareRepo(t *testing.T, bareDir, filename string) {
	t.Helper()

	tmpDir := filepath.Join(t.TempDir(), "push-src")
	repo, err := git.PlainClone(tmpDir, false, &git.CloneOptions{URL: bareDir})
	if err != nil {
		t.Fatalf("clone for push: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Remove(filename); err != nil {
		t.Fatalf("remove %s: %v", filename, err)
	}
	if _, err := wt.Commit("remove "+filename, &git.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@test.com", When: time.Now()},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := repo.Push(&git.PushOptions{}); err != nil {
		t.Fatalf("push: %v", err)
	}
}

// A fetch that fails for a reason a re-clone cannot repair (network, DNS,
// authentication, remote outage) must leave the checkout alone: templates,
// static files and media are read from it on every request, so deleting it
// takes the site's content offline until some later clone succeeds.
func TestCloneOrPull_FetchFailureKeepsCheckout(t *testing.T) {
	tests := []struct {
		name string
		// breakRemote makes the fetch fail and returns the repo URL to sync.
		breakRemote func(t *testing.T, bareRepo, destPath string) string
	}{
		{
			name: "remote deleted",
			breakRemote: func(t *testing.T, bareRepo, _ string) string {
				t.Helper()
				if err := os.RemoveAll(bareRepo); err != nil {
					t.Fatalf("remove remote: %v", err)
				}
				return bareRepo
			},
		},
		{
			name: "remote returns 500",
			breakRemote: func(t *testing.T, _, destPath string) string {
				t.Helper()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "boom", http.StatusInternalServerError)
				}))
				t.Cleanup(srv.Close)
				url := srv.URL + "/o/r.git"
				setOriginURL(t, destPath, url)
				return url
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bareRepo := newBareRepoWithDirs(t)

			p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
			if err != nil {
				t.Fatalf("new puller: %v", err)
			}

			destDir := filepath.Join(t.TempDir(), "content")
			if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
				t.Fatalf("initial clone: %v", err)
			}
			writeMarker(t, destDir, "kept\n")

			repoURL := tt.breakRemote(t, bareRepo, destDir)

			changed, err := p.CloneOrPull(context.Background(), repoURL, "master", destDir)
			if err == nil {
				t.Fatal("expected the failed fetch to be reported")
			}
			// The error must say the checkout was kept, not merely "an error
			// happened": a classifier widened to always re-clone still returns
			// an error, but of a different kind.
			if !errors.Is(err, errCheckoutKept) {
				t.Fatalf("error does not report a kept checkout: %v", err)
			}
			if changed {
				t.Fatal("expected changed=false when the fetch failed")
			}

			// The site's content must still be served from disk.
			assertCheckoutServes(t, destDir, map[string]string{
				"posts/hello.md":   "# Hello\n",
				"static/style.css": "body { color: #333; }\n",
			})
			assertMarker(t, destDir, "kept\n")
		})
	}
}

// A local repository error that a clone can repair (here: .git/config lost its
// remote) still triggers the re-clone fallback, and the re-clone delivers the
// new remote content.
func TestCloneOrPull_RecloneRepairsLostRemoteConfig(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "reclone-dest")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	dropRemoteConfig(t, destDir)
	writeMarker(t, destDir, "old\n")
	addCommitToBareRepo(t, bareRepo, "new.txt", "new content\n")

	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("re-clone: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after re-clone")
	}

	assertCheckoutServes(t, destDir, map[string]string{
		"README.md": "# test\n",
		"new.txt":   "new content\n",
	})

	// The re-clone must restore the remote configuration and replace .git.
	if _, err := os.Stat(filepath.Join(destDir, ".git", "config")); err != nil {
		t.Fatalf(".git/config not restored by re-clone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ".git", "blogflow-marker")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected the re-clone to install a fresh .git (marker should be gone), got err=%v", err)
	}
}

// A .git that exists but cannot be opened is local repository state a clone
// repairs: the classifier must see errors raised before the fetch, not only
// fetch errors.
func TestCloneOrPull_RepairsUnreadableGit(t *testing.T) {
	tests := []struct {
		name string
		// damage breaks the local .git in a way a fresh clone repairs.
		damage func(t *testing.T, destPath string)
	}{
		{
			name: "missing HEAD",
			damage: func(t *testing.T, destPath string) {
				t.Helper()
				if err := os.Remove(filepath.Join(destPath, ".git", "HEAD")); err != nil {
					t.Fatalf("remove .git/HEAD: %v", err)
				}
			},
		},
		{
			name: "lost refs",
			damage: func(t *testing.T, destPath string) {
				t.Helper()
				if err := os.RemoveAll(filepath.Join(destPath, ".git", "refs")); err != nil {
					t.Fatalf("remove .git/refs: %v", err)
				}
				if err := os.Remove(filepath.Join(destPath, ".git", "packed-refs")); err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("remove .git/packed-refs: %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bareRepo := newBareRepoWithCommit(t)

			p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
			if err != nil {
				t.Fatalf("new puller: %v", err)
			}

			destDir := filepath.Join(t.TempDir(), "content")
			if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
				t.Fatalf("initial clone: %v", err)
			}
			writeMarker(t, destDir, "damaged\n")

			tt.damage(t, destDir)
			addCommitToBareRepo(t, bareRepo, "recovered.txt", "recovered\n")

			changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
			if err != nil {
				t.Fatalf("expected a re-clone to repair %s: %v", tt.name, err)
			}
			if !changed {
				t.Fatal("expected changed=true after the repairing re-clone")
			}
			assertCheckoutServes(t, destDir, map[string]string{"recovered.txt": "recovered\n"})
			if _, statErr := os.Stat(filepath.Join(destDir, ".git", "blogflow-marker")); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("expected the repair to re-clone (marker should be gone), got err=%v", statErr)
			}
		})
	}
}

// A failure after the fetch proves the local repository is readable, so it must
// not trigger a re-clone: a clone fails the same way, and retrying one on every
// poll tick would double the footprint.
func TestCloneOrPull_PostFetchFailureDoesNotReclone(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")

	// An upstream commit keeps the fetch from short-circuiting as up to date;
	// the configured branch does not exist, so resolving it fails after the
	// fetch with the same ErrReferenceNotFound that headline failures raise
	// before it.
	addCommitToBareRepo(t, bareRepo, "upstream.txt", "upstream\n")

	changed, err := p.CloneOrPull(context.Background(), bareRepo, "gone", destDir)
	if err == nil {
		t.Fatal("expected the missing branch to be reported")
	}
	if changed {
		t.Fatal("expected changed=false")
	}
	if !errors.Is(err, errCheckoutKept) {
		t.Fatalf("post-fetch failure should keep the checkout, got: %v", err)
	}
	if !strings.Contains(err.Error(), "sync.branch") {
		t.Fatalf("error should name the likely cause (sync.branch), got: %v", err)
	}
	assertMarker(t, destDir, "kept\n")
	assertNoRecloneDirs(t, destDir)
}

// Deleting the tracked branch upstream fails the fetch itself on go-git
// 5.19.3; the checkout must be kept and no re-clone attempted.
func TestCloneOrPull_DeletedUpstreamBranchKeepsCheckout(t *testing.T) {
	bareRepo := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")

	upstream, err := git.PlainOpen(bareRepo)
	if err != nil {
		t.Fatalf("open remote: %v", err)
	}
	head, err := upstream.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if err := upstream.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("other"), head.Hash())); err != nil {
		t.Fatalf("set other branch: %v", err)
	}
	if err := upstream.Storer.RemoveReference(plumbing.NewBranchReferenceName("master")); err != nil {
		t.Fatalf("remove master: %v", err)
	}

	changed, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err == nil {
		t.Fatal("expected the deleted branch to be reported")
	}
	if changed {
		t.Fatal("expected changed=false")
	}
	if !errors.Is(err, errCheckoutKept) {
		t.Fatalf("expected the checkout to be kept, got: %v", err)
	}
	assertMarker(t, destDir, "kept\n")
	assertNoRecloneDirs(t, destDir)
}

// A re-clone that fails must not cost the caller the previous checkout: the new
// clone is built aside and swapped in only once complete.
func TestCloneOrPull_FailedRecloneKeepsCheckout(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Force the re-clone path (lost remote config) while also making the
	// clone itself impossible (the remote path does not exist).
	dropRemoteConfig(t, destDir)
	missing := filepath.Join(t.TempDir(), "gone")

	changed, err := p.CloneOrPull(context.Background(), missing, "master", destDir)
	if err == nil {
		t.Fatal("expected error when both fetch and re-clone fail")
	}
	if changed {
		t.Fatal("expected changed=false when the re-clone failed")
	}

	assertCheckoutServes(t, destDir, map[string]string{
		"README.md":        "# root readme\n",
		"posts/hello.md":   "# Hello\n",
		"static/style.css": "body { color: #333; }\n",
	})

	// The failed re-clone must not wedge the checkout: syncing again with a
	// reachable remote recovers it.
	addCommitToBareRepo(t, bareRepo, "recovered.md", "recovered\n")
	changed, err = p.CloneOrPull(context.Background(), bareRepo, "master", destDir)
	if err != nil {
		t.Fatalf("recovery re-clone: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on recovery")
	}
	assertCheckoutServes(t, destDir, map[string]string{"recovered.md": "recovered\n"})
}

// Sparse checkout settings survive a re-clone.
func TestCloneOrPull_RecloneAppliesSparseDirs(t *testing.T) {
	bareRepo := newBareRepoWithDirs(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	p.SparseDirs = []string{"posts", "pages"}

	destDir := filepath.Join(t.TempDir(), "sparse-clone")
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial sparse clone: %v", err)
	}

	dropRemoteConfig(t, destDir)
	addCommitToBareRepo(t, bareRepo, "posts/fresh.md", "# Fresh\n")

	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("re-clone: %v", err)
	}

	if _, err := os.Stat(filepath.Join(destDir, "posts", "fresh.md")); err != nil {
		t.Fatalf("expected posts/fresh.md after re-clone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "scripts", "deploy.sh")); !os.IsNotExist(err) {
		t.Fatal("expected scripts/ to stay out of the sparse checkout after re-clone")
	}
	assertNoRecloneDirs(t, destDir)
}

// The re-clone path emits its own span so an outage-triggered re-clone is
// visible in traces, with redacted attributes and a recorded error.
func TestCloneOrPull_RecloneCreatesSpan(t *testing.T) {
	exp := setupGitopsTestTracer(t)

	bareRepo := newBareRepoWithCommit(t)
	destDir := filepath.Join(t.TempDir(), "content")

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	exp.Reset()
	dropRemoteConfig(t, destDir)

	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("re-clone: %v", err)
	}

	names := make(map[string]bool)
	for _, s := range exp.GetSpans() {
		names[s.Name] = true
	}
	if !names["gitops.reclone"] {
		t.Errorf("missing 'gitops.reclone' span; got: %v", names)
	}
	if !names["gitops.clone"] {
		t.Errorf("missing 'gitops.clone' span inside the re-clone; got: %v", names)
	}
}

// The reclone span carries the destination and a credential-free URL, and a
// failed re-clone sets the span status and records the (redacted) error.
func TestCloneOrPull_RecloneSpanAttributes(t *testing.T) {
	const secret = "SECRETTOKEN123"
	exp := setupGitopsTestTracer(t)

	bareRepo := newBareRepoWithCommit(t)
	destDir := filepath.Join(t.TempDir(), "content")
	repoURL := "https://x-access-token:" + secret + "@127.0.0.1:1/o/r.git"

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	if _, err := p.CloneOrPull(context.Background(), bareRepo, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// A lost remote configuration is repairable, so the (unreachable) clone is
	// attempted and fails: both the attribute redaction and the error status
	// are exercised by one call.
	dropRemoteConfig(t, destDir)
	exp.Reset()

	if _, err := p.CloneOrPull(context.Background(), repoURL, "master", destDir); err == nil {
		t.Fatal("expected the unreachable re-clone to fail")
	}

	found := false
	for _, s := range exp.GetSpans() {
		if s.Name != "gitops.reclone" {
			continue
		}
		found = true
		attrs := make(map[string]string, len(s.Attributes))
		for _, a := range s.Attributes {
			attrs[string(a.Key)] = a.Value.String()
		}
		if attrs["gitops.repo_url"] == "" {
			t.Error("gitops.reclone span is missing the gitops.repo_url attribute")
		}
		if attrs["gitops.dest"] != destDir {
			t.Errorf("gitops.reclone gitops.dest = %q, want %q", attrs["gitops.dest"], destDir)
		}
		for key, val := range attrs {
			if strings.Contains(val, secret) {
				t.Errorf("gitops.reclone span attribute %q leaked the credential: %q", key, val)
			}
		}
		if s.Status.Code.String() != "Error" {
			t.Errorf("gitops.reclone span status = %v, want Error", s.Status.Code)
		}
		for _, ev := range s.Events {
			for _, a := range ev.Attributes {
				if strings.Contains(a.Value.String(), secret) {
					t.Errorf("gitops.reclone span event %q leaked the credential: %q", ev.Name, a.Value.String())
				}
			}
		}
	}
	if !found {
		t.Fatal("missing 'gitops.reclone' span")
	}
}

func TestPullFailureNeedsReclone(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"network", fmt.Errorf("fetch: %w", errors.New("dial tcp: connection refused")), false},
		{"auth required", fmt.Errorf("fetch: %w", transport.ErrAuthenticationRequired), false},
		{"authorization failed", fmt.Errorf("fetch: %w", transport.ErrAuthorizationFailed), false},
		{"remote not found", fmt.Errorf("fetch: %w", transport.ErrRepositoryNotFound), false},
		{"plain error", errors.New("boom"), false},
		{"object not found", plumbing.ErrObjectNotFound, true},
		{"wrapped object not found", fmt.Errorf("fetch: %w", plumbing.ErrObjectNotFound), true},
		{"reference not found", plumbing.ErrReferenceNotFound, true},
		{"remote config lost", git.ErrRemoteNotFound, true},
		{"repository gone", git.ErrRepositoryNotExists, true},
		{"unopenable repo", fmt.Errorf("open repo: %w: %w", errLocalRepoUnusable, git.ErrRepositoryNotExists), true},
		{"unreadable head", fmt.Errorf("head: %w: %w", errLocalRepoUnusable, plumbing.ErrReferenceNotFound), true},
		{
			"after fetch",
			fmt.Errorf("remote branch: %w", afterFetch(plumbing.ErrReferenceNotFound)),
			false,
		},
		{
			"after fetch reset failure",
			fmt.Errorf("reset: %w", afterFetch(transport.ErrEmptyRemoteRepository)),
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pullFailureNeedsReclone(tt.err); got != tt.want {
				t.Errorf("pullFailureNeedsReclone(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestRemoteURLDiffers(t *testing.T) {
	tests := []struct {
		name       string
		persisted  string
		configured string
		want       bool
	}{
		{"identical", "/tmp/bare", "/tmp/bare", false},
		{"identical scp style", "git@github.com:o/r.git", "git@github.com:o/r.git", false},
		{"https credentials stripped", "https://u:p@host/o/r.git", "https://host/o/r.git", false},
		{"moved host", "https://old-host/o/r.git", "https://new-host/o/r.git", true},
		{"moved path", "https://host/o/old.git", "https://host/o/new.git", true},
		{"scp style moved host", "git@old-host:o/r.git", "git@new-host:o/r.git", true},
		{"unparseable persisted", "git@host:o/r.git", "/srv/git/r.git", true},
		{"credential change only", "https://u:old@host/o/r.git", "https://u:new@host/o/r.git", false},
		{"bare question mark", "https://host/o/r.git?", "https://host/o/r.git", false},
		{"query", "https://host/o/r.git?x", "https://host/o/r.git", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := remoteURLDiffers(tt.persisted, tt.configured); got != tt.want {
				t.Errorf("remoteURLDiffers(%q, %q) = %v, want %v", tt.persisted, tt.configured, got, tt.want)
			}
		})
	}
}

// A corrected sync.repo must be adopted on the next fetch: the configured URL
// wins over the one persisted at clone time, with no re-clone and no loss of
// the checkout.
func TestCloneOrPull_AdoptsMovedRepoURL(t *testing.T) {
	repoA := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repoA, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")

	// repoB holds A's history plus a new commit, as a moved repository does.
	repoB := filepath.Join(t.TempDir(), "bareB")
	if _, err := git.PlainClone(repoB, true, &git.CloneOptions{URL: repoA}); err != nil {
		t.Fatalf("clone B: %v", err)
	}
	addCommitToBareRepo(t, repoB, "moved.txt", "moved\n")

	exp := setupGitopsTestTracer(t)
	changed, err := p.CloneOrPull(context.Background(), repoB, "master", destDir)
	if err != nil {
		t.Fatalf("pull from the moved repo: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after adopting the moved repo")
	}
	assertCheckoutServes(t, destDir, map[string]string{
		"README.md": "# test\n",
		"moved.txt": "moved\n",
	})
	assertMarker(t, destDir, "kept\n")

	overrode := false
	for _, s := range exp.GetSpans() {
		for _, a := range s.Attributes {
			if string(a.Key) == "gitops.remote_override" && a.Value.AsBool() {
				overrode = true
			}
		}
	}
	if !overrode {
		t.Error("expected the gitops.remote_override span attribute on a pull that adopted a new URL")
	}
}

// A moved repository with unrelated history also converges: the fetch succeeds
// against the configured URL and the hard reset adopts it.
func TestCloneOrPull_AdoptsUnrelatedHistory(t *testing.T) {
	repoA := newBareRepoWithCommit(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repoA, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	repoC := newBareRepoWithCommit(t)
	addCommitToBareRepo(t, repoC, "unrelated.txt", "different history\n")

	changed, err := p.CloneOrPull(context.Background(), repoC, "master", destDir)
	if err != nil {
		t.Fatalf("pull from unrelated history: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true after adopting unrelated history")
	}
	assertCheckoutServes(t, destDir, map[string]string{"unrelated.txt": "different history\n"})
}

// Credentials persisted in .git/config are never forwarded to a different
// configured URL: the override carries the configured URL and the configured
// auth only.
func TestCloneOrPull_PersistedCredentialsNotForwarded(t *testing.T) {
	const secret = "OLDSECRET"

	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}

	repoA := newBareRepoWithCommit(t)
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repoA, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}
	writeMarker(t, destDir, "kept\n")
	// An old clone whose only credentials live in .git/config.
	setOriginURL(t, destDir, "https://x-access-token:"+secret+"@127.0.0.1:1/o/r.git")

	var sawRequest bool
	var leaked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRequest = true
		if strings.Contains(r.Header.Get("Authorization"), secret) || strings.Contains(r.URL.String(), secret) {
			leaked = r.Header.Get("Authorization") + " " + r.URL.String()
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	configured := srv.URL + "/o/r.git"

	_, err = p.CloneOrPull(context.Background(), configured, "master", destDir)
	if err == nil {
		t.Fatal("expected the failing fetch to be reported")
	}
	if !sawRequest {
		t.Fatal("expected the fetch to be issued against the configured URL")
	}
	if leaked != "" {
		t.Fatalf("persisted credentials were forwarded to the configured remote: %q", leaked)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked the persisted credential: %v", err)
	}
	logs := buf.String()
	// The configured URL here is http://, so the saved credential is ignored and
	// the operator is told so. Advising BLOGFLOW_GIT_TOKEN would be wrong on an
	// unencrypted transport: config validation refuses a token with http:// and
	// the next start would fail.
	if !strings.Contains(logs, "ignoring credentials saved in .git/config") {
		t.Errorf("expected the ignoring-credentials warning, got: %s", logs)
	}
	if strings.Contains(logs, "NOT sent to it") || strings.Contains(logs, "set BLOGFLOW_GIT_TOKEN") {
		t.Errorf("the token advice must not be given for an unencrypted configured URL, got: %s", logs)
	}
	if strings.Contains(logs, secret) {
		t.Fatalf("logs leaked the persisted credential")
	}
	assertMarker(t, destDir, "kept\n")
}

// When the configured URL matches the persisted one, nothing is overridden, so
// a clone that keeps its credentials only in .git/config keeps working.
func TestCloneOrPull_EqualURLsNotOverridden(t *testing.T) {
	exp := setupGitopsTestTracer(t)

	repoA := newBareRepoWithCommit(t)
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, nil)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repoA, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	// Same destination, with userinfo persisted (an old clone): the URLs are
	// equal once credentials are stripped, so the persisted one is used.
	setOriginURL(t, destDir, "file://user:pa%24%24@"+repoA)
	configured := "file://" + repoA

	exp.Reset()
	changed, err := p.CloneOrPull(context.Background(), configured, "master", destDir)
	if err != nil {
		t.Fatalf("fetch from the persisted URL must still work: %v", err)
	}
	if changed {
		t.Fatal("expected changed=false, the checkout is already up to date")
	}
	for _, s := range exp.GetSpans() {
		for _, a := range s.Attributes {
			if string(a.Key) == "gitops.remote_override" {
				t.Fatalf("expected no override when the URLs are equal, got attribute %v", a.Value)
			}
		}
	}
}

// A credential in a configured URL must not reach errors, span data or logs.
func TestCloneOrPull_SSHURLCredentialRedacted(t *testing.T) {
	const secret = "SECRET"

	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	exp := setupGitopsTestTracer(t)

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
	if err != nil {
		t.Fatalf("new puller: %v", err)
	}
	repoA := newBareRepoWithCommit(t)
	destDir := filepath.Join(t.TempDir(), "content")
	if _, err := p.CloneOrPull(context.Background(), repoA, "master", destDir); err != nil {
		t.Fatalf("initial clone: %v", err)
	}

	exp.Reset()
	_, err = p.CloneOrPull(context.Background(), "ssh://git:"+secret+"@127.0.0.1:1/r.git", "master", destDir)
	if err == nil {
		t.Fatal("expected the unreachable ssh remote to fail")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked the credential: %v", err)
	}
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("logs leaked the credential")
	}
	for _, s := range exp.GetSpans() {
		if strings.Contains(s.Status.Description, secret) {
			t.Fatalf("span %q status leaked the credential: %q", s.Name, s.Status.Description)
		}
		for _, ev := range s.Events {
			for _, a := range ev.Attributes {
				if strings.Contains(a.Value.String(), secret) {
					t.Fatalf("span %q event leaked the credential: %q", s.Name, a.Value.String())
				}
			}
		}
	}
}

func TestIsNoSpace(t *testing.T) {
	if !isNoSpace(&os.PathError{Op: "write", Path: "/content", Err: syscall.ENOSPC}) {
		t.Error("expected a wrapped ENOSPC to be detected")
	}
	if !isNoSpace(fmt.Errorf("clone: %w", &os.PathError{Op: "write", Path: "/content", Err: syscall.ENOSPC})) {
		t.Error("expected a doubly wrapped ENOSPC to be detected")
	}
	if isNoSpace(errors.New("boom")) {
		t.Error("expected a plain error not to be reported as ENOSPC")
	}
}

// testAuthor is the commit identity the git helpers use: go-git requires an
// explicit author when the machine has no git identity (as on CI).
func testAuthor() *object.Signature {
	return &object.Signature{Name: "test", Email: "test@test.com", When: time.Now()}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// T-i: the redaction point at the top of pull()'s deferred function keeps a
// credential out of everything a failed sync exposes. The fetch error is injected
// so the test can prove the secret really is present before redaction — no
// reachable go-git error echoes URL userinfo, so a test driven through the real
// transport would be vacuous.
func TestCloneOrPull_RedactsInjectedCredentialError(t *testing.T) {
	const secret = "INJECTEDSECRET"
	repoURLWithSecret := "https://x-access-token:" + secret + "@127.0.0.1:1/o/r.git"

	tests := []struct {
		name       string
		injected   error
		wantKept   bool
		wantWarned bool
	}{
		{
			name:     "unrepairable transport error",
			injected: fmt.Errorf("fetch %s: %w", repoURLWithSecret, transport.ErrRepositoryNotFound),
			wantKept: true,
		},
		{
			name:       "repairable local error",
			injected:   fmt.Errorf("fetch %s: %w", repoURLWithSecret, plumbing.ErrObjectNotFound),
			wantWarned: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			exp := setupGitopsTestTracer(t)

			repo := newBareRepoWithCommit(t)
			p, err := NewPuller(&AuthConfig{Method: AuthNone}, logger)
			if err != nil {
				t.Fatalf("new puller: %v", err)
			}
			destDir := filepath.Join(t.TempDir(), "content")
			if _, err := p.CloneOrPull(context.Background(), repo, "master", destDir); err != nil {
				t.Fatalf("initial clone: %v", err)
			}
			writeMarker(t, destDir, "kept\n")

			// The injected error must contain the secret, or this test proves
			// nothing about redaction.
			if !strings.Contains(tt.injected.Error(), secret) {
				t.Fatalf("test setup: injected error does not carry the secret: %v", tt.injected)
			}

			orig := pullFetch
			pullFetch = func(*git.Repository, context.Context, *git.FetchOptions) error { return tt.injected }
			defer func() { pullFetch = orig }()

			exp.Reset()
			// The configured URL is reachable; only the injected fetch error carries
			// the credential, so anything that leaks it leaked it from there.
			changed, err := p.CloneOrPull(context.Background(), repo, "master", destDir)

			switch {
			case tt.wantKept:
				if err == nil {
					t.Fatal("expected the failed pull to be reported")
				}
				if !errors.Is(err, errCheckoutKept) {
					t.Fatalf("expected the checkout to be kept, got: %v", err)
				}
				if changed {
					t.Fatal("expected changed=false")
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("returned error leaked the credential: %v", err)
				}
				assertMarker(t, destDir, "kept\n")
			case tt.wantWarned:
				// The error is repairable, so the re-clone runs (against the real
				// remote) and succeeds; the Warn log is the observable.
				if err != nil {
					t.Fatalf("expected the re-clone to succeed: %v", err)
				}
				if !strings.Contains(logs.String(), "re-cloning") {
					t.Fatalf("expected the re-clone warning, got: %s", logs.String())
				}
			}

			if strings.Contains(logs.String(), secret) {
				t.Fatalf("logs leaked the credential:\n%s", logs.String())
			}
			spans := exp.GetSpans()
			if len(spans) == 0 {
				t.Fatal("expected spans to be exported")
			}
			seen := map[string]bool{}
			for _, s := range spans {
				seen[s.Name] = true
				if strings.Contains(s.Status.Description, secret) {
					t.Errorf("span %q status leaked the credential: %q", s.Name, s.Status.Description)
				}
				for _, ev := range s.Events {
					for _, a := range ev.Attributes {
						if strings.Contains(a.Value.String(), secret) {
							t.Errorf("span %q event %q leaked the credential: %q", s.Name, ev.Name, a.Value.String())
						}
					}
					if strings.Contains(ev.Name, secret) {
						t.Errorf("span %q event name leaked the credential: %q", s.Name, ev.Name)
					}
				}
				for _, a := range s.Attributes {
					if strings.Contains(a.Value.String(), secret) {
						t.Errorf("span %q attribute %q leaked the credential: %q", s.Name, a.Key, a.Value.String())
					}
				}
			}
			if !seen["gitops.CloneOrPull"] || !seen["gitops.pull"] {
				t.Fatalf("expected both spans, got: %v", seen)
			}
		})
	}
}
