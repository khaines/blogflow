package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These two tests exercise the two lines main wires for the fixes, as shipped:
// the feed link's router-build value and the readiness wait over both
// listeners. A subprocess test exercises main() as shipped (see
// main_subprocess_test.go), so it catches a dropped or inverted wiring call
// that a helper-level test cannot: the helpers are called correctly by the
// tests themselves, but only main() decides whether they are called at all.
// #502 #508

// startBlogflowMain starts the real binary against cfgDir on the given main
// port, with a clean environment and the given ops-port environment already
// set by the caller. It returns the command, the merged output buffer and a
// waiter. The caller waits for readiness (or exit) and the cleanup stops the
// process.
func startBlogflowMain(t *testing.T, bin, cfgDir, contentDir, port string, extraEnv ...string) (*exec.Cmd, *lockedBuffer, *procWaiter) {
	t.Helper()
	args := []string{"--content", contentDir, "--config", cfgDir, "--port", port}
	//nolint:gosec // G204: the binary was built by this test's package a few lines above
	cmd := exec.Command(bin, args...)
	cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"), extraEnv...)
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	waiter := startWaiter(cmd)
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		if !waiter.wait(10 * time.Second) {
			_ = cmd.Process.Kill()
			waiter.wait(10 * time.Second)
		}
	})
	return cmd, out, waiter
}

// waitForServerReady polls for the "server ready" line, failing fast if the
// process exits first or the deadline passes. It does not return as soon as a
// port answers: the ready line is what main writes only after the wait it is
// testing has completed.
func waitForServerReady(t *testing.T, out *lockedBuffer, waiter *procWaiter) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(out.String(), `msg="server ready"`); {
		if waiter.exited() {
			t.Fatalf("exited before it was ready (%v):\n%s", waiter.err, out.String())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no server ready line:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if waiter.exited() {
		t.Fatalf("the process exited at the ready line (%v):\n%s", waiter.err, out.String())
	}
}

func writeSiteYAML(t *testing.T, cfgDir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cfgDir, "site.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func statusOf(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec // G107: the URL is built from a port this test reserved
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	return resp.StatusCode
}

func bodyOf(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec // G107: the URL is built from a port this test reserved
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return string(b)
}

// TestMainFeedLinkFollowsTheRouter asserts the #502 acceptance criterion
// through the real binary: the feed link in the pages and the /feed.xml route
// agree, in both states, with the production wiring (main calls
// deps.SetFeedEnabled(cfg.Feed.Enabled) before serving). It kills the mutant
// that deletes that line — with the default config the link would be absent
// while the route still served — an inverted line, and a hard-coded true.
func TestMainFeedLinkFollowsTheRouter(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	contentDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(contentDir, "posts"), 0o750); err != nil {
		t.Fatal(err)
	}
	post := "---\ntitle: \"a\"\nslug: \"a\"\ndate: 2026-01-01\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(contentDir, "posts", "a.md"), []byte(post), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("default config: the link is present and /feed.xml serves", func(t *testing.T) {
		cfgDir := t.TempDir()
		writeSiteYAML(t, cfgDir, "site:\n  title: \"T\"\n  base_url: \"http://localhost:8080\"\n")
		port := strconv.Itoa(freePort(t))
		_, out, waiter := startBlogflowMain(t, bin, cfgDir, contentDir, port)
		waitForServerReady(t, out, waiter)

		if body := bodyOf(t, "http://127.0.0.1:"+port+"/"); !strings.Contains(body, `href="/feed.xml"`) {
			t.Errorf("the feed link is absent from / with the default config:\n%s", body)
		}
		if got := statusOf(t, "http://127.0.0.1:"+port+"/feed.xml"); got != http.StatusOK {
			t.Errorf("GET /feed.xml with the default config: %d, want 200", got)
		}
	})

	t.Run("feed.enabled false: the link is absent and /feed.xml is 404", func(t *testing.T) {
		cfgDir := t.TempDir()
		writeSiteYAML(t, cfgDir, "site:\n  title: \"T\"\n  base_url: \"http://localhost:8080\"\nfeed:\n  enabled: false\n")
		port := strconv.Itoa(freePort(t))
		_, out, waiter := startBlogflowMain(t, bin, cfgDir, contentDir, port)
		waitForServerReady(t, out, waiter)

		if body := bodyOf(t, "http://127.0.0.1:"+port+"/"); strings.Contains(body, `href="/feed.xml"`) {
			t.Errorf("the feed link is present on / with feed.enabled false:\n%s", body)
		}
		if got := statusOf(t, "http://127.0.0.1:"+port+"/feed.xml"); got != http.StatusNotFound {
			t.Errorf("GET /feed.xml with feed.enabled false: %d, want 404", got)
		}
	})
}

