package gitops

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

const (
	defaultMaxPayloadSize int64 = 1 << 20 // 1 MB

	// minSecretLen mirrors the config/strategy validation floor (256 bits).
	minSecretLen = 32

	// Replay protection defaults. GitHub retries a failed delivery for hours
	// with the same X-GitHub-Delivery value, so a ten-minute window covers the
	// realistic replay window while keeping the entry set bounded.
	defaultDeliveryTTL      = 10 * time.Minute
	defaultDeliveryCacheCap = 2048

	// maxDeliveryIDLen bounds the memory a single (authenticated) caller can
	// pin in the replay cache. GitHub sends UUIDs (36 bytes).
	maxDeliveryIDLen = 128
)

// IPResolver extracts the client IP from an HTTP request.
// The server.ClientIPResolver type satisfies this interface.
type IPResolver interface {
	ClientIP(r *http.Request) string
}

// SecretSource resolves the webhook HMAC secret for a single delivery. It
// returns ok=false when no secret is configured and an error when a configured
// secret cannot be read.
type SecretSource func() (string, bool, error)

// WebhookStrategy listens for HTTP webhook callbacks to trigger content reload.
// Validates HMAC-SHA256 signatures, filters by branch, and rate-limits.
//
// Settings are read through an optional live config source on every request
// and the secret through an optional SecretSource (see SetConfigSource /
// SetSecretSource), so a config reload that rotates the secret or tightens
// allowed_ips/allowed_events/branch_filter takes effect without a restart. The
// construction-time copy is used when neither is registered (tests, and callers
// that never reload).
type WebhookStrategy struct {
	config     config.WebhookConfig
	cfgMu      sync.RWMutex
	cfgSource  func() config.WebhookConfig
	secretMu   sync.RWMutex
	secretSrc  SecretSource
	reloadMu   sync.Mutex
	deliveries *deliveryCache
	reloader   ContentReloader
	logger     *slog.Logger
	handler    http.HandlerFunc
	ipResolver IPResolver
	proxyMu    sync.RWMutex
	proxies    []string
}

// SetIPResolver updates the IP resolver after construction. Since NewWebhookStrategy
// now requires a non-nil resolver, this method is provided for testing overrides only.
func (w *WebhookStrategy) SetIPResolver(r IPResolver) { w.ipResolver = r }

// SetConfigSource makes the strategy read its webhook settings through fn on
// every request instead of using the construction-time copy. That way a config
// reload which tightens allowed_ips, allowed_events or branch_filter takes
// effect without a restart, and nothing about the runtime behaviour silently
// differs from the loaded configuration.
//
// fn must be safe for concurrent use and should return a validated config
// (config.Validate enforces the >= 32 byte secret floor). Two settings stay
// startup-scoped because they are baked into the handler's state: the route path
// (registered by the server) and rate_limit (the per-IP buckets). Call this
// before serving traffic.
func (w *WebhookStrategy) SetConfigSource(fn func() config.WebhookConfig) {
	w.cfgMu.Lock()
	defer w.cfgMu.Unlock()
	w.cfgSource = fn
}

// SetSecretSource makes the strategy resolve the HMAC secret through fn on each
// delivery that presents a well-formed signature header, instead of using the
// secret carried by the configuration. Re-reading the secret is what makes
// rotation possible without a restart: with a frozen secret, the retired secret
// would have to sign the delivery that introduces the new one.
//
// fn is called after the IP allowlist and the signature-header shape checks, so
// unauthenticated junk does not turn the webhook path into a file-read
// amplifier. A returned error fails closed (503) rather than falling back to a
// possibly rotated-away secret, and GitHub retries the delivery.
//
// Call this before serving traffic.
func (w *WebhookStrategy) SetSecretSource(fn SecretSource) {
	w.secretMu.Lock()
	defer w.secretMu.Unlock()
	w.secretSrc = fn
}

// secretSource returns the registered secret source, if any.
func (w *WebhookStrategy) secretSource() SecretSource {
	w.secretMu.RLock()
	defer w.secretMu.RUnlock()
	return w.secretSrc
}

// SetTrustedProxyCIDRs records the server.trusted_proxy_cidrs value so Start can
// warn when an IP allowlist is configured without a trusted-proxy boundary.
// Call before Start.
func (w *WebhookStrategy) SetTrustedProxyCIDRs(cidrs []string) {
	w.proxyMu.Lock()
	defer w.proxyMu.Unlock()
	w.proxies = slices.Clone(cidrs)
}

