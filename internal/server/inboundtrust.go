package server

import (
	"net/http"
	"net/netip"
	"sort"
	"strings"

	blogotel "github.com/khaines/blogflow/internal/otel"
)

// correlationHeaders lists the request headers that carry caller-supplied
// correlation state: the request ID, then every header name the registered
// propagator writes (see otel.Propagator), sorted so the order is stable.
//
// It is computed once. The names come from the propagator itself rather than from
// a hand-kept list, so the set deleted below and the set extracted by otelhttp
// cannot drift by accident. A propagator that reads a header it does not write
// (B3, for example) needs that name added here by hand.
var correlationHeaders = buildCorrelationHeaders()

// buildCorrelationHeaders returns the header names the trust middleware deletes.
func buildCorrelationHeaders() []string {
	fields := blogotel.Propagator().Fields()
	sorted := append([]string(nil), fields...)
	sort.Strings(sorted)
	out := make([]string, 0, len(sorted)+1)
	out = append(out, requestIDHeader)
	for _, h := range sorted {
		if h != requestIDHeader {
			out = append(out, h)
		}
	}
	return out
}

// carrierPrivatePrefixes are the address blocks that are not public but are not
// covered by netip's helpers either.
var carrierPrivatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // RFC 6598 carrier-grade NAT
}

// isTrustedPeer reports whether the direct TCP peer of the request is one of
// the configured trusted proxies (server.trusted_proxy_cidrs).
//
// This is the trust boundary for all caller-supplied correlation state: the
// inbound X-Request-Id, traceparent/tracestate and baggage headers are only
// honoured when the connection itself comes from a trusted proxy. Anyone who
// can connect directly to the listener is untrusted, even if they set
// X-Forwarded-For, because forwarded headers are not consulted here — only
// RemoteAddr is.
func (s *Server) isTrustedPeer(r *http.Request) bool {
	if s.ipResolver == nil {
		return false
	}
	return s.ipResolver.isTrusted(extractIP(r.RemoteAddr))
}

// inboundTrustMiddleware removes caller-supplied correlation state from requests
// that did not arrive from a trusted proxy.
//
// otelhttp extracts the W3C trace context and baggage from these headers, and
// requestIDMiddleware adopts the request ID from its header. Deleting the headers
// first is what makes the boundary hold: the span starts as a new root with no
// parent and no link, no baggage member reaches a handler or a span, and the
// request ID is generated rather than adopted. Trusted proxies keep passing them
// through untouched, so inbound spans are still joined across the proxy hop.
//
// The middleware must run before requestIDMiddleware and before otelhttp in the
// chain (see Server.middleware) and mutates only the incoming request's own
// header map, which no middleware outside this chain has a reference to.
//
// This is the only place that acts on the trust decision for these headers;
// noteUnlistedProxy observes it and logs.
func (s *Server) inboundTrustMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isTrustedPeer(r) {
			for _, h := range correlationHeaders {
				r.Header.Del(h)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// noteUnlistedProxy logs, once per process, the first time a request from a
// private address carries one of the correlation headers that
// inboundTrustMiddleware is about to remove.
//
// It is the one signal an operator gets that a proxy is not listed, because a
// refusal is otherwise silent: metric counters on a public site mostly count
// scanners, and a per-peer warning needs a table keyed on client-chosen input.
// The latch is a single atomic.Bool, so the process keeps no per-peer state:
// after the one line is written, every later request costs one atomic load.
//
// The peer must be an address only the operator's own network can use
// (loopback, private, link-local or carrier-grade NAT, IPv4-mapped forms
// included). A public peer is not reported: on a directly reachable site every
// visitor would otherwise trigger the line. An address carrying an IPv6 zone
// never matches the configured list, so it is not reported either — the list
// cannot be the problem there.
//
// It wraps the middleware chain on the main listener only: the ops listener
// serves scrapes and probes, not visitor traffic.
func (s *Server) noteUnlistedProxy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.unlistedProxyNoted.Load() && s.removesCorrelationHeaders(r) {
			if s.unlistedProxyNoted.CompareAndSwap(false, true) {
				s.logger.Info("inbound correlation headers removed",
					"peer_ip", extractIP(r.RemoteAddr),
					"headers", strings.Join(s.presentCorrelationHeaders(r), ","),
					"hint", inboundHeadersRemovedHint,
				)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// removesCorrelationHeaders reports whether the request is one the trust
// middleware removes headers from and that is worth reporting: an unlisted peer
// on a private address, carrying at least one of the headers.
func (s *Server) removesCorrelationHeaders(r *http.Request) bool {
	if s.isTrustedPeer(r) {
		return false
	}
	if !isPrivatePeerAddress(extractIP(r.RemoteAddr)) {
		return false
	}
	return len(s.presentCorrelationHeaders(r)) > 0
}

// presentCorrelationHeaders returns the correlation header names present on the
// request, in correlationHeaders order.
func (s *Server) presentCorrelationHeaders(r *http.Request) []string {
	var present []string
	for _, h := range correlationHeaders {
		if len(r.Header.Values(h)) > 0 {
			present = append(present, h)
		}
	}
	return present
}

// isPrivatePeerAddress reports whether addr is an address that belongs to a
// private network rather than to the public internet: loopback, RFC 1918,
// IPv6 unique-local, link-local, or RFC 6598 carrier-grade NAT. IPv4-mapped
// IPv6 forms are unmapped first. An address carrying a zone is never private
// here: it cannot match a configured proxy, so reporting it would only mislead.
func isPrivatePeerAddress(addr string) bool {
	if addr == "" {
		return false
	}
	parsed, err := netip.ParseAddr(addr)
	if err != nil || parsed.Zone() != "" {
		return false
	}
	parsed = parsed.Unmap()
	if parsed.IsLoopback() || parsed.IsPrivate() || parsed.IsLinkLocalUnicast() {
		return true
	}
	for _, prefix := range carrierPrivatePrefixes {
		if prefix.Contains(parsed) {
			return true
		}
	}
	return false
}

// inboundHeadersRemovedHint is the advice on the refusal line. The message, peer_ip
// and headers fields are stable; this hint may change.
const inboundHeadersRemovedHint = "logged once per start; if this address belongs only to your own proxy, see Client IP resolution in the deployment guide; do not list a Docker gateway or a node address"
