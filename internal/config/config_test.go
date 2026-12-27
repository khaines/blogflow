package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	blogflow "github.com/khaines/blogflow"

	"gopkg.in/yaml.v3"
)

// --- Defaults ---

func TestDefault(t *testing.T) {
	cfg := Default()
	if cfg == nil {
		t.Fatal("Default() returned nil")
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("expected default port 8080, got %d", cfg.Server.Port)
	}
	if cfg.Server.IdleTimeout != 120*time.Second {
		t.Errorf("expected default idle timeout 120s, got %v", cfg.Server.IdleTimeout)
	}
	if cfg.Site.Title != "My Blog" {
		t.Errorf("expected default title 'My Blog', got %q", cfg.Site.Title)
	}
	if cfg.Feed.Type != "atom" {
		t.Errorf("expected default feed type 'atom', got %q", cfg.Feed.Type)
	}
	if cfg.Sync.Strategy != "watch" {
		t.Errorf("expected default sync strategy 'watch', got %q", cfg.Sync.Strategy)
	}
	if cfg.Cache.Enabled != true {
		t.Error("expected cache enabled by default")
	}
	if cfg.Content.PostsPerPage != 10 {
		t.Errorf("expected default posts_per_page 10, got %d", cfg.Content.PostsPerPage)
	}
	if err := Validate(cfg); err != nil {
		t.Errorf("Default() config should be valid, got: %v", err)
	}
}

// --- Load: defaults only ---

func TestLoad_DefaultsOnly(t *testing.T) {
	// Empty FS — no site.yaml, falls back to defaults.
	fsys := fstest.MapFS{}
	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() with no site.yaml failed: %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("expected port 8080, got %d", cfg.Server.Port)
	}
	if cfg.Site.Title != "My Blog" {
		t.Errorf("expected title 'My Blog', got %q", cfg.Site.Title)
	}
}

// --- Load: YAML override ---

func TestLoad_YAMLOverride(t *testing.T) {
	yamlContent := `
server:
  port: 9090
site:
  title: "Custom Blog"
`
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(yamlContent)},
	}
	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Server.Port != 9090 {
		t.Errorf("expected port 9090 from YAML, got %d", cfg.Server.Port)
	}
	if cfg.Site.Title != "Custom Blog" {
		t.Errorf("expected title 'Custom Blog', got %q", cfg.Site.Title)
	}
	// Fields not in YAML should retain defaults.
	if cfg.Feed.Type != "atom" {
		t.Errorf("expected feed type 'atom' (default), got %q", cfg.Feed.Type)
	}
}

// --- Load: env override ---

func TestLoad_EnvOverride(t *testing.T) {
	fsys := fstest.MapFS{}
	t.Setenv("BLOGFLOW_SITE_TITLE", "Env Title")
	t.Setenv("BLOGFLOW_SERVER_PORT", "3000")

	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Site.Title != "Env Title" {
		t.Errorf("expected title 'Env Title', got %q", cfg.Site.Title)
	}
	if cfg.Server.Port != 3000 {
		t.Errorf("expected port 3000, got %d", cfg.Server.Port)
	}
}

// --- Load: env precedence > yaml > defaults ---

func TestLoad_EnvPrecedence(t *testing.T) {
	yamlContent := `
server:
  port: 9090
site:
  title: "YAML Title"
`
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(yamlContent)},
	}
	t.Setenv("BLOGFLOW_SERVER_PORT", "4000")

	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	// Env overrides YAML.
	if cfg.Server.Port != 4000 {
		t.Errorf("expected port 4000 (env), got %d", cfg.Server.Port)
	}
	// YAML overrides defaults.
	if cfg.Site.Title != "YAML Title" {
		t.Errorf("expected title 'YAML Title' (yaml), got %q", cfg.Site.Title)
	}
	// Defaults apply when neither env nor YAML set a field.
	if cfg.Feed.Type != "atom" {
		t.Errorf("expected feed type 'atom' (default), got %q", cfg.Feed.Type)
	}
}

// --- Load: strict unmarshal rejects unknown fields ---

func TestLoad_StrictUnmarshal(t *testing.T) {
	yamlContent := `
servr:
  port: 8080
`
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(yamlContent)},
	}
	loader := NewLoader(fsys)
	_, err := loader.Load()
	if err == nil {
		t.Fatal("expected error for unknown YAML field, got nil")
	}
	if !strings.Contains(err.Error(), "line 2: unknown key at the top level") {
		t.Errorf("expected error to name line 2 as an unknown key, got: %v", err)
	}
}

// --- Load: secret in YAML rejected ---

