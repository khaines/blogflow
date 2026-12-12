package content

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// oversizedFile builds a valid post whose serialized size is maxRenderSize+1
// bytes, so it is over the cap by exactly one byte.
func oversizedFile(t *testing.T) []byte {
	t.Helper()
	header := mkPost("Huge", "huge", "2025-06-01", nil, false, "")
	pad := maxRenderSize + 1 - len(header)
	if pad <= 0 {
		t.Fatalf("front matter header unexpectedly larger than the cap")
	}
	return []byte(header + strings.Repeat("x", pad))
}

func TestScan_SkipsOversizedContentFile(t *testing.T) {
	var buf bytes.Buffer
	logger := testLogger(&buf)

	contentFS := fstest.MapFS{
		"posts/ok.md": &fstest.MapFile{
			Data:    []byte(mkPost("OK", "ok", "2025-06-02", nil, false, "Normal **content**.\n")),
			ModTime: time.Now(),
		},
		"posts/huge.md": &fstest.MapFile{
			Data:    oversizedFile(t),
			ModTime: time.Now(),
		},
	}

	idx, err := NewScanner(NewRenderer(), "", "", 200, logger).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 1 {
		t.Fatalf("expected 1 post (oversized file skipped), got %d", len(idx.Posts))
	}
	if idx.Posts[0].Slug != "ok" {
		t.Errorf("expected the normal post to survive, got %q", idx.Posts[0].Slug)
	}
	if _, ok := idx.BySlug["huge"]; ok {
		t.Error("oversized post was indexed")
	}
	out := buf.String()
	if !strings.Contains(out, "skipping file: exceeds maximum content size") {
		t.Errorf("expected oversized-file warning, got:\n%s", out)
	}
	if !strings.Contains(out, "posts/huge.md") {
		t.Errorf("expected warning to name the file, got:\n%s", out)
	}
	if !strings.Contains(out, "max_bytes=") {
		t.Errorf("expected warning to include max_bytes, got:\n%s", out)
	}
}

// statOnlyFS reports a fabricated size for one path and fails loudly if that
// path is ever opened. It proves the scan rejects oversized files from file
// metadata alone, without reading (or allocating) them.
type statOnlyFS struct {
	fstest.MapFS
	path string
	size int64
}

func (f statOnlyFS) Stat(name string) (fs.FileInfo, error) {
	info, err := fs.Stat(f.MapFS, name)
	if err != nil {
		return nil, err
	}
	if name == f.path {
		return inflatedFileInfo{FileInfo: info, size: f.size}, nil
	}
	return info, nil
}

func (f statOnlyFS) Open(name string) (fs.File, error) {
	if name == f.path {
		return nil, errors.New("statOnlyFS: oversized file must not be opened")
	}
	return f.MapFS.Open(name)
}

type inflatedFileInfo struct {
	fs.FileInfo
	size int64
}

func (i inflatedFileInfo) Size() int64 { return i.size }

func TestScan_OversizedFileRejectedWithoutReading(t *testing.T) {
	var buf bytes.Buffer
	contentFS := statOnlyFS{
		MapFS: fstest.MapFS{
			"posts/ok.md": &fstest.MapFile{
				Data: []byte(mkPost("OK", "ok", "2025-06-02", nil, false, "Fine.\n")),
			},
			"posts/huge.md": &fstest.MapFile{
				Data: []byte(mkPost("Huge", "huge", "2025-06-01", nil, false, "Fine.\n")),
			},
		},
		path: "posts/huge.md",
		size: maxRenderSize + 1,
	}

	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 1 || idx.Posts[0].Slug != "ok" {
		t.Fatalf("expected only the normal post, got %d posts", len(idx.Posts))
	}
	out := buf.String()
	if !strings.Contains(out, "skipping file: exceeds maximum content size") {
		t.Errorf("expected size-cap warning from metadata alone, got:\n%s", out)
	}
	if strings.Contains(out, "read error") {
		t.Errorf("oversized file was opened instead of rejected by size, got:\n%s", out)
	}
}

// sizeLyingFS reports a small size for one path but serves more bytes than the
// cap when it is opened, as a stand-in for an fs.FS whose metadata cannot be
// trusted (or a file that grows between Stat and Open).
type sizeLyingFS struct {
	fstest.MapFS
	path string
}

func (f sizeLyingFS) Open(name string) (fs.File, error) {
	file, err := f.MapFS.Open(name)
	if err != nil || name != f.path {
		return file, err
	}
	return &endlessFile{File: file, remaining: maxRenderSize + 1024}, nil
}

// endlessFile serves its real content first, then repeats 'x' for remaining
// bytes, so reading it would exceed the cap without needing a large fixture.
type endlessFile struct {
	fs.File
	remaining int
}

func (f *endlessFile) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, io.EOF
	}
	n, err := f.File.Read(p)
	if errors.Is(err, io.EOF) {
		if f.remaining < len(p) {
			p = p[:f.remaining]
		}
		for i := range p {
			p[i] = 'x'
		}
		f.remaining -= len(p)
		return len(p), nil
	}
	return n, err
}

func TestReadContentFile_BoundsReadWhenStatSizeIsWrong(t *testing.T) {
	contentFS := sizeLyingFS{
		MapFS: fstest.MapFS{
			"posts/liar.md": &fstest.MapFile{Data: []byte("small\n")},
		},
		path: "posts/liar.md",
	}

	data, err := readContentFile(contentFS, "posts/liar.md")
	if err == nil {
		t.Fatalf("expected size error, got %d bytes", len(data))
	}
	if !errors.Is(err, errContentFileTooLarge) {
		t.Fatalf("expected errContentFileTooLarge, got %v", err)
	}
}

func TestReadContentFile_ReturnsContentUnderCap(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/ok.md": &fstest.MapFile{Data: []byte("# Hi\n")},
	}
	data, err := readContentFile(contentFS, "posts/ok.md")
	if err != nil {
		t.Fatalf("readContentFile() error: %v", err)
	}
	if string(data) != "# Hi\n" {
		t.Errorf("readContentFile() = %q, want %q", data, "# Hi\n")
	}
}

func TestReadContentFile_ReportsMissingFile(t *testing.T) {
	contentFS := fstest.MapFS{}
	if _, err := readContentFile(contentFS, "posts/missing.md"); err == nil {
		t.Fatal("expected error for missing file")
	}
}
