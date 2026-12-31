package gitops

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/storer"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/net/proxy"
)

// fakeSSH is an SSH git server that stops answering at a chosen stage:
// "accept", "banner", "channel", "exec-request", "exec-reply", "refuse" (exec
// refused) or "serve" (git upload-pack of repo).
type fakeSSH struct {
	addr          string
	key           ssh.PublicKey
	reached       atomic.Bool   // the stage was reached
	auths         atomic.Int64  // authentication attempts
	closed        chan struct{} // the client closed a connection
	done          chan struct{} // closed when the accept loop returns
	lastAcceptErr atomic.Value  // last transient Accept error (string), for the guard text (#544)
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func startFakeSSH(t *testing.T, stage, repo string) *fakeSSH {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return startFakeSSHOn(t, l, stage, repo)
}

// startFakeSSHOn runs the fake SSH server on l, split out so a test can supply its own listener (#544).
func startFakeSSHOn(t *testing.T, l net.Listener, stage, repo string) *fakeSSH {
	t.Helper()
	signer := newSigner(t)
	f := &fakeSSH{key: signer.PublicKey(), closed: make(chan struct{}, 8), done: make(chan struct{})}
	f.lastAcceptErr.Store("")
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		f.auths.Add(1)
		return nil, nil
	}}
	cfg.AddHostKey(signer)

	f.addr = l.Addr().String()
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		defer close(f.done)
		acceptConns(l,
			func(c net.Conn) {
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
				go f.serve(c, cfg, stage, repo)
			},
			func(err error) { f.lastAcceptErr.Store(err.Error()) },
		)
	}()
	return f
}

// acceptConns accepts from l until the listener closes, calling onConn per
// connection; any non-net.ErrClosed error is retried with a small backoff rather
// than ending the loop (#544). Test-only: every listener is closed in t.Cleanup.
func acceptConns(l net.Listener, onConn func(net.Conn), onErr func(error)) {
	var backoff time.Duration
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			onErr(err)
			backoff = min(max(backoff*2, time.Millisecond), 20*time.Millisecond)
			time.Sleep(backoff)
			continue
		}
		backoff = 0
		onConn(c)
	}
}

func (f *fakeSSH) serve(c net.Conn, cfg *ssh.ServerConfig, stage, repo string) {
	defer func() { f.closed <- struct{}{} }()
	if stage == "accept" || stage == "banner" {
		if stage == "banner" {
			_, _ = io.WriteString(c, "SSH-2.0-fake\r\n")
		}
		f.reached.Store(true)
		_, _ = io.Copy(io.Discard, c)
		return
	}
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	go func() {
		for nc := range chans {
			if stage == "channel" {
				f.reached.Store(true)
				continue
			}
			ch, requests, err := nc.Accept()
			if err != nil {
				return
			}
			go f.session(ch, requests, stage, repo)
		}
	}()
	_ = conn.Wait()
}

func (f *fakeSSH) session(ch ssh.Channel, requests <-chan *ssh.Request, stage, repo string) {
	for r := range requests {
		if r.Type != "exec" || len(r.Payload) < 4+int(binary.BigEndian.Uint32(r.Payload)) {
			_ = r.Reply(false, nil)
			continue
		}
		f.reached.Store(true)
		if stage == "exec-request" {
			continue
		}
		_ = r.Reply(stage != "refuse", nil)
		if stage == "serve" {
			go func() {
				cmd := exec.Command("git", "upload-pack", repo) //nolint:gosec // G204: a temp dir of this test
				cmd.Stdin, cmd.Stdout = ch, ch
				status := []byte{0, 0, 0, 0}
				if cmd.Run() != nil {
					status[3] = 1
				}
				_, _ = ch.SendRequest("exit-status", false, status)
				_ = ch.Close()
			}()
		}
	}
}

// sshPuller returns a puller that uses a fresh client key.
func sshPuller(t *testing.T) *Puller {
	t.Helper()
	p, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: generateTempSSHKey(t)}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// anyHostKey is for the tests that are not about host keys.
func anyHostKey(p *Puller) *Puller {
	p.auth.(*gitssh.PublicKeys).HostKeyCallback = ssh.InsecureIgnoreHostKey() //nolint:gosec // G106: test server
	return p
}

