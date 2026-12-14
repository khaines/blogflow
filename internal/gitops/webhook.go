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

const defaultMaxPayloadSize int64 = 1 << 20 // 1 MB

// IPResolver extracts the client IP from an HTTP request.
// The server.ClientIPResolver type satisfies this interface.
type IPResolver interface {
	ClientIP(r *http.Request) string
}

// WebhookStrategy listens for HTTP webhook callbacks to trigger content reload.
// Validates HMAC-SHA256 signatures, filters by branch, and rate-limits.
//
// When a puller is wired with SetPuller, a delivery only enqueues a coalescing
// trigger and answers immediately; one worker goroutine performs the pull and the
// rescan off the request path. Without a puller, a delivery rescans synchronously,
// which is what this strategy did before webhook pulls existed.
type WebhookStrategy struct {
	config     config.WebhookConfig
	reloader   ContentReloader
	logger     *slog.Logger
	handler    http.HandlerFunc
	ipResolver IPResolver

	// Pull target. Written by SetPuller before Start and read afterwards; the
	// handler reads puller to decide between enqueueing and reloading inline.
	puller   PullExecutor
	repoURL  string
	branch   string
	destPath string

	trigger chan struct{} // capacity 1: coalesces, never queues
	done    chan struct{} // closed when the worker returns

	mu       sync.Mutex
	started  bool
	cancel   context.CancelFunc
	stopErr  error
	stopOnce sync.Once

	// reloadPending means the disk may already be ahead of what is published: a
	// rescan failed or panicked, or a pull failed after its hard reset had moved
	// the working tree. The next run reloads even when the pull reports no change,
	// and a successful rescan clears it. Owned by the worker goroutine.
	reloadPending bool
}

// SetIPResolver updates the IP resolver after construction. Since NewWebhookStrategy
// now requires a non-nil resolver, this method is provided for testing overrides only.
func (w *WebhookStrategy) SetIPResolver(r IPResolver) { w.ipResolver = r }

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
	if len(cfg.Secret) < 32 {
		return nil, fmt.Errorf("gitops: webhook.secret must be at least 32 bytes (got %d bytes)", len(cfg.Secret))
	}

	w := &WebhookStrategy{
		config:   cfg,
		reloader: reloader,
		logger:   logger,
		trigger:  make(chan struct{}, 1),
		done:     make(chan struct{}),
	}

	// F3: IP resolver is mandatory — no fallback to blind X-Forwarded-For trust.
	if resolver == nil {
		return nil, fmt.Errorf("gitops: webhook strategy requires an IP resolver (no trusted-proxy boundary)")
	}
	w.ipResolver = resolver

	w.handler = w.buildHandler(newWebhookLimits(cfg.RateLimit))

	return w, nil
}

// SetPuller wires the git puller and the pull target. When a puller is set, a
// delivery enqueues a pull instead of rescanning synchronously. Must be called
// before Start.
func (w *WebhookStrategy) SetPuller(puller PullExecutor, repoURL, branch, destPath string) {
	w.puller = puller
	w.repoURL = repoURL
	w.branch = branch
	w.destPath = destPath
}

// Handler returns the HTTP handler for registration with the server.
func (w *WebhookStrategy) Handler() http.HandlerFunc { return w.handler }

// Start activates the webhook strategy. The HTTP handler is registered
// externally with the server. A worker goroutine is started only when a puller
// was wired; without one there is nothing to run in the background.
func (w *WebhookStrategy) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.started {
		return fmt.Errorf("gitops: webhook strategy already started")
	}
	w.started = true

	if w.puller == nil {
		w.logger.Info("webhook strategy active", "path", w.config.Path)

		return nil
	}

	ctx, w.cancel = context.WithCancel(ctx) //nolint:gosec // G118: cancel is stored and called in Stop()
	w.logger.Info("webhook strategy active", "path", w.config.Path, "pull", true,
		"repo", SanitizeURL(w.repoURL), "branch", w.branch)
	go w.workerLoop(ctx)

	return nil
}

