package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// logTimePrefix matches the leading "time=… " that slog's text handler puts in
// front of every line, so the rest of a line can be compared exactly.
var logTimePrefix = regexp.MustCompile(`^time=\S+ `)

// wholeLines returns every logged line with the timestamp removed.
func wholeLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		lines = append(lines, logTimePrefix.ReplaceAllString(line, ""))
	}
	return lines
}

// countWholeLines counts the lines equal to want.
func countWholeLines(out, want string) int {
	n := 0
	for _, line := range wholeLines(out) {
		if line == want {
			n++
		}
	}
	return n
}

// runningTimeoutsFor builds the value a process would have bound at startup.
func runningTimeoutsFor(read, write, idle time.Duration) startupServerConfig {
	cfg := config.Default()
	cfg.Server.ReadTimeout = read
	cfg.Server.WriteTimeout = write
	cfg.Server.IdleTimeout = idle
	return startupServerConfigFrom(cfg)
}

// withTimeouts returns a config whose three timeouts are set, so a reload can
// change any one of them independently.
func withTimeouts(read, write, idle time.Duration) *config.Config {
	cfg := config.Default()
	cfg.Server.ReadTimeout = read
	cfg.Server.WriteTimeout = write
	cfg.Server.IdleTimeout = idle
	return cfg
}

func driftLogger() (*bytes.Buffer, *slog.Logger) {
	var buf bytes.Buffer
	return &buf, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// The running values are 6s/11s/30s; a reload that changes all three reports one
// whole line per field, naming the running and the configured value. #326
func TestReloadHandler_WarnsOncePerChangedTimeout(t *testing.T) {
	logs, logger := driftLogger()
	handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "",
		runningTimeoutsFor(6*time.Second, 11*time.Second, 30*time.Second), logger)

	handler(withTimeouts(40*time.Second, 45*time.Second, 1*time.Second))

	for _, want := range []string{
		`level=WARN msg="server.read_timeout change ignored until restart — server timeouts are fixed at startup" running_read_timeout=6s config_read_timeout=40s`,
		`level=WARN msg="server.write_timeout change ignored until restart — server timeouts are fixed at startup" running_write_timeout=11s config_write_timeout=45s`,
		`level=WARN msg="server.idle_timeout change ignored until restart — server timeouts are fixed at startup" running_idle_timeout=30s config_idle_timeout=1s`,
	} {
		if got := countWholeLines(logs.String(), want); got != 1 {
			t.Errorf("whole line appears %d times, want 1:\n%s\nlog:\n%s", got, want, logs.String())
		}
	}
	if got := strings.Count(logs.String(), "change ignored until restart"); got != 3 {
		t.Errorf("drift warnings = %d, want 3 (one per changed field)\n%s", got, logs.String())
	}
}

// The same configured value reported twice is one line: a sync that reloads the
// config repeatedly must not repeat the warning. #326
func TestReloadHandler_SameTimeoutReportedOnce(t *testing.T) {
	logs, logger := driftLogger()
	handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "",
		runningTimeoutsFor(6*time.Second, 11*time.Second, 30*time.Second), logger)

	drifted := withTimeouts(6*time.Second, 11*time.Second, 45*time.Second)
	handler(drifted)
	handler(drifted)
	handler(drifted)

	if got := strings.Count(logs.String(), "change ignored until restart"); got != 1 {
		t.Errorf("drift warnings = %d, want 1\n%s", got, logs.String())
	}
}

// A reload that leaves the three values alone says nothing. #326
func TestReloadHandler_NoWarningWhenTimeoutsUnchanged(t *testing.T) {
	logs, logger := driftLogger()
	handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "",
		runningTimeoutsFor(6*time.Second, 11*time.Second, 30*time.Second), logger)

	handler(withTimeouts(6*time.Second, 11*time.Second, 30*time.Second))
	handler(withTimeouts(6*time.Second, 11*time.Second, 30*time.Second))

	if got := strings.Count(logs.String(), "change ignored until restart"); got != 0 {
		t.Errorf("drift warnings = %d, want 0 for unchanged timeouts\n%s", got, logs.String())
	}
}

