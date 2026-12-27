package gitops

import (
	"os"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The series of the sync metrics before any test ran. A test that counts or
// records creates series itself, so only these show what init() made.
var counterSeriesAtStart, durationSeriesAtStart int

func TestMain(m *testing.M) {
	counterSeriesAtStart, _ = testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_pull_total")
	durationSeriesAtStart, _ = testutil.GatherAndCount(prometheus.DefaultGatherer, "blogflow_sync_pull_duration_seconds")
	os.Exit(m.Run())
}
