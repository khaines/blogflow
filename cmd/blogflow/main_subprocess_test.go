package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
