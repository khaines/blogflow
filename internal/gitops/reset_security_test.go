package gitops

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
)

// TestPull_HostileTreesDoNotStick: a commit that breaks a reset, or that asks
// for files outside the checkout, must not stop the sync once it is fixed.
func TestPull_HostileTreesDoNotStick(t *testing.T) {
	modules := "[submodule \"posts/old\"]\n\tpath = posts/old\n\turl = ../x.git\n"
	cases := []struct {
		name         string
		first, fixed tree
		fails        bool // the first commit cannot be checked out
	}{
		{"malformed .gitmodules", tree{".gitmodules": "[[[", "posts/old/o.md": "o"}, tree{}, false},
		{".gitmodules is a directory", tree{".gitmodules/x": "x", "posts/old/o.md": "o"}, tree{}, false},
		{
			"listed directory becomes a submodule",
			tree{".gitmodules": modules, "posts/old/o.md": "o"},
			tree{".gitmodules": modules, "posts/old": "submodule"},
			false,
		},
		{".GIT", tree{".GIT/x": "evil"}, tree{}, true},
		{"nested .git", tree{"posts/.git/x": "evil"}, tree{}, true},
		{"dot dot", tree{"..": "evil"}, tree{}, true},
		{"dot dot path", tree{"../x": "evil"}, tree{}, true},
		{"submodule named .", tree{"raw:.": "submodule"}, tree{}, true},
		{"submodule named /", tree{"raw:/": "submodule"}, tree{}, true},
	}
	for _, index := range []string{"", "missing", "zeroed"} {
		for _, tc := range cases {
			dirs := []string{"posts"}
			if index == "" {
				dirs = nil
			}
			t.Run(strings.Join([]string{index, tc.name}, " "), func(t *testing.T) {
				up, url, dest, p := upstreamAndCheckout(t, tree{"posts/gone.md": "g"}, 1, dirs...)
				first := maps.Clone(tc.first)
				first["posts/gone.md"] = "g"
				commitTree(t, up, "main", first)
				switch path := filepath.Join(dest, ".git", "index"); index {
				case "missing":
					must(t, os.Remove(path))
				case "zeroed":
					must(t, os.WriteFile(path, make([]byte, 64), 0o600))
				}
				for range 2 {
					_, err := p.CloneOrPull(context.Background(), url, "main", dest)
					if (err != nil) != tc.fails {
						t.Fatalf("err = %v, want an error: %v", err, tc.fails)
					}
					if tc.fails && diskFiles(t, dest)["posts/gone.md"] != "g" {
						t.Error("an old file is gone")
					}
					p.synced = syncedState{} // as after a restart
				}
				if beside := diskFiles(t, filepath.Dir(dest)); beside["x"] != "" {
					t.Errorf("written outside the checkout: %v", beside)
				}
				commitTree(t, up, "main", tc.fixed)
				pull(t, p, url, "main", dest)
				for name := range diskFiles(t, dest) {
					if name != ".gitmodules" {
						t.Errorf("%s is still there", name)
					}
				}
			})
		}
	}
}

// TestCloneOrPull_RefusesWhatIsNotABranch: "*" would be a wildcard refspec.
func TestCloneOrPull_RefusesWhatIsNotABranch(t *testing.T) {
	_, url, dest, p := upstreamAndCheckout(t, tree{"a": "a"}, 1)
	fetched := false
	real := pullFetch
	t.Cleanup(func() { pullFetch = real })
	pullFetch = func(*git.Repository, context.Context, *git.FetchOptions) error {
		fetched = true
		return git.NoErrAlreadyUpToDate
	}
	for _, branch := range []string{"*", "a:b", "../x", "-x", "", "a\nb"} {
		_, err := p.CloneOrPull(context.Background(), url, branch, dest)
		if err == nil || !strings.Contains(err.Error(), "check sync.branch") || fetched {
			t.Errorf("%q: err = %v, fetched = %v", branch, err, fetched)
		}
	}
}

// TestSaveBranch_WritesNoCredentialBack: go-git reads pushurl lines into the URLs.
func TestSaveBranch_WritesNoCredentialBack(t *testing.T) {
	const saved, clean = "https://u:s3cret@h/r.git", "https://h/r.git" //nolint:gosec // G101: a test value
	for _, token := range []bool{true, false} {
		dir := t.TempDir()
		repo := newRepo(t, dir, false)
		config := filepath.Join(dir, ".git", "config")
		lines := "[remote \"origin\"]\n\turl = " + saved + "\n\tfetch = +refs/heads/main:refs/remotes/origin/main\n"
		if token {
			lines += "\tpushurl = " + saved + "\n"
		}
		writeTestFile(t, config, lines)
		p, _ := loggedPuller(t, 1)
		if token {
			p.auth = &http.BasicAuth{Username: "x", Password: "y"}
			p.writeSavedRemotes(repo, planSavedRemote(saved, clean, true), dir)
		}
		p.saveBranch(repo, dir, "other")
		b, err := os.ReadFile(config) //nolint:gosec // G304: a temp dir
		must(t, err)
		if !strings.Contains(string(b), fetchRefSpec("other").String()) {
			t.Fatalf("refspec not saved:\n%s", b)
		}
		var inURL bool
		for _, line := range strings.Split(string(b), "\n") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "url = "); ok {
				inURL = inURL || strings.Contains(value, "s3cret")
			}
		}
		// Without a token, the url line holds the only credential there is.
		if inURL == token {
			t.Errorf("token %v: credential in a url line = %v:\n%s", token, inURL, b)
		}
	}
}