func localCheckout(t *testing.T, bare string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "content")
	if _, err := git.PlainClone(dest, false, &git.CloneOptions{URL: bare}); err != nil {
		t.Fatal(err)
	}
	return dest
}

// syncWithin fails the test, and does not hang it, if the sync never returns.
func syncWithin(ctx context.Context, t *testing.T, p *Puller, url, dest string, max time.Duration) (bool, error) {
	t.Helper()
	type result struct {
		changed bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		changed, err := p.CloneOrPull(ctx, url, "master", dest)
		done <- result{changed, err}
	}()
	select {
	case r := <-done:
		return r.changed, r.err
	case <-time.After(max):
		t.Fatalf("the sync of %s did not return within %s", url, max)
		return false, nil
	}
}

func waitClosed(t *testing.T, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Error("the server never saw the connection close")
	}
}

func TestCloneOrPull_StalledServerEndsAtTheLimit(t *testing.T) {
	t.Parallel()

	bare := newBareRepoWithCommit(t)
	for _, stage := range []string{"accept", "banner", "channel", "exec-request", "exec-reply", "http"} {
		for _, op := range []string{"clone", "fetch"} {
			t.Run(stage+"/"+op, func(t *testing.T) {
				t.Parallel()

				var url string
				var p *Puller
				var closed chan struct{}
				reached := func() bool { return true }
				acceptErr := func() string { return "" }
				if stage == "http" {
					closed = make(chan struct{}, 8)
					srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
						<-r.Context().Done()
						closed <- struct{}{}
					}))
					t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
					url = srv.URL + "/x.git"
					p, _ = NewPuller(nil, slog.New(slog.DiscardHandler))
				} else {
					f := startFakeSSH(t, stage, "")
					url, closed, reached = "ssh://git@"+f.addr+"/x.git", f.closed, f.reached.Load
					acceptErr = func() string { s, _ := f.lastAcceptErr.Load().(string); return s }
					p = anyHostKey(sshPuller(t))
				}
				dest := filepath.Join(t.TempDir(), "content")
				if op == "fetch" {
					dest = localCheckout(t, bare)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_, err := syncWithin(ctx, t, p, url, dest, 20*time.Second)

				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "within its time limit") {
					t.Fatalf("want the time limit error, got: %v", err)
				}
				if op == "fetch" && !errors.Is(err, errCheckoutKept) {
					t.Errorf("want the checkout kept, got: %v", err)
				}
				if !reached() {
					t.Errorf("the server never reached the stage %q (accept loop: %v)", stage, acceptErr())
				}
				waitClosed(t, closed)
			})
		}
	}
}

func TestCloneOrPull_RefusedExecClosesTheConnection(t *testing.T) {
	t.Parallel()

	f := startFakeSSH(t, "refuse", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	_, err := syncWithin(ctx, t, anyHostKey(sshPuller(t)), "ssh://git@"+f.addr+"/x.git",
		filepath.Join(t.TempDir(), "content"), 20*time.Second)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the refusal, got: %v", err)
	}
	waitClosed(t, f.closed) // the caller's context still lives
}

// flakyListener fails its first Accept calls with a transient error, then delegates (#544).
type flakyListener struct {
	net.Listener
	fail int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fail > 0 {
		l.fail--
		return nil, errors.New("transient accept error")
	}
	return l.Listener.Accept()
}

// TestFakeSSH_AcceptSurvivesATransientError: the accept loop must retry transient
// Accept errors and still serve, not give up (#544).
func TestFakeSSH_AcceptSurvivesATransientError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := startFakeSSHOn(t, &flakyListener{Listener: l, fail: 2}, "accept", "")

	client, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !f.reached.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the accept loop gave up on the transient errors")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = client.Close()
	waitClosed(t, f.closed)
	if got, _ := f.lastAcceptErr.Load().(string); got != "transient accept error" {
		t.Fatalf("lastAcceptErr = %q, want the synthetic error %q", got, "transient accept error")
	}
	_ = l.Close()
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the accept loop did not end when the listener closed")
	}
}

