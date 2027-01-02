// Package server provides BlogFlow's HTTP server with middleware,
// routing, health checks, and graceful shutdown.
package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/csp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// ContentChecker reports how many posts are available. Implementations must
// be safe for concurrent use (the handler calls PostCount on every request).
type ContentChecker interface {
	PostCount() int
}

// Server is the BlogFlow HTTP server.
type Server struct {
	httpServer *http.Server
	opsServer  *http.Server // ops/observability listener; nil when no ops port is configured
	mux        *http.ServeMux
	config     *config.Config
	logger     *slog.Logger
	ready      atomic.Bool
	readyCh    chan struct{}
	readyOnce  sync.Once
	// opsReadyCh is closed once the ops listener is bound; see OpsReady.
	opsReadyCh     chan struct{}
	opsReadyOnce   sync.Once
	ipResolver     *ClientIPResolver
	strictCSP      string // Content-Security-Policy sent by securityHeadersMiddleware
	hsts           string // Strict-Transport-Security sent by it; "" sends none
	contentChecker atomic.Pointer[ContentChecker]
	// unlistedProxyNoted latches the one "inbound correlation headers removed"
	// line the process may write (see noteUnlistedProxy).
	unlistedProxyNoted atomic.Bool
}

// maxHeaderBytes limits the request line and headers on both listeners; the
// request body is not counted, and net/http lets a few KiB more through. The
// time limit for the same bytes is ReadHeaderTimeout.
const maxHeaderBytes = 64 << 10

