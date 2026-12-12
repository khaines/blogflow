package config

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

// clearGitCredsEnv removes git credentials from the environment for tests that
// assert a repo URL is accepted. t.Setenv also restores the previous values.
func clearGitCredsEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"BLOGFLOW_GIT_TOKEN",
		"BLOGFLOW_GIT_TOKEN_FILE",
		"BLOGFLOW_GIT_SSH_KEY",
	} {
		t.Setenv(key, "")
	}
}

func TestValidateRepoURL(t *testing.T) {
	tests := []struct {
		name          string
		repo          string
		allowInsecure bool
		wantErr       bool
		wantInMsg     []string
	}{
		// Secure transports: always accepted, no opt-in needed.
		{name: "empty (not configured)", repo: ""},
		{name: "https", repo: "https://github.com/org/content.git"},
		//nolint:gosec // G101: fixture URL, not a real credential.
		{name: "https with embedded credentials", repo: "https://user:token@github.com/org/content.git"},
		{name: "https port", repo: "https://git.example.com:8443/org/content.git"},
		{name: "scheme case insensitive", repo: "HTTPS://github.com/org/content.git"},
		{name: "ssh url", repo: "ssh://git@github.com/org/content.git"},
		{name: "ssh url with port", repo: "ssh://git@github.com:22/org/content.git"},
		{name: "scp style with user", repo: "git@github.com:org/content.git"},
		{name: "scp style without user", repo: "github.com:org/content.git"},
		{name: "scp style weird host", repo: "deploy@git.internal:content"},

		// Plaintext and local sources: refused without the opt-in.
		{
			name: "http", repo: "http://git.example.com/org/content.git",
			wantErr: true, wantInMsg: []string{"http://", "plaintext", "allow_insecure_repo"},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http with credentials", repo: "http://user:secret@git.example.com/org/content.git",
			wantErr: true, wantInMsg: []string{"must not embed credentials", "http://"},
		},
		{
			name: "http scheme case insensitive", repo: "HTTP://git.example.com/org/content.git",
			wantErr: true, wantInMsg: []string{"plaintext"},
		},
		{
			name: "git protocol", repo: "git://git.example.com/org/content.git",
			wantErr: true, wantInMsg: []string{"git://", "plaintext"},
		},
		{name: "file url", repo: "file:///srv/content", wantErr: true, wantInMsg: []string{"local"}},
		{name: "absolute path", repo: "/srv/content", wantErr: true, wantInMsg: []string{"local"}},
		{name: "dot relative path", repo: "./content", wantErr: true, wantInMsg: []string{"local"}},
		{name: "bare relative path", repo: "content", wantErr: true, wantInMsg: []string{"local"}},
		{name: "windows drive path", repo: `C:\content`, wantErr: true, wantInMsg: []string{"local"}},
		{name: "path with colon", repo: "dir/file:name", wantErr: true, wantInMsg: []string{"local"}},

		// Unsupported or malformed: refused even with the opt-in.
		{
			name: "ftp scheme", repo: "ftp://git.example.com/org/content.git", allowInsecure: true,
			wantErr: true, wantInMsg: []string{"unsupported URL scheme", "ftp"},
		},
		{
			name: "missing host", repo: "https://", allowInsecure: true,
			wantErr: true, wantInMsg: []string{"malformed"},
		},
		{
			name: "garbage scheme", repo: "not a scheme://host/repo", allowInsecure: true,
			wantErr: true, wantInMsg: []string{"malformed"},
		},

		// Opt-in for development accepts plaintext and local sources.
		{name: "http with opt-in", repo: "http://git.example.com/org/content.git", allowInsecure: true},
		{name: "http with port and opt-in", repo: "http://127.0.0.1:8080/content", allowInsecure: true},
		{name: "git protocol with opt-in", repo: "git://git.example.com/org/content.git", allowInsecure: true},
		{name: "file url with opt-in", repo: "file:///srv/content", allowInsecure: true},
		{name: "absolute path with opt-in", repo: "/srv/content", allowInsecure: true},
		{name: "relative path with opt-in", repo: "./content", allowInsecure: true},

		// Credentials in a plaintext URL stay refused even with the opt-in.
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			name: "http credentials with opt-in", repo: "http://user:secret@git.example.com/org/content.git", allowInsecure: true,
			wantErr: true, wantInMsg: []string{"must not embed credentials"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearGitCredsEnv(t)

			err := ValidateRepoURL("sync.repo", tt.repo, tt.allowInsecure)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("ValidateRepoURL(%q, allowInsecure=%v) = %v, want nil", tt.repo, tt.allowInsecure, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateRepoURL(%q, allowInsecure=%v) = nil, want error", tt.repo, tt.allowInsecure)
			}
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("expected *FieldError, got %T", err)
			}
			if fe.Field != "sync.repo" {
				t.Errorf("Field = %q, want sync.repo", fe.Field)
			}
			if fe.Value != "[REDACTED]" {
				t.Errorf("Value = %v, want [REDACTED]", fe.Value)
			}
			for _, want := range tt.wantInMsg {
				if !strings.Contains(fe.Message, want) {
					t.Errorf("Message %q does not contain %q", fe.Message, want)
				}
			}
		})
	}
}

