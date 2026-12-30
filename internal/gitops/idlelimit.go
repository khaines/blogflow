package gitops

// This file ends a content-sync pull when the Git server sends no data
// (issue #524). The pull time limit (syncPullTimeout, 10 minutes) bounds the
// total; this bounds the silence: a pull whose server sends no byte for
// pullIdleTimeout ends there, over HTTP, HTTPS and SSH alike, so the single
// sync worker is free for the next delivery minutes earlier than the total
// would allow. The startup pull carries the same limit: its total is 2 minutes
// too, and the total stays the limit that fires there (the watchdog does not
// claim a silence whose parent context has already ended).
//
// The limit is a constant, not a setting, like the fetch data caps (#397).
// Any byte received resets it — the response headers, the advertisement and
// the pack alike — so a slow download that keeps sending data is not affected.
// A server that computes the pack before it sends anything is silent during
// the compute and counts as silent; the measured compute time of a pack at the
// top of the realistic size range is far under the limit (the deployment
// guide's troubleshooting row states the caveat).
//
// The hit is mapped to a fixed error that names the limit and never echoes a
// byte the server sent, in one place per transport: the watchdog's hit flag
// for HTTP and HTTPS (this file) and sshFetchCap.ended (fetchlimit.go) for
// SSH, where x/crypto/ssh may replace the read error with an opaque one.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"
)

// pullIdleTimeout ends a pull whose server has sent no data for this long.
// Tests lower it and restore it through t.Cleanup; they must not run in
// parallel.
var pullIdleTimeout = 2 * time.Minute

// errPullIdle marks a pull the server left silent past pullIdleTimeout. It is
// a plain transport error: pullFailureNeedsReclone does not match it, so a
// silent server keeps the checkout and does not start a re-clone.
var errPullIdle = errors.New("gitops: the Git server sent no data")

// pullIdleError names the silence limit that was passed. Its text is fixed and
// comes from BlogFlow; it never echoes a byte the server sent.
type pullIdleError struct{ idle time.Duration }

func (e *pullIdleError) Error() string {
	return fmt.Sprintf("%s for %s", errPullIdle.Error(), e.idle)
}

func (e *pullIdleError) Unwrap() error { return errPullIdle }

// idleLimitError returns the plain silence-limit error when err carries an
// idle hit, else err. The hit is replaced, not wrapped, on purpose: go-git's
// request errors carry the request URL with its query, and the credential
// redaction runs from a "?" to the end of the line, swallowing every text
// after it — including this error's own. The repository the pull targeted is
// an attribute of every line that reports the failure, so the clean fixed
// text is what the operator can search the log for. An existing *pullIdleError
// in the chain keeps the limit it was built with: the text must name the
// limit that fired, which a test may have lowered from the package var. The
// normalisation reaches a hit only when the chain is unwrappable: go-git wraps
// transport errors in plumbing.UnexpectedError, which has no Unwrap (v5.19.5),
// so a hit wrapped there is not normalised and the log keeps go-git's raw
// text — #546.
func idleLimitError(err error) error {
	if err != nil {
		var idleErr *pullIdleError
		if errors.As(err, &idleErr) {
			return &pullIdleError{idle: idleErr.idle}
		}
		if errors.Is(err, errPullIdle) {
			return &pullIdleError{idle: pullIdleTimeout}
		}
	}
	return err
}

// httpIdleWatch is the per-request silence watchdog for HTTP and HTTPS. All
// of its state is local to one countingRoundTripper.RoundTrip call — the round
// tripper is one shared instance for both schemes, so nothing per-request may
// live on it. The clock derives from pullIdleTimeout: the goroutine checks
// every min(time.Second, pullIdleTimeout/4) whether the last received byte —
// the response headers or any body read — is older than the limit.
//
// On breach it records the hit and cancels its own child context, which
// aborts the request and closes the connection, so no stuck read can keep the
// sync busy. The goroutine exits on every path: the child context done, which
// stop, body Close, body EOF and the hit all arrange. It never cancels the
// pull's own context.
type httpIdleWatch struct {
	parent   context.Context
	cancel   context.CancelFunc
	limit    time.Duration // the limit captured at creation, never re-read
	lastByte atomic.Int64  // Unix nanos of the last received byte
	hit      atomic.Bool   // the silence limit was passed; the request was cancelled
	done     chan struct{} // closed when the watchdog goroutine returns
}