// New creates a new BlogFlow server.
func New(cfg *config.Config, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}

	mux := http.NewServeMux()

	ipResolver, err := NewClientIPResolver(cfg.Server.TrustedProxyCIDRs)
	if err != nil {
		logger.Error("invalid trusted proxy CIDR", "error", err)
		panic(fmt.Sprintf("server: invalid trusted proxy CIDR: %v", err))
	}

	s := &Server{
		mux:        mux,
		config:     cfg,
		logger:     logger,
		readyCh:    make(chan struct{}),
		opsReadyCh: make(chan struct{}),
		ipResolver: ipResolver,
		// The strict policy never changes for the life of the process (it is
		// built from the startup config), so build it once instead of joining
		// ten directives on every request.
		strictCSP: csp.Policy(cfg, csp.Strict),
		hsts:      HSTSHeader(cfg),
	}

	s.httpServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           s.publicPathGuard(s.noteUnlistedProxy(s.middleware(mux))),
		ReadTimeout:       cfg.Server.ReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	if opsPort := cfg.Server.EffectiveOpsPort(); opsPort > 0 {
		opsMux := http.NewServeMux()
		opsMux.Handle("GET /metrics", MetricsHandler())
		opsMux.HandleFunc("GET /healthz", s.healthHandler)
		opsMux.HandleFunc("GET /readyz", s.readyHandler)
		opsMux.HandleFunc("GET /readyz/content", s.contentReadyHandler)
		s.opsServer = &http.Server{
			Addr:              net.JoinHostPort(cfg.Server.OpsBindHost(), strconv.Itoa(opsPort)),
			Handler:           s.middleware(opsMux),
			ReadTimeout:       cfg.Server.ReadTimeout,
			ReadHeaderTimeout: 5 * time.Second,
			WriteTimeout:      cfg.Server.WriteTimeout,
			IdleTimeout:       cfg.Server.IdleTimeout,
			MaxHeaderBytes:    maxHeaderBytes,
		}
	}

	// This is the one place the timeout values are bound into a listener, so it is
	// also the one place that may say they are in effect. Both listeners take the
	// same three values; a config reload cannot change them without a restart
	// (cmd/blogflow warns when one changes). ReadHeaderTimeout is not configurable
	// and stays fixed above.
	logger.Info("server timeouts effective",
		"read_timeout", s.httpServer.ReadTimeout,
		"write_timeout", s.httpServer.WriteTimeout,
		"idle_timeout", s.httpServer.IdleTimeout,
		"minimum", config.MinServerTimeout,
	)

	// One line, in every state, saying where /metrics is served. The state is read
	// from the listeners that were just built, so the line cannot disagree with
	// what the process will do. WARN only when anyone who can reach the site can
	// read /metrics; the default (nothing served) is INFO, because warning on the
	// correct default teaches operators to ignore warnings.
	served := "none"
	switch {
	case cfg.Server.MetricsPublic && s.opsServer != nil:
		served = "public+ops"
	case cfg.Server.MetricsPublic:
		served = "public"
	case s.opsServer != nil:
		served = "ops"
	}
	opsPort := cfg.Server.EffectiveOpsPort()
	attrs := []any{"served", served, "public", cfg.Server.MetricsPublic, "ops_port", opsPort}
	switch served {
	case "public", "public+ops":
		attrs = append(attrs, "hint", publicMetricsHint)
		logger.Warn("metrics exposure", attrs...)
	case "none":
		attrs = append(attrs, "hint", noMetricsHint)
		logger.Info("metrics exposure", attrs...)
	default:
		logger.Info("metrics exposure", attrs...)
	}

	// One line, once per start, saying which source lists the policy in use
	// carries. The values are the effective lists, resolved the same way the
	// policy resolves them, so the line cannot disagree with the header. It is
	// INFO even though the default allows images and fonts from any https host:
	// the default is the correct one for this release, and warning on a correct
	// default is how operators learn to ignore warnings. The hint is only added
	// while a list really allows any host, so a narrowed site gets a quiet line.
	cspAttrs := []any{
		"img_src", csp.Sources(cfg, config.CSPImgSrc),
		"font_src", csp.Sources(cfg, config.CSPFontSrc),
		"style_src", csp.Sources(cfg, config.CSPStyleSrc),
		"upgrade_insecure_requests", csp.UpgradeInsecureRequests(cfg),
	}
	if csp.WidestHostAllowed(cfg) {
		cspAttrs = append(cspAttrs, "hint", cspAnyHostHint)
	}
	logger.Info("content security policy", cspAttrs...)

	// One line, once per start, saying which proxies BlogFlow believes. Both
	// listeners read the trust rule from the resolver built above, so the line
	// cannot disagree with what the process does. WARN only when an entry is so
	// wide that it includes public addresses: the list then trusts visitors, not
	// a proxy. The default (nothing trusted) is INFO, because warning on the
	// correct default teaches operators to ignore warnings.
	trustedProxies := s.ipResolver.TrustedProxies()
	trustedAttrs := []any{"trusted_proxy_cidrs", trustedProxies}
	switch {
	case trustedProxies == "none":
		trustedAttrs = append(trustedAttrs, "hint", noTrustedProxyHint)
		logger.Info("trusted proxies", trustedAttrs...)
	case s.ipResolver.HasWideEntry():
		trustedAttrs = append(trustedAttrs, "hint", wideTrustedProxyHint)
		logger.Warn("trusted proxies", trustedAttrs...)
	default:
		logger.Info("trusted proxies", trustedAttrs...)
	}

	return s
}

// The hints on the two ends of the trusted proxies line. Only the message,
// trusted_proxy_cidrs, running_trusted_proxy_cidrs and config_trusted_proxy_cidrs
// fields are stable; the hint text may change.
const (
	noTrustedProxyHint   = "correct if no proxy is in front of BlogFlow; otherwise client_ip is the proxy's address, and its request IDs and traces are not used: see Client IP resolution in the deployment guide"
	wideTrustedProxyHint = "an entry this wide includes public addresses, so visitors can choose their own client_ip, request_id and trace, and get past webhook allowed_ips: list only your proxy's address and restart"
)

