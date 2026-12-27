package gitops

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/cgi" //nolint:gosec // test-only git-http-backend; Go >= 1.6.3 is not affected by httpoxy
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

const testSecret = "SUPERSECRET-token-123"

// failingGitServer returns 500 for every request and records the basic-auth
// credentials of the first request it saw.
func failingGitServer(t *testing.T) (*httptest.Server, func() (string, string, bool)) {
	t.Helper()
	var mu sync.Mutex
	var user, pass string
	var sawAuth, sawRequest bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		// Record only the first request: a failed pull falls back to a
		// re-clone, which must not mask a fetch that sent no auth.
		if !sawRequest {
			sawRequest = true
			user, pass, sawAuth = r.BasicAuth()
		}
		mu.Unlock()
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv, func() (string, string, bool) {
		mu.Lock()
		defer mu.Unlock()
		return user, pass, sawAuth
	}
}

func TestCloneOrPull_EmbeddedCredentialsNotInError(t *testing.T) {
	srv, seen := failingGitServer(t)
	repoURL := strings.Replace(srv.URL, "http://", "http://x-access-token:"+testSecret+"@", 1) + "/o/r.git"

	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.CloneOrPull(context.Background(), repoURL, "main", filepath.Join(t.TempDir(), "dst"))
	if err == nil {
		t.Fatal("expected clone error")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("error leaks credential: %v", err)
	}
	u, pw, ok := seen()
	if !ok || u != "x-access-token" || pw != testSecret {
		t.Fatalf("expected embedded credentials sent as basic auth, got ok=%v user=%q", ok, u)
	}
}

func TestCloneOrPull_ScrubsPersistedRemoteCredentials(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	dest := filepath.Join(t.TempDir(), "dst")

	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
		t.Fatalf("clone: %v", err)
	}

	// Simulate a clone made by an older version that persisted a token.
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := failingGitServer(t)
	leaky := strings.Replace(srv.URL, "http://", "http://u:"+testSecret+"@", 1) + "/o/r.git"
	cfg.Remotes["origin"] = &gitconfig.RemoteConfig{Name: "origin", URLs: []string{leaky}, Fetch: cfg.Remotes["origin"].Fetch}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	// Pull fails against the 500 server and falls back to re-clone, which
	// also fails; neither error may contain the secret.
	_, err = p.CloneOrPull(context.Background(), leaky, "master", dest)
	if err == nil {
		t.Fatal("expected error from failing remote")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("error leaks credential: %v", err)
	}
}

