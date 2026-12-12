package overlayfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// benchDiskLayer builds a disk-backed overlay (os.Root layer, no defaults) with
// posts/*.md on disk. It is the only benchmark in this package that exercises
// the disk path, including the .git resolution walk, rather than MapFS.
func benchDiskLayer(b *testing.B) *OverlayFS {
	b.Helper()

	dir := b.TempDir()
	for i := range 20 {
		path := filepath.Join(dir, "posts", fmt.Sprintf("p%d.md", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o750 /* test fixture */); err != nil {
			b.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte("content"), 0o600 /* test fixture */); err != nil {
			b.Fatalf("write: %v", err)
		}
	}

	ofs, err := NewFromPaths("", dir, "", nil)
	if err != nil {
		b.Fatalf("NewFromPaths: %v", err)
	}
	b.Cleanup(func() { _ = ofs.Close() })
	return ofs
}

func BenchmarkDiskLayer_Open(b *testing.B) {
	ofs := benchDiskLayer(b)
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		f, err := ofs.Open("posts/p0.md")
		if err != nil {
			b.Fatal(err)
		}
		_ = f.Close()
	}
}

func BenchmarkDiskLayer_ReadFile(b *testing.B) {
	ofs := benchDiskLayer(b)
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := ofs.ReadFile("posts/p0.md"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDiskLayer_ReadDir(b *testing.B) {
	ofs := benchDiskLayer(b)
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := fs.ReadDir(ofs, "posts"); err != nil {
			b.Fatal(err)
		}
	}
}
