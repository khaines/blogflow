package gitops

// Tests for the silence limit (issue #524): a pull whose Git server sends no
// data for pullIdleTimeout ends there, over HTTP, HTTPS and SSH alike. The
// limit is a package var these tests lower, so every test that lowers it is
// non-parallel and restores it through t.Cleanup. The SSH helpers
// (startFakeSSH, sshPuller, anyHostKey, newSigner) and the sync harness
// (syncWithin, localCheckout, newBareRepoWithCommit) come from
// deadline_test.go, which this file does not edit.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// lowerIdle sets pullIdleTimeout to v for the duration of the test and
// restores it afterwards. The test must not be parallel.
func lowerIdle(t *testing.T, v time.Duration) {
	t.Helper()
	old := pullIdleTimeout
	pullIdleTimeout = v
	t.Cleanup(func() { pullIdleTimeout = old })
}

// idleTestServer is a server that accepts a request and sends nothing, ever.
func idleTestServer(t *testing.T) string {
	t.Helper()
	closed := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		closed <- struct{}{}
	}))
	t.Cleanup(srv.CloseClientConnections)
	t.Cleanup(srv.Close)
	return srv.URL + "/x.git"
}

// stallPackServer serves bare through git-http-backend (the shared
// httpBackendHandler builds the CGI environment from the request). With
// stall on, the POST /git-upload-pack answer carries the first half of the
// real pack and then goes silent: enough of the pack for go-git to have
// started writing its tmp_pack_*, and then nothing until the client is cut.
// The advertisement is always served in full, so the fetch reaches the pack
// POST.
func stallPackServer(t *testing.T, bare string) (repoURL string, setStall func(bool)) {
	t.Helper()
	backend, ok := lookupHTTPBackend()
	if !ok {
		t.Skip("git-http-backend not available")
	}
	cgi := httpBackendHandler(backend, bare)
	var stalled atomic.Bool
	h := func(w http.ResponseWriter, r *http.Request) {
		if !stalled.Load() || !strings.Contains(r.URL.Path, "upload-pack") {
			cgi.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		cgi.ServeHTTP(rec, r)
		// The POST answer is the packfile itself; half of it is enough for
		// go-git to have started writing its tmp_pack_* before the silence.
		body := rec.Body.Bytes()
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body[:len(body)/2])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done() // stall until the client is cut
	}
	srv := httptest.NewServer(http.HandlerFunc(h))
	t.Cleanup(srv.CloseClientConnections)
	t.Cleanup(srv.Close)
	return srv.URL + "/" + filepath.Base(bare), stalled.Store
}

// stubRoundTripper is a stand-in base for the capped round tripper.
type stubRoundTripper struct {
	fn func(req *http.Request) (*http.Response, error)
}

func (s stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return s.fn(req)
}

// dripReader yields one byte every interval, so a reader that stamps every
// byte never crosses a silence limit shorter than the whole transfer.
type dripReader struct {
	n        int
	interval time.Duration
	sent     int
}

func (d *dripReader) Read(p []byte) (int, error) {
	if d.sent >= d.n {
		return 0, io.EOF
	}
	time.Sleep(d.interval)
	d.sent++
	p[0] = 'x'
	return 1, nil
}

func (d *dripReader) Close() error { return nil }

func TestPullIdleTimeout_MatchDocumentedValue(t *testing.T) {
	if pullIdleTimeout != 2*time.Minute {
		t.Errorf("pullIdleTimeout = %v, want 2m (the documented value)", pullIdleTimeout)
	}
}

func TestHTTPIdleWatch_ExitsOnStopAndOnCancel(t *testing.T) {
	// NOT parallel: lowers the limit. The tick derives from it, so the exit
	// must happen within a few ticks of the child context ending.
	lowerIdle(t, 100*time.Millisecond)
	for _, name := range []string{"stop", "cancel"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			w, wctx := newHTTPIdleWatch(ctx)
			if name == "stop" {
				w.stop()
			} else {
				cancel()
			}
			select {
			case <-wctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("the child context never ended")
			}
			select {
			case <-w.done:
			case <-time.After(2 * time.Second):
				t.Fatal("the watchdog goroutine outlived its context")
			}
			cancel()
		})
	}
}