func TestUpdateSavedRemotes(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	dest := filepath.Join(t.TempDir(), "dst")
	repo, err := git.PlainClone(dest, false, &git.CloneOptions{URL: bare})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := repo.Config()
	cfg.Remotes["origin"].URLs = []string{"https://u:" + testSecret + "@example.com/o/r.git"}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	originHasCredential := func() bool {
		after, err := repo.Config()
		if err != nil {
			t.Fatal(err)
		}
		_, auth := splitHTTPCredentials(after.Remotes["origin"].URLs[0])
		return auth != nil
	}
	if !originHasCredential() {
		t.Fatal("credential present before the scrub")
	}
	changed, err := updateSavedRemotes(repo, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected updateSavedRemotes to report a change")
	}
	if originHasCredential() {
		t.Fatal("credential still present after the scrub")
	}
	cfg, _ = repo.Config()
	if got := cfg.Remotes["origin"].URLs[0]; got != "https://example.com/o/r.git" {
		t.Fatalf("remote URL not scrubbed: %q", got)
	}

	// A single-URL origin is rewritten and reports the change.
	cfg.Remotes["origin"].URLs = []string{"http://h/r"}
	cfg.Remotes["upstream"] = &gitconfig.RemoteConfig{Name: "upstream", URLs: []string{"http://u/r"}}
	if serr := repo.SetConfig(cfg); serr != nil {
		t.Fatal(serr)
	}
	changed, err = updateSavedRemotes(repo, "https://h/r", false)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected the origin rewrite to report a change")
	}
	cfg, _ = repo.Config()
	if got := cfg.Remotes["origin"].URLs; len(got) != 1 || got[0] != "https://h/r" {
		t.Fatalf("origin URLs after the rewrite = %v, want one clean URL", got)
	}
	if got := cfg.Remotes["upstream"].URLs[0]; got != "http://u/r" {
		t.Fatalf("another remote was touched: %q", got)
	}

	// A multi-URL origin becomes a single-entry list: go-git reads url and pushurl
	// lines into one slice and writes every entry back as a url line in an order it
	// does not preserve, so keeping the extras lets a *different* URL end up in
	// position 0 -- the one both versions fetch.
	cfg, _ = repo.Config()
	cfg.Remotes["origin"].URLs = []string{"http://h/r", "http://h/second", "http://push/r"}
	if serr := repo.SetConfig(cfg); serr != nil {
		t.Fatal(serr)
	}
	changed, err = updateSavedRemotes(repo, "https://h/r", false)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected the multi-URL rewrite to report a change")
	}
	after, _ := repo.Config()
	if got := after.Remotes["origin"].URLs; len(got) != 1 || got[0] != "https://h/r" {
		t.Fatalf("origin URLs after the rewrite = %v, want exactly [https://h/r]", got)
	}

	// Nothing to do: no change is reported, so the caller logs nothing.
	before, _ := repo.Config()
	changed, err = updateSavedRemotes(repo, "https://h/r", true)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatalf("updateSavedRemotes reported a change for an already-clean origin: %v -> %v",
			before.Remotes["origin"].URLs, after.Remotes["origin"].URLs)
	}
}

func TestRedactError(t *testing.T) {
	base := errors.New(`Get "https://user:` + testSecret + `@host/o/r.git/info/refs": 500`)
	err := redactError(base)
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("not redacted: %v", err)
	}
	if !strings.Contains(err.Error(), "https://[REDACTED]@host/") {
		t.Fatalf("unexpected message: %v", err)
	}
	if !errors.Is(err, base) {
		t.Fatal("redacted error must unwrap to the original")
	}
	if redactError(nil) != nil {
		t.Fatal("redactError(nil) must be nil")
	}
}

func TestSplitHTTPCredentials(t *testing.T) {
	tests := []struct {
		in, wantURL, wantUser, wantPass string
		wantAuth                        bool
	}{
		{"https://github.com/o/r.git", "https://github.com/o/r.git", "", "", false},
		{"https://tok@github.com/o/r.git", "https://github.com/o/r.git", "tok", "", true},
		{"https://u:p@github.com/o/r.git", "https://github.com/o/r.git", "u", "p", true},
		{"https://u:p%40ss@github.com/o/r.git", "https://github.com/o/r.git", "u", "p@ss", true},
		{"HTTP://u:p@example.com/r.git", "http://example.com/r.git", "u", "p", true},
		{"ssh://git@github.com/o/r.git", "ssh://git@github.com/o/r.git", "", "", false},
		{"git@github.com:o/r.git", "git@github.com:o/r.git", "", "", false},
	}
	for _, tt := range tests {
		gotURL, auth := splitHTTPCredentials(tt.in)
		if gotURL != tt.wantURL {
			t.Errorf("splitHTTPCredentials(%q) url = %q, want %q", tt.in, gotURL, tt.wantURL)
		}
		if !tt.wantAuth {
			if auth != nil {
				t.Errorf("splitHTTPCredentials(%q) expected nil auth", tt.in)
			}
			continue
		}
		ba, ok := auth.(*githttp.BasicAuth)
		if !ok {
			t.Fatalf("splitHTTPCredentials(%q) auth = %T, want *http.BasicAuth", tt.in, auth)
		}
		if ba.Username != tt.wantUser || ba.Password != tt.wantPass {
			t.Errorf("splitHTTPCredentials(%q) auth = %q/%q, want %q/%q",
				tt.in, ba.Username, ba.Password, tt.wantUser, tt.wantPass)
		}
	}
}