// TestValidateRepoURL_ErrorNeverEchoesCredentials pins the #309 redaction
// convention: neither the message nor a logged Value may contain the secret.
func TestValidateRepoURL_ErrorNeverEchoesCredentials(t *testing.T) {
	clearGitCredsEnv(t)

	const secret = "sup3r-s3cret-t0ken"

	checked := 0
	for _, allowInsecure := range []bool{false, true} {
		for _, repo := range []string{
			"http://user:" + secret + "@git.example.com/org/content.git",
			"file:///srv/" + secret,
		} {
			err := ValidateRepoURL("sync.repo", repo, allowInsecure)
			if err == nil {
				// Accepted (a development opt-in case) — nothing to leak here.
				continue
			}
			checked++
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("expected *FieldError, got %T", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error message leaks the secret: %v", err)
			}
			if strings.Contains(fe.Message, secret) {
				t.Errorf("FieldError.Message leaks the secret: %q", fe.Message)
			}
			if got, ok := fe.Value.(string); ok && strings.Contains(got, secret) {
				t.Errorf("FieldError.Value leaks the secret: %q", got)
			}
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one rejected case to inspect")
	}

	// The credentials-in-http URL is rejected with and without the opt-in.
	for _, allowInsecure := range []bool{false, true} {
		if err := ValidateRepoURL("sync.repo", "http://user:"+secret+"@git.example.com/org/content.git", allowInsecure); err == nil {
			t.Errorf("expected credentials in http URL to be refused (allowInsecure=%v)", allowInsecure)
		}
	}
}

// TestValidateRepoURL_RefusesTokenOverPlaintext covers the "at minimum" rule
// of issue #322: a configured token must never ride a cleartext transport,
// even when the development opt-in is on.
func TestValidateRepoURL_RefusesTokenOverPlaintext(t *testing.T) {
	for _, key := range []string{"BLOGFLOW_GIT_TOKEN", "BLOGFLOW_GIT_TOKEN_FILE"} {
		t.Run(key, func(t *testing.T) {
			clearGitCredsEnv(t)
			t.Setenv(key, "/var/run/secrets/git-token")

			err := ValidateRepoURL("sync.repo", "http://git.example.com/org/content.git", true)
			if err == nil {
				t.Fatalf("expected plaintext + %s to be refused", key)
			}
			if !strings.Contains(err.Error(), "BLOGFLOW_GIT_TOKEN") {
				t.Errorf("error should name the token setting, got: %v", err)
			}

			// https/ssh remain fine with a token configured.
			if err := ValidateRepoURL("sync.repo", "https://git.example.com/org/content.git", false); err != nil {
				t.Errorf("https with token configured should be accepted, got: %v", err)
			}
			if err := ValidateRepoURL("sync.repo", "git@git.example.com:org/content.git", false); err != nil {
				t.Errorf("scp-style with token configured should be accepted, got: %v", err)
			}
		})
	}
}

// TestValidate_SyncRepoWiring verifies the allowlist is reachable through the
// normal Config.Validate path and that the opt-in field is honoured.
func TestValidate_SyncRepoWiring(t *testing.T) {
	clearGitCredsEnv(t)

	cfg := Default()
	cfg.Sync.Repo = "http://git.example.com/org/content.git"

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected validation error for plaintext sync.repo")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("expected *ConfigError, got %T", err)
	}
	found := false
	for _, fe := range cfgErr.Errors {
		if fe.Field != "sync.repo" {
			continue
		}
		found = true
		if fe.Value != "[REDACTED]" {
			t.Errorf("sync.repo Value = %v, want [REDACTED]", fe.Value)
		}
	}
	if !found {
		t.Fatalf("expected a sync.repo field error, got: %v", err)
	}

	// Same config with the development opt-in enabled passes validation...
	cfg.Sync.AllowInsecureRepo = true
	if err := Validate(cfg); err != nil {
		t.Fatalf("expected no error with sync.allow_insecure_repo, got: %v", err)
	}

	// ...but a local path is still refused without it.
	cfg.Sync.AllowInsecureRepo = false
	cfg.Sync.Repo = "/srv/content"
	if err := Validate(cfg); err == nil {
		t.Fatal("expected validation error for local path sync.repo")
	}

	// A secure URL is always fine.
	cfg.Sync.Repo = "git@github.com:org/content.git"
	if err := Validate(cfg); err != nil {
		t.Fatalf("expected scp-style repo to validate, got: %v", err)
	}
}

