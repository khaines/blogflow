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

// Sync reload-error kinds: the bounded set of failed reload steps.
const (
	reloadErrorKindConfig = "config"
	reloadErrorKindTheme  = "theme"
)

// reloadErrorKinds lists every kind so the series exist from startup, at 0.
var reloadErrorKinds = []string{reloadErrorKindConfig, reloadErrorKindTheme}

// syncReloadErrorsTotal counts failed configuration and theme reloads of the
// reloader every publishing strategy shares; the publish itself still succeeds.
var syncReloadErrorsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "blogflow_sync_reload_errors_total",
		Help: "Failed configuration and theme reloads during content sync, by kind. The content still publishes with the previous settings or templates.",
	},
	[]string{"kind"},
)

func init() {
	prometheus.MustRegister(syncReloadTotal)
	for _, outcome := range reloadOutcomes {
		syncReloadTotal.WithLabelValues("sidecar", outcome)
	}
	prometheus.MustRegister(syncReloadErrorsTotal)
	for _, kind := range reloadErrorKinds {
		syncReloadErrorsTotal.WithLabelValues(kind)
	}
}

// recordReload counts one attempt of the sidecar strategy.
func recordReload(outcome string) {
	syncReloadTotal.WithLabelValues("sidecar", outcome).Inc()
}

// RecordReloadError counts one failed reload step of a content publish: kind is
// "config" for site.yaml and "theme" for the templates; any other value is
// ignored. The publish is unaffected: the content still goes online with the
// previous settings or templates.
func RecordReloadError(kind string) {
	switch kind {
	case reloadErrorKindConfig, reloadErrorKindTheme:
		syncReloadErrorsTotal.WithLabelValues(kind).Inc()
	}
}
