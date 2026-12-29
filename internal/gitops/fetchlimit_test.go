package gitops

// Tests for the per-fetch data bound (issue #397). The caps are package vars
// these tests lower, so every test here is non-parallel and restores the var
// through t.Cleanup; none of them swaps client.Protocols (the capped transport
// is installed once by init in fetchlimit.go). No fixture is a crafted pack:
// the over-cap cases serve a real repository whose pack is simply larger than
// the lowered cap, and the byte-level cases use arbitrary bytes.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lowerCap sets a package cap var to v for the duration of the test and
// restores it afterwards.
func lowerCap(t *testing.T, vp *int64, v int64) {
	t.Helper()
	old := *vp
	*vp = v
	t.Cleanup(func() { *vp = old })
}

// pseudoRandomContent returns n bytes of deterministic high-entropy data, so a
// test pack is large enough to pass a cap mid-stream and does not compress away.
func pseudoRandomContent(n int) []byte {
	b := make([]byte, n)
	x := uint32(0x9e3779b9)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x & 0xff)
	}
	return b
}

// assertNoPartialPack fails if dest/.git/objects/pack holds a temp pack the
// aborted fetch should have cleared.
func assertNoPartialPack(t *testing.T, dest string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dest, ".git", "objects", "pack"))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read pack dir: %v", err)
	}
	for _, e := range entries {
		if partialPackName.MatchString(e.Name()) {
			t.Errorf("the aborted fetch left a partial pack behind: %s", e.Name())
		}
	}
}

// httpGitServer serves bare through git's smart-HTTP backend over plain HTTP,
// which exercises the same capped transport as HTTPS (fetchlimit.go installs
// one wrapper for both schemes).
func httpGitServer(t *testing.T, bare string) string {
	t.Helper()
	backend, ok := lookupHTTPBackend()
	if !ok {
		t.Skip("git-http-backend not available")
	}
	srv := httptest.NewServer(httpBackendHandler(backend, bare))
	t.Cleanup(srv.Close)
	return srv.URL + "/" + filepath.Base(bare)
}

func TestCountReader_Boundary(t *testing.T) {
	t.Run("exactly at the cap reads cleanly", func(t *testing.T) {
		c := &countReader{r: strings.NewReader("12345"), limit: 5}
		b, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("a response of exactly the cap must read cleanly: %v", err)
		}
		if string(b) != "12345" {
			t.Errorf("got %q, want %q", b, "12345")
		}
	})
	t.Run("the byte past the cap fails, closes, and delivers only up to the limit", func(t *testing.T) {
		closed := false
		c := &countReader{
			r:     strings.NewReader("123456"),
			limit: 5,
			close: func() error { closed = true; return nil },
		}
		buf := make([]byte, 64)
		n, err := c.Read(buf)
		if !errors.Is(err, errFetchDataLimit) {
			t.Fatalf("want the data limit error, got: %v", err)
		}
		if n != 5 || string(buf[:n]) != "12345" {
			t.Errorf("delivered %d bytes %q, want the 5 within the limit %q; the 6th is past the cap", n, buf[:n], "12345")
		}
		if !closed {
			t.Error("the cap must close the underlying reader so the server cannot keep the transfer alive")
		}
	})
	t.Run("a read that crosses the cap delivers only the bytes within it", func(t *testing.T) {
		c := &countReader{r: strings.NewReader("1234567"), limit: 5}
		first, err := c.Read(make([]byte, 3))
		if err != nil || first != 3 {
			t.Fatalf("first read: n=%d err=%v, want 3 bytes and no error", first, err)
		}
		buf := make([]byte, 64)
		second, err := c.Read(buf)
		if !errors.Is(err, errFetchDataLimit) {
			t.Fatalf("want the data limit error on the crossing read, got: %v", err)
		}
		if second != 2 || string(buf[:second]) != "45" {
			t.Errorf("the crossing read delivered %d bytes %q, want the 2 within the limit %q", second, buf[:second], "45")
		}
	})
	t.Run("after the cap, later reads still report the limit, not a closed body", func(t *testing.T) {
		// A closed HTTP body reports "read on closed response body"; the failed
		// flag must keep reporting the limit error in place of it.
		r := &closeAwareReader{r: strings.NewReader("123456"), err: errors.New("read on closed response body")}
		c := &countReader{r: r, limit: 5, close: func() error { r.closed = true; return nil }}
		if _, err := c.Read(make([]byte, 64)); !errors.Is(err, errFetchDataLimit) {
			t.Fatalf("want the data limit error on the first over-cap read, got: %v", err)
		}
		if _, err := c.Read(make([]byte, 64)); !errors.Is(err, errFetchDataLimit) {
			t.Errorf("a later read must still report the data limit, not the closed body's error, got: %v", err)
		}
	})
}

