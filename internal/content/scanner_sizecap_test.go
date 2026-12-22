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

// The cap has three units: the body the renderer accepts (maxRenderSize), the
// front matter block (maxFrontMatterSize) and the file that holds both of them
// plus the delimiters (maxContentFileSize). These tests pin each one, because a
// fixture that only exercises one of them passes while the others move.

// postFile builds a markdown file from a front matter block and a body.
func postFile(frontMatter, body string) []byte {
	return []byte(frontMatter + body)
}

// oversizedFile builds a file one byte over the file cap.
func oversizedFile(t *testing.T) []byte {
	t.Helper()
	header := mkPost("Huge", "huge", "2025-06-01", nil, false, "")
	pad := int(maxContentFileSize) + 1 - len(header)
	if pad <= 0 {
		t.Fatalf("front matter header unexpectedly larger than the cap")
	}
	return []byte(header + strings.Repeat("x", pad))
}

// maxedFile builds the largest file the scanner accepts: front matter at its
// limit, body at its limit, one byte more than either is refused. Both the
// delimiters are CRLF, so the byte arithmetic covers the CRLF spelling too.
func maxedFile(t *testing.T, bodyExtra int) []byte {
	t.Helper()

	head := "title: \"Max\"\r\nslug: \"max\"\r\ndate: 2025-06-01\r\n"
	var fm strings.Builder
	fm.WriteString(head)
	const padLine = 47 // "# pad " + 40 pad characters + newline
	for fm.Len() < maxFrontMatterSize {
		room := maxFrontMatterSize - fm.Len()
		if room < padLine {
			// Keep the short last line a comment so the block stays valid YAML.
			fm.WriteString("# " + strings.Repeat("p", room-3) + "\n")
			break
		}
		fm.WriteString("# pad " + strings.Repeat("p", padLine-7) + "\n")
	}
	fmData := fm.String()
	if len(fmData) != maxFrontMatterSize {
		t.Fatalf("front matter is %d bytes, want exactly %d", len(fmData), maxFrontMatterSize)
	}

	const start = "STARTMARKER\n"
	const end = "\nENDMARKER\n"
	bodyLen := maxRenderSize + bodyExtra
	if bodyLen < len(start)+len(end) {
		t.Fatalf("body length %d too small for the markers", bodyLen)
	}
	body := start + strings.Repeat("x", bodyLen-len(start)-len(end)) + end

	file := "---\r\n" + fmData + "\n---\r\n" + body
	wantSize := int(maxContentFileSize) + bodyExtra
	if len(file) != wantSize {
		t.Fatalf("fixture is %d bytes, want %d", len(file), wantSize)
	}
	return []byte(file)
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
	if !strings.Contains(out, "msg=\"skipping file\"") {
		t.Errorf("expected a skip warning, got:\n%s", out)
	}
	if !strings.Contains(out, "reason=size") {
		t.Errorf("expected reason=size, got:\n%s", out)
	}
	if !strings.Contains(out, "posts/huge.md") {
		t.Errorf("expected the warning to name the file, got:\n%s", out)
	}
	if !strings.Contains(out, "max_bytes=") {
		t.Errorf("expected the warning to include max_bytes, got:\n%s", out)
	}
}

// TestScan_ExactlyAtFileCapIsIndexed and its +1 companion pin the inclusive
// boundary: a file at the limit is published, one byte more is not.
func TestScan_ExactlyAtFileCapIsIndexed(t *testing.T) {
	file := maxedFile(t, 0)
	contentFS := fstest.MapFS{
		"posts/max.md": &fstest.MapFile{Data: file, ModTime: time.Now()},
	}

	var buf bytes.Buffer
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 1 {
		t.Fatalf("file at the cap was skipped: %d posts\n%s", len(idx.Posts), buf.String())
	}
	// The end of the body must survive the bounded read: a LimitReader sized to
	// the wrong limit truncates the post and still publishes it.
	if !strings.Contains(string(idx.Posts[0].Content), "ENDMARKER") {
		t.Error("rendered post is missing its end-of-body marker; the read was truncated")
	}
}

func TestScan_OneByteOverFileCapIsSkipped(t *testing.T) {
	file := maxedFile(t, 1)
	contentFS := fstest.MapFS{
		"posts/max.md": &fstest.MapFile{Data: file, ModTime: time.Now()},
	}

	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 0 {
		t.Fatalf("file one byte over the cap was published: %d posts", len(idx.Posts))
	}
}