func TestResolveRemote(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	// No explicit auth: URL credentials become BasicAuth, URL is clean.
	p, err := NewPuller(nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	u, auth := p.resolveRemote("https://u:" + testSecret + "@example.com/o/r.git")
	if u != "https://example.com/o/r.git" {
		t.Fatalf("clone URL = %q, want credentials stripped", u)
	}
	if ba, ok := auth.(*githttp.BasicAuth); !ok || ba.Password != testSecret {
		t.Fatalf("auth = %#v, want BasicAuth carrying the URL password", auth)
	}

	// Explicit auth wins; the conflict is logged once, not per call.
	p, err = NewPuller(&AuthConfig{Method: AuthToken, Token: "explicit"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		u, auth = p.resolveRemote("https://u:" + testSecret + "@example.com/o/r.git")
	}
	if ba, ok := auth.(*githttp.BasicAuth); !ok || ba.Password != "explicit" {
		t.Fatalf("auth = %#v, want explicit token auth", auth)
	}
	if u != "https://example.com/o/r.git" {
		t.Fatalf("clone URL = %q, want credentials stripped", u)
	}
	if n := strings.Count(logs.String(), "ignoring credentials embedded in repo URL"); n != 1 {
		t.Fatalf("conflict warning logged %d times, want 1", n)
	}
	if strings.Contains(logs.String(), testSecret) {
		t.Fatal("logs contain the URL credential")
	}
}

func TestCloneOrPull_PullFetchUsesURLCredentials(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	dest := filepath.Join(t.TempDir(), "dst")

	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
		t.Fatalf("clone: %v", err)
	}

	srv, seen := failingGitServer(t)
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Remotes["origin"].URLs = []string{srv.URL + "/o/r.git"}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	repoURL := strings.Replace(srv.URL, "http://", "http://x-access-token:"+testSecret+"@", 1) + "/o/r.git"
	_, err = p.CloneOrPull(context.Background(), repoURL, "master", dest)
	if err == nil {
		t.Fatal("expected fetch error from failing server")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("error leaks credential: %v", err)
	}
	u, pw, ok := seen()
	if !ok || u != "x-access-token" || pw != testSecret {
		t.Fatalf("fetch did not carry URL credentials as basic auth: ok=%v user=%q", ok, u)
	}
}

// A scheme URL that does not parse must be rejected before go-git, whose
// parse error would echo it.
func TestCloneOrPull_UnparseableURLNotEchoed(t *testing.T) {
	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range ambiguousCredentialURLs {
		_, err := p.CloneOrPull(context.Background(), in, "main", filepath.Join(t.TempDir(), "dst"))
		if !errors.Is(err, errUnparseableRepoURL) {
			t.Errorf("CloneOrPull(%q) err = %v, want errUnparseableRepoURL", in, err)
		}
	}
}

// ambiguousCredentialURLs hold a credential with an unescaped delimiter.
// Some fail to parse; others parse with the secret in the path, query or
// fragment and no userinfo.
var ambiguousCredentialURLs = []string{
	"https://u:pa/ss" + testSecret + "@github.com/o/r.git",
	"https://u:pa ss" + testSecret + "@github.com/o/r.git",
	"https://u:/" + testSecret + "@github.com/o/r.git",
	"https://u:1234/" + testSecret + "@github.com/o/r.git",
	"https://ghp_ab/" + testSecret + "@github.com/o/r.git",
	"https://u:12?" + testSecret + "@github.com/o/r.git",
	"https://u:12#" + testSecret + "@github.com/o/r.git",
	"https://u:p@ss/" + testSecret + "@github.com/o/r.git",
	"https://u:p@ss?" + testSecret + "@github.com/o/r.git",
	"https://u:p@ss#" + testSecret + "@github.com/o/r.git",
	"https://u:p@ss://" + testSecret + "@github.com/o/r.git",
	"https://u:p@ss:/" + testSecret + "@github.com/o/r.git",
	" https://u:1234/" + testSecret + "@github.com/o/r.git",
}

func TestRedactCredentials_AtInPassword(t *testing.T) {
	msg := `Get "https://u:p@ss` + testSecret + `@host/o/r.git/info/refs": 500; see https://docs.example.com/x`
	got := redactCredentials(msg)
	if strings.Contains(got, testSecret) || strings.Contains(got, "ss"+testSecret) {
		t.Fatalf("partial redaction: %q", got)
	}
	if !strings.Contains(got, "https://[REDACTED]@host/o/r.git") || !strings.Contains(got, "https://docs.example.com/x") {
		t.Fatalf("unexpected redaction result: %q", got)
	}
}

func TestRedactCredentials_WhitespaceInPassword(t *testing.T) {
	got := redactCredentials(`Get "https://u:pa ss` + testSecret + `@host/o/r.git/info/refs": 500`)
	if strings.Contains(got, testSecret) {
		t.Fatalf("not redacted: %q", got)
	}
}

func TestRedactCredentials_QueryAndFragment(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{
			"cause after a quoted URL survives",
			`Get "https://h/r?sig=SENT": dial tcp 127.0.0.1:1: connect: connection refused`,
			`Get "https://h/r?[REDACTED]": dial tcp 127.0.0.1:1: connect: connection refused`,
		},
		{
			"go-git's own query", `unexpected requesting "https://h/r/info/refs?service=git-upload-pack" status code: 500`,
			`unexpected requesting "https://h/r/info/refs?[REDACTED]" status code: 500`,
		},
		{"escaped quote", `Get "https://h/r?a=\"SENT": EOF`, `Get "https://h/r?[REDACTED]": EOF`},
		{"escaped character in the path", `Get "https://h/a\\b?sig=SENT": EOF`, `Get "https://h/a\\b?[REDACTED]": EOF`},
		{"fragment", `Get "https://h/r#SENT": EOF`, `Get "https://h/r#[REDACTED]": EOF`},
		{"two quoted URLs", `"https://h/a?s=SENT" then "https://h/b#SENT"`, `"https://h/a?[REDACTED]" then "https://h/b#[REDACTED]"`},
		{"userinfo and query", `Get "https://u:p?SENT@h/r?sig=SENT": EOF`, `Get "https://[REDACTED]": EOF`},
		{"@ in a query without a path", `Get "https://h?u=a@b&sig=SENT": EOF`, `Get "https://[REDACTED]": EOF`},
		{"@ in a fragment without a path", `Get "https://h#a@b\"SENT": EOF`, `Get "https://[REDACTED]": EOF`},
		{"escapes around the mark", `"https://a\\b?c\\d@e&sig=SENT"`, `"https://[REDACTED]"`},
		{"@ in a query after a path", `Get "https://h/r?u=a@b": EOF`, `Get "https://h/r?[REDACTED]": EOF`},
		{"ssh query", `"ssh://h/r?SENT"`, `"ssh://h/r?[REDACTED]"`},
		{"no query on the first line", "at https://h/r\nwhy? SENT", "at https://h/r\nwhy? SENT"},
		{"unquoted, next line kept", "at https://h/r?a=1 SENT\nnext line", "at https://h/r?[REDACTED]\nnext line"},
		{
			"space before the query", `failed to parse Location header "https://l ogin/?sig=SENT"`,
			`failed to parse Location header "https://l ogin/?[REDACTED]"`,
		},
		{"no query", `clone "https://h/r": not found, why? see # 1`, `clone "https://h/r": not found, why? see # 1`},
		{"not a URL", `is this a question? see # 1`, `is this a question? see # 1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactCredentials(tt.in); got != tt.want {
				t.Errorf("redactCredentials(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
}

// A server can redirect to an address that carries a signature, which no check
// of the configured URL sees.
func TestCloneOrPull_RedirectQueryNotInErrorLogOrSpans(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/signed/") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/signed/info/refs?service=git-upload-pack&sig="+testSecret, http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	exp := setupGitopsTestTracer(t)
	logs := &strings.Builder{}
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.CloneOrPull(context.Background(), srv.URL+"/o/r.git", "main", filepath.Join(t.TempDir(), "dst"))
	if err == nil {
		t.Fatal("expected clone error")
	}
	spans := spanText(exp)
	if !strings.Contains(err.Error(), "/signed/info/refs?") || !strings.Contains(spans, "/signed/info/refs?") {
		t.Fatalf("the redirect target is not in the error and the spans, so this test proves nothing: %v", err)
	}
	for where, text := range map[string]string{"error": err.Error(), "log": logs.String(), "spans": spans} {
		if strings.Contains(text, testSecret) {
			t.Errorf("%s holds the signature: %s", where, text)
		}
	}
}

// An older version can have saved a URL with an encoded query over a plaintext
// origin. The pull that follows the correction logs the saved URL.
func TestCloneOrPull_SavedEncodedQueryNotLogged(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	dest := filepath.Join(t.TempDir(), "dst")

	logs := &strings.Builder{}
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
		t.Fatalf("clone: %v", err)
	}
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Remotes["origin"].URLs = []string{"https://h/r%3Faccess_token=" + testSecret}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	logs.Reset()
	exp := setupGitopsTestTracer(t)
	if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !strings.Contains(logs.String(), "persisted=") {
		t.Fatalf("the saved URL was not logged, so this test proves nothing: %s", logs.String())
	}
	if text := logs.String() + spanText(exp); strings.Contains(text, testSecret) {
		t.Errorf("log or spans hold the saved token: %s", text)
	}
}

// lookupHTTPBackend returns git's smart-HTTP CGI backend, or skips the test.
func lookupHTTPBackend() (string, bool) {
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		return "", false
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		return "", false
	}
	return backend, true
}

// httpBackendHandler serves the bare repository through git-http-backend.
func httpBackendHandler(backend, bare string) *cgi.Handler {
	return &cgi.Handler{
		Path: backend,
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Dir(bare), "GIT_HTTP_EXPORT_ALL=1"},
	}
}

// authGitServer serves the bare repo at bare over smart HTTP (via
// git-http-backend) and requires basic auth u/testSecret. It returns the
// repo URL without credentials and a func counting unauthenticated requests.
func authGitServer(t *testing.T, bare string) (string, func() int) {
	t.Helper()
	backend, ok := lookupHTTPBackend()
	if !ok {
		t.Skip("git-http-backend not available")
	}
	var mu sync.Mutex
	rejected := 0
	h := httpBackendHandler(backend, bare)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "u" || p != testSecret {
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

func withCreds(u string) string {
	return strings.Replace(u, "http://", "http://u:"+testSecret+"@", 1)
}

// A clone whose .git/config holds the only credentials (made by another process
// or an older version) must keep syncing over an encrypted transport: they are
// not scrubbed when nothing else is configured, and the checkout survives
// repeated pulls. Moved to TLS by the S1 fix — over plain HTTP the same shape is
// now refused, see TestCloneOrPull_IgnoresPersistedPlaintextCredentials.
func TestCloneOrPull_KeepsOnlyPersistedCredentials(t *testing.T) {
	installTLSHTTPTransport(t)
	repoURL, rejected := authGitTLSServer(t, newBareRepoWithCommit(t))
	dest := filepath.Join(t.TempDir(), "dst")
	if _, err := git.PlainClone(dest, false, &git.CloneOptions{URL: withCredsHTTPS(repoURL)}); err != nil {
		t.Fatalf("seed clone: %v", err)
	}

	var logs strings.Builder
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := p.CloneOrPull(context.Background(), repoURL, "master", dest); err != nil {
			t.Fatalf("pull %d: %v\nlogs:\n%s", i, err, logs.String())
		}
	}
	if n := rejected(); n != 0 {
		t.Fatalf("%d unauthenticated requests; persisted credentials were not used", n)
	}
	if _, err := os.Stat(filepath.Join(dest, ".git")); err != nil {
		t.Fatalf("checkout lost: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dest, ".git", "config")) //nolint:gosec // test reads its own temp dir
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), testSecret) {
		t.Fatal("the only credentials were scrubbed from .git/config")
	}
	if n := strings.Count(logs.String(), "git credentials are stored in .git/config"); n != 1 {
		t.Fatalf("persisted-credentials warning logged %d times, want 1\n%s", n, logs.String())
	}
}

// With credentials configured (here, in the repo URL), credentials persisted
// in any remote are scrubbed, and pulls keep working.
func TestCloneOrPull_PullScrubsPersistedCredentials(t *testing.T) {
	repoURL, rejected := authGitServer(t, newBareRepoWithCommit(t))
	dest := filepath.Join(t.TempDir(), "dst")
	if _, err := git.PlainClone(dest, false, &git.CloneOptions{URL: withCreds(repoURL)}); err != nil {
		t.Fatalf("seed clone: %v", err)
	}

	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := p.CloneOrPull(context.Background(), withCreds(repoURL), "master", dest); err != nil {
			t.Fatalf("pull %d: %v", i, err)
		}
	}
	if n := rejected(); n != 0 {
		t.Fatalf("%d unauthenticated requests", n)
	}
	raw, err := os.ReadFile(filepath.Join(dest, ".git", "config")) //nolint:gosec // test reads its own temp dir
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), testSecret) {
		t.Fatalf(".git/config still contains the credential:\n%s", raw)
	}
	if !strings.Contains(string(raw), repoURL) {
		t.Fatalf(".git/config lost the scrubbed remote URL:\n%s", raw)
	}
}

// A failed .git/config write (e.g. read-only) must not stop the pull, and is
// warned about once, not on every pull.
func TestCloneOrPull_ScrubFailureIsNotFatal(t *testing.T) {
	orig := updateSavedRemotesFn
	updateSavedRemotesFn = func(*git.Repository, string, bool) (bool, error) {
		return false, errors.New("read-only file system")
	}
	t.Cleanup(func() { updateSavedRemotesFn = orig })

	repoURL, _ := authGitServer(t, newBareRepoWithCommit(t))
	dest := filepath.Join(t.TempDir(), "dst")
	var logs strings.Builder
	p, err := NewPuller(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := p.CloneOrPull(context.Background(), withCreds(repoURL), "master", dest); err != nil {
			t.Fatalf("sync %d: %v", i, err)
		}
	}
	if n := strings.Count(logs.String(), "could not remove credentials persisted in .git/config"); n != 1 {
		t.Fatalf("write-failure warning logged %d times, want 1\n%s", n, logs.String())
	}
}

// When persisted credentials are kept (no other auth), go-git errors that
// echo the remote URL must still be redacted.
func TestCloneOrPull_KeptCredentialsNotInError(t *testing.T) {
	bare := newBareRepoWithCommit(t)
	dest := filepath.Join(t.TempDir(), "dst")
	p, err := NewPuller(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CloneOrPull(context.Background(), bare, "master", dest); err != nil {
		t.Fatalf("clone: %v", err)
	}
	repo, err := git.PlainOpen(dest)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := failingGitServer(t)
	cfg.Remotes["origin"].URLs = []string{withCreds(srv.URL) + "/o/r.git"}
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	_, err = p.CloneOrPull(context.Background(), srv.URL+"/o/r.git", "master", dest)
	if err == nil {
		t.Fatal("expected error from failing remote")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("error leaks credential: %v", err)
	}
}
