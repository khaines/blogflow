package gitops

// This file bounds the amount of data one content-sync fetch receives from the
// remote (issue #397). go-git's packfile parse takes no context, so the pull
// time limit (A2/#481) bounds the transfer but not the unpacking that runs once
// the bytes have arrived; a hostile or compromised remote could therefore keep a
// sync busy for as long as it keeps sending. The bound here is on the bytes:
// each fetch stops reading a response once it passes its cap, which bounds the
// data received and so the transfer and the parse time that follow — not the
// memory the parse allocates per object, which a byte cap does not limit.
//
// The caps are constants, not settings: there is no override (see the
// deployment guide). They are deliberately generous for a content repository
// (markdown and media) so a legitimate sync is never refused; the bound is the
// point, not a tight time guarantee.

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// errFetchDataLimit marks a fetch that received more data than its cap. It is a
// plain transport error: pullFailureNeedsReclone does not match it, so a capped
// fetch keeps the checkout and does not start a re-clone.
var errFetchDataLimit = errors.New("gitops: the fetch received more data than the limit")

// fetchDataLimitError names the limit that was passed. Its text is fixed and
// comes from BlogFlow; it never echoes a byte the server sent.
type fetchDataLimitError struct{ limit int64 }

func (e *fetchDataLimitError) Error() string {
	return fmt.Sprintf("%s of %s", errFetchDataLimit.Error(), formatBytes(e.limit))
}

func (e *fetchDataLimitError) Unwrap() error { return errFetchDataLimit }

// The per-response caps. A fetch is more than one request, so the caps are per
// response, not per pull: a pull's total is the small caps plus up to the pack
// cap. Tests lower these; they must not run in parallel and must restore them.
var (
	// maxPackBytes caps a successful git-upload-pack response (the packfile).
	maxPackBytes = int64(256) << 20 // 256 MiB
	// maxErrorBodyBytes caps a non-2xx error response body. go-git's NewErr
	// buffers that body into memory and ignores a read error, so the cap keeps
	// the buffer well under any memory limit.
	maxErrorBodyBytes = int64(64) << 10 // 64 KiB
	// maxAdvertBytes caps the GET /info/refs advertisement.
	maxAdvertBytes = int64(8) << 20 // 8 MiB
	// defaultCapBytes caps any response that is not one of the three above.
	defaultCapBytes = int64(64) << 10 // 64 KiB
)

// capForResponse returns the byte cap for one HTTP response. A non-2xx status is
// an error body regardless of method or path; otherwise the request method and
// path decide. Anything unexpected gets the small default cap.
func capForResponse(res *http.Response) int64 {
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return maxErrorBodyBytes
	}
	if res.Request != nil {
		path := res.Request.URL.Path
		switch {
		case res.Request.Method == http.MethodGet && strings.HasSuffix(path, "/info/refs"):
			return maxAdvertBytes
		case res.Request.Method == http.MethodPost && strings.HasSuffix(path, "/git-upload-pack"):
			return maxPackBytes
		}
	}
	return defaultCapBytes
}

// countReader caps the bytes read from r. It lets a response be read up to
// limit bytes in total and fails on the byte past the limit, closing the
// underlying reader so the server cannot keep the transfer alive. A response of
// exactly limit bytes reads cleanly; the next read sees the underlying end.
type countReader struct {
	r      io.Reader
	close  func() error
	limit  int64
	read   atomic.Int64
	failed atomic.Bool
}

func (c *countReader) Read(p []byte) (int, error) {
	// Once the cap is passed every later read reports the same limit error;
	// reading the closed underlying body again would surface an opaque
	// "read on closed response body" in place of it.
	if c.failed.Load() {
		return 0, &fetchDataLimitError{limit: c.limit}
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := c.r.Read(p)
	if n > 0 {
		if total := c.read.Add(int64(n)); total > c.limit {
			c.failed.Store(true)
			// Close now so the server cannot keep the transfer alive; a later
			// Close by go-git is a harmless no-op on an already-closed body.
			_ = c.Close()
			// Deliver only the bytes within the limit. This read may cross the
			// limit, but the failed flag stops every later read at the limit.
			return int(c.limit - (total - int64(n))), &fetchDataLimitError{limit: c.limit}
		}
	}
	return n, err
}

// Close closes the underlying reader. It satisfies io.ReadCloser so the wrapper
// can stand in for an HTTP response body.
func (c *countReader) Close() error {
	if c.close != nil {
		return c.close()
	}
	return nil
}

// countingRoundTripper wraps go-git's HTTP transport and caps each response
// body. It delegates to http.DefaultTransport, so proxy environment, TLS
// verification, HTTP/2 and transparent decompression are unchanged; bytes are
// counted as the default transport hands them over (after decompression), which
// is what the packfile parser consumes.
type countingRoundTripper struct{ base http.RoundTripper }

func (t *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if res != nil && res.Body != nil {
		res.Body = &countReader{r: res.Body, close: res.Body.Close, limit: capForResponse(res)}
	}
	return res, nil
}

// sshFetchCap tracks the bytes one SSH pull received and whether it passed the
// cap. x/crypto/ssh may replace the connection's read error with an opaque one,
// so the hit flag — not errors.Is on the returned error — is what records that
// the cap was reached; ended then names the limit.
type sshFetchCap struct {
	limit int64
	read  atomic.Int64
	hit   atomic.Bool
}

// add records n received bytes and reports whether the connection is now over
// the cap. It is nil-safe.
func (c *sshFetchCap) add(n int64) bool {
	if c == nil {
		return false
	}
	if total := c.read.Add(n); total > c.limit {
		c.hit.Store(true)
		return true
	}
	return false
}

// ended returns an error naming the fetch limit when the cap was hit, else err.
// It is nil-safe and a no-op when the cap was not reached. The opaque SSH error
// is dropped: the limit is the actionable fact, and echoing the transport's text
// could surface bytes the server sent.
func (c *sshFetchCap) ended(err error) error {
	if c == nil || err == nil || !c.hit.Load() {
		return err
	}
	return &fetchDataLimitError{limit: c.limit}
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n/(1<<20))
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n/(1<<10))
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

func init() {
	// Install the capped HTTP transport once, at package load. client.Protocols
	// is an unlocked package map that tests swap and restore; a lazy install
	// could capture a test double permanently. The wrapper delegates to go-git's
	// transport/http (githttp.NewClient), so the auth methods, proxy
	// environment, TLS verification and redirect policy are go-git's own; only
	// res.Body is wrapped.
	//
	// go-git's newSession type-asserts c.client.Transport.(*http.Transport) when
	// an endpoint carries a client cert, CA bundle, insecure-skip-TLS or proxy
	// option. BlogFlow sets none today (endpoints come from the URL only;
	// bindSSH passes empty ProxyOptions for non-SSH), so that path is not
	// reached. A future endpoint TLS option must move this wrapper inside the
	// *http.Transport rather than wrapping it.
	rt := &countingRoundTripper{base: http.DefaultTransport}
	client.InstallProtocol("http", githttp.NewClient(&http.Client{Transport: rt}))
	client.InstallProtocol("https", githttp.NewClient(&http.Client{Transport: rt}))
}