// currentConfig returns the webhook settings for this request.
func (w *WebhookStrategy) currentConfig() config.WebhookConfig {
	w.cfgMu.RLock()
	src := w.cfgSource
	w.cfgMu.RUnlock()
	if src == nil {
		return w.config
	}
	return src()
}

// trustedProxyCount reports how many trusted proxy ranges are configured.
func (w *WebhookStrategy) trustedProxyCount() int {
	w.proxyMu.RLock()
	defer w.proxyMu.RUnlock()
	return len(w.proxies)
}

// liveConfig reports whether settings are read through a config source.
func (w *WebhookStrategy) liveConfig() bool {
	w.cfgMu.RLock()
	defer w.cfgMu.RUnlock()
	return w.cfgSource != nil
}

// NewWebhookStrategy creates a new webhook-based sync strategy.
// Path must be non-empty and start with "/". Secret must be at least 32 bytes.
// IPResolver is mandatory — a built-in X-Forwarded-For fallback is disallowed
// because untrusted XFF data is a server-side request forgery vector.
func NewWebhookStrategy(cfg config.WebhookConfig, reloader ContentReloader, logger *slog.Logger, resolver IPResolver) (*WebhookStrategy, error) {
	if cfg.Path == "" || cfg.Path[0] != '/' {
		return nil, fmt.Errorf("gitops: webhook path must be non-empty and start with '/' (got %q)", cfg.Path)
	}

	if cfg.Secret == "" {
		return nil, fmt.Errorf("gitops: webhook secret must not be empty")
	}
	// F2: Enforce minimum secret length to prevent brute-forcing HMAC-SHA256.
	if len(cfg.Secret) < minSecretLen {
		return nil, fmt.Errorf("gitops: webhook.secret must be at least %d bytes (got %d bytes)", minSecretLen, len(cfg.Secret))
	}

	w := &WebhookStrategy{
		config:     cfg,
		reloader:   reloader,
		logger:     logger,
		deliveries: newDeliveryCache(defaultDeliveryTTL, defaultDeliveryCacheCap),
	}

	// F3: IP resolver is mandatory — no fallback to blind X-Forwarded-For trust.
	if resolver == nil {
		return nil, fmt.Errorf("gitops: webhook strategy requires an IP resolver (no trusted-proxy boundary)")
	}
	w.ipResolver = resolver

	w.handler = w.buildHandler(newWebhookLimits(cfg.RateLimit))

	return w, nil
}

// Handler returns the HTTP handler for registration with the server.
func (w *WebhookStrategy) Handler() http.HandlerFunc { return w.handler }

// Start activates the webhook strategy. The HTTP handler is registered
// externally with the server, so no background goroutine is needed.
func (w *WebhookStrategy) Start(ctx context.Context) error {
	cfg := w.currentConfig()
	w.logger.Info("webhook strategy active",
		"path", w.config.Path,
		"live_config", w.liveConfig(),
		"allowed_ips", cfg.AllowedIPs,
		"allowed_events", cfg.AllowedEvents,
		"branch_filter", cfg.BranchFilter,
		"replay_protection", w.deliveries != nil,
	)

	// Behind an ingress, load balancer or CDN every caller appears to come from
	// the proxy address unless server.trusted_proxy_cidrs names the proxy
	// ranges. allowed_ips then either blocks GitHub or admits everyone, and the
	// per-IP rate-limit budgets are shared by all callers.
	if len(cfg.AllowedIPs) > 0 && w.trustedProxyCount() == 0 {
		w.logger.Warn("webhook allowed_ips is set but server.trusted_proxy_cidrs is empty: "+
			"all callers appear to come from the proxy address, so the allowlist either blocks real "+
			"deliveries or admits everyone, and per-IP rate limits are shared. "+
			"Set server.trusted_proxy_cidrs (env BLOGFLOW_SERVER_TRUSTED_PROXY_CIDRS) to the proxy ranges.",
			"allowed_ips", cfg.AllowedIPs)
	}
	return nil
}

// Stop gracefully shuts down the webhook strategy.
func (w *WebhookStrategy) Stop(ctx context.Context) error {
	w.logger.Info("webhook strategy stopped")
	return nil
}