func TestLoad_SecretInYAML(t *testing.T) { //nolint:gosec // test data intentionally contains secret patterns
	tests := []struct {
		name    string
		content string
		pattern string
	}{
		{ //nolint:gosec // G101: test data intentionally contains secret patterns
			name:    "GitHub token",
			content: "site:\n  title: \"ghp_AAAAAAAABBBBBBBBCCCCCCCCDDDDDDDDEEEE\"",
			pattern: "ghp_",
		},
		{ //nolint:gosec // G101: test data intentionally contains secret patterns
			name:    "Private key",
			content: "site:\n  title: \"-----BEGIN RSA PRIVATE KEY-----\"",
			pattern: "private key",
		},
		{
			name:    "Env var placeholder",
			content: "sync:\n  webhook:\n    path: \"${BLOGFLOW_WEBHOOK_SECRET}\"",
			pattern: "env var placeholder",
		},
		{ //nolint:gosec // G101: test data intentionally contains secret patterns
			name:    "AWS key",
			content: "site:\n  title: \"AKIAIOSFODNN7EXAMPLE\"",
			pattern: "AWS",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"site.yaml": &fstest.MapFile{Data: []byte(tt.content)},
			}
			loader := NewLoader(fsys)
			_, err := loader.Load()
			if err == nil {
				t.Fatal("expected error for secret in YAML, got nil")
			}
			if !isSecretError(err) {
				t.Errorf("expected SecretInYAMLError, got: %T: %v", err, err)
			}
		})
	}
}

func isSecretError(err error) bool {
	var secretErr *SecretInYAMLError
	return errors.As(err, &secretErr)
}

// --- Load: YAML anchors/aliases rejected ---

func TestLoad_AnchorAlias(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr bool
	}{
		{
			name:    "bare anchor",
			content: "defaults: &defaults\n  port: 8080\nserver:\n  <<: *defaults",
			wantErr: true,
		},
		{
			name:    "bare alias",
			content: "server:\n  port: *ref",
			wantErr: true,
		},
		{
			name:    "quoted glob not rejected",
			content: "sync:\n  webhook:\n    branch_filter: \"feature/*\"",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"site.yaml": &fstest.MapFile{Data: []byte(tt.content)},
			}
			loader := NewLoader(fsys)
			_, err := loader.Load()
			if tt.wantErr && err == nil {
				t.Fatal("expected error for anchor/alias, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if tt.wantErr && err != nil && !strings.Contains(err.Error(), "anchor") && !strings.Contains(err.Error(), "alias") {
				t.Errorf("expected error to mention anchor/alias, got: %v", err)
			}
		})
	}
}

// --- Load: file size limit ---

func TestLoad_FileSizeLimit(t *testing.T) {
	bigData := make([]byte, 2*1024*1024) // 2 MB
	for i := range bigData {
		bigData[i] = ' '
	}
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: bigData},
	}
	loader := NewLoader(fsys)
	_, err := loader.Load()
	if err == nil {
		t.Fatal("expected error for oversized config, got nil")
	}
	if !strings.Contains(err.Error(), "1 MB") {
		t.Errorf("expected error to mention '1 MB', got: %v", err)
	}
}

// --- Validate: invalid port ---

func TestValidate_InvalidPort(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{"zero", 0},
		{"negative", -1},
		{"too high", 99999},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Server.Port = tt.port
			err := Validate(cfg)
			if err == nil {
				t.Fatal("expected validation error for invalid port")
			}
			cfgErr, ok := err.(*ConfigError)
			if !ok {
				t.Fatalf("expected *ConfigError, got %T", err)
			}
			found := false
			for _, fe := range cfgErr.Errors {
				if fe.Field == "server.port" {
					found = true
					break
				}
			}
			if !found {
				t.Error("expected server.port field error")
			}
		})
	}
}

// --- Validate: path traversal ---

func TestValidate_PathTraversal(t *testing.T) {
	cfg := Default()
	cfg.Content.PostsDir = "../evil"
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for path traversal")
	}
	if !strings.Contains(err.Error(), "config validation failed") {
		t.Errorf("unexpected error: %v", err)
	}
}

// --- H1: ConfigError.Error() includes field details ---

func TestConfigError_ErrorIncludesFields(t *testing.T) {
	cfg := Default()
	cfg.Server.Port = 0
	cfg.Sync.Strategy = "invalid"
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "server.port") {
		t.Errorf("expected error to mention server.port, got: %s", msg)
	}
	if !strings.Contains(msg, "sync.strategy") {
		t.Errorf("expected error to mention sync.strategy, got: %s", msg)
	}
}

// --- Validate: invalid strategy ---

func TestValidate_InvalidStrategy(t *testing.T) {
	cfg := Default()
	cfg.Sync.Strategy = "magic"
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for invalid strategy")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "sync.strategy" {
			found = true
			if !strings.Contains(fe.Message, "watch") {
				t.Errorf("expected message to list valid strategies, got: %q", fe.Message)
			}
		}
	}
	if !found {
		t.Error("expected sync.strategy field error")
	}
}

// --- Validate: webhook secret too short ---

func TestValidate_WebhookSecretTooShort(t *testing.T) {
	cfg := Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Secret = "short"
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for short webhook secret")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "sync.webhook.secret" {
			found = true
			if fe.Value != "[REDACTED]" {
				t.Errorf("expected Value to be [REDACTED], got: %v", fe.Value)
			}
		}
	}
	if !found {
		t.Error("expected sync.webhook.secret field error")
	}
}

// --- Get: never nil ---

func TestGet_NeverNil(t *testing.T) {
	fsys := fstest.MapFS{}
	loader := NewLoader(fsys)
	// Get() before Load() should return non-nil (defaults).
	cfg := loader.Get()
	if cfg == nil {
		t.Fatal("Get() returned nil before Load()")
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("expected default port, got %d", cfg.Server.Port)
	}
}

