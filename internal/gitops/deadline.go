package gitops

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/net/proxy"
)

// go-git dials SSH and runs the handshake and the exec request with no context.
// Its only hook for the connection is a proxy URL, so bindSSH hands it
// boundScheme://<id>, whose dialer closes the connection when pull <id> ends.
const boundScheme = "blogflow-pull"

// boundPull is the per-pull state the bound dialer needs: the context that ends
// the connection and the fetch-data cap the connection is limited to (#397).
type boundPull struct {
	ctx context.Context
	cap *sshFetchCap
}

var (
	boundPulls     sync.Map // id -> *boundPull
	boundSeq       atomic.Uint64
	errNoBoundPull = errors.New("gitops: the connection of this pull is no longer available")
)

func init() {
	proxy.RegisterDialerType(boundScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		bp, ok := boundPulls.Load(u.Host)
		if !ok {
			// Never fall back to a direct dial: it would have no limit.
			return nil, errNoBoundPull
		}
		bound := bp.(*boundPull)
		return boundDialer{ctx: bound.ctx, cap: bound.cap}, nil
	})
}

type boundDialer struct {
	ctx context.Context
	cap *sshFetchCap
}

func (d boundDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(d.ctx, network, addr)
}

// DialContext ignores go-git's context, which go-git cancels as soon as the dial
// returns. proxy.Dial is what go-git itself calls: ALL_PROXY still applies. The
// dial itself is bounded by the silence limit too (#524): a server that does
// not accept the connection within pullIdleTimeout fails the pull with the
// same error a silent read produces, so HTTP and SSH carry the same
// guarantee. The connection is wrapped so the bytes it receives are counted
// against the fetch data cap (#397) and the reads against the silence limit.
func (d boundDialer) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	// The limit is captured once: the connection's goroutines must not read
	// the package var after the pull ends (a test lowers it and restores it
	// through t.Cleanup; -race catches the overlap).
	idle := pullIdleTimeout
	dialCtx, cancel := context.WithTimeout(d.ctx, idle)
	conn, err := proxy.Dial(dialCtx, network, addr)
	// Classify from the dial's own budget, before cancel(): after it the
	// child reads Canceled, and a timeout error alone does not say whose
	// deadline fired — an OS connect timeout is a net.Error timeout while the
	// budget is still live, and a startup pull's inherited total deadline can
	// be the earlier one.
	if err != nil {
		dl, _ := dialCtx.Deadline()
		pd, hasPD := d.ctx.Deadline()
		err = dialIdleErr(idle, dialBudgetExpired(d.ctx.Err(), err, time.Now(), dl, pd, hasPD), err)
	}
	cancel()
	if err != nil {
		return nil, err
	}
	context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	// Wrapper order, outermost first: cappedConn counts the bytes received
	// against the fetch data cap (#397); idleConn re-arms the read deadline
	// that ends the silence (#524). A timeout never carries bytes, so a
	// capped read and an idle read cannot collide.
	return &cappedConn{Conn: &idleConn{Conn: conn, cap: d.cap, idle: idle}, cap: d.cap}, nil
}

// dialBudgetExpired reports whether the dial's own silence budget had run out
// when proxy.Dial returned. It compares DEADLINES, the way httpIdleWatch.run
// does: a context's error can lag its deadline by the timer callback's
// latency, and the netpoller can report the socket deadline before either
// context's error is visible at all, so neither error alone says whose limit
// fired. A pullErr means the pull ended first — a shutdown or the pull's own
// total limit — not silence. totalWins keeps the startup shape: the dial's
// deadline inherits the parent's, and when the pull's total is the earlier (or
// equal) deadline, its expiry is the total limit's to report.
func dialBudgetExpired(pullErr, dialErr error, now, dl, pd time.Time, hasPD bool) bool {
	totalWins := hasPD && !dl.Before(pd)
	expired := dialErr == context.DeadlineExceeded || !now.Before(dl)
	return expired && pullErr == nil && !totalWins
}

// dialIdleErr classifies a failed SSH dial. The pull ends at the silence
// limit only when the dial's own budget expired (dialBudgetExpired) while the
// pull context was still alive, and the error is one a silent dial produces:
// a net.Error whose Timeout() is true. That one arm matches every shape the
// silence takes — a bare context.DeadlineExceeded (which satisfies net.Error
// with Timeout() true) and every socket-deadline chain (*net.OpError around
// poll.DeadlineExceededError) alike. The Timeout() requirement keeps a
// refused or DNS error that lands at the expiry edge from being labelled
// silence; with the budget gate, an OS connect timeout while the budget is
// still live is outside it, so that case keeps its own error. Every other
// failure keeps the original error, so the total-limit text stays truthful.
func dialIdleErr(idle time.Duration, budget bool, err error) error {
	if err == nil || !budget {
		return err
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &pullIdleError{idle: idle}
	}
	return err
}

// cappedConn counts the bytes read from an SSH connection and fails the pull
// once the fetch data cap is passed, closing the connection so the server cannot
// keep the transfer alive. x/crypto/ssh reads through it; the hit is recorded on
// the cap so bindSSH's caller can name the limit even when ssh reports an opaque
// error in place of this one.
type cappedConn struct {
	net.Conn
	cap *sshFetchCap
}

func (c *cappedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.cap.add(int64(n)) {
		_ = c.Close()
		// Deliver only the bytes within the limit. This read may cross the
		// limit, but closing the conn stops every later read at the limit.
		return int(c.cap.limit - (c.cap.read.Load() - int64(n))), &fetchDataLimitError{limit: c.cap.limit}
	}
	return n, err
}

// bindSSH ties an SSH connection for fetchURL to ctx; call release when go-git
// is done. The returned *sshFetchCap limits the bytes the connection receives and
// names the limit if that cap is passed; it is nil for other transports, whose
// data is capped by the HTTP transport wrapper instead. Other transports get
// empty options: HTTP would use the URL as a proxy.
func bindSSH(ctx context.Context, fetchURL string) (transport.ProxyOptions, func(), *sshFetchCap) {
	ep, err := transport.NewEndpoint(fetchURL)
	if err != nil || ep.Protocol != "ssh" {
		return transport.ProxyOptions{}, func() {}, nil
	}
	fetchCap := &sshFetchCap{limit: maxPackBytes, idle: pullIdleTimeout}
	ctx, cancel := context.WithCancel(ctx)
	id := strconv.FormatUint(boundSeq.Add(1), 10)
	boundPulls.Store(id, &boundPull{ctx: ctx, cap: fetchCap})
	return transport.ProxyOptions{URL: boundScheme + "://" + id}, func() {
		boundPulls.Delete(id)
		// go-git leaves the connection open when the server refuses exec.
		cancel()
	}, fetchCap
}

// pullEnded says why a transfer failed when its context has ended. The
// transport's own error may not say so, for example EOF.
func pullEnded(ctx context.Context, err error) error {
	ended := ctx.Err()
	// A socket deadline taken from ctx can fire just before ctx's own timer.
	if dl, ok := ctx.Deadline(); ended == nil && ok && !time.Now().Before(dl) {
		ended = context.DeadlineExceeded
	}
	switch {
	case err == nil || ended == nil:
		return err
	case errors.Is(ended, context.DeadlineExceeded):
		return fmt.Errorf("the pull did not finish within its time limit: %w: %w", ended, err)
	default:
		return fmt.Errorf("%w: %w", ended, err)
	}
}
