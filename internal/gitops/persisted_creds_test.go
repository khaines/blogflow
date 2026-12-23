package gitops

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// seedCheckout clones a small local repository into dest so a later pull has a
// real checkout with a .git/config to rewrite.
func seedCheckout(t *testing.T, dest string) {
	t.Helper()
	src := t.TempDir()
	repo, err := git.PlainInit(src, false)
	if err != nil {
		t.Fatalf("init source: %v", err)
	}
	if werr := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o600); werr != nil {
		t.Fatalf("write file: %v", werr)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add("a.txt"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := wt.Commit("c", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@t", When: time.Now()},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
	if err != nil {
		t.Fatalf("puller: %v", err)
	}
	if _, err := p.CloneOrPull(context.Background(), src, "master", dest); err != nil {
		t.Fatalf("seed clone: %v", err)
	}
}

// setOrigin rewrites the checkout's origin URL.
func setOrigin(t *testing.T, dest, url string) {
	t.Helper()
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.Remotes["origin"].URLs = []string{url}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatalf("set config: %v", err)
	}
}

// TestCloneOrPull_IgnoresPersistedPlaintextCredentials is security S1: a checkout
// whose .git/config holds http://user:password@host/r must not send that password
// once the configured URL is the same URL without credentials. remoteURLDiffers
// compares the two without userinfo, so before the fix no override was set and
// go-git fetched from the persisted URL with the saved password.
func TestCloneOrPull_IgnoresPersistedPlaintextCredentials(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+" authz="+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	const s1Value = "S1-fixture-value"
	clean := "http://" + srv.Listener.Addr().String() + "/r"
	// Built with url.Userinfo so no credential literal exists here.
	persistedURL, parseErr := neturl.Parse(clean)
	if parseErr != nil {
		t.Fatalf("parse: %v", parseErr)
	}
	persistedURL.User = neturl.UserPassword("u-s1", s1Value)
	persisted := persistedURL.String()
	setOrigin(t, dest, persisted)

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}

	_, pullErr := p.CloneOrPull(context.Background(), clean, "master", dest)
	// The server refuses every request, so the pull fails — that is expected. What
	// matters is what was sent and that the checkout survived.
	if pullErr == nil {
		t.Fatal("expected the pull to fail against a 401 server")
	}

	mu.Lock()
	requests := append([]string(nil), seen...)
	mu.Unlock()
	if len(requests) == 0 {
		t.Fatalf("no request reached the server; logs:\n%s", logs.String())
	}
	for _, line := range requests {
		if !strings.HasSuffix(line, `authz=`) {
			t.Errorf("credentials saved in .git/config were sent: %s", line)
		}
	}
	if strings.Contains(pullErr.Error(), s1Value) {
		t.Errorf("error leaks the persisted password: %v", pullErr)
	}
	if _, statErr := os.Stat(filepath.Join(dest, ".git")); statErr != nil {
		t.Errorf("auth failure must keep the checkout, got: %v", statErr)
	}
	if !strings.Contains(logs.String(), "ignoring credentials saved in .git/config") {
		t.Errorf("expected the dedicated warning, got:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), savedReplaceAdvice) {
		t.Errorf("expected the replace advice for a saved http:// credential, got:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "no longer matches the URL") {
		t.Errorf("the scrub removed the credentials, so no override drift should be reported:\n%s", logs.String())
	}
	for _, leak := range []string{s1Value, "u-s1"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("warning leaks %q:\n%s", leak, logs.String())
		}
	}
	// The generic wording advises setting a token or embedding credentials, and
	// both are refused on a plaintext transport.
	if strings.Contains(logs.String(), "git credentials are stored in .git/config") {
		t.Errorf("the generic persisted-credentials warning must not be used here:\n%s", logs.String())
	}
}

// TestCloneOrPull_PersistedCredentialOverrideHoldsWhenScrubFails pins that the
// override does not depend on being able to rewrite .git/config: a read-only
// checkout is common on a read-only volume.
func TestCloneOrPull_PersistedCredentialOverrideHoldsWhenScrubFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a read-only file is not enforced for root")
	}
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	clean := "http://" + srv.Listener.Addr().String() + "/r"
	// Built with url.Userinfo so no credential literal exists here.
	persistedURL, parseErr := neturl.Parse(clean)
	if parseErr != nil {
		t.Fatalf("parse: %v", parseErr)
	}
	persistedURL.User = neturl.UserPassword("u-ro", "ro-value")
	persisted := persistedURL.String()
	setOrigin(t, dest, persisted)

	cfgPath := filepath.Join(dest, ".git", "config")
	if err := os.Chmod(cfgPath, 0o400); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	// Restore permissions so TempDir cleanup can remove the tree.
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	//nolint:errcheck // the pull fails by design against a 401 server
	_, _ = p.CloneOrPull(context.Background(), clean, "master", dest)

	mu.Lock()
	requests := append([]string(nil), seen...)
	mu.Unlock()
	if len(requests) == 0 {
		t.Fatal("no request reached the server")
	}
	for _, authz := range requests {
		if authz != "" {
			t.Errorf("credentials were sent despite the unreadable .git/config: %q", authz)
		}
	}
	// The scrub really did fail, which is what makes the override the only thing
	// standing between the saved password and the wire. The configured URL is
	// unencrypted here, so no rewrite was due and the warning uses the credential
	// wording rather than the unencrypted-URL one.
	if !strings.Contains(logs.String(), "could not remove credentials persisted in .git/config") {
		t.Errorf("expected the credential wording, got:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "could not replace the unencrypted URL") ||
		strings.Contains(logs.String(), "empty the content volume") {
		t.Errorf("no rewrite was due here, so the unencrypted-URL wording is wrong:\n%s", logs.String())
	}
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "ro-value") {
		t.Errorf("expected the credential to still be on disk after a failed scrub, got:\n%s", raw)
	}
}

