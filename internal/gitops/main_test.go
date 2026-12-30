package gitops

import (
	"os"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The series of the sync metrics before any test ran. A test that counts or
// records creates series itself, so only these show what init() made.
var (
	counterSeriesAtStart, durationSeriesAtStart  int
	gaugeSeriesAtStart, reloadErrorSeriesAtStart int
)

func TestMain(m *testing.M) {
	counterSeriesAtStart, _ = testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_pull_total")
	durationSeriesAtStart, _ = testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_pull_duration_seconds")
	gaugeSeriesAtStart, _ = testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_last_success_timestamp_seconds")
	reloadErrorSeriesAtStart, _ = testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_reload_errors_total")
	os.Exit(m.Run())
}

// The counts above are the contract: the freshness gauge has no series before
// the first success (absence is that state, and a 0 value would read as 1970),
// and the reload-error counter has both of its kinds from the start.
func TestSyncMetricSeriesAtStart(t *testing.T) {
	if gaugeSeriesAtStart != 0 {
		t.Errorf("freshness gauge has %d series at start, want 0", gaugeSeriesAtStart)
	}
	if reloadErrorSeriesAtStart != 2 {
		t.Errorf("reload errors counter has %d series at start, want 2 (config, theme)", reloadErrorSeriesAtStart)
	}
}

// The gauge is registered and takes exactly the strategy label, and its label
// set is a bounded metric contract: exactly webhook, poll, sidecar and watch,
// and any other strategy records nothing. The two subtests are the two views of
// that contract — the white-box pin on syncStrategies, and the black-box check
// that the gathered series set is exactly that set. Not parallel: the gauge is
// global.
func TestRecordSyncSuccessGaugeShape(t *testing.T) {
	// The white-box pin: syncStrategies is the contract. A fifth key, a removed
	// key, or a flipped value fails here.
	t.Run("the accepted set is pinned", func(t *testing.T) {
		if len(syncStrategies) != 4 {
			t.Errorf("syncStrategies has %d keys, want 4: the freshness gauge's label set is a bounded metric contract — update syncStrategies, this test and the guide's metric text together (validStrategies in internal/config/loader.go names the same four)", len(syncStrategies))
		}
		for _, strategy := range []string{"webhook", "poll", "sidecar", "watch"} {
			accepted, ok := syncStrategies[strategy]
			if !ok || !accepted {
				t.Errorf("syncStrategies[%q] = (%v, %v), want (true, true)", strategy, accepted, ok)
			}
		}
	})

	// The black-box check: recording the four and the invalid battery leaves
	// exactly the four series, each labelled strategy only, and the four values
	// the valid loop left are the four values still there afterwards. Not
	// parallel: the gauge is global.
	t.Run("the gathered set is exactly the four", func(t *testing.T) {
		// The gauge is process-global and an earlier test may have made the series, so
		// the prior snapshot (absent = 0) lets the existence check demand a real advance.
		prior := map[string]float64{}
		priorFamilies, priorErr := prometheus.DefaultGatherer.Gather()
		must(t, priorErr)
		for _, f := range priorFamilies {
			if f.GetName() != "blogflow_sync_last_success_timestamp_seconds" {
				continue
			}
			for _, m := range f.GetMetric() {
				if len(m.GetLabel()) == 1 && m.GetLabel()[0].GetName() == "strategy" {
					prior[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
		for _, strategy := range []string{"webhook", "poll", "sidecar", "watch"} {
			RecordSyncSuccess(strategy)
		}
		// The sleep keeps a coerced battery write a clear ULP away from the valid loop's values.
		time.Sleep(time.Millisecond)
		// The snapshot is what tells a refusal from a forgiveness: a normalisation
		// that coerced "POLL" or "poll " onto an accepted key would leave this set
		// of four untouched while quietly moving one of these values. Gather-based:
		// gaugeValue would create an absent series at 0, making the check below self-fulfilling.
		before := map[string]float64{}
		snapFamilies, snapErr := prometheus.DefaultGatherer.Gather()
		must(t, snapErr)
		for _, f := range snapFamilies {
			if f.GetName() != "blogflow_sync_last_success_timestamp_seconds" {
				continue
			}
			for _, m := range f.GetMetric() {
				if len(m.GetLabel()) == 1 && m.GetLabel()[0].GetName() == "strategy" {
					before[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
		for _, strategy := range []string{"webhook", "poll", "sidecar", "watch"} {
			if v, ok := before[strategy]; !ok || v <= prior[strategy] {
				t.Errorf("the record must create or advance the gauge for %q after the valid loop", strategy)
			}
		}
		for _, invalid := range []string{"", "pol", "daemon", "Webhook", "POLL", "poll ", "unknown", "not-a-strategy"} {
			RecordSyncSuccess(invalid)
		}

		families, err := prometheus.DefaultGatherer.Gather()
		must(t, err)
		found := false
		got := map[string]bool{}
		for _, f := range families {
			if f.GetName() != "blogflow_sync_last_success_timestamp_seconds" {
				continue
			}
			found = true
			for _, m := range f.GetMetric() {
				if len(m.GetLabel()) != 1 || m.GetLabel()[0].GetName() != "strategy" {
					t.Errorf("gauge labels = %v, want [strategy]", m.GetLabel())
				}
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "strategy" {
						got[lp.GetValue()] = true
					}
				}
			}
		}
		if !found {
			t.Error("the gauge family is not gathered: is it registered?")
		}
		for _, strategy := range []string{"webhook", "poll", "sidecar", "watch"} {
			if !got[strategy] {
				t.Errorf("no series for the accepted strategy %q", strategy)
			}
		}
		for value := range got {
			if !syncStrategies[value] {
				t.Errorf("the gauge carries strategy=%q, which syncStrategies refuses: the label set is a bounded metric contract — update syncStrategies, this test and the guide's metric text together", value)
			}
		}
		if len(got) != 4 {
			t.Errorf("the gauge carries %d strategies, want 4", len(got))
		}
		// An unaccepted strategy is a no-op, not a coercion: every value the valid
		// loop wrote must still be there, unchanged.
		for _, strategy := range []string{"webhook", "poll", "sidecar", "watch"} {
			if after := gaugeValue(t, strategy); after != before[strategy] {
				t.Errorf("an unaccepted strategy moved the gauge for %q: %v -> %v", strategy, before[strategy], after)
			}
		}
	})
}
