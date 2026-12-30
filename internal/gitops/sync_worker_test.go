package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/khaines/blogflow/internal/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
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

// newAddressIP gives every delivery an address of its own.
type newAddressIP struct{ n atomic.Int64 }

func (a *newAddressIP) ClientIP(*http.Request) string {
	n := a.n.Add(1)
	return fmt.Sprintf("10.0.%d.%d", n/256, n%256)
}

// timedWorker is a strategy from NewStrategy on the fake clock of a synctest
// bubble, with the real gap. It is its own puller and notes each pull.
type timedWorker struct {
	worker *syncWorker
	hook   *WebhookStrategy // nil with poll
	logs   *safeBuffer
	begin  time.Time
	stop   func()

	pull    pullFunc
	mu      sync.Mutex
	starts  []time.Duration
	running int
	overlap bool
}

func (w *timedWorker) CloneOrPull(ctx context.Context, _, _, _ string) (bool, error) {
	w.mu.Lock()
	w.starts = append(w.starts, time.Since(w.begin))
	call := int64(len(w.starts))
	w.running++
	w.overlap = w.overlap || w.running > 1
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.running--
		w.mu.Unlock()
	}()

	return w.pull(ctx, call)
}

// takes is a pull that lasts d, unless its context ends first.
func takes(d time.Duration, changed bool) pullFunc {
	return func(ctx context.Context, _ int64) (bool, error) {
		select {
		case <-time.After(d):
			return changed, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func startTimed(t *testing.T, strategy, interval string, pull pullFunc, rescan ContentReloader) *timedWorker {
	t.Helper()
	w := &timedWorker{logs: newSafeBuffer(), begin: time.Now(), pull: pull}
	if rescan == nil {
		rescan = func() error { return nil }
	}
	s, err := NewStrategy(&config.SyncConfig{
		Strategy: strategy, PollInterval: interval,
		Webhook: config.WebhookConfig{Path: "/hooks/git", Secret: workerSecret, RateLimit: 1},
	}, rescan, slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), &newAddressIP{})
	must(t, err)
	switch v := s.(type) {
	case *WebhookStrategy:
		v.SetPuller(w, "https://user:s3cretT0ken@example.com/repo.git", "main", t.TempDir())
		w.hook, w.worker = v, &v.syncWorker
	case *PollStrategy:
		v.SetPuller(w, "https://user:s3cretT0ken@example.com/repo.git", "main", t.TempDir())
		w.worker = &v.syncWorker
	}
	ctx, cancel := context.WithCancel(context.Background())
	must(t, s.Start(ctx))
	w.stop = func() {
		cancel()
		<-w.worker.done
	}

	return w
}

// at sleeps until d after the start and lets the worker settle.
func (w *timedWorker) at(d time.Duration) {
	time.Sleep(d - time.Since(w.begin))
	synctest.Wait()
}

// deliver serves one signed delivery, which must be accepted.
func (w *timedWorker) deliver(t *testing.T) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	must(t, err)
	req := httptest.NewRequest(http.MethodPost, "/hooks/git", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", signWorkerPayload(payload))
	req.Header.Set("X-GitHub-Event", "push")
	rec := httptest.NewRecorder()
	w.hook.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("delivery status = %d, want 200", rec.Code)
	}
}

var triggerAttr = regexp.MustCompile(`outcome=\S+ trigger=(\w+)`)

// timeline lists the pulls so far: the second each started in, then w or p for
// the trigger of its outcome line.
func (w *timedWorker) timeline() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	labels := triggerAttr.FindAllStringSubmatch(w.logs.String(), -1)
	var out []string
	for i, start := range w.starts {
		label := "?" // still running
		if i < len(labels) {
			label = labels[i][1][:1]
		}
		out = append(out, fmt.Sprintf("%d%s", int(start.Seconds()), label))
	}

	return strings.Join(out, " ")
}

