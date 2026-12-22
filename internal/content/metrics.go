package content

import "github.com/prometheus/client_golang/prometheus"

// Skip reasons reported by the content scanner. The set is closed; every reason
// is published on every successful scan, zeros included, so a dashboard never
// has to tell "nothing was skipped" from "the metric is missing".
const (
	skipReasonSize   = "size"
	skipReasonRead   = "read"
	skipReasonParse  = "parse"
	skipReasonRender = "render"
	skipReasonSlug   = "slug"
)

// skipReasons is every label value scanSkippedFiles can carry.
var skipReasons = []string{skipReasonSize, skipReasonRead, skipReasonParse, skipReasonRender, skipReasonSlug}

// scanSkippedFiles reports how many content files the most recent scan skipped,
// by reason. It is a gauge rather than a counter: the value describes the
// current index, so a fixed post returns the number to zero on the next scan.
var scanSkippedFiles = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "blogflow_content_scan_skipped_files",
		Help: "Content files skipped by the most recent successful scan, by reason " +
			"(size, read, parse, render, slug).",
	},
	[]string{"reason"},
)

func init() {
	prometheus.MustRegister(scanSkippedFiles)
}

// newSkipCounts returns a skip tally with every reason present.
func newSkipCounts() map[string]int {
	counts := make(map[string]int, len(skipReasons))
	for _, reason := range skipReasons {
		counts[reason] = 0
	}
	return counts
}

// sumSkips returns the total number of skipped files.
func sumSkips(counts map[string]int) int {
	total := 0
	for _, n := range counts {
		total += n
	}
	return total
}

// setScanSkips publishes a completed scan's per-reason skip counts.
func setScanSkips(counts map[string]int) {
	for _, reason := range skipReasons {
		scanSkippedFiles.WithLabelValues(reason).Set(float64(counts[reason]))
	}
}
