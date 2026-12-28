package gitops

// The tests in this file pin the cleaning of a request-supplied value that
// the handler echoes in the 202 answer, in the X-Blogflow-Branch-Skipped
// header and in the DEBUG line (#457, with the #330 backlog point on the
// echoed ref).

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/khaines/blogflow/internal/config"
)

// recordCapture keeps the message and the attributes of every record the
// handler logs. Record.Attrs does not include the message, so it is stored
// separately.
type recordCapture struct {
	slog.Handler

	mu      sync.Mutex
	records []map[string]string
}

func (h *recordCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})

	h.mu.Lock()
	h.records = append(h.records, attrs)
	h.mu.Unlock()

	return h.Handler.Handle(context.Background(), r)
}

func (h *recordCapture) find(msg string) (map[string]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, attrs := range h.records {
		if attrs["msg"] == msg {
			return attrs, true
		}
	}

	return nil, false
}

// echoStrategy builds the handler with a capturing logger and a branch filter.
func echoStrategy(t *testing.T, cfg config.WebhookConfig) (*WebhookStrategy, *recordCapture) {
	t.Helper()

	capture := &recordCapture{Handler: slog.NewTextHandler(newSafeBuffer(), &slog.HandlerOptions{Level: slog.LevelDebug})}
	cfg.Path = "/hooks/git"
	cfg.Secret = workerSecret
	ws, err := NewWebhookStrategy(cfg, func() error { return nil }, slog.New(capture), fixedIP("192.0.2.10"))
	if err != nil {
		t.Fatalf("NewWebhookStrategy: %v", err)
	}

	return ws, capture
}

// sendRef delivers one signed push to ref and returns the recorder.
func sendRef(t *testing.T, ws *WebhookStrategy, ref string) *httptest.ResponseRecorder {
	t.Helper()

	payload, _ := json.Marshal(map[string]string{"ref": ref})
	req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
	req.Header.Set("X-GitHub-Event", "push")
	req.RemoteAddr = "192.0.2.130:1234"

	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	return rec
}

// checkEcho asserts the cleaning property on one echoed value: printable
// runes only, valid UTF-8, at most maxEchoedRefLen bytes, and the same value
// in the body, the header and the DEBUG line.
func checkEcho(t *testing.T, capture *recordCapture, rec *httptest.ResponseRecorder, echo string) {
	t.Helper()

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/plain; charset=utf-8", ct)
	}

	header := rec.Header().Get("X-Blogflow-Branch-Skipped")
	if rec.Body.String() != echo+" (no action)" || header != echo {
		t.Errorf("body = %q, header = %q, want %q and %q", rec.Body.String(), header, echo+" (no action)", echo)
	}
	if len(header) > maxEchoedRefLen || !utf8.ValidString(header) {
		t.Errorf("echoed ref = %q: %d bytes, valid UTF-8 %v", header, len(header), utf8.ValidString(header))
	}
	if i := strings.IndexFunc(header, func(r rune) bool { return !unicode.IsPrint(r) }); i >= 0 {
		t.Errorf("echoed ref holds the non-printable rune %q", header[i:])
	}

	attrs, ok := capture.find("ignoring push to non-matching branch")
	if !ok {
		t.Fatalf("no DEBUG line:\n%+v", capture.records)
	}
	if attrs["ref"] != echo {
		t.Errorf("DEBUG ref = %q, want %q", attrs["ref"], echo)
	}
}

func TestWebhookHandler_SkippedBranchEcho(t *testing.T) {
	// The runes that need a decision sit before the 256-byte cut, so a cut
	// that lands on them is visible; the straddling row puts the cut inside a
	// multi-byte rune, where a raw byte cut would split it.
	for _, tc := range []struct{ name, ref, want string }{
		{"300 bytes of 3-byte runes", "refs/heads/" + strings.Repeat("あ", 100), "refs/heads/" + strings.Repeat("あ", 81)},
		{"exactly 256 bytes", "refs/heads/" + strings.Repeat("e", 245), "refs/heads/" + strings.Repeat("e", 245)},
		{"controls and an invalid byte", "refs/heads/main\x00\n\r\x7f\x1b[31m\xffdev", "refs/heads/main[31m" + string(rune(0xFFFD)) + "dev"},
		{"C0 controls dropped", "refs/heads/a\tb\vc\fd\x1be\x7ff", "refs/heads/abcdef"},
		{"C1 control dropped", "refs/heads/a\u0085b", "refs/heads/ab"},
		{"format controls dropped", "refs/heads/a\u200bb\u202ec\u2066d", "refs/heads/abcd"},
		{"line and paragraph separators dropped", "refs/heads/a\u2028b\u2029c", "refs/heads/abc"},
		{"non-breaking space dropped", "refs/heads/a\u00a0b", "refs/heads/ab"},
		{"combining mark kept", "refs/heads/e\u0301", "refs/heads/e\u0301"},
		{"cut straddles a rune", "refs/heads/" + strings.Repeat("e", 242) + "\U00010000", "refs/heads/" + strings.Repeat("e", 242)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, capture := echoStrategy(t, config.WebhookConfig{BranchFilter: "staging"})
			rec := sendRef(t, ws, tc.ref)
			checkEcho(t, capture, rec, tc.want)
		})
	}
}