func TestHTTPIdleWatch_FiresOnSilence(t *testing.T) {
	// NOT parallel: lowers the limit.
	lowerIdle(t, 200*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, wctx := newHTTPIdleWatch(ctx)
	select {
	case <-wctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the silence limit never cancelled the request")
	}
	if !w.hit.Load() {
		t.Error("the hit flag was not recorded")
	}
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the watchdog goroutine did not return after the breach")
	}
}

func TestHTTPIdleWatch_TouchResetsTheClock(t *testing.T) {
	// NOT parallel: lowers the limit. A byte every 40 ms keeps a 400 ms limit
	// from ever being crossed with a wide margin — a false trip would need a
	// scheduling stall longer than the whole limit between touches; stopping
	// the bytes trips it.
	lowerIdle(t, 400*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, _ := newHTTPIdleWatch(ctx)
	deadline := time.Now().Add(1200 * time.Millisecond)
	for time.Now().Before(deadline) {
		w.touch()
		time.Sleep(40 * time.Millisecond)
	}
	if w.hit.Load() {
		t.Fatal("a stream that keeps sending data was cut as silent")
	}
	select {
	case <-w.done: // must not happen: the request is still alive
	case <-time.After(200 * time.Millisecond): // half the limit: the watchdog must still be watching
	}
	if w.hit.Load() {
		t.Fatal("a stream that keeps sending data was cut as silent")
	}
	// Stop touching: the limit must now be crossed.
	time.Sleep(1200 * time.Millisecond)
	if !w.hit.Load() {
		t.Error("silence after the last byte did not trip the limit")
	}
}

func TestHTTPIdleWatch_IdleErrNamesTheCapturedLimit(t *testing.T) {
	// NOT parallel: lowers the limit. The hit error names the limit the watch
	// captured at creation, not the package var a test may have changed since.
	lowerIdle(t, 9*time.Second)
	w := &httpIdleWatch{limit: 3 * time.Second}
	got := w.idleErr().Error()
	if !strings.Contains(got, "sent no data for 3s") {
		t.Errorf("want the captured 3s limit, got: %s", got)
	}
	if strings.Contains(got, "9s") {
		t.Errorf("the error must not name the package var: %s", got)
	}
}

func TestCloneOrPull_IdleCutMidPackSweepsThePartialPack(t *testing.T) {
	// NOT parallel: lowers the limit. The fetch is cut mid-pack: go-git has
	// started writing its tmp_pack_*, the silence limit ends the pull, and the
	// partial-pack sweep clears what the aborted fetch left. Modelled on the
	// ending of TestCloneOrPull_HTTPFetchDataLimit; the leftover must come
	// from the aborted fetch itself — a planted tmp_pack_* is deleted by the
	// sweep at the top of CloneOrPull before the fetch.
	lowerIdle(t, 800*time.Millisecond)
	bare := newBareRepoWithCommit(t)
	addCommitToBareRepo(t, bare, "big.bin", string(pseudoRandomContent(1024*1024)))
	url, setStall := stallPackServer(t, bare)
	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "content")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The first clone runs through the full server: the checkout exists, so
	// the next sync is a fetch. A new commit after the clone gives the fetch
	// a real want, so it opens the pack POST — the one the stall cuts.
	if _, err := syncWithin(ctx, t, p, url, dest, 20*time.Second); err != nil {
		t.Fatalf("seed clone: %v", err)
	}
	addCommitToBareRepo(t, bare, "new.bin", string(pseudoRandomContent(1024*1024)))
	setStall(true)
	_, err = syncWithin(ctx, t, p, url, dest, 20*time.Second)
	if !errors.Is(err, errPullIdle) {
		t.Fatalf("want the silence limit error, got: %v", err)
	}
	if !errors.Is(err, errCheckoutKept) {
		t.Errorf("want the checkout kept, got: %v", err)
	}
	assertNoPartialPack(t, dest)
}

