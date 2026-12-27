package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// TestLogValueRedactsRepoURL pins F09: a non-empty sync.repo is redacted, through
// both the JSON and the text handler, and an empty one stays empty.
func TestLogValueRedactsRepoURL(t *testing.T) {
	const marker = "logvalue-marker-value"
	for _, credentialed := range []string{
		"https://user:" + marker + "@host/org/content.git", //nolint:gosec // G101: fixture credential
		"https://" + marker + "@host/org/content.git",      //nolint:gosec // G101: fixture credential
		"http://user:" + marker + "@host/org/content.git",  //nolint:gosec // G101: fixture credential
		"ssh://git@host/org/content.git",
		"/srv/content",
	} {
		t.Run("json", func(t *testing.T) {
			cfg := Default()
			cfg.Sync.Repo = credentialed
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, nil))
			logger.Info("config", "cfg", cfg)

			var record map[string]any
			if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
				t.Fatalf("decode log line: %v", err)
			}
			inner, ok := record["cfg"].(map[string]any)
			if !ok {
				t.Fatalf("cfg attribute is not an object: %v", record["cfg"])
			}
			syncCfg, ok := inner["Sync"].(map[string]any)
			if !ok {
				t.Fatalf("Sync is not an object: %v", inner["Sync"])
			}
			if got := syncCfg["Repo"]; got != "[REDACTED]" {
				t.Errorf("Sync.Repo = %v, want [REDACTED]", got)
			}
			if strings.Contains(buf.String(), marker) {
				t.Errorf("log line leaks the credential: %s", buf.String())
			}
			if strings.Contains(buf.String(), "/srv/content") && credentialed == "/srv/content" {
				t.Errorf("log line leaks the repository path: %s", buf.String())
			}
		})

		t.Run("text", func(t *testing.T) {
			cfg := Default()
			cfg.Sync.Repo = credentialed
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, nil))
			logger.Info("config", "cfg", cfg)
			if !strings.Contains(buf.String(), "Repo:[REDACTED]") {
				t.Errorf("expected Repo:[REDACTED] in the text line: %s", buf.String())
			}
			if strings.Contains(buf.String(), marker) {
				t.Errorf("text line leaks the credential: %s", buf.String())
			}
		})
	}

	// An empty repository stays visibly empty.
	cfg := Default()
	cfg.Sync.Repo = ""
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "cfg", cfg)
	if !strings.Contains(buf.String(), `"Repo":""`) {
		t.Errorf("an empty Repo should stay empty, got: %s", buf.String())
	}
}

// A SyncConfig or WebhookConfig that is logged on its own is masked like the one
// inside a Config, and the logged value itself is not changed. #408
func TestSyncConfig_LogValueRedacts(t *testing.T) {
	const repo, secret = "repo-marker-value", "secret-marker-value"
	cfg := Default()
	cfg.Sync.Repo = "https://user:" + repo + "@host/org/content.git"
	cfg.Sync.Webhook.Secret = secret

	for name, value := range map[string]any{
		"SyncConfig": cfg.Sync, "*SyncConfig": &cfg.Sync,
		"WebhookConfig": cfg.Sync.Webhook, "Config": cfg,
	} {
		var buf bytes.Buffer
		slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "v", value)
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "v", value)
		out := buf.String()
		if strings.Contains(out, repo) || strings.Contains(out, secret) || !strings.Contains(out, "[REDACTED]") {
			t.Errorf("%s is not masked: %s", name, out)
		}
	}
	if !strings.Contains(cfg.Sync.Repo, repo) || cfg.Sync.Webhook.Secret != secret {
		t.Error("logging changed the configuration")
	}
}