// Stop cancels the worker and waits for it, bounded by the caller's context —
// main passes its existing 5s stop budget, so there is no second budget here.
// Idempotent via sync.Once; a second call returns the first call's result.
func (w *WebhookStrategy) Stop(ctx context.Context) error {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		started := w.started
		cancel := w.cancel
		w.mu.Unlock()

		if cancel != nil {
			cancel()
		}

		if started && cancel != nil {
			select {
			case <-w.done:
			case <-ctx.Done():
				w.stopErr = ctx.Err()
				w.logger.Warn("webhook sync: the in-flight pull did not finish inside the stop budget",
					"action", "webhook_pull_abandoned",
					"repo", SanitizeURL(w.repoURL),
					"error", ctx.Err(),
				)
			}
		}

		w.logger.Info("webhook strategy stopped")
	})

	return w.stopErr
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

// maxEchoedRefLen bounds the payload ref echoed back for a skipped branch.
const maxEchoedRefLen = 256

// truncatedDeliveryID bounds the X-GitHub-Delivery value written to the log. It
// is an unsigned header, so it is only ever echoed, never trusted.
func truncatedDeliveryID(id string) string {
	if len(id) > maxEchoedRefLen {
		return id[:maxEchoedRefLen]
	}

	return id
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
		if len(w.config.AllowedIPs) > 0 && !ipInCIDRs(ip, w.config.AllowedIPs) {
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
		limit := w.config.MaxBodySize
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

		// Validate HMAC-SHA256 signature BEFORE any event/branch filtering
		// to prevent unauthenticated callers from probing allowed event types.
		if !verifySignature([]byte(w.config.Secret), body, sigHeader) {
			reject(outcomeInvalidSignature, http.StatusUnauthorized, "invalid signature")
			return
		}

		// AllowedEvents filtering (after signature verification).
		if len(w.config.AllowedEvents) > 0 {
			event := r.Header.Get("X-GitHub-Event")
			if event == "" {
				webhookRequestsTotal.WithLabelValues(outcomeEventRejected).Inc()
				w.logger.Warn("missing event header with active event filter",
					"allowed", w.config.AllowedEvents)
				http.Error(rw, "missing event header", http.StatusForbidden)
				return
			}
			if !slices.Contains(w.config.AllowedEvents, event) {
				webhookRequestsTotal.WithLabelValues(outcomeEventRejected).Inc()
				w.logger.Warn("event type not allowed",
					"event", event, "allowed", w.config.AllowedEvents)
				http.Error(rw, "event type not allowed", http.StatusForbidden)
				return
			}
		}

		// Filter by branch (after signature verification).
		if w.config.BranchFilter != "" {
			var payload struct {
				Ref string `json:"ref"`
			}

			if err := json.Unmarshal(body, &payload); err != nil {
				webhookRequestsTotal.WithLabelValues(outcomeInvalidPayload).Inc()
				w.logger.Warn("invalid JSON payload", "error", err)
				http.Error(rw, "invalid payload", http.StatusBadRequest)
				return
			}

			expectedRef := "refs/heads/" + w.config.BranchFilter
			if payload.Ref != expectedRef {
				webhookRequestsTotal.WithLabelValues(outcomeBranchSkipped).Inc()
				w.logger.Debug("ignoring push to non-matching branch",
					"ref", payload.Ref, "filter", w.config.BranchFilter)
				ref := payload.Ref
				if len(ref) > maxEchoedRefLen {
					ref = ref[:maxEchoedRefLen]
				}
				rw.Header().Set("X-Blogflow-Branch-Skipped", ref)
				rw.WriteHeader(http.StatusAccepted)
				_, _ = fmt.Fprintf(rw, "%s (no action)", ref)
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

		// With a puller wired, the pull and rescan run on the strategy's worker:
		// this delivery only enqueues a coalescing trigger, and the answer does not
		// depend on how the pull goes. Without one, rescan inline as before.
		if w.puller != nil {
			w.enqueuePull()

			webhookRequestsTotal.WithLabelValues(outcomeOK).Inc()
			w.logger.Info("webhook delivery accepted",
				"delivery_id", truncatedDeliveryID(r.Header.Get("X-GitHub-Delivery")),
			)
			rw.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(rw, "ok")

			return
		}

		// Trigger content reload.
		if err := w.reloader(); err != nil {
			webhookRequestsTotal.WithLabelValues(outcomeReloadFailed).Inc()
			w.logger.Error("content reload failed", "error", err)
			http.Error(rw, "reload failed", http.StatusInternalServerError)

			return
		}

		webhookRequestsTotal.WithLabelValues(outcomeOK).Inc()
		w.logger.Info("webhook delivery accepted",
			"delivery_id", truncatedDeliveryID(r.Header.Get("X-GitHub-Delivery")),
		)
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
