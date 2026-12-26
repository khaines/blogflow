package blogflow_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"strings"
	"testing"

	blogflow "github.com/khaines/blogflow"
)

// TestVendoredMermaidIsPinned compares every file under defaults/static/js/ in the
// binary with upstream/mermaid/package.json. mermaid-init.js is ours, but pinned too.
func TestVendoredMermaidIsPinned(t *testing.T) {
	const pin = "upstream/mermaid/package.json"
	data, err := os.ReadFile(pin)
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Dependencies map[string]string `json:"dependencies"`
		Vendored     struct {
			Release string            `json:"release"`
			SHA256  map[string]string `json:"sha256"`
		} `json:"vendored"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("%s: %v", pin, err)
	}

	// Dependabot raises only dependencies.mermaid; the script writes release.
	if want := p.Dependencies["mermaid"]; want == "" || p.Vendored.Release != want {
		t.Errorf("%s asks for Mermaid %q, but records %q as the release of mermaid.min.js.\n"+
			"Run scripts/update-mermaid.sh. It downloads the release and records it.\nSteps: \"Updating Mermaid\" in CONTRIBUTING.md.",
			pin, want, p.Vendored.Release)
	}

	var bundle []byte
	got := map[string]string{}
	err = fs.WalkDir(blogflow.Defaults, "static/js", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(blogflow.Defaults, name)
		sum := sha256.Sum256(b)
		got[strings.TrimPrefix(name, "static/js/")] = hex.EncodeToString(sum[:])
		if strings.HasSuffix(name, "/mermaid.min.js") {
			bundle = b
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, p.Vendored.SHA256) {
		t.Errorf("the files in defaults/static/js do not match the checksums in %s.\n embedded: %v\n recorded: %v\n"+
			"If only mermaid.min.js differs, run scripts/update-mermaid.sh.\nIf mermaid-init.js differs, or a file was added or removed, undo that, or get a security review and then correct the checksums by hand.\nSteps: \"Updating Mermaid\" in CONTRIBUTING.md.",
			pin, got, p.Vendored.SHA256)
	}

	// release is typed text, so the bundle must name it: only the number, no syntax.
	if !bytes.Contains(bundle, []byte(p.Vendored.Release)) {
		t.Errorf("mermaid.min.js does not contain its recorded release %q.\n"+
			"Run scripts/update-mermaid.sh. Never edit vendored.release by hand.", p.Vendored.Release)
	}
}
