package content

import (
	"bytes"
	"log"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// blockedMsg is the one message the scanner emits for a file with blocked
// destinations. Everything the log may contain is the message, the path and the
// count.
const blockedMsg = "blocked link or image destinations"

// blockedLogLines returns the log lines of the per-file blocked warnings.
func blockedLogLines(log string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		if strings.Contains(line, `msg="`+blockedMsg+`"`) {
			out = append(out, line)
		}
	}
	return out
}

var intAttrPattern = regexp.MustCompile(`blocked_destinations=(\d+)`)

// blockedAttrs returns every blocked_destinations value in the log, in order.
// The last one is the total on the completion line.
func blockedAttrs(t *testing.T, log string) []int {
	t.Helper()
	matches := intAttrPattern.FindAllStringSubmatch(log, -1)
	values := make([]int, 0, len(matches))
	for _, m := range matches {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("bad blocked_destinations value %q: %v", m[1], err)
		}
		values = append(values, n)
	}
	return values
}

// scanLog runs one scan and returns the index and its log.
func scanLog(t *testing.T, contentFS fstest.MapFS) (*Index, string) {
	t.Helper()
	var buf bytes.Buffer
	idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	return idx, buf.String()
}

// blockedPost builds a post with one blocked inline link, one blocked reference
// link, one blocked image and two blocked autolinks.
const blockedPostBody = `inline [a](<javascript&#58;alert(1)>)

reference [b][r] and image ![c](<javascript&#58;alert(1)>)

[r]: <vbscript&#58;msgbox(1)>

autolinks <ms-msdt:x> and <foo:bar>
`

func TestScan_LogsBlockedDestinationsForOnePost(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/links.md": &fstest.MapFile{
			Data:    []byte(mkPost("Links", "links", "2025-06-01", nil, false, blockedPostBody)),
			ModTime: time.Now(),
		},
	}
	idx, log := scanLog(t, contentFS)

	if len(idx.Posts) != 1 {
		t.Fatalf("expected the post to publish, got %d posts", len(idx.Posts))
	}
	lines := blockedLogLines(log)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one blocked line, got %d:\n%s", len(lines), log)
	}
	if !strings.Contains(lines[0], "path=posts/links.md") {
		t.Errorf("blocked line does not name the file: %s", lines[0])
	}
	if got := blockedAttrs(t, lines[0]); len(got) != 1 || got[0] != 5 {
		t.Errorf("blocked_destinations = %v, want [5] (1 inline link, 1 reference link, 1 image, 2 autolinks)", got)
	}
	// L6: the total is on the completion line.
	if values := blockedAttrs(t, log); len(values) < 2 || values[len(values)-1] != 5 {
		t.Errorf("scan total = %v, want the last value 5", values)
	}
}

func TestScan_LogsBlockedDestinationsForPage(t *testing.T) {
	contentFS := fstest.MapFS{
		"pages/about.md": &fstest.MapFile{
			Data:    []byte(mkPost("About", "about", "2025-06-01", nil, false, "one [a](<javascript&#58;alert(1)>)\n")),
			ModTime: time.Now(),
		},
	}
	idx, log := scanLog(t, contentFS)
	if len(idx.Pages) != 1 {
		t.Fatalf("expected the page to publish, got %d pages", len(idx.Pages))
	}
	lines := blockedLogLines(log)
	if len(lines) != 1 {
		t.Fatalf("expected one blocked line for the page, got %d:\n%s", len(lines), log)
	}
	if !strings.Contains(lines[0], "path=pages/about.md") || !strings.Contains(lines[0], "blocked_destinations=1") {
		t.Errorf("page blocked line = %s", lines[0])
	}
	// Pages count towards the scan total, not only posts.
	values := blockedAttrs(t, log)
	if len(values) != 2 || values[len(values)-1] != 1 {
		t.Errorf("blocked_destinations values = %v, want the per-page 1 and a total of 1", values)
	}
}

