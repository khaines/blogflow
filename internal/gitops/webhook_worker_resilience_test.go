package gitops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// This file pins the resilience of the webhook worker: what happens when the
// pull or the rescan panics (a background goroutine has no net/http recovery),
// when shutdown cancels a pull, and that the new metric families really are
// registered on the registry /metrics serves.

// panickingReloader panics on the given call numbers (1-based).
type panickingReloader struct {
	mu      sync.Mutex
	calls   int
	panicOn map[int]any
}

func (r *panickingReloader) reload() error {
	r.mu.Lock()
	r.calls++
	n := r.calls
	r.mu.Unlock()

	if r.panicOn != nil {
		if v, ok := r.panicOn[n]; ok {
			panic(v)
		}
	}

	return nil
}

func (r *panickingReloader) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.calls
}

// heartbeat proves the worker still takes triggers: a trigger is drained and a
// pull starts. It fails instead of blocking, so a dead worker is a test failure
// rather than a hung suite.
func heartbeat(t *testing.T, h *workerHarness) {
	t.Helper()

	h.ws.enqueuePull()
	select {
	case <-h.puller.entered:
	case <-time.After(pullWaitTimeout):
		t.Fatal("the worker stopped taking triggers")
	}
}

// TestWebhookWorker_RecoversFromPullPanic pins R2-F01b for the pull stage: the
// panic is contained, counted pull_failed, logged with a stack, and the worker
// keeps serving triggers.
func TestWebhookWorker_RecoversFromPullPanic(t *testing.T) {
	setWebhookGap(t, 0)

	before := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomePullFailed))

	var once sync.Once
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) {
		p.onCall = func() {
			once.Do(func() { p.setPanic(errors.New(longPanic)) })
		}
	})
	h.start(t)

	h.deliver(t, "192.0.2.200")
	waitForSyncRuns(t, h.logs, 1)

	out := h.logs.String()
	if !strings.Contains(out, "action=run_panicked") || !strings.Contains(out, "stage=pull") {
		t.Errorf("expected action=run_panicked stage=pull, got:\n%s", out)
	}
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "boom in the run") {
		t.Errorf("expected an ERROR carrying the panic value, got:\n%s", out)
	}
	if !strings.Contains(out, "goroutine") {
		t.Errorf("expected a captured stack trace, got:\n%s", out)
	}
	if strings.Contains(out, "user:secret") || strings.Contains(out, "TAIL") {
		t.Errorf("the credential in the panic value leaked:\n%s", out)
	}
	if got := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomePullFailed)); got != before+1 {
		t.Errorf("pull_failed = %v, want %v", got, before+1)
	}
	if got := h.reloads.count(); got != 0 {
		t.Errorf("reloads = %d after a pull panic, want 0", got)
	}

	// The worker survives, and the panicked pull may have checked out new content
	// before it died: the next run republishes it even when nothing changed
	// (R3-F02).
	h.puller.setPanic(nil)
	h.puller.setResult(false, nil)
	heartbeat(t, h)
	waitForSyncRuns(t, h.logs, 2)
	if got := h.puller.callCount(); got < 2 {
		t.Fatalf("pulls = %d, want at least 2 (the worker must keep running)", got)
	}
	if got := h.reloads.count(); got != 1 {
		t.Fatalf("reloads = %d after a panicked pull and an unchanged run, want 1", got)
	}
}

// TestWebhookWorker_RecoversFromReloadPanic pins the rescan stage: contained,
// counted reload_failed, and retried on the next run through reloadPending.
func TestWebhookWorker_RecoversFromReloadPanic(t *testing.T) {
	setWebhookGap(t, 0)

	before := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomeReloadFailed))

	reloads := &panickingReloader{panicOn: map[int]any{1: longPanic}}
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = true })
	h.ws.reloader = reloads.reload
	h.start(t)

	h.deliver(t, "192.0.2.201")
	waitForSyncRuns(t, h.logs, 1)

	out := h.logs.String()
	if !strings.Contains(out, "action=run_panicked") || !strings.Contains(out, "stage=reload") {
		t.Errorf("expected action=run_panicked stage=reload, got:\n%s", out)
	}
	if !strings.Contains(out, "boom in the run") {
		t.Errorf("expected the panic value in the log, got:\n%s", out)
	}
	if strings.Contains(out, "user:secret") || strings.Contains(out, "TAIL") {
		t.Errorf("the credential in the panic value leaked:\n%s", out)
	}
	if got := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomeReloadFailed)); got != before+1 {
		t.Errorf("reload_failed = %v, want %v", got, before+1)
	}

	// The panicked rescan must be retried, even by an unchanged pull.
	h.puller.setResult(false, nil)
	heartbeat(t, h)
	waitForSyncRuns(t, h.logs, 2)
	if got := reloads.count(); got != 2 {
		t.Fatalf("reloads = %d, want 2 (a panicked rescan sets reloadPending)", got)
	}
}

