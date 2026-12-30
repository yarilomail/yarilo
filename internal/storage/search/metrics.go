package search

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	metricGaveUp = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "search_fts_gave_up_total",
		Help: "Searches that stopped waiting for the full-text index, by protocol and reason.",
	}, []string{"protocol", "reason"})
	metricReadFallback = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "search_read_fallback_total",
		Help: "Searches answered by reading the messages because the full-text index could not answer, by protocol.",
	}, []string{"protocol"})
)

// CountGaveUp counts a search that stopped waiting for the index.
func CountGaveUp(protocol, reason string) { metricGaveUp.WithLabelValues(protocol, reason).Inc() }

// CountReadFallback counts a search answered by reading in place of the index.
func CountReadFallback(protocol string) { metricReadFallback.WithLabelValues(protocol).Inc() }