// --- Get: concurrent safety ---

func TestGet_Concurrent(t *testing.T) {
	fsys := fstest.MapFS{}
	loader := NewLoader(fsys)
	_, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg := loader.Get()
			if cfg == nil {
				t.Error("Get() returned nil during concurrent access")
			}
		}()
	}
	wg.Wait()
}

// --- Validate: absolute content paths rejected ---

func TestValidate_AbsolutePath(t *testing.T) {
	cfg := Default()
	cfg.Content.PostsDir = "/etc/evil"
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for absolute path")
	}
}

// --- Validate: webhook strategy with valid long secret passes ---

func TestValidate_WebhookValidSecret(t *testing.T) {
	cfg := Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
	err := Validate(cfg)
	if err != nil {
		t.Fatalf("expected no error for valid webhook config, got: %v", err)
	}
}

// --- Load: bool env var override ---

func TestLoad_BoolEnvOverride(t *testing.T) {
	fsys := fstest.MapFS{}
	t.Setenv("BLOGFLOW_CACHE_ENABLED", "false")

	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Cache.Enabled != false {
		t.Error("expected cache disabled via env var")
	}
}

// --- Load: duration parsing from YAML ---

func TestLoad_DurationParsing(t *testing.T) {
	yamlContent := `
server:
  port: 8080
  read_timeout: "15s"
  write_timeout: "30s"
  idle_timeout: "60s"
`
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(yamlContent)},
	}
	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Server.ReadTimeout != 15*time.Second {
		t.Errorf("expected read timeout 15s, got %v", cfg.Server.ReadTimeout)
	}
	if cfg.Server.WriteTimeout != 30*time.Second {
		t.Errorf("expected write timeout 30s, got %v", cfg.Server.WriteTimeout)
	}
	if cfg.Server.IdleTimeout != 60*time.Second {
		t.Errorf("expected idle timeout 60s, got %v", cfg.Server.IdleTimeout)
	}
}

// --- Validate: invalid feed type ---

func TestValidate_InvalidFeedType(t *testing.T) {
	cfg := Default()
	cfg.Feed.Type = "json"
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for invalid feed type")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "feed.type" {
			found = true
		}
	}
	if !found {
		t.Error("expected feed.type field error")
	}
}

// --- Load: empty config file uses defaults ---

func TestLoad_EmptyConfigFile(t *testing.T) {
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("")},
	}
	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() with empty file failed: %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("expected default port 8080, got %d", cfg.Server.Port)
	}
}

// --- Load: partial site.yaml retains defaults for missing fields ---

func TestLoad_PartialYAML(t *testing.T) {
	yamlContent := `
site:
  title: "Partial Blog"
`
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(yamlContent)},
	}
	loader := NewLoader(fsys)
	cfg, err := loader.Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Site.Title != "Partial Blog" {
		t.Errorf("expected title 'Partial Blog', got %q", cfg.Site.Title)
	}
	// Other fields should be defaults.
	if cfg.Server.Port != 8080 {
		t.Errorf("expected default port 8080, got %d", cfg.Server.Port)
	}
	if cfg.Cache.TTL != 1*time.Hour {
		t.Errorf("expected default cache TTL 1h, got %v", cfg.Cache.TTL)
	}
}

// --- CRITICAL: env override parse error is propagated ---

func TestLoad_EnvOverrideError(t *testing.T) {
	fsys := fstest.MapFS{}
	t.Setenv("BLOGFLOW_SERVER_PORT", "notanumber")

	loader := NewLoader(fsys)
	_, err := loader.Load()
	if err == nil {
		t.Fatal("expected error for invalid BLOGFLOW_SERVER_PORT, got nil")
	}
	if !strings.Contains(err.Error(), "environment overrides") {
		t.Errorf("expected error about environment overrides, got: %v", err)
	}
}

// --- H2: zero timeouts rejected ---

func TestValidate_ZeroTimeouts(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Config)
		field string
	}{
		{"zero read timeout", func(c *Config) { c.Server.ReadTimeout = 0 }, "server.read_timeout"},
		{"zero write timeout", func(c *Config) { c.Server.WriteTimeout = 0 }, "server.write_timeout"},
		{"zero idle timeout", func(c *Config) { c.Server.IdleTimeout = 0 }, "server.idle_timeout"},
		{"negative read timeout", func(c *Config) { c.Server.ReadTimeout = -1 * time.Second }, "server.read_timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			tt.setup(cfg)
			err := Validate(cfg)
			if err == nil {
				t.Fatal("expected validation error")
			}
			cfgErr, ok := err.(*ConfigError)
			if !ok {
				t.Fatalf("expected *ConfigError, got %T", err)
			}
			found := false
			for _, fe := range cfgErr.Errors {
				if fe.Field == tt.field {
					found = true
				}
			}
			if !found {
				t.Errorf("expected %s field error", tt.field)
			}
		})
	}
}

// --- #326: server timeouts below the 1s minimum are rejected ---