// withCredsHTTPS inserts the test credentials into an https URL. withCreds in
// redact_test.go only rewrites the plain-HTTP form.
func withCredsHTTPS(u string) string {
	return strings.Replace(u, "https://", "https://u:"+testSecret+"@", 1)
}

// installTLSHTTPTransport makes go-git's https transport trust the test server's
// certificate, and restores the previous transport afterwards.
func installTLSHTTPTransport(t *testing.T) {
	t.Helper()
	prev, had := client.Protocols["https"]
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test server certificate
	client.InstallProtocol("https", githttp.NewClient(&http.Client{Transport: tr}))
	t.Cleanup(func() {
		if had {
			client.InstallProtocol("https", prev)
			return
		}
		delete(client.Protocols, "https")
	})
}

// authGitTLSServer is authGitServer over TLS, for the case that must keep
// working: persisted credentials on an encrypted transport.
func authGitTLSServer(t *testing.T, bare string) (string, func() int) {
	t.Helper()
	backend, ok := lookupHTTPBackend()
	if !ok {
		t.Skip("git-http-backend not available")
	}
	var mu sync.Mutex
	rejected := 0
	h := httpBackendHandler(backend, bare)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, okAuth := r.BasicAuth(); !okAuth || u != "u" || p != testSecret {
			mu.Lock()
			rejected++
			mu.Unlock()
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/" + filepath.Base(bare), func() int {
		mu.Lock()
		defer mu.Unlock()
		return rejected
	}
}

// TestCloneOrPull_DispatchesToTheClassifiedTransport is the dispatch check: the
// protocol go-git actually dials for a value must match the class the validator
// gave it. A mapping that both the classifier and a property oracle share cannot
// hide here, because these recording transports are installed in go-git itself.
func TestCloneOrPull_DispatchesToTheClassifiedTransport(t *testing.T) {
	// NOT parallel: installs process-wide transports.
	protocols := []string{"https", "http", "ssh", "git", "file"}
	prev := make(map[string]transport.Transport, len(protocols))
	prevHad := make(map[string]bool, len(protocols))
	var mu sync.Mutex
	var dialled []string

	for _, name := range protocols {
		name := name
		if t, had := client.Protocols[name]; had {
			prev[name], prevHad[name] = t, true
		}
		client.InstallProtocol(name, recordingTransport{name: name, record: func(proto string) {
			mu.Lock()
			dialled = append(dialled, proto)
			mu.Unlock()
		}})
	}
	t.Cleanup(func() {
		for _, name := range protocols {
			if prevHad[name] {
				client.InstallProtocol(name, prev[name])
				continue
			}
			delete(client.Protocols, name)
		}
	})

	tests := []struct {
		value    string
		wantDial string
	}{
		{value: "https://127.0.0.1:1/o/r.git", wantDial: "https"},
		{value: "ssh://git@127.0.0.1:1/o/r.git", wantDial: "ssh"},
		{value: "git@127.0.0.1:o/r.git", wantDial: "ssh"},
		{value: "http://127.0.0.1:1/o/r.git", wantDial: "http"},
		{value: "git://127.0.0.1:1/o/r.git", wantDial: "git"},
		{value: "/nonexistent/local/content", wantDial: "file"},
		{value: "file:///nonexistent/local/content", wantDial: "file"},
		// A backslash scp lookalike: go-git reads it as a filesystem path.
		{value: `host:\repo`, wantDial: "file"},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			mu.Lock()
			dialled = nil
			mu.Unlock()

			p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
			if err != nil {
				t.Fatal(err)
			}
			//nolint:errcheck // the recording transports fail on purpose
			_, _ = p.CloneOrPull(context.Background(), tt.value, "main", filepath.Join(t.TempDir(), "dst"))

			mu.Lock()
			got := append([]string(nil), dialled...)
			mu.Unlock()
			if len(got) == 0 {
				t.Fatalf("no transport was dialled for %q", tt.value)
			}
			if got[0] != tt.wantDial {
				t.Fatalf("%q dialled %q, want %q", tt.value, got[0], tt.wantDial)
			}
		})
	}
}

// recordingTransport is a go-git transport that records that it was dialled and
// then fails, so nothing touches the network or the filesystem.
type recordingTransport struct {
	name   string
	record func(string)
}

func (r recordingTransport) NewUploadPackSession(ep *transport.Endpoint, _ transport.AuthMethod) (transport.UploadPackSession, error) {
	r.record(r.name)
	return nil, fmt.Errorf("gitops test: recording transport %q", r.name)
}

func (r recordingTransport) NewReceivePackSession(ep *transport.Endpoint, _ transport.AuthMethod) (transport.ReceivePackSession, error) {
	r.record(r.name)
	return nil, fmt.Errorf("gitops test: recording transport %q", r.name)
}

