package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sidecarRunColdStart runs the binary once with the given arguments and
// environment and returns its exit, its log, and the names under the volume
// before and after.
func sidecarRunColdStart(t *testing.T, bin, volume string, args, env []string) (int, string, []string, []string) {
	t.Helper()
	before := sidecarNames(t, volume)
	log := &lockedBuffer{}
	//nolint:gosec // G204: the binary was built by this test
	cmd := exec.Command(bin, args...)
	cmd.Env = envWithout(append(env, os.Environ()...), "BLOGFLOW_", "OTEL_")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !startWaiter(cmd).wait(20 * time.Second) {
		_ = cmd.Process.Kill()
		t.Fatalf("the process kept running; log:\n%s", log.String())
	}
	return cmd.ProcessState.ExitCode(), log.String(), before, sidecarNames(t, volume)
}

// sidecarNames lists the top level of the volume.
func sidecarNames(t *testing.T, volume string) []string {
	t.Helper()
	entries, err := os.ReadDir(volume)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestMainSidecarCreatesNoDirectory pins the cold-start rule: with the sidecar
// strategy BlogFlow creates none of the directories it was given. Each row exits
// 1, names the right flag, writes nothing, and git-sync's rename works afterwards.
func TestMainSidecarCreatesNoDirectory(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	sidecarEnv := []string{"BLOGFLOW_SYNC_STRATEGY=sidecar"}

	for _, row := range []struct {
		name   string
		args   func(volume string) []string
		flag   string
		volume string
	}{
		{"theme under the link", func(volume string) []string {
			return []string{
				"--content", filepath.Join(volume, "current"),
				"--theme", filepath.Join(volume, "current", "theme"),
			}
		}, "theme", "content"},
		{"config under the link", func(volume string) []string {
			return []string{
				"--content", filepath.Join(volume, "current"),
				"--config", filepath.Join(volume, "current", "config"),
			}
		}, "config", "content"},
		{"theme is the link", func(volume string) []string {
			return []string{
				"--content", filepath.Join(volume, "current"),
				"--theme", filepath.Join(volume, "current"),
			}
		}, "theme", "content"},
		{"theme beside a content subdirectory", func(volume string) []string {
			return []string{
				"--content", filepath.Join(volume, "current", "docs"),
				"--theme", filepath.Join(volume, "current", "theme"),
			}
		}, "theme", "content"},
	} {
		t.Run(row.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			volume := filepath.Join(base, "content")
			if err := os.MkdirAll(volume, 0o750); err != nil {
				t.Fatal(err)
			}
			code, log, before, after := sidecarRunColdStart(t, bin, volume, row.args(volume), sidecarEnv)
			if code != 1 {
				t.Fatalf("exit %d, want 1; log:\n%s", code, log)
			}
			if !strings.Contains(log, row.flag+" directory not found") {
				t.Fatalf("no line about %s; log:\n%s", row.flag, log)
			}
			if fmt.Sprint(before) != fmt.Sprint(after) {
				t.Fatalf("the volume changed from %v to %v", before, after)
			}
			// git-sync's publish works afterwards.
			tmp := filepath.Join(volume, "current.tmp")
			if err := os.Symlink("/nowhere", tmp); err != nil {
				t.Fatalf("the rename cannot start: %v", err)
			}
			if err := os.Rename(tmp, filepath.Join(volume, "current")); err != nil {
				t.Fatalf("git-sync's rename after the start: %v", err)
			}
		})
	}
}

// TestMainSidecarNeedsTheThemeInTheCheckout pins that a missing theme directory
// inside a good checkout stops the start and writes nothing into it.
func TestMainSidecarNeedsTheThemeInTheCheckout(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	volume := sidecarMainVolume(t)
	checkout := filepath.Join(volume, ".worktrees", sidecarMainCommitA)
	before := sidecarNames(t, checkout)
	code, log, _, _ := sidecarRunColdStart(t, bin, volume,
		[]string{
			"--content", filepath.Join(volume, "current"),
			"--theme", filepath.Join(volume, "current", "theme"),
		},
		[]string{"BLOGFLOW_SYNC_STRATEGY=sidecar"})
	if code != 1 || !strings.Contains(log, "theme directory not found") {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	if got := sidecarNames(t, checkout); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("the checkout changed from %v to %v", before, got)
	}
}

