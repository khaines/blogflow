package server

import "net/http"

// Headers that carry caller-supplied distributed-tracing state. They are W3C
// trace context (https://www.w3.org/TR/trace-context/) and OpenTelemetry
// baggage header names; the OTel packages keep them unexported, so they are
// repeated here.
const (
	traceParentHeader = "traceparent"
	traceStateHeader  = "tracestate"
	baggageHeader     = "baggage"
)

// inboundTraceHeaders lists the request headers that may only be adopted from
// a trusted peer.
var inboundTraceHeaders = [3]string{traceParentHeader, traceStateHeader, baggageHeader}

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

// isPublicEndpoint is the otelhttp.WithPublicEndpointFn predicate: it reports
// whether the request must be treated as coming from an untrusted public
// client, in which case otelhttp starts a new root span instead of adopting
// the inbound trace context as the parent (the inbound context is only linked).
func (s *Server) isPublicEndpoint(r *http.Request) bool {
	return !s.isTrustedPeer(r)
}

// inboundTrustMiddleware removes caller-supplied trace context from requests
// that did not arrive from a trusted proxy.
//
// otelhttp extracts the W3C trace context and baggage from these headers
// before the request reaches any handler, and the extracted baggage stays in
// the request context even when the span is started as a new root. Deleting
// the headers for untrusted peers therefore closes both halves of the
// trace-context problem: no attacker-chosen trace_id can parent a BlogFlow
// span, and no attacker baggage can ride along into spans, logs or outbound
// calls. Trusted proxies
// keep passing trace context through untouched so inbound spans are still
// joined across the proxy hop.
//
// The middleware must run before otelhttp in the chain (see Server.middleware)
// and mutates only the incoming request's own header map, which no middleware
// outside this chain has a reference to.
func (s *Server) inboundTrustMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isTrustedPeer(r) {
			for _, h := range inboundTraceHeaders {
				r.Header.Del(h)
			}
		}
		next.ServeHTTP(w, r)
	})
}