func TestSyncWorker_Schedule(t *testing.T) {
	const sec = time.Second
	// A delivery every second for 10 minutes: one pull each 10 seconds.
	var flood []int
	flooded := []string{}
	for i := 1; i <= 600; i++ {
		flood = append(flood, i)
		if i%10 == 1 {
			flooded = append(flooded, fmt.Sprintf("%dw", i))
		}
	}
	flooded = append(flooded, "601w") // the last ones
	failFirst := func(ctx context.Context, call int64) (bool, error) {
		if call == 1 {
			return false, errors.New("down")
		}
		return takes(sec, false)(ctx, call)
	}
	panicFirst := func(ctx context.Context, call int64) (bool, error) {
		if call == 1 {
			panic("boom")
		}
		return takes(sec, false)(ctx, call)
	}

	for _, tc := range []struct {
		name, strategy, interval string
		pull                     pullFunc
		deliveries               []int // seconds after the start
		until                    time.Duration
		want                     string
	}{
		{"idle", "webhook", "30s", takes(sec, false), nil, 100 * sec, "30p 61p 92p"},
		{"idle with poll", "poll", "30s", takes(sec, false), nil, 100 * sec, "30p 61p 92p"},
		{"idle without an interval", "webhook", "", takes(sec, false), nil, time.Hour, ""},
		{"a delivery during a long pull gets the next one", "webhook", "30s", takes(45*sec, false), []int{1, 5}, 170 * sec, "1w 46w 121p"},
		{"the interval counts from the end of a pull", "webhook", "30s", takes(45*sec, false), []int{1}, 125 * sec, "1w 76p"},
		{"a delivery before the interval ends", "webhook", "30s", takes(sec, false), []int{29}, 65 * sec, "29w 60p"},
		{"deliveries while the gap is waited out", "webhook", "30s", takes(sec, false), []int{1, 3, 6}, 25 * sec, "1w 11w"},
		{"a delivery just after a tick", "webhook", "30s", takes(sec, false), []int{32, 34}, 50 * sec, "30p 40w"},
		{"a delivery during a tick's pull", "webhook", "30s", takes(5*sec, false), []int{32}, 50 * sec, "30p 40w"},
		{"a failed pull is tried again", "webhook", "30s", failFirst, []int{1}, 40 * sec, "1w 31p"},
		{"a panic does not end the interval", "webhook", "30s", panicFirst, nil, 70 * sec, "30p 60p"},
		{"a delivery every second", "webhook", "30s", takes(sec, false), flood, 605 * sec, strings.Join(flooded, " ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := startTimed(t, tc.strategy, tc.interval, tc.pull, nil)
				defer w.stop()
				for _, s := range tc.deliveries {
					w.at(time.Duration(s) * sec)
					w.deliver(t)
				}
				w.at(tc.until)
				if got := w.timeline(); got != tc.want {
					t.Errorf("pulls = %q, want %q", got, tc.want)
				}
				if w.overlap {
					t.Error("two pulls ran at once")
				}
			})
		})
	}
}

// A delivery that waits when the interval ends: the tick may win the select,
// and the one run that follows is still the delivery's.
func TestSyncWorker_DeliveryAndTickAtOnce(t *testing.T) {
	// 200 runs, because select picks at random between the two.
	for range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		logs := newSafeBuffer()
		w := newSyncWorker("webhook", func() error { return nil }, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), time.Nanosecond)
		w.deliveries = make(chan struct{}, 1)
		w.deliveries <- struct{}{}
		w.SetPuller(&funcPuller{pull: func(context.Context, int64) (bool, error) {
			cancel() // one run
			return false, nil
		}}, "https://example.com/repo.git", "main", "content")
		w.start(ctx)
		<-w.done
		if !strings.Contains(logs.String(), "trigger=webhook") {
			t.Fatalf("a run that served a delivery:\n%s", logs.String())
		}
	}
}