// Every rejected value and its complete message, written out as a literal: no
// assertion here is derived from MinServerTimeout or from the strings the
// validator itself uses, so a change to either shows up as a failure rather
// than moving the oracle with the code.
func TestValidate_ServerTimeoutMessages(t *testing.T) {
	tests := []struct {
		name  string
		field string
		value time.Duration
		want  string // empty means "accepted"
	}{
		// read_timeout
		{"read/zero", "server.read_timeout", 0, "must be at least 1s (got 0s) \u2014 zero or negative means no limit, so a slow client could hold a connection open indefinitely"},
		{"read/negative", "server.read_timeout", -1 * time.Second, "must be at least 1s (got -1s) \u2014 zero or negative means no limit, so a slow client could hold a connection open indefinitely"},
		{"read/1ns", "server.read_timeout", 1 * time.Nanosecond, "must be at least 1s (got 1ns)"},
		{"read/200ms", "server.read_timeout", 200 * time.Millisecond, "must be at least 1s (got 200ms)"},
		{"read/999ms", "server.read_timeout", 999 * time.Millisecond, "must be at least 1s (got 999ms)"},
		{"read/999999999ns", "server.read_timeout", 999999999 * time.Nanosecond, "must be at least 1s (got 999.999999ms)"},
		{"read/1s", "server.read_timeout", 1 * time.Second, ""},
		{"read/default", "server.read_timeout", 5 * time.Second, ""},
		// write_timeout
		{"write/zero", "server.write_timeout", 0, "must be at least 1s (got 0s) \u2014 zero or negative means no limit, so a slow client could hold a connection open indefinitely"},
		{"write/negative", "server.write_timeout", -1 * time.Second, "must be at least 1s (got -1s) \u2014 zero or negative means no limit, so a slow client could hold a connection open indefinitely"},
		{"write/1ns", "server.write_timeout", 1 * time.Nanosecond, "must be at least 1s (got 1ns)"},
		{"write/200ms", "server.write_timeout", 200 * time.Millisecond, "must be at least 1s (got 200ms)"},
		{"write/999ms", "server.write_timeout", 999 * time.Millisecond, "must be at least 1s (got 999ms)"},
		{"write/999999999ns", "server.write_timeout", 999999999 * time.Nanosecond, "must be at least 1s (got 999.999999ms)"},
		{"write/1s", "server.write_timeout", 1 * time.Second, ""},
		{"write/default", "server.write_timeout", 10 * time.Second, ""},
		// idle_timeout
		{"idle/zero", "server.idle_timeout", 0, "must be at least 1s (got 0s) \u2014 0 does not turn the limit off, it reuses server.read_timeout"},
		{"idle/negative", "server.idle_timeout", -1 * time.Second, "must be at least 1s (got -1s) \u2014 a negative value means no limit, so a client could hold an idle connection open indefinitely"},
		{"idle/1ns", "server.idle_timeout", 1 * time.Nanosecond, "must be at least 1s (got 1ns)"},
		{"idle/200ms", "server.idle_timeout", 200 * time.Millisecond, "must be at least 1s (got 200ms)"},
		{"idle/999ms", "server.idle_timeout", 999 * time.Millisecond, "must be at least 1s (got 999ms)"},
		{"idle/999999999ns", "server.idle_timeout", 999999999 * time.Nanosecond, "must be at least 1s (got 999.999999ms)"},
		{"idle/1s", "server.idle_timeout", 1 * time.Second, ""},
		{"idle/default", "server.idle_timeout", 120 * time.Second, ""},
	}
	setters := map[string]func(*Config, time.Duration){
		"server.read_timeout":  func(c *Config, d time.Duration) { c.Server.ReadTimeout = d },
		"server.write_timeout": func(c *Config, d time.Duration) { c.Server.WriteTimeout = d },
		"server.idle_timeout":  func(c *Config, d time.Duration) { c.Server.IdleTimeout = d },
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			setters[tt.field](cfg, tt.value)
			err := Validate(cfg)

			if tt.want == "" {
				if err != nil {
					t.Fatalf("expected %s = %s to be accepted, got: %v", tt.field, tt.value, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected %s = %s to be rejected", tt.field, tt.value)
			}
			cfgErr, ok := err.(*ConfigError)
			if !ok {
				t.Fatalf("expected *ConfigError, got %T", err)
			}
			var found *FieldError
			for i := range cfgErr.Errors {
				if cfgErr.Errors[i].Field == tt.field {
					found = &cfgErr.Errors[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("expected %s field error, got: %v", tt.field, err)
			}
			if found.Message != tt.want {
				t.Errorf("%s message = %q, want %q", tt.field, found.Message, tt.want)
			}
			// The wrapped error names the field too: that is what an operator
			// greps for in the log of the pod that did not start.
			if !strings.Contains(err.Error(), tt.field+": "+tt.want) {
				t.Errorf("wrapped error does not carry %q: %v", tt.field+": "+tt.want, err)
			}
		})
	}
}

func TestValidate_ServerTimeoutAtOrAboveMinimum(t *testing.T) {
	// Literal durations: the floor is checked against 1s itself, not against the
	// constant the validator uses, so raising the constant fails this test.
	for _, d := range []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 120 * time.Second} {
		t.Run(d.String(), func(t *testing.T) {
			cfg := Default()
			cfg.Server.ReadTimeout = d
			cfg.Server.WriteTimeout = d
			cfg.Server.IdleTimeout = d
			if err := Validate(cfg); err != nil {
				t.Fatalf("expected %s to be accepted, got: %v", d, err)
			}
		})
	}
}

// The shipped defaults file is what a reader of defaults/config/defaults.yaml
// believes the server will run with. The loader does not read it (defaults come
// from the Default() literal), so nothing else would notice the two disagreeing:
// this test decodes the real embedded file and compares the three timeouts with
// literal values, then checks that decoding the file over Default() still
// validates.
func TestValidate_EmbeddedDefaultsYAMLServerTimeouts(t *testing.T) {
	data, err := fs.ReadFile(blogflow.Defaults, "config/defaults.yaml")
	if err != nil {
		t.Fatalf("reading embedded config/defaults.yaml: %v", err)
	}

	var fromYAML Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fromYAML); err != nil {
		t.Fatalf("decoding embedded config/defaults.yaml: %v", err)
	}

	for _, tt := range []struct {
		name string
		got  time.Duration
		want time.Duration
	}{
		{"read_timeout", fromYAML.Server.ReadTimeout, 5 * time.Second},
		{"write_timeout", fromYAML.Server.WriteTimeout, 10 * time.Second},
		{"idle_timeout", fromYAML.Server.IdleTimeout, 120 * time.Second},
	} {
		if tt.got != tt.want {
			t.Errorf("config/defaults.yaml %s = %s, want %s", tt.name, tt.got, tt.want)
		}
	}

	over := Default()
	dec = yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(over); err != nil {
		t.Fatalf("decoding embedded config/defaults.yaml over Default(): %v", err)
	}
	if err := Validate(over); err != nil {
		t.Fatalf("defaults decoded over Default() must validate, got: %v", err)
	}
	if over.Server.ReadTimeout != 5*time.Second || over.Server.WriteTimeout != 10*time.Second || over.Server.IdleTimeout != 120*time.Second {
		t.Errorf("after decoding defaults: read=%s write=%s idle=%s, want 5s/10s/120s",
			over.Server.ReadTimeout, over.Server.WriteTimeout, over.Server.IdleTimeout)
	}
}