// Name returns the strategy name.
func (w *WebhookStrategy) Name() string { return "webhook" }

// webhookLimits keeps separate per-client-IP budgets for failed
// authentication and for verified deliveries.
//
// Charging unauthenticated requests against the same bucket as genuine
// deliveries let anyone who shares an IP with the sender (e.g. every caller
// behind an ingress when trusted_proxy_cidrs is unset) starve real webhook
// deliveries with junk POSTs. Now failed signatures only consume the
// failures budget, and the verified budget can only be consumed by callers
// that hold the secret.
type webhookLimits struct {
	failures *rateLimiter // charged on every unauthenticated rejection (disallowed IP, bad signature, oversized or unreadable body)
	verified *rateLimiter // charged on signature-verified deliveries that pass the event and branch filters
}

func newWebhookLimits(limit int) webhookLimits {
	return webhookLimits{failures: newRateLimiter(limit), verified: newRateLimiter(limit)}
}

func (w *WebhookStrategy) buildHandler(limits webhookLimits) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		// The server registers this handler for POST only, so the router
		// answers other methods (counted in the HTTP request metrics); this
		// check covers direct use of the handler.
		if r.Method != http.MethodPost {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Settings are re-read per request so a reloaded secret or allowlist
		// applies without a restart (see SetConfigSource).
		cfg := w.currentConfig()

		// Resolve client IP for allowlist and rate-limit lookups.
		ip := w.resolveIP(r)

		// reject charges an unauthenticated rejection to the client IP.
		// Within the failures budget it logs and responds with status;
		// beyond it, it responds 429 without logging so junk traffic cannot
		// flood the logs. The outcome is always counted in
		// blogflow_webhook_requests_total so operators keep a signal.
		//
		// Rejections never block a correctly signed delivery: the verified
		// budget is separate, so callers sharing an IP with the real sender
		// cannot starve it. Requests with no well-formed signature header are
		// rejected before the body is read; a well-formed but wrong signature
		// costs one bounded body read (MaxBytesReader) plus an HMAC, which is
		// no more than receiving the bytes.
		reject := func(outcome string, status int, msg string, logArgs ...any) {
			if limits.failures != nil && !limits.failures.allow(ip) {
				webhookRequestsTotal.WithLabelValues(outcomeFailureBudget).Inc()
				http.Error(rw, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
			webhookRequestsTotal.WithLabelValues(outcome).Inc()
			w.logger.Warn(msg, append([]any{"ip", ip}, logArgs...)...)
			http.Error(rw, msg, status)
		}

		// Validate IP against allowlist before reading anything else. The
		// rejection goes through reject so a disallowed source cannot flood
		// the logs.
		if len(cfg.AllowedIPs) > 0 && !ipInCIDRs(ip, cfg.AllowedIPs) {
			reject(outcomeForbiddenIP, http.StatusForbidden, "source IP not in allowed_ips")
			return
		}

		// Validate the signature header's shape BEFORE reading the body, so
		// trivially unauthenticated requests cost no body read.
		sigHeader := r.Header.Get("X-Hub-Signature-256")
		if sigHeader == "" {
			reject(outcomeMissingSignature, http.StatusUnauthorized, "missing signature")
			return
		}
		if !signatureWellFormed(sigHeader) {
			reject(outcomeInvalidSignature, http.StatusUnauthorized, "invalid signature")
			return
		}

		// Limit request body size.
		limit := cfg.MaxBodySize
		if limit <= 0 {
			limit = defaultMaxPayloadSize
		}
		r.Body = http.MaxBytesReader(rw, r.Body, limit)

		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				reject(outcomeBodyTooLarge, http.StatusRequestEntityTooLarge, "request body too large", "limit", limit)
				return
			}
			reject(outcomeBodyReadError, http.StatusBadRequest, "failed to read body", "error", err)
			return
		}

		// Resolve the secret late: only requests that present a well-formed
		// signature header cause the (possibly file-backed) secret to be read, so
		// junk traffic cannot turn this path into a file-read amplifier.
		secret := cfg.Secret
		if src := w.secretSource(); src != nil {
			liveSecret, ok, srcErr := src()
			if srcErr != nil {
				reject(outcomeSecretUnavailable, http.StatusServiceUnavailable, "webhook secret unavailable", "error", srcErr)
				return
			}
			if ok {
				secret = liveSecret
			}
		}

		// Defensive guard: config.Validate rejects a short secret when the
		// strategy is webhook, but a rotating source may hand one over after
		// validation (e.g. a truncated secret file). Fail closed rather than
		// accept a secret that is trivially brute-forceable.
		if len(secret) < minSecretLen {
			reject(outcomeInvalidSignature, http.StatusUnauthorized, "webhook secret shorter than minimum length", "secret_bytes", len(secret))
			return
		}

		// Validate HMAC-SHA256 signature BEFORE any event/branch filtering
		// to prevent unauthenticated callers from probing allowed event types.
		if !verifySignature([]byte(secret), body, sigHeader) {
			reject(outcomeInvalidSignature, http.StatusUnauthorized, "invalid signature")
			return
		}

		// Replay protection: X-GitHub-Delivery is unique per event and GitHub
		// reuses it when retrying the same delivery. Recording it only after the
		// signature check means unauthenticated callers cannot poison the cache
		// and suppress a genuine delivery. A duplicate is answered 200 so GitHub
		// does not retry it; no reload runs.
		deliveryID := r.Header.Get("X-GitHub-Delivery")
		if deliveryID != "" && len(deliveryID) <= maxDeliveryIDLen && w.deliveries.observe(deliveryID) {
			webhookRequestsTotal.WithLabelValues(outcomeReplayedDelivery).Inc()
			w.logger.Warn("replayed webhook delivery ignored",
				"delivery", deliveryID, "ip", ip)
			rw.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(rw, "duplicate delivery (no action)")
			return
		}

		// AllowedEvents filtering (after signature verification).
		if len(cfg.AllowedEvents) > 0 {
			event := r.Header.Get("X-GitHub-Event")
			if event == "" {
				webhookRequestsTotal.WithLabelValues(outcomeEventRejected).Inc()
				w.logger.Warn("missing event header with active event filter",
					"allowed", cfg.AllowedEvents)
				http.Error(rw, "missing event header", http.StatusForbidden)
				return
			}
			if !slices.Contains(cfg.AllowedEvents, event) {
				webhookRequestsTotal.WithLabelValues(outcomeEventRejected).Inc()
				w.logger.Warn("event type not allowed",
					"event", event, "allowed", cfg.AllowedEvents)
				http.Error(rw, "event type not allowed", http.StatusForbidden)
				return
			}
		}

		// Filter by branch (after signature verification).
		if cfg.BranchFilter != "" {
			var payload struct {
				Ref string `json:"ref"`
			}

			if err := json.Unmarshal(body, &payload); err != nil {
				webhookRequestsTotal.WithLabelValues(outcomeInvalidPayload).Inc()
				w.logger.Warn("invalid JSON payload", "error", err)
				http.Error(rw, "invalid payload", http.StatusBadRequest)
				return
			}

			expectedRef := "refs/heads/" + cfg.BranchFilter
			if payload.Ref != expectedRef {
				webhookRequestsTotal.WithLabelValues(outcomeBranchSkipped).Inc()
				// The payload ref is not echoed back in the response.
				w.logger.Debug("ignoring push to non-matching branch",
					"ref", payload.Ref, "filter", cfg.BranchFilter)
				rw.WriteHeader(http.StatusAccepted)
				_, _ = fmt.Fprint(rw, "branch skipped (no action)")
				return
			}
		}

		// Charge the verified budget only for deliveries that would reload,
		// so pushes to other branches or filtered events cannot use it up
		// and crowd out the delivery that matters.
		if limits.verified != nil && !limits.verified.allow(ip) {
			webhookRequestsTotal.WithLabelValues(outcomeVerifiedBudget).Inc()
			w.logger.Warn("rate limited verified delivery", "ip", ip)
			http.Error(rw, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		// Serialise reloads. The reloader rebuilds the config, re-parses the
		// theme, rescans content and publishes a new snapshot generation, so two
		// overlapping runs could finish out of order and publish the older
		// generation last. Concurrent deliveries queue here instead of racing;
		// the second reload is harmless (a rescan of unchanged content).
		w.reloadMu.Lock()
		err = w.reloader()
		w.reloadMu.Unlock()
		if err != nil {
			webhookRequestsTotal.WithLabelValues(outcomeReloadFailed).Inc()
			w.logger.Error("content reload failed", "error", err)
			http.Error(rw, "reload failed", http.StatusInternalServerError)
			return
		}

		webhookRequestsTotal.WithLabelValues(outcomeOK).Inc()
		w.logger.Info("content reloaded via webhook")
		rw.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(rw, "ok")
	}
}

// ipInCIDRs checks if string IP matches any entry in the allowed list.
// Entries in allowedIPs can be bare IPs (exact match) or CIDRs (range match).
// Bare-IP entries are compared via net.ParseIP + net.IP.Equal to handle
// non-canonical representations (e.g., ::1 vs 0:0:0:0:0:0:0:1).
func ipInCIDRs(ip string, allowedIPs []string) bool {
	target := net.ParseIP(ip)
	if target == nil {
		return false
	}
	for _, entry := range allowedIPs {
		entry = strings.TrimSpace(entry)
		// Check CIDR first (covers bare-IP case via /32 or /128 too).
		_, cidr, err := net.ParseCIDR(entry)
		if err == nil {
			if cidr.Contains(target) {
				return true
			}
			continue
		}
		// Not a CIDR — try bare-IP match.
		entryParsed := net.ParseIP(entry)
		if entryParsed != nil && entryParsed.Equal(target) {
			return true
		}
	}
	return false
}

// signatureWellFormed reports whether sigHeader has the shape of a GitHub
// HMAC-SHA256 signature ("sha256=" followed by 64 hex digits). It is a cheap
// pre-check run before the body is read; verifySignature does the real check.
func signatureWellFormed(sigHeader string) bool {
	sig, found := strings.CutPrefix(sigHeader, "sha256=")
	if !found || len(sig) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(sig)
	return err == nil
}

// verifySignature validates an HMAC-SHA256 signature with constant-time comparison.
func verifySignature(secret, payload []byte, sigHeader string) bool {
	sig, found := strings.CutPrefix(sigHeader, "sha256=")
	if !found {
		return false
	}

	decoded, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	expected := mac.Sum(nil)

	return hmac.Equal(decoded, expected)
}

// resolveIP returns the client IP using the configured resolver, or the
// built-in remoteIP heuristic when no resolver is set.
// When resolver is nil, we fall back to RemoteAddr only (never XFF) to
// prevent blind trust in untrusted X-Forwarded-For data.
func (w *WebhookStrategy) resolveIP(r *http.Request) string {
	if w.ipResolver != nil {
		return w.ipResolver.ClientIP(r)
	}
	// Fail closed: use RemoteAddr only (no XFF trust) when resolver is nil.
	// Use net.SplitHostPort for correct IPv6 bracket handling.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// remoteIP extracts the client IP from the request.
// WARNING: This function blindly trusts X-Forwarded-For and must never be used
// in production. It exists only to support unit tests that cannot inject a real
// resolver. Production code always provides a resolver via NewWebhookStrategy.
//
//nolint:unused // DEPRECATED: no longer called by resolveIP — kept for backward-compat
func remoteIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if idx := strings.Index(xff, ","); idx != -1 {
			return strings.TrimSpace(xff[:idx])
		}
		return strings.TrimSpace(xff)
	}
	addr := r.RemoteAddr
	if idx := strings.LastIndex(addr, ":"); idx != -1 {
		return addr[:idx]
	}
	return addr
}