func TestSyncWorker_PullLimit(t *testing.T) {
	const limit = 10 * time.Minute
	for _, tc := range []struct {
		name, strategy, interval string
		start                    time.Duration // of the first pull
	}{
		{"delivery", "webhook", "", time.Second},
		{"webhook interval", "webhook", "30s", 30 * time.Second},
		{"poll", "poll", "30s", 30 * time.Second},
	} {
		run := func(t *testing.T, pull pullFunc, check func(*testing.T, *timedWorker)) {
			synctest.Test(t, func(t *testing.T) {
				w := startTimed(t, tc.strategy, tc.interval, pull, nil)
				defer w.stop()
				if tc.interval == "" {
					w.at(tc.start)
					w.deliver(t)
				}
				check(t, w)
			})
		}
		t.Run(tc.name+" completes just under the limit", func(t *testing.T) {
			run(t, takes(limit-time.Second, true), func(t *testing.T, w *timedWorker) {
				w.at(tc.start + limit)
				if !strings.Contains(w.logs.String(), "outcome=changed") {
					t.Errorf("not published:\n%s", w.logs.String())
				}
			})
		})
		t.Run(tc.name+" that hangs ends at the limit", func(t *testing.T) {
			run(t, takes(24*time.Hour, false), func(t *testing.T, w *timedWorker) {
				w.at(tc.start + limit - time.Second)
				if tc.interval == "" {
					for range 100 {
						w.deliver(t) // each is accepted at once, and they cost one pull
					}
				}
				if strings.Contains(w.logs.String(), "outcome=") {
					t.Fatalf("ended before the limit:\n%s", w.logs.String())
				}
				w.at(tc.start + limit + time.Second)
				if !strings.Contains(w.logs.String(), "outcome=pull_failed") {
					t.Fatalf("still running after the limit:\n%s", w.logs.String())
				}
				if tc.interval == "" {
					w.at(tc.start + 3*limit)
					if n := len(w.starts); n != 2 {
						t.Errorf("pulls = %d, want 2", n)
					}
				}
			})
		})
	}
}

// runEnding is one way a run can end.
type runEnding struct {
	name       string
	changed    bool
	pullErr    error
	panics     any
	rescan     ContentReloader
	noCheckout bool

	outcome string
	level   slog.Level
	msg     string // without the strategy prefix and the retry
	byHand  string // the end of the line without an interval

	// wantPresent pins the checkout_present attribute of the line, when the
	// case names one.
	wantPresent string

	// gaugeMoves is true when the run updates the freshness gauge: the two
	// successes. Every other end leaves it untouched.
	gaugeMoves bool
}

func runEndings() []runEnding {
	boom := errors.New("boom")
	ok := func() error { return nil }
	return []runEnding{
		{name: "changed", changed: true, rescan: ok, outcome: "changed", level: slog.LevelInfo, msg: "content updated", gaugeMoves: true},
		{name: "unchanged", rescan: ok, outcome: "unchanged", level: slog.LevelInfo, msg: "already up to date — nothing to reload", gaugeMoves: true},
		{
			name: "pull failed", pullErr: boom, rescan: ok, outcome: "pull_failed", level: slog.LevelWarn,
			msg: "pull failed — still serving the current content", byHand: "; push again or redeliver to retry",
		},
		{
			name: "pull failed, no checkout", pullErr: boom, rescan: ok, noCheckout: true, outcome: "pull_failed", level: slog.LevelError,
			msg: "pull failed and there is no checkout to serve; check the remote and the credentials", byHand: ", then push again",
		},
		{
			name: "pull panicked", panics: boom, rescan: ok, outcome: "pull_failed", level: slog.LevelError,
			msg: "the pull panicked — still serving the current content", byHand: "; push again or redeliver to retry",
		},
		{
			name: "pull panicked, no checkout", panics: boom, rescan: ok, noCheckout: true, outcome: "pull_failed", level: slog.LevelError,
			msg: "the pull panicked and there is no checkout to serve", byHand: "; push again or redeliver to retry",
			wantPresent: "false",
		},
		{
			name: "rescan failed", changed: true, rescan: func() error { return boom }, outcome: "reload_failed", level: slog.LevelError,
			msg: "pulled new content but the rescan failed — still serving the previous content; fix the content error", byHand: " and push again",
		},
		{
			name: "rescan panicked", changed: true, rescan: func() error { panic(boom) }, outcome: "reload_failed", level: slog.LevelError,
			msg: "the rescan panicked — still serving the previous content; fix the content error", byHand: " and push again",
		},
	}
}

// lineHandler calls seen with each record that has an outcome.
type lineHandler struct {
	slog.Handler
	seen func(slog.Record, map[string]string)
}

func (h lineHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h lineHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	if attrs["outcome"] != "" {
		h.seen(r, attrs)
	}
	return nil
}