// The hints on the two ends of the metrics exposure line. Only the message,
// served, public, ops_port, running_* and config_* fields are stable; the hint
// text may change.
const (
	noMetricsHint     = "/metrics is off; to scrape it, set server.ops_port and let only your scraper reach that port"
	publicMetricsHint = "anyone who can open the site can read /metrics; use server.ops_port instead of server.metrics_public"

	// cspAnyHostHint is added to the content security policy line while the
	// image or font list still allows any host.
	cspAnyHostHint = "visitors' browsers may load images or fonts from any host; to limit that, set BLOGFLOW_SERVER_CSP_IMG_SRC and BLOGFLOW_SERVER_CSP_FONT_SRC, then restart"
)

// RouteOptions holds the handler functions injected into the server.
type RouteOptions struct {
	HomeHandler      http.HandlerFunc
	ListHandler      http.HandlerFunc
	PostsListHandler http.HandlerFunc
	PostHandler      http.HandlerFunc
	PageHandler      http.HandlerFunc
	TagHandler       http.HandlerFunc
	FeedHandler      http.HandlerFunc
	SitemapHandler   http.HandlerFunc
	SearchHandler    http.HandlerFunc
	WebhookHandler   http.HandlerFunc
	StaticFS         fs.FS
}

// RegisterRoutes sets up all HTTP routes. Call this after content and theme are loaded.
// contentHandler, pageHandler, etc. are injected as http.HandlerFunc.
func (s *Server) RegisterRoutes(opts RouteOptions) {
	// Nil-handler guards for required routes.
	if opts.HomeHandler == nil {
		panic("server: RegisterRoutes requires HomeHandler")
	}
	if opts.ListHandler == nil {
		panic("server: RegisterRoutes requires ListHandler")
	}
	if opts.PostsListHandler == nil {
		panic("server: RegisterRoutes requires PostsListHandler")
	}
	if opts.PostHandler == nil {
		panic("server: RegisterRoutes requires PostHandler")
	}
	if opts.PageHandler == nil {
		panic("server: RegisterRoutes requires PageHandler")
	}
	if opts.TagHandler == nil {
		panic("server: RegisterRoutes requires TagHandler")
	}
	if opts.SitemapHandler == nil {
		panic("server: RegisterRoutes requires SitemapHandler")
	}

	// Content routes
	s.mux.HandleFunc("GET /{$}", opts.HomeHandler)
	s.mux.HandleFunc("GET /posts", opts.PostsListHandler)
	s.mux.HandleFunc("GET /page/{page}", opts.ListHandler)
	s.mux.HandleFunc("GET /posts/{slug}", opts.PostHandler)
	s.mux.HandleFunc("GET /pages/{slug}", opts.PageHandler)
	s.mux.HandleFunc("GET /tags/{tag}", opts.TagHandler)

	// Feed
	if s.config.Feed.Enabled {
		if opts.FeedHandler == nil {
			panic("server: RegisterRoutes requires FeedHandler when feed is enabled")
		}
		s.mux.HandleFunc("GET /feed.xml", opts.FeedHandler)
	}

	// Sitemap
	s.mux.HandleFunc("GET /sitemap.xml", opts.SitemapHandler)

	// Full-text search: registered only when enabled at router-build time.
	// When disabled, /search is not registered and returns the normal 404,
	// and templates omit global search affordances. Toggling search.enabled
	// requires a restart/router rebuild to take effect.
	if s.config.Search.Enabled {
		if opts.SearchHandler == nil {
			panic("server: RegisterRoutes requires SearchHandler when search is enabled")
		}
		s.mux.HandleFunc("GET /search", opts.SearchHandler)
	}

	// Health checks. When PrivateHealth is set these are served only on the ops
	// port (see New) and are removed from the public listener so they cannot be
	// reached or flooded from the internet.
	if !s.config.Server.PrivateHealth {
		s.mux.HandleFunc("GET /healthz", s.healthHandler)
		s.mux.HandleFunc("GET /readyz", s.readyHandler)
		s.mux.HandleFunc("GET /readyz/content", s.contentReadyHandler)
	}

	// Prometheus metrics: only on the main mux when the operator opts in via
	// server.metrics_public. Without the opt-in this path is never registered on
	// the public listener, so the public listener does not serve metrics, whether
	// or not an ops port is configured. The ops listener has no authentication:
	// the network must restrict it (server.ops_port, see New).
	if s.config.Server.MetricsPublic {
		s.mux.Handle("GET /metrics", MetricsHandler())
	}

	// Static assets. safeStaticFS keeps http.FileServerFS from rendering
	// directory listings or serving dotfiles under /static/ (issue #312).
	if opts.StaticFS != nil {
		static := newStaticHandler(opts.StaticFS)
		// Another site may load only these files, if the operator says so
		// (server.cross_origin_resource_policy). No other route changes the
		// value that securityHeadersMiddleware sets.
		assets := http.StripPrefix("/static/", static)
		policy := s.config.Server.StaticResourcePolicy()
		s.mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cross-Origin-Resource-Policy", policy)
			assets.ServeHTTP(w, r)
		})
		// RFC 9116. The file is static/security.txt, under the same rules.
		s.mux.Handle("GET /.well-known/security.txt", http.StripPrefix("/.well-known/", static))
	}

	// Webhook (if configured)
	if s.config.Sync.Strategy == "webhook" {
		if opts.WebhookHandler == nil {
			panic("server: RegisterRoutes requires WebhookHandler when sync strategy is webhook")
		}
		webhookPath := s.config.Sync.Webhook.Path
		if strings.ContainsAny(webhookPath, " \t") {
			panic(fmt.Sprintf("server: webhook path %q contains spaces", webhookPath))
		}
		s.mux.HandleFunc("POST "+webhookPath, opts.WebhookHandler)
	}
}

