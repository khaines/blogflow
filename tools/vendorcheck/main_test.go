package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// writeFixture builds a throwaway repo containing a manifest and a vendored file
// whose digest matches, and returns the repo root plus the repo-relative
// manifest path.
func writeFixture(t *testing.T, version, bundle string) (repoRoot, manifestPath string) {
	t.Helper()

	sum := sha256.Sum256([]byte(bundle))
	digest := hex.EncodeToString(sum[:])

	repoRoot = t.TempDir()
	jsDir := filepath.Join(repoRoot, "defaults", "static", "js")
	if err := os.MkdirAll(jsDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(jsDir, "example.min.js"), []byte(bundle), 0o600); err != nil {
		t.Fatalf("write bundle: %v", err)
	}

	manifest := `{
  "name": "example",
  "package": "example",
  "version": "` + version + `",
  "source": "https://registry.npmjs.org/example/-/example-` + version + `.tgz",
  "upstream": "https://github.com/example/example",
  "license": "MIT",
  "updateProcedure": "docs/engineering/vendored-assets.md",
  "notes": ["fixture"],
  "files": [
    {"path": "example.min.js", "sha256": "` + digest + `", "size": ` + strconv.Itoa(len(bundle)) + `}
  ]
}`
	if err := os.WriteFile(filepath.Join(jsDir, "example.manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return repoRoot, "defaults/static/js/example.manifest.json"
}

// runCapture invokes run and returns its combined report.
func runCapture(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var buf bytes.Buffer
	err := run(args, &buf)
	return buf.String(), err
}

func TestRunUpToDate(t *testing.T) {
	repoRoot, manifestPath := writeFixture(t, "1.2.3", "window.example = 1;\n")

	out, err := runCapture(t, "-repo", repoRoot, "-manifest", manifestPath, "-latest", "1.2.3")
	if err != nil {
		t.Fatalf("run = %v, want success; output: %s", err, out)
	}
	if !strings.Contains(out, "1/1 file(s) match example") {
		t.Errorf("output = %q, want the integrity result", out)
	}
	if !strings.Contains(out, "up to date") {
		t.Errorf("output = %q, want it to report the bundle is up to date", out)
	}
}

func TestRunStaleMajorWarnsWithoutFailing(t *testing.T) {
	repoRoot, manifestPath := writeFixture(t, "1.2.3", "window.example = 1;\n")

	out, err := runCapture(t, "-repo", repoRoot, "-manifest", manifestPath, "-latest", "2.0.0", "-annotations")
	if err != nil {
		t.Fatalf("run = %v, want success (staleness must not fail the build); output: %s", err, out)
	}
	if !strings.Contains(out, "::warning::vendored example is 1.2.3") {
		t.Errorf("output = %q, want a ::warning:: annotation about the stale bundle", out)
	}
	if !strings.Contains(out, "major version gap") {
		t.Errorf("output = %q, want the major version gap to be called out", out)
	}
}

func TestRunStaleSameMajor(t *testing.T) {
	repoRoot, manifestPath := writeFixture(t, "11.13.0", "window.example = 1;\n")

	out, err := runCapture(t, "-repo", repoRoot, "-manifest", manifestPath, "-latest", "11.17.2")
	if err != nil {
		t.Fatalf("run = %v, want success; output: %s", err, out)
	}
	if !strings.Contains(out, "routine bump") {
		t.Errorf("output = %q, want it to describe a same-major bump", out)
	}
	if strings.Contains(out, "::warning::") {
		t.Errorf("output = %q, want no annotation without -annotations", out)
	}
}

func TestRunStrictFailsOnStale(t *testing.T) {
	repoRoot, manifestPath := writeFixture(t, "1.2.3", "window.example = 1;\n")

	out, err := runCapture(t, "-repo", repoRoot, "-manifest", manifestPath, "-latest", "1.2.4", "-strict")
	if err == nil {
		t.Fatalf("run = nil error, want a stale failure; output: %s", out)
	}
	if !strings.Contains(err.Error(), "upstream latest is 1.2.4") {
		t.Errorf("error = %q, want it to name the upstream version", err)
	}
}

func TestRunFailsOnIntegrityMismatch(t *testing.T) {
	repoRoot, manifestPath := writeFixture(t, "1.2.3", "window.example = 1;\n")

	// Replace the bundle behind the manifest's back.
	bundlePath := filepath.Join(repoRoot, "defaults", "static", "js", "example.min.js")
	if err := os.WriteFile(bundlePath, []byte("window.example = 2;\n"), 0o600); err != nil {
		t.Fatalf("rewrite bundle: %v", err)
	}

	out, err := runCapture(t, "-repo", repoRoot, "-manifest", manifestPath, "-latest", "1.2.3", "-annotations")
	if err == nil {
		t.Fatalf("run = nil error, want an integrity failure; output: %s", out)
	}
	if !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Errorf("error = %q, want a sha256 mismatch", err)
	}
	if !strings.Contains(out, "::error::") {
		t.Errorf("output = %q, want an ::error:: annotation", out)
	}
}

func TestRunRejectsManifestOutsideRepo(t *testing.T) {
	repoRoot, _ := writeFixture(t, "1.2.3", "window.example = 1;\n")

	for _, bad := range []string{"../example.manifest.json", "/etc/passwd", ".", ".."} {
		if _, err := runCapture(t, "-repo", repoRoot, "-manifest", bad, "-latest", "1.2.3"); err == nil {
			t.Errorf("run with -manifest %q = nil error, want it rejected", bad)
		}
	}
}

func TestRunMissingManifest(t *testing.T) {
	repoRoot, _ := writeFixture(t, "1.2.3", "window.example = 1;\n")

	if _, err := runCapture(t, "-repo", repoRoot, "-manifest", "defaults/static/js/nope.manifest.json", "-latest", "1.2.3"); err == nil {
		t.Fatal("run = nil error, want a missing-manifest failure")
	}
}

func TestRunRejectsBadFlags(t *testing.T) {
	if _, err := runCapture(t, "-timeout", "0s"); err == nil {
		t.Fatal("run = nil error, want a non-positive timeout to be rejected")
	}
	if _, err := runCapture(t, "-repo", ""); err == nil {
		t.Fatal("run = nil error, want an empty repo to be rejected")
	}
	if _, err := runCapture(t, "-nope"); err == nil {
		t.Fatal("run = nil error, want an unknown flag to be rejected")
	}
}

func TestMajorGap(t *testing.T) {
	tests := []struct {
		current, latest string
		want            bool
	}{
		{"11.13.0", "11.17.2", false},
		{"11.13.0", "12.4.1", true},
		{"1.0.0", "1.0.1", false},
	}
	for _, tc := range tests {
		got, err := majorGap(tc.current, tc.latest)
		if err != nil {
			t.Fatalf("majorGap(%q, %q): %v", tc.current, tc.latest, err)
		}
		if got != tc.want {
			t.Errorf("majorGap(%q, %q) = %t, want %t", tc.current, tc.latest, got, tc.want)
		}
	}
	if _, err := majorGap("bad", "1.0.0"); err == nil {
		t.Error("majorGap with an invalid version = nil error")
	}
	if _, err := majorGap("1.0.0", "bad"); err == nil {
		t.Error("majorGap with an invalid latest version = nil error")
	}
}