// syncCounts reads the counter and the histogram's count of one outcome: two
// values for webhook, then two for poll.
func syncCounts(t *testing.T, outcome string) [4]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	must(t, err)
	var c [4]float64
	for i, trigger := range []string{"webhook", "poll"} {
		c[2*i] = testutil.ToFloat64(syncPullTotal.WithLabelValues(trigger, outcome))
		c[2*i+1] = float64(histogramSampleCount(t, families, trigger, outcome))
	}
	return c
}

// gaugeValue reads the freshness gauge for one strategy, creating the series
// when absent (0).
func gaugeValue(t *testing.T, strategy string) float64 {
	t.Helper()
	return testutil.ToFloat64(syncLastSuccessTimestamp.WithLabelValues(strategy))
}

// Each end of a run is counted once, under its trigger, before its one line.
// The freshness gauge moves on the two successes and on nothing else. Not
// parallel: the counters and the gauge are global.
func TestSyncWorker_Outcomes(t *testing.T) {
	for _, tc := range runEndings() {
		for _, by := range []struct {
			strategy, trigger string
			interval          time.Duration
		}{
			{"webhook", "webhook", 0},
			{"webhook", "webhook", time.Minute},
			{"webhook", "poll", time.Minute},
			{"poll", "poll", time.Minute},
		} {
			t.Run(fmt.Sprintf("%s/%s %s %s", tc.name, by.strategy, by.trigger, by.interval), func(t *testing.T) {
				level, msg := tc.level, by.strategy+" sync: "+tc.msg
				if tc.outcome == "unchanged" && by.trigger == "poll" {
					level = slog.LevelDebug
				}
				switch {
				case tc.byHand == "":
				case by.interval > 0:
					msg += "; BlogFlow tries again within sync.poll_interval"
				default:
					msg += tc.byHand
				}
				want := syncCounts(t, tc.outcome)
				first := 0
				if by.trigger == "poll" {
					first = 2
				}
				want[first]++
				want[first+1]++

				lines := 0
				// The gauge read happens before the handler is built so the handler can
				// compare the at-line value with it: the record must happen before the
				// outcome line, not after it. Not parallel: the gauge is global.
				gaugeBefore := gaugeValue(t, by.strategy)
				logger := slog.New(lineHandler{seen: func(r slog.Record, attrs map[string]string) {
					lines++
					if got := syncCounts(t, tc.outcome); got != want {
						t.Errorf("counts at the line = %v, want %v", got, want)
					}
					if r.Level != level || r.Message != msg {
						t.Errorf("line = %s %q, want %s %q", r.Level, r.Message, level, msg)
					}
					if attrs["trigger"] != by.trigger || attrs["outcome"] != tc.outcome {
						t.Errorf("trigger=%s outcome=%s, want %s %s", attrs["trigger"], attrs["outcome"], by.trigger, tc.outcome)
					}
					if tc.wantPresent != "" && attrs["checkout_present"] != tc.wantPresent {
						t.Errorf("checkout_present = %q, want %q on %q", attrs["checkout_present"], tc.wantPresent, tc.name)
					}
					gaugeAtLine := gaugeValue(t, by.strategy)
					switch {
					case tc.gaugeMoves:
						if !(gaugeAtLine > gaugeBefore) {
							t.Errorf("the freshness gauge is %v at the line, want more than %v: the record must happen before the line", gaugeAtLine, gaugeBefore)
						}
					case gaugeAtLine != gaugeBefore:
						t.Errorf("the freshness gauge moved to %v at the line on %q, want %v", gaugeAtLine, tc.name, gaugeBefore)
					}
				}})
				dest := t.TempDir()
				if !tc.noCheckout {
					// A real checkout: a stub .git would not count as one.
					seedCheckout(t, dest)
				}
				w := newSyncWorker(by.strategy, tc.rescan, logger, by.interval)
				w.SetPuller(&funcPuller{pull: func(context.Context, int64) (bool, error) {
					if tc.panics != nil {
						panic(tc.panics)
					}
					return tc.changed, tc.pullErr
				}}, "https://example.com/repo.git", "main", dest)
				w.runOnce(context.Background(), by.trigger)
				gaugeAfter := gaugeValue(t, by.strategy)
				switch {
				case tc.gaugeMoves:
					if !(gaugeAfter > gaugeBefore) {
						t.Errorf("the freshness gauge is %v after a successful run, want more than %v", gaugeAfter, gaugeBefore)
					}
					if now := float64(time.Now().Unix()); gaugeAfter < now-60 || gaugeAfter > now+60 {
						t.Errorf("the freshness gauge is %v, not within 60 s of now", gaugeAfter)
					}
				case gaugeAfter != gaugeBefore:
					t.Errorf("the freshness gauge moved from %v to %v on %q", gaugeBefore, gaugeAfter, tc.name)
				}
				if lines != 1 {
					t.Errorf("%d lines with an outcome, want 1", lines)
				}
			})
		}
	}
}

