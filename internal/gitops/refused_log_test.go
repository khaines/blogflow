package gitops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// configAcceptsRepoURL reports whether the credential rule accepts raw; the
// refused rows of the table fail loudly if a go-git change makes one of them
// acceptable, so the row cannot silently test nothing.
func configAcceptsRepoURL(t *testing.T, raw string) bool {
	t.Helper()
	return config.CheckRepoURLCredentials(raw, false) == nil
}

// A repository URL the credential rule refuses is logged as the fixed
// placeholder, never in any part, on the lines that sanitize a value no
// refusal has checked yet (#540).

// TestLogSafeRepoURL pins the helper's whole contract: SanitizeURL's output
// for every accepted shape, the placeholder for every refused shape.
func TestLogSafeRepoURL(t *testing.T) {
	if refusedURLPlaceholder == unparseableURLPlaceholder || refusedURLPlaceholder == "[REDACTED]" {
		t.Fatalf("the refused placeholder must be distinct from the other placeholders")
	}
	for _, row := range []struct {
		name, in, want, secret string
	}{
		{"a plain https URL", "https://github.com/o/r.git", "https://github.com/o/r.git", ""},
		{"https with userinfo", "https://tok@h/o/r.git", "https://h/o/r.git", ""},
		{"scp style", "git@h:o/r.git", "git@h:o/r.git", ""},
		{"an encoded fragment", "ssh://h/r%231.git", "ssh://h/r%231.git", ""},
		{"dev-mode plaintext", "http://h/r", "http://h/r", ""},
		{"the empty value", "", "", ""},
		{"another scheme with a query", "ftp://h/r%3Faccess_token=X", refusedURLPlaceholder, "access_token"},
		{"a query", "https://h/r?access_token=X", refusedURLPlaceholder, "access_token"},
		{"a fragment", "https://h/r#f", refusedURLPlaceholder, "#f"},
		{"a leading space", " https://h/r", refusedURLPlaceholder, "https://h/r"},
		{"a colon in the scp user", "user:pw@h:o/r.git", refusedURLPlaceholder, "pw"},
		{"a malformed scheme", "ht tp://h/r", refusedURLPlaceholder, "ht tp"},
	} {
		t.Run(row.name, func(t *testing.T) {
			if row.secret != "" && configAcceptsRepoURL(t, row.in) {
				t.Fatalf("%q is no longer refused; the row tests nothing", row.in)
			}
			if got := logSafeRepoURL(row.in); got != row.want {
				t.Errorf("logSafeRepoURL(%q) = %q, want %q", row.in, got, row.want)
			}
			if row.secret != "" {
				if got := logSafeRepoURL(row.in); strings.Contains(got, row.secret) {
					t.Errorf("logSafeRepoURL(%q) = %q, which carries part of the secret %q", row.in, got, row.secret)
				}
			}
		})
	}
}

// TestSyncWorker_RefusedURLLinesUseThePlaceholder covers the worker's repo
// field: the outcome line of a refused pull and the abandoned-pull line of
// Stop. The run is still a refusal — the outcome line carries the refusal —
// and the repo attribute is the placeholder in both lines.
func TestSyncWorker_RefusedURLLinesUseThePlaceholder(t *testing.T) {
	const raw = "ftp://h/r%3Faccess_token=X"

	t.Run("the outcome line", func(t *testing.T) {
		logs := &syncBuffer{}
		p, err := NewPuller(&AuthConfig{Method: AuthNone}, slogTo(logs))
		must(t, err)
		w := newSyncWorker("webhook", func() error { return nil }, slogTo(logs), 0)
		w.SetPuller(p, raw, "master", t.TempDir())
		w.runOnce(context.Background(), triggerWebhook)

		out := logs.String()
		if !strings.Contains(out, ErrRepoURLRefused.Error()) {
			t.Errorf("the run is not recorded as a refusal:\n%s", out)
		}
		if !strings.Contains(out, refusedURLPlaceholder) {
			t.Errorf("no placeholder in:\n%s", out)
		}
		if strings.Contains(out, "access_token") || strings.Contains(out, "ftp://") {
			t.Errorf("part of the refused URL is in:\n%s", out)
		}
	})

	t.Run("the abandoned-pull line", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{})
		logs := &syncBuffer{}
		w := newSyncWorker("poll", func() error { return nil }, slogTo(logs), 0)
		w.deliveries = make(chan struct{}, 1) // newSyncWorker leaves it nil; the strategies set it
		w.SetPuller(&funcPuller{pull: func(context.Context, int64) (bool, error) {
			close(entered)
			<-release
			return false, nil
		}}, raw, "master", t.TempDir())
		w.mu.Lock()
		w.start(context.Background())
		w.started = true // the strategies set this in their Start; the worker alone does not
		w.mu.Unlock()
		w.deliveries <- struct{}{}
		<-entered

		stopCtx, stopCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer stopCancel()
		err := w.Stop(stopCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Stop = %v, want DeadlineExceeded", err)
		}
		close(release)
		<-w.done

		out := logs.String()
		if !strings.Contains(out, "poll_pull_abandoned") {
			t.Fatalf("no abandoned-pull line:\n%s", out)
		}
		if !strings.Contains(out, refusedURLPlaceholder) {
			t.Errorf("no placeholder in:\n%s", out)
		}
		if strings.Contains(out, "access_token") || strings.Contains(out, "ftp://") {
			t.Errorf("part of the refused URL is in:\n%s", out)
		}
	})
}

// TestClone_RefusedURLLineUsesThePlaceholder calls clone directly with a
// refused value: the "cloning repository" line carries the placeholder. The
// value is refused before any transport dials, so the clone fails without a
// connection; the assertion is on that line only.
func TestClone_RefusedURLLineUsesThePlaceholder(t *testing.T) {
	const raw = "ftp://h/r%3Faccess_token=X"
	logs := &syncBuffer{}
	p, err := NewPuller(&AuthConfig{Method: AuthNone}, slogTo(logs))
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = p.clone(ctx, raw, "master", t.TempDir())

	line := ""
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "cloning repository") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("no cloning line:\n%s", logs.String())
	}
	if !strings.Contains(line, refusedURLPlaceholder) {
		t.Errorf("no placeholder in %q", line)
	}
	if strings.Contains(line, "access_token") || strings.Contains(line, "ftp://") {
		t.Errorf("part of the refused URL is in %q", line)
	}
}

// TestWarnRemoteOverride_RefusedPersistedURL covers the one value that no
// config check has seen: a saved origin in .git/config. A hand-edited origin
// of a refused shape is logged as the placeholder, never in any part.
func TestWarnRemoteOverride_RefusedPersistedURL(t *testing.T) {
	for _, raw := range []string{"ftp://h/r%3Faccess_token=X", "https://h/r%3Faccess_token=X"} {
		logs := &syncBuffer{}
		p, err := NewPuller(&AuthConfig{Method: AuthNone}, slogTo(logs))
		must(t, err)
		p.warnRemoteOverride(t.TempDir(), raw, "https://github.com/o/r.git", false, false)

		out := logs.String()
		if !strings.Contains(out, `persisted="`+refusedURLPlaceholder+`"`) {
			t.Errorf("no placeholder in the persisted field:\n%s", out)
		}
		if strings.Contains(out, "access_token") || strings.Contains(out, raw) {
			t.Errorf("part of the refused URL is in:\n%s", out)
		}
	}
}