// Ready returns a channel that is closed once the server's network listener
// is bound and the server is ready to accept connections.
func (s *Server) Ready() <-chan struct{} {
	return s.readyCh
}

// OpsReady returns a channel that is closed once the ops listener is bound.
// It stays open when no ops port is configured (StartOps returns without
// binding) and stays open after a failed ops bind, so a caller that waits on
// it alongside the ops error channel sees the failure there instead. #508
func (s *Server) OpsReady() <-chan struct{} {
	return s.opsReadyCh
}

// Start begins serving HTTP. Blocks until the server stops.
func (s *Server) Start() error {
	addr := s.httpServer.Addr
	if addr == "" {
		addr = ":http"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	s.logger.Info("server listening", "addr", ln.Addr().String())
	s.readyOnce.Do(func() { close(s.readyCh) })
	if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("server: %w", err)
	}
	return nil
}

// Serve begins serving HTTP on the given listener. Blocks until the server stops.
// The ready channel is closed immediately since the listener is already bound.
func (s *Server) Serve(ln net.Listener) error {
	s.logger.Info("server starting", "addr", ln.Addr().String())
	s.readyOnce.Do(func() { close(s.readyCh) })
	if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("server: %w", err)
	}
	return nil
}

// Shutdown gracefully stops the server with the given context deadline.
// If a separate ops server is running, both servers are shut down
// concurrently so that one cannot consume the other's timeout budget.
func (s *Server) Shutdown(ctx context.Context) error {
	s.logger.Info("server shutting down")

	var opsErr error
	var wg sync.WaitGroup
	if s.opsServer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.opsServer.Shutdown(ctx); err != nil {
				opsErr = fmt.Errorf("ops server: %w", err)
			}
		}()
	}

	var mainErr error
	if err := s.httpServer.Shutdown(ctx); err != nil {
		mainErr = fmt.Errorf("main server: %w", err)
	}
	wg.Wait()
	return errors.Join(mainErr, opsErr)
}