// The content updated line names the commit the checkout holds, read from a
// real repository; the unchanged line carries no revision.
func TestSyncWorker_RevisionOnUpdatedLine(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, false)
	want := commitTree(t, repo, "main", tree{"posts/a.md": "hello"})
	must(t, repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main"))))

	var changed, unchanged map[string]string
	logger := slog.New(lineHandler{seen: func(r slog.Record, attrs map[string]string) {
		if attrs["outcome"] == "changed" {
			changed = attrs
		} else {
			unchanged = attrs
		}
	}})

	w := newSyncWorker("poll", func() error { return nil }, logger, 0)
	w.SetPuller(&funcPuller{pull: func(_ context.Context, call int64) (bool, error) {
		return call == 1, nil
	}}, "https://example.com/repo.git", "main", dir)

	w.runOnce(context.Background(), "poll")
	if changed == nil {
		t.Fatal("no line with outcome=changed")
	}
	if got := changed["revision"]; got != want.String() {
		t.Errorf("revision = %q, want %q", got, want.String())
	}

	w.runOnce(context.Background(), "poll")
	if unchanged == nil {
		t.Fatal("no line with outcome=unchanged")
	}
	if _, ok := unchanged["revision"]; ok {
		t.Errorf("the unchanged line carries revision %q, want none", unchanged["revision"])
	}
}

// TestSyncWorker_RevisionIsTheLastAttribute pins invariant 2 of #531: on both
// the webhook and the poll "content updated" lines, revision is the last
// attribute. The map-based handler above loses the order, so this test reads the
// record's attributes in order; a reorder must fail it. The two successes move
// the webhook and poll gauge. Not parallel: the gauge is global.
func TestSyncWorker_RevisionIsTheLastAttribute(t *testing.T) {
	for _, strategy := range []string{"webhook", "poll"} {
		t.Run(strategy, func(t *testing.T) {
			dir := t.TempDir()
			repo := newRepo(t, dir, false)
			want := commitTree(t, repo, "main", tree{"posts/a.md": "hello"})
			must(t, repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main"))))

			var keys []string
			var attrs map[string]string
			logger := slog.New(lineHandler{seen: func(r slog.Record, got map[string]string) {
				keys = nil
				r.Attrs(func(a slog.Attr) bool {
					keys = append(keys, a.Key)
					return true
				})
				attrs = got
			}})
			w := newSyncWorker(strategy, func() error { return nil }, logger, 0)
			w.SetPuller(&funcPuller{pull: func(context.Context, int64) (bool, error) {
				return true, nil
			}}, "https://example.com/repo.git", "main", dir)
			w.runOnce(context.Background(), strategy)

			if attrs == nil || attrs["outcome"] != "changed" {
				t.Fatalf("no line with outcome=changed; keys = %v", keys)
			}
			if got := attrs["revision"]; got != want.String() {
				t.Errorf("revision = %q, want %q", got, want.String())
			}
			last := ""
			if len(keys) > 0 {
				last = keys[len(keys)-1]
			}
			if last != "revision" {
				t.Errorf("the last attribute is %q, want revision last (keys = %v)", last, keys)
			}
		})
	}
}

// Two successes inside one second are distinguishable: the gauge holds sub-second time. The sleep
// is load-bearing: records closer than the float64 ULP at 1.8e9 (about 238 ns) can round to equal,
// and time.Sleep guarantees at least its duration — do not remove it.
func TestRecordSyncSuccessSubSecond(t *testing.T) {
	RecordSyncSuccess("watch")
	first := gaugeValue(t, "watch")
	time.Sleep(time.Millisecond)
	RecordSyncSuccess("watch")
	second := gaugeValue(t, "watch")
	if !(second > first) {
		t.Errorf("two records inside one second are indistinguishable: %v then %v", first, second)
	}
}

// After a failed rescan and after a failed pull, the next good pull rescans once,
// also without a new commit.
func TestSyncWorker_WhatRescansNext(t *testing.T) {
	for _, strategy := range []string{"webhook", "poll"} {
		for _, failed := range []string{"rescan", "pull"} {
			t.Run(strategy+" after a failed "+failed, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var rescans atomic.Int64
					w := startTimed(t, strategy, "30s", func(_ context.Context, call int64) (bool, error) {
						if failed == "pull" && call == 1 {
							return false, errors.New("down")
						}
						return failed == "rescan" && call == 1, nil
					}, func() error {
						if rescans.Add(1) == 1 && failed == "rescan" {
							return errors.New("scan failed")
						}
						return nil
					})
					defer w.stop()

					// The rescans after each of the three pulls.
					want := []int64{1, 2, 2}
					if failed == "pull" {
						want = []int64{0, 1, 1}
					}
					var got []int64
					for i := range want {
						w.at(time.Duration(i+1)*30*time.Second + time.Second)
						got = append(got, rescans.Load())
					}
					if !slices.Equal(got, want) {
						t.Errorf("rescans = %v, want %v:\n%s", got, want, w.logs.String())
					}
					published := `level=INFO msg="` + strategy + ` sync: content updated" outcome=changed`
					if n := strings.Count(w.logs.String(), published); n != 1 {
						t.Errorf("%d lines %q, want 1:\n%s", n, published, w.logs.String())
					}
				})
			})
		}
	}
}

