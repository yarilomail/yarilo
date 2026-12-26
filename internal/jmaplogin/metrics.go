package jmaplogin

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// metricRetries counts the attempts after the first, answered or failed,
	// and the requests that gave up at the end of the window.
	metricRetries = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "yarilo_jmap_login_request_retries_total",
		Help: "Requests that never reached their backend and were tried again, by result.",
	}, []string{"result"})
	// metricPushReconnects: reconnected, gave_up at the end of the window, or
	// not_tried (off, or under user_key: password).
	metricPushReconnects = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "yarilo_jmap_login_push_reconnects_total",
		Help: "Push streams whose backend went away, by kind and result.",
	}, []string{"kind", "result"})
	metricPushBackendSilent = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "yarilo_jmap_login_push_backend_silent_total",
		Help: "Push backend legs taken as lost after push_backend_silence without a sign of life, by kind.",
	}, []string{"kind"})
)
