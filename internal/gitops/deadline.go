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

var (
	boundPulls     sync.Map // id -> context.Context
	boundSeq       atomic.Uint64
	errNoBoundPull = errors.New("gitops: the connection of this pull is no longer available")
)

func init() {
	proxy.RegisterDialerType(boundScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		ctx, ok := boundPulls.Load(u.Host)
		if !ok {
			// Never fall back to a direct dial: it would have no limit.
			return nil, errNoBoundPull
		}
		return boundDialer{ctx.(context.Context)}, nil
	})
}

type boundDialer struct{ ctx context.Context }

func (d boundDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(d.ctx, network, addr)
}

// DialContext ignores go-git's context, which go-git cancels as soon as the dial
// returns. proxy.Dial is what go-git itself calls: ALL_PROXY still applies.
func (d boundDialer) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	conn, err := proxy.Dial(d.ctx, network, addr)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	return conn, nil
}

// bindSSH ties an SSH connection for fetchURL to ctx; call release when go-git
// is done. Other transports get empty options: HTTP would use the URL as a proxy.
func bindSSH(ctx context.Context, fetchURL string) (transport.ProxyOptions, func()) {
	ep, err := transport.NewEndpoint(fetchURL)
	if err != nil || ep.Protocol != "ssh" {
		return transport.ProxyOptions{}, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	id := strconv.FormatUint(boundSeq.Add(1), 10)
	boundPulls.Store(id, ctx)
	return transport.ProxyOptions{URL: boundScheme + "://" + id}, func() {
		boundPulls.Delete(id)
		// go-git leaves the connection open when the server refuses exec.
		cancel()
	}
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
