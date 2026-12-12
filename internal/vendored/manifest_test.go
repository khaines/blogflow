package vendored

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const validManifestJSON = `{
  "name": "example",
  "package": "example",
  "version": "1.2.3",
  "source": "https://registry.npmjs.org/example/-/example-1.2.3.tgz",
  "upstream": "https://github.com/example/example",
  "license": "MIT",
  "updateProcedure": "docs/engineering/vendored-assets.md",
  "notes": ["example note"],
  "files": [
    {"path": "example.min.js", "sha256": "` + emptyDigest + `", "size": 0}
  ]
}`

// emptyDigest is the SHA-256 of an empty file.
const emptyDigest = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func digestOf(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestParseManifestAcceptsValidManifest(t *testing.T) {
	m, err := ParseManifest([]byte(validManifestJSON))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if m.Name != "example" || m.PackageName != "example" || m.Version != "1.2.3" {
		t.Errorf("unexpected manifest: %+v", m)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "example.min.js" {
		t.Errorf("unexpected files: %+v", m.Files)
	}
}

func TestParseManifestRejectsInvalidManifests(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantSub string
	}{
		{
			name:    "unknown field",
			json:    strings.Replace(validManifestJSON, `"license": "MIT",`, `"license": "MIT", "sha-256": "oops",`, 1),
			wantSub: "unknown field",
		},
		{
			name:    "missing name",
			json:    strings.Replace(validManifestJSON, `"name": "example",`, ``, 1),
			wantSub: "name is required",
		},
		{
			name:    "missing package",
			json:    strings.Replace(validManifestJSON, `"package": "example",`, ``, 1),
			wantSub: "package is required",
		},
		{
			name:    "path traversal package name",
			json:    strings.Replace(validManifestJSON, `"package": "example"`, `"package": "../../etc/passwd"`, 1),
			wantSub: "not a valid npm package name",
		},
		{
			name:    "missing source",
			json:    strings.Replace(validManifestJSON, `"source": "https://registry.npmjs.org/example/-/example-1.2.3.tgz",`, ``, 1),
			wantSub: "source is required",
		},
		{
			name:    "missing update procedure",
			json:    strings.Replace(validManifestJSON, `"updateProcedure": "docs/engineering/vendored-assets.md",`, ``, 1),
			wantSub: "updateProcedure is required",
		},
		{
			name:    "missing files",
			json:    `{"name":"example","package":"example","version":"1.2.3","source":"s","updateProcedure":"d"}`,
			wantSub: "files is required",
		},
		{
			name:    "invalid version",
			json:    strings.Replace(validManifestJSON, `"version": "1.2.3"`, `"version": "1.2"`, 1),
			wantSub: "version",
		},
		{
			name:    "absolute path",
			json:    strings.Replace(validManifestJSON, `"path": "example.min.js"`, `"path": "/etc/passwd"`, 1),
			wantSub: "must be relative",
		},
		{
			name:    "path traversal",
			json:    strings.Replace(validManifestJSON, `"path": "example.min.js"`, `"path": "../example.min.js"`, 1),
			wantSub: "must not escape",
		},
		{
			name:    "unclean path",
			json:    strings.Replace(validManifestJSON, `"path": "example.min.js"`, `"path": "./example.min.js"`, 1),
			wantSub: "is not clean",
		},
		{
			name:    "backslash path",
			json:    strings.Replace(validManifestJSON, `"path": "example.min.js"`, `"path": "sub\\example.min.js"`, 1),
			wantSub: "forward slashes",
		},
		{
			name:    "empty path",
			json:    strings.Replace(validManifestJSON, `"path": "example.min.js"`, `"path": ""`, 1),
			wantSub: "path is required",
		},
		{
			name: "duplicate path",
			json: strings.Replace(validManifestJSON,
				`{"path": "example.min.js", "sha256": "`+emptyDigest+`", "size": 0}`,
				`{"path": "example.min.js", "sha256": "`+emptyDigest+`", "size": 0},{"path": "example.min.js", "sha256": "`+emptyDigest+`", "size": 0}`, 1),
			wantSub: "listed more than once",
		},
		{
			name:    "uppercase digest",
			json:    strings.Replace(validManifestJSON, emptyDigest, strings.ToUpper(emptyDigest), 1),
			wantSub: "lowercase hex SHA-256",
		},
		{
			name:    "short digest",
			json:    strings.Replace(validManifestJSON, emptyDigest, "abc123", 1),
			wantSub: "lowercase hex SHA-256",
		},
		{
			name:    "missing digest",
			json:    strings.Replace(validManifestJSON, `, "sha256": "`+emptyDigest+`"`, ``, 1),
			wantSub: "lowercase hex SHA-256",
		},
		{
			name:    "negative size",
			json:    strings.Replace(validManifestJSON, `"size": 0`, `"size": -1`, 1),
			wantSub: "is negative",
		},
		{
			name:    "trailing data",
			json:    validManifestJSON + `{}`,
			wantSub: "trailing data",
		},
		{
			name:    "malformed json",
			json:    `{"name":`,
			wantSub: "parse manifest",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseManifest([]byte(tc.json))
			if tc.wantSub == "" {
				if err != nil {
					t.Fatalf("ParseManifest(%s) = %v, want success", tc.json, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ParseManifest(%s) = %+v, want error containing %q", tc.json, m, tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("ParseManifest(%s) error = %q, want it to contain %q", tc.json, err, tc.wantSub)
			}
		})
	}
}

func TestParseManifestAcceptsScopedPackageName(t *testing.T) {
	json := strings.Replace(validManifestJSON, `"package": "example"`, `"package": "@mermaid-js/parser"`, 1)
	if _, err := ParseManifest([]byte(json)); err != nil {
		t.Fatalf("ParseManifest with a scoped package name: %v", err)
	}
}

func TestVerifyMatchesVendoredFiles(t *testing.T) {
	js := []byte("window.example = 1;\n")
	manifest, err := ParseManifest([]byte(strings.Replace(
		strings.Replace(validManifestJSON, emptyDigest, digestOf(t, js), 1),
		`"size": 0`, `"size": 20`, 1,
	)))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}

	fsys := fstest.MapFS{"js/example.min.js": &fstest.MapFile{Data: js}}
	if err := manifest.Verify(fsys, "js"); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyReportsEveryProblem(t *testing.T) {
	js := []byte("window.example = 1;\n")
	manifest := &Manifest{
		Name:    "example",
		Version: "1.2.3",
		Files: []File{
			{Path: "changed.min.js"},
			{Path: "short.min.js", SHA256: digestOf(t, js), Size: 999},
			{Path: "missing.min.js"},
		},
	}
	fsys := fstest.MapFS{
		"js/changed.min.js": &fstest.MapFile{Data: []byte("different\n")},
		"js/short.min.js":   &fstest.MapFile{Data: js},
	}

	err := manifest.Verify(fsys, "js")
	if err == nil {
		t.Fatal("Verify = nil, want an error")
	}
	for _, want := range []string{
		"js/changed.min.js: sha256 mismatch",
		"js/short.min.js: size mismatch",
		"js/missing.min.js",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Verify error = %q, want it to contain %q", err, want)
		}
	}
}

func TestVerifyDetectsTamperedFile(t *testing.T) {
	js := []byte("window.example = 1;\n")
	manifest := &Manifest{
		Name:    "example",
		Version: "1.2.3",
		Files:   []File{{Path: "example.min.js", SHA256: digestOf(t, js)}},
	}
	fsys := fstest.MapFS{
		"js/example.min.js": &fstest.MapFile{Data: []byte("window.example = 1;\n// injected\n")},
	}

	err := manifest.Verify(fsys, "js")
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("Verify = %v, want a sha256 mismatch", err)
	}
}

