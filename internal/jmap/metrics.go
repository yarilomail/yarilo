package jmap

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// What resolving a JMAP id costs: an id names a message by GUID with no folder
// in it, so before the per-user store this was a walk (#1711).
var (
	metricIDLookup = promauto.NewCounter(prometheus.CounterOpts{
		Name: "jmap_id_lookup_total",
		Help: "Requests that resolved one or more JMAP ids to messages.",
	})
	metricIDLookupFolders = promauto.NewCounter(prometheus.CounterOpts{
		Name: "jmap_id_lookup_folders_opened_total",
		Help: "Folders opened while resolving JMAP ids.",
	})
	metricIDLookupRecords = promauto.NewCounter(prometheus.CounterOpts{
		Name: "jmap_id_lookup_records_read_total",
		Help: "Index records read while resolving JMAP ids.",
	})
	metricIDLookupSource = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "jmap_id_lookup_source_total",
		Help: "Where a lookup was answered from: store is the per-user GUID store, walk is the folder scan it replaces.",
	}, []string{"source"})
)

// Push streams open in this pod and the events they carried.
var (
	metricPushStreams = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "jmap_push_streams",
		Help: "EventSource streams open in this pod.",
	})
	metricPushEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "jmap_push_events_total",
		Help: "Events sent on push streams, by event: state or ping.",
	}, []string{"event"})
	metricWebSockets = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "jmap_websockets",
		Help: "JMAP WebSocket connections open in this pod.",
	})
)

var metricConcurrencyRefused = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "jmap_concurrency_refused_total",
	Help: "Requests refused because the user had the limit of them in progress, by limit: maxConcurrentRequests or maxConcurrentUpload.",
}, []string{"limit"})

// metricUnreadable counts messages a method answered as not found because it
// could not read them: reason=unreadable is a message that is there, gone one
// the store no longer holds.
var metricUnreadable = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "jmap_unreadable_messages_total",
	Help: "Messages a JMAP method could not read and answered as not found, by method and reason (unreadable: there and not read; gone: no longer in the store).",
}, []string{"method", "reason"})
