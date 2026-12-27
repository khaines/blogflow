package gitops

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Sync pull triggers: what asked for a pull. triggerWebhook if at least one
// delivery waited for it, triggerPoll if only sync.poll_interval did, with either
// strategy.
const (
	triggerWebhook = "webhook"
	triggerPoll    = "poll"
)

// Sync pull outcomes. The set is fixed so the metrics have bounded cardinality.
const (
	syncOutcomeChanged      = "changed"       // the rescan published; not always a new commit
	syncOutcomeUnchanged    = "unchanged"     // the pull found nothing new
	syncOutcomePullFailed   = "pull_failed"   // the pull errored; the previous snapshot keeps serving
	syncOutcomeReloadFailed = "reload_failed" // the pull succeeded but the rescan failed
)

// syncTriggers and syncOutcomes exist so every series is present from startup,
// not only after the first pull.
var (
	syncTriggers = []string{triggerWebhook, triggerPoll}
	syncOutcomes = []string{
		syncOutcomeChanged, syncOutcomeUnchanged, syncOutcomePullFailed, syncOutcomeReloadFailed,
	}
)

// syncPullTotal counts the pulls after the start by trigger and outcome. A
// delivery is acknowledged before the pull runs, so this and the log are the
// operator's signals that a push did not reach the site.
var syncPullTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "blogflow_sync_pull_total",
		Help: "Content sync pulls by trigger and outcome.",
	},
	[]string{"trigger", "outcome"},
)

// syncPullDuration observes how long CloneOrPull took, labelled with the outcome
// of the whole sync. The buckets run to 600s because syncPullTimeout is 10
// minutes.
var syncPullDuration = prometheus.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "blogflow_sync_pull_duration_seconds",
		Help:    "Duration of content sync pulls in seconds, by trigger and outcome.",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600},
	},
	[]string{"trigger", "outcome"},
)

func init() {
	prometheus.MustRegister(syncPullTotal, syncPullDuration)
	for _, trigger := range syncTriggers {
		for _, outcome := range syncOutcomes {
			syncPullTotal.WithLabelValues(trigger, outcome)
			syncPullDuration.WithLabelValues(trigger, outcome)
		}
	}
}

// recordSyncPull records one finished sync: the pull duration labelled with the
// outcome of the whole run, so a failed rescan is reload_failed, not changed.
func recordSyncPull(trigger, outcome string, d time.Duration) {
	syncPullTotal.WithLabelValues(trigger, outcome).Inc()
	syncPullDuration.WithLabelValues(trigger, outcome).Observe(d.Seconds())
}