// TestRepositoryManifest is the end-to-end guard: it reads the checked-in
// manifest and the checked-in bundle straight from disk, so a bundle replaced
// without a manifest bump fails here (as well as in the root package test that
// reads the embedded copy).
func TestRepositoryManifest(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	manifestPath := filepath.Join(repoRoot, "defaults", "static", "js", "mermaid.manifest.json")

	data, err := os.ReadFile(manifestPath) //nolint:gosec // test reads the checked-in manifest
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		t.Fatalf("ParseManifest(%s): %v", manifestPath, err)
	}
	if err := manifest.Verify(os.DirFS(repoRoot), "defaults/static/js"); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if manifest.Name != "mermaid" || manifest.PackageName != "mermaid" {
		t.Errorf("manifest name/package = %q/%q, want mermaid/mermaid", manifest.Name, manifest.PackageName)
	}
	if len(manifest.Files) == 0 || manifest.Files[0].Path != "mermaid.min.js" {
		t.Fatalf("manifest files = %+v, want mermaid.min.js listed", manifest.Files)
	}
}

// TestRepositoryUpdateProcedureExists keeps the manifest's updateProcedure link
// honest: a moved or renamed document fails CI instead of rotting.
func TestRepositoryUpdateProcedureExists(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	//nolint:gosec // test reads the checked-in manifest
	data, err := os.ReadFile(filepath.Join(repoRoot, "defaults", "static", "js", "mermaid.manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}

	if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(manifest.UpdateProcedure))); err != nil {
		t.Fatalf("updateProcedure %q: %v", manifest.UpdateProcedure, err)
	}
}

func TestDigestFileRejectsEscape(t *testing.T) {
	_, _, err := digestFile(fstest.MapFS{"js/a.js": &fstest.MapFile{Data: []byte("x")}}, "../etc/passwd")
	if err == nil {
		t.Fatal("digestFile escaped the manifest directory, want an error")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("digestFile error = %v, want a not-exist error", err)
	}
}
