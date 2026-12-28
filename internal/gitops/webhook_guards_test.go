package gitops

// The four tests in this file are the rows of #464: each one fails when its
// behaviour is removed from the handler, so a mutation of that behaviour
// cannot stay green.

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// signedGuardRequest is one correctly signed push delivery for the guard tests.
func signedGuardRequest(t *testing.T, method string) *http.Request {
	t.Helper()

	payload, _ := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	req := httptest.NewRequest(method, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
	req.Header.Set("X-GitHub-Event", "push")
	req.RemoteAddr = "192.0.2.130:1234"

	return req
}

// The answer to an accepted delivery does not wait for the pull: the 200 is
// written while the pull is still gated open. A handler that ran the pull
// inline would not return here at all.
func TestWebhookHandler_AnswerDoesNotWaitForThePull(t *testing.T) {
	setWebhookGap(t, 0)

	gate := make(chan struct{})
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.gate = gate })
	h.start(t)
	// LIFO: the gate opens before the harness cancel and Stop run.
	t.Cleanup(func() { close(gate) })

	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ws.Handler().ServeHTTP(rec, signedGuardRequest(t, http.MethodPost))
		done <- rec.Code
	}()

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the answer waited for the pull: the handler must enqueue and return")
	}

	// The pull is now in flight and still gated: nothing has been reloaded.
	h.waitEntered(t)
	if got := h.reloads.count(); got != 0 {
		t.Fatalf("reloads = %d while the pull was still in flight, want 0", got)
	}
}

// The rejected budget is kept per client address: one address over its budget
// does not push a second address over.
func TestWebhookHandler_FailureBudgetIsPerAddress(t *testing.T) {
	ip := &switchIP{ip: "192.0.2.1"}
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, RateLimit: 1,
	}, func() error { return nil }, slog.New(slog.DiscardHandler), ip)
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}

	// An unsigned request costs one slot of the address's rejected budget.
	send := func() int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = ip.ip + ":1234"
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		return rec.Code
	}

	if got := send(); got != http.StatusUnauthorized {
		t.Fatalf("first request from the first address = %d, want 401", got)
	}
	if got := send(); got != http.StatusTooManyRequests {
		t.Fatalf("second request from the first address = %d, want 429", got)
	}

	ip.ip = "192.0.2.2"
	if got := send(); got != http.StatusUnauthorized {
		t.Fatalf("first request from the second address = %d, want 401 (its own budget)", got)
	}

	ip.ip = "192.0.2.1"
	if got := send(); got != http.StatusTooManyRequests {
		t.Fatalf("the first address is still over its budget = %d, want 429", got)
	}

	ip.ip = "192.0.2.2"
	if got := send(); got != http.StatusTooManyRequests {
		t.Fatalf("the second address is now over its budget = %d, want 429", got)
	}
}

// Past the rejected budget the handler stays silent: the over-budget 429 logs
// nothing at all — no WARN, no INFO, no DEBUG — and the record count does not
// grow over further over-budget rejections. The baseline is sampled BEFORE
// the first over-budget request, right after the in-budget 401, and every
// record is counted, not one message and not one level.
func TestWebhookHandler_OverBudgetLogsNoWarn(t *testing.T) {
	ip := &switchIP{ip: "192.0.2.1"}
	buf := newSafeBuffer()
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, RateLimit: 1,
	}, func() error { return nil },
		slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), ip)
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}
	// One line per record; a Debug or Info line is a record too.
	records := func() int { return strings.Count(buf.String(), "level=") }

	send := func() int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = ip.ip + ":1234"
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		return rec.Code
	}

	// Within the budget: one 401 and its one record. The baseline is taken
	// here.
	if got := send(); got != http.StatusUnauthorized {
		t.Fatalf("first request = %d, want 401", got)
	}
	baseline := records()
	if baseline != 1 {
		t.Fatalf("records after the in-budget 401 = %d, want 1", baseline)
	}

	// Over the budget: 429, and nothing logged at any level — now or later.
	for range 4 {
		if got := send(); got != http.StatusTooManyRequests {
			t.Fatalf("over-budget request = %d, want 429", got)
		}
		if got := records(); got != baseline {
			t.Errorf("records over the over-budget requests = %d, want the sampled %d", got, baseline)
		}
	}
}

// The method is checked first: a GET is answered 405 whatever else it carries,
// and it starts no work.
func TestWebhookHandler_MethodCheckedFirst(t *testing.T) {
	ip := &switchIP{ip: "192.0.2.9"}
	puller := newFakeWorkerPuller()
	reloads := &reloadRecorder{}
	ws, err := NewWebhookStrategy(config.WebhookConfig{
		Path: "/hooks/git", Secret: workerSecret, RateLimit: 10,
		AllowedIPs: []string{"198.51.100.0/24"},
	}, reloads.reload, slog.New(slog.DiscardHandler), ip)
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}
	ws.SetPuller(puller, "https://example.com/repo.git", "main", t.TempDir())

	get := func() int {
		req := signedGuardRequest(t, http.MethodGet)
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		return rec.Code
	}

	// A GET from a disallowed address: 405, not the 403 of the address check.
	ip.ip = "192.0.2.9"
	if got := get(); got != http.StatusMethodNotAllowed {
		t.Errorf("GET from a disallowed address = %d, want 405", got)
	}

	// A GET from an allowed address without a signature header: 405, not the
	// 401 the signature check would give. The request carries no
	// X-Hub-Signature-256, so the method check must come before it.
	ip.ip = "198.51.100.5"
	unsignedGet := httptest.NewRequest(http.MethodGet, "/hooks/git", bytes.NewReader([]byte(`{}`)))
	unsignedGet.RemoteAddr = ip.ip + ":1234"
	recUnsigned := httptest.NewRecorder()
	ws.Handler().ServeHTTP(recUnsigned, unsignedGet)
	if recUnsigned.Code != http.StatusMethodNotAllowed {
		t.Errorf("unsigned GET from an allowed address = %d, want 405", recUnsigned.Code)
	}

	// A signed GET from an allowed address: 405, and no pull, no queued pull
	// and no rescan.
	req := signedGuardRequest(t, http.MethodGet)
	req.RemoteAddr = ip.ip + ":1234"
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("signed GET = %d, want 405", rec.Code)
	}
	if got := puller.callCount(); got != 0 {
		t.Errorf("pulls = %d, want 0", got)
	}
	if got := len(ws.deliveries); got != 0 {
		t.Errorf("queued pulls = %d, want 0", got)
	}
	if got := reloads.count(); got != 0 {
		t.Errorf("reloads = %d, want 0", got)
	}
}
