package gitops

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// configWebhook builds a minimal valid webhook config for these tests.
func configWebhook(secret string) config.WebhookConfig {
	return config.WebhookConfig{Path: "/hook", Secret: secret}
}

// discardTestLogger returns a logger that drops everything.
func discardTestLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// counterValue reads the current value of a webhook outcome counter.
func counterValue(t *testing.T, outcome string) float64 {
	t.Helper()
	return testutil.ToFloat64(webhookRequestsTotal.WithLabelValues(outcome))
}

func TestDeliveryCache_DetectsDuplicateWithinTTL(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	c := newDeliveryCache(time.Minute, 8)
	c.now = func() time.Time { return now }

	if c.observe("abc") {
		t.Fatal("first observation must not be a duplicate")
	}
	if !c.observe("abc") {
		t.Fatal("second observation must be a duplicate")
	}
	if c.observe("def") {
		t.Fatal("a different delivery id must not be a duplicate")
	}
}

func TestDeliveryCache_ExpiresAfterTTL(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	c := newDeliveryCache(time.Minute, 8)
	c.now = func() time.Time { return now }

	c.observe("abc")
	now = now.Add(time.Minute + time.Second)
	if c.observe("abc") {
		t.Fatal("an entry older than the TTL must be treated as new")
	}
}

func TestDeliveryCache_BoundedByLRU(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	c := newDeliveryCache(time.Hour, 2)
	c.now = func() time.Time { return now }

	c.observe("one")
	c.observe("two")
	c.observe("three") // evicts "one", the least recently seen

	if len(c.entries) != 2 || c.lru.Len() != 2 {
		t.Fatalf("cache size = %d/%d, want 2/2", len(c.entries), c.lru.Len())
	}
	if c.observe("one") {
		t.Fatal("evicted id must not be reported as a duplicate")
	}
	if !c.observe("three") {
		t.Fatal("recent id must still be remembered")
	}
}

func TestDeliveryCache_DisabledWithoutTTLOrCapacity(t *testing.T) {
	t.Parallel()

	for _, c := range []*deliveryCache{newDeliveryCache(0, 10), newDeliveryCache(time.Minute, 0), nil} {
		if c.observe("abc") {
			t.Fatal("a disabled cache must never report a duplicate")
		}
	}
}

// sendDelivery posts a correctly signed request with the given headers.
func sendDelivery(t *testing.T, w *WebhookStrategy, secret, deliveryID string) *httptest.ResponseRecorder {
	t.Helper()

	body := []byte(`{"ref":"refs/heads/main"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)

	req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if deliveryID != "" {
		req.Header.Set("X-GitHub-Delivery", deliveryID)
	}

	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	return rec
}

// A captured signed request replayed with the same X-GitHub-Delivery value is
// answered 200 without triggering a second reload.
func TestWebhookHandler_RejectsReplayedDelivery(t *testing.T) {
	const secret = "replay-protection-secret-32-bytes-ok!!"

	var reloads int
	w, err := NewWebhookStrategy(configWebhook(secret), func() error {
		reloads++
		return nil
	}, discardTestLogger(), fixedIP("192.0.2.10"))
	if err != nil {
		t.Fatal(err)
	}

	if rec := sendDelivery(t, w, secret, "72d3162e-cc78-11e3-81ab-4c9367dc0958"); rec.Code != http.StatusOK {
		t.Fatalf("first delivery: got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if reloads != 1 {
		t.Fatalf("reloads after first delivery = %d, want 1", reloads)
	}

	beforeCount := counterValue(t, outcomeReplayedDelivery)

	rec := sendDelivery(t, w, secret, "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	if rec.Code != http.StatusOK {
		t.Fatalf("replayed delivery: got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); !bytes.Contains([]byte(got), []byte("duplicate")) {
		t.Errorf("replayed delivery body = %q, want it to say it was a duplicate", got)
	}
	if reloads != 1 {
		t.Errorf("reloads after replay = %d, want 1 (a replay must not reload)", reloads)
	}
	if got := counterValue(t, outcomeReplayedDelivery) - beforeCount; got != 1 {
		t.Errorf("%s delta = %v, want 1", outcomeReplayedDelivery, got)
	}
}

// Deliveries with distinct ids, or with no delivery header at all, keep working.
func TestWebhookHandler_DistinctDeliveriesStillReload(t *testing.T) {
	const secret = "replay-protection-secret-32-bytes-ok!!"

	var reloads int
	w, err := NewWebhookStrategy(configWebhook(secret), func() error {
		reloads++
		return nil
	}, discardTestLogger(), fixedIP("192.0.2.11"))
	if err != nil {
		t.Fatal(err)
	}

	for i := range 3 {
		if rec := sendDelivery(t, w, secret, "delivery-"+strconv.Itoa(i)); rec.Code != http.StatusOK {
			t.Fatalf("delivery %d: got %d, want 200", i, rec.Code)
		}
	}
	if rec := sendDelivery(t, w, secret, ""); rec.Code != http.StatusOK {
		t.Fatalf("delivery without an id: got %d, want 200", rec.Code)
	}
	if reloads != 4 {
		t.Errorf("reloads = %d, want 4", reloads)
	}
}

// An unauthenticated caller must not be able to pre-register a delivery id and
// thereby suppress the genuine delivery that carries it.
func TestWebhookHandler_ReplayCacheOnlyFedByVerifiedDeliveries(t *testing.T) {
	const secret = "replay-protection-secret-32-bytes-ok!!"

	var reloads int
	w, err := NewWebhookStrategy(configWebhook(secret), func() error {
		reloads++
		return nil
	}, discardTestLogger(), fixedIP("192.0.2.12"))
	if err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"ref":"refs/heads/main"}`)
	req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+string(bytes.Repeat([]byte("0"), 64)))
	req.Header.Set("X-GitHub-Delivery", "poison-me")
	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged delivery: got %d, want 401", rec.Code)
	}

	rec = sendDelivery(t, w, secret, "poison-me")
	if rec.Code != http.StatusOK || reloads != 1 {
		t.Fatalf("genuine delivery after a forged one: got %d, reloads %d; want 200 and 1 reload", rec.Code, reloads)
	}
}

// Delivery ids longer than the cap are ignored rather than stored, so one
// authenticated caller cannot pin unbounded memory.
func TestWebhookHandler_OversizedDeliveryIDIgnored(t *testing.T) {
	const secret = "replay-protection-secret-32-bytes-ok!!"

	var reloads int
	w, err := NewWebhookStrategy(configWebhook(secret), func() error {
		reloads++
		return nil
	}, discardTestLogger(), fixedIP("192.0.2.13"))
	if err != nil {
		t.Fatal(err)
	}

	huge := string(bytes.Repeat([]byte("x"), maxDeliveryIDLen+1))
	for range 2 {
		if rec := sendDelivery(t, w, secret, huge); rec.Code != http.StatusOK {
			t.Fatalf("oversized id: got %d, want 200", rec.Code)
		}
	}
	if reloads != 2 {
		t.Errorf("reloads = %d, want 2 (oversized ids are not remembered)", reloads)
	}
	if got := len(w.deliveries.entries); got != 0 {
		t.Errorf("delivery cache entries = %d, want 0", got)
	}
}