const defaultMaxClients = 10000

// rateLimiter implements a sliding-window rate limiter per IP with LRU
// eviction. Entries whose timestamps are all older than the rate window are
// lazily evicted on each request. When the map reaches capacity, the
// least-recently-seen IP is evicted instead of clearing the entire map.
type rateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	maxSize int
	entries map[string]*list.Element
	lru     *list.List // front = most-recently-seen
	now     func() time.Time
}

type rlEntry struct {
	ip         string
	timestamps []time.Time
}

func newRateLimiter(limit int) *rateLimiter {
	if limit <= 0 {
		return nil
	}

	return &rateLimiter{
		limit:   limit,
		window:  time.Minute,
		maxSize: defaultMaxClients,
		entries: make(map[string]*list.Element),
		lru:     list.New(),
		now:     time.Now,
	}
}

func (rl *rateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	cutoff := now.Add(-rl.window)

	// Lazy TTL eviction: remove expired entries from the back of the LRU list.
	rl.evictExpired(cutoff)

	if elem, ok := rl.entries[ip]; ok {
		rl.lru.MoveToFront(elem)
		entry := elem.Value.(*rlEntry)

		valid := entry.timestamps[:0]
		for _, ts := range entry.timestamps {
			if ts.After(cutoff) {
				valid = append(valid, ts)
			}
		}

		if len(valid) >= rl.limit {
			entry.timestamps = valid
			return false
		}

		entry.timestamps = append(valid, now)
		return true
	}

	// New IP — evict least-recently-seen if at capacity.
	for len(rl.entries) >= rl.maxSize {
		rl.evictOldest()
	}

	entry := &rlEntry{ip: ip, timestamps: []time.Time{now}}
	elem := rl.lru.PushFront(entry)
	rl.entries[ip] = elem
	return true
}

