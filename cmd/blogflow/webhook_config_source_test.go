package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/khaines/blogflow/internal/config"
)

const (
	sourceSecretA = "config-source-secret-alpha-32-bytes-min" //nolint:gosec // G101: test fixture, not a credential
	sourceSecretB = "config-source-secret-bravo-32-bytes-min" //nolint:gosec // G101: test fixture, not a credential
)

func writeMode0400(t *testing.T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o400); err != nil { //nolint:gosec // 0400 is the point
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// rotateFile replaces dst the way Kubernetes rotates a mounted Secret: a new
// file is written and renamed over the old one (a 0400 file cannot be
// rewritten in place).
func rotateFile(t *testing.T, dst, content string) {
	t.Helper()

	tmp := writeMode0400(t, t.TempDir(), "rotated", content)
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatalf("rotating %s: %v", dst, err)
	}
}

func newTestLoader(t *testing.T) *config.Loader {
	t.Helper()

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(
			"sync:\n  strategy: webhook\n  webhook:\n    allowed_events: [push]\n    branch_filter: main\n",
		)},
	}
	loader := config.NewLoader(fsys)
	if _, err := loader.Load(); err != nil {
		t.Fatalf("loading config: %v", err)
	}
	return loader
}

// The secret is re-read from its file on every delivery, so rotating the file
// takes effect without a restart or a config reload. With a frozen secret,
// rotation would deadlock: the retired secret would have to sign the delivery
// that switches to the new one.
func TestNewWebhookSecretSource_RereadsSecretFile(t *testing.T) {
	secretPath := writeMode0400(t, t.TempDir(), "webhook-secret", sourceSecretA)
	t.Setenv(config.WebhookSecretFileEnvVar, secretPath)
	t.Setenv(config.WebhookSecretEnvVar, "")

	src := newWebhookSecretSource(slog.New(slog.DiscardHandler))

	secret, ok, err := src()
	if err != nil || !ok || secret != sourceSecretA {
		t.Fatalf("secret = %q, ok = %v, err = %v; want %q", secret, ok, err, sourceSecretA)
	}

	rotateFile(t, secretPath, sourceSecretB)

	secret, ok, err = src()
	if err != nil || !ok || secret != sourceSecretB {
		t.Fatalf("secret after rotation = %q, ok = %v, err = %v; want %q", secret, ok, err, sourceSecretB)
	}
}

// A missing secret file is reported so the handler can fail closed instead of
// trusting a secret that may have been rotated away.
func TestNewWebhookSecretSource_ReportsUnreadableFile(t *testing.T) {
	secretPath := writeMode0400(t, t.TempDir(), "webhook-secret", sourceSecretA)
	t.Setenv(config.WebhookSecretFileEnvVar, secretPath)
	t.Setenv(config.WebhookSecretEnvVar, "")

	src := newWebhookSecretSource(slog.New(slog.DiscardHandler))
	if _, ok, err := src(); err != nil || !ok {
		t.Fatalf("initial read: ok = %v, err = %v", ok, err)
	}

	if err := os.Remove(secretPath); err != nil {
		t.Fatalf("removing secret file: %v", err)
	}

	if _, _, err := src(); err == nil {
		t.Fatal("expected an error when the configured secret file is unreadable")
	}
}

// Reloadable settings come from the config loader, so a reload applies them
// without a restart.
func TestNewWebhookConfigSource_ReloadableSettings(t *testing.T) {
	t.Setenv(config.WebhookSecretFileEnvVar, writeMode0400(t, t.TempDir(), "webhook-secret", sourceSecretA))
	t.Setenv(config.WebhookSecretEnvVar, "")

	testLoader := newTestLoader(t)
	src := newWebhookConfigSource(testLoader)

	cfg := src()
	if len(cfg.AllowedIPs) != 0 {
		t.Fatalf("initial allowed_ips = %v, want none", cfg.AllowedIPs)
	}

	t.Setenv("BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS", "192.30.252.0/22,140.82.112.0/20")
	if _, err := testLoader.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	cfg = src()
	want := []string{"192.30.252.0/22", "140.82.112.0/20"}
	if !reflect.DeepEqual(cfg.AllowedIPs, want) {
		t.Fatalf("allowed_ips after reload = %v, want %v", cfg.AllowedIPs, want)
	}
	if cfg.BranchFilter != "main" {
		t.Errorf("branch_filter = %q, want main", cfg.BranchFilter)
	}
}