// StartOps starts the ops server on its dedicated port.
// Returns nil immediately if no separate ops port is configured.
// Blocks until the ops server stops.
func (s *Server) StartOps() error {
	if s.opsServer == nil {
		return nil
	}
	addr := s.opsServer.Addr
	// With "tcp", Go listens on IPv6 too for 0.0.0.0; an IPv4 address means IPv4.
	network := "tcp"
	if a, err := netip.ParseAddr(s.config.Server.OpsBindHost()); err == nil && a.Is4() {
		network = "tcp4"
	}
	ln, err := net.Listen(network, addr)
	if err != nil {
		return fmt.Errorf("ops server: %w", err)
	}
	// Closed only after the listener is bound: a failed bind above returns
	// first, and the caller learns of it through the error, not through this
	// channel. A second Once guards a second StartOps call; a double close
	// panics. #508
	s.opsReadyOnce.Do(func() { close(s.opsReadyCh) })
	s.logger.Info("ops server listening", "addr", ln.Addr().String())
	if err := s.opsServer.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("ops server: %w", err)
	}
	return nil
}

// OpsServer returns the dedicated ops *http.Server, or nil when no ops port is
// configured. Health and readiness are then served on the main port, and
// /metrics only when MetricsPublic is set.
func (s *Server) OpsServer() *http.Server {
	return s.opsServer
}

// IPResolver returns the server's ClientIPResolver, which resolves the
// authoritative client IP behind trusted reverse proxies. The resolver
// is safe for concurrent use.
func (s *Server) IPResolver() *ClientIPResolver {
	return s.ipResolver
}

// HSTSHeader is the Strict-Transport-Security value that a server built from cfg
// sends, or "" if it sends none.
func HSTSHeader(cfg *config.Config) string {
	if !cfg.Server.TLSTerminated {
		return ""
	}
	return fmt.Sprintf("max-age=%d; includeSubDomains", cfg.Server.HSTSMaxAge)
}

// publicPathGuard intercepts paths that must not be reachable on the public
// listener, returning a minimal 404 before any tracing, logging or other
// middleware runs:
//
//   - /healthz, /readyz and /readyz/content when PrivateHealth is enabled, so
//     readiness state is never exposed publicly and floods stay cheap;
//   - /metrics when the operator has not opted in via MetricsPublic, so metric
//     scrapes from the internet cost no span or access-log line.
//
// Orchestrator probes and scrapers must target the ops-port listener instead.
// config.BlockedPublicPath holds the list, which Validate shares for the webhook
// path.
//
// /metrics has two independent layers on the public listener: RegisterRoutes
// does not register it unless MetricsPublic is set, and this guard answers it
// before the middleware runs. The guard is therefore active in the default
// config. It is a no-op only when MetricsPublic is set and PrivateHealth is not.
// Skipping it whenever PrivateHealth is off would bring back a span and an
// access-log line with the client IP for every scrape.
//
// The request path is normalized with path.Clean so slash variants such as
// "/healthz/", "//healthz" or "/metrics/" are intercepted cheaply rather than
// falling through to the middleware chain.
func (s *Server) publicPathGuard(next http.Handler) http.Handler {
	privateHealth := s.config.Server.PrivateHealth
	metricsPublic := s.config.Server.MetricsPublic
	if !privateHealth && metricsPublic {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if config.BlockedPublicPath(path.Clean(r.URL.Path), privateHealth, metricsPublic) {
			writeCheapNotFound(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeCheapNotFound writes the minimal plain-text 404 used by publicPathGuard.
// It is cheap enough to shrug off floods and close enough to a normal not-found
// that the 200-vs-404 difference alone does not leak state. (Not a byte-identical
// match of the standard 404, which also carries the full security header set
// applied by later middleware.)
func writeCheapNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintln(w, "not found")
}

// middleware chains standard middleware: inbound trace trust, request-ID, otelhttp, logging, recovery, security headers, metrics.
func (s *Server) middleware(next http.Handler) http.Handler {
	// Order: inbound trust (outermost) → request-ID → otelhttp → logging → recovery → security headers → metrics → handler
	//
	// The inbound trust middleware must sit outside requestIDMiddleware and
	// otelhttp, so caller-supplied traceparent/tracestate/baggage and X-Request-Id
	// are already gone by the time either of them reads the headers for a request
	// from an unlisted peer (see inboundtrust.go).
	return s.inboundTrustMiddleware(
		s.requestIDMiddleware(
			otelhttp.NewMiddleware("blogflow")(
				s.loggingMiddleware(
					s.recoveryMiddleware(
						s.securityHeadersMiddleware(
							MetricsMiddleware(next),
						),
					),
				),
			),
		),
	)
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		// The query string is never logged: it holds search terms, click IDs
		// and other visitor data (full-text-search design 001 §7.1). Use the
		// escaped path, because the decoded one turns %3F into what looks
		// like a query and %0A or %1B into control characters.
		s.logger.InfoContext(r.Context(), "request",
			"method", logMethod(r.Method),
			"path", r.URL.EscapedPath(),
			"status", wrapped.statusCode,
			"duration", time.Since(start),
			"remote", r.RemoteAddr,
			"client_ip", s.ipResolver.ClientIP(r),
			"request_id", RequestIDFromContext(r.Context()),
		)
	})
}

// The /static/ route can widen Cross-Origin-Resource-Policy.
func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// Isolate the browsing context and stop other origins from reading our
		// responses as no-cors subresources (images, scripts, fonts).
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		// The strict policy is the floor for every response. Handlers may raise
		// it for the two shapes that need more (pages that show a Mermaid diagram
		// from a post or page, and operator-authored static HTML homepages); they
		// never remove it.
		w.Header().Set("Content-Security-Policy", s.strictCSP)
		w.Header().Set("Permissions-Policy",
			"camera=(), microphone=(), geolocation=(), payment=(), usb=(), browsing-topics=(), interest-cohort=()")
		if s.hsts != "" {
			w.Header().Set("Strict-Transport-Security", s.hsts)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				panicStr := fmt.Sprintf("%v", rec)
				if len(panicStr) > 256 {
					panicStr = panicStr[:256] + "...[truncated]"
				}
				s.logger.ErrorContext(r.Context(), "panic recovered",
					"panic_type", fmt.Sprintf("%T", rec),
					"panic", panicStr,
					"method", logMethod(r.Method),
					"path", r.URL.EscapedPath(),
					"stack", string(debug.Stack()),
				)
				if rw, ok := w.(*responseWriter); ok && rw.headerWritten {
					// Headers already sent — can't send 500; close connection
					return
				}
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "ok")
}