// TestScan_FrontMatterHeavyPostIsIndexed is the F05 case: the file is over the
// render cap only because of its front matter, and the renderer accepts the
// body. Measuring the whole file against maxRenderSize would unpublish it.
func TestScan_FrontMatterHeavyPostIsIndexed(t *testing.T) {
	frontMatter := "---\ntitle: \"Heavy\"\nslug: \"heavy\"\ndate: 2025-06-01\n# " +
		strings.Repeat("d", 12*1024) + "\n---\n"
	body := "y\n" + strings.Repeat("x", maxRenderSize-100)
	file := postFile(frontMatter, body)

	if len(body) > maxRenderSize {
		t.Fatalf("fixture body is %d bytes; it must stay inside the render cap", len(body))
	}
	if len(file) <= maxRenderSize {
		t.Fatalf("fixture file is %d bytes; it must be over the render cap", len(file))
	}
	if len(file) > int(maxContentFileSize) {
		t.Fatalf("fixture file is %d bytes; it must stay inside the file cap", len(file))
	}

	contentFS := fstest.MapFS{
		"posts/heavy.md": &fstest.MapFile{Data: file, ModTime: time.Now()},
	}
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 1 {
		t.Fatalf("a post whose body is under the render cap was skipped: %d posts", len(idx.Posts))
	}
}

