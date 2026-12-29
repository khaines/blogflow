package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R4-F03: the single-seam rule is mechanical, not a convention. Every mutating
// filesystem operation in the re-clone goes through vfs (fsops.go), which is what
// makes the crash harness exhaustive; a direct os.* call would silently drop out
// of the crash model. This scans the package's source text — no AST, no linter.
func TestGitopsMutationsGoThroughTheSeam(t *testing.T) {
	t.Parallel()

	// fsops.go is where the seam is implemented; tests may use os.* freely.
	allowed := map[string]bool{"fsops.go": true}
	forbidden := []string{
		"os.Rename(", "os.Remove(", "os.RemoveAll(", "os.MkdirTemp(",
		"os.WriteFile(", "os.OpenFile(", "os.Mkdir(", "os.MkdirAll(",
		"os.Symlink(", "os.Create(", "os.Chmod(",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(".", name)) //nolint:gosec // G304: this test scans its own package
		if readErr != nil {
			t.Fatalf("read %s: %v", name, readErr)
		}
		scanned++
		for line := range strings.SplitSeq(string(data), "\n") {
			for _, token := range forbidden {
				if strings.Contains(line, token) {
					t.Errorf("%s calls %s directly; route it through the vfs seam in fsops.go", name, token)
				}
			}
		}
	}
	if scanned == 0 {
		t.Fatal("scanned no files: the guard would silently pass")
	}
}