// SetReady marks the server as ready (or not) for traffic.
func (s *Server) SetReady(v bool) { s.ready.Store(v) }

// SetContentChecker installs a ContentChecker used by /readyz and
// /readyz/content to report content availability. Safe for concurrent use.
// Passing nil clears the checker (readyz falls back to basic ready/not-ready).
func (s *Server) SetContentChecker(cc ContentChecker) {
	if cc == nil {
		s.contentChecker.Store(nil)
		return
	}
	s.contentChecker.Store(&cc)
}

func (s *Server) readyHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	if !s.ready.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, "not ready")
		return
	}

	strict := r.URL.Query().Get("strict") == "true"
	if cc := s.contentChecker.Load(); cc != nil && (*cc).PostCount() == 0 {
		if strict {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, "not ready (no content)")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ready (no content)")
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "ready")
}

func (s *Server) contentReadyHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	if cc := s.contentChecker.Load(); cc != nil && (*cc).PostCount() > 0 {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "content available")
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprint(w, "no content")
}

// responseWriter wraps http.ResponseWriter to capture the status code.
type responseWriter struct {
	http.ResponseWriter
	statusCode    int
	headerWritten bool
}

func (rw *responseWriter) WriteHeader(code int) {
	if !rw.headerWritten {
		rw.statusCode = code
		rw.headerWritten = true
		rw.ResponseWriter.WriteHeader(code)
	}
}

func (rw *responseWriter) Write(b []byte) (int, error) {
	if !rw.headerWritten {
		rw.WriteHeader(http.StatusOK)
	}
	return rw.ResponseWriter.Write(b)
}

// Unwrap returns the underlying ResponseWriter for middleware that need it.
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}