// TestScan_BodyOverRenderCapIsSkipped covers the second unit: a file that is
// inside the file cap but whose body the renderer refuses.
func TestScan_BodyOverRenderCapIsSkipped(t *testing.T) {
	header := mkPost("Big", "big", "2025-06-01", nil, false, "")
	body := "y\n" + strings.Repeat("x", maxRenderSize)
	file := postFile(header, body)
	if len(file) > int(maxContentFileSize) {
		t.Fatalf("fixture is over the file cap (%d bytes); it must exercise the body cap only", len(file))
	}

	var buf bytes.Buffer
	contentFS := fstest.MapFS{
		"posts/big.md": &fstest.MapFile{Data: file, ModTime: time.Now()},
	}
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 0 {
		t.Fatalf("post with an oversized body was published: %d posts", len(idx.Posts))
	}
	out := buf.String()
	if !strings.Contains(out, "reason=size") {
		t.Errorf("expected the oversized body to be reported as reason=size, got:\n%s", out)
	}
	if !strings.Contains(out, "max_bytes="+itoa(maxRenderSize)) {
		t.Errorf("expected max_bytes to be the render limit, got:\n%s", out)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// fakeFile is a handle with independent metadata and content, so a test can
// report one size and serve another, fail Stat, fail Read, and count both the
// bytes served and whether it was closed.
type fakeFile struct {
	data       []byte
	reportSize int64
	serveLimit int64 // when > len(data), keep serving 'x' up to this many bytes
	statErr    error
	readErr    error
	served     int64
	closed     bool
}

func (f *fakeFile) Read(p []byte) (int, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}
	if f.served < int64(len(f.data)) {
		n := copy(p, f.data[f.served:])
		f.served += int64(n)
		return n, nil
	}
	if f.serveLimit > f.served {
		n := len(p)
		if remaining := f.serveLimit - f.served; int64(n) > remaining {
			n = int(remaining)
		}
		for i := 0; i < n; i++ {
			p[i] = 'x'
		}
		f.served += int64(n)
		return n, nil
	}
	return 0, io.EOF
}

func (f *fakeFile) Close() error {
	f.closed = true
	return nil
}

func (f *fakeFile) Stat() (fs.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return fakeFileInfo{size: f.reportSize}, nil
}

type fakeFileInfo struct{ size int64 }

func (i fakeFileInfo) Name() string       { return "fake" }
func (i fakeFileInfo) Size() int64        { return i.size }
func (i fakeFileInfo) Mode() fs.FileMode  { return 0o444 }
func (i fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (i fakeFileInfo) IsDir() bool        { return false }
func (i fakeFileInfo) Sys() any           { return nil }

// oneFileFS serves one fake handle.
type oneFileFS struct {
	path string
	file *fakeFile
}

func (f oneFileFS) Open(name string) (fs.File, error) {
	if name != f.path {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return f.file, nil
}

// TestReadContentFile_OversizedHandleReadsNothing proves the size refusal costs
// no content read: a handle that reports an oversized file must not be read at
// all.
func TestReadContentFile_OversizedHandleReadsNothing(t *testing.T) {
	file := &fakeFile{reportSize: maxContentFileSize + 1, serveLimit: maxContentFileSize + 1}
	_, err := readContentFile(oneFileFS{path: "posts/h.md", file: file}, "posts/h.md")
	if !errors.Is(err, errContentFileTooLarge) {
		t.Fatalf("expected errContentFileTooLarge, got %v", err)
	}
	if file.served != 0 {
		t.Errorf("read %d bytes of an oversized file, want 0", file.served)
	}
	if !file.closed {
		t.Error("handle was not closed")
	}
}

// TestReadContentFile_NeverServesMoreThanTheCap pins the bounded read: a handle
// whose metadata lies must not serve more than one byte past the cap.
func TestReadContentFile_NeverServesMoreThanTheCap(t *testing.T) {
	file := &fakeFile{reportSize: 10, serveLimit: 4 * maxContentFileSize}
	_, err := readContentFile(oneFileFS{path: "posts/liar.md", file: file}, "posts/liar.md")
	if !errors.Is(err, errContentFileTooLarge) {
		t.Fatalf("expected errContentFileTooLarge, got %v", err)
	}
	if file.served > maxContentFileSize+1 {
		t.Errorf("read %d bytes, want at most %d", file.served, maxContentFileSize+1)
	}
	if !file.closed {
		t.Error("handle was not closed")
	}
}

// TestReadContentFile_LengthOverCapIsRefusedWhenMetadataIsSmall keeps the
// post-read length check as its own case: the handle reports a believable size
// and only the bounded read can notice that the content is one byte too long. A
// LimitReader sized to maxContentFileSize truncates here and publishes a
// silently shortened post.
func TestReadContentFile_LengthOverCapIsRefusedWhenMetadataIsSmall(t *testing.T) {
	file := &fakeFile{reportSize: 10, serveLimit: maxContentFileSize + 1}
	_, err := readContentFile(oneFileFS{path: "posts/grown.md", file: file}, "posts/grown.md")
	if !errors.Is(err, errContentFileTooLarge) {
		t.Fatalf("expected errContentFileTooLarge when the read returns one byte over the cap, got %v", err)
	}
	if file.served != maxContentFileSize+1 {
		t.Errorf("served %d bytes, want exactly %d", file.served, maxContentFileSize+1)
	}
}

// TestReadContentFile_HandleSizeWinsOverStat pins the open-then-stat rule: the
// size that decides the refusal is the opened handle's, not a separate Stat that
// can resolve a different overlay layer.
func TestReadContentFile_HandleSizeWinsOverStat(t *testing.T) {
	content := []byte("---\ntitle: \"T\"\ndate: 2025-06-01\n---\nsmall body\n")
	contentFS := statLiesFS{
		MapFS: fstest.MapFS{"posts/live.md": &fstest.MapFile{Data: content}},
		path:  "posts/live.md",
		size:  maxContentFileSize + 1,
	}
	data, err := readContentFile(contentFS, "posts/live.md")
	if err != nil {
		t.Fatalf("readContentFile used a stale Stat and refused a live file: %v", err)
	}
	if string(data) != string(content) {
		t.Errorf("readContentFile returned %d bytes, want the live content", len(data))
	}
}

// statLiesFS reports an oversized Stat for one path but serves the real content
// from Open, which is what a layer swap between two resolutions looks like.
type statLiesFS struct {
	fstest.MapFS
	path string
	size int64
}

func (f statLiesFS) Stat(name string) (fs.FileInfo, error) {
	info, err := fs.Stat(f.MapFS, name)
	if err != nil {
		return nil, err
	}
	if name == f.path {
		return fakeFileInfo{size: f.size}, nil
	}
	return info, nil
}

// TestReadContentFile_ExactlyAtCapSucceeds checks the boundary at the reader.
func TestReadContentFile_ExactlyAtCapSucceeds(t *testing.T) {
	file := &fakeFile{reportSize: maxContentFileSize, serveLimit: maxContentFileSize}
	data, err := readContentFile(oneFileFS{path: "posts/max.md", file: file}, "posts/max.md")
	if err != nil {
		t.Fatalf("readContentFile at the cap: %v", err)
	}
	if int64(len(data)) != maxContentFileSize {
		t.Errorf("read %d bytes, want %d", len(data), maxContentFileSize)
	}
}

func TestReadContentFile_OneOverCapFails(t *testing.T) {
	file := &fakeFile{reportSize: maxContentFileSize + 1, serveLimit: maxContentFileSize + 1}
	_, err := readContentFile(oneFileFS{path: "posts/over.md", file: file}, "posts/over.md")
	if !errors.Is(err, errContentFileTooLarge) {
		t.Fatalf("expected errContentFileTooLarge, got %v", err)
	}
}

// TestReadContentFile_ClosesOnEveryPath covers the close contract.
func TestReadContentFile_ClosesOnEveryPath(t *testing.T) {
	tests := []struct {
		name string
		file *fakeFile
	}{
		{"success", &fakeFile{reportSize: 4, data: []byte("abcd")}},
		{"oversize", &fakeFile{reportSize: maxContentFileSize + 1}},
		{"stat-error", &fakeFile{statErr: errors.New("stat exploded")}},
		{"read-error", &fakeFile{reportSize: 4, readErr: io.ErrUnexpectedEOF}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := readContentFile(oneFileFS{path: "p.md", file: tt.file}, "p.md"); err == nil && tt.name != "success" {
				t.Fatalf("%s: expected an error", tt.name)
			}
			if !tt.file.closed {
				t.Error("handle was not closed")
			}
		})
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
