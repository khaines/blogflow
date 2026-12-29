package gitops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// syncedState is the commit a checkout was last made to match; zero: untrusted.
type syncedState struct {
	dest, branch string
	hash         plumbing.Hash
}

// resetWorktree runs one hard reset. It is a seam like pullFetch.
var resetWorktree = func(wt *git.Worktree, opts *git.ResetOptions, dirs []string) error {
	return wt.ResetSparsely(opts, dirs)
}

// resetCheckout switches the checkout in dir to branch if needed, makes it match
// hash, limited to SparseDirs, and only then trusts it. Callers hold p.mu.
func (p *Puller) resetCheckout(span trace.Span, repo *git.Repository, dir, branch string, hash plumbing.Hash) error {
	// Before anything is written: HEAD must not move to a commit that is not there.
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return fmt.Errorf("commit %s: %w", hash, err)
	}
	// go-git takes a missing tree for the end, and deletes every file after it.
	if err := checkTrees(repo.Storer, commit.TreeHash, map[plumbing.Hash]bool{}); err != nil {
		return err
	}
	head, err := repo.Reference(plumbing.HEAD, false)
	if err != nil {
		return err
	}
	p.saveBranch(repo, dir, branch)

	ref := plumbing.NewBranchReferenceName(branch)
	if head.Target() != ref {
		from := head.Target().Short()
		if head.Type() == plumbing.HashReference {
			from = "detached HEAD"
		}
		// The branch first: a HEAD that names a missing ref is unreadable.
		if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, hash)); err != nil {
			return err
		}
		if err := repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref)); err != nil {
			return err
		}
		// HEAD names the new branch from here on, so this cannot repeat.
		p.logger.Warn("sync.branch changed, switching the checkout", "from", from, "to", branch)
		span.SetAttributes(attribute.String("gitops.branch_switched_from", from))
	}

	if err := p.prepareIndex(repo, dir); err != nil {
		return err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	// go-git reads the .gitmodules on disk before it writes: a broken one stops
	// every reset, and one that lists a directory can keep its files.
	if err := vfs.removeAll(filepath.Join(dir, ".gitmodules")); err != nil {
		return err
	}
	// The last line before the reset: it tells a slow reset from a slow fetch.
	p.logger.Info("fetch complete, resetting the checkout", "dest", dir, "branch", branch, "commit", hash.String())
	// The index first: go-git checks the names of the new entries while it builds it.
	if err := wt.ResetSparsely(&git.ResetOptions{Commit: hash, Mode: git.MixedReset}, p.SparseDirs); err != nil {
		return err
	}
	// go-git cannot replace every type of entry by another one. A failure here
	// must not stop the reset, which may not need that entry gone; if go-git has to
	// delete it too, the reset fails there.
	left, cleanErr := p.cleanCheckout(repo, dir)
	err = resetWorktree(wt, &git.ResetOptions{Commit: hash, Mode: git.HardReset}, p.SparseDirs)
	if len(p.SparseDirs) > 0 {
		// go-git writes "posts-old" for "posts" too, also when it then fails.
		left, cleanErr = p.cleanCheckout(repo, dir)
	}
	if err != nil || cleanErr != nil {
		if all := errors.Join(left, cleanErr); all != nil {
			err = errors.Join(err, fmt.Errorf("cleanup: %w", all))
		}
		return err
	}
	if left != nil {
		// Not trusted, so the next sync tries again.
		return &leftoverError{fmt.Errorf("cleanup: %w", left)}
	}
	p.synced = syncedState{dest: dir, branch: branch, hash: hash}
	return nil
}

// leftoverError: the commit's files are in place; other entries stay.
type leftoverError struct{ error }

func (e *leftoverError) Unwrap() error { return e.error }

// acceptLeftovers logs a leftoverError and returns nil. Not for a staging dir.
func (p *Puller) acceptLeftovers(span trace.Span, dir string, err error) error {
	var left *leftoverError
	if !errors.As(err, &left) {
		return err
	}
	err = redactError(err)
	p.logger.Error("content sync: the content directory is updated, but BlogFlow could not remove the entries that the error names — the site can still show them; BlogFlow tries again at the next pull (with watch or sidecar, at the next start)",
		"action", "cleanup_incomplete", "dest", dir, "error", err)
	span.RecordError(err)
	span.SetAttributes(attribute.Bool("gitops.leftovers", true))
	return nil
}

