package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/server"
)

// TestWithStaticScan_FailedReloadDoesNotScan: a reload that failed must not look
// successful, and must not start a check.
func TestWithStaticScan_FailedReloadDoesNotScan(t *testing.T) {
	wantErr := errors.New("reload failed")
	scanned := 0
	wrapped := withStaticScan(func() error { return wantErr }, func() { scanned++ })

	err := wrapped()
	if !errors.Is(err, wantErr) {
		t.Fatalf("wrapped() = %v, want the reload's own error", err)
	}
	if scanned != 0 {
		t.Fatalf("the check ran after a failed reload")
	}

	ok := withStaticScan(func() error { return nil }, func() { scanned++ })
	if err := ok(); err != nil {
		t.Fatalf("wrapped() = %v, want nil", err)
	}
	if scanned != 1 {
		t.Fatalf("checks after a successful reload = %d, want 1", scanned)
	}
}

// panicFS panics on every operation, so the scan fails where it lists static/.
type panicFS struct{}

func (panicFS) Open(string) (fs.File, error) { panic("fixture: listing panicked") }

// TestStaticScanner_PanicIsReportedAndALaterTriggerRuns: a panic inside the check
// is logged with complete=false and does not stop the next trigger.
func TestStaticScanner_PanicIsReportedAndALaterTriggerRuns(t *testing.T) {
	log := &lockedBuffer{}
	scanner := server.NewStaticScanner(panicFS{}, panicFS{}, slog.New(slog.NewTextHandler(log, nil)))

	waitFor := func(n int) {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Count(log.String(), `msg="static scan completed"`) >= n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("waited for %d scan lines; log:\n%s", n, log.String())
	}

	scanner.Trigger()
	waitFor(1)
	if !strings.Contains(log.String(), "complete=false") {
		t.Fatalf("a panicking scan did not report complete=false:\n%s", log.String())
	}
	if !strings.Contains(log.String(), `msg="static scan panicked"`) {
		t.Fatalf("the panic was not logged:\n%s", log.String())
	}

	scanner.Trigger()
	waitFor(2)
}
