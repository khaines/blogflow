package gitops

import (
	"os"
	"testing"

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

// The gauge is registered and takes exactly the strategy label; an unknown
// strategy records nothing.
func TestRecordSyncSuccessGaugeShape(t *testing.T) {
	RecordSyncSuccess("poll")
	RecordSyncSuccess("not-a-strategy")

	families, err := prometheus.DefaultGatherer.Gather()
	must(t, err)
	found := false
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
				if lp.GetName() == "strategy" && lp.GetValue() == "not-a-strategy" {
					t.Error("an unknown strategy created a series")
				}
			}
		}
	}
	if !found {
		t.Error("the gauge family is not gathered: is it registered?")
	}
}