// The warner keeps only the last value it reported per field, so a timeout that
// goes away, comes back to the running value and goes away again is reported
// twice. #326
func TestReloadHandler_TimeoutReturningToRunningValueReportsAgain(t *testing.T) {
	logs, logger := driftLogger()
	handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "",
		runningTimeoutsFor(6*time.Second, 11*time.Second, 30*time.Second), logger)

	handler(withTimeouts(6*time.Second, 11*time.Second, 45*time.Second)) // A -> B, report
	handler(withTimeouts(6*time.Second, 11*time.Second, 30*time.Second)) // B -> A, nothing
	handler(withTimeouts(6*time.Second, 11*time.Second, 45*time.Second)) // A -> B, report again
	handler(withTimeouts(6*time.Second, 11*time.Second, 30*time.Second)) // B -> A, nothing

	want := `level=WARN msg="server.idle_timeout change ignored until restart — server timeouts are fixed at startup" running_idle_timeout=30s config_idle_timeout=45s`
	if got := countWholeLines(logs.String(), want); got != 2 {
		t.Errorf("idle drift line appears %d times, want exactly 2 (A->B->A->B)\nlog:\n%s", got, logs.String())
	}
	if got := strings.Count(logs.String(), "change ignored until restart"); got != 2 {
		t.Errorf("drift warnings = %d, want 2\n%s", got, logs.String())
	}
}

// Two different configured values are two lines, and repeating the second one is
// not a third: the warner remembers the last value it reported for the field. #326
func TestReloadHandler_DistinctValuesEachReportedOnce(t *testing.T) {
	logs, logger := driftLogger()
	handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "",
		runningTimeoutsFor(6*time.Second, 11*time.Second, 30*time.Second), logger)

	handler(withTimeouts(6*time.Second, 11*time.Second, 45*time.Second)) // B
	handler(withTimeouts(6*time.Second, 11*time.Second, 60*time.Second)) // C
	handler(withTimeouts(6*time.Second, 11*time.Second, 60*time.Second)) // C again

	for _, want := range []string{
		`level=WARN msg="server.idle_timeout change ignored until restart — server timeouts are fixed at startup" running_idle_timeout=30s config_idle_timeout=45s`,
		`level=WARN msg="server.idle_timeout change ignored until restart — server timeouts are fixed at startup" running_idle_timeout=30s config_idle_timeout=1m0s`,
	} {
		if got := countWholeLines(logs.String(), want); got != 1 {
			t.Errorf("whole line appears %d times, want 1:\n%s\nlog:\n%s", got, want, logs.String())
		}
	}
	if got := strings.Count(logs.String(), "change ignored until restart"); got != 2 {
		t.Errorf("drift warnings = %d, want 2 (B and C, C only once)\n%s", got, logs.String())
	}
}

// runningServerFor builds the startup value a process would have read.
func runningServerFor(metricsPublic, privateHealth bool) startupServerConfig {
	cfg := config.Default()
	cfg.Server.MetricsPublic = metricsPublic
	cfg.Server.PrivateHealth = privateHealth
	if privateHealth {
		// private_health requires an ops port; without it a reload would be
		// refused by config validation and never reach the handler.
		cfg.Server.OpsPort = 9090
	}
	return startupServerConfigFrom(cfg)
}

// withExposure returns a reload config carrying the two exposure flags.
func withExposure(metricsPublic, privateHealth bool) *config.Config {
	cfg := config.Default()
	cfg.Server.MetricsPublic = metricsPublic
	cfg.Server.PrivateHealth = privateHealth
	if privateHealth {
		cfg.Server.OpsPort = 9090
	}
	return cfg
}

