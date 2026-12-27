package gitops

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// tree maps a path to its content. A value "->x" is a symlink to x, and
// "submodule" or "submodule:2" is a gitlink. A "raw:" path is one root entry,
// whatever the name.
type tree map[string]string

// commitTree stores files as a commit on branch and returns its hash. It needs
// no worktree, so it works on a bare upstream and on a checkout alike.
func commitTree(t testing.TB, repo *git.Repository, branch string, files tree) plumbing.Hash {
	t.Helper()
	store := func(typ plumbing.ObjectType, enc func(plumbing.EncodedObject) error) plumbing.Hash {
		o := repo.Storer.NewEncodedObject()
		o.SetType(typ)
		must(t, enc(o))
		h, err := repo.Storer.SetEncodedObject(o)
		must(t, err)
		return h
	}
	var write func(tree) plumbing.Hash
	write = func(files tree) plumbing.Hash {
		var entries []object.TreeEntry
		dirs := map[string]tree{}
		for name, content := range files {
			name, raw := strings.CutPrefix(name, "raw:")
			if dir, rest, ok := strings.Cut(name, "/"); ok && !raw {
				if dirs[dir] == nil {
					dirs[dir] = tree{}
				}
				dirs[dir][rest] = content
				continue
			}
			mode := filemode.Regular
			if target, ok := strings.CutPrefix(content, "->"); ok {
				mode, content = filemode.Symlink, target
			}
			if n, ok := strings.CutPrefix(content, "submodule"); ok {
				entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Submodule, Hash: plumbing.NewHash(strings.Repeat("1", 39) + strings.TrimPrefix(n+":1", ":")[:1])})
				continue
			}
			blob := store(plumbing.BlobObject, func(o plumbing.EncodedObject) error {
				w, err := o.Writer()
				if err == nil {
					_, err = io.WriteString(w, content)
				}
				return err
			})
			entries = append(entries, object.TreeEntry{Name: name, Mode: mode, Hash: blob})
		}
		for name, sub := range dirs {
			entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: write(sub)})
		}
		sort.Sort(object.TreeEntrySorter(entries))
		// By hand: object.Tree refuses to encode some names.
		return store(plumbing.TreeObject, func(o plumbing.EncodedObject) error {
			w, err := o.Writer()
			for _, e := range entries {
				if err == nil {
					_, err = fmt.Fprintf(w, "%o %s\x00%s", e.Mode, e.Name, e.Hash[:])
				}
			}
			return err
		})
	}
	commit := &object.Commit{Author: *testAuthor(), Committer: *testAuthor(), Message: "c", TreeHash: write(files)}
	hash := store(plumbing.CommitObject, commit.Encode)
	must(t, repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), hash)))
	return hash
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newRepo(t testing.TB, dir string, bare bool) *git.Repository {
	t.Helper()
	repo, err := git.PlainInit(dir, bare)
	must(t, err)
	return repo
}

// diskFiles returns what a checkout holds outside .git.
func diskFiles(t testing.TB, dir string) tree {
	t.Helper()
	got := tree{}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if target, linkErr := os.Readlink(p); linkErr == nil {
			got[rel] = "->" + target
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a temp dir
		got[rel] = string(b)
		return err
	}))
	return got
}

// within limits files to what a checkout with these sparse dirs must hold.
func within(files tree, dirs []string) tree {
	got := tree{}
	for name, content := range files {
		if len(dirs) == 0 || slices.ContainsFunc(dirs, func(d string) bool { return name == d || strings.HasPrefix(name, d+"/") }) {
			got[name] = content
		}
	}
	return got
}

func loggedPuller(t testing.TB, depth int, dirs ...string) (*Puller, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	p, err := NewPuller(nil, loggerTo(logs))
	must(t, err)
	p.depth, p.SparseDirs = depth, dirs
	return p, logs
}

func loggerTo(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }

// pull runs one CloneOrPull and reports whether it says that something changed.
func pull(t testing.TB, p *Puller, url, branch, dest string) bool {
	t.Helper()
	changed, err := p.CloneOrPull(context.Background(), url, branch, dest)
	must(t, err)
	return changed
}

// failReset replaces the reset: it moves HEAD, as go-git does first, and then
// ends with fail until the test restores it.
func failReset(t *testing.T, fail func() error) (restore func()) {
	t.Helper()
	real := resetWorktree
	restore = func() { resetWorktree = real }
	t.Cleanup(restore)
	resetWorktree = func(wt *git.Worktree, opts *git.ResetOptions, _ []string) error {
		must(t, wt.Reset(&git.ResetOptions{Commit: opts.Commit, Mode: git.SoftReset}))
		return fail()
	}
	return restore
}

// randomTree draws from few names, so that files, directories and sparse
// entries collide.
func randomTree(r *rand.Rand) tree {
	names := []string{"posts", "docs", "en", "a", "readme.md", "posts-old"}
	files := tree{}
	for k := r.Intn(9); k >= 0; k-- {
		var parts []string
		for d := r.Intn(3); d >= 0; d-- {
			parts = append(parts, names[r.Intn(len(names))])
		}
		name, clash := strings.Join(parts, "/"), false
		for other := range files {
			clash = clash || other == name || strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/")
		}
		if !clash {
			files[name] = []string{"0", "1", "2", "->a", "->../docs", "submodule"}[r.Intn(6)]
		}
	}
	return files
}