// recordingHTTPServer is a plaintext server that records the Authorization header
// of every request and refuses them, so the pull fails but the request is visible.
func recordingHTTPServer(t *testing.T) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// recordingTLSServer is recordingHTTPServer over TLS, with go-git's https
// transport trusting the test certificate.
func recordingTLSServer(t *testing.T) (string, func() []string) {
	t.Helper()
	installTLSHTTPTransport(t)
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// TestCloneOrPull_SavedPlaintextCredentialWithEncryptedConfiguredURL is case A of
// the O1 table: the configured URL is encrypted, the saved one is http:// with a
// credential. The saved credential is ignored and scrubbed, one override warning
// says so in its long form plus the replace advice, and nothing reaches the
// plaintext server.
func TestCloneOrPull_SavedPlaintextCredentialWithEncryptedConfiguredURL(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, plainSeen := recordingHTTPServer(t)
	tlsURL, tlsSeen := recordingTLSServer(t)

	clean := tlsURL + "/r"
	persistedURL, err := neturl.Parse(plainURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	persistedURL.User = neturl.UserPassword("u-a", "pw-a") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, persistedURL.String())

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // the pull fails against a 401 server
	_, _ = p.CloneOrPull(context.Background(), clean, "master", dest)

	if got := plainSeen(); len(got) != 0 {
		t.Errorf("the plaintext server was contacted: %v", got)
	}
	for _, authz := range tlsSeen() {
		if authz != "" {
			t.Errorf("a saved credential was sent to the configured URL: %q", authz)
		}
	}
	raw, readErr := os.ReadFile(filepath.Join(dest, ".git", "config")) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(raw), "pw-a") {
		t.Error("the saved credential should have been scrubbed")
	}
	out := logs.String()
	if !strings.Contains(out, "Credentials stored only in .git/config are NOT sent to it") {
		t.Errorf("expected the long override warning, got:\n%s", out)
	}
	if !strings.Contains(out, savedReplaceAdvice) {
		t.Errorf("expected the replace advice, got:\n%s", out)
	}
	if strings.Contains(out, "ignoring credentials saved in .git/config") {
		t.Errorf("the ignoring-credentials warning is for an unencrypted configured URL:\n%s", out)
	}
	if strings.Contains(out, "pw-a") || strings.Contains(out, "u-a") {
		t.Errorf("a log line leaked the saved credential:\n%s", out)
	}
}

// TestCloneOrPull_SavedGitCredentialWarnsWithoutReplaceAdvice is case A with a
// git:// saved URL: it is reported, never scrubbed (the scrub handles http(s)
// only), and it gets no replace advice because a git:// credential is never sent.
func TestCloneOrPull_SavedGitCredentialWarnsWithoutReplaceAdvice(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	saved := "git://u-g:gv-g@127.0.0.1:1/r" //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, saved)

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	//nolint:errcheck // the pull fails: nothing listens on the git protocol port
	_, _ = p.CloneOrPull(context.Background(), tlsURL+"/r", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "no longer matches the URL this checkout was cloned from") {
		t.Errorf("expected the override warning, got:\n%s", out)
	}
	if strings.Contains(out, savedReplaceAdvice) {
		t.Errorf("a git:// credential is never sent, so it gets no replace advice:\n%s", out)
	}
	raw, readErr := os.ReadFile(filepath.Join(dest, ".git", "config")) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	// A git:// credential cannot be scrubbed, but the whole saved URL is replaced
	// with the configured one, so it is gone from disk either way.
	if strings.Contains(string(raw), "gv-g") {
		t.Errorf("the saved git:// URL should have been replaced, got:\n%s", raw)
	}
}

// TestCloneOrPull_SavedHTTPSBCredentialWithUnencryptedConfiguredURL is case B with
// a saved https:// credential: it is ignored (never sent to the configured http
// URL) and deliberately left on disk, because nothing else can fetch from the
// https remote.
func TestCloneOrPull_SavedHTTPSBCredentialWithUnencryptedConfiguredURL(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	plainURL, plainSeen := recordingHTTPServer(t)

	savedURL, err := neturl.Parse(tlsURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-b", "pw-b") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, savedURL.String())

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // the pull fails against a 401 server
	_, _ = p.CloneOrPull(context.Background(), plainURL+"/r", "master", dest)

	for _, authz := range plainSeen() {
		if authz != "" {
			t.Errorf("a credential was sent over the configured plaintext URL: %q", authz)
		}
	}
	raw, readErr := os.ReadFile(filepath.Join(dest, ".git", "config")) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(raw), "pw-b") {
		t.Error("a saved https:// credential is left in place when nothing else is configured")
	}
	out := logs.String()
	if !strings.Contains(out, "ignoring credentials saved in .git/config") {
		t.Errorf("expected the ignoring-credentials warning, got:\n%s", out)
	}
	if strings.Contains(out, savedReplaceAdvice) {
		t.Errorf("an https:// credential travelled encrypted, so no replace advice:\n%s", out)
	}
	if strings.Contains(out, "git credentials are stored in .git/config") {
		t.Errorf("the token advice would stop the next start on an unencrypted URL:\n%s", out)
	}
	// The URLs also differ apart from the credential, so the short override
	// warning is added — and it must not carry the token advice either.
	if !strings.Contains(out, "fetching from the configured URL") {
		t.Errorf("expected the short override warning for a moved saved URL, got:\n%s", out)
	}
	if strings.Contains(out, "NOT sent to it") {
		t.Errorf("case B must not advise a token over an unencrypted transport:\n%s", out)
	}
}

// TestCloneOrPull_UnsupportedSavedURLWarnsShort is case C: the saved URL cannot be
// read, so the short override warning is used and nothing is claimed about
// credentials.
func TestCloneOrPull_UnsupportedSavedURLWarnsShort(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	setOrigin(t, dest, "ftp://127.0.0.1:1/r")

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	//nolint:errcheck // the pull fails against a 401 server
	_, _ = p.CloneOrPull(context.Background(), tlsURL+"/r", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "fetching from the configured URL") {
		t.Errorf("expected the short override warning, got:\n%s", out)
	}
	for _, unwanted := range []string{
		"NOT sent to it",
		savedReplaceAdvice,
		"ignoring credentials saved in .git/config",
		"git credentials are stored in .git/config",
	} {
		if strings.Contains(out, unwanted) {
			t.Errorf("case C must not mention credentials %q:\n%s", unwanted, out)
		}
	}
}