func TestCountingRoundTripper_WaitForHeadersSilence(t *testing.T) {
	// NOT parallel: lowers the limit. The harness's hang shape: the server
	// accepts and sends no response at all, so RoundTrip itself blocks.
	lowerIdle(t, 300*time.Millisecond)
	reached := make(chan struct{}, 1)
	rt := &countingRoundTripper{base: stubRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
		reached <- struct{}{}
		<-req.Context().Done() // the watchdog cancels the request
		return nil, req.Context().Err()
	}}}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/x.git/info/refs", nil)
	start := time.Now()
	rtDone := make(chan error, 1)
	go func() {
		_, err := rt.RoundTrip(req)
		rtDone <- err
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the base round tripper was never reached")
	}
	// The watch captured the 300 ms limit at creation; change the package var
	// now so the returned text below must come from the capture, not the var.
	// lowerIdle's cleanup restores the original afterwards.
	pullIdleTimeout = 9 * time.Second
	err := <-rtDone
	elapsed := time.Since(start)
	if !errors.Is(err, errPullIdle) {
		t.Fatalf("want the silence limit error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "sent no data") {
		t.Errorf("the error must name the silence limit: %v", err)
	}
	if !strings.Contains(err.Error(), "for 300ms") {
		t.Errorf("the error must name the captured limit, got: %v", err)
	}
	if elapsed < 250*time.Millisecond {
		t.Errorf("the limit ended the request after %v, before the silence limit", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the silence limit ended the request after %v", elapsed)
	}
}

func TestCountingRoundTripper_BodyStallEndsAtTheLimitAndCloses(t *testing.T) {
	// NOT parallel: lowers the limit. The server sends headers and a few bytes,
	// then goes silent: the stall is in the body, and the connection must be
	// closed at the breach.
	lowerIdle(t, 300*time.Millisecond)
	closed := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("x"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		closed <- struct{}{}
	}))
	t.Cleanup(srv.CloseClientConnections)
	t.Cleanup(srv.Close)

	rt := &countingRoundTripper{base: http.DefaultTransport}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/x.git/info/refs", nil)
	res, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("the headers arrived, RoundTrip failed: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	// The watch captured the 300 ms limit at creation; change the package var
	// now so the hit text below must come from the capture, not the var.
	// lowerIdle's cleanup restores the original afterwards.
	pullIdleTimeout = 9 * time.Second
	// The watchdog is the only thing that ends a stalled read: cap the read so
	// a regression fails the test instead of hanging it.
	readDone := make(chan error, 1)
	go func() { _, err := io.ReadAll(res.Body); readDone <- err }()
	var readErr error
	select {
	case readErr = <-readDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled body never ended: the silence limit did not fire")
	}
	if !errors.Is(readErr, errPullIdle) {
		t.Fatalf("want the silence limit error on the stalled body, got: %v", readErr)
	}
	if !strings.Contains(readErr.Error(), "for 300ms") {
		t.Errorf("the hit text must name the captured limit, got: %v", readErr)
	}
	cr, ok := res.Body.(*countReader)
	if !ok {
		t.Fatal("the body is not the capped reader")
	}
	// A read that starts after the breach reports the same captured-limit
	// error without touching the closed underlying body: the hit branch at the
	// top of Read, not the underlying reader's opaque close error.
	if _, err2 := cr.Read(make([]byte, 16)); !errors.Is(err2, errPullIdle) || !strings.Contains(err2.Error(), "for 300ms") {
		t.Errorf("a post-breach read must report the captured limit, got: %v", err2)
	}
	select {
	case <-cr.watch.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the watchdog goroutine outlived the stalled body")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("the server never saw the connection close")
	}
}

func TestCountingRoundTripper_DripKeepsThePullAlive(t *testing.T) {
	// NOT parallel: lowers the limit. The control for the limit: a body that
	// keeps sending data across the whole limit is not cut, and EOF stops the
	// watchdog.
	lowerIdle(t, 200*time.Millisecond)
	body := &dripReader{n: 10, interval: 60 * time.Millisecond}
	rt := &countingRoundTripper{base: stubRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       body,
			Request:    req,
		}, nil
	}}}
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1/x.git/git-upload-pack", nil)
	res, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("a slow-but-alive body must read cleanly: %v", err)
	}
	if len(got) != 10 {
		t.Errorf("read %d bytes, want 10", len(got))
	}
	cr, ok := res.Body.(*countReader)
	if !ok {
		t.Fatal("the body is not the capped reader")
	}
	if cr.watch.hit.Load() {
		t.Error("a stream that keeps sending data was cut as silent")
	}
	select {
	case <-cr.watch.done:
	case <-time.After(2 * time.Second):
		t.Error("EOF did not stop the watchdog goroutine")
	}
}

