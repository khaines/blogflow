package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

const fileSecret = "file-based-webhook-secret-32-bytes-min" //nolint:gosec // G101: test fixture, not a credential

// writeSecretFile writes a 0400 file holding secret and returns its path.
func writeSecretFile(t *testing.T, secret string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "webhook-secret")
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o400); err != nil { //nolint:gosec // 0400 is the point
		t.Fatalf("writing secret file: %v", err)
	}
	return path
}

func TestReadWebhookSecret_FromFile(t *testing.T) {
	path := writeSecretFile(t, fileSecret)
	t.Setenv(WebhookSecretFileEnvVar, path)
	t.Setenv(WebhookSecretEnvVar, "")

	got, ok, err := ReadWebhookSecret(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected the secret to be found")
	}
	if got != fileSecret {
		t.Errorf("secret = %q, want %q (file contents, whitespace trimmed)", got, fileSecret)
	}
}

func TestReadWebhookSecret_FileWinsOverEnvVar(t *testing.T) {
	path := writeSecretFile(t, fileSecret)
	t.Setenv(WebhookSecretFileEnvVar, path)
	t.Setenv(WebhookSecretEnvVar, "env-based-webhook-secret-32-bytes-min-")

	got, _, err := ReadWebhookSecret(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != fileSecret {
		t.Errorf("secret = %q, want the file value %q", got, fileSecret)
	}
}

func TestReadWebhookSecret_FromEnvVar(t *testing.T) {
	t.Setenv(WebhookSecretFileEnvVar, "")
	t.Setenv(WebhookSecretEnvVar, fileSecret)

	got, ok, err := ReadWebhookSecret(slog.New(slog.DiscardHandler))
	if err != nil || !ok {
		t.Fatalf("ok = %v, err = %v; want found without error", ok, err)
	}
	if got != fileSecret {
		t.Errorf("secret = %q, want %q", got, fileSecret)
	}
}

func TestReadWebhookSecret_Unset(t *testing.T) {
	t.Setenv(WebhookSecretFileEnvVar, "")
	t.Setenv(WebhookSecretEnvVar, "")

	if _, ok, err := ReadWebhookSecret(slog.New(slog.DiscardHandler)); ok || err != nil {
		t.Fatalf("ok = %v, err = %v; want not found without error", ok, err)
	}
}

func TestReadWebhookSecret_MissingFileIsAnError(t *testing.T) {
	t.Setenv(WebhookSecretFileEnvVar, filepath.Join(t.TempDir(), "does-not-exist"))
	t.Setenv(WebhookSecretEnvVar, "")

	if _, _, err := ReadWebhookSecret(slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected an error when the configured secret file is missing")
	}
}

// A secret mounted as a file satisfies startup validation exactly like the env
// var form, so webhook mode needs no environment-variable secret at all.
func TestLoader_WebhookSecretFromFileSatisfiesValidation(t *testing.T) {
	t.Setenv(WebhookSecretFileEnvVar, writeSecretFile(t, fileSecret))
	t.Setenv(WebhookSecretEnvVar, "")
	t.Setenv("BLOGFLOW_SYNC_STRATEGY", "webhook")

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("sync:\n  strategy: webhook\n  webhook:\n    allowed_events: [push]\n")},
	}
	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("load with a file-based secret: %v", err)
	}
	if cfg.Sync.Webhook.Secret != fileSecret {
		t.Errorf("secret = %q, want %q", cfg.Sync.Webhook.Secret, fileSecret)
	}
}

// Rotating the file and reloading the config picks up the new value, which is
// what the per-delivery re-read in the webhook path relies on.
func TestLoader_WebhookSecretFileRotationOnReload(t *testing.T) {
	path := writeSecretFile(t, fileSecret)
	t.Setenv(WebhookSecretFileEnvVar, path)
	t.Setenv(WebhookSecretEnvVar, "")
	t.Setenv("BLOGFLOW_SYNC_STRATEGY", "webhook")

	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("sync:\n  strategy: webhook\n  webhook:\n    allowed_events: [push]\n")},
	}
	loader := NewLoader(fsys)
	if _, err := loader.Load(); err != nil {
		t.Fatalf("initial load: %v", err)
	}

	const rotated = "rotated-webhook-secret-32-bytes-minimum"
	// Kubernetes rotates a mounted Secret by swapping the file, so simulate a
	// rename over the existing path (a 0400 file cannot be rewritten in place).
	newPath := filepath.Join(t.TempDir(), "rotated")
	if err := os.WriteFile(newPath, []byte(rotated), 0o400); err != nil { //nolint:gosec // 0400 is the point
		t.Fatalf("writing rotated secret: %v", err)
	}
	if err := os.Rename(newPath, path); err != nil {
		t.Fatalf("rotating secret file: %v", err)
	}

	cfg, err := loader.Reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if cfg.Sync.Webhook.Secret != rotated {
		t.Errorf("secret after rotation = %q, want %q", cfg.Sync.Webhook.Secret, rotated)
	}
}