// evictExpired removes entries from the back of the LRU whose latest
// timestamp is before cutoff.
func (rl *rateLimiter) evictExpired(cutoff time.Time) {
	for rl.lru.Len() > 0 {
		back := rl.lru.Back()
		entry := back.Value.(*rlEntry)
		if len(entry.timestamps) > 0 && entry.timestamps[len(entry.timestamps)-1].After(cutoff) {
			break
		}
		rl.lru.Remove(back)
		delete(rl.entries, entry.ip)
	}
}

// evictOldest removes the least-recently-seen entry.
func (rl *rateLimiter) evictOldest() {
	if back := rl.lru.Back(); back != nil {
		entry := back.Value.(*rlEntry)
		rl.lru.Remove(back)
		delete(rl.entries, entry.ip)
	}
}

// deliveryCache remembers recently seen X-GitHub-Delivery values so a captured
// signed request cannot be replayed. Entries expire after a TTL and the set is
// bounded by an LRU capacity, so memory stays predictable no matter how many
// deliveries arrive.
//
// A delivery ID is only recorded after the HMAC signature verifies (see
// buildHandler), so an unauthenticated caller cannot pre-register an ID and
// suppress the genuine delivery that carries it.
type deliveryCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxSize int
	now     func() time.Time
	entries map[string]*list.Element
	lru     *list.List // front = most-recently-seen
}