func TestCountingRoundTripper_WatchdogStopsOnClose(t *testing.T) {
	// NOT parallel: lowers the limit. Closing the body ends the watchdog even
	// though no byte arrived and no EOF followed.
	lowerIdle(t, 2*time.Second)
	reader, writer := io.Pipe() // a body that never ends and never EOFs
	defer func() { _ = writer.Close() }()
	rt := &countingRoundTripper{base: stubRoundTripper{fn: func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       reader,
			Request:    req,
		}, nil
	}}}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/x.git/info/refs", nil)
	res, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Body.Close(); err != nil {
		t.Fatal(err)
	}
	cr, ok := res.Body.(*countReader)
	if !ok {
		t.Fatal("the body is not the capped reader")
	}
	select {
	case <-cr.watch.done:
	case <-time.After(2 * time.Second):
		t.Error("Close did not stop the watchdog goroutine")
	}
}

func TestCloneOrPull_SilentHTTPServerEndsAtTheIdleLimit(t *testing.T) {
	// NOT parallel: lowers the limit. The total limit stays far away, so only
	// the silence limit can end these pulls.
	lowerIdle(t, 800*time.Millisecond)
	url := idleTestServer(t)
	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("clone", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := syncWithin(ctx, t, p, url, filepath.Join(t.TempDir(), "content"), 20*time.Second)
		if !errors.Is(err, errPullIdle) {
			t.Fatalf("want the silence limit error, got: %v", err)
		}
		if !strings.Contains(err.Error(), "sent no data for 800ms") {
			t.Errorf("the error must name the lowered limit: %v", err)
		}
	})

	t.Run("fetch", func(t *testing.T) {
		bare := newBareRepoWithCommit(t)
		dest := localCheckout(t, bare)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := syncWithin(ctx, t, p, url, dest, 20*time.Second)
		if !errors.Is(err, errPullIdle) {
			t.Fatalf("want the silence limit error, got: %v", err)
		}
		if !errors.Is(err, errCheckoutKept) {
			t.Errorf("want the checkout kept, got: %v", err)
		}
		if !strings.Contains(err.Error(), "sent no data for 800ms") {
			t.Errorf("the failure line must carry the searchable limit text: %v", err)
		}
	})
}

func TestCloneOrPull_HTTPSSilentServerEndsAtTheIdleLimit(t *testing.T) {
	// NOT parallel: replaces http.DefaultTransport's TLS config and lowers
	// the limit; both are process-wide. init() installed the watchdog's round
	// tripper over http.DefaultTransport itself (fetchlimit.go), and the
	// round tripper's base is that same pointer, so the pull runs through the
	// watchdog with this test's TLS config. Deleting the
	// InstallProtocol("https", ...) line leaves the pull on the default
	// client — no watchdog — and this test fails at its timeout instead.
	lowerIdle(t, 800*time.Millisecond)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // accept the connection, then send nothing
	}))
	t.Cleanup(srv.CloseClientConnections)
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Skip("http.DefaultTransport is not an *http.Transport")
	}
	saved := tr.TLSClientConfig
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	t.Cleanup(func() { tr.TLSClientConfig = saved })

	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	url := srv.URL + "/x.git"

	t.Run("clone", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := syncWithin(ctx, t, p, url, filepath.Join(t.TempDir(), "content"), 20*time.Second)
		if !errors.Is(err, errPullIdle) {
			t.Fatalf("want the silence limit error over HTTPS, got: %v", err)
		}
		if !strings.Contains(err.Error(), "sent no data for 800ms") {
			t.Errorf("the error must name the lowered limit: %v", err)
		}
	})

	t.Run("fetch keeps the checkout", func(t *testing.T) {
		bare := newBareRepoWithCommit(t)
		dest := localCheckout(t, bare)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := syncWithin(ctx, t, p, url, dest, 20*time.Second)
		if !errors.Is(err, errPullIdle) {
			t.Fatalf("want the silence limit error over HTTPS, got: %v", err)
		}
		if !errors.Is(err, errCheckoutKept) {
			t.Errorf("want the checkout kept, got: %v", err)
		}
	})
}

