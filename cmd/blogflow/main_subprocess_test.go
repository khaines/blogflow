package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// buildBlogflowBinary builds the real command once per test so a subprocess test
// exercises main() as shipped, not a test-only path.
func buildBlogflowBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "blogflow")
	//nolint:gosec // G204: "go" is resolved from PATH and the only variable is the output path
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// TestMainRefusesBadContentRepoFlag: a refused --content-repo must exit non-zero
// and say which flag it refused. That exit is what stalls a bad rollout instead
// of replacing a healthy pod.
//
// What this does NOT cover, and what the comments in repooverride.go say: the
// bootstrap credential refusal's exit is not exercised through main (the guard is
// unreachable from a validated configuration), and neither is the rest of main's
// flag plumbing. The config-reload registration is exercised by
// TestMainLogsServerTimeoutsOnceAcrossAReload.
func TestMainRefusesBadContentRepoFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	cfgDir := t.TempDir()
	site := "site:\n  title: \"T\"\n  base_url: \"http://localhost:8080\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "site.yaml"), []byte(site), 0o600); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G204: the binary was built by this test a few lines above
	cmd := exec.Command(bin,
		"--content", filepath.Join(t.TempDir(), "content"),
		"--config", cfgDir,
		"--content-repo", "http://127.0.0.1:1/content.git",
		"--port", "0",
	)
	cmd.Env = append(os.Environ(),
		"BLOGFLOW_GIT_TOKEN=", "BLOGFLOW_GIT_TOKEN_FILE=", "BLOGFLOW_GIT_SSH_KEY=",
		"BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected a non-zero exit for a refused --content-repo, got success:\n%s", out)
	}
	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit code = %d, want 1\n%s", code, out)
	}
	if !strings.Contains(string(out), "invalid --content-repo value") {
		t.Errorf("output does not name the flag:\n%s", out)
	}
}

// TestMainRefusesArgumentsThatAreNotFlags: an argument that flag.Parse stops at
// exits 2 before telemetry starts (the bad OTLP protocol would exit 1), and the
// output names its position, never its text. #407
func TestMainRefusesArgumentsThatAreNotFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	dir := t.TempDir()
	url := "https://user:TOKEN@git.example/x.git" //nolint:gosec // G101: a fake credential that the output must not repeat
	env := []string{"OTEL_TRACES_EXPORTER=otlp", "OTEL_EXPORTER_OTLP_PROTOCOL=bogus"}

	for _, row := range []struct {
		name     string
		args     []string
		position int
	}{
		{"serve before the flags", []string{"serve", "--content", dir}, 1},
		{"one trailing URL", []string{"--content", dir, url}, 3},
		{"value after a boolean flag", []string{"--dev", "true", "--content-repo", url}, 2},
		{"empty argument", []string{"--content", dir, ""}, 3},
	} {
		t.Run(row.name, func(t *testing.T) {
			code, out, _, _ := sidecarRunColdStart(t, bin, dir, row.args, env)
			if code != 2 {
				t.Errorf("exit code = %d, want 2\n%s", code, out)
			}
			if want := fmt.Sprintf("unexpected argument %d after", row.position); !strings.Contains(out, want) {
				t.Errorf("output does not contain %q:\n%s", want, out)
			}
			if strings.Contains(out, "TOKEN") || strings.Contains(out, "git.example") {
				t.Errorf("output repeats part of an argument:\n%s", out)
			}
		})
	}
}

// TestMainServesADeliverySignedWithTheFileSecret: the secret comes from the file
// BLOGFLOW_WEBHOOK_SECRET_FILE names, and the file wins over the variable. #327
func TestMainServesADeliverySignedWithTheFileSecret(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	const fileSecret, varSecret = "this-secret-is-in-the-file-32-bytes!", "this-is-in-the-variable-32-bytes!"

	dir := t.TempDir()
	for _, d := range []string{"content/posts", "cfg"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	post := "---\ntitle: \"a\"\nslug: \"a\"\ndate: 2026-01-01\n---\n\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "content", "posts", "a.md"), []byte(post), 0o600); err != nil {
		t.Fatal(err)
	}
	site := "sync:\n  strategy: webhook\n  webhook:\n    path: /api/webhook\n    allowed_events: [push]\n    branch_filter: main\n"
	if err := os.WriteFile(filepath.Join(dir, "cfg", "site.yaml"), []byte(site), 0o600); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(dir, "webhook-secret")
	if err := os.WriteFile(secretFile, []byte(fileSecret+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}

	port := strconv.Itoa(freePort(t))
	//nolint:gosec // G204: the binary was built by this test
	cmd := exec.Command(bin, "--content", filepath.Join(dir, "content"),
		"--config", filepath.Join(dir, "cfg"), "--port", port)
	cmd.Env = append(envWithout(os.Environ(), "BLOGFLOW_", "OTEL_"),
		"BLOGFLOW_WEBHOOK_SECRET_FILE="+secretFile, "BLOGFLOW_WEBHOOK_SECRET="+varSecret)
	stderr := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = stderr, stderr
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

	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(stderr.String(), `msg="server ready"`); {
		if waiter.exited() {
			t.Fatalf("exited before it was ready (%v):\n%s", waiter.err, stderr.String())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no server ready line:\n%s", stderr.String())
		}
	}

	body := []byte(`{"ref":"refs/heads/main"}`)
	deliver := func(secret string) int {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+port+"/api/webhook", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("delivery: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)

		return resp.StatusCode
	}

	if got := deliver(fileSecret); got != http.StatusOK {
		t.Errorf("a delivery signed with the file's secret: %d, want 200", got)
	}
	if got := deliver(varSecret); got != http.StatusUnauthorized {
		t.Errorf("a delivery signed with the variable's secret: %d, want 401", got)
	}
}