func TestCloneOrPull_SSHHostKey(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	other := newSigner(t).PublicKey()

	for _, tt := range []struct {
		name    string
		known   func(f *fakeSSH) string
		wantErr string
	}{
		{"right key", func(f *fakeSSH) string { return knownhosts.Line([]string{f.addr}, f.key) }, ""},
		{"unknown host", func(*fakeSSH) string { return knownhosts.Line([]string{"other.invalid:22"}, other) }, "knownhosts: key is unknown"},
		{"mismatched key", func(f *fakeSSH) string { return knownhosts.Line([]string{f.addr}, other) }, "knownhosts: key mismatch"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := startFakeSSH(t, "serve", bare)
			known := filepath.Join(t.TempDir(), "known_hosts")
			if err := os.WriteFile(known, []byte(tt.known(f)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SSH_KNOWN_HOSTS", known)
			p := sshPuller(t)
			url := "ssh://git@" + f.addr + "/x.git"
			dest := filepath.Join(t.TempDir(), "content")
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			_, err := syncWithin(ctx, t, p, url, dest, 30*time.Second)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want %q, got: %v", tt.wantErr, err)
				}
				if n := f.auths.Load(); n != 0 {
					t.Errorf("the client authenticated %d times to a host it does not trust", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("clone: %v", err)
			}
			addCommitToBareRepo(t, bare, "second.md", "second\n")
			changed, err := syncWithin(ctx, t, p, url, dest, 30*time.Second)
			if err != nil || !changed {
				t.Fatalf("fetch: changed=%v err=%v", changed, err)
			}
			boundPulls.Range(func(id, _ any) bool { t.Errorf("pull %v was not released", id); return true })
			if _, err := os.Stat(filepath.Join(dest, "second.md")); err != nil {
				t.Error(err)
			}
			saved, err := os.ReadFile(filepath.Join(dest, ".git", "config")) //nolint:gosec // G304: test dir
			if err != nil || strings.Contains(string(saved), boundScheme) {
				t.Errorf(".git/config must not hold the private URL (err=%v):\n%s", err, saved)
			}
		})
	}
}

func TestBindSSH(t *testing.T) {
	t.Parallel()

	for url, bound := range map[string]bool{
		"ssh://git@host/x.git": true,
		"git@host:org/x.git":   true,
		"http://host/x.git":    false,
		"https://host/x.git":   false,
		"git://host/x.git":     false,
		"file:///tmp/x.git":    false,
		"/tmp/x.git":           false,
		"":                     false,
	} {
		opts, release, _ := bindSSH(context.Background(), url)
		if got := opts.URL != ""; got != bound {
			t.Errorf("bindSSH(%q) bound=%v, want %v", url, got, bound)
		}
		release()
		if !bound {
			continue
		}
		u, err := opts.FullURL()
		if err != nil {
			t.Fatal(err)
		}
		// A released id must never lead to a dial without a limit.
		if d, err := proxy.FromURL(u, proxy.Direct); d != nil || !errors.Is(err, errNoBoundPull) {
			t.Errorf("released id of %q: dialer=%v err=%v", url, d, err)
		}
	}
}

// pastDeadline is a context whose deadline has passed and whose timer has not
// fired yet.
type pastDeadline struct{ context.Context }

func (pastDeadline) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }

func TestPullEnded_DeadlineBeforeTheTimer(t *testing.T) {
	t.Parallel()

	if err := pullEnded(pastDeadline{context.Background()}, nil); err != nil {
		t.Fatalf("a transfer that succeeded stays a success, got: %v", err)
	}
	err := pullEnded(pastDeadline{context.Background()}, io.EOF)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, io.EOF) {
		t.Fatalf("got: %v", err)
	}
}

