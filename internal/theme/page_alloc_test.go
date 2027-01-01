// Boundaries of the direct-write Render contract: a writer failure and a
// template execution failure are told apart by which of the two produced the
// error, and the attribution is pinned on both sides. Plus the memory pin:
// rendering a large body into a writer that keeps nothing allocates about the
// body's own escaping copies, not a second copy of the page.
package theme

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"io"
	"runtime"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// failAfterWriter succeeds on the first write and fails from write number
// failAt on, counting every Write call.
type failAfterWriter struct {
	err    error
	failAt int
	writes int
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes >= w.failAt {
		return 0, w.err
	}
	return len(p), nil
}

// spanStatus returns the description of the theme.Render span's status, or ""
// when no such span was recorded.
func spanStatus(t *testing.T, exp *tracetest.InMemoryExporter) string {
	t.Helper()
	var status string
	for _, s := range exp.GetSpans() {
		if s.Name == "theme.Render" {
			if s.Status.Code != codes.Error {
				t.Errorf("theme.Render status code = %v, want Error", s.Status.Code)
			}
			status = s.Status.Description
		}
	}
	return status
}

// TestRender_WriteFailureAfterTheFirstWrite pins the classifier's write side:
// the template executed fine, the caller's writer failed partway, and the span
// says so. The writer fails on the SECOND write, so a classifier that only
// sees "the first write failed" cannot pass by accident.
func TestRender_WriteFailureAfterTheFirstWrite(t *testing.T) {
	exp := setupThemeTestTracer(t)
	e, err := NewEngine(testFS(map[string]string{
		"templates/post.html": `{{define "content"}}{{range $i, $x := seq 1 50}}x{{end}}{{end}}`,
	}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	writeErr := errors.New("writer failed mid-page")
	w := &failAfterWriter{err: writeErr, failAt: 2}
	err = e.Render(context.Background(), w, "templates/post.html", nil)

	if w.writes < 2 {
		t.Fatalf("the template wrote %d time(s); the test needs at least 2 writes to prove the point", w.writes)
	}
	if !errors.Is(err, writeErr) {
		t.Errorf("returned error = %v, want the writer's error %v", err, writeErr)
	}
	if got := spanStatus(t, exp); got != "response write failed" {
		t.Errorf("span status = %q, want %q", got, "response write failed")
	}
}

// TestRender_ExecutionFailureAfterPartialOutput is the classifier's other
// side, and the streaming contract: the template wrote literal text and then
// failed in a function, so the writer holds the partial output AND the span
// still says the template failed to execute. Without the partial-output
// assertion a future edit can quietly restore buffering or change the status.
func TestRender_ExecutionFailureAfterPartialOutput(t *testing.T) {
	exp := setupThemeTestTracer(t)
	e, err := NewEngine(testFS(map[string]string{
		"templates/post.html": `{{define "content"}}posts=partial{{seq 5 1}}{{end}}`,
	}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var b bytes.Buffer
	err = e.Render(context.Background(), &b, "templates/post.html", nil)

	if err == nil {
		t.Fatal("Render returned no error for a template that fails at execution")
	}
	if !strings.Contains(b.String(), "posts=partial") {
		t.Errorf("the writer must hold the partial output; got %q", b.String())
	}
	if got := spanStatus(t, exp); got != "template execution failed" {
		t.Errorf("span status = %q, want %q", got, "template execution failed")
	}
}

// TestRender_LargeBodyToDiscardAllocatesOneCopy is the memory pin for the
// direct-write contract: rendering an 8 MiB body into a writer that keeps
// nothing must not allocate a second copy of the page. Measured on 2027-01-01
// with this test (go test ./internal/theme/ -run TestRender_LargeBodyToDiscardAllocatesOneCopy -v -count=3):
//
//	before (main 8d57e307, internal buffer): 16.8 MB allocated (≈ +2× body)
//	after (direct write):                     8.4 MB allocated
//
// The bound is the midpoint of the two. With the internal buffer restored the
// measurement moves back to ~16.8 MB and fails this test. The bound is
// structural — a whole extra body copy — and it passed the -race CI run.
func TestRender_LargeBodyToDiscardAllocatesOneCopy(t *testing.T) {
	body := strings.Repeat("a", 8<<20)                              // built before the measurement window
	data := struct{ Body template.HTML }{Body: template.HTML(body)} //nolint:gosec // test data
	e, err := NewEngine(testFS(map[string]string{
		"templates/post.html": `{{define "content"}}{{.Body}}{{end}}`,
	}))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Warm up once so lazy initialization is not counted.
	if err := e.Render(context.Background(), io.Discard, "templates/post.html", data); err != nil {
		t.Fatalf("warm-up Render: %v", err)
	}

	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	if err := e.Render(context.Background(), io.Discard, "templates/post.html", data); err != nil {
		t.Fatalf("Render: %v", err)
	}
	runtime.ReadMemStats(&m1)

	got := m1.TotalAlloc - m0.TotalAlloc
	const bound = 12_600_000 // midpoint of the two measured numbers above
	if got > bound {
		t.Fatalf("rendering an 8 MiB body into a discard writer allocated %.1f MB, over the %.1f MB bound: the page is being copied", float64(got)/1e6, float64(bound)/1e6)
	}
}