func TestIdleLimitError_KeepsTheTypedLimit(t *testing.T) {
	// The captured-limit plumbing: a typed *pullIdleError in the chain keeps
	// the limit it was built with — bare and wrapped — and the text names
	// that limit, not the package var (which a test may have lowered or
	// restored by the time the text is read).
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"bare", &pullIdleError{idle: 3 * time.Second}},
		{"wrapped in a non-idle error", fmt.Errorf("clone failed: %w", &pullIdleError{idle: 3 * time.Second})},
	} {
		got := idleLimitError(tc.err)
		var typed *pullIdleError
		if !errors.As(got, &typed) || typed.idle != 3*time.Second {
			t.Errorf("%s: want the typed 3s limit, got: %v", tc.name, got)
		}
		if !strings.Contains(got.Error(), "for 3s") {
			t.Errorf("%s: the text must name 3s, not the package var: %v", tc.name, got)
		}
	}
}

func TestCloneOrPull_SSHSilentServerEndsAtTheIdleLimit(t *testing.T) {
	// NOT parallel: lowers the limit. Every phase before the first pack byte
	// ends at the silence limit, and the fetch keeps the checkout.
	lowerIdle(t, 800*time.Millisecond)
	for _, stage := range []string{"accept", "banner", "channel", "exec-request", "exec-reply"} {
		t.Run(stage, func(t *testing.T) {
			f := startFakeSSH(t, stage, "")
			url := "ssh://git@" + f.addr + "/x.git"
			p := anyHostKey(sshPuller(t))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err := syncWithin(ctx, t, p, url, filepath.Join(t.TempDir(), "content"), 20*time.Second)
			if !errors.Is(err, errPullIdle) {
				t.Fatalf("want the silence limit error, got: %v", err)
			}
			if !strings.Contains(err.Error(), "sent no data for 800ms") {
				t.Errorf("the error must name the lowered limit: %v", err)
			}
			if !f.reached.Load() {
				t.Errorf("the server never reached the stage %q", stage)
			}
			waitClosed(t, f.closed)
		})
	}

	t.Run("fetch keeps the checkout", func(t *testing.T) {
		f := startFakeSSH(t, "exec-reply", "")
		bare := newBareRepoWithCommit(t)
		dest := localCheckout(t, bare)
		p := anyHostKey(sshPuller(t))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := syncWithin(ctx, t, p, "ssh://git@"+f.addr+"/x.git", dest, 20*time.Second)
		if !errors.Is(err, errPullIdle) {
			t.Fatalf("want the silence limit error, got: %v", err)
		}
		if !errors.Is(err, errCheckoutKept) {
			t.Errorf("want the checkout kept, got: %v", err)
		}
		waitClosed(t, f.closed)
	})
}

func TestCloneOrPull_StartupShape_TotalLimitStaysTheOneThatFires(t *testing.T) {
	// NOT parallel: lowers the limit. The startup pull carries a total limit
	// equal to the silence limit (2 minutes in production). The total must
	// stay the limit that fires there, and the log text must name a real
	// limit: whichever wins, it must not claim the other.
	lowerIdle(t, 500*time.Millisecond)
	url := idleTestServer(t)
	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), pullIdleTimeout) // equal limits
	defer cancel()
	_, err = syncWithin(ctx, t, p, url, filepath.Join(t.TempDir(), "content"), 20*time.Second)
	if err == nil {
		t.Fatal("the pull must fail")
	}
	if !strings.Contains(err.Error(), "within its time limit") {
		t.Errorf("at startup the total limit must be the one that fires, got: %v", err)
	}
	if strings.Contains(err.Error(), "sent no data") {
		t.Errorf("the startup text must not claim the silence limit, got: %v", err)
	}
}

