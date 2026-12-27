package gitops

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport/client"
)

// recordDials replaces go-git's transports with ones that only note the protocol.
func recordDials(t *testing.T) (dialled func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	for _, name := range []string{"https", "http", "ssh", "git", "file"} {
		prev, had := client.Protocols[name]
		client.InstallProtocol(name, recordingTransport{name: name, record: func(proto string) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, proto)
		}})
		t.Cleanup(func() {
			if had {
				client.InstallProtocol(name, prev)
				return
			}
			delete(client.Protocols, name)
		})
	}

	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := slices.Clone(seen)
		seen = nil
		return got
	}
}

// allFiles is everything under dir, .git included.
func allFiles(t *testing.T, dir string) tree {
	t.Helper()
	got := tree{}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			got[p] = "directory"
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a temp dir
		got[p] = string(b)
		return err
	}))
	return got
}

// A URL that would send a credential unencrypted, has a query or a fragment or
// cannot be read is refused before a file changes or a connection opens, and no
// part of it reaches the error, the log or a span. Not parallel: it installs
// process-wide transports and a tracer.
func TestCloneOrPull_RefusesURL(t *testing.T) {
	const mark = "MARKq7"
	template := filepath.Join(t.TempDir(), "template")
	seedCheckout(t, template) // before the transports are replaced
	dialled := recordDials(t)
	exporter := setupGitopsTestTracer(t)
	// checkout makes a content directory with what a sync would tidy away.
	checkout := func(t *testing.T, state string) string {
		t.Helper()
		dest := filepath.Join(t.TempDir(), "content")
		planted := []string{recloneStagingPrefix + "123/.git/x"}
		if state != "empty directory" {
			must(t, os.CopyFS(dest, os.DirFS(template)))
			planted = append(planted, ".git/objects/pack/tmp_pack_1234567890")
			if state == "broken checkout" {
				must(t, os.WriteFile(filepath.Join(dest, ".git", "HEAD"), []byte("junk"), 0o600))
			}
		}
		for _, name := range planted {
			path := filepath.Join(dest, name)
			must(t, os.MkdirAll(filepath.Dir(path), 0o750))
			must(t, os.WriteFile(path, []byte("x"), 0o600))
		}
		return dest
	}
	puller := func(t *testing.T, token bool, logs *syncBuffer) *Puller {
		t.Helper()
		auth := &AuthConfig{Method: AuthNone}
		if token {
			auth = &AuthConfig{Method: AuthToken, Token: "tok"}
		}
		p, err := NewPuller(auth, slogTo(logs))
		must(t, err)
		return p
	}
	// refused checks one call that must have been refused.
	refused := func(t *testing.T, dest string, before tree, text ...string) {
		t.Helper()
		if got := dialled(); len(got) != 0 {
			t.Errorf("dialled %v", got)
		}
		if !maps.Equal(before, allFiles(t, dest)) {
			t.Error("the content directory changed")
		}
		all := strings.Join(append(text, spanText(exporter)), "\n")
		exporter.Reset()
		if strings.Contains(all, mark) {
			t.Errorf("part of the URL is in:\n%s", all)
		}
	}

	rows := []struct {
		name, url string
		token     bool
	}{
		{"http with a password", "http://u:" + mark + "@h/r", false},
		{"git with a password", "git://u:" + mark + "@h/r", false},
		{"http with a token", "http://h/" + mark, true},
		{"git with a token", "git://h/" + mark, true},
		{"a query", "https://h/r?x=" + mark, false},
		{"a fragment", "https://h/r#" + mark, false},
		{"an encoded query", "https://h/r%3Fx=" + mark, false},
		{"a leading space", " https://h/" + mark, false},
		{"another scheme", "ftp://h/r%3Faccess_token=" + mark, false},
		{"both checks refuse it", "https://u:p@ss?" + mark + "@h/r", false},
	}
	for _, state := range []string{"empty directory", "checkout", "broken checkout"} {
		for _, row := range rows {
			t.Run(state+"/"+row.name, func(t *testing.T) {
				dest := checkout(t, state)
				before := allFiles(t, dest)
				logs := &syncBuffer{}
				changed, err := puller(t, row.token, logs).CloneOrPull(context.Background(), row.url, "master", dest)
				if changed || !errors.Is(err, ErrRepoURLRefused) {
					t.Fatalf("CloneOrPull = %v, %v; want ErrRepoURLRefused", changed, err)
				}
				refused(t, dest, before, err.Error(), logs.String())
			})
		}
	}

	// go-git would fetch from the saved origin, with the token.
	t.Run("an empty URL", func(t *testing.T) {
		dest := checkout(t, "checkout")
		setOrigin(t, dest, "http://h/r")
		before := allFiles(t, dest)
		_, err := puller(t, true, &syncBuffer{}).CloneOrPull(context.Background(), "", "master", dest)
		if !errors.Is(err, ErrRepoURLRefused) {
			t.Fatalf("err = %v, want ErrRepoURLRefused", err)
		}
		refused(t, dest, before)
	})

	t.Run("through the worker", func(t *testing.T) {
		dest := checkout(t, "checkout")
		before := allFiles(t, dest)
		logs := &syncBuffer{}
		w := newSyncWorker("webhook", func() error { return nil }, slogTo(logs), 0)
		w.SetPuller(puller(t, false, logs), "http://u:"+mark+"@h/r", "master", dest)
		w.runOnce(context.Background(), triggerWebhook)
		if !strings.Contains(logs.String(), ErrRepoURLRefused.Error()) {
			t.Errorf("no refusal in:\n%s", logs.String())
		}
		refused(t, dest, before, logs.String())
	})

	sshPuller := func(t *testing.T) *Puller {
		t.Helper()
		p, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: generateTempSSHKey(t)}, slog.New(slog.DiscardHandler))
		must(t, err)
		return p
	}
	// What is not refused reaches the transport.
	for _, row := range []struct {
		name, url, dials string
		token, ssh       bool
	}{
		{name: "http without a credential", url: "http://h/r", dials: "http"},
		{name: "git without a credential", url: "git://h/r", dials: "git"},
		{name: "https with a token", url: "https://h/r", token: true, dials: "https"},
		{name: "a local path with a token", url: "file:///nonexistent/r", token: true, dials: "file"},
		{name: "http with an SSH key", url: "http://h/r", ssh: true, dials: "http"},
	} {
		t.Run(row.name, func(t *testing.T) {
			p := puller(t, row.token, &syncBuffer{})
			if row.ssh {
				p = sshPuller(t)
			}
			_, err := p.CloneOrPull(context.Background(), row.url, "master", filepath.Join(t.TempDir(), "content"))
			if errors.Is(err, ErrRepoURLRefused) {
				t.Errorf("refused: %v", err)
			}
			if got := dialled(); !slices.Contains(got, row.dials) {
				t.Errorf("dialled %v, want %s", got, row.dials)
			}
		})
	}
}