// TestCloneOrPull_OverrideWarnedOnceAcrossPulls pins the key fix: the scrub rewrites
// the saved URL, and the warning must not fire again on the next pull because of it.
func TestCloneOrPull_OverrideWarnedOnceAcrossPulls(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	tlsURL, _ := recordingTLSServer(t)

	persistedURL, err := neturl.Parse(plainURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	persistedURL.User = neturl.UserPassword("u-two", "pw-two") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, persistedURL.String())

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	for i := 0; i < 2; i++ {
		//nolint:errcheck // the pull fails against a 401 server
		_, _ = p.CloneOrPull(context.Background(), tlsURL+"/r", "master", dest)
	}

	if got := strings.Count(logs.String(), "no longer matches the URL this checkout was cloned from"); got != 1 {
		t.Errorf("override warning emitted %d times across two pulls, want 1\n%s", got, logs.String())
	}
}

// savedOrigin reads the origin URL from the checkout on disk.
func savedOrigin(t *testing.T, dest string) string {
	t.Helper()
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	url, ok := persistedOriginURL(repo)
	if !ok {
		t.Fatal("no origin URL")
	}
	return url
}

// TestCloneOrPull_RewritesSavedPlaintextOrigin is the F01/F02 test: after one pull
// against an https repository, the origin saved in .git/config is already https, so
// a v0.5.0-style fetch (which ignores the configured URL and uses the saved one with
// the configured token) cannot reach the plaintext server.
func TestCloneOrPull_RewritesSavedPlaintextOrigin(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, plainSeen := recordingHTTPServer(t)
	tlsURL, _ := recordingTLSServer(t)

	saved, err := neturl.Parse(plainURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	setOrigin(t, dest, saved.String())

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	configured := tlsURL + "/r"
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), configured, "master", dest)

	// The origin is rewritten before the fetch, so it is safe even though the
	// fetch failed.
	if got := savedOrigin(t, dest); got != configured {
		t.Fatalf("saved origin = %q, want the configured URL %q", got, configured)
	}
	if !strings.Contains(logs.String(), "replaced the unencrypted URL saved in .git/config with the configured repository URL") {
		t.Errorf("expected the success line, got:\n%s", logs.String())
	}

	// A v0.5.0-style fetch: the saved origin with the configured token, no
	// explicit RemoteURL.
	repo, openErr := git.PlainOpen(dest)
	if openErr != nil {
		t.Fatal(openErr)
	}
	//nolint:errcheck // the TLS server refuses every request
	_ = repo.Fetch(&git.FetchOptions{
		RemoteName: "origin",
		Auth:       &githttp.BasicAuth{Username: "x-access-token", Password: "new-token"},
		Force:      true,
	})
	if got := plainSeen(); len(got) != 0 {
		t.Errorf("a v0.5.0-style fetch reached the plaintext server: %v", got)
	}
}

// TestCloneOrPull_RewritesSavedOriginWithoutCredential covers the security list's
// case: a saved http://h/r with no userinfo is rewritten too, including when the
// fetch has nothing to do.
func TestCloneOrPull_RewritesSavedOriginWithoutCredential(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, plainSeen := recordingHTTPServer(t)
	tlsURL, _ := recordingTLSServer(t)
	setOrigin(t, dest, plainURL+"/r")

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	configured := tlsURL + "/r"
	// The first pull rewrites the origin; the second has nothing left to do.
	for i := 0; i < 2; i++ {
		//nolint:errcheck // the TLS server refuses every request
		_, _ = p.CloneOrPull(context.Background(), configured, "master", dest)
	}

	if got := savedOrigin(t, dest); got != configured {
		t.Fatalf("saved origin = %q, want %q", got, configured)
	}
	if got := plainSeen(); len(got) != 0 {
		t.Errorf("the plaintext server was contacted: %v", got)
	}
	if n := strings.Count(logs.String(), "replaced the unencrypted URL saved in .git/config"); n != 1 {
		t.Errorf("success line logged %d times over two pulls, want 1\n%s", n, logs.String())
	}
}

// TestCloneOrPull_RewritesSavedGitOrigin covers a saved git:// origin.
func TestCloneOrPull_RewritesSavedGitOrigin(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	savedURL, err := neturl.Parse("git://127.0.0.1:1/r")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-git", "git-value") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, savedURL.String())

	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	configured := tlsURL + "/r"
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), configured, "master", dest)

	if got := savedOrigin(t, dest); got != configured {
		t.Fatalf("saved origin = %q, want %q", got, configured)
	}
}

// TestCloneOrPull_MistypedURLThenCorrected is the wrong-URL case under the binding
// pre-fetch order. The rewrite happens before the fetch, so a mistyped https URL is
// written to .git/config even though the fetch fails; correcting it later does not
// rewrite again, because a saved https:// origin is never touched (row 5 of the plan:
// it may be the only copy of a credential). The stale origin is encrypted, so no
// credential can leak from it on a rollback.
func TestCloneOrPull_MistypedURLThenCorrected(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	setOrigin(t, dest, plainURL+"/r")

	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// A mistyped https URL: the host does not resolve, so the fetch fails.
	mistyped := "https://127.0.0.1:1/mistyped"
	//nolint:errcheck // connection refused by design
	_, _ = p.CloneOrPull(context.Background(), mistyped, "master", dest)
	if got := savedOrigin(t, dest); got != mistyped {
		t.Fatalf("saved origin = %q, want the configured URL %q: the rewrite runs before the fetch", got, mistyped)
	}

	// Correcting the URL: the saved origin is now https, so it is left alone.
	tlsURL, _ := recordingTLSServer(t)
	corrected := tlsURL + "/r"
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), corrected, "master", dest)
	if got := savedOrigin(t, dest); got != mistyped {
		t.Fatalf("saved origin = %q, want the untouched https origin %q", got, mistyped)
	}
}