func TestCloneOrPull_SSHDialSilenceEndsAtTheLimit(t *testing.T) {
	// NOT parallel: lowers the limit. The dial itself is the stall: a listener
	// whose accept queue is full makes every new TCP connect stall (the SYN is
	// dropped), which is what a firewall blackhole does to a real server. With
	// the dial bound, the pull ends at the silence limit; without it, only the
	// 30 s total would. Queue depths differ per platform, so the queue is
	// filled until a connect stalls; a platform that will not fill within the
	// budget skips.
	lowerIdle(t, 500*time.Millisecond)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var fill []net.Conn
	stalled := false
	for i := 0; i < 1024; i++ {
		c, err := net.DialTimeout("tcp", l.Addr().String(), 250*time.Millisecond)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				stalled = true // the queue is full: this is the stall
			} else {
				t.Skipf("the accept queue could not be filled: %v", err)
			}
			break
		}
		fill = append(fill, c)
	}
	t.Cleanup(func() {
		for _, c := range fill {
			_ = c.Close()
		}
		_ = l.Close()
	})
	if !stalled {
		t.Skip("the platform's accept queue is deeper than the test's fill budget")
	}

	p := anyHostKey(sshPuller(t))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = syncWithin(ctx, t, p, "ssh://git@"+l.Addr().String()+"/x.git",
		filepath.Join(t.TempDir(), "content"), 20*time.Second)
	if !errors.Is(err, errPullIdle) {
		t.Fatalf("want the silence limit error on the dial, got: %v", err)
	}
}

// dialTimeoutErr is the shape a socket deadline error takes: a net.Error
// whose Timeout() is true. The real one arrives as a *net.OpError around it.
type dialTimeoutErr struct{}

func (dialTimeoutErr) Error() string { return "i/o timeout" }
func (dialTimeoutErr) Timeout() bool { return true }

func TestDialClassification(t *testing.T) {
	// No socket: the budget compares DEADLINES (a context error can lag its
	// deadline — the netpoller can report the socket deadline first), and the
	// classification needs a timeout-shaped error inside the budget. Each row
	// runs the arithmetic helper and then the classifier.
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	dl := base.Add(2 * time.Minute)
	total := base.Add(10 * time.Minute) // a normal pull's total, later than the dial
	socket := &net.OpError{Op: "dial", Net: "tcp", Err: dialTimeoutErr{}}
	idle := 2 * time.Minute
	for _, tc := range []struct {
		name             string
		pullErr, dialErr error
		now              time.Time
		pd               time.Time
		hasPD            bool
		err              error
		wantIdle         bool
	}{
		// The race the deadline comparison exists for: the socket deadline is
		// reported, but neither context's error is visible yet (dialErr nil).
		{"budget expired by deadline, ctx errors lag", nil, nil, dl.Add(time.Millisecond), total, true, socket, true},
		{"dial reports the deadline, clock behind, parent alive", nil, context.DeadlineExceeded, dl.Add(-time.Second), total, true, context.DeadlineExceeded, true},
		{"budget expired, pull cancelled", context.Canceled, context.DeadlineExceeded, dl.Add(time.Millisecond), total, true, socket, false},
		{"startup: parent deadline equal", nil, context.DeadlineExceeded, dl.Add(time.Millisecond), dl, true, context.DeadlineExceeded, false},
		{"OS connect timeout, budget live", nil, nil, dl.Add(-time.Second), total, true, socket, false},
		// The Timeout() gate's own rows: a refused *net.OpError (a net.Error,
		// Timeout() false) and a plain non-net error at the expiry edge both
		// stay raw; the no-parent-deadline rows pin hasPD.
		{"refused net error at the expiry edge", nil, context.DeadlineExceeded, dl.Add(time.Millisecond), total, true, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, false},
		{"plain non-net error at the expiry edge", nil, context.DeadlineExceeded, dl.Add(time.Millisecond), total, true, errors.New("connection refused"), false},
		{"no parent deadline, budget expired by deadline", nil, nil, dl.Add(time.Millisecond), time.Time{}, false, socket, true},
		{"no parent deadline, dial reports the deadline", nil, context.DeadlineExceeded, dl.Add(-time.Second), time.Time{}, false, context.DeadlineExceeded, true},
	} {
		budget := dialBudgetExpired(tc.pullErr, tc.dialErr, tc.now, dl, tc.pd, tc.hasPD)
		got := dialIdleErr(idle, budget, tc.err)
		if tc.wantIdle {
			if !errors.Is(got, errPullIdle) {
				t.Errorf("%s: want the silence limit error, got: %v", tc.name, got)
			}
			if !strings.Contains(got.Error(), "sent no data for 2m0s") {
				t.Errorf("%s: the error must name the limit: %v", tc.name, got)
			}
		} else if got != tc.err {
			t.Errorf("%s: want the original error back, got: %v", tc.name, got)
		}
	}
}

