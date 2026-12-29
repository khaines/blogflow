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
// connection is wrapped so the bytes it receives are counted against the fetch
// data cap (#397).
func (d boundDialer) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	conn, err := proxy.Dial(d.ctx, network, addr)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	return &cappedConn{Conn: conn, cap: d.cap}, nil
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
	fetchCap := &sshFetchCap{limit: maxPackBytes}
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