// TestCloneOrPull_LeavesSavedOriginWhenConfiguredIsUnencrypted pins that an
// unencrypted configured URL never becomes the saved origin: that would let an
// older version send the token to it again.
func TestCloneOrPull_LeavesSavedOriginWhenConfiguredIsUnencrypted(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	savedURL, err := neturl.Parse(plainURL + "/saved")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-keep", "keep-value") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, savedURL.String())

	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // the plaintext server refuses every request
	_, _ = p.CloneOrPull(context.Background(), plainURL+"/configured", "master", dest)

	// Not rewritten: the configured URL is plaintext too.
	if got := savedOrigin(t, dest); strings.Contains(got, "/configured") {
		t.Fatalf("saved origin was rewritten to a plaintext URL: %q", got)
	}
	if got := savedOrigin(t, dest); strings.Contains(got, "keep-value") {
		t.Fatalf("the saved credential should have been scrubbed: %q", got)
	}
}

// TestCloneOrPull_MovedSavedHTTPSOriginUntouched is row 5 of the plan: a moved
// https origin with no other auth is reported but never rewritten.
func TestCloneOrPull_MovedSavedHTTPSOriginUntouched(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	savedURL, err := neturl.Parse(tlsURL + "/old")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-old", "old-value") //nolint:gosec // G101: fixture credential
	original := savedURL.String()
	setOrigin(t, dest, original)

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	for i := 0; i < 2; i++ {
		//nolint:errcheck // the TLS server refuses every request
		_, _ = p.CloneOrPull(context.Background(), tlsURL+"/new", "master", dest)
	}

	if got := savedOrigin(t, dest); got != original {
		t.Fatalf("saved origin = %q, want it untouched at %q", got, original)
	}
	// The warning names the saved URL with its userinfo stripped: the credential
	// never reaches a log line, and the two URLs it prints differ.
	out := logs.String()
	if n := strings.Count(out, "no longer matches the URL this checkout was cloned from"); n != 1 {
		t.Fatalf("override warning logged %d times over two pulls, want 1\n%s", n, out)
	}
	if strings.Contains(out, "old-value") || strings.Contains(out, "u-old") {
		t.Errorf("the warning leaked the saved credential:\n%s", out)
	}
	if strings.Contains(out, "[REDACTED]@") {
		t.Errorf("the warning should use the stripped saved URL, not the redacted raw one:\n%s", out)
	}
}

// TestCloneOrPull_InsteadOfDefeatsTheRewrite pins the read-back: when an insteadOf
// rule makes go-git write the original URL back, the failure warning appears and the
// success line does not.
func TestCloneOrPull_InsteadOfDefeatsTheRewrite(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	tlsURL, _ := recordingTLSServer(t)

	// origin: http://plain/r, and a rule that rewrites the https target back.
	cfgPath := filepath.Join(dest, ".git", "config")
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	text := string(raw)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "url = ") {
			lines[i] = "\turl = " + plainURL + "/r"
		}
	}
	text = strings.Join(lines, "\n")
	text += "\n[url \"" + plainURL + "/r\"]\n\tinsteadOf = " + tlsURL + "/r\n"
	if writeErr := os.WriteFile(cfgPath, []byte(text), 0o600); writeErr != nil { //nolint:gosec // G703: the test owns t.TempDir()
		t.Fatal(writeErr)
	}

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), tlsURL+"/r", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "could not replace the unencrypted URL saved in .git/config") {
		t.Errorf("expected the write-failure warning, got:\n%s", out)
	}
	if strings.Contains(out, "replaced the unencrypted URL saved in .git/config with the configured repository URL") {
		t.Errorf("the success line must not appear when the read-back disagrees:\n%s", out)
	}
	if !strings.Contains(out, "insteadOf") {
		t.Errorf("the warning should name the likely cause, got:\n%s", out)
	}
}

// TestCloneOrPull_ReadOnlyConfigWarnsOnceOverTwoPulls covers the read-only volume:
// the fetch still uses the configured URL, and the write failure is warned once.
func TestCloneOrPull_ReadOnlyConfigWarnsOnceOverTwoPulls(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	setOrigin(t, dest, plainURL+"/r")

	cfgPath := filepath.Join(dest, ".git", "config")
	if err := os.Chmod(cfgPath, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		//nolint:errcheck // connection refused or 401 by design
		_, _ = p.CloneOrPull(context.Background(), "https://127.0.0.1:1/r", "master", dest)
	}
	if n := strings.Count(logs.String(), "could not replace the unencrypted URL saved in .git/config"); n != 1 {
		t.Fatalf("write-failure warning logged %d times over two pulls, want 1\n%s", n, logs.String())
	}
}