// The error rules of a pull, through the pullFetch seam. Not parallel.
func TestCloneOrPull_EndedContextErrors(t *testing.T) {
	const token = "s3cretT0ken"
	hostKey := errors.New(`ssh: handshake failed: knownhosts: key mismatch: https://user:` + token + `@host/x.git`)
	realFetch := pullFetch

	short := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 200*time.Millisecond)
	}
	canceled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(200*time.Millisecond, cancel)
		return context.WithTimeout(ctx, time.Minute)
	}
	live := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), time.Minute)
	}
	var left time.Duration              // time left in the fetch of the last row
	ends := func(ctx context.Context) { // bounded, so that a red run does not hang
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
	after := func(err error) func(context.Context, func() error) error {
		return func(ctx context.Context, _ func() error) error { ends(ctx); return err }
	}

	for _, tt := range []struct {
		name      string
		ctx       func() (context.Context, context.CancelFunc)
		fetch     func(ctx context.Context, real func() error) error
		is        error // nil: the pull succeeds with changed=true
		isNot     error
		wantsText string
	}{
		{
			"live context", live, func(context.Context, func() error) error { return hostKey },
			errCheckoutKept, context.DeadlineExceeded, "knownhosts: key mismatch",
		},
		{
			"time limit with a real error", short, after(hostKey),
			context.DeadlineExceeded, context.Canceled, "knownhosts: key mismatch",
		},
		{
			"time limit with a repairable error", short, after(plumbing.ErrObjectNotFound),
			context.DeadlineExceeded, context.Canceled, "within its time limit",
		},
		{"cancel", canceled, after(plumbing.ErrObjectNotFound), context.Canceled, context.DeadlineExceeded, "context canceled: object not found"},
		{"fetch succeeds as the limit ends", short, func(ctx context.Context, real func() error) error {
			err := real()
			ends(ctx)
			return err
		}, nil, nil, ""},
		{"no deadline gets one", func() (context.Context, context.CancelFunc) {
			return context.Background(), func() {}
		}, func(ctx context.Context, real func() error) error {
			if dl, ok := ctx.Deadline(); ok {
				left = time.Until(dl)
			}
			return real()
		}, nil, nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs syncBuffer
			p, err := NewPuller(nil, slogTo(&logs))
			if err != nil {
				t.Fatal(err)
			}
			exp := setupGitopsTestTracer(t)
			bare := newBareRepoWithCommit(t)
			dest := localCheckout(t, bare)
			addCommitToBareRepo(t, bare, "second.md", "second\n")
			pullFetch = func(repo *git.Repository, ctx context.Context, opts *git.FetchOptions) error {
				return tt.fetch(ctx, func() error { return realFetch(repo, context.Background(), opts) })
			}
			defer func() { pullFetch = realFetch }()
			ctx, cancel := tt.ctx()
			defer cancel()

			changed, err := p.CloneOrPull(ctx, bare, "master", dest)

			if tt.is == nil {
				if err != nil || !changed {
					t.Fatalf("changed=%v err=%v", changed, err)
				}
				if tt.name == "no deadline gets one" && (left > syncPullTimeout || left < syncPullTimeout-time.Minute) {
					t.Fatalf("time left = %s, want about %s", left, syncPullTimeout)
				}
				return
			}
			if !errors.Is(err, tt.is) || errors.Is(err, tt.isNot) || !errors.Is(err, errCheckoutKept) {
				t.Fatalf("wrong error: %v", err)
			}
			if !strings.Contains(err.Error(), tt.wantsText) {
				t.Errorf("want %q in: %v", tt.wantsText, err)
			}
			if strings.Contains(logs.String(), "re-cloning") {
				t.Errorf("a stopped pull must not re-clone:\n%s", logs.String())
			}
			everything := err.Error() + logs.String()
			for _, s := range exp.GetSpans() {
				everything += s.Status.Description
				for _, ev := range s.Events {
					for _, a := range ev.Attributes {
						everything += a.Value.String()
					}
				}
			}
			if strings.Contains(everything, token) {
				t.Errorf("the token leaked:\n%s", everything)
			}
		})
	}
}