// TestMainSidecarFromSiteYAMLOnly pins a strategy that is written only in a
// site.yaml outside the volume: it is known once that file is read, and no theme
// or content directory is created.
func TestMainSidecarFromSiteYAMLOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)

	for _, row := range []struct {
		name  string
		extra []string
		dir   string
		want  string
	}{
		{"content", nil, "current", "content directory not found"},
		{"theme", []string{"--theme", "current/theme"}, filepath.Join("current", "theme"), "theme directory not found"},
	} {
		t.Run(row.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			volume := filepath.Join(base, "content")
			if err := os.MkdirAll(volume, 0o750); err != nil {
				t.Fatal(err)
			}
			cfg := filepath.Join(base, "config")
			if err := os.MkdirAll(cfg, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg, "site.yaml"),
				[]byte("site:\n  title: \"Only here\"\nsync:\n  strategy: sidecar\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--content", filepath.Join(volume, "current"), "--config", cfg}
			for i := 0; i < len(row.extra); i += 2 {
				args = append(args, row.extra[i], filepath.Join(volume, row.extra[i+1]))
			}
			code, log, _, _ := sidecarRunColdStart(t, bin, volume, args, nil)
			if code != 1 || !strings.Contains(log, row.want) {
				t.Fatalf("exit %d; log:\n%s", code, log)
			}
			if _, err := os.Lstat(filepath.Join(volume, row.dir)); !os.IsNotExist(err) {
				t.Fatalf("%s was created: %v", row.dir, err)
			}
		})
	}
}

// TestOtherStrategiesCreateAllThree pins that only the sidecar strategy stops
// creating directories, also for a --config below --content. The webhook strategy
// needs a secret before it starts, and its file may not hold one.
func TestOtherStrategiesCreateAllThree(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess test")
	}
	bin := buildBlogflowBinary(t)
	secret := "BLOGFLOW_WEBHOOK_SECRET=" + strings.Repeat("s", 32)

	for _, row := range []struct {
		name string
		env  []string
		// belowContent puts --config inside the directory --content names.
		belowContent bool
		// configExists creates the --config directory before the start.
		configExists bool
	}{
		{"watch", []string{"BLOGFLOW_SYNC_STRATEGY=watch"}, false, false},
		{"poll", []string{"BLOGFLOW_SYNC_STRATEGY=poll", "BLOGFLOW_SYNC_POLL_INTERVAL=1h"}, false, false},
		{"webhook", []string{"BLOGFLOW_SYNC_STRATEGY=webhook", secret}, false, false},
		{"watch with --config below --content", []string{"BLOGFLOW_SYNC_STRATEGY=watch"}, true, false},
		{"watch with an existing --config", []string{"BLOGFLOW_SYNC_STRATEGY=watch"}, false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			content := filepath.Join(base, "content")
			theme := filepath.Join(base, "theme")
			config := filepath.Join(base, "config")
			if row.belowContent {
				config = filepath.Join(content, "config")
			}
			if row.configExists {
				if err := os.MkdirAll(config, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			// sidecarMainStart waits until /healthz answers, so a run that exits
			// without starting fails this row.
			_, _, log := sidecarMainStart(t, bin,
				[]string{"--content", content, "--theme", theme, "--config", config}, row.env)
			for _, dir := range []string{content, theme, config} {
				if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
					t.Fatalf("%s did not create %s: %v; log:\n%s", row.name, dir, statErr, log.String())
				}
			}
			// A --config directory that was not there is created and said so; one
			// that exists is not reported at all.
			warn := "config directory did not exist"
			if got := strings.Contains(log.String(), warn); got == row.configExists {
				t.Fatalf("%s: %q logged=%v, want %v; log:\n%s", row.name, warn, got, !row.configExists, log.String())
			}
			if !row.configExists && !strings.Contains(log.String(), "level=WARN") {
				t.Fatalf("%s: the line about the created --config is not a WARN; log:\n%s", row.name, log.String())
			}
		})
	}
}
