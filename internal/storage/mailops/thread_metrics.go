package mailops

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// A message a save could not thread, and its recording on a later read (#2420).
var (
	metricThreadRecordFailed = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "yarilo", Subsystem: "threads", Name: "save_not_recorded_total",
		Help: "Saved messages left out of their conversation, mostly a thread lock that timed out.",
	})
	metricThreadLeaveFailed = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "yarilo", Subsystem: "threads", Name: "expunge_not_recorded_total",
		Help: "Expunges whose messages were left in their conversation, mostly a thread lock that timed out; a later read takes them out.",
	})
	metricThreadLeaveSkipped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo", Subsystem: "threads", Name: "leave_skipped_total",
		Help: "Messages whose conversation was not told they left, by reason; guid_store_incomplete: the account's GUID store is not marked whole, and rebuild-guid-store for the account makes it so.",
	}, []string{"reason"})
	metricThreadLeftOnRead = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "yarilo", Subsystem: "threads", Name: "left_on_read_total",
		Help: "Messages a read found in a conversation with no copy left and took out of it.",
	})
	metricThreadLate = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "yarilo", Subsystem: "threads", Name: "recorded_on_read_total",
		Help: "Messages a read found missing from the sidecar and recorded into their conversation.",
	})
)
