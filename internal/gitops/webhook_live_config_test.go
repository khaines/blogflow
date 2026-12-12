package gitops_test

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
)

const (
	secretBefore = "live-config-secret-before-rotation-0001" //nolint:gosec // G101: test fixture, not a credential
	secretAfter  = "live-config-secret-after-rotation--0002" //nolint:gosec // G101: test fixture, not a credential
)

// liveConfig is a concurrency-safe stand-in for the config loader: tests swap
// the value mid-flight, exactly as a config reload would.
type liveConfig struct {
	mu  sync.Mutex
	cfg config.WebhookConfig
}

func (l *liveConfig) set(cfg config.WebhookConfig) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg = cfg
}

func (l *liveConfig) get() config.WebhookConfig {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cfg
}

func signedRequest(t *testing.T, path, secret string, payload []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signPayload([]byte(secret), payload))
	return req
}

// A reloaded secret takes effect on the next delivery: no restart required.
// This is what makes rotation possible at all — the old secret cannot sign the
// delivery that switches to the new one if settings were frozen at startup.
func TestWebhookHandler_LiveConfigRotatesSecret(t *testing.T) {
	t.Parallel()

	var reloads atomic.Int64
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error {
		reloads.Add(1)
		return nil
	}, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}

	live := &liveConfig{cfg: config.WebhookConfig{Path: "/hook", Secret: secretBefore}}
	w.SetConfigSource(live.get)

	var (
		secretMu sync.Mutex
		secret   = secretBefore
	)
	w.SetSecretSource(func() (string, bool, error) {
		secretMu.Lock()
		defer secretMu.Unlock()
		return secret, true, nil
	})

	payload := makePayload("refs/heads/main")

	// Before rotation the new secret must not be accepted.
	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretAfter, payload))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-rotation request signed with the new secret: got %d, want 401", rec.Code)
	}

	// Rotate the secret behind the strategy's back, as a rotated secret file
	// would be.
	secretMu.Lock()
	secret = secretAfter
	secretMu.Unlock()

	rec = httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretAfter, payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("post-rotation request signed with the new secret: got %d, want 200; body: %s",
			rec.Code, rec.Body.String())
	}
	if got := reloads.Load(); got != 1 {
		t.Fatalf("reloads = %d, want 1", got)
	}

	// The retired secret is rejected immediately.
	rec = httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretBefore, payload))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("request signed with the retired secret: got %d, want 401", rec.Code)
	}
}

// Tightening allowed_ips through a reload applies to the next delivery.
func TestWebhookHandler_LiveConfigAppliesAllowlist(t *testing.T) {
	t.Parallel()

	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error { return nil }, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}

	live := &liveConfig{cfg: config.WebhookConfig{Path: "/hook", Secret: secretBefore}}
	w.SetConfigSource(live.get)

	payload := makePayload("refs/heads/main")
	req := signedRequest(t, "/hook", secretBefore, payload)
	req.RemoteAddr = "203.0.113.7:5555"

	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("no allowlist: got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	// Tighten the allowlist to a range that excludes the caller.
	live.set(config.WebhookConfig{
		Path:       "/hook",
		Secret:     secretBefore,
		AllowedIPs: []string{"198.51.100.0/24"},
	})

	req = signedRequest(t, "/hook", secretBefore, payload)
	req.RemoteAddr = "203.0.113.7:5555"
	rec = httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tightened allowlist: got %d, want 403; body: %s", rec.Code, rec.Body.String())
	}
}

// A reloaded branch_filter applies to the next delivery.
func TestWebhookHandler_LiveConfigAppliesBranchFilter(t *testing.T) {
	t.Parallel()

	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error { return nil }, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}

	live := &liveConfig{cfg: config.WebhookConfig{Path: "/hook", Secret: secretBefore}}
	w.SetConfigSource(live.get)

	live.set(config.WebhookConfig{
		Path:         "/hook",
		Secret:       secretBefore,
		BranchFilter: "main",
	})

	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretBefore, makePayload("refs/heads/dev")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("filtered branch: got %d, want 202; body: %s", rec.Code, rec.Body.String())
	}
}