func TestScan_LogsEachFileAndTheTotal(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/one.md": &fstest.MapFile{
			Data:    []byte(mkPost("One", "one", "2025-06-02", nil, false, "[a](<javascript&#58;alert(1)>)\n")),
			ModTime: time.Now(),
		},
		"posts/two.md": &fstest.MapFile{
			Data: []byte(mkPost("Two", "two", "2025-06-01", nil, false,
				"<ms-msdt:x> [b](<javascript&#58;alert(1)>) ![c](<vbscript&#58;x>)\n")),
			ModTime: time.Now(),
		},
	}
	_, log := scanLog(t, contentFS)

	if lines := blockedLogLines(log); len(lines) != 2 {
		t.Fatalf("expected one blocked line per file, got %d:\n%s", len(lines), log)
	}
	values := blockedAttrs(t, log)
	want := []int{1, 3, 4} // one file, the other file, then the total
	if len(values) != len(want) {
		t.Fatalf("blocked_destinations values = %v, want %v", values, want)
	}
	// The per-file order follows the walk; the sum is order-independent.
	if values[len(values)-1] != 4 {
		t.Errorf("total = %d, want 4", values[len(values)-1])
	}
	perFile := values[:len(values)-1]
	sum := 0
	for _, v := range perFile {
		sum += v
	}
	if sum != values[len(values)-1] {
		t.Errorf("per-file values %v do not add up to the total %d", perFile, values[len(values)-1])
	}
}

func TestScan_NoBlockedLineForCleanDraftOrAuthorFragment(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/blocked.md": &fstest.MapFile{
			Data:    []byte(mkPost("Blocked", "blocked", "2025-06-03", nil, false, "[a](<javascript&#58;alert(1)>)\n")),
			ModTime: time.Now(),
		},
		"posts/clean.md": &fstest.MapFile{
			Data:    []byte(mkPost("Clean", "clean", "2025-06-02", nil, false, "[a](https://a.test/)\n")),
			ModTime: time.Now(),
		},
		"posts/draft.md": &fstest.MapFile{
			Data:    []byte(mkPost("Draft", "draft", "2025-06-01", nil, true, "[a](<javascript&#58;alert(1)>)\n")),
			ModTime: time.Now(),
		},
		"posts/fragment.md": &fstest.MapFile{
			Data:    []byte(mkPost("Fragment", "fragment", "2025-05-30", nil, false, "[a](#blocked)\n")),
			ModTime: time.Now(),
		},
	}
	idx, log := scanLog(t, contentFS)

	if len(idx.Posts) != 3 {
		t.Fatalf("expected 3 published posts (the draft is not published), got %d", len(idx.Posts))
	}
	lines := blockedLogLines(log)
	if len(lines) != 1 {
		t.Fatalf("expected one blocked line (the blocked post only), got %d:\n%s", len(lines), log)
	}
	if !strings.Contains(lines[0], "path=posts/blocked.md") {
		t.Errorf("blocked line names the wrong file: %s", lines[0])
	}
	if values := blockedAttrs(t, log); values[len(values)-1] != 1 {
		t.Errorf("total = %v, want 1: a clean post, a draft and an author-written #blocked must add nothing", values)
	}
}

func TestScan_BlockedTotalIsZeroOnACleanSite(t *testing.T) {
	contentFS := fstest.MapFS{
		"posts/clean.md": &fstest.MapFile{
			Data:    []byte(mkPost("Clean", "clean", "2025-06-02", nil, false, "[a](https://a.test/)\n")),
			ModTime: time.Now(),
		},
	}
	_, log := scanLog(t, contentFS)
	if blockedLogLines(log) != nil {
		t.Errorf("clean site logged a blocked line:\n%s", log)
	}
	// The total is present even when it is zero.
	values := blockedAttrs(t, log)
	if len(values) != 1 || values[0] != 0 {
		t.Errorf("blocked_destinations values = %v, want exactly one 0 on the completion line", values)
	}
}