// TestWebhookWorker_ParentCancelIsNotAFailure pins R2-F03: a pull cancelled
// because the process is shutting down is reported as cancelled and not counted
// as a failed sync.
func TestWebhookWorker_ParentCancelIsNotAFailure(t *testing.T) {
	setWebhookGap(t, 0)

	before := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomePullFailed))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newWorkerHarness(t)
	// Cancel the parent while the pull is in flight; the pull returns the
	// resulting context error, exactly as CloneOrPull does.
	h.puller.onCall = cancel

	if err := h.ws.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.ws.enqueuePull()
	waitForLogSubstring(t, h.logs, "action=pull_cancelled")

	out := h.logs.String()
	if !strings.Contains(out, "action=pull_cancelled") {
		t.Errorf("expected action=pull_cancelled, got:\n%s", out)
	}
	if strings.Contains(out, "level=WARN") || strings.Contains(out, "level=ERROR") {
		t.Errorf("a shutdown cancel must not be logged as a failure, got:\n%s", out)
	}
	if strings.Contains(out, "push again or redeliver") {
		t.Errorf("a shutdown cancel must not ask the operator to retry, got:\n%s", out)
	}
	if got := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomePullFailed)); got != before {
		t.Errorf("pull_failed = %v, want %v (a cancelled pull is not a failure)", got, before)
	}

	// Deliberately no pending reload here: the only context-aware step of a pull
	// runs before the hard reset, so a cancelled pull cannot have moved the tree.
	// Every step after the reset (Repo.Head, sparse cleanup) returns a repository
	// error, never context.Canceled.
	select {
	case <-h.ws.done:
	case <-time.After(pullWaitTimeout):
		t.Fatal("the worker did not stop after its context was cancelled")
	}
	if h.ws.reloadPending {
		t.Error("a shutdown cancellation must not mark a pending reload")
	}
}

// TestWebhookWorker_PullDeadlineIsAFailure pins the other half of R2-F03: a pull
// deadline with a live parent is still a failed sync, not a cancellation.
func TestWebhookWorker_PullDeadlineIsAFailure(t *testing.T) {
	setWebhookGap(t, 0)
	setWebhookTimeout(t, 20*time.Millisecond)

	before := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomePullFailed))

	// blockOnCtx returns the context error: DeadlineExceeded here, with the
	// parent alive.
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.blockOnCtx = true })
	h.start(t)

	h.deliver(t, "192.0.2.202")
	waitForSyncRuns(t, h.logs, 1)

	if got := testutil.ToFloat64(syncPullTotal.WithLabelValues(triggerWebhook, syncOutcomePullFailed)); got != before+1 {
		t.Errorf("pull_failed = %v, want %v (a deadline is a failure)", got, before+1)
	}
	if strings.Contains(h.logs.String(), "pull_cancelled") {
		t.Errorf("a deadline with a live parent must not be logged as a cancellation, got:\n%s", h.logs.String())
	}
}

// TestWebhookWorker_NoCheckoutMessageDiffers pins the wording half of R2-F03: a
// pull that failed with no checkout must not claim the current content is still
// being served.
func TestWebhookWorker_NoCheckoutMessageDiffers(t *testing.T) {
	setWebhookGap(t, 0)

	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.err = errors.New("remote unreachable") })
	h.start(t)

	h.deliver(t, "192.0.2.203")
	waitForSyncRuns(t, h.logs, 1)

	out := h.logs.String()
	if !strings.Contains(out, "checkout_present=false") {
		t.Fatalf("expected checkout_present=false, got:\n%s", out)
	}
	if strings.Contains(out, "still serving the current content") {
		t.Fatalf("with no checkout there is nothing being served; the message must say so, got:\n%s", out)
	}
	if !strings.Contains(out, "no checkout to serve") {
		t.Errorf("expected the no-checkout wording, got:\n%s", out)
	}
}