// TestCloneOrPull_OverrideWarningKeyIgnoresCredentialChanges pins F05: the warning
// is keyed on the saved URL with its userinfo stripped, so rotating the credential
// inside the saved URL does not produce a second warning for the same pair.
func TestCloneOrPull_OverrideWarningKeyIgnoresCredentialChanges(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	setCredentialedSaved := func(user, pass string) {
		u, err := neturl.Parse(tlsURL + "/old")
		if err != nil {
			t.Fatal(err)
		}
		u.User = neturl.UserPassword(user, pass) //nolint:gosec // G101: fixture credential
		setOrigin(t, dest, u.String())
	}
	setCredentialedSaved("u-first", "first-value")

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), tlsURL+"/new", "master", dest)

	// The operator rotates the credential inside the saved URL.
	setCredentialedSaved("u-second", "second-value")
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), tlsURL+"/new", "master", dest)

	if n := strings.Count(logs.String(), "no longer matches the URL this checkout was cloned from"); n != 1 {
		t.Errorf("override warning logged %d times after a credential rotation, want 1\n%s", n, logs.String())
	}
}

// TestCloneOrPull_QuietWhenNothingChanged is item 1 of the pre-round-3 fixes: with a
// token configured the plan always asks for a scrub, so a pull that changes nothing
// must log nothing. Three pulls, zero "removed credentials" lines.
func TestCloneOrPull_QuietWhenNothingChanged(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	// The saved URL is https with no credentials, and the configured URL differs.
	setOrigin(t, dest, tlsURL+"/old")

	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthToken, Token: "configured-token"},
		slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		//nolint:errcheck // the TLS server refuses every request
		_, _ = p.CloneOrPull(context.Background(), tlsURL+"/new", "master", dest)
	}

	out := logs.String()
	for _, unwanted := range []string{
		"removed credentials persisted in .git/config remote URL",
		"replaced the unencrypted URL saved in .git/config",
		"could not remove credentials persisted in .git/config",
		"could not replace the unencrypted URL saved in .git/config",
	} {
		if strings.Contains(out, unwanted) {
			t.Errorf("a pull that changed nothing logged %q:\n%s", unwanted, out)
		}
	}
}

// TestCloneOrPull_ScrubFailureUsesTheCredentialWording is item 2: a failed scrub of a
// saved https:// credential must not claim an unencrypted URL was left behind.
func TestCloneOrPull_ScrubFailureUsesTheCredentialWording(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	tlsURL, _ := recordingTLSServer(t)
	savedURL, err := neturl.Parse(tlsURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-scrub", "scrub-value") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, savedURL.String())

	cfgPath := filepath.Join(dest, ".git", "config")
	if chmodErr := os.Chmod(cfgPath, 0o400); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthToken, Token: "configured-token"},
		slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), tlsURL+"/r", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "could not remove credentials persisted in .git/config") {
		t.Errorf("expected the credential wording, got:\n%s", out)
	}
	if strings.Contains(out, "could not replace the unencrypted URL") || strings.Contains(out, "empty the content volume") {
		t.Errorf("an https:// saved URL must not trigger the unencrypted-URL wording:\n%s", out)
	}
}

// TestCloneOrPull_ScrubOnlyUnencryptedConfiguredUsesTheCredentialWording covers the
// second half of item 2: a saved http:// credential with a configured http:// URL has
// no rewrite due, so a failed scrub uses the credential wording even though the saved
// URL is plaintext.
func TestCloneOrPull_ScrubOnlyUnencryptedConfiguredUsesTheCredentialWording(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	savedURL, err := neturl.Parse(plainURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-both", "both-value") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, savedURL.String())

	cfgPath := filepath.Join(dest, ".git", "config")
	if chmodErr := os.Chmod(cfgPath, 0o400); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // the plaintext server refuses every request
	_, _ = p.CloneOrPull(context.Background(), plainURL+"/configured", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "could not remove credentials persisted in .git/config") {
		t.Errorf("expected the credential wording, got:\n%s", out)
	}
	if strings.Contains(out, "could not replace the unencrypted URL") || strings.Contains(out, "empty the content volume") {
		t.Errorf("no rewrite is due here, so the unencrypted-URL wording is wrong:\n%s", out)
	}
	// The credential really is still there.
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(raw), "both-value") {
		t.Errorf("expected the credential to still be on disk:\n%s", raw)
	}
}

// TestCloneOrPull_RewritesMultiURLOrigin is item 3: a .git/config with two url lines and
// a pushurl must end up with the configured URL as the origin's only entry, and a
// v0.5.0-style fetch must then reach the plaintext server zero times.
func TestCloneOrPull_RewritesMultiURLOrigin(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, plainSeen := recordingHTTPServer(t)
	tlsURL, _ := recordingTLSServer(t)

	// Write the shape by hand: 2 url lines + 1 pushurl for origin.
	cfgPath := filepath.Join(dest, ".git", "config")
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	lines := strings.Split(string(raw), "\n")
	var rewritten []string
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "url = ") {
			rewritten = append(rewritten,
				"\turl = "+plainURL+"/r",
				"\turl = "+plainURL+"/second",
				"\tpushurl = "+plainURL+"/push")
			continue
		}
		rewritten = append(rewritten, line)
	}
	if writeErr := os.WriteFile(cfgPath, []byte(strings.Join(rewritten, "\n")), 0o600); writeErr != nil { //nolint:gosec // G703: the test owns t.TempDir()
		t.Fatal(writeErr)
	}

	configured := tlsURL + "/r"
	logs := &strings.Builder{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	//nolint:errcheck // the TLS server refuses every request
	_, _ = p.CloneOrPull(context.Background(), configured, "master", dest)

	if got := savedOrigin(t, dest); got != configured {
		t.Fatalf("persistedOriginURL = %q, want the configured URL %q\nlogs:\n%s", got, configured, logs.String())
	}
	if !strings.Contains(logs.String(), "replaced the unencrypted URL saved in .git/config") {
		t.Errorf("expected the rewrite to be reported, got:\n%s", logs.String())
	}

	// The v0.5.0-style fetch: saved origin, configured token, no explicit URL.
	repo, openErr := git.PlainOpen(dest)
	if openErr != nil {
		t.Fatal(openErr)
	}
	//nolint:errcheck // the TLS server refuses every request
	_ = repo.Fetch(&git.FetchOptions{
		RemoteName: "origin",
		Auth:       &githttp.BasicAuth{Username: "x-access-token", Password: "new-token"},
		Force:      true,
	})
	if got := plainSeen(); len(got) != 0 {
		t.Errorf("a v0.5.0-style fetch reached the plaintext server: %v", got)
	}
}

