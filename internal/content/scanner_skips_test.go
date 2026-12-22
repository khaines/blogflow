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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// skipGauge reads the published skip count for one reason.
//
// The gauge is a package global, so a test that runs a scan must not call
// t.Parallel: two scans would overwrite each other's values.
func skipGauge(reason string) float64 {
	return testutil.ToFloat64(scanSkippedFiles.WithLabelValues(reason))
}

// assertSkips checks the whole published vector.
func assertSkips(t *testing.T, want map[string]float64) {
	t.Helper()
	for _, reason := range skipReasons {
		expected := want[reason]
		if got := skipGauge(reason); got != expected {
			t.Errorf("blogflow_content_scan_skipped_files{reason=%q} = %v, want %v", reason, got, expected)
		}
	}
}

// TestSkipHelperLogsAndCountsEveryReason covers the helper for every reason in
// the closed set, including one that is hard to reach through a scan (render).
func TestSkipHelperLogsAndCountsEveryReason(t *testing.T) {
	for _, reason := range skipReasons {
		var buf bytes.Buffer
		scanner := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf))
		skips := newSkipCounts()
		scanner.skip(skips, reason, "posts/x.md", errors.New("a reason to skip"), 12, 34)

		if skips[reason] != 1 {
			t.Errorf("reason %q: tally = %d, want 1", reason, skips[reason])
		}
		out := buf.String()
		for _, want := range []string{`msg="skipping file"`, "reason=" + reason, "path=posts/x.md", `error="a reason to skip"`, "size_bytes=12", "max_bytes=34"} {
			if !strings.Contains(out, want) {
				t.Errorf("reason %q: log missing %q: %s", reason, want, out)
			}
		}

		setScanSkips(skips)
		if got := skipGauge(reason); got != 1 {
			t.Errorf("reason %q: gauge = %v, want 1", reason, got)
		}
	}
}

// skipCausingFS builds one content tree with a file for each reason the scan can
// actually reach.
func skipCausingFS(t *testing.T) fstest.MapFS {
	t.Helper()
	return fstest.MapFS{
		"posts/ok.md": &fstest.MapFile{
			Data:    []byte(mkPost("OK", "ok", "2025-06-01", nil, false, "fine\n")),
			ModTime: time.Now(),
		},
		"posts/bad-front-matter.md": &fstest.MapFile{
			Data:    []byte("---\ntitle: [unclosed\ndate: 2025-06-01\n---\nbody\n"),
			ModTime: time.Now(),
		},
		"posts/no-date.md": &fstest.MapFile{
			Data:    []byte("---\ntitle: \"No date\"\nslug: \"no-date\"\n---\nbody\n"),
			ModTime: time.Now(),
		},
		"posts/bad slug.md": &fstest.MapFile{
			Data:    []byte("---\ntitle: \"Bad slug\"\ndate: 2025-06-01\n---\nbody\n"),
			ModTime: time.Now(),
		},
	}
}

func TestScan_SkipReasonsWired(t *testing.T) {
	var buf bytes.Buffer
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(skipCausingFS(t))
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 1 {
		t.Fatalf("expected the good post only, got %d", len(idx.Posts))
	}
	assertSkips(t, map[string]float64{
		skipReasonSize:   0,
		skipReasonRead:   0,
		skipReasonParse:  2, // invalid front matter and the missing date
		skipReasonRender: 0,
		skipReasonSlug:   1, // "bad slug.md"
	})
}

