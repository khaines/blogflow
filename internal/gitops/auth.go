// Package gitops provides content synchronization and git authentication for BlogFlow.
package gitops

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"github.com/khaines/blogflow/internal/envfile"
)

// AuthMethod represents a git authentication configuration.
type AuthMethod int

// AuthMethod represents a git authentication type.
const (
	AuthNone  AuthMethod = iota // No authentication (public repos)
	AuthSSH                     // SSH key authentication
	AuthToken                   // Token-based authentication (PAT)
)

// String returns a human-readable label for the AuthMethod.
func (m AuthMethod) String() string {
	switch m {
	case AuthSSH:
		return "ssh"
	case AuthToken:
		return "token"
	default:
		return "none"
	}
}

// AuthConfig holds git authentication settings derived from environment variables.
type AuthConfig struct {
	Method     AuthMethod
	SSHKeyPath string // from BLOGFLOW_GIT_SSH_KEY
	Token      string // from BLOGFLOW_GIT_TOKEN
}

// String returns a human-readable representation with secrets redacted.
func (a AuthConfig) String() string {
	switch a.Method {
	case AuthSSH:
		return fmt.Sprintf("AuthConfig{Method:ssh, SSHKeyPath:%s}", a.SSHKeyPath)
	case AuthToken:
		return "AuthConfig{Method:token, Token:[REDACTED]}"
	default:
		return "AuthConfig{Method:none}"
	}
}

// LogValue implements slog.LogValuer to redact secrets in structured logs.
func (a AuthConfig) LogValue() slog.Value {
	switch a.Method {
	case AuthSSH:
		return slog.GroupValue(
			slog.String("method", "ssh"),
			slog.String("ssh_key_path", a.SSHKeyPath),
		)
	case AuthToken:
		return slog.GroupValue(
			slog.String("method", "token"),
			slog.String("token", "[REDACTED]"),
		)
	default:
		return slog.GroupValue(
			slog.String("method", "none"),
		)
	}
}

// LoadAuthFromEnv reads git authentication configuration from environment variables.
// Returns an error if credentials are explicitly set but unusable.
// Returns AuthNone if no credentials are configured.
func LoadAuthFromEnv(logger *slog.Logger) (*AuthConfig, error) {
	if logger == nil {
		logger = slog.Default()
	}

	// Check SSH key first (preferred)
	if keyPath := os.Getenv("BLOGFLOW_GIT_SSH_KEY"); keyPath != "" {
		cfg := &AuthConfig{Method: AuthSSH, SSHKeyPath: keyPath}
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		logger.Info("git auth: SSH key configured", "path", keyPath)
		return cfg, nil
	}

	// Check token (supports _FILE suffix for mounted secrets)
	token, tokenSet, err := envfile.ReadEnvOrFile("BLOGFLOW_GIT_TOKEN", logger)
	if err != nil {
		return nil, fmt.Errorf("gitops: reading git token: %w", err)
	}
	// Surrounding whitespace is removed here rather than in ReadEnvOrFile: that
	// helper also resolves BLOGFLOW_WEBHOOK_SECRET, whose bytes are an HMAC key
	// and must not change on upgrade. A token pasted or mounted with a trailing
	// newline is still the token; a blank one is not a token at all, and
	// treating it as configured used to let a plaintext repository URL past
	// config validation while this layer refused it.
	token = strings.TrimSpace(token)
	if tokenSet && token != "" {
		cfg := &AuthConfig{Method: AuthToken, Token: token}
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		logger.Info("git auth: token configured")
		return cfg, nil
	}

	logger.Debug("git auth: no credentials configured (public repos only)")
	cfg := &AuthConfig{Method: AuthNone}
	return cfg, nil
}

// Validate checks the auth configuration is usable.
func (a *AuthConfig) Validate() error {
	switch a.Method {
	case AuthSSH:
		if a.SSHKeyPath == "" {
			return fmt.Errorf("gitops: SSH auth configured but key path is empty")
		}
		info, err := os.Stat(a.SSHKeyPath)
		if err != nil {
			return fmt.Errorf("gitops: SSH key not accessible: %w", err)
		}
		return checkKeyMode(a.SSHKeyPath, info, os.Geteuid())
	case AuthToken:
		if a.Token == "" {
			return fmt.Errorf("gitops: token auth configured but token is empty")
		}
	case AuthNone:
		// valid
	default:
		return fmt.Errorf("gitops: unknown auth method: %d", a.Method)
	}
	return nil
}

// checkKeyMode refuses a key file that gives its group or other users any
// access, with one exception: the group may read a file that another user than
// euid owns. Kubernetes delivers a Secret volume with fsGroup and defaultMode
// 0400 like that (owner root, mode 0440). A process that runs as root gets no
// exception for a file that root owns: that file is its own, and it can read it
// without the group bit. If the owner is unknown, there is no exception either.
func checkKeyMode(path string, info fs.FileInfo, euid int) error {
	forbidden := fs.FileMode(0o077)
	if uid, ok := fileOwner(info); ok && uid != euid {
		forbidden = 0o037
	}
	if info.Mode().Perm()&forbidden != 0 {
		return fmt.Errorf("gitops: SSH key %s has unsafe permissions %o; must be 0600 or 0400 (group read is allowed only if another user owns the file)", path, info.Mode().Perm())
	}
	return nil
}
