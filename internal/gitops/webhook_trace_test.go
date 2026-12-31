package gitops_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
	blogotel "github.com/khaines/blogflow/internal/otel"
	"go.opentelemetry.io/otel/trace"
)

// These tests pin the log correlation the deployment guide promises for the
// webhook's request-path lines: each carries the trace ID of the delivery it
// was written for. The strategy logger is wrapped in the TraceHandler the
// binary installs (cmd/blogflow) and handed to NewWebhookStrategy directly —
// no global logger is swapped. The span is put in the request context the way
// the otelhttp middleware would. No test here runs in parallel: the accepted
// lines update process-wide sync metrics, and each case builds a fresh
// strategy because the signed limiter allows one WARN per reason and IP per
// minute.

// webhookTraceIDHex is the trace ID of the span webhookSpanCtx carries.
const webhookTraceIDHex = "bb020406080a0c0e10121416181a1c1e"

const webhookTraceSecret = "test-secret-for-minimum-32-bytes-ok!"

// webhookSpanCtx returns a context carrying a known, sampled span.
func webhookSpanCtx() context.Context {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0xbb, 0x02, 0x04, 0x06, 0x08, 0x0a, 0x0c, 0x0e, 0x10, 0x12, 0x14, 0x16, 0x18, 0x1a, 0x1c, 0x1e},
		SpanID:     trace.SpanID{0xdd, 0x01, 0x03, 0x05, 0x07, 0x09, 0x0b, 0x0f},
		TraceFlags: trace.FlagsSampled,
	})
	return trace.ContextWithSpanContext(context.Background(), sc)
}

// webhookTraceLogger returns a strategy logger wrapped in the production
// TraceHandler, writing to a fresh buffer, plus a snapshot of the buffer.
func webhookTraceLogger() (*slog.Logger, func() string) {
	var buf bytes.Buffer
	log := slog.New(blogotel.TraceHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return log, func() string { return buf.String() }
}

// wantWebhookTraceLine fails unless the captured log holds exactly one line
// with the given message and that line carries the known trace ID exactly
// once: a hand-written field beside the injected one would show up as a
// second occurrence.
func wantWebhookTraceLine(t *testing.T, logText func() string, msg string) string {
	t.Helper()
	var found string
	for _, line := range strings.Split(logText(), "\n") {
		if strings.Contains(line, `msg="`+msg+`"`) {
			if found != "" {
				t.Fatalf("more than one line with msg=%q:\n%s", msg, logText())
			}
			found = line
		}
	}
	if found == "" {
		t.Fatalf("no line with msg=%q:\n%s", msg, logText())
	}
	if n := strings.Count(found, "trace_id="+webhookTraceIDHex); n != 1 {
		t.Fatalf("the %q line carries trace_id=%s %d times, want exactly 1:\n%s", msg, webhookTraceIDHex, n, found)
	}
	return found
}

// TestWebhookRequestLinesCarryTraceID covers every request-path line of the
// webhook handler: the rejection WARN, the signed-refusal WARN, the branch
// skip DEBUG and the accepted and reload-failed INFO/ERROR lines.
func TestWebhookRequestLinesCarryTraceID(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*config.WebhookConfig)
		noSig      bool
		noEvent    bool
		ref        string
		reloader   gitops.ContentReloader
		wantStatus int
		wantMsg    string
	}{
		{
			name: "missing signature", noSig: true,
			wantStatus: http.StatusUnauthorized, wantMsg: "missing signature",
		},
		{
			name:       "missing event header",
			mutate:     func(c *config.WebhookConfig) { c.AllowedEvents = []string{"push"} },
			noEvent:    true,
			wantStatus: http.StatusForbidden, wantMsg: "missing event header with active event filter",
		},
		{
			name:       "branch skipped",
			mutate:     func(c *config.WebhookConfig) { c.BranchFilter = "main" },
			ref:        "refs/heads/dev",
			wantStatus: http.StatusAccepted, wantMsg: "ignoring push to non-matching branch",
		},
		{
			name:       "delivery accepted",
			wantStatus: http.StatusOK, wantMsg: "webhook delivery accepted",
		},
		{
			name:       "content reload failed",
			reloader:   gitops.ContentReloader(func() error { return errors.New("reload broke") }),
			wantStatus: http.StatusInternalServerError, wantMsg: "content reload failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.WebhookConfig{Path: "/hook", Secret: webhookTraceSecret}
			if tt.mutate != nil {
				tt.mutate(&cfg)
			}
			reloader := tt.reloader
			if reloader == nil {
				reloader = gitops.ContentReloader(func() error { return nil })
			}
			log, logText := webhookTraceLogger()
			w, err := gitops.NewWebhookStrategy(cfg, reloader, log, testResWL)
			if err != nil {
				t.Fatal(err)
			}

			ref := tt.ref
			if ref == "" {
				ref = "refs/heads/main"
			}
			payload := makePayload(ref)
			req := httptest.NewRequestWithContext(webhookSpanCtx(), http.MethodPost, "/hook", bytes.NewReader(payload))
			if !tt.noSig {
				req.Header.Set("X-Hub-Signature-256", signPayload([]byte(webhookTraceSecret), payload))
			}
			if !tt.noEvent {
				req.Header.Set("X-GitHub-Event", "push")
			}

			rec := httptest.NewRecorder()
			w.Handler().ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			wantWebhookTraceLine(t, logText, tt.wantMsg)
		})
	}
}

// TestWebhookStrategy_StartLineCarriesNoTracePair pins the other side of the
// rule: the startup line is not written for a request, so it carries no pair
// even when Start is called with a context that carries a span. Without a
// puller wired, Start logs and returns without starting a worker.
func TestWebhookStrategy_StartLineCarriesNoTracePair(t *testing.T) {
	log, logText := webhookTraceLogger()
	w, err := gitops.NewWebhookStrategy(
		config.WebhookConfig{Path: "/hook", Secret: webhookTraceSecret},
		gitops.ContentReloader(func() error { return nil }),
		log, testResWL,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Start(webhookSpanCtx()); err != nil {
		t.Fatal(err)
	}
	found := ""
	for _, line := range strings.Split(logText(), "\n") {
		if strings.Contains(line, `msg="webhook strategy active"`) {
			found = line
		}
	}
	if found == "" {
		t.Fatalf("no startup line in the log:\n%s", logText())
	}
	if strings.Contains(found, "trace_id") || strings.Contains(found, "span_id") {
		t.Fatalf("the startup line carries a trace pair:\n%s", found)
	}
}