// The shipped defaults file must not advertise a metrics exposure the binary does
// not have. The loader does not read it (defaults come from the Default() literal),
// so nothing else would notice the two disagreeing: this decodes the real embedded
// file, as a reader of defaults/config/defaults.yaml would, and requires /metrics
// to be off and the ops port to be unset. TestValidate_EmbeddedDefaultsYAMLServerTimeouts
// does the same for the three timeouts. #310
func TestEmbeddedDefaultsYAML_MetricsNotServed(t *testing.T) {
	data, err := fs.ReadFile(blogflow.Defaults, "config/defaults.yaml")
	if err != nil {
		t.Fatalf("reading embedded config/defaults.yaml: %v", err)
	}

	var fromYAML Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fromYAML); err != nil {
		t.Fatalf("decoding embedded config/defaults.yaml: %v", err)
	}

	if fromYAML.Server.MetricsPublic {
		t.Error("config/defaults.yaml sets metrics_public; the file advertises /metrics on the public port, which the binary does not serve by default")
	}
	if got := fromYAML.Server.EffectiveOpsPort(); got != 0 {
		t.Errorf("config/defaults.yaml EffectiveOpsPort() = %d, want 0 (no ops port by default)", got)
	}

	// And the value the binary actually runs with agrees.
	if Default().Server.MetricsPublic {
		t.Error("config.Default().Server.MetricsPublic is true, want false: /metrics must be off by default")
	}
}

// --- M1: field validation bounds ---

