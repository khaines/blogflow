package main

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/csp"
	"github.com/khaines/blogflow/internal/server"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// cspTestServer wires the real middleware and the real content handlers around a
// Mermaid post, a plain post and a static homepage.
func cspTestServer(t *testing.T, cfg *config.Config) (*server.Server, *handlers.Deps) {
	t.Helper()

	renderer := content.NewRenderer()
	mermaidHTML, err := renderer.RenderString("```mermaid\ngraph TD; A-->B;\n```\n")
	if err != nil {
		t.Fatalf("rendering the Mermaid fixture: %v", err)
	}
	plainHTML, err := renderer.RenderString("plain body\n")
	if err != nil {
		t.Fatalf("rendering the plain fixture: %v", err)
	}

	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	for _, p := range []*content.Post{
		{
			FrontMatter: content.FrontMatter{Title: "Diagram", Date: time.Now(), Tags: []string{"a"}},
			Slug:        "diagram",
			Content:     template.HTML(mermaidHTML), //nolint:gosec // rendered by the production pipeline
		},
		{
			FrontMatter: content.FrontMatter{Title: "Plain", Date: time.Now(), Tags: []string{"a"}},
			Slug:        "plain",
			Content:     template.HTML(plainHTML), //nolint:gosec // rendered by the production pipeline
		},
	} {
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[p.Slug] = p
		idx.ByTag["a"] = append(idx.ByTag["a"], p)
	}

	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head><title>{{.Site.Title}}</title></head><body>{{block "content" .}}{{end}}</body></html>`),
		},
		"templates/post.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}{{.Post.Content}}{{end}}`),
		},
		"templates/list.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}list{{end}}`),
		},
		"templates/404.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}not found{{end}}`),
		},
	})
	if err != nil {
		t.Fatalf("creating theme engine: %v", err)
	}

	deps := handlers.NewDeps(cfg, idx, eng)
	deps.Overlay = fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<p>homepage</p>`)},
	}

	var quiet bytes.Buffer
	s := server.New(cfg, slog.New(slog.NewTextHandler(&quiet, nil)))
	s.RegisterRoutes(server.RouteOptions{
		HomeHandler:      handlers.HomeHandler(deps),
		ListHandler:      handlers.ListHandler(deps),
		PostsListHandler: handlers.PostsListHandler(deps),
		PostHandler:      handlers.PostHandler(deps),
		PageHandler:      handlers.PageHandler(deps),
		TagHandler:       handlers.TagHandler(deps),
		SitemapHandler:   handlers.NewSitemapHandler(deps).ServeHTTP,
	})
	return s, deps
}

// serveOn starts the server, which binds the port cfg carried into New, and
// returns the base URL. The test drives the real listener rather than a test-only
// accessor, so it exercises the same handler chain main serves.
func serveOn(t *testing.T, s *server.Server, port int) string {
	t.Helper()
	go func() { _ = s.Start() }()
	select {
	case <-s.Ready():
	case <-time.After(30 * time.Second):
		t.Fatal("the server did not become ready")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return "http://127.0.0.1:" + strconv.Itoa(port)
}

func cspOf(t *testing.T, base, path string) string {
	t.Helper()
	resp, err := http.Get(base + path) //nolint:noctx // test client
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Header.Get("Content-Security-Policy")
}

// The Content-Security-Policy is fixed at startup. A reload that narrows
// server.csp.*, or that flips site.base_url to https://, cannot change it for
// some response shapes and not others: every shape keeps the startup policy, the
// reload itself still applies, and the one warning says why.
//
// The test goes through the real reload handler main registers, because that is
// where the warning and deps.SetConfig live.
func TestCSPReload_AllShapesKeepTheStartupPolicy(t *testing.T) {
	cfg := config.Default()
	cfg.Site.Homepage = "static:index.html"
	cfg.Feed.Enabled = false
	cfg.Sync.Strategy = "watch"
	cfg.Site.Title = "Startup"

	port := freePort(t)
	cfg.Server.Port = port
	s, deps := cspTestServer(t, cfg)
	base := serveOn(t, s, port)

	startupStatic := csp.Policy(cfg, csp.StaticPage)
	startupInline := csp.Policy(cfg, csp.InlineStyles)
	startupStrict := csp.Policy(cfg, csp.Strict)

	// Narrow every list, and flip base_url to https so the policy would also gain
	// upgrade-insecure-requests. Both are values the policy reads.
	narrowed := *cfg
	narrowed.Site.Title = "Reloaded"
	narrowed.Site.BaseURL = "https://blog.example.com"
	narrowed.Server.CSP.ImgSrc = []string{"'self'"}
	narrowed.Server.CSP.FontSrc = []string{"'self'"}

	narrowedStrict := csp.Policy(&narrowed, csp.Strict)
	if narrowedStrict == startupStrict {
		t.Fatal("the narrowed configuration must produce a different policy, or this test proves nothing")
	}

	var logs bytes.Buffer
	handler := newReloadHandler(deps.SetConfig, "", "main", "", "",
		startupServerConfigFrom(cfg), slog.New(slog.NewTextHandler(&logs, nil)))
	handler(&narrowed)

	// The reload itself still applies.
	if got := deps.LoadConfig().Site.Title; got != "Reloaded" {
		t.Fatalf("the reload did not reach the handlers (title %q), so the assertions below would be vacuous", got)
	}

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/posts/plain", startupStrict},
		{"/posts/diagram", startupInline},
		{"/posts", startupStrict},
		{"/tags/a", startupStrict},
		{"/", startupStatic},
	} {
		if got := cspOf(t, base, tc.path); got != tc.want {
			t.Errorf("%s after the reload:\n  %s\nwant the startup policy\n  %s", tc.path, got, tc.want)
		}
	}

	want := fmt.Sprintf("%s running_csp=%q config_csp=%q", warnLine(slog.LevelWarn, cspDriftMessage), startupStrict, narrowedStrict)
	if got := countWholeLines(logs.String(), want); got != 1 {
		t.Errorf("the drift warning appears %d times, want 1:\n  %s\nlog:\n%s", got, want, logs.String())
	}
}

// warnLine renders the prefix slog writes for a WARN record, so a whole-line
// comparison can include the message unchanged.
func warnLine(level slog.Level, msg string) string {
	return fmt.Sprintf("level=%s msg=%q", level, msg)
}

// The same check end to end: the real binary, a real content reload, and the
// three response shapes plus the warning as an operator sees them.
func TestMainKeepsTheCSPAcrossAReload(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	contentDir := filepath.Join(root, "content")
	postsDir := filepath.Join(contentDir, "posts")
	for _, dir := range []string{configDir, contentDir, postsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}
	cspBlock := "  csp:\n    img_src: [\"'self'\"]\n    font_src: [\"'self'\"]\n"
	siteYAML := func(port int, csp string) string {
		return "site:\n  title: \"Startup\"\n  base_url: \"http://127.0.0.1:" + strconv.Itoa(port) +
			"\"\n  homepage: \"static:index.html\"\nserver:\n" + csp + "sync:\n  strategy: watch\n"
	}
	writeSiteAtomic(t, configDir, siteYAML(8080, ""))
	if err := os.WriteFile(filepath.Join(contentDir, "index.html"), []byte("<p>home</p>"), 0o600); err != nil {
		t.Fatalf("writing the homepage: %v", err)
	}
	writePost(t, postsDir, "plain")
	if err := os.WriteFile(filepath.Join(postsDir, "diagram.md"),
		[]byte("---\ntitle: Diagram\nslug: diagram\ndate: 2026-01-05\ntags: [\"a\"]\ndraft: false\n---\n\n```mermaid\ngraph TD; A-->B;\n```\n"), 0o600); err != nil {
		t.Fatalf("writing the Mermaid post: %v", err)
	}

	var (
		stderr *lockedBuffer
		waiter *procWaiter
		port   int
	)
	for attempt := 1; ; attempt++ {
		port = freePort(t)
		writeSiteAtomic(t, configDir, siteYAML(port, ""))
		//nolint:gosec // G204: the binary was built by this test a few lines above
		cmd := exec.Command(bin, "--content", contentDir, "--config", configDir, "--port", strconv.Itoa(port))
		cmd.Env = envWithout(os.Environ(), "BLOGFLOW_", "OTEL_")
		stderr = &lockedBuffer{}
		cmd.Stdout = stderr
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting the binary: %v", err)
		}
		waiter = startWaiter(cmd)
		attemptCmd, attemptWaiter := cmd, waiter
		t.Cleanup(func() {
			_ = attemptCmd.Process.Signal(os.Interrupt)
			if !attemptWaiter.wait(10 * time.Second) {
				_ = attemptCmd.Process.Kill()
				attemptWaiter.wait(10 * time.Second)
			}
		})

		deadline := time.Now().Add(30 * time.Second)
		retry := false
		for time.Now().Before(deadline) {
			if strings.Contains(stderr.String(), "address already in use") {
				retry = true
				break
			}
			if strings.Contains(stderr.String(), `msg="server ready"`) {
				break
			}
			if waiter.exited() {
				t.Fatalf("the process exited before it was ready (attempt %d, err=%v)\nlog:\n%s", attempt, waiter.err, stderr.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !retry {
			if !strings.Contains(stderr.String(), `msg="server ready"`) {
				t.Fatalf("timed out waiting for the server (attempt %d)\nlog:\n%s", attempt, stderr.String())
			}
			break
		}
		if attempt >= 5 {
			t.Fatalf("could not bind a free port after %d attempts\nlog:\n%s", attempt, stderr.String())
		}
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	fetch := func(path string) string {
		t.Helper()
		resp, err := http.Get(base + path) //nolint:noctx // test client
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.Header.Get("Content-Security-Policy")
	}

	shapes := []string{"/posts/plain", "/posts/diagram", "/"}
	before := make(map[string]string, len(shapes))
	for _, p := range shapes {
		before[p] = fetch(p)
		if before[p] == "" {
			t.Fatalf("%s carried no policy before the reload", p)
		}
	}

	// Narrow both lists, then publish content so the sync reloads the config.
	writeSiteAtomic(t, configDir, siteYAML(port, cspBlock))
	writePost(t, postsDir, "second")

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(stderr.String(), cspDriftMessage) {
			break
		}
		if waiter.exited() {
			t.Fatalf("the process exited while waiting for the warning\nlog:\n%s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	out := stderr.String()
	if got := strings.Count(out, cspDriftMessage); got != 1 {
		t.Fatalf("the drift warning appears %d times, want exactly 1\nlog:\n%s", got, out)
	}

	for _, p := range shapes {
		if got := fetch(p); got != before[p] {
			t.Errorf("%s changed after the reload:\n  %s\nwant\n  %s", p, got, before[p])
		}
	}

	if got := strings.Count(out, `msg="content security policy"`); got != 1 {
		t.Errorf(`the startup line appears %d times across the run, want exactly 1`+"\nlog:\n%s", got, out)
	}
}
