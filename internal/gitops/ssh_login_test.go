package gitops

// #520: with an SSH key the login name is the user name of the repository
// URL, and "git" when the URL has none. The log surface does not change.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gothttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
)

func scratchSSHKeyFile(t *testing.T) string {
	t.Helper()
	_, gen, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(gen, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newPullerWithSSHKey(t *testing.T) *Puller {
	t.Helper()
	p, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: scratchSSHKeyFile(t)},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The user name per URL, resolved by go-git's own endpoint parser.
func TestSSHLoginName_PerCallFromURL(t *testing.T) {
	p := newPullerWithSSHKey(t)
	tests := []struct{ url, want string }{
		{"ssh://deploy@127.0.0.1:2222/o/r.git", "deploy"},    // the port form
		{"deploy@127.0.0.1:o/r.git", "deploy"},               // scp-style
		{"ssh://127.0.0.1:2222/o/r.git", "git"},              // no user name
		{"git@127.0.0.1:o/r.git", "git"},                     // explicit git
		{"ssh://git@127.0.0.1:2222/o/r.git", "git"},          // explicit git, URL form
		{"ssh://deploy:pw@127.0.0.1:2222/o/r.git", "deploy"}, // a ":" ends the user name
		{"", "git"}, // empty: the default
	}
	for _, tt := range tests {
		keys, ok := p.sshAuthFor(tt.url).(*gitssh.PublicKeys)
		if !ok {
			t.Fatalf("%q: sshAuthFor did not return the public-key auth", tt.url)
		}
		if keys.User != tt.want {
			t.Errorf("%q: login name = %q, want %q", tt.url, keys.User, tt.want)
		}
	}
	// The shared key object is never mutated: a later URL without a user name
	// cannot inherit an earlier call's name.
	if p.sshKeys.User != "git" {
		t.Errorf("the shared key object was mutated to %q", p.sshKeys.User)
	}
}

// An http(s) URL with a user name keeps today's handling: the credential is
// moved into BasicAuth, and the SSH key path is not involved.
func TestResolveRemote_HTTPUserUnchanged(t *testing.T) {
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	url, auth := p.resolveRemote("https://u:p@host/o/r.git")
	if url != "https://host/o/r.git" {
		t.Errorf("cleanURL = %q", url)
	}
	basic, ok := auth.(*gothttp.BasicAuth)
	if !ok {
		t.Fatalf("auth type = %T, want *http.BasicAuth", auth)
	}
	if basic.Username != "u" || basic.Password != "p" {
		t.Errorf("BasicAuth = %q/%q", basic.Username, basic.Password)
	}
}

// The embedded-credentials warning fires for an SSH-key configuration too:
// the puller holds the key as its explicit auth, the URL credential is
// ignored, and the warning is logged once with only the sanitized URL. The
// token arm of the same warning is pinned by TestResolveRemote.
func TestResolveRemote_SSHKeyEmbeddedCredsWarnsOnce(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	p, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: scratchSSHKeyFile(t)}, logger)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		u, auth := p.resolveRemote("https://u:" + testSecret + "@example.com/o/r.git")
		if u != "https://example.com/o/r.git" {
			t.Fatalf("clone URL = %q, want credentials stripped", u)
		}
		if _, ok := auth.(*gitssh.PublicKeys); !ok {
			t.Fatalf("auth type = %T, want the SSH key", auth)
		}
	}
	if n := strings.Count(logs.String(), "ignoring credentials embedded in repo URL"); n != 1 {
		t.Fatalf("conflict warning logged %d times, want 1", n)
	}
	if strings.Contains(logs.String(), testSecret) {
		t.Fatal("the logs carry the URL credential")
	}
}

// loginCaptureServer starts an SSH server that captures the user name of the
// auth request and refuses it, and returns the captured-name channel, the
// server's address, and a known_hosts file for it.
func loginCaptureServer(t *testing.T, hostSigner ssh.Signer) (<-chan string, string) {
	t.Helper()
	captured := make(chan string, 4)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) { //nolint:gosec // G408: in-process test fixture that records the login name and refuses auth; not production auth
		captured <- conn.User()
		return nil, errors.New("refused")
	}}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for range chans {
		}
		_ = sconn.Close()
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	known := filepath.Join(t.TempDir(), "known_hosts")
	must(t, os.WriteFile(known,
		[]byte(fmt.Sprintf("[127.0.0.1]:%d %s", port, ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))), 0o600))
	t.Setenv("SSH_KNOWN_HOSTS", known)
	return captured, ln.Addr().String()
}

// The login name that reaches the server, over a real SSH connection: the
// server captures the user name of the auth request and refuses it.
func TestSSHLoginName_ReachesTheServer(t *testing.T) {
	keyPath := scratchSSHKeyFile(t)

	_, hostGen, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostGen)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct{ name, url, want string }{
		{"user name in the URL", "ssh://deploy@%s/o/r.git", "deploy"},
		{"no user name", "ssh://%s/o/r.git", "git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured, addr := loginCaptureServer(t, hostSigner)
			p, err := NewPuller(&AuthConfig{Method: AuthSSH, SSHKeyPath: keyPath},
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			go func() {
				_, _ = p.CloneOrPull(ctx, fmt.Sprintf(tt.url, addr), "main", t.TempDir())
			}()

			select {
			case user := <-captured:
				if user != tt.want {
					t.Errorf("the server saw %q, want %q", user, tt.want)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("no SSH auth request captured")
			}
		})
	}
}

// #520 does not change the log surface: a token typed as the user name never
// reaches a log line, a span or the stored deferral reason, and an
// scp-style user name shows as [REDACTED].
func TestSSHUserNotLogged(t *testing.T) {
	const tokenName = "ghp_SHOULDNOTBELOGGED" //nolint:gosec // G101: fake token-shaped name; the test asserts it is never logged

	// The display rules, pinned for both token classes and for a plain name.
	if got := SanitizeURL(tokenName + "@127.0.0.1:o/r.git"); got != "[REDACTED]@127.0.0.1:o/r.git" {
		t.Errorf("SanitizeURL(scp with a token name) = %q", got)
	}
	if got := SanitizeURL("deploy@127.0.0.1:o/r.git"); got != "[REDACTED]@127.0.0.1:o/r.git" {
		t.Errorf("SanitizeURL(scp with a plain name) = %q", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	must(t, ln.Close()) // nothing listens: the clone fails fast

	exp := setupGitopsTestTracer(t)
	logs := &strings.Builder{}
	p := newPullerWithSSHKey(t)
	p.logger = slog.New(slog.NewTextHandler(logs, nil))

	url := fmt.Sprintf("ssh://%s@127.0.0.1:%d/o/r.git", tokenName, port)
	dest := filepath.Join(t.TempDir(), "dst")
	_, firstErr := p.CloneOrPull(context.Background(), url, "main", dest)
	if firstErr == nil {
		t.Fatal("the first attempt should fail")
	}
	// The stored reason is replayed on the deferred tick.
	_, defErr := p.CloneOrPull(context.Background(), url, "main", dest)
	if defErr == nil {
		t.Fatal("expected a deferral")
	}

	for where, text := range map[string]string{
		"logs":     logs.String(),
		"spans":    spanText(exp),
		"first":    firstErr.Error(),
		"deferred": defErr.Error(),
	} {
		if strings.Contains(text, tokenName) {
			t.Errorf("%s carries the token-shaped user name: %s", where, text)
		}
	}
	// The URL in the messages shows the host with the user name removed.
	if !strings.Contains(firstErr.Error(), "ssh://127.0.0.1:") {
		t.Errorf("the sanitized URL is not in the error: %v", firstErr)
	}
}