func TestValidate_FieldBounds(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Config)
		field string
	}{
		{"posts_per_page too low", func(c *Config) { c.Content.PostsPerPage = 0 }, "content.posts_per_page"},
		{"posts_per_page too high", func(c *Config) { c.Content.PostsPerPage = 101 }, "content.posts_per_page"},
		{"summary_length too low", func(c *Config) { c.Content.SummaryLength = 49 }, "content.summary_length"},
		{"summary_length too high", func(c *Config) { c.Content.SummaryLength = 1001 }, "content.summary_length"},
		{"cache max_entries negative", func(c *Config) { c.Cache.MaxEntries = -1 }, "cache.max_entries"},
		{"cache max_entries too high", func(c *Config) { c.Cache.MaxEntries = 100001 }, "cache.max_entries"},
		{"feed items too low", func(c *Config) { c.Feed.Items = 0 }, "feed.items"},
		{"feed items too high", func(c *Config) { c.Feed.Items = 101 }, "feed.items"},
		{"hsts_max_age negative", func(c *Config) { c.Server.HSTSMaxAge = -1 }, "server.hsts_max_age"},
		{"hsts_max_age too high", func(c *Config) { c.Server.HSTSMaxAge = 63072001 }, "server.hsts_max_age"},
		{
			"webhook path no leading slash",
			func(c *Config) {
				c.Sync.Strategy = "webhook"
				c.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
				c.Sync.Webhook.Path = "api/webhook"
			},
			"sync.webhook.path",
		},
		{
			"webhook rate_limit too low",
			func(c *Config) {
				c.Sync.Strategy = "webhook"
				c.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
				c.Sync.Webhook.RateLimit = 0
			},
			"sync.webhook.rate_limit",
		},
		{
			"webhook rate_limit too high",
			func(c *Config) {
				c.Sync.Strategy = "webhook"
				c.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
				c.Sync.Webhook.RateLimit = 101
			},
			"sync.webhook.rate_limit",
		},
		{
			"webhook max_body_size negative",
			func(c *Config) {
				c.Sync.Strategy = "webhook"
				c.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
				c.Sync.Webhook.MaxBodySize = -1
			},
			"sync.webhook.max_body_size",
		},
		{
			"webhook max_body_size too large",
			func(c *Config) {
				c.Sync.Strategy = "webhook"
				c.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
				c.Sync.Webhook.MaxBodySize = 11 << 20 // 11 MB, over 10 MB cap
			},
			"sync.webhook.max_body_size",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			tt.setup(cfg)
			err := Validate(cfg)
			if err == nil {
				t.Fatalf("expected validation error for %s", tt.field)
			}
			cfgErr, ok := err.(*ConfigError)
			if !ok {
				t.Fatalf("expected *ConfigError, got %T", err)
			}
			found := false
			for _, fe := range cfgErr.Errors {
				if fe.Field == tt.field {
					found = true
				}
			}
			if !found {
				t.Errorf("expected %s field error, got: %v", tt.field, cfgErr.Errors)
			}
		})
	}
}

// --- H7: expanded secret patterns ---

func TestLoad_SecretPatterns_ConnectionStrings(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"postgres URI", "site:\n  base_url: \"postgres://user:pass@host/db\""},
		{"mysql URI", "site:\n  base_url: \"mysql://user:pass@host/db\""},
		{"redis URI", "site:\n  base_url: \"redis://user:pass@host/db\""},
		{"dsn URI", "site:\n  base_url: \"dsn://user:pass@host/db\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"site.yaml": &fstest.MapFile{Data: []byte(tt.content)},
			}
			loader := NewLoader(fsys)
			_, err := loader.Load()
			if err == nil {
				t.Fatal("expected error for connection string in YAML, got nil")
			}
			if !isSecretError(err) {
				t.Errorf("expected SecretInYAMLError, got: %T: %v", err, err)
			}
		})
	}
}

func TestLoad_SecretPatterns_SensitiveKeys(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"password key", "password: mysecretpassword"},
		{"secret key", "secret: mysecretvalue"},
		{"token key", "token: mytoken123"},
		{"credential key", "credential: mycred"},
		{"apikey key", "apikey: myapikey"},
		{"api_key key", "api_key: myapikey"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"site.yaml": &fstest.MapFile{Data: []byte(tt.content)},
			}
			loader := NewLoader(fsys)
			_, err := loader.Load()
			if err == nil {
				t.Fatal("expected error for sensitive key in YAML, got nil")
			}
			if !isSecretError(err) {
				t.Errorf("expected SecretInYAMLError, got: %T: %v", err, err)
			}
		})
	}
}

// --- M2: slog.LogValuer redacts secret ---

func TestConfig_LogValue(t *testing.T) {
	cfg := Default()
	cfg.Sync.Webhook.Secret = "super-secret-value"
	val := cfg.LogValue()
	s := val.String()
	if strings.Contains(s, "super-secret-value") {
		t.Error("LogValue() should redact webhook secret")
	}
}

// --- H-NEW-2: Cache.TTL bounds ---

func TestValidate_CacheTTL(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*Config)
		wantErr bool
	}{
		{"zero TTL", func(c *Config) { c.Cache.Enabled = true; c.Cache.TTL = 0 }, true},
		{"negative TTL", func(c *Config) { c.Cache.Enabled = true; c.Cache.TTL = -1 * time.Second }, true},
		{"over 24h", func(c *Config) { c.Cache.Enabled = true; c.Cache.TTL = 25 * time.Hour }, true},
		{"exactly 24h", func(c *Config) { c.Cache.Enabled = true; c.Cache.TTL = 24 * time.Hour }, false},
		{"valid 1h", func(c *Config) { c.Cache.Enabled = true; c.Cache.TTL = 1 * time.Hour }, false},
		{"disabled cache skips check", func(c *Config) { c.Cache.Enabled = false; c.Cache.TTL = 0 }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			tt.setup(cfg)
			err := Validate(cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error")
				}
				cfgErr, ok := err.(*ConfigError)
				if !ok {
					t.Fatalf("expected *ConfigError, got %T", err)
				}
				found := false
				for _, fe := range cfgErr.Errors {
					if fe.Field == "cache.ttl" {
						found = true
					}
				}
				if !found {
					t.Errorf("expected cache.ttl field error, got: %v", cfgErr.Errors)
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
			}
		})
	}
}

// --- M-NEW-1: AllowedEvents validated against known set ---

func TestValidate_AllowedEventsUnknown(t *testing.T) {
	cfg := Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
	cfg.Sync.Webhook.AllowedEvents = []string{"push", "unknown_event"}
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for unknown event")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "sync.webhook.allowed_events" && fe.Value == "unknown_event" {
			found = true
		}
	}
	if !found {
		t.Error("expected sync.webhook.allowed_events field error for unknown_event")
	}
}