// plant creates files in dir, each with its own name as content.
func plant(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCloneOrPull_RemovesPartialPacks(t *testing.T) {
	t.Parallel()

	dest := localCheckout(t, newBareRepoWithCommit(t))
	pack := filepath.Join(dest, ".git", "objects", "pack")
	if err := os.MkdirAll(filepath.Join(pack, "tmp_pack_1111111111"), 0o700); err != nil {
		t.Fatal(err)
	}
	kept := []string{"tmp_pack_TWKvkt", "tmp_pack_123456", "tmp_obj_1234567890"}
	plant(t, pack, append(kept, "tmp_pack_1234567890")...)
	// Without HEAD the pull fails before it fetches, and the re-clone fails too.
	if err := os.Remove(filepath.Join(dest, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.CloneOrPull(context.Background(), filepath.Join(t.TempDir(), "gone"), "master", dest); err == nil {
		t.Fatal("expected the sync to fail")
	}
	if _, err := os.Stat(filepath.Join(pack, "tmp_pack_1234567890")); !os.IsNotExist(err) {
		t.Errorf("the partial pack is still there: %v", err)
	}
	for _, name := range append(kept, "tmp_pack_1111111111") {
		if _, err := os.Stat(filepath.Join(pack, name)); err != nil {
			t.Errorf("%s must stay: %v", name, err)
		}
	}
}

func TestRemovePartialPacks_LeavesSymlinkedDirs(t *testing.T) {
	t.Parallel()

	for _, linked := range []string{".git", ".git/objects", ".git/objects/pack"} {
		dest := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dest, ".git", "objects", "pack"), 0o700); err != nil {
			t.Fatal(err)
		}
		plant(t, filepath.Join(dest, ".git", "objects", "pack"), "tmp_pack_1234567890")
		outside := filepath.Join(t.TempDir(), "moved")
		full := filepath.Join(dest, filepath.FromSlash(linked))
		if err := os.Rename(full, outside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, full); err != nil {
			t.Fatal(err)
		}

		(&Puller{logger: slog.New(slog.DiscardHandler)}).removePartialPacks(dest)

		if _, err := os.Stat(filepath.Join(dest, ".git", "objects", "pack", "tmp_pack_1234567890")); err != nil {
			t.Errorf("%s is a symlink: the file behind it must stay: %v", linked, err)
		}
	}
}

// Not parallel: it replaces the vfs seam.
func TestCloneOrPull_PartialPackRemovalFailureIsNotFatal(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	dest := localCheckout(t, bare)
	addCommitToBareRepo(t, bare, "second.md", "second\n")
	plant(t, filepath.Join(dest, ".git", "objects", "pack"), "tmp_pack_1234567890")
	orig := vfs.remove
	vfs.remove = func(string) error { return errors.New("read-only volume") }
	defer func() { vfs.remove = orig }()
	var logs syncBuffer
	p, err := NewPuller(nil, slogTo(&logs))
	if err != nil {
		t.Fatal(err)
	}

	changed, err := p.CloneOrPull(context.Background(), bare, "master", dest)

	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if !strings.Contains(logs.String(), `level=WARN msg="could not remove the leftovers of a cut download`) {
		t.Errorf("no WARN:\n%s", logs.String())
	}
}

// The sweep relies on the name that go-git gives the temp pack of a cut download.
func TestPartialPackName_IsGoGits(t *testing.T) {
	t.Parallel()

	dest := localCheckout(t, newBareRepoWithCommit(t))
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatal(err)
	}
	// A random suffix can be shorter than 7 digits, so cut three packs.
	for range 3 {
		w, err := repo.Storer.(storer.PackfileWriter).PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("PACK\x00\x00\x00\x02\x00\x00\x00\x09"))
		if err := w.Close(); err == nil {
			t.Fatal("a truncated pack must not close cleanly")
		}
	}
	entries, err := os.ReadDir(filepath.Join(dest, ".git", "objects", "pack"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return partialPackName.MatchString(e.Name()) }) {
		t.Fatalf("go-git left no file that the sweep matches: %v", entries)
	}
}

// ALL_PROXY is read once per process, so the pull runs in a child process.
func TestCloneOrPull_SSHUsesAllProxy(t *testing.T) {
	if os.Getenv("BLOGFLOW_TEST_PROXY_CHILD") != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := syncWithin(ctx, t, anyHostKey(sshPuller(t)), "ssh://git@git.invalid/x.git",
			filepath.Join(t.TempDir(), "content"), 20*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a silent proxy must end at the limit, got: %v", err)
		}
		return
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var reached atomic.Int64
	go acceptConns(l, func(c net.Conn) {
		reached.Add(1) // silent: drain the request, close when the peer goes away
		go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
	}, func(error) {})

	cmd := exec.Command(os.Args[0], "-test.run=^TestCloneOrPull_SSHUsesAllProxy$") //nolint:gosec // G204: this test binary
	proxyURL := "socks5://" + l.Addr().String()
	cmd.Env = append(os.Environ(), "BLOGFLOW_TEST_PROXY_CHILD=1",
		"ALL_PROXY="+proxyURL, "all_proxy="+proxyURL, "NO_PROXY=", "no_proxy=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	if reached.Load() == 0 {
		t.Fatal("the SSH pull did not go to the ALL_PROXY proxy")
	}
}