func TestSyncWorker_Stop(t *testing.T) {
	stop := func(w *timedWorker) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return w.worker.Stop(ctx)
	}
	for _, tc := range []struct {
		name, strategy string
		deliver        []time.Duration
		at             time.Duration
		pull           pullFunc
		pulls          int
	}{
		{"idle", "webhook", nil, time.Second, takes(time.Second, false), 0},
		{"in the gap", "webhook", []time.Duration{time.Second, 3 * time.Second}, 4 * time.Second, takes(time.Second, false), 1},
		{"in a delivery's pull", "webhook", []time.Duration{time.Second}, 2 * time.Second, takes(time.Hour, false), 1},
		{"in a poll pull", "poll", nil, 31 * time.Second, takes(time.Hour, false), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := startTimed(t, tc.strategy, "30s", tc.pull, nil)
				defer w.stop()
				for _, d := range tc.deliver {
					w.at(d)
					w.deliver(t)
				}
				w.at(tc.at)
				if err := stop(w); err != nil {
					t.Errorf("Stop = %v", err)
				}
				w.at(2 * time.Minute)
				if n := len(w.starts); n != tc.pulls {
					t.Errorf("pulls = %d, want %d", n, tc.pulls)
				}
				// A cancel by a shutdown is not a failure.
				if out := w.logs.String(); strings.Contains(out, "level=WARN") || strings.Contains(out, "level=ERROR") {
					t.Errorf("a failure:\n%s", out)
				}
			})
		})
	}
	// An unpacking pull does not see the cancel: Stop returns when its context
	// ends, and says so.
	for _, strategy := range []string{"webhook", "poll"} {
		t.Run(strategy+" pull that ignores the cancel", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				w := startTimed(t, strategy, "30s", func(context.Context, int64) (bool, error) {
					<-release
					return false, nil
				}, nil)
				w.at(31 * time.Second)
				first, again := stop(w), stop(w)
				if !errors.Is(first, context.DeadlineExceeded) || !errors.Is(again, context.DeadlineExceeded) {
					t.Errorf("Stop = %v, then %v", first, again)
				}
				out := w.logs.String()
				warn := `level=WARN msg="` + strategy + ` sync: the in-flight pull did not finish inside the stop budget" action=` + strategy + "_pull_abandoned"
				if !strings.Contains(out, warn) || strings.Contains(out, "s3cretT0ken") {
					t.Errorf("want %s without the token:\n%s", warn, out)
				}
				close(release)
				w.stop()
			})
		})
	}
	// The worker waits in its select when a delivery and the cancel come
	// together: the delivery can win, and no pull may start.
	t.Run("a delivery with the cancel", func(t *testing.T) {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1)) // the worker wakes after both
		synctest.Test(t, func(t *testing.T) {
			w := startTimed(t, "webhook", "", takes(time.Second, false), nil)
			w.at(time.Second)
			w.deliver(t)
			w.stop()
			if n := len(w.starts); n != 0 {
				t.Errorf("pulls = %d, want 0", n)
			}
		})
	})
}