func TestValidate_AllowedEventsAllValid(t *testing.T) {
	cfg := Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
	cfg.Sync.Webhook.AllowedEvents = []string{"push", "ping", "pull_request", "release", "workflow_dispatch"}
	if err := Validate(cfg); err != nil {
		t.Fatalf("expected no error for all valid events, got: %v", err)
	}
}

// --- M-NEW-2: BaseURL validated ---

func TestValidate_BaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		wantErr bool
	}{
		{"valid http", "http://example.com", false},
		{"valid https", "https://example.com", false},
		{"valid with port", "http://localhost:8080", false},
		{"missing scheme", "example.com", true},
		{"ftp scheme", "ftp://example.com", true},
		{"empty host", "http://", true},
		{"empty string", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Site.BaseURL = tt.baseURL
			err := Validate(cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error")
				}
				cfgErr, ok := err.(*ConfigError)
				if !ok {
					t.Fatalf("expected *ConfigError, got %T", err)
				}
				found := false
				for _, fe := range cfgErr.Errors {
					if fe.Field == "site.base_url" {
						found = true
					}
				}
				if !found {
					t.Errorf("expected site.base_url field error, got: %v", cfgErr.Errors)
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
			}
		})
	}
}

// --- M-NEW-3: Feed validation conditional on Enabled ---

func TestValidate_FeedDisabledSkipsValidation(t *testing.T) {
	cfg := Default()
	cfg.Feed.Enabled = false
	cfg.Feed.Type = "invalid"
	cfg.Feed.Items = 0
	if err := Validate(cfg); err != nil {
		t.Fatalf("expected no error when feed is disabled, got: %v", err)
	}
}

// --- M-NEW-4: DateFormat non-empty ---

func TestValidate_DateFormatEmpty(t *testing.T) {
	cfg := Default()
	cfg.Content.DateFormat = ""
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for empty date_format")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "content.date_format" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected content.date_format field error, got: %v", cfgErr.Errors)
	}
}

// --- L-NEW-2: isSecretError uses errors.As ---

func TestIsSecretError_WrappedError(t *testing.T) {
	base := &SecretInYAMLError{Field: "test", Pattern: "test"}
	wrapped := fmt.Errorf("wrapped: %w", base)
	if !isSecretError(wrapped) {
		t.Error("isSecretError should find SecretInYAMLError via errors.As on wrapped errors")
	}
}

// --- Validate: metrics_port ---

func TestValidate_MetricsPort_Zero_Valid(t *testing.T) {
	cfg := Default()
	cfg.Server.MetricsPort = 0
	if err := Validate(cfg); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

func TestValidate_MetricsPort_Valid(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{"typical", 9090},
		{"min valid", 1},
		{"max valid", 65535},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Server.MetricsPort = tt.port
			if err := Validate(cfg); err != nil {
				t.Fatalf("unexpected validation error for port %d: %v", tt.port, err)
			}
		})
	}
}

func TestValidate_MetricsPort_SameAsPort(t *testing.T) {
	cfg := Default()
	cfg.Server.MetricsPort = cfg.Server.Port

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error when metrics_port == port")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "server.metrics_port" && strings.Contains(fe.Message, "different") {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected server.metrics_port field error about being different from port")
	}
}

func TestValidate_MetricsPort_OutOfRange(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{"negative", -1},
		{"boundary too high", 65536},
		{"too high", 99999},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Server.MetricsPort = tt.port
			err := Validate(cfg)
			if err == nil {
				t.Fatal("expected validation error for invalid metrics_port")
			}
			cfgErr, ok := err.(*ConfigError)
			if !ok {
				t.Fatalf("expected *ConfigError, got %T", err)
			}
			found := false
			for _, fe := range cfgErr.Errors {
				if fe.Field == "server.metrics_port" {
					found = true
					break
				}
			}
			if !found {
				t.Error("expected server.metrics_port field error")
			}
		})
	}
}

func TestValidate_PrivateHealth_RequiresMetricsPort(t *testing.T) {
	cfg := Default()
	cfg.Server.PrivateHealth = true
	cfg.Server.MetricsPort = 0

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error when private_health is set without metrics_port")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "server.private_health" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected server.private_health field error requiring metrics_port")
	}
}

func TestValidate_PrivateHealth_Valid(t *testing.T) {
	cfg := Default()
	cfg.Server.PrivateHealth = true
	cfg.Server.MetricsPort = 8081

	if err := Validate(cfg); err != nil {
		t.Errorf("unexpected validation error for private_health with metrics_port: %v", err)
	}
}

