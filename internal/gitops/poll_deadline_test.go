package gitops

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type pullFunc func(ctx context.Context, call int64) (bool, error)

type funcPuller struct {
	calls atomic.Int64
	pull  pullFunc
}

func (f *funcPuller) CloneOrPull(ctx context.Context, _, _, _ string) (bool, error) {
	return f.pull(ctx, f.calls.Add(1))
}

func slogTo(buf *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// startPoll must run inside a synctest bubble: the ticker and the limit then use
// the fake clock.
func startPoll(t *testing.T, pull pullFunc, rescan ContentReloader) (*PollStrategy, *funcPuller, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	if rescan == nil {
		rescan = func() error { return nil }
	}
	s, err := NewPollStrategy(30*time.Second, rescan, slogTo(logs))
	if err != nil {
		t.Fatal(err)
	}
	puller := &funcPuller{pull: pull}
	s.SetPuller(puller, "https://user:s3cretT0ken@host/x.git", "main", "content")
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, puller, logs
}

func stalled(ctx context.Context, _ int64) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func TestPollStrategy_StalledPullFailsAtTheLimit(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s, puller, logs := startPoll(t, stalled, nil)
		defer func() { _ = s.Stop(context.Background()) }()

		time.Sleep(30*time.Second + 10*time.Minute + time.Second)
		synctest.Wait()
		if n := strings.Count(logs.String(), `level=ERROR msg="poll pull failed"`); n != 1 {
			t.Fatalf("after one limit: %d ERROR lines, want 1:\n%s", n, logs.String())
		}
		if n := puller.calls.Load(); n != 2 {
			t.Fatalf("after one limit: %d pulls, want the next one to run", n)
		}

		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if n := strings.Count(logs.String(), `level=ERROR msg="poll pull failed"`); n != 2 {
			t.Fatalf("after two limits: %d ERROR lines, want 2", n)
		}
	})
}

func TestPollStrategy_CloneLongerThanTheIntervalCompletes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var reloads atomic.Int64
		s, _, logs := startPoll(t, func(ctx context.Context, call int64) (bool, error) {
			if call > 1 {
				return false, nil
			}
			select {
			case <-time.After(5 * time.Minute):
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}, func() error { reloads.Add(1); return nil })
		defer func() { _ = s.Stop(context.Background()) }()

		time.Sleep(7 * time.Minute)
		synctest.Wait()
		if reloads.Load() != 1 {
			t.Fatalf("reloads = %d, want 1:\n%s", reloads.Load(), logs.String())
		}
	})
}

func TestPollStrategy_Stop(t *testing.T) {
	t.Parallel()

	for _, obeys := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			s, _, logs := startPoll(t, func(ctx context.Context, call int64) (bool, error) {
				if obeys {
					return stalled(ctx, call)
				}
				<-release // a pull that ignores the cancel
				return false, nil
			}, nil)
			time.Sleep(31 * time.Second)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			first := make(chan error, 1)
			go func() { first <- s.Stop(ctx) }()
			time.Sleep(6 * time.Second)
			synctest.Wait()

			var want error
			if !obeys {
				want = context.DeadlineExceeded
			}
			select {
			case err := <-first:
				if again := s.Stop(context.Background()); !errors.Is(err, want) || !errors.Is(again, want) {
					t.Errorf("obeys=%v: Stop = %v, then %v, want %v", obeys, err, again, want)
				}
			default:
				t.Errorf("obeys=%v: Stop did not return when its context ended", obeys)
			}
			out := logs.String()
			if strings.Contains(out, "s3cretT0ken") {
				t.Errorf("the token leaked:\n%s", out)
			}
			warn := `level=WARN msg="poll sync: the in-flight pull did not finish inside the stop budget" action=poll_pull_abandoned`
			if got := strings.Contains(out, warn); got == obeys {
				t.Errorf("obeys=%v: WARN for an abandoned pull = %v:\n%s", obeys, got, out)
			}
			cancelled := strings.Contains(out, `level=INFO msg="poll pull cancelled`)
			if obeys && (!cancelled || strings.Contains(out, "level=ERROR")) {
				t.Errorf("a cancel by shutdown is not a failure:\n%s", out)
			}
			close(release)
			synctest.Wait()
		})
	}
}