// checkTrees reports a tree below hash that is not in the object store.
func checkTrees(s storer.EncodedObjectStorer, hash plumbing.Hash, seen map[plumbing.Hash]bool) error {
	if seen[hash] {
		return nil
	}
	seen[hash] = true
	t, err := object.GetTree(s, hash)
	if err != nil {
		return fmt.Errorf("tree %s: %w", hash, err)
	}
	for _, e := range t.Entries {
		if e.Mode == filemode.Dir {
			if err := checkTrees(s, e.Hash, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// prepareIndex clears every skip mark, which go-git never does, and deletes an
// index that cannot be decoded. The reset then sets the marks and rebuilds it.
func (p *Puller) prepareIndex(repo *git.Repository, dir string) error {
	idx, err := repo.Storer.Index()
	if err != nil {
		// A permission or I/O error says nothing about the content of the file.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return err
		}
		p.indexRebuildWarn.Do(func() {
			p.logger.Warn("the git index cannot be read, rebuilding it", "dest", dir, "error", err)
		})
		return vfs.remove(filepath.Join(dir, ".git", "index"))
	}
	marked := false
	for _, e := range idx.Entries {
		marked = marked || e.SkipWorktree
		e.SkipWorktree = false
	}
	if !marked {
		return nil
	}
	return repo.Storer.SetIndex(idx)
}

// saveBranch makes the saved refspec name branch, as a clone would. Only v0.6.0
// and older fetch by it, so a failure is only reported.
func (p *Puller) saveBranch(repo *git.Repository, dir, branch string) {
	ref := plumbing.NewBranchReferenceName(branch)
	tracking := plumbing.NewRemoteReferenceName("origin", branch)
	covers := func(rs gitconfig.RefSpec) bool { return rs.Match(ref) && rs.Dst(ref) == tracking }

	err := func() error {
		cfg, err := repo.Config()
		if err != nil {
			return err
		}
		rc, ok := cfg.Remotes["origin"]
		if !ok || slices.ContainsFunc(rc.Fetch, covers) {
			return nil
		}
		// The old remote ref goes first. Left behind, it would let an older
		// version reset to it after sync.branch is set back.
		for _, rs := range rc.Fetch {
			if src := plumbing.ReferenceName(rs.Src()); src.IsBranch() && !rs.IsWildcard() {
				if err := repo.Storer.RemoveReference(rs.Dst(src)); err != nil {
					return err
				}
			}
		}
		// A new entry with the url lines only: go-git reads pushurl lines into
		// the URLs, and would write a credential in one back as a url line.
		cfg.Remotes["origin"] = &gitconfig.RemoteConfig{
			Name:  "origin",
			URLs:  cfg.Raw.Section("remote").Subsection("origin").Options.GetAll("url"),
			Fetch: []gitconfig.RefSpec{fetchRefSpec(branch)},
		}
		return repo.SetConfig(cfg)
	}()
	if err != nil {
		p.branchSaveWarn.Do(func() {
			p.logger.Warn("could not save sync.branch in .git/config; v0.6.0 and older would not follow this branch",
				"dest", dir, "error", redactError(err))
		})
	}
}

// fetchRefSpec is the refspec that a single-branch clone of branch saves.
func fetchRefSpec(branch string) gitconfig.RefSpec {
	return gitconfig.RefSpec("+refs/heads/" + branch + ":refs/remotes/origin/" + branch)
}

// cleanCheckout removes what stands where the index has another type of entry.
// With SparseDirs it also removes everything that is not an unmarked file of the
// set, a directory above one or the directory of a submodule in it. The names to
// remove come from the disk, never the index; symlinks are not followed. At the
// top level .git, in any case, and the reserved namespace stay. It goes on after
// a failure. left holds failed removals only; unread says that it could not
// look. Both are bounded: a message names at most maxCleanupEntriesNamed of the
// failures plus the total, so thousands of failures cost no megabyte message
// and no seconds of joining (#512).
func (p *Puller) cleanCheckout(repo *git.Repository, destPath string) (left, unread error) {
	idx, err := repo.Storer.Index()
	if err != nil {
		return nil, err
	}
	sparse := len(p.SparseDirs) > 0
	inSet := func(name string) bool {
		return !sparse || slices.ContainsFunc(p.SparseDirs, func(d string) bool {
			return name == d || strings.HasPrefix(name, d+"/")
		})
	}
	files, parents := map[string]bool{}, map[string]bool{}
	for _, e := range idx.Entries {
		if e.SkipWorktree || !inSet(e.Name) {
			continue
		}
		if e.Mode == filemode.Submodule {
			// A directory, never checked out here.
			parents[e.Name] = true
		} else {
			files[e.Name] = true
		}
		for d := path.Dir(e.Name); d != "." && d != "/"; d = path.Dir(d) {
			parents[d] = true
		}
	}

	var leftErrs, unreadErrs []error
	var clean func(rel string)
	clean = func(rel string) {
		entries, err := os.ReadDir(filepath.Join(destPath, rel))
		if err != nil {
			unreadErrs = append(unreadErrs, fmt.Errorf("read %s: %w", filepath.Join(destPath, rel), err))
		}
		for _, e := range entries {
			if rel == "" && (strings.EqualFold(e.Name(), ".git") || hasReservedPrefix(e.Name())) {
				continue
			}
			name := path.Join(rel, e.Name())
			// IsDir is what Lstat says: false for a symlink to a directory.
			switch {
			case e.IsDir() && parents[name]:
				clean(name)
			case !e.IsDir() && files[name]:
			case !sparse && !files[name] && !parents[name]:
				// Not in the index: left to the reset.
			default:
				if err := vfs.removeAll(filepath.Join(destPath, name)); err != nil {
					leftErrs = append(leftErrs, fmt.Errorf("remove %s: %w", name, err))
				}
			}
		}
	}
	clean("")
	return boundedCleanupErrors(leftErrs), boundedCleanupErrors(unreadErrs)
}

// maxCleanupEntriesNamed is how many cleanup failures a message names; the
// rest are counted. A mount point or one bad folder gives a single error;
// thousands of failures must not build a megabyte message, or spend seconds
// joining them one at a time (#512).
const maxCleanupEntriesNamed = 5

// boundedCleanupErrors stores at most maxCleanupEntriesNamed of the collected
// failures and the total, so building and rendering the message stay cheap
// however many entries failed. An empty list is nil.
func boundedCleanupErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	shown := errs
	if len(shown) > maxCleanupEntriesNamed {
		shown = shown[:maxCleanupEntriesNamed]
	}

	return &boundedCleanupError{shown: shown, total: len(errs)}
}

type boundedCleanupError struct {
	shown []error
	total int
}

func (e *boundedCleanupError) Error() string {
	parts := make([]string, 0, len(e.shown))
	for _, err := range e.shown {
		parts = append(parts, err.Error())
	}
	msg := strings.Join(parts, "; ")
	if more := e.total - len(e.shown); more > 0 {
		msg += fmt.Sprintf("; and %d more", more)
	}

	return msg
}

// Unwrap keeps errors.Is and errors.As working over the named failures.
func (e *boundedCleanupError) Unwrap() []error { return e.shown }

// markSynced trusts a complete clone, or resets it first if the directory held
// files: a clone keeps them, and one may be a post that was removed since.
func (p *Puller) markSynced(span trace.Span, destPath, branch string, hadFiles bool) error {
	repo, err := git.PlainOpen(destPath)
	if err != nil {
		return nil
	}
	ref, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", branch), true)
	if err != nil {
		return nil
	}
	if hadFiles {
		if err := p.resetCheckout(span, repo, destPath, branch, ref.Hash()); err != nil {
			return fmt.Errorf("gitops: reset %s: %w", destPath, err)
		}
		return nil
	}
	p.synced = syncedState{dest: destPath, branch: branch, hash: ref.Hash()}
	return nil
}