func TestEffectiveOpsPort(t *testing.T) {
	tests := []struct {
		name    string
		ops     int
		metrics int
		want    int
	}{
		{"neither set", 0, 0, 0},
		{"ops only", 8081, 0, 8081},
		{"metrics alias only", 0, 9090, 9090},
		{"ops takes precedence over metrics alias", 8081, 9090, 8081},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := ServerConfig{OpsPort: tt.ops, MetricsPort: tt.metrics}
			if got := s.EffectiveOpsPort(); got != tt.want {
				t.Errorf("EffectiveOpsPort() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestValidate_OpsPort_Valid(t *testing.T) {
	cfg := Default()
	cfg.Server.OpsPort = 8081
	if err := Validate(cfg); err != nil {
		t.Errorf("unexpected validation error for valid ops_port: %v", err)
	}
}

func TestValidate_OpsPort_OutOfRange(t *testing.T) {
	cfg := Default()
	cfg.Server.OpsPort = 70000
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for out-of-range ops_port")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "server.ops_port" {
			found = true
		}
	}
	if !found {
		t.Error("expected server.ops_port field error")
	}
}

func TestValidate_OpsPort_SameAsPort(t *testing.T) {
	cfg := Default()
	cfg.Server.OpsPort = cfg.Server.Port
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error when ops_port == port")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "server.ops_port" && strings.Contains(fe.Message, "different") {
			found = true
		}
	}
	if !found {
		t.Error("expected server.ops_port field error about being different from port")
	}
}

func TestValidate_OpsPort_ConflictsWithMetricsAlias(t *testing.T) {
	cfg := Default()
	cfg.Server.OpsPort = 8081
	cfg.Server.MetricsPort = 9090 // different value — ambiguous
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error when ops_port and metrics_port conflict")
	}
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field == "server.metrics_port" && strings.Contains(fe.Message, "conflicts") {
			found = true
		}
	}
	if !found {
		t.Error("expected server.metrics_port conflict error")
	}
}

func TestValidate_OpsPort_EqualToMetricsAlias_OK(t *testing.T) {
	cfg := Default()
	cfg.Server.OpsPort = 8081
	cfg.Server.MetricsPort = 8081 // same value — not a conflict
	if err := Validate(cfg); err != nil {
		t.Errorf("unexpected validation error when ops_port == metrics_port: %v", err)
	}
}

func TestValidate_PrivateHealth_Valid_WithOpsPort(t *testing.T) {
	cfg := Default()
	cfg.Server.PrivateHealth = true
	cfg.Server.OpsPort = 8081
	if err := Validate(cfg); err != nil {
		t.Errorf("unexpected validation error for private_health with ops_port: %v", err)
	}
}

func TestValidate_Homepage(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"empty (defaults to post_list)", "", false},
		{"post_list", "post_list", false},
		{"valid page slug", "page:landing", false},
		{"valid static path", "static:index.html", false},
		{"valid static nested path", "static:pages/index.html", false},
		{"static: with path traversal", "static:../etc/passwd", true},
		{"static: with absolute path", "static:/etc/passwd", true},
		{"static: with dot-dot in middle", "static:pages/../../secret", true},
		{"page: with empty slug", "page:", true},
		{"static: with empty path", "static:", true},
		{"invalid value", "something_else", true},
		{"page without colon", "pagelanding", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.Site.Homepage = tc.value
			err := Validate(cfg)
			if tc.wantErr && err == nil {
				t.Error("expected validation error")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("unexpected validation error: %v", err)
			}
			if tc.wantErr && err != nil {
				cfgErr, ok := err.(*ConfigError)
				if !ok {
					t.Fatalf("expected *ConfigError, got %T", err)
				}
				found := false
				for _, fe := range cfgErr.Errors {
					if fe.Field == "site.homepage" {
						found = true
						break
					}
				}
				if !found {
					t.Error("expected site.homepage field error")
				}
			}
		})
	}
}

// TestValidateCIDROrIP exercises the validateCIDROrIP validation function
// for bare IPs, CIDRs, whitespace, and rejection cases.
func TestValidateCIDROrIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		input   string
		wantErr bool
		errSub  string
	}{
		{"bare_ipv4", "10.0.0.1", false, ""},
		{"bare_ipv6", "::1", false, ""},
		{"bare_ipv6_full", "2001:0db8:85a3:0000:0000:8a2e:0370:7334", false, ""},
		{"cidr_ipv4", "192.168.1.0/24", false, ""},
		{"cidr_ipv6", "::/0", false, ""},
		{"cidr_classA", "10.0.0.0/8", false, ""},
		{"whitespace_trimmed", "  10.0.0.1  ", false, ""},
		{"whitespace_cidr", "  192.168.1.0/24 ", false, ""},
		{"empty_string", "", true, "must not be empty"},
		{"whitespace_only", "   ", true, "must not be empty"},
		{"garbage", "not-an-ip-or-cidr", true, "invalid IP or CIDR"},
		{"partial_ip", "10.0.0", true, "invalid IP or CIDR"},
		{"invalid_cidr", "999.999.999.999/16", true, "invalid IP or CIDR"},
		{"ipv4_in_cidr_range", "10.0.0.1", false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateCIDROrIP(tc.input)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateCIDROrIP(%q) error = %v, wantErr = %v", tc.input, err, tc.wantErr)
				return
			}
			if tc.wantErr && tc.errSub != "" {
				if !strings.Contains(err.Error(), tc.errSub) {
					t.Errorf("validateCIDROrIP(%q) error = %q, want substring %q", tc.input, err.Error(), tc.errSub)
				}
			}
		})
	}
}