func TestScan_SkippedFileAddsNoBlockedLine(t *testing.T) {
	contentFS := fstest.MapFS{
		// Renders fine, has a blocked link, then loses the slug race and is skipped.
		"posts/bad slug.md": &fstest.MapFile{
			Data:    []byte(mkPost("Bad", "", "2025-06-01", nil, false, "[a](<javascript&#58;alert(1)>)\n")),
			ModTime: time.Now(),
		},
	}
	_, log := scanLog(t, contentFS)

	if lines := blockedLogLines(log); len(lines) != 0 {
		t.Errorf("a skipped file produced a blocked line:\n%s", log)
	}
	if values := blockedAttrs(t, log); len(values) != 1 || values[0] != 0 {
		t.Errorf("a skipped file added to the total: %v", values)
	}
	if !strings.Contains(log, `msg="skipping file"`) || !strings.Contains(log, "reason=slug") {
		t.Errorf("expected the skip line and nothing else:\n%s", log)
	}
}

// TestScan_BlockedTotalDoesNotCarryOver uses one Scanner for a blocked site and
// then a clean one: the total belongs to a scan, so the second scan must report 0
// even though the first reported 1.
func TestScan_BlockedTotalDoesNotCarryOver(t *testing.T) {
	blockedFS := fstest.MapFS{
		"posts/blocked.md": &fstest.MapFile{
			Data:    []byte(mkPost("Blocked", "blocked", "2025-06-01", nil, false, "[a](<javascript&#58;alert(1)>)\n")),
			ModTime: time.Now(),
		},
	}
	cleanFS := fstest.MapFS{
		"posts/clean.md": &fstest.MapFile{
			Data:    []byte(mkPost("Clean", "clean", "2025-06-02", nil, false, "[a](https://ok.example/)\n")),
			ModTime: time.Now(),
		},
	}

	var buf bytes.Buffer
	scanner := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf))

	if _, err := scanner.Scan(blockedFS); err != nil {
		t.Fatalf("first Scan() error: %v", err)
	}
	if values := blockedAttrs(t, buf.String()); values[len(values)-1] != 1 {
		t.Fatalf("first scan total = %v, want 1", values)
	}

	buf.Reset()
	if _, err := scanner.Scan(cleanFS); err != nil {
		t.Fatalf("second Scan() error: %v", err)
	}
	log := buf.String()
	if lines := blockedLogLines(log); len(lines) != 0 {
		t.Errorf("the clean scan logged a blocked line:\n%s", log)
	}
	values := blockedAttrs(t, log)
	if len(values) != 1 || values[0] != 0 {
		t.Errorf("second scan total = %v, want exactly one 0: the previous scan's total must not carry over", values)
	}
}

