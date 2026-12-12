package gitops_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/gitops"
)

// captureLogs returns a logger writing to the returned buffer.
func captureLogs() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// Behind an ingress every caller appears to come from the proxy address, so an
// allowlist with no trusted-proxy boundary either blocks GitHub or admits
// everyone. Start must say so.
func TestWebhookStart_WarnsWhenAllowedIPsWithoutTrustedProxies(t *testing.T) {
	t.Parallel()

	logger, buf := captureLogs()
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:       "/hook",
		Secret:     secretBefore,
		AllowedIPs: []string{"192.30.252.0/22"},
	}, func() error { return nil }, logger, testResWL)
	if err != nil {
		t.Fatal(err)
	}

	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	if !strings.Contains(out, "trusted_proxy_cidrs is empty") {
		t.Fatalf("expected a trusted-proxy warning, got:\n%s", out)
	}
}

func TestWebhookStart_NoWarningWhenTrustedProxiesConfigured(t *testing.T) {
	t.Parallel()

	logger, buf := captureLogs()
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:       "/hook",
		Secret:     secretBefore,
		AllowedIPs: []string{"192.30.252.0/22"},
	}, func() error { return nil }, logger, testResWL)
	if err != nil {
		t.Fatal(err)
	}
	w.SetTrustedProxyCIDRs([]string{"10.0.0.0/8"})

	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	if out := buf.String(); strings.Contains(out, "trusted_proxy_cidrs is empty") {
		t.Fatalf("unexpected trusted-proxy warning when proxies are configured:\n%s", out)
	}
}

// With no allowlist there is nothing to mislead, so no warning.
func TestWebhookStart_NoWarningWithoutAllowedIPs(t *testing.T) {
	t.Parallel()

	logger, buf := captureLogs()
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error { return nil }, logger, testResWL)
	if err != nil {
		t.Fatal(err)
	}

	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	if out := buf.String(); strings.Contains(out, "trusted_proxy_cidrs is empty") {
		t.Fatalf("unexpected trusted-proxy warning without an allowlist:\n%s", out)
	}
}

// The startup log states whether settings are read live, so an operator can
// tell from the logs that a secret rotation does not need a restart.
func TestWebhookStart_LogsLiveConfigState(t *testing.T) {
	t.Parallel()

	logger, buf := captureLogs()
	w, err := gitops.NewWebhookStrategy(config.WebhookConfig{
		Path:   "/hook",
		Secret: secretBefore,
	}, func() error { return nil }, logger, testResWL)
	if err != nil {
		t.Fatal(err)
	}
	w.SetConfigSource(func() config.WebhookConfig {
		return config.WebhookConfig{Path: "/hook", Secret: secretBefore}
	})

	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	if !strings.Contains(out, "live_config=true") {
		t.Fatalf("expected live_config=true in the startup log, got:\n%s", out)
	}
	if !strings.Contains(out, "replay_protection=true") {
		t.Fatalf("expected replay_protection=true in the startup log, got:\n%s", out)
	}
}