// newHTTPIdleWatch returns the watchdog for one request and the child context
// the request must carry: cancelling it aborts the request, which is what the
// breach does. The limit is captured here, once: the watchdog goroutine must
// not read the package var after the request ends, because a test lowers the
// var and restores it through t.Cleanup while this goroutine may still be
// ticking — a race the -race CI jobs catch.
func newHTTPIdleWatch(parent context.Context) (*httpIdleWatch, context.Context) {
	ctx, cancel := context.WithCancel(parent)
	w := &httpIdleWatch{parent: parent, cancel: cancel, limit: pullIdleTimeout, done: make(chan struct{})}
	w.touch()
	go w.run(ctx)
	return w, ctx
}

// touch records a received byte and resets the silence clock.
func (w *httpIdleWatch) touch() { w.lastByte.Store(time.Now().UnixNano()) }

// stop ends the watchdog. The child context is also what aborts the request,
// so calling it after the request is complete is harmless.
func (w *httpIdleWatch) stop() { w.cancel() }

func (w *httpIdleWatch) run(ctx context.Context) {
	defer close(w.done)
	tick := time.NewTicker(min(time.Second, w.limit/4))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// A parent that has ended is a shutdown or the pull's own total
			// limit, not silence: the total-limit text must win there.
			if w.parent.Err() != nil {
				return
			}
			now := time.Now()
			idleEnd := time.Unix(0, w.lastByte.Load()).Add(w.limit)
			if pd, ok := w.parent.Deadline(); ok && !idleEnd.Before(pd) {
				// The total limit is the earlier (or equal) one, so it is the
				// limit that must end the pull, and its own timer reports it.
				// At startup the two limits are the same number, so the total
				// stays the one that fires — and because every later received
				// byte only pushes the silence end further out, this stays true
				// for the whole pull. Comparing the deadlines instead of the
				// parent's error makes this deterministic: the parent's error
				// can lag its deadline by the timer callback's latency.
				return
			}
			if !now.Before(idleEnd) {
				w.hit.Store(true)
				w.cancel()
				return
			}
		}
	}
}

// idleConn re-arms a read deadline of pullIdleTimeout before every read, so a
// read that receives nothing for that long is the server's silence, not the
// pull's total limit. It is the SSH half of the silence limit: the TCP read,
// the handshake, the advertisement and the pack all read through it. The
// deadline is re-armed before every read, never left running while the parser
// works between reads.
//
// A timeout can only come from this deadline: nothing else sets one on the
// connection, and the pull context closes the connection instead of letting a
// deadline expire, so a connection closed by cancellation never reads as a
// hit. x/crypto/ssh may replace the returned error with an opaque one, so the
// hit is recorded on the fetch cap (sshFetchCap.markIdle) and ended() names
// the limit there.
type idleConn struct {
	net.Conn
	cap  *sshFetchCap
	idle time.Duration // the limit captured at construction, never re-read
}

func (c *idleConn) Read(p []byte) (int, error) {
	// A connection without deadlines gets no silence limit; the pull's total
	// limit still bounds it. Every connection BlogFlow dials is a TCP
	// connection, which supports deadlines.
	_ = c.SetReadDeadline(time.Now().Add(c.idle))
	n, err := c.Conn.Read(p)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		// Two minutes without a byte: close now so the server cannot keep the
		// transfer alive, and name the limit.
		c.cap.markIdle()
		_ = c.Close()
		return 0, &pullIdleError{idle: c.idle}
	}
	return n, err
}
