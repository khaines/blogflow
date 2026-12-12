package blogflow_test

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/vendored"
)

const (
	mermaidManifestPath = "static/js/mermaid.manifest.json"
	mermaidStaticDir    = "static/js"
	mermaidInitPath     = "static/js/mermaid-init.js"
	mermaidBundlePath   = "static/js/mermaid.min.js"
)

// TestVendoredMermaidMatchesManifest verifies the manifest against the embedded
// defaults — the exact bytes compiled into the binary, not just what happens to
// be on disk — and cross-checks the version the bundle reports against the
// version the manifest claims. Bumping mermaid.min.js without bumping the
// manifest fails here.
func TestVendoredMermaidMatchesManifest(t *testing.T) {
	data, err := fs.ReadFile(blogflow.Defaults, mermaidManifestPath)
	if err != nil {
		t.Fatalf("read embedded %s: %v", mermaidManifestPath, err)
	}
	manifest, err := vendored.ParseManifest(data)
	if err != nil {
		t.Fatalf("parse %s: %v", mermaidManifestPath, err)
	}

	if err := manifest.Verify(blogflow.Defaults, mermaidStaticDir); err != nil {
		t.Fatalf("vendored bundle does not match the manifest: %v", err)
	}

	bundle, err := fs.ReadFile(blogflow.Defaults, mermaidBundlePath)
	if err != nil {
		t.Fatalf("read embedded %s: %v", mermaidBundlePath, err)
	}
	bundleVersion, err := vendored.ExtractMermaidVersion(bundle)
	if err != nil {
		t.Fatalf("extract version from %s: %v", mermaidBundlePath, err)
	}
	if bundleVersion != manifest.Version {
		t.Errorf("%s reports version %s but %s records %s", mermaidBundlePath, bundleVersion, mermaidManifestPath, manifest.Version)
	}

	// The documented update procedure must exist in the repository.
	if _, err := os.Stat(manifest.UpdateProcedure); err != nil {
		t.Errorf("manifest updateProcedure %q: %v", manifest.UpdateProcedure, err)
	}
}

// securityLevelRE matches every Mermaid securityLevel assignment in
// mermaid-init.js, whatever quoting style it uses.
var securityLevelRE = regexp.MustCompile(`securityLevel:\s*("[^"]*"|'[^']*')`)

// TestMermaidInitPinsStrictSecurityLevel guards the setting the vendored bundle
// depends on. Mermaid's "strict" level sanitises diagram labels and blocks
// click/script handlers; a downgrade to "loose" or "antiscript" would reopen the
// XSS class of advisory this issue is about, so it is asserted here rather than
// left to review.
func TestMermaidInitPinsStrictSecurityLevel(t *testing.T) {
	init, err := fs.ReadFile(blogflow.Defaults, mermaidInitPath)
	if err != nil {
		t.Fatalf("read embedded %s: %v", mermaidInitPath, err)
	}

	matches := securityLevelRE.FindAllStringSubmatch(string(init), -1)
	if len(matches) == 0 {
		t.Fatalf("%s sets no securityLevel; Mermaid must be initialised with securityLevel \"strict\"", mermaidInitPath)
	}
	for _, m := range matches {
		if m[1] != `"strict"` {
			t.Errorf("%s sets securityLevel %s; must stay \"strict\"", mermaidInitPath, m[1])
		}
	}
}

// TestMermaidInitLoadsVendoredBundleOnly asserts the initialiser loads the
// bundle from this origin. The default CSP is script-src 'self', so a CDN or any
// other absolute URL would either be blocked at runtime or force the CSP to be
// weakened.
func TestMermaidInitLoadsVendoredBundleOnly(t *testing.T) {
	init, err := fs.ReadFile(blogflow.Defaults, mermaidInitPath)
	if err != nil {
		t.Fatalf("read embedded %s: %v", mermaidInitPath, err)
	}
	src := string(init)

	scriptSrcRE := regexp.MustCompile(`script\.src\s*=\s*"([^"]+)"`)
	matches := scriptSrcRE.FindAllStringSubmatch(src, -1)
	if len(matches) == 0 {
		t.Fatalf("%s sets no script.src", mermaidInitPath)
	}
	for _, m := range matches {
		ref := m[1]
		if strings.Contains(ref, "//") || strings.Contains(ref, "http") {
			t.Errorf("%s loads %q; the Mermaid bundle must be served from this origin", mermaidInitPath, ref)
		}
		if !strings.HasPrefix(ref, "/static/js/") {
			t.Errorf("%s loads %q; want a /static/js/ path", mermaidInitPath, ref)
		}
		if _, err := fs.Stat(blogflow.Defaults, strings.TrimPrefix(ref, "/")); err != nil {
			t.Errorf("%s loads %q which is not an embedded default asset: %v", mermaidInitPath, ref, err)
		}
	}
}