// TestSyncPullMetricsAreRegistered pins R2-F02: the two families exist on the
// registry /metrics serves, carry the documented labels, pre-create every
// outcome, and observe real runs with the documented buckets.
func TestSyncPullMetricsAreRegistered(t *testing.T) {
	if got, err := testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_pull_total"); err != nil || got != len(syncOutcomes) {
		t.Fatalf("blogflow_sync_pull_total series = %d (err %v), want %d (one per outcome, pre-created)", got, err, len(syncOutcomes))
	}
	if got, err := testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_pull_duration_seconds"); err != nil || got != len(syncOutcomes) {
		t.Fatalf("blogflow_sync_pull_duration_seconds series = %d (err %v), want %d", got, err, len(syncOutcomes))
	}

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	// Deltas: the registry is shared with the rest of the package.
	before := histogramSampleCount(t, families, triggerWebhook, syncOutcomeChanged)

	wantBuckets := []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}
	seenBuckets := false
	sawTotal := false
	for _, mf := range families {
		switch mf.GetName() {
		case "blogflow_sync_pull_total":
			sawTotal = true
			assertLabelNames(t, mf, []string{"outcome", "trigger"})
		case "blogflow_sync_pull_duration_seconds":
			assertLabelNames(t, mf, []string{"outcome", "trigger"})
			for _, m := range mf.GetMetric() {
				if labelValue(m, "outcome") != syncOutcomeChanged || labelValue(m, "trigger") != triggerWebhook {
					continue
				}
				buckets := m.GetHistogram().GetBucket()
				if len(buckets) != len(wantBuckets) {
					t.Fatalf("bucket count = %d, want %d", len(buckets), len(wantBuckets))
				}
				for i, want := range wantBuckets {
					if got := buckets[i].GetUpperBound(); got != want {
						t.Errorf("bucket %d upper bound = %v, want %v", i, got, want)
					}
				}
				seenBuckets = true
			}
		}
	}
	if !sawTotal {
		t.Fatal("blogflow_sync_pull_total is not registered on the default registry")
	}
	if !seenBuckets {
		t.Fatal("no histogram series for {trigger=webhook,outcome=changed}")
	}

	// One real run must move the observed count by exactly one.
	setWebhookGap(t, 0)
	h := newWorkerHarness(t, func(p *fakeWorkerPuller) { p.changed = true })
	h.start(t)
	h.deliver(t, "192.0.2.204")
	waitForSyncRuns(t, h.logs, 1)

	after, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	if got, want := histogramSampleCount(t, after, triggerWebhook, syncOutcomeChanged), before+1; got != want {
		t.Fatalf("histogram sample count = %d, want %d", got, want)
	}
}

// Each end of runOnce that records a metric does so before it logs. Not parallel: the counters are global.
func TestWebhookWorker_RecordsMetricBeforeOutcomeLine(t *testing.T) {
	boom := errors.New("boom")
	ok := func() error { return nil }
	for _, tc := range []struct {
		outcome string
		changed bool
		pullErr error
		panics  any
		reload  ContentReloader
	}{
		{outcome: syncOutcomeChanged, changed: true, reload: ok},
		{outcome: syncOutcomeUnchanged, reload: ok},
		{outcome: syncOutcomePullFailed, pullErr: boom, reload: ok},
		{outcome: syncOutcomePullFailed, panics: boom, reload: ok},
		{outcome: syncOutcomeReloadFailed, changed: true, reload: func() error { return boom }},
		{outcome: syncOutcomeReloadFailed, changed: true, reload: func() error { panic(boom) }},
	} {
		counter := syncPullTotal.WithLabelValues(triggerWebhook, tc.outcome)
		want, lines := testutil.ToFloat64(counter)+1, 0
		puller := newFakeWorkerPuller()
		puller.changed, puller.err, puller.panicWith = tc.changed, tc.pullErr, tc.panics
		logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == "outcome" {
				lines++
				if got := testutil.ToFloat64(counter); got != want {
					t.Errorf("%s: counter = %v at the log line, want %v", tc.outcome, got, want)
				}
			}
			return a
		}}))
		w := &WebhookStrategy{puller: puller, reloader: tc.reload, logger: logger}
		w.runOnce(context.Background())
		if lines != 1 {
			t.Errorf("%s: %d lines with an outcome, want 1", tc.outcome, lines)
		}
	}
}

// assertLabelNames fails unless every series of the family carries exactly the
// expected label names.
func assertLabelNames(t *testing.T, mf *dto.MetricFamily, want []string) {
	t.Helper()

	for _, m := range mf.GetMetric() {
		got := make([]string, 0, len(m.GetLabel()))
		for _, lp := range m.GetLabel() {
			got = append(got, lp.GetName())
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s label names = %v, want %v", mf.GetName(), got, want)
		}
	}
}

// histogramSampleCount returns the observed count for one label pair, or 0 when
// the family or pair is absent.
func histogramSampleCount(t *testing.T, families []*dto.MetricFamily, trigger, outcome string) uint64 {
	t.Helper()

	for _, mf := range families {
		if mf.GetName() != "blogflow_sync_pull_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelValue(m, "trigger") == trigger && labelValue(m, "outcome") == outcome {
				return m.GetHistogram().GetSampleCount()
			}
		}
	}

	return 0
}

func labelValue(m *dto.Metric, name string) string {
	for _, lp := range m.GetLabel() {
		if lp.GetName() == name {
			return lp.GetValue()
		}
	}

	return ""
}