type deliveryEntry struct {
	id     string
	seenAt time.Time
}

// newDeliveryCache returns a cache with the given TTL and capacity, or nil when
// either is non-positive (replay protection disabled).
func newDeliveryCache(ttl time.Duration, maxSize int) *deliveryCache {
	if ttl <= 0 || maxSize <= 0 {
		return nil
	}
	return &deliveryCache{
		ttl:     ttl,
		maxSize: maxSize,
		now:     time.Now,
		entries: make(map[string]*list.Element, maxSize),
		lru:     list.New(),
	}
}

// observe records id and reports whether it was already seen within the TTL.
// Expired entries are re-armed rather than treated as duplicates; at capacity
// the least-recently-seen entry is evicted.
func (c *deliveryCache) observe(id string) bool {
	if c == nil || id == "" {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	cutoff := now.Add(-c.ttl)
	c.evictExpired(cutoff)

	if elem, ok := c.entries[id]; ok {
		c.lru.MoveToFront(elem)
		return true
	}

	for len(c.entries) >= c.maxSize {
		if !c.evictOldest() {
			break
		}
	}

	c.entries[id] = c.lru.PushFront(&deliveryEntry{id: id, seenAt: now})
	return false
}

// evictExpired drops entries at the back of the LRU whose age exceeds the TTL.
// The list is ordered oldest-last, so the walk can stop at the first live entry.
func (c *deliveryCache) evictExpired(cutoff time.Time) {
	for {
		back := c.lru.Back()
		if back == nil {
			return
		}
		entry := back.Value.(*deliveryEntry)
		if entry.seenAt.After(cutoff) {
			return
		}
		c.lru.Remove(back)
		delete(c.entries, entry.id)
	}
}

// evictOldest removes the least-recently-seen entry, reporting whether one was
// removed.
func (c *deliveryCache) evictOldest() bool {
	back := c.lru.Back()
	if back == nil {
		return false
	}
	entry := back.Value.(*deliveryEntry)
	c.lru.Remove(back)
	delete(c.entries, entry.id)
	return true
}
