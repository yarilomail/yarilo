package jmap

import (
	"log/slog"
	"net/http"
	"sync"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// inflight counts one kind of request in progress per user. A user is pinned
// to one pod, so the pod's count is the user's.
type inflight struct {
	mu sync.Mutex
	n  map[string]int
}

// enter takes a slot for user; ok is false when limit of them are taken.
func (f *inflight) enter(user string, limit int) (leave func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit > 0 && f.n[user] >= limit {
		return nil, false
	}
	if f.n == nil {
		f.n = map[string]int{}
	}
	f.n[user]++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.n[user]--
		if f.n[user] == 0 {
			delete(f.n, user)
		}
	}, true
}

// overConcurrency is the refusal of a request past a concurrency limit, named
// as RFC 8620 §3.6.1 requires.
func overConcurrency(id identity, limit string) *jmapcore.RequestError {
	metricConcurrencyRefused.WithLabelValues(limit).Inc()
	slog.Debug("jmap: request over a concurrency limit", "user", id.user, "session", id.sessionID, "limit", limit)
	return &jmapcore.RequestError{
		Type: jmapcore.ProblemLimit, Status: http.StatusTooManyRequests,
		Limit: limit, Detail: "Too many requests in progress; the limit is " + limit + ".",
	}
}
