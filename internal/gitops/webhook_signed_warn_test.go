package gitops

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const warnSecret = "test-secret-for-signed-warn-32-bytes!"

// switchIP is a client-address resolver the test can move.
type switchIP struct{ ip string }

func (s *switchIP) ClientIP(*http.Request) string { return s.ip }

// warnHandler builds the strategy's own handler with a log buffer, a movable
// client address and a clock for the log limiter.
func warnHandler(t *testing.T, cfg config.WebhookConfig, clock *time.Time) (http.HandlerFunc, *bytes.Buffer, *switchIP) {
	t.Helper()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ip := &switchIP{ip: "192.0.2.77"}
	ws, err := NewWebhookStrategy(cfg, func() error { return nil }, logger, ip)
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}

	limits := newWebhookLimits(cfg.RateLimit)
	if clock != nil {
		limits.signed.now = func() time.Time { return *clock }
	}

	return ws.buildHandler(limits), &buf, ip
}

// deliver sends one correctly signed request.
func deliver(t *testing.T, handler http.HandlerFunc, event string, body []byte) int {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/api/webhook", bytes.NewReader(body))
	mac := hmac.New(sha256.New, []byte(warnSecret))
	mac.Write(body)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if event != "-" {
		req.Header.Set("X-GitHub-Event", event)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	return rec.Code
}

// A correctly signed request passes the HMAC check, so it cannot be refused as
// junk: one captured delivery replayed with a changing event header would
// otherwise write a WARN line per request, at no cost to the caller. #320
func TestWebhookHandler_BoundsTheWarnLinesASignedRequestCanCause(t *testing.T) {
	const attempts = 20

	rows := []struct {
		name    string
		cfg     config.WebhookConfig
		event   string // "-" sends no event header
		body    string
		status  int
		outcome string
		message string
	}{
		{"an event that is not allowed", config.WebhookConfig{Path: "/api/webhook", Secret: warnSecret, AllowedEvents: []string{"push"}}, "ping", `{"ref":"refs/heads/main"}`, http.StatusForbidden, outcomeEventRejected, "event type not allowed"},
		{"no event header", config.WebhookConfig{Path: "/api/webhook", Secret: warnSecret, AllowedEvents: []string{"push"}}, "-", `{"ref":"refs/heads/main"}`, http.StatusForbidden, outcomeEventRejected, "missing event header with active event filter"},
		{"an invalid payload", config.WebhookConfig{Path: "/api/webhook", Secret: warnSecret, BranchFilter: "main"}, "push", `{"ref":`, http.StatusBadRequest, outcomeInvalidPayload, "invalid JSON payload"},
		{"over the verified budget", config.WebhookConfig{Path: "/api/webhook", Secret: warnSecret, RateLimit: 1}, "push", `{"ref":"refs/heads/main"}`, http.StatusTooManyRequests, outcomeVerifiedBudget, "rate limited verified delivery"},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			handler, logs, _ := warnHandler(t, row.cfg, nil)

			if row.status == http.StatusTooManyRequests {
				// One delivery inside the budget, so the rest are over it.
				if got := deliver(t, handler, "push", []byte(`{"ref":"refs/heads/main"}`)); got != http.StatusOK {
					t.Fatalf("the delivery inside the budget: %d, want 200", got)
				}
			}

			before := testutil.ToFloat64(webhookRequestsTotal.WithLabelValues(row.outcome))
			for i := 0; i < attempts; i++ {
				event := row.event
				if event != "-" && row.status == http.StatusForbidden && row.message == "event type not allowed" {
					event = "ping" + strings.Repeat("x", i) // a different name each time
				}
				if got := deliver(t, handler, event, []byte(row.body)); got != row.status {
					t.Fatalf("attempt %d: status %d, want %d", i, got, row.status)
				}
			}

			if got := strings.Count(logs.String(), row.message); got != 1 {
				t.Errorf("`%s` lines = %d, want 1:\n%s", row.message, got, logs.String())
			}
			if d := testutil.ToFloat64(webhookRequestsTotal.WithLabelValues(row.outcome)) - before; d != attempts {
				t.Errorf("%s delta = %v, want %d", row.outcome, d, attempts)
			}
			if row.status != http.StatusTooManyRequests && strings.Contains(logs.String(), "192.0.2.77") {
				t.Errorf("the line prints the client address:\n%s", logs.String())
			}
		})
	}
}

// The event name is cut, and the bound is per address and expires. #320
func TestWebhookHandler_WarnLineBound(t *testing.T) {
	clock := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.WebhookConfig{Path: "/api/webhook", Secret: warnSecret, AllowedEvents: []string{"push"}}

	handler, logs, ip := warnHandler(t, cfg, &clock)
	body := []byte(`{"ref":"refs/heads/main"}`)

	long := strings.Repeat("e", 5000)
	if got := deliver(t, handler, long, body); got != http.StatusForbidden {
		t.Fatalf("a long event name: %d, want 403", got)
	}
	if strings.Contains(logs.String(), strings.Repeat("e", maxEchoedRefLen+1)) {
		t.Errorf("the line holds more than %d bytes of the event name", maxEchoedRefLen)
	}
	if !strings.Contains(logs.String(), "event="+strings.Repeat("e", maxEchoedRefLen)) {
		t.Errorf("the line does not hold the cut name:\n%s", logs.String())
	}

	for _, step := range []struct {
		what string
		ip   string
		want int
	}{
		{"the same address again", "192.0.2.77", 1},
		{"a second address", "192.0.2.78", 2},
		{"the first address after the window", "192.0.2.77", 3},
	} {
		if step.want == 3 {
			clock = clock.Add(time.Minute + time.Second)
		}
		ip.ip = step.ip
		deliver(t, handler, "ping", body)
		if got := strings.Count(logs.String(), "event type not allowed"); got != step.want {
			t.Errorf("lines after %s = %d, want %d", step.what, got, step.want)
		}
	}
}

// One address and RateLimit 1: each of the four reasons a signed request is
// refused for gets exactly one line. #320
func TestWebhookHandler_OneWarnLinePerReason(t *testing.T) {
	clock := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	handler, logs, _ := warnHandler(t, config.WebhookConfig{
		Path: "/api/webhook", Secret: warnSecret,
		AllowedEvents: []string{"push"}, BranchFilter: "main", RateLimit: 1,
	}, &clock)

	body := `{"ref":"refs/heads/main"}`
	steps := []struct {
		event, body, message string
		status               int
	}{
		{"ping", body, "event type not allowed", http.StatusForbidden},
		{"-", body, "missing event header with active event filter", http.StatusForbidden},
		{"push", `{"ref":`, "invalid JSON payload", http.StatusBadRequest},
		{"push", body, "", http.StatusOK},
		{"push", body, "rate limited verified delivery", http.StatusTooManyRequests},
	}
	for i, step := range steps {
		if got := deliver(t, handler, step.event, []byte(step.body)); got != step.status {
			t.Fatalf("step %d: status %d, want %d", i, got, step.status)
		}
		if step.message != "" {
			if got := strings.Count(logs.String(), step.message); got != 1 {
				t.Errorf("`%s` lines = %d, want 1:\n%s", step.message, got, logs.String())
			}
		}
	}
}