func TestIsPlaintextHTTPRepoURL(t *testing.T) {
	tests := []struct {
		repo string
		want bool
	}{
		{"http://git.example.com/org/content.git", true},
		{"HTTP://git.example.com/org/content.git", true},
		{"http://user:secret@git.example.com/org/content.git", true},
		{"https://git.example.com/org/content.git", false},
		{"git://git.example.com/org/content.git", false},
		{"ssh://git@git.example.com/org/content.git", false},
		{"git@git.example.com:org/content.git", false},
		{"/srv/content", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsPlaintextHTTPRepoURL(tt.repo); got != tt.want {
			t.Errorf("IsPlaintextHTTPRepoURL(%q) = %v, want %v", tt.repo, got, tt.want)
		}
	}
}

// TestLoad_AllowInsecureRepoEnvOverride verifies the env var reaches the
// opt-in field and opens the allowlist for local development sources.
func TestLoad_AllowInsecureRepoEnvOverride(t *testing.T) {
	clearGitCredsEnv(t)
	t.Setenv("BLOGFLOW_SYNC_REPO", "file:///srv/content")

	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", "")
	if _, err := NewLoader(fstest.MapFS{}).Load(); err == nil {
		t.Fatal("expected file:// repo to fail validation without the opt-in")
	}

	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", "true")
	cfg, err := NewLoader(fstest.MapFS{}).Load()
	if err != nil {
		t.Fatalf("expected file:// repo to load with BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true: %v", err)
	}
	if !cfg.Sync.AllowInsecureRepo {
		t.Error("expected Sync.AllowInsecureRepo to be true")
	}
	if cfg.Sync.Repo != "file:///srv/content" {
		t.Errorf("Sync.Repo = %q, want file:///srv/content", cfg.Sync.Repo)
	}
}

// TestLoad_AllowInsecureRepoInvalidEnv ensures the bool override is parsed.
func TestLoad_AllowInsecureRepoInvalidEnv(t *testing.T) {
	t.Setenv("BLOGFLOW_SYNC_ALLOW_INSECURE_REPO", "yes-please")
	if _, err := NewLoader(fstest.MapFS{}).Load(); err == nil {
		t.Fatal("expected error for unparseable BLOGFLOW_SYNC_ALLOW_INSECURE_REPO")
	}
}

// TestInspectRepoURL covers the classifier directly, including the malformed
// and unsupported-scheme paths the table test cannot distinguish.
func TestInspectRepoURL(t *testing.T) {
	tests := []struct {
		repo       string
		wantClass  RepoURLClass
		wantScheme string
		wantErr    bool
	}{
		{"", RepoURLUnset, "", false},
		{"https://host/repo.git", RepoURLSecure, "https", false},
		{"ssh://host/repo.git", RepoURLSecure, "ssh", false},
		{"git@host:repo.git", RepoURLSecure, "", false},
		{"http://host/repo.git", RepoURLPlaintext, "http", false},
		{"git://host/repo.git", RepoURLPlaintext, "git", false},
		{"file:///srv/content", RepoURLLocal, "file", false},
		{"/srv/content", RepoURLLocal, "", false},
		{"git://", RepoURLUnset, "git", true},
		{"ftp://host/repo.git", RepoURLUnset, "ftp", true},
		{"1bad://host/repo.git", RepoURLUnset, "", true},
	}
	for _, tt := range tests {
		class, scheme, err := inspectRepoURL(tt.repo)
		if tt.wantErr {
			if err == nil {
				t.Errorf("inspectRepoURL(%q) = no error, want error", tt.repo)
			}
			continue
		}
		if err != nil {
			t.Errorf("inspectRepoURL(%q) = %v, want no error", tt.repo, err)
			continue
		}
		if class != tt.wantClass || scheme != tt.wantScheme {
			t.Errorf("inspectRepoURL(%q) = (%v, %q), want (%v, %q)",
				tt.repo, class, scheme, tt.wantClass, tt.wantScheme)
		}
	}
}