// TestCloneOrPull_PushurlCredentialIsReported covers F03: go-git keeps a pushurl in
// its own .git/config line, so a scrub that cleans the origin leaves that credential
// on disk. The read-back must see it, say so once, and never claim it was removed.
func TestCloneOrPull_PushurlCredentialIsReported(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, plainSeen := recordingHTTPServer(t)
	tlsURL, _ := recordingTLSServer(t)

	const marker = "pushurl-marker-value"
	pushURL, err := neturl.Parse(plainURL + "/r")
	if err != nil {
		t.Fatal(err)
	}
	pushURL.User = neturl.UserPassword("u-push", marker) //nolint:gosec // G101: fixture credential

	cfgPath := filepath.Join(dest, ".git", "config")
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	lines := strings.Split(string(raw), "\n")
	var rewritten []string
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "url = ") {
			rewritten = append(rewritten, "\turl = "+tlsURL+"/r", "\tpushurl = "+pushURL.String())
			continue
		}
		rewritten = append(rewritten, line)
	}
	if writeErr := os.WriteFile(cfgPath, []byte(strings.Join(rewritten, "\n")), 0o600); writeErr != nil { //nolint:gosec // G703: the test owns t.TempDir()
		t.Fatal(writeErr)
	}

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthToken, Token: "configured-token"},
		slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	for i := 0; i < 3; i++ {
		//nolint:errcheck // the TLS server refuses every request
		_, _ = p.CloneOrPull(context.Background(), tlsURL+"/r", "master", dest)
	}

	out := strings.Join(strings.Split(logs.String(), "\n"), "\n")
	if n := strings.Count(out, "could not remove credentials persisted in .git/config"); n != 1 {
		t.Errorf("credential-left warning logged %d times over three pulls, want 1:\n%s", n, out)
	}
	if strings.Contains(out, "removed credentials persisted in .git/config remote URL") {
		t.Errorf("the pull must not claim the credential was removed:\n%s", out)
	}
	if !strings.Contains(out, "remove it by hand (check pushurl and [url] insteadOf rules)") {
		t.Errorf("the warning should name what to do, got:\n%s", out)
	}
	if strings.Contains(out, marker) || strings.Contains(out, "u-push") {
		t.Errorf("a log line leaked the pushurl credential:\n%s", out)
	}
	if got := plainSeen(); len(got) != 0 {
		t.Errorf("the plaintext server was contacted: %v", got)
	}
}

// TestCloneOrPull_InsteadOfDefeatedScrubIsReported covers the scrub-case read-back:
// when an insteadOf rule makes go-git write the credentialed URL back, the pull must
// report the credential instead of logging that it removed it.
func TestCloneOrPull_InsteadOfDefeatedScrubIsReported(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	cfgPath := filepath.Join(dest, ".git", "config")
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	// The origin and the insteadOf target both carry the credential, so the scrub
	// sees a credential to remove and go-git then writes the original URL back.
	credURL, err := neturl.Parse("https://u-kept:kept-value@kept-host/r") //nolint:gosec // G101: fixture credential
	if err != nil {
		t.Fatal(err)
	}
	target, err := neturl.Parse("https://u-kept:kept-value@rewritten-host/") //nolint:gosec // G101: fixture credential
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	var rewritten []string
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "url = ") {
			rewritten = append(rewritten, "\turl = "+credURL.String())
			continue
		}
		rewritten = append(rewritten, line)
	}
	rewritten = append(rewritten, `[url "`+target.String()+`"]`, "\tinsteadOf = "+credURL.String())
	if writeErr := os.WriteFile(cfgPath, []byte(strings.Join(rewritten, "\n")), 0o600); writeErr != nil { //nolint:gosec // G703: the test owns t.TempDir()
		t.Fatal(writeErr)
	}

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthToken, Token: "configured-token"},
		slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // nothing listens on those hosts
	_, _ = p.CloneOrPull(context.Background(), "https://configured-host/r", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "could not remove credentials persisted in .git/config") {
		t.Errorf("expected the credential warning, got:\n%s", out)
	}
	if strings.Contains(out, "removed credentials persisted in .git/config remote URL") {
		t.Errorf("the pull must not claim the credential was removed:\n%s", out)
	}
	if strings.Contains(out, "kept-value") {
		t.Errorf("a log line leaked the credential:\n%s", out)
	}
}