// TestScan_SkipLogIsStable pins the single message and the non-empty error on
// every reason: an operator must not have to match on message text variants.
func TestScan_SkipLogIsStable(t *testing.T) {
	var buf bytes.Buffer
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(skipCausingFS(t)); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "skipping file:") {
		t.Errorf("a skip used the old message form: %s", out)
	}
	for _, want := range []string{
		`msg="skipping file"`,
		`error="post has no date: add \"date: YYYY-MM-DD\" to the front matter"`,
		`error="filename cannot be used as a URL: rename the file or set \"slug\" in the front matter"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("skip log missing %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, `msg="skipping file"`) && !strings.Contains(line, "error=") {
			t.Errorf("skip record has no error field: %s", line)
		}
	}
}

// TestScan_DraftsAndFilesWithoutFrontMatterAreNotSkips keeps the gauge about
// files that should have published.
func TestScan_DraftsAndFilesWithoutFrontMatterAreNotSkips(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/ok.md": &fstest.MapFile{
			Data:    []byte(mkPost("OK", "ok", "2025-06-01", nil, false, "fine\n")),
			ModTime: time.Now(),
		},
		"posts/draft.md": &fstest.MapFile{
			Data:    []byte(mkPost("Draft", "draft", "2025-06-02", nil, true, "later\n")),
			ModTime: time.Now(),
		},
		"posts/plain.md": &fstest.MapFile{
			Data:    []byte("no front matter here\n"),
			ModTime: time.Now(),
		},
	}
	var buf bytes.Buffer
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(idx.Posts) != 1 {
		t.Fatalf("expected 1 published post, got %d", len(idx.Posts))
	}
	assertSkips(t, map[string]float64{})
	if strings.Contains(buf.String(), `msg="skipping file"`) {
		t.Errorf("a draft or a file without front matter was logged as a skip:\n%s", buf.String())
	}
}

// TestScan_SkipThenFixReturnsToZero is why the metric is a gauge: fixing the
// post must bring it back down on the next scan.
func TestScan_SkipThenFixReturnsToZero(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/no-date.md": &fstest.MapFile{
			Data:    []byte("---\ntitle: \"No date\"\nslug: \"no-date\"\n---\nbody\n"),
			ModTime: time.Now(),
		},
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(contentFS); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := skipGauge(skipReasonParse); got != 1 {
		t.Fatalf("parse gauge = %v, want 1 after the first scan", got)
	}

	contentFS["posts/no-date.md"] = &fstest.MapFile{
		Data:    []byte(mkPost("Fixed", "no-date", "2025-06-01", nil, false, "body\n")),
		ModTime: time.Now(),
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(contentFS); err != nil {
		t.Fatalf("Scan() error after the fix: %v", err)
	}
	assertSkips(t, map[string]float64{})
}

// TestScan_AbortedScanLeavesGaugeUntouched: a scan that returns an error
// publishes nothing, so the previous index's skip counts stay published.
func TestScan_AbortedScanLeavesGaugeUntouched(t *testing.T) {
	first := fstest.MapFS{
		"posts/no-date.md": &fstest.MapFile{
			Data:    []byte("---\ntitle: \"No date\"\nslug: \"no-date\"\n---\nbody\n"),
			ModTime: time.Now(),
		},
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(first); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := skipGauge(skipReasonParse); got != 1 {
		t.Fatalf("parse gauge = %v, want 1", got)
	}

	// Two posts with the same slug abort a strict scan.
	aborting := fstest.MapFS{
		"posts/a.md": &fstest.MapFile{
			Data:    []byte(mkPost("A", "same", "2025-06-01", nil, false, "a\n")),
			ModTime: time.Now(),
		},
		"posts/b.md": &fstest.MapFile{
			Data:    []byte(mkPost("B", "same", "2025-06-02", nil, false, "b\n")),
			ModTime: time.Now(),
		},
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(aborting); err == nil {
		t.Fatal("duplicate slug did not abort the scan")
	}
	if got := skipGauge(skipReasonParse); got != 1 {
		t.Errorf("an aborted scan changed the gauge: parse = %v, want 1", got)
	}
	if got := skipGauge(skipReasonSlug); got != 0 {
		t.Errorf("an aborted scan recorded a skip: slug = %v, want 0", got)
	}
}

// TestScan_BestEffortDuplicateIsCounted confirms the one place a duplicate is a
// skip rather than an abort.
func TestScan_BestEffortDuplicateIsCounted(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/a.md": &fstest.MapFile{
			Data:    []byte(mkPost("A", "same", "2025-06-01", nil, false, "a\n")),
			ModTime: time.Now(),
		},
		"posts/b.md": &fstest.MapFile{
			Data:    []byte(mkPost("B", "same", "2025-06-02", nil, false, "b\n")),
			ModTime: time.Now(),
		},
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(contentFS, WithBestEffort()); err != nil {
		t.Fatalf("best-effort Scan() error: %v", err)
	}
	if got := skipGauge(skipReasonSlug); got != 1 {
		t.Errorf("slug gauge = %v, want 1", got)
	}
}

// TestScan_BestEffortDuplicatePageIsCounted is the page half of the duplicate
// rule: the post branch and the page branch are separate code paths, so a page
// duplicate that never reaches the tally would go unnoticed.
func TestScan_BestEffortDuplicatePageIsCounted(t *testing.T) {
	contentFS := fstest.MapFS{
		"pages/a.md": &fstest.MapFile{
			Data:    []byte(mkPost("A", "same", "2025-06-01", nil, false, "a\n")),
			ModTime: time.Now(),
		},
		"pages/b.md": &fstest.MapFile{
			Data:    []byte(mkPost("B", "same", "2025-06-02", nil, false, "b\n")),
			ModTime: time.Now(),
		},
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(contentFS, WithBestEffort()); err != nil {
		t.Fatalf("best-effort Scan() error: %v", err)
	}
	if got := skipGauge(skipReasonSlug); got != 1 {
		t.Errorf("slug gauge = %v, want 1 for a duplicate page slug", got)
	}
}

// TestScan_ReadErrorIsReasonRead covers the read reason through a scan.
func TestScan_ReadErrorIsReasonRead(t *testing.T) {
	fsys := readErrorFS{fstest.MapFS{
		"posts/b.md": &fstest.MapFile{
			Data:    []byte(mkPost("B", "b", "2025-06-01", nil, false, "body\n")),
			ModTime: time.Now(),
		},
	}}
	var buf bytes.Buffer
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(fsys); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if got := skipGauge(skipReasonRead); got != 1 {
		t.Errorf("read gauge = %v, want 1", got)
	}
	if !strings.Contains(buf.String(), "reason=read") {
		t.Errorf("expected reason=read in the log:\n%s", buf.String())
	}
}

type readErrorFS struct{ fstest.MapFS }

func (f readErrorFS) Open(name string) (fs.File, error) {
	file, err := f.MapFS.Open(name)
	if err != nil {
		return nil, err
	}
	return readErrorFile{File: file}, nil
}

type readErrorFile struct{ fs.File }

func (f readErrorFile) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// TestScanSkipsGaugeIsRegistered reads the gauge through the default gatherer,
// which is the registry /metrics serves. A gauge the package updates but never
// registers still passes a test that reads the variable directly, and produces
// nothing on /metrics.
func TestScanSkipsGaugeIsRegistered(t *testing.T) {
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&bytes.Buffer{})).Scan(skipCausingFS(t)); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	seen := make(map[string]bool, len(skipReasons))
	registered := false
	series := 0
	for _, family := range families {
		if family.GetName() != "blogflow_content_scan_skipped_files" {
			continue
		}
		registered = true
		series = len(family.GetMetric())
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" {
					seen[label.GetValue()] = true
				}
			}
		}
	}
	if !registered {
		t.Fatal("blogflow_content_scan_skipped_files is not registered with the default gatherer")
	}
	if series != len(skipReasons) {
		t.Fatalf("gathered %d series, want %d (one per reason)", series, len(skipReasons))
	}
	for _, reason := range skipReasons {
		if !seen[reason] {
			t.Errorf("reason %q is missing from the gathered gauge", reason)
		}
	}
}