func TestDialIdleErr_NeedsATimeoutShapedError(t *testing.T) {
	// The classifier's own gate, independent of the budget arithmetic: the
	// Timeout() arm classifies a bare context.DeadlineExceeded (it satisfies
	// net.Error with Timeout() true) and every socket-deadline chain, and
	// anything else inside the budget — a refused net error, a plain error —
	// stays raw.
	if got := dialIdleErr(time.Minute, true, context.DeadlineExceeded); !errors.Is(got, errPullIdle) {
		t.Errorf("a bare deadline error inside the budget must classify, got: %v", got)
	}
	if got := dialIdleErr(time.Minute, true, &net.OpError{Op: "dial", Net: "tcp", Err: dialTimeoutErr{}}); !errors.Is(got, errPullIdle) {
		t.Errorf("a socket deadline error inside the budget must classify, got: %v", got)
	}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	if got := dialIdleErr(time.Minute, true, refused); got != refused {
		t.Errorf("a refused net error inside the budget must stay raw, got: %v", got)
	}
	plain := errors.New("connection refused")
	if got := dialIdleErr(time.Minute, true, plain); got != plain {
		t.Errorf("a plain non-net error inside the budget must stay raw, got: %v", got)
	}
	if got := dialIdleErr(time.Minute, false, context.DeadlineExceeded); got != context.DeadlineExceeded {
		t.Errorf("outside the budget the error must stay raw, got: %v", got)
	}
	if got := dialIdleErr(time.Minute, true, nil); got != nil {
		t.Errorf("no error must stay nil, got: %v", got)
	}
}

func TestPullFailureNeedsReclone_TransportFailuresKeepTheCheckout(t *testing.T) {
	// The classifier's errPullIdle arm was deleted, not counted: the trailing
	// return false classifies a silence failure exactly like every other
	// transport error. This table fails if a future arm starts classifying
	// any of them as a re-clone.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"silence, bare", &pullIdleError{idle: 2 * time.Minute}},
		{"silence, wrapped", fmt.Errorf("gitops: clone https://h/x.git: %w", &pullIdleError{idle: time.Minute})},
		{"data cap, bare", &fetchDataLimitError{limit: maxPackBytes}},
		{"plain transport error", errors.New("connection refused")},
		{"total limit", context.DeadlineExceeded},
	} {
		if pullFailureNeedsReclone(tc.err) {
			t.Errorf("%s must keep the checkout, not re-clone", tc.name)
		}
	}
}