func TestNewStrategy_WebhookInterval(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
		err   bool
		poll  bool
	}{
		{value: ""},
		{value: "30s", want: 30 * time.Second},
		{value: "29s", err: true},
		{value: "1s", err: true},
		{value: "-1m", err: true},
		{value: "bad", err: true},
		{value: "bad", err: true, poll: true},
	} {
		strategy := "webhook"
		if tc.poll {
			strategy = "poll"
		}
		s, err := NewStrategy(&config.SyncConfig{
			Strategy: strategy, PollInterval: tc.value,
			Webhook: config.WebhookConfig{Path: "/hooks/git", Secret: workerSecret},
		}, func() error { return nil }, nil, fixedIP("192.0.2.1"))
		if (err != nil) != tc.err {
			t.Errorf("%q: err = %v, want an error %v", tc.value, err, tc.err)
		}
		if err != nil {
			if s != nil {
				t.Errorf("%q: a strategy with the error", tc.value)
			}
			continue
		}
		if got := s.(*WebhookStrategy).interval; got != tc.want {
			t.Errorf("%q: interval = %s, want %s", tc.value, got, tc.want)
		}
	}
}

// HasCheckout answers "can a checkout be served", not "is a repository
// present": a stub .git (initialised, no commit), an empty .git directory and
// a partial .git whose HEAD ref resolves but whose commit object is gone all
// read as no checkout; only a checkout whose HEAD commit reads does.
func TestHasCheckout(t *testing.T) {
	t.Run("real checkout", func(t *testing.T) {
		dest := t.TempDir()
		seedCheckout(t, dest)
		if !HasCheckout(dest) {
			t.Error("HasCheckout = false, want true for a real checkout")
		}
	})

	t.Run("stub .git without a commit", func(t *testing.T) {
		dest := t.TempDir()
		if _, err := git.PlainInit(dest, false); err != nil {
			t.Fatalf("init: %v", err)
		}
		if HasCheckout(dest) {
			t.Error("HasCheckout = true, want false for an initialised repository with no commit")
		}
	})

	t.Run("empty .git directory", func(t *testing.T) {
		dest := t.TempDir()
		must(t, os.Mkdir(filepath.Join(dest, ".git"), 0o750))
		if HasCheckout(dest) {
			t.Error("HasCheckout = true, want false for an empty .git directory")
		}
	})

	t.Run("partial .git whose HEAD commit does not read", func(t *testing.T) {
		dest := t.TempDir()
		seedCheckout(t, dest)
		// The fixture must really reach the commit-object step: the repository
		// opens and HEAD resolves, and only the object read fails.
		repo, err := git.PlainOpen(dest)
		must(t, err)
		head, err := repo.Head()
		must(t, err)
		must(t, os.RemoveAll(filepath.Join(dest, ".git", "objects")))
		if _, err := repo.CommitObject(head.Hash()); err == nil {
			t.Fatal("fixture: the commit object still reads after .git/objects was removed")
		}
		if HasCheckout(dest) {
			t.Error("HasCheckout = true, want false when the HEAD commit's object does not read")
		}
	})

	t.Run("missing directory", func(t *testing.T) {
		if HasCheckout(filepath.Join(t.TempDir(), "gone")) {
			t.Error("HasCheckout = true, want false for a missing directory")
		}
	})

	t.Run("empty path", func(t *testing.T) {
		// Not parallel: t.Chdir forbids it, and the cwd must be this checkout.
		dir := t.TempDir()
		seedCheckout(t, dir)
		t.Chdir(dir)
		if HasCheckout("") {
			t.Error(`HasCheckout("") = true, want false`)
		}
	})
}