// TestScan_BlockedLogCarriesNoContent pins the whole log of a scan over a file
// whose destinations (refused and allowed), labels, alt text, titles and front
// matter strings are markers. Any extra line or attribute fails, whatever it
// carries (a marker, a scheme, a length, a hash), from the scanner's logger or
// the default slog and log loggers. Direct writes to stdout or stderr are not
// covered.
//
// If you add an attribute to one of these lines on purpose, check that it holds
// no content, then update want.
func TestScan_BlockedLogCarriesNoContent(t *testing.T) {
	// The default loggers are process state, so no t.Parallel.
	var buf bytes.Buffer
	previous := slog.Default()
	logOut, logFlags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		// SetDefault also redirects the log package, and restoring the original
		// slog default does not undo that.
		log.SetOutput(logOut)
		log.SetFlags(logFlags)
	})
	slog.SetDefault(testLogger(&buf))

	// One destination per way of being refused, plus an allowed link, image and
	// autolink, so a log call on any of those branches runs.
	body := "" +
		"inline [MARKERlabel](<javascript:alert('MARKERdest')> \"MARKERlinktitle\")\n\n" +
		"image ![MARKERalt](<vbscript:MARKERimg> \"MARKERtitle\")\n\n" +
		"reference [MARKERreflabel][MARKERrefname]\n\n" +
		"[MARKERrefname]: <MARKERscheme:MARKERrefdest> \"MARKERreftitle\"\n\n" +
		"emitted [a](<MARKERemit\\:x>)\n\n" +
		"decoded [b](<MARKERdec%3Ax>)\n\n" +
		"host [c](<//MARKERhost/x>)\n\n" +
		"deep [d](<MARKERdeep%25252525252525252525253Ax>)\n\n" +
		"allowed [MARKERoklabel](/MARKERokpath \"MARKERoktitle\")\n\n" +
		"allowed image ![MARKERokalt](#MARKERokfrag \"MARKERokimgtitle\")\n\n" +
		"allowed autolink <https://ok.example/MARKERokauto>\n\n" +
		"autolink MARKERautolink <ms-msdt:MARKERpayload>\n" +
		"<MARKERauto:MARKERautolinklabel>\n"
	frontMatter := "---\n" +
		"title: MARKERfmtitle\n" +
		"slug: marks\n" +
		"date: 2025-06-01\n" +
		"tags: [MARKERtag]\n" +
		"categories: [MARKERcategory]\n" +
		"author: MARKERauthor\n" +
		"description: MARKERdescription\n" +
		"image: /MARKERimage.png\n" +
		"---\n"
	contentFS := fstest.MapFS{
		"posts/marks.md": &fstest.MapFile{
			Data:    []byte(frontMatter + body),
			ModTime: time.Now(),
		},
	}
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}

	want := []string{
		`level=INFO msg="content scan started" posts_dir=posts pages_dir=pages best_effort=false`,
		`level=WARN msg="blocked link or image destinations" path=posts/marks\.md blocked_destinations=9`,
		`level=INFO msg="content scan completed" posts=1 pages=0 errors_skipped=0 collected_errors=0 blocked_destinations=9 linked_dirs_skipped=0 duration=\S+`,
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d log lines, want %d:\n%s", len(lines), len(want), buf.String())
	}
	for i, line := range lines {
		if !regexp.MustCompile(`^time=\S+ ` + want[i] + `$`).MatchString(line) {
			t.Errorf("log line %d = %s\nwant %s", i, line, want[i])
		}
	}
}

// TestRender_BlockedCountIsPerRender pins the count to one render: the sanitizer
// and the renderer are shared, so a count kept on either of them would leak one
// document's total into the next.
func TestRender_BlockedCountIsPerRender(t *testing.T) {
	r := NewRenderer()

	if _, blocked, err := r.render([]byte("[a](<javascript&#58;alert(1)>) [b](<vbscript&#58;x>)\n")); err != nil || blocked != 2 {
		t.Fatalf("first render: blocked = %d, err = %v, want 2", blocked, err)
	}
	if _, blocked, err := r.render([]byte("[a](https://a.test/)\n")); err != nil || blocked != 0 {
		t.Fatalf("clean render after a blocked one: blocked = %d, err = %v, want 0", blocked, err)
	}
	if _, blocked, err := r.render([]byte("[a](<javascript&#58;alert(1)>)\n")); err != nil || blocked != 1 {
		t.Fatalf("third render: blocked = %d, err = %v, want 1", blocked, err)
	}
}

// TestRender_BlockedCountMatchesBlockedAttributes renders the whole generator
// and checks the count against the HTML itself: the count must be the number of
// #blocked destinations, not an estimate.
func TestRender_BlockedCountMatchesBlockedAttributes(t *testing.T) {
	dests := generateDestinations()
	var md strings.Builder
	for _, dest := range dests {
		md.WriteString("[x](<" + dest + ">)\n\n")
	}
	out, blocked, err := NewRenderer().render([]byte(md.String()))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if got, want := strings.Count(string(out), blockedURL), blocked; got != want {
		t.Fatalf("render reported %d blocked destinations but wrote %d %s attributes", want, got, blockedURL)
	}
	// And Render, the public entry point, still works and drops the count.
	if rendered, err := NewRenderer().RenderString(md.String()); err != nil {
		t.Fatalf("RenderString: %v", err)
	} else if strings.Count(rendered, blockedURL) != blocked {
		t.Error("RenderString produced a different number of blocked destinations than render")
	}
}