// referenceEcho is the reference implementation of the cleaning property: it
// drops every rune unicode.IsPrint rejects (for-range semantics, so an
// invalid UTF-8 byte becomes U+FFFD), then cuts to at most maxEchoedRefLen
// bytes backing off while the cut is not on a rune boundary. TestTruncatedEcho
// compares truncatedEcho against it over generated inputs, so a single-rune
// exception in either direction fails even though the class table documents
// one representative rune per class.
func referenceEcho(value string) string {
	var b strings.Builder
	for _, r := range value {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
	}
	s := b.String()
	cut := min(len(s), maxEchoedRefLen)
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut]
}

func TestTruncatedEchoMatchesReference(t *testing.T) {
	inputs := []string{
		"-",
		"a\x01\t\x0b\x0c\r\x1b\x7f\x85\xa0\xad\u00ad\u200d\u200b\u202e\u2066\u2028\u2029b",
		"e\u0301 \u00e9 \u6f22 \U0001f389",
		strings.Repeat("e", 300),
		"refs/heads/" + strings.Repeat("e", 242) + "\U00010000",
		"\xff\xfe\x80\xe3\x81 x\x00\xff" + strings.Repeat("\u6f22", 90),
	}
	// Deterministic pseudo-random bytes, invalid UTF-8 included.
	seed := uint32(42)
	for range 32 {
		var b strings.Builder
		for range 40 {
			seed = seed*1664525 + 1013904223
			b.WriteByte(byte((seed >> 16) & 0xff))
		}
		inputs = append(inputs, b.String())
	}

	for _, in := range inputs {
		got := truncatedEcho(in)
		if want := referenceEcho(in); got != want {
			t.Errorf("truncatedEcho(%q) = %q, reference %q", in, got, want)
		}
		if len(got) > maxEchoedRefLen || !utf8.ValidString(got) ||
			strings.IndexFunc(got, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			t.Errorf("truncatedEcho(%q) = %q: %d bytes, valid UTF-8 %v", in, got, len(got), utf8.ValidString(got))
		}
	}
}

// The delivery ID on the accepted-delivery line is cleaned in both arms: the
// log carries the cleaned string, and the kept space shows the filter keeps
// every printable rune, not a narrower set.
func TestWebhookHandler_DeliveryIDIsCleaned(t *testing.T) {
	for _, withPuller := range []bool{false, true} {
		name := "without a puller"
		if withPuller {
			name = "with a puller"
		}
		t.Run(name, func(t *testing.T) {
			ws, capture := echoStrategy(t, config.WebhookConfig{BranchFilter: "main"})
			if withPuller {
				ws.SetPuller(newFakeWorkerPuller(), "https://example.com/repo.git", "main", t.TempDir())
			}
			payload, _ := json.Marshal(map[string]string{"ref": "refs/heads/main"})
			req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
			req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
			req.Header.Set("X-GitHub-Event", "push")
			req.Header.Set("X-GitHub-Delivery", "del\x00\n\u202e id 1")
			req.RemoteAddr = "192.0.2.130:1234"
			rec := httptest.NewRecorder()
			ws.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			attrs, ok := capture.find("webhook delivery accepted")
			if !ok {
				t.Fatalf("no accepted line:\n%+v", capture.records)
			}
			if want := "del id 1"; attrs["delivery_id"] != want {
				t.Errorf("delivery_id = %q, want %q (controls dropped, the space kept)", attrs["delivery_id"], want)
			}
		})
	}
}

// panicText passes the panic message through the same helper, so a control
// character in a panic never reaches the log line.
func TestPanicTextIsCleaned(t *testing.T) {
	got := panicText("boom \x00 \x1b[31m tail")
	if want := "boom  [31m tail"; got != want {
		t.Errorf("panicText = %q, want %q", got, want)
	}
}

// The shared helper reaches the other callers of truncatedEcho: the event
// name on the refusal WARN line is cleaned the same way.
func TestWebhookHandler_EchoHelperCleansEventName(t *testing.T) {
	ws, capture := echoStrategy(t, config.WebhookConfig{
		BranchFilter:  "main",
		AllowedEvents: []string{"push"},
	})

	payload, _ := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
	req.Header.Set("X-GitHub-Event", "ping\x00"+strings.Repeat("e", 300))
	req.RemoteAddr = "192.0.2.130:1234"
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	attrs, ok := capture.find("event type not allowed")
	if !ok {
		t.Fatalf("no WARN line:\n%+v", capture.records)
	}
	if want := "ping" + strings.Repeat("e", maxEchoedRefLen-len("ping")); attrs["event"] != want {
		t.Errorf("event attribute = %q, want %q", attrs["event"], want)
	}
}