// closeAwareReader serves data until closed, then a fixed error standing in for
// the "read on closed response body" an HTTP body reports once it is closed.
type closeAwareReader struct {
	r      *strings.Reader
	closed bool
	err    error
}

func (c *closeAwareReader) Read(p []byte) (int, error) {
	if c.closed {
		return 0, c.err
	}
	return c.r.Read(p)
}

// stubConn is a net.Conn that serves fixed bytes and records Close.
type stubConn struct {
	r      *strings.Reader
	closed bool
}

func (s *stubConn) Read(p []byte) (int, error)       { return s.r.Read(p) }
func (s *stubConn) Write(p []byte) (int, error)      { return len(p), nil }
func (s *stubConn) Close() error                     { s.closed = true; return nil }
func (s *stubConn) LocalAddr() net.Addr              { return nil }
func (s *stubConn) RemoteAddr() net.Addr             { return nil }
func (s *stubConn) SetDeadline(time.Time) error      { return nil }
func (s *stubConn) SetReadDeadline(time.Time) error  { return nil }
func (s *stubConn) SetWriteDeadline(time.Time) error { return nil }

// TestCappedConn_Boundary is the SSH-side twin of TestCountReader_Boundary: the
// connection is capped the same way and delivers only the bytes within the limit.
func TestCappedConn_Boundary(t *testing.T) {
	fetchCap := &sshFetchCap{limit: 5}
	conn := &stubConn{r: strings.NewReader("123456")}
	c := &cappedConn{Conn: conn, cap: fetchCap}

	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if !errors.Is(err, errFetchDataLimit) {
		t.Fatalf("want the data limit error, got: %v", err)
	}
	if n != 5 || string(buf[:n]) != "12345" {
		t.Errorf("delivered %d bytes %q, want the 5 within the limit %q", n, buf[:n], "12345")
	}
	if !fetchCap.hit.Load() {
		t.Error("the cap must record that the limit was passed")
	}
	if !conn.closed {
		t.Error("the cap must close the connection so the server cannot keep the transfer alive")
	}
}