// metricsDriftLine and healthDriftLine are the two whole lines the warner must
// emit, with the running and configured values substituted. #355
func metricsDriftLine(running, configured bool) string {
	return fmt.Sprintf(`level=WARN msg="server.metrics_public change ignored until restart — /metrics exposure is fixed at startup" running_metrics_public=%t config_metrics_public=%t`, running, configured)
}

func healthDriftLine(running, configured bool) string {
	return fmt.Sprintf(`level=WARN msg="server.private_health change ignored until restart — health endpoint exposure is fixed at startup" running_private_health=%t config_private_health=%t`, running, configured)
}

// A reload that changes metrics_public or private_health says so, once per
// value, and forgets a value that returns to the running one — the same rule the
// three timeouts follow. Searching a config that reloads on every sync must not
// repeat the warning. #355
func TestReloadHandler_WarnsOnExposureDrift(t *testing.T) {
	tests := []struct {
		name        string
		running     startupServerConfig
		reloads     []*config.Config
		wantMetrics int
		wantHealth  int
		wantLine    []string
	}{
		{
			name:        "metrics_public turned off is reported",
			running:     runningServerFor(true, false),
			reloads:     []*config.Config{withExposure(false, false)},
			wantMetrics: 1,
			wantLine:    []string{metricsDriftLine(true, false)},
		},
		{
			name:        "metrics_public turned on is reported",
			running:     runningServerFor(false, false),
			reloads:     []*config.Config{withExposure(true, false)},
			wantMetrics: 1,
			wantLine:    []string{metricsDriftLine(false, true)},
		},
		{
			name:        "repeated reloads of the same value report once",
			running:     runningServerFor(true, false),
			reloads:     []*config.Config{withExposure(false, false), withExposure(false, false), withExposure(false, false)},
			wantMetrics: 1,
			wantLine:    []string{metricsDriftLine(true, false)},
		},
		{
			name:        "a value that returns to the running one is reported again when it changes away",
			running:     runningServerFor(true, false),
			reloads:     []*config.Config{withExposure(false, false), withExposure(true, false), withExposure(false, false)},
			wantMetrics: 2,
			wantLine:    []string{metricsDriftLine(true, false)},
		},
		{
			name:        "unchanged values say nothing",
			running:     runningServerFor(true, false),
			reloads:     []*config.Config{withExposure(true, false), withExposure(true, false)},
			wantMetrics: 0,
		},
		{
			name:       "private_health turned on is reported",
			running:    runningServerFor(false, false),
			reloads:    []*config.Config{withExposure(false, true)},
			wantHealth: 1,
			wantLine:   []string{healthDriftLine(false, true)},
		},
		{
			name:       "private_health turned off is reported",
			running:    runningServerFor(false, true),
			reloads:    []*config.Config{withExposure(false, false)},
			wantHealth: 1,
			wantLine:   []string{healthDriftLine(true, false)},
		},
		{
			name:       "repeated private_health reloads report once",
			running:    runningServerFor(false, true),
			reloads:    []*config.Config{withExposure(false, false), withExposure(false, false)},
			wantHealth: 1,
			wantLine:   []string{healthDriftLine(true, false)},
		},
		{
			name:        "an exposure change and a timeout change are reported separately",
			running:     startupServerConfigFrom(changedIdleAndExposure(30*time.Second, true)),
			reloads:     []*config.Config{changedIdleAndExposure(45*time.Second, false)},
			wantMetrics: 1,
			wantLine: []string{
				metricsDriftLine(true, false),
				`level=WARN msg="server.idle_timeout change ignored until restart — server timeouts are fixed at startup" running_idle_timeout=30s config_idle_timeout=45s`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs, logger := driftLogger()
			handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "", tt.running, logger)
			for _, cfg := range tt.reloads {
				handler(cfg)
			}
			if got := strings.Count(logs.String(), "server.metrics_public change ignored"); got != tt.wantMetrics {
				t.Errorf("metrics_public warnings = %d, want %d\nlog:\n%s", got, tt.wantMetrics, logs.String())
			}
			if got := strings.Count(logs.String(), "server.private_health change ignored"); got != tt.wantHealth {
				t.Errorf("private_health warnings = %d, want %d\nlog:\n%s", got, tt.wantHealth, logs.String())
			}
			for _, want := range tt.wantLine {
				if got := countWholeLines(logs.String(), want); got < 1 {
					t.Errorf("whole line missing (%d times):\n%s\nlog:\n%s", got, want, logs.String())
				}
			}
		})
	}
}

