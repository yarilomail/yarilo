package login

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Phase labels for phaseSeconds. One login walks these in order; each is a
// separate network dependency, which is precisely why the breakdown matters -
// a stalled login is otherwise indistinguishable from a slow client.
const (
	phaseTLSHandshake    = "tls_handshake"
	phasePreamble        = "preamble"
	phaseAuthDial        = "auth_dial"
	phaseAuth            = "auth"
	phaseDirectorLookup  = "director_lookup"
	phaseWardenConnect   = "warden_connect"
	phaseBackendDial     = "backend_dial"
	phaseBackendPreamble = "backend_preamble"
)

var (
	// phaseSeconds attributes login latency to one dependency. Buckets run to
	// ~65s deliberately: the failure this metric exists to explain is a 20–27s
	// stall, so a ceiling below that would record only "too slow to measure".
	phaseSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "phase_seconds",
		Help:      "Latency of one login phase (tls_handshake, preamble, auth_dial, auth, director_lookup, warden_connect, backend_dial, backend_preamble).",
		Buckets:   prometheus.ExponentialBuckets(0.001, 2, 16), // 1ms … ~65s
	}, []string{"protocol", "phase"})

	resultTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "result_total",
		Help:      "Login outcomes by protocol and result (ok, auth_failed, unavailable, backend_rejected, preamble_error, tls_error).",
	}, []string{"protocol", "result"})

	// transientRetries counts retry attempts actually made, and
	// transientExhausted counts the cases where the budget ran out and the client
	// was told the service is unavailable anyway (#896). The pair is the useful
	// signal: retries alone only say a dependency is flapping, while exhausted
	// says a client saw it. A rising retries count with exhausted flat means the
	// budget is doing its job; both rising means the outage outlasts it.
	metricAuthWaitRefused = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "auth_wait_refused_total",
		Help:      "Connections told the service is unavailable instead of a greeting, because the auth service had not answered: by protocol and why (timeout: login_greeting_timeout passed; bound: too many were waiting).",
	}, []string{"protocol", "reason"})
	_ = promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "auth_waiting",
		Help:      "Connections holding their greeting until the auth service answers, summed over this process's listeners.",
	}, func() float64 { return float64(authWaitingTotal.Load()) })
	transientRetries = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "transient_retries_total",
		Help:      "Retry attempts made after a transient failure, by protocol and stage (auth_dial, auth, backend_session).",
	}, []string{"protocol", "stage"})

	transientExhausted = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "transient_exhausted_total",
		Help:      "Transient failures that exhausted their retry budget and were surfaced to the client, by protocol and stage.",
	}, []string{"protocol", "stage"})

	sessionsGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "sessions",
		Help:      "Currently proxied sessions held open by this login pod.",
	}, []string{"protocol"})
)

func (s *Server) observePhase(phase string, start time.Time) {
	phaseSeconds.WithLabelValues(string(s.opts.Protocol), phase).Observe(time.Since(start).Seconds())
}

func (s *Server) incResult(result string) {
	resultTotal.WithLabelValues(string(s.opts.Protocol), result).Inc()
}

// Stage labels for the transient-retry counters.
const (
	stageAuthDial       = "auth_dial"
	stageAuth           = "auth"
	stageBackendSession = "backend_session"
)

func (s *Server) incTransientRetry(stage string) {
	transientRetries.WithLabelValues(string(s.opts.Protocol), stage).Inc()
}

func (s *Server) incTransientExhausted(stage string) {
	transientExhausted.WithLabelValues(string(s.opts.Protocol), stage).Inc()
}

// sessionCloseDropped counts sessions that ended while no director connection
// was up, so their SESSION-CLOSE went nowhere. Until the full-list
// reconciliation such a session was counted by the director forever; the
// counter stays because it distinguishes "the reconciliation fixed the cause
// we found" from "it covered a path we never identified" (#1393).
var metricSessionCloseDropped = promauto.NewCounter(prometheus.CounterOpts{
	Namespace: "yarilo",
	Subsystem: "login",
	Name:      "session_close_dropped_total",
	Help:      "Session closes not delivered because no director watch connection was up.",
})

var (
	sessionsResumed = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "sessions_resumed_total",
		Help:      "Sessions carried to another backend after their backend leg broke, by protocol.",
	}, []string{"protocol"})
	// The two ways a session leaves no other trace of its resume (#3043).
	sessionsUnresumable = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "sessions_unresumable_total",
		Help:      "Sessions that started outside the resumable proxy although resume is on, by protocol and reason: no_ticket (the AUTH answer had no resume ticket) or no_mux (the backend leg is not multiplexed).",
	}, []string{"protocol", "reason"})
	resumeSkipped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "resume_skipped_total",
		Help:      "Broken backend legs of a resumable session that resume did not try, by protocol and reason: ended (the client is gone), kicked (closed on purpose), bye (the backend said BYE), logout (LOGOUT in flight, or a POP3 QUIT answered) or backend_end (the backend ended the session itself: too many bad commands, the idle timeout).",
	}, []string{"protocol", "reason"})
	handshakesRemoved = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "handshakes_backend_removed_total",
		Help:      "Logins whose backend the director removed between their LOOKUP and the backend's greeting, so they looked up the next backend, by protocol (#3049).",
	}, []string{"protocol"})
	leaveWaitClosed = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "leave_wait_closed_total",
		Help:      "Backend legs closed because a session the director moved off its backend had a command in flight past login.backend_leave_wait, by protocol (#3048).",
	}, []string{"protocol"})
	sessionsDropped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "sessions_dropped_total",
		Help:      "Sessions ended because their backend leg broke and they could not be resumed, by protocol and reason.",
	}, []string{"protocol", "reason"})
	// resumeSeconds runs to about two minutes: a resume waits at most its window.
	resumeSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "resume_seconds",
		Help:      "Time from a broken backend leg to the session restored on the next backend.",
		Buckets:   prometheus.ExponentialBuckets(0.01, 2, 15),
	}, []string{"protocol"})
)