func TestCapForResponse(t *testing.T) {
	mk := func(t *testing.T, status int, method, path string) *http.Response {
		t.Helper()
		u, err := url.Parse("http://h" + path)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: status, Request: &http.Request{Method: method, URL: u}}
	}
	for _, tc := range []struct {
		name string
		res  *http.Response
		want int64
	}{
		{"pack POST", mk(t, 200, http.MethodPost, "/r.git/git-upload-pack"), maxPackBytes},
		{"advertisement GET", mk(t, 200, http.MethodGet, "/r.git/info/refs"), maxAdvertBytes},
		{"error body on the pack POST", mk(t, 401, http.MethodPost, "/r.git/git-upload-pack"), maxErrorBodyBytes},
		{"error body on the advertisement", mk(t, 500, http.MethodGet, "/r.git/info/refs"), maxErrorBodyBytes},
		{"unclassified GET", mk(t, 200, http.MethodGet, "/r.git/other"), defaultCapBytes},
		{"unclassified POST", mk(t, 200, http.MethodPost, "/r.git/other"), defaultCapBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := capForResponse(tc.res); got != tc.want {
				t.Errorf("capForResponse = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestFetchCaps_MatchDocumentedValues pins the caps to the numbers the docs and
// CHANGELOG state, so changing a constant cannot drift from the documented value
// without failing here.
func TestFetchCaps_MatchDocumentedValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  int64
		want int64
	}{
		{"maxPackBytes", maxPackBytes, 256 << 20},
		{"maxAdvertBytes", maxAdvertBytes, 8 << 20},
		{"maxErrorBodyBytes", maxErrorBodyBytes, 64 << 10},
		{"defaultCapBytes", defaultCapBytes, 64 << 10},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d (the documented value)", tc.name, tc.got, tc.want)
		}
	}
}

func TestFetchDataLimit_NeverReclones(t *testing.T) {
	err := &fetchDataLimitError{limit: maxPackBytes}
	if !errors.Is(err, errFetchDataLimit) {
		t.Fatal("the typed error must match the sentinel")
	}
	if !strings.Contains(err.Error(), "more data than the limit") {
		t.Errorf("the error must name the limit: %v", err)
	}
	if pullFailureNeedsReclone(err) {
		t.Error("a capped fetch must keep the checkout, not re-clone")
	}
	if pullFailureNeedsReclone(fmt.Errorf("gitops: clone https://h/x.git: %w", err)) {
		t.Error("a wrapped capped fetch must keep the checkout")
	}
}

func TestCloneOrPull_SSHFetchDataLimit(t *testing.T) {
	// NOT parallel: lowers a package cap var.
	bare := newBareRepoWithCommit(t)
	f := startFakeSSH(t, "serve", bare)
	repoURL := "ssh://git@" + f.addr + "/x.git"
	p := anyHostKey(sshPuller(t))
	dest := filepath.Join(t.TempDir(), "content")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	changed, err := syncWithin(ctx, t, p, repoURL, dest, 30*time.Second)
	if err != nil || !changed {
		t.Fatalf("in-cap clone: changed=%v err=%v", changed, err)
	}

	// A new, larger commit gives the next fetch more data than a small cap allows.
	addCommitToBareRepo(t, bare, "big.bin", string(pseudoRandomContent(256*1024)))
	lowerCap(t, &maxPackBytes, 64*1024)

	changed, err = syncWithin(ctx, t, p, repoURL, dest, 30*time.Second)
	if err == nil {
		t.Fatal("an over-cap pull must fail")
	}
	if changed {
		t.Error("an over-cap pull must report no change")
	}
	if !errors.Is(err, errFetchDataLimit) || !strings.Contains(err.Error(), "more data than the limit") {
		t.Errorf("the error must name the data limit, got: %v", err)
	}
	if !errors.Is(err, errCheckoutKept) {
		t.Error("an over-cap pull must keep the checkout, not re-clone")
	}
	if _, e := os.Stat(filepath.Join(dest, "README.md")); e != nil {
		t.Errorf("the kept checkout lost its content: %v", e)
	}
	if _, e := os.Stat(filepath.Join(dest, "big.bin")); !os.IsNotExist(e) {
		t.Error("an over-cap pull must not apply the new commit")
	}
	// The aborted fetch's partial pack is cleared, not left for the next sync.
	assertNoPartialPack(t, dest)
}

// The cap covers the clone path too, not only the pull: a first clone that
// passes the cap fails and leaves no checkout behind (the failed-clone stub is
// removed). The cap sits above the SSH handshake but below the packfile, so the
// clone passes it during the packfile transfer — the case where the transport's
// own error is opaque and the post-check has to name the limit.
func TestCloneOrPull_SSHFetchDataLimitClone(t *testing.T) {
	// NOT parallel: lowers a package cap var.
	bare := newBareRepoWithCommit(t)
	addCommitToBareRepo(t, bare, "big.bin", string(pseudoRandomContent(256*1024)))
	f := startFakeSSH(t, "serve", bare)
	repoURL := "ssh://git@" + f.addr + "/x.git"
	p := anyHostKey(sshPuller(t))
	dest := filepath.Join(t.TempDir(), "content")
	lowerCap(t, &maxPackBytes, 128*1024)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	changed, err := syncWithin(ctx, t, p, repoURL, dest, 30*time.Second)
	if err == nil {
		t.Fatal("an over-cap clone must fail")
	}
	if changed {
		t.Error("an over-cap clone must report no change")
	}
	if !errors.Is(err, errFetchDataLimit) || !strings.Contains(err.Error(), "more data than the limit") {
		t.Errorf("the error must name the data limit, got: %v", err)
	}
	if _, e := os.Stat(filepath.Join(dest, ".git")); !os.IsNotExist(e) {
		t.Error("a failed over-cap clone must not leave a .git behind")
	}
}

func TestCloneOrPull_HTTPFetchDataLimit(t *testing.T) {
	// NOT parallel: lowers a package cap var.
	bare := newBareRepoWithCommit(t)
	repoURL := httpGitServer(t, bare)
	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "content")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	changed, err := syncWithin(ctx, t, p, repoURL, dest, 30*time.Second)
	if err != nil || !changed {
		t.Fatalf("in-cap clone: changed=%v err=%v", changed, err)
	}

	// Lower the pack cap to a value distinct from the default and error-body
	// caps (both 64 KiB), so a pack between them proves the pack cap — not the
	// default — is what governs a git-upload-pack POST.
	lowerCap(t, &maxPackBytes, 128*1024)

	// A pack between the default cap and the pack cap must still sync.
	addCommitToBareRepo(t, bare, "mid.bin", string(pseudoRandomContent(96*1024)))
	changed, err = syncWithin(ctx, t, p, repoURL, dest, 30*time.Second)
	if err != nil || !changed {
		t.Fatalf("a pack between the default and pack caps must sync: changed=%v err=%v", changed, err)
	}

	// A pack above the cap must fail and keep the checkout.
	addCommitToBareRepo(t, bare, "big.bin", string(pseudoRandomContent(256*1024)))
	changed, err = syncWithin(ctx, t, p, repoURL, dest, 30*time.Second)
	if err == nil {
		t.Fatal("an over-cap pull must fail")
	}
	if changed {
		t.Error("an over-cap pull must report no change")
	}
	if !errors.Is(err, errFetchDataLimit) || !strings.Contains(err.Error(), "more data than the limit") {
		t.Errorf("the error must name the data limit, got: %v", err)
	}
	if !errors.Is(err, errCheckoutKept) {
		t.Error("an over-cap pull must keep the checkout, not re-clone")
	}
	if _, e := os.Stat(filepath.Join(dest, "README.md")); e != nil {
		t.Errorf("the kept checkout lost its content: %v", e)
	}
	if _, e := os.Stat(filepath.Join(dest, "big.bin")); !os.IsNotExist(e) {
		t.Error("an over-cap pull must not apply the new commit")
	}
	// The aborted fetch's partial pack is cleared, not left for the next sync.
	assertNoPartialPack(t, dest)

	// An over-cap first clone fails and leaves no checkout behind.
	t.Run("over-cap clone", func(t *testing.T) {
		bare2 := newBareRepoWithCommit(t)
		addCommitToBareRepo(t, bare2, "big.bin", string(pseudoRandomContent(256*1024)))
		url2 := httpGitServer(t, bare2)
		p2, err := NewPuller(nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		dest2 := filepath.Join(t.TempDir(), "content")
		lowerCap(t, &maxPackBytes, 128*1024)
		ctx2, cancel2 := context.WithTimeout(context.Background(), time.Minute)
		defer cancel2()

		changed, err := syncWithin(ctx2, t, p2, url2, dest2, 30*time.Second)
		if err == nil {
			t.Fatal("an over-cap clone must fail")
		}
		if changed {
			t.Error("an over-cap clone must report no change")
		}
		if !errors.Is(err, errFetchDataLimit) || !strings.Contains(err.Error(), "more data than the limit") {
			t.Errorf("the error must name the data limit, got: %v", err)
		}
		if _, e := os.Stat(filepath.Join(dest2, ".git")); !os.IsNotExist(e) {
			t.Error("a failed over-cap clone must not leave a .git behind")
		}
		assertNoPartialPack(t, dest2)
	})
}