// TestMainReadyOnlyAfterBothListenersBind asserts the #508 acceptance
// criterion through the real binary: with an ops port, the process reports
// ready only after both listeners are bound, and a failed ops bind exits 1
// before any ready line. It kills the mutant that replaces
// opsReadyCh = srv.OpsReady() with _ = srv.OpsReady(): every start with an ops
// port would then time out and exit 1, and the poll below sees the exit well
// inside the deadline.
func TestMainReadyOnlyAfterBothListenersBind(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	contentDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(contentDir, "posts"), 0o750); err != nil {
		t.Fatal(err)
	}

	// waitForServerReady asserts the ready line and a live process. The strict
	// log order "ops server listening" before "server ready" is deliberately
	// not asserted: StartOps closes opsReadyCh before it writes that line, so
	// the readiness wait can log ready first — a schedule race, not a
	// guarantee. What is deterministic, and what #508 turns on, is that a free
	// ops port yields ready with no timeout and the ops port serves, while a
	// held ops port (the next subtest) yields no ready at all. The mutant that
	// drops the ops-ready wiring is caught by waitForServerReady: the wait then
	// times out and the process exits before any ready line.
	t.Run("ops port free: ready, no timeout, ops port serves", func(t *testing.T) {
		cfgDir := t.TempDir()
		writeSiteYAML(t, cfgDir, "site:\n  title: \"T\"\n  base_url: \"http://localhost:8080\"\n")
		mainPort := strconv.Itoa(freePort(t))
		opsPort := freePort(t)
		_, out, waiter := startBlogflowMain(t, bin, cfgDir, contentDir, mainPort,
			"BLOGFLOW_SERVER_OPS_PORT="+strconv.Itoa(opsPort))
		waitForServerReady(t, out, waiter)

		log := out.String()
		// Do not re-add an assertion that "ops server listening" precedes "server
		// ready": StartOps closes opsReadyCh (internal/server/server.go:423) before
		// it logs that line (server.go:424), so the order is a race, not a guarantee.
		if strings.Contains(log, "server did not become ready within timeout") {
			t.Errorf("the timeout line is present with a free ops port:\n%s", log)
		}
		if got := statusOf(t, "http://127.0.0.1:"+strconv.Itoa(opsPort)+"/healthz"); got != http.StatusOK {
			t.Errorf("GET the ops port /healthz: %d, want 200", got)
		}
	})

	t.Run("ops port held: exit 1 with the ops failure and no ready line", func(t *testing.T) {
		// Hold the exact address the ops listener will bind, so the failure is
		// deterministic rather than a listen-close-reuse race.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Close() }()
		opsPort := probe.Addr().(*net.TCPAddr).Port

		cfgDir := t.TempDir()
		writeSiteYAML(t, cfgDir, "site:\n  title: \"T\"\n  base_url: \"http://localhost:8080\"\n")
		mainPort := strconv.Itoa(freePort(t))
		//nolint:gosec // G204: the binary was built by this test's package above
		cmd := exec.Command(bin, "--content", contentDir, "--config", cfgDir, "--port", mainPort)
		cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"),
			"BLOGFLOW_SERVER_OPS_PORT="+strconv.Itoa(opsPort),
			"BLOGFLOW_SERVER_OPS_HOST=127.0.0.1")
		out, runErr := cmd.CombinedOutput()
		if runErr == nil {
			t.Fatalf("expected a non-zero exit for a held ops port, got success:\n%s", out)
		}
		if code := cmd.ProcessState.ExitCode(); code != 1 {
			t.Errorf("exit code = %d, want 1\n%s", code, out)
		}
		if !strings.Contains(string(out), "ops server failed to start") {
			t.Errorf("output does not name the ops failure:\n%s", out)
		}
		if strings.Contains(string(out), `msg="server ready"`) {
			t.Errorf("the ready line is present before the ops failure:\n%s", out)
		}
	})
}

// TestMainDateFormatWired asserts the #509 acceptance criterion through the
// real binary: main wires the loader's current content.date_format into the
// theme engine, so a non-default layout reaches the rendered page. It kills
// the mutant that drops the WithDateLayout line — an unwired source falls
// back silently, which is the original defect with no error.
func TestMainDateFormatWired(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	contentDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(contentDir, "posts"), 0o750); err != nil {
		t.Fatal(err)
	}
	post := "---\ntitle: \"a\"\nslug: \"a\"\ndate: 2026-03-30\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(contentDir, "posts", "a.md"), []byte(post), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgDir := t.TempDir()
	writeSiteYAML(t, cfgDir, "site:\n  title: \"T\"\n  base_url: \"http://localhost:8080\"\ncontent:\n  date_format: \"2006-01-02\"\n")
	port := strconv.Itoa(freePort(t))
	_, out, waiter := startBlogflowMain(t, bin, cfgDir, contentDir, port)
	waitForServerReady(t, out, waiter)

	body := bodyOf(t, "http://127.0.0.1:"+port+"/posts/a")
	if !strings.Contains(body, `<time datetime="2026-03-30">2026-03-30</time>`) {
		t.Errorf("the configured layout does not reach the page:\n%s", body)
	}
	if strings.Contains(body, "March 30, 2026") {
		t.Errorf("the default layout still prints with a non-default setting:\n%s", body)
	}
}