// Without a config source the construction-time copy is used, so wiring is
// optional and existing callers keep working.
func TestWebhookHandler_NoConfigSourceUsesStartupSnapshot(t *testing.T) {
	t.Parallel()

	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error { return nil }, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretBefore, makePayload("refs/heads/main")))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
}

// Concurrent deliveries must not run the reloader at the same time: overlapping
// reloads (config, theme, content scan, search build) can otherwise finish out
// of order and publish the older generation last.
func TestWebhookHandler_SerialisesConcurrentReloads(t *testing.T) {
	t.Parallel()

	const secret = "serialised-reload-secret-32-bytes-long" //nolint:gosec // G101: test fixture, not a credential

	var (
		inFlight atomic.Int32
		overlaps atomic.Int32
		calls    atomic.Int32
	)
	reloader := func() error {
		if inFlight.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer inFlight.Add(-1)
		calls.Add(1)
		time.Sleep(2 * time.Millisecond) // widen the window for a race
		return nil
	}

	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:      "/hook",
		Secret:    secret,
		RateLimit: 1000, // leave the verified budget out of the picture
	}, reloader, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}

	payload := makePayload("refs/heads/main")
	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := signedRequest(t, "/hook", secret, payload)
			req.Header.Set("X-GitHub-Delivery", "delivery-"+strconv.Itoa(i))
			rec := httptest.NewRecorder()
			w.Handler().ServeHTTP(rec, req)
			codes[i] = rec.Code
		}()
	}
	wg.Wait()

	if got := overlaps.Load(); got != 0 {
		t.Errorf("reloader ran concurrently %d time(s); reloads must be serialised", got)
	}
	if got := calls.Load(); got != n {
		t.Errorf("reloader calls = %d, want %d", got, n)
	}
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("request %d: got %d, want 200", i, code)
		}
	}
}

// When the configured secret cannot be read, deliveries fail closed (503) and
// no reload runs: a secret that was rotated away must never still be trusted.
// GitHub retries a failed delivery, so recovery is automatic.
func TestWebhookHandler_SecretSourceErrorFailsClosed(t *testing.T) {
	t.Parallel()

	var reloads atomic.Int64
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error {
		reloads.Add(1)
		return nil
	}, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}
	w.SetSecretSource(func() (string, bool, error) {
		return "", false, errors.New("secret file is gone")
	})

	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretBefore, makePayload("refs/heads/main")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503; body: %s", rec.Code, rec.Body.String())
	}
	if got := reloads.Load(); got != 0 {
		t.Fatalf("reloads = %d, want 0", got)
	}
}

// Unauthenticated junk must not reach the secret source, or a flood would turn
// the webhook path into a file-read amplifier for a file-backed secret.
func TestWebhookHandler_SecretSourceSkippedForUnauthenticatedRequests(t *testing.T) {
	t.Parallel()

	var reads atomic.Int64
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error { return nil }, webhookLogger(), testResWL)
	if err != nil {
		t.Fatal(err)
	}
	w.SetSecretSource(func() (string, bool, error) {
		reads.Add(1)
		return secretBefore, true, nil
	})

	// No signature header at all.
	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(makePayload("refs/heads/main"))))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned request: got %d, want 401", rec.Code)
	}

	// Malformed signature header.
	req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(makePayload("refs/heads/main")))
	req.Header.Set("X-Hub-Signature-256", "sha256=nope")
	rec = httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed signature: got %d, want 401", rec.Code)
	}

	if got := reads.Load(); got != 0 {
		t.Fatalf("secret source reads = %d, want 0 for unauthenticated requests", got)
	}

	// A well-formed signature does consult the source.
	rec = httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, signedRequest(t, "/hook", secretBefore, makePayload("refs/heads/main")))
	if rec.Code != http.StatusOK {
		t.Fatalf("signed request: got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("secret source reads = %d, want 1", got)
	}
}
