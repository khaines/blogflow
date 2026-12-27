package gitops_test

import (
	"context"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/gitops"
)

// fakePuller implements gitops.PullExecutor for testing.
type fakePuller struct{}

func (*fakePuller) CloneOrPull(context.Context, string, string, string) (bool, error) {
	return false, nil
}

func newTestPollStrategy(t *testing.T, interval time.Duration, puller gitops.PullExecutor, reloader gitops.ContentReloader) *gitops.PollStrategy {
	t.Helper()
	s, err := gitops.NewPollStrategy(interval, reloader, logger())
	if err != nil {
		t.Fatalf("NewPollStrategy: %v", err)
	}
	s.SetPuller(puller, "https://example.com/repo.git", "main", t.TempDir())
	return s
}

func TestPollStrategy_StopIsIdempotent(t *testing.T) {
	t.Parallel()

	puller := &fakePuller{}

	s := newTestPollStrategy(t, 30*time.Second, puller, noop)

	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancel()

	// Stop twice — should not panic or return error
	if err := s.Stop(context.Background()); err != nil {
		t.Errorf("first Stop: %v", err)
	}
	if err := s.Stop(context.Background()); err != nil {
		t.Errorf("second Stop: %v", err)
	}
}

func TestPollStrategy_StartWithoutPuller(t *testing.T) {
	t.Parallel()

	s, err := gitops.NewPollStrategy(30*time.Second, noop, logger())
	if err != nil {
		t.Fatalf("NewPollStrategy: %v", err)
	}
	// Don't call SetPuller

	err = s.Start(context.Background())
	if err == nil {
		t.Fatal("expected error when starting without puller")
	}
}

func TestPollStrategy_Name(t *testing.T) {
	t.Parallel()

	s := newTestPollStrategy(t, 30*time.Second, &fakePuller{}, noop)
	if got := s.Name(); got != "poll" {
		t.Errorf("Name() = %q, want %q", got, "poll")
	}
}

func TestNewPollStrategy_IntervalTooShort(t *testing.T) {
	t.Parallel()

	_, err := gitops.NewPollStrategy(10*time.Second, noop, logger())
	if err == nil {
		t.Fatal("expected error for interval < 30s")
	}
}

func TestNewPollStrategy_NilReloader(t *testing.T) {
	t.Parallel()

	_, err := gitops.NewPollStrategy(30*time.Second, nil, logger())
	if err == nil {
		t.Fatal("expected error for nil reloader")
	}
}

func TestPollStrategy_DoubleStartReturnsError(t *testing.T) {
	t.Parallel()

	puller := &fakePuller{}
	s := newTestPollStrategy(t, 30*time.Second, puller, noop)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := s.Start(ctx); err != nil {
		t.Fatalf("first Start: %v", err)
	}

	if err := s.Start(ctx); err == nil {
		t.Fatal("expected error on second Start")
	}

	cancel()
	_ = s.Stop(ctx)
}

func TestPollStrategy_StopWithoutStart(t *testing.T) {
	t.Parallel()

	s, err := gitops.NewPollStrategy(30*time.Second, noop, logger())
	if err != nil {
		t.Fatalf("NewPollStrategy: %v", err)
	}

	// Stop without Start should not block or error
	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("Stop without Start: %v", err)
	}
}
