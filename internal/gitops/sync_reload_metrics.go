package gitops

import "github.com/prometheus/client_golang/prometheus"

// Sidecar reload outcomes. The set is fixed so the metric has bounded
// cardinality; ok means the content index was published.
const (
	reloadOutcomeOK           = "ok"
	reloadOutcomeRelinkFailed = "relink_failed"
	reloadOutcomeReloadFailed = "reload_failed"
)

// reloadOutcomes lists every outcome so the series exist from startup.
var reloadOutcomes = []string{reloadOutcomeOK, reloadOutcomeRelinkFailed, reloadOutcomeReloadFailed}

// syncReloadTotal counts every attempt of the sidecar strategy to publish new
// content, by its result. A lasting failure is counted about every 30 seconds,
// not on every check.
var syncReloadTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "blogflow_sync_reload_total",
		Help: "Content reloads by sync strategy and outcome. ok means that the content index was published; config, theme and template errors are only logged.",
	},
	[]string{"strategy", "outcome"},
)

func init() {
	prometheus.MustRegister(syncReloadTotal)
	for _, outcome := range reloadOutcomes {
		syncReloadTotal.WithLabelValues("sidecar", outcome)
	}
}

// recordReload counts one attempt of the sidecar strategy.
func recordReload(outcome string) {
	syncReloadTotal.WithLabelValues("sidecar", outcome).Inc()
}