func TestSSHFetchCap_IdleAndDataHitsAreNamedSeparately(t *testing.T) {
	cap := &sshFetchCap{limit: 10}
	opaque := errors.New("opaque")
	if got := cap.ended(opaque); got != opaque {
		t.Fatalf("a cap nothing hit must return the input error, got: %v", got)
	}
	cap.markIdle()
	got := cap.ended(errors.New("opaque"))
	if !errors.Is(got, errPullIdle) {
		t.Errorf("an idle hit must name the silence limit, got: %v", got)
	}
	if strings.Contains(got.Error(), "more data than the limit") {
		t.Errorf("an idle hit must not name the data cap: %v", got)
	}

	// The text names the cap's own captured limit, not the package var: a
	// pull whose limit was lowered before the bind reports the lowered one.
	cap7 := &sshFetchCap{limit: 10, idle: 7 * time.Second}
	cap7.markIdle()
	if got := cap7.ended(errors.New("opaque")); !strings.Contains(got.Error(), "for 7s") {
		t.Errorf("the text must name the cap's captured limit, got: %v", got)
	}

	dataCap := &sshFetchCap{limit: 10}
	dataCap.add(11) // over the cap
	got = dataCap.ended(errors.New("opaque"))
	if !errors.Is(got, errFetchDataLimit) {
		t.Errorf("a data-cap hit must name the data cap, got: %v", got)
	}

	var nilCap *sshFetchCap
	nilCap.markIdle() // nil-safe, like add
	if nilCap.ended(errors.New("x")) == nil {
		t.Error("a nil cap must be a no-op")
	}
}

func TestCloneOrPull_SilentServerConnectionClosedAtTheLimit(t *testing.T) {
	// NOT parallel: lowers the limit. The end-to-end shape: the silent pull
	// ends at the limit with the sentinel, and the server sees the connection
	// close — no stuck read keeps the sync busy. The watchdog's own exit is
	// pinned by the done-channel assertions on the paths that carry a handle
	// (the body paths and the watch-level stop contract), not by a goroutine
	// count, whose baseline a parallel suite perturbs.
	lowerIdle(t, 500*time.Millisecond)
	closed := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		closed <- struct{}{}
	}))
	t.Cleanup(srv.CloseClientConnections)
	t.Cleanup(srv.Close)
	p, err := NewPuller(nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = syncWithin(ctx, t, p, srv.URL+"/x.git", filepath.Join(t.TempDir(), "content"), 20*time.Second)
	if !errors.Is(err, errPullIdle) {
		t.Fatalf("want the silence limit error, got: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("the server never saw the connection close")
	}
}

func TestIdleConn_SlowButAliveThenSilent(t *testing.T) {
	// NOT parallel: lowers the limit. The SSH-side control for "any received
	// byte resets the clock", over net.Pipe — a connection with read
	// deadlines, like every connection BlogFlow dials. A byte every idle/3
	// for four times the limit reads cleanly; then the writer stops, and the
	// next read returns the silence limit after about the limit, the hit is
	// recorded, and the connection is closed.
	lowerIdle(t, 300*time.Millisecond)
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	cap := &sshFetchCap{limit: 1 << 20, idle: pullIdleTimeout}
	c := &idleConn{Conn: client, cap: cap, idle: pullIdleTimeout}
	go func() {
		for i := 0; i < 12; i++ {
			time.Sleep(100 * time.Millisecond) // a byte every idle/3
			_, _ = server.Write([]byte{byte(i)})
		}
		// Then the writer goes silent.
	}()
	buf := make([]byte, 1)
	for i := 0; i < 12; i++ {
		n, err := c.Read(buf)
		if err != nil || n != 1 {
			t.Fatalf("read %d: a slow-but-alive stream must read cleanly, got n=%d err=%v", i, n, err)
		}
	}
	if cap.idleHit.Load() {
		t.Error("a stream that keeps sending data was cut as silent")
	}
	// The writer has stopped: the next read must return the silence limit.
	readDone := make(chan error, 1)
	go func() { _, err := c.Read(buf); readDone <- err }()
	start := time.Now()
	select {
	case err := <-readDone:
		if !errors.Is(err, errPullIdle) {
			t.Fatalf("want the silence limit error, got: %v", err)
		}
		if el := time.Since(start); el < 250*time.Millisecond || el > time.Second {
			t.Errorf("the silence limit fired after %v, want about the lowered limit", el.Round(10*time.Millisecond))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the silent read never ended: the per-read deadline was not re-armed")
	}
	if !cap.idleHit.Load() {
		t.Error("the idle hit was not recorded on the cap")
	}
	// The connection is closed at the breach: a later read fails, and not
	// with the silence error.
	if _, err := c.Read(buf); err == nil || errors.Is(err, errPullIdle) {
		t.Errorf("a closed connection must not read cleanly or re-report the limit: %v", err)
	}
}
