// Package vendored verifies third-party JavaScript bundles that are vendored
// into defaults/static/js and compiled into the BlogFlow binary.
//
// Each vendored bundle is described by a manifest that records the upstream
// version, where it came from, and the SHA-256 digest of the exact bytes that
// ship in the binary. Verify recomputes the digest, so a bundle that is
// replaced (or only partly replaced) without updating its manifest fails
// `go test ./...`. CompareVersions, Major and FetchLatestVersion back the
// staleness check in tools/vendorcheck.
package vendored

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

var (
	// sha256HexRE matches a lowercase hex-encoded SHA-256 digest. Uppercase is
	// rejected so manifests stay diff-friendly and unambiguous.
	sha256HexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

	// npmNameRE matches an npm package name, optionally scoped
	// (e.g. "mermaid" or "@mermaid-js/parser"). It is intentionally narrow:
	// the name is interpolated into a registry URL.
	npmNameRE = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
)

// File records one vendored asset and the digest it must have. Path is relative
// to the directory holding the manifest.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest describes a vendored third-party bundle: what it is, which upstream
// version it came from, how to update it, and the digests of the files that
// must be present.
type Manifest struct {
	// Name is the human-readable bundle name ("mermaid").
	Name string `json:"name"`
	// PackageName is the npm package the bundle is published under; the
	// staleness check queries it in the registry.
	PackageName string `json:"package"`
	// Version is the upstream release the vendored files were taken from.
	Version string `json:"version"`
	// Source records exactly where the vendored bytes came from.
	Source string `json:"source"`
	// Upstream is the project home page, for changelog and advisory lookups.
	Upstream string `json:"upstream"`
	// License is the upstream license identifier.
	License string `json:"license"`
	// UpdateProcedure is the repo-relative path of the document describing how
	// to bump the bundle.
	UpdateProcedure string `json:"updateProcedure"`
	// Notes are short free-form remarks for reviewers.
	Notes []string `json:"notes"`
	// Files are the vendored assets covered by the integrity check.
	Files []File `json:"files"`
}

// ParseManifest decodes and validates a manifest. Unknown JSON fields are
// rejected, so a typo (for example "sha-256" instead of "sha256") cannot
// silently turn the integrity check into a no-op.
func ParseManifest(data []byte) (*Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("vendored: parse manifest: %w", err)
	}
	if dec.More() {
		return nil, errors.New("vendored: parse manifest: unexpected trailing data")
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// validate enforces the manifest contract. Every problem is reported at once so
// a single test run tells the author everything that needs fixing.
func (m *Manifest) validate() error {
	var errs []error

	if strings.TrimSpace(m.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if m.PackageName == "" {
		errs = append(errs, errors.New("package is required"))
	} else if !npmNameRE.MatchString(m.PackageName) {
		errs = append(errs, fmt.Errorf("package %q is not a valid npm package name", m.PackageName))
	}
	if _, err := parseVersion(m.Version); err != nil {
		errs = append(errs, fmt.Errorf("version: %w", err))
	}
	if strings.TrimSpace(m.Source) == "" {
		errs = append(errs, errors.New("source is required"))
	}
	if strings.TrimSpace(m.UpdateProcedure) == "" {
		errs = append(errs, errors.New("updateProcedure is required"))
	}
	if len(m.Files) == 0 {
		errs = append(errs, errors.New("files is required"))
	}

	seen := make(map[string]struct{}, len(m.Files))
	for i, f := range m.Files {
		if err := ValidateRelativePath(f.Path); err != nil {
			errs = append(errs, fmt.Errorf("files[%d].path: %w", i, err))
		} else if _, dup := seen[f.Path]; dup {
			errs = append(errs, fmt.Errorf("files[%d].path: %q is listed more than once", i, f.Path))
		} else {
			seen[f.Path] = struct{}{}
		}
		if !sha256HexRE.MatchString(f.SHA256) {
			errs = append(errs, fmt.Errorf("files[%d].sha256: %q is not a lowercase hex SHA-256 digest", i, f.SHA256))
		}
		if f.Size < 0 {
			errs = append(errs, fmt.Errorf("files[%d].size: %d is negative", i, f.Size))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("vendored: invalid manifest: %w", errors.Join(errs...))
	}
	return nil
}

// ValidateRelativePath rejects paths that could escape the directory they are
// resolved against, or that address something other than a plain file below it.
// It is exported so command-line callers apply exactly the policy the manifest
// parser enforces.
func ValidateRelativePath(p string) error {
	switch {
	case p == "":
		return errors.New("path is required")
	case strings.ContainsRune(p, '\\'):
		return fmt.Errorf("path %q must use forward slashes", p)
	case path.IsAbs(p):
		return fmt.Errorf("path %q must be relative to the manifest directory", p)
	case p != path.Clean(p):
		return fmt.Errorf("path %q is not clean; use %q", p, path.Clean(p))
	case p == ".." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("path %q must not escape the manifest directory", p)
	}
	return nil
}

// Verify recomputes the SHA-256 digest (and, when Size is set, the byte count)
// of every file listed in the manifest, reading paths relative to dir. All
// mismatches are reported, not just the first, so one CI run shows everything
// that drifted.
func (m *Manifest) Verify(fsys fs.FS, dir string) error {
	var errs []error
	for _, f := range m.Files {
		p := path.Join(dir, f.Path)
		got, size, err := digestFile(fsys, p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if got != f.SHA256 {
			errs = append(errs, fmt.Errorf("vendored: %s: sha256 mismatch: manifest records %s, file is %s", p, f.SHA256, got))
		}
		if f.Size > 0 && size != f.Size {
			errs = append(errs, fmt.Errorf("vendored: %s: size mismatch: manifest records %d bytes, file is %d bytes", p, f.Size, size))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("vendored: %q integrity check failed: %w", m.Name, errors.Join(errs...))
	}
	return nil
}

// digestFile returns the lowercase hex SHA-256 digest and byte count of p.
func digestFile(fsys fs.FS, p string) (string, int64, error) {
	f, err := fsys.Open(p)
	if err != nil {
		return "", 0, fmt.Errorf("vendored: %s: %w", p, err)
	}

	h := sha256.New()
	size, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if copyErr != nil {
		return "", 0, fmt.Errorf("vendored: %s: %w", p, copyErr)
	}
	if closeErr != nil {
		return "", 0, fmt.Errorf("vendored: %s: %w", p, closeErr)
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}