// TestCloneOrPull_ReplaceAdviceAppearsOnce pins the advice routing: a saved http://
// credential whose origin also moved, with a plaintext configured URL, logs the
// ignoring-credentials line with the replace advice and the short override warning
// without it — once each, so the advice is never doubled.
func TestCloneOrPull_ReplaceAdviceAppearsOnce(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	plainURL, _ := recordingHTTPServer(t)
	savedURL, err := neturl.Parse(plainURL + "/old")
	if err != nil {
		t.Fatal(err)
	}
	savedURL.User = neturl.UserPassword("u-moved", "moved-value") //nolint:gosec // G101: fixture credential
	setOrigin(t, dest, savedURL.String())

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthNone}, slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	// The configured URL differs from the saved one apart from its userinfo, and is
	// plaintext too, so both the ignoring line and the override warning are due.
	//nolint:errcheck // the plaintext server refuses every request
	_, _ = p.CloneOrPull(context.Background(), plainURL+"/new", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "ignoring credentials saved in .git/config") {
		t.Errorf("expected the ignoring-credentials line, got:\n%s", out)
	}
	if !strings.Contains(out, "no longer matches the URL this checkout was cloned from") {
		t.Errorf("expected the override warning, got:\n%s", out)
	}
	if n := strings.Count(out, savedReplaceAdvice); n != 1 {
		t.Errorf("the replace advice appears %d times, want exactly 1:\n%s", n, out)
	}
}

// TestCloneOrPull_InsteadOfTargetCredentialIsReported covers R4-F01: when the
// credential sits only in the insteadOf *target*, no raw url line has it, so the
// pull must find it in go-git's rewritten view — otherwise every pull would log
// "removed credentials" while the secret stayed on disk.
func TestCloneOrPull_InsteadOfTargetCredentialIsReported(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	const marker = "target-marker-value"
	cfgPath := filepath.Join(dest, ".git", "config")
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	lines := strings.Split(string(raw), "\n")
	var rewritten []string
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "url = ") {
			rewritten = append(rewritten, "\turl = short:r")
			continue
		}
		rewritten = append(rewritten, line)
	}
	rewritten = append(rewritten,
		`[url "https://u-target:`+marker+`@target-host/"]`,
		"\tinsteadOf = short:")
	if writeErr := os.WriteFile(cfgPath, []byte(strings.Join(rewritten, "\n")), 0o600); writeErr != nil { //nolint:gosec // G703: the test owns t.TempDir()
		t.Fatal(writeErr)
	}

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthToken, Token: "configured-token"},
		slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	for i := 0; i < 3; i++ {
		//nolint:errcheck // nothing listens on that host
		_, _ = p.CloneOrPull(context.Background(), "https://configured-host/r", "master", dest)
	}

	out := logs.String()
	if n := strings.Count(out, "could not remove credentials persisted in .git/config"); n != 1 {
		t.Errorf("credential-left warning logged %d times over three pulls, want 1:\n%s", n, out)
	}
	if strings.Contains(out, "removed credentials persisted in .git/config remote URL") {
		t.Errorf("the pull must not claim the credential was removed:\n%s", out)
	}
	if strings.Contains(out, marker) {
		t.Errorf("a log line leaked the credential:\n%s", out)
	}
}

// TestCloneOrPull_RawCredentialHiddenByInsteadOfIsReported pins the other half of the
// read-back: a credential can sit in a raw url line that go-git's rewritten view shows
// as a clean target, so the raw lines must be read too. Without that half the rewrite
// would log its success line and leave the credential on disk silently.
func TestCloneOrPull_RawCredentialHiddenByInsteadOfIsReported(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dst")
	seedCheckout(t, dest)

	const marker = "hidden-marker-value"
	cfgPath := filepath.Join(dest, ".git", "config")
	raw, readErr := os.ReadFile(cfgPath) //nolint:gosec // test reads its own temp dir
	if readErr != nil {
		t.Fatal(readErr)
	}
	hidden := "https://u-hidden:" + marker + "@hidden-host/r" //nolint:gosec // G101: fixture credential
	lines := strings.Split(string(raw), "\n")
	var rewritten []string
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "url = ") {
			rewritten = append(rewritten, "\turl = http://127.0.0.1:1/plain/r")
			continue
		}
		rewritten = append(rewritten, line)
	}
	// A second remote carries the credential, and a rule rewrites it to a clean
	// target: go-git's view of that remote has no credential, the file still does.
	// The rule belongs to that remote only, so the origin rewrite still applies.
	rewritten = append(rewritten,
		`[remote "upstream"]`,
		"\turl = "+hidden,
		"\tfetch = +refs/heads/*:refs/remotes/upstream/*",
		`[url "https://clean-host/"]`,
		"\tinsteadOf = "+strings.TrimSuffix(hidden, "r"),
	)
	if writeErr := os.WriteFile(cfgPath, []byte(strings.Join(rewritten, "\n")), 0o600); writeErr != nil { //nolint:gosec // G703: the test owns t.TempDir()
		t.Fatal(writeErr)
	}

	logs := &strings.Builder{}
	p, pullerErr := NewPuller(&AuthConfig{Method: AuthToken, Token: "configured-token"},
		slog.New(slog.NewTextHandler(logs, nil)))
	if pullerErr != nil {
		t.Fatal(pullerErr)
	}
	//nolint:errcheck // connection refused by design
	_, _ = p.CloneOrPull(context.Background(), "/tmp/does-not-exist-content-repo", "master", dest)

	out := logs.String()
	if !strings.Contains(out, "replaced the unencrypted URL saved in .git/config") {
		t.Errorf("expected the rewrite to succeed, got:\n%s", out)
	}
	if !strings.Contains(out, "could not remove credentials persisted in .git/config") {
		t.Errorf("expected the credential warning, got:\n%s", out)
	}
	if strings.Contains(out, "removed credentials persisted in .git/config remote URL") {
		t.Errorf("the pull must not claim the credential was removed:\n%s", out)
	}
	if strings.Contains(out, marker) {
		t.Errorf("a log line leaked the credential:\n%s", out)
	}
}
