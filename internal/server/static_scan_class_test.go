package server

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// layerShape is the shape of static/d in one layer.
type layerShape int

const (
	shapeAbsent layerShape = iota
	shapeRealDir
	shapeLinkPublicDir
	shapeDanglingLink
	shapeFile
	shapeLinkHiddenDir
	shapeLinkGit
	shapeLinkOutside
)

func (s layerShape) String() string {
	switch s {
	case shapeAbsent:
		return "absent"
	case shapeRealDir:
		return "real-dir"
	case shapeLinkPublicDir:
		return "link-public-dir"
	case shapeDanglingLink:
		return "dangling-link"
	case shapeFile:
		return "file"
	case shapeLinkHiddenDir:
		return "link-hidden-dir"
	case shapeLinkGit:
		return "link-git"
	case shapeLinkOutside:
		return "link-outside"
	}
	return "?"
}

// makeLayer writes one layer whose static/d has the given shape. Every directory
// it creates holds .env and leak.svg, a link to the layer's own root .env, so a
// directory that a request can reach is a disclosure.
func makeLayer(t *testing.T, shape layerShape) string {
	t.Helper()
	root := t.TempDir()

	writeOverlayFile(t, filepath.Join(root, ".env"), "SECRET")
	writeOverlayFile(t, filepath.Join(root, "static/main.css"), "body{}")

	// A directory with the two leaked names in it, at dir.
	leaky := func(dir string) {
		writeOverlayFile(t, filepath.Join(dir, ".env"), "LEAK")
		rel, err := filepath.Rel(dir, filepath.Join(root, ".env"))
		if err != nil {
			t.Fatalf("rel: %v", err)
		}
		if err := os.Symlink(rel, filepath.Join(dir, "leak.svg")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}

	d := filepath.Join(root, "static/d")
	switch shape {
	case shapeAbsent:
	case shapeRealDir:
		leaky(d)
	case shapeLinkPublicDir:
		leaky(filepath.Join(root, "public"))
		if err := os.Symlink("../public", d); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	case shapeDanglingLink:
		if err := os.Symlink("../gone", d); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	case shapeFile:
		writeOverlayFile(t, d, "x")
	case shapeLinkHiddenDir:
		leaky(filepath.Join(root, ".private"))
		if err := os.Symlink("../.private", d); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	case shapeLinkGit:
		leaky(filepath.Join(root, ".git/assets"))
		if err := os.Symlink("../.git/assets", d); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	case shapeLinkOutside:
		outside := t.TempDir()
		leaky(outside)
		if err := os.Symlink(outside, d); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}
	return root
}

// TestStaticScan_NeverAFalseAllClear is the class test: for 64 two-layer trees,
// whenever the plain overlay can open a leaked name below static/, the scan must
// not claim refused=0 unreadable=0 complete=true. The oracle is the overlay, not
// the view, so it is independent of the rule under test.
func TestStaticScan_NeverAFalseAllClear(t *testing.T) {
	shapes := []layerShape{
		shapeAbsent, shapeRealDir, shapeLinkPublicDir, shapeDanglingLink,
		shapeFile, shapeLinkHiddenDir, shapeLinkGit, shapeLinkOutside,
	}

	trees := 0
	oracleOpened := 0
	falseAllClear := 0
	for _, themeShape := range shapes {
		for _, contentShape := range shapes {
			trees++
			name := fmt.Sprintf("theme=%s/content=%s", themeShape, contentShape)
			t.Run(name, func(t *testing.T) {
				theme := makeLayer(t, themeShape)
				content := makeLayer(t, contentShape)

				ofs, err := overlayfs.NewFromPaths(theme, content, "", nil)
				if err != nil {
					t.Fatalf("NewFromPaths: %v", err)
				}
				// The oracle: what a request below /static/d/ actually reaches.
				opened := false
				for _, p := range []string{"static/d/.env", "static/d/leak.svg"} {
					f, openErr := ofs.Open(p)
					if openErr == nil {
						opened = true
						_ = f.Close()
					}
				}
				if opened {
					oracleOpened++
				}

				view, err := ofs.PublicSub("static")
				if err != nil {
					t.Fatalf("PublicSub: %v", err)
				}
				log := &capturedLog{}
				NewStaticScanner(ofs, view, slog.New(slog.NewTextHandler(log, nil))).Trigger()
				_, fields := waitForScanInfo(t, log)

				allClear := fields["refused"] == "0" && fields["unreadable"] == "0" && fields["complete"] == "true"
				if opened && allClear {
					falseAllClear++
					t.Fatalf("a false all-clear: the overlay opens a leaked name below static/d/, and the scan says refused=0 unreadable=0 complete=true\n%s", log.String())
				}
			})
		}
	}
	if trees != 64 {
		t.Fatalf("trees = %d, want 64", trees)
	}
	if oracleOpened == 0 {
		t.Fatal("the oracle never opened a leaked name: the test proves nothing")
	}
	t.Logf("trees=%d oracle_opened=%d false_all_clear=%d", trees, oracleOpened, falseAllClear)
}