// changedIdleAndExposure returns a reload config with the idle timeout and
// metrics_public changed from the values the test process started with.
func changedIdleAndExposure(idle time.Duration, metricsPublic bool) *config.Config {
	cfg := withExposure(metricsPublic, false)
	cfg.Server.IdleTimeout = idle
	return cfg
}

// lockedBuffer is a bytes.Buffer safe to write from the exec goroutine while the
// test reads it: the suite runs with -race.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// procWaiter reports the child's exit without blocking the test.
type procWaiter struct {
	done chan struct{}
	err  error
}

func startWaiter(cmd *exec.Cmd) *procWaiter {
	w := &procWaiter{done: make(chan struct{})}
	go func() {
		w.err = cmd.Wait()
		close(w.done)
	}()
	return w
}

func (w *procWaiter) exited() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *procWaiter) wait(d time.Duration) bool {
	select {
	case <-w.done:
		return true
	case <-time.After(d):
		return false
	}
}

// freePort reserves a port and releases it: the server cannot be told to bind :0
// (an explicit port of 0 means the default 8080).
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

// envWithout returns the environment without the variables starting with any of
// the given prefixes, so an inherited BLOGFLOW_* or OTEL_* setting cannot change
// what this test starts.
func envWithout(env []string, prefixes ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		keep := true
		for _, prefix := range prefixes {
			if strings.HasPrefix(kv, prefix) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

// writeSiteAtomic writes site.yaml by rename, the way an editor or a ConfigMap
// update replaces it.
func writeSiteAtomic(t *testing.T, dir, body string) {
	t.Helper()
	tmp := filepath.Join(dir, "site.yaml.tmp")
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		t.Fatalf("writing %s: %v", tmp, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "site.yaml")); err != nil {
		t.Fatalf("renaming site.yaml: %v", err)
	}
}

func writePost(t *testing.T, dir, slug string) {
	t.Helper()
	path := filepath.Join(dir, slug+".md")
	body := fmt.Sprintf("---\ntitle: %s\nslug: %s\ndate: 2026-01-0%s\ntags: [\"a\"]\ndraft: false\n---\nbody\n", slug, slug, strconv.Itoa(len(slug)%9+1))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// TestMainLogsServerTimeoutsOnceAcrossAReload runs the real binary and checks the
// two observability promises end to end: the startup line is emitted once, with
// the values the listeners bound (the env override included), and a content
// reload that changes a timeout warns once without re-announcing the timeouts.
//
// The reloads are driven the way a deployment drives them: replace site.yaml,
// then publish content. Nothing here asserts how many times a sync reloads.
func TestMainLogsServerTimeoutsOnceAcrossAReload(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	contentDir := filepath.Join(root, "content")
	postsDir := filepath.Join(contentDir, "posts")
	themeDir := filepath.Join(root, "theme")
	for _, dir := range []string{configDir, contentDir, postsDir, themeDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}
	writeSiteAtomic(t, configDir, "server:\n  read_timeout: \"5s\"\n  write_timeout: \"11s\"\n  idle_timeout: \"30s\"\n")
	writePost(t, postsDir, "first")

	// An occupied port is possible between freePort releasing it and the child
	// binding it; retry on the error instead of failing the test.
	var (
		stderr *lockedBuffer
		waiter *procWaiter
	)
	for attempt := 1; ; attempt++ {
		port := freePort(t)
		//nolint:gosec // G204: the binary was built by this test a few lines above
		cmd := exec.Command(bin,
			"--content", contentDir,
			"--config", configDir,
			"--theme", themeDir,
			"--port", strconv.Itoa(port),
		)
		// The env override wins over site.yaml for the read timeout, so the
		// startup line shows 7s while the file says 5s.
		cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"), "BLOGFLOW_SERVER_READ_TIMEOUT=7s")
		stderr = &lockedBuffer{}
		cmd.Stdout = stderr
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting the binary: %v", err)
		}
		waiter = startWaiter(cmd)
		// Capture this attempt's process and waiter: the loop variable is
		// replaced on a retry, and the cleanup must still stop the process it
		// started, not whichever one the loop reached last.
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
				t.Fatalf("process exited before it was ready (attempt %d, err=%v)\nlog:\n%s", attempt, waiter.err, stderr.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !retry {
			if !strings.Contains(stderr.String(), `msg="server ready"`) {
				t.Fatalf("timed out waiting for the server to be ready (attempt %d)\nlog:\n%s", attempt, stderr.String())
			}
			break
		}
		if attempt >= 5 {
			t.Fatalf("could not bind a free port after %d attempts\nlog:\n%s", attempt, stderr.String())
		}
	}

	waitForLog := func(what string, cond func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			out := stderr.String()
			if cond(out) {
				return
			}
			if waiter.exited() {
				t.Fatalf("process exited while waiting for %s (err=%v)\nlog:\n%s", what, waiter.err, out)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s\nlog:\n%s", what, stderr.String())
	}

	startupLine := `level=INFO msg="server timeouts effective" read_timeout=7s write_timeout=11s idle_timeout=30s minimum=1s`
	if got := countWholeLines(stderr.String(), startupLine); got != 1 {
		t.Fatalf("startup line appears %d times before any reload, want 1:\n%s\nlog:\n%s", got, startupLine, stderr.String())
	}

	// Reload 1: change the file's read and idle timeouts, then publish a post.
	writeSiteAtomic(t, configDir, "server:\n  read_timeout: \"40s\"\n  write_timeout: \"11s\"\n  idle_timeout: \"45s\"\n")
	writePost(t, postsDir, "second")
	waitForLog("the idle_timeout drift warning", func(out string) bool {
		return strings.Contains(out, "config_idle_timeout=45s")
	})

	// Reload 2 must start from a settled log: the drift warning is logged during
	// the config reload and "content reloaded" at the end of the same reload, so
	// counting before that line arrives would let reload 1 satisfy the next wait.
	waitForLog("the content reload that carried the drift warning", func(out string) bool {
		warn := strings.Index(out, "config_idle_timeout=45s")
		if warn < 0 {
			return false
		}
		return strings.Contains(out[warn:], "content reloaded")
	})
	before := strings.Count(stderr.String(), "content reloaded")
	writePost(t, postsDir, "third")
	waitForLog("a second content reload", func(out string) bool {
		return strings.Count(out, "content reloaded") > before
	})

	out := stderr.String()
	if got := strings.Count(out, "server timeouts effective"); got != 1 {
		t.Errorf("\"server timeouts effective\" appears %d times across the whole run, want exactly 1\nlog:\n%s", got, out)
	}
	wantDrift := `level=WARN msg="server.idle_timeout change ignored until restart — server timeouts are fixed at startup" running_idle_timeout=30s config_idle_timeout=45s`
	if got := countWholeLines(out, wantDrift); got != 1 {
		t.Errorf("idle drift line appears %d times, want 1:\n%s\nlog:\n%s", got, wantDrift, out)
	}
	for _, field := range []string{"server.read_timeout", "server.write_timeout"} {
		if strings.Contains(out, field+" change ignored until restart") {
			t.Errorf("%s must not drift: the env override still supplies read_timeout=7s and write_timeout is unchanged\nlog:\n%s", field, out)
		}
	}
	// site.yaml has no server.port and --port is not 8080: a restart would still
	// use the flag, so there is nothing to report. #413
	if strings.Contains(out, "server.port change ignored") {
		t.Errorf("the --port value is reported as drift\nlog:\n%s", out)
	}
	if waiter.exited() {
		t.Errorf("the process exited during the reloads (err=%v)\nlog:\n%s", waiter.err, out)
	}
}

// withTrustedProxies returns a config with a trusted-proxy list, so a reload can
// change it while everything else stays put.
func withTrustedProxies(list ...string) *config.Config {
	cfg := config.Default()
	cfg.Server.TrustedProxyCIDRs = list
	return cfg
}

// A reload that changes server.trusted_proxy_cidrs says so, in one whole line,
// because the running process keeps trusting the startup list — including a
// proxy the operator removed. #323
func TestReloadHandler_WarnsOnTrustedProxyDrift(t *testing.T) {
	logs, logger := driftLogger()
	running := startupServerConfigFrom(withTrustedProxies("172.30.0.10/32"))
	handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "", running, logger)

	handler(withTrustedProxies("10.1.0.0/16"))

	want := `level=WARN msg="server.trusted_proxy_cidrs change ignored until restart — a proxy that you removed stays trusted until then" running_trusted_proxy_cidrs=172.30.0.10/32 config_trusted_proxy_cidrs=10.1.0.0/16`
	if got := countWholeLines(logs.String(), want); got != 1 {
		t.Errorf("whole line appears %d times, want 1:\n%s\nlog:\n%s", got, want, logs.String())
	}

	// Removing every entry is a change too, and the message must be readable
	// without an empty field.
	logs.Reset()
	handler(withTrustedProxies())
	want = `level=WARN msg="server.trusted_proxy_cidrs change ignored until restart — a proxy that you removed stays trusted until then" running_trusted_proxy_cidrs=172.30.0.10/32 config_trusted_proxy_cidrs=none`
	if got := countWholeLines(logs.String(), want); got != 1 {
		t.Errorf("whole line appears %d times, want 1:\n%s\nlog:\n%s", got, want, logs.String())
	}
}

// A different spelling of the same list is not a change: the operator must not be
// warned about a restart that would do nothing. #323
func TestReloadHandler_TrustedProxySpellingsStaySilent(t *testing.T) {
	spellings := [][]string{
		{"172.30.0.10/32"},
		{"172.30.0.10"},
		{" 172.30.0.10/32 "},
		{"172.30.0.10/32", "172.30.0.10/32"},
	}
	for _, list := range spellings {
		logs, logger := driftLogger()
		running := startupServerConfigFrom(withTrustedProxies("172.30.0.10/32"))
		handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "", running, logger)

		handler(withTrustedProxies(list...))

		if got := strings.Count(logs.String(), "trusted_proxy_cidrs change ignored"); got != 0 {
			t.Errorf("list %v warned about drift (%d lines); it is the same list\n%s", list, got, logs.String())
		}
	}
}

// nil, an empty list and a list that only holds the same networks are the same
// state: none.
func TestReloadHandler_EmptyTrustedProxyListsStaySilent(t *testing.T) {
	for _, list := range [][]string{nil, {}} {
		logs, logger := driftLogger()
		running := startupServerConfigFrom(config.Default())
		handler := newReloadHandler(func(*config.Config) {}, "", "main", "", "", running, logger)

		handler(withTrustedProxies(list...))

		if got := strings.Count(logs.String(), "trusted_proxy_cidrs change ignored"); got != 0 {
			t.Errorf("list %v warned about drift (%d lines); it is the same list\n%s", list, got, logs.String())
		}
	}
}
