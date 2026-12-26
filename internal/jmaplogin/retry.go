package jmaplogin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

// clock is the time the retry and reconnect windows run on; tests step it.
type clock interface {
	now() time.Time
	// sleep waits d or until ctx ends, and says whether d passed.
	sleep(ctx context.Context, d time.Duration) bool
}

type realClock struct{}

func (realClock) now() time.Time { return time.Now() }

func (realClock) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// attempts tries at once, again at once after a new LOOKUP, then once per
// pause until try stops or the window ends; it returns the last error.
func (p *backendProxy) attempts(ctx context.Context, window time.Duration, l *leg, try func(backend string) (stop bool, err error)) error {
	deadline := p.clock.now().Add(window)
	stop, err := try(l.backend)
	for n := 1; !stop && err != nil && window > 0; n++ {
		if n > 1 {
			wait := min(p.timing.RetryPause, deadline.Sub(p.clock.now()))
			if wait <= 0 || !p.clock.sleep(ctx, wait) {
				return err
			}
		}
		if !p.clock.now().Before(deadline) || ctx.Err() != nil {
			return err
		}
		if addr, lerr := p.router.Backend(l.username, l.sessionID); lerr == nil {
			l.backend = addr
		} else {
			slog.Debug("jmap-login: lookup for a retry failed", "user", l.username, "err", lerr)
		}
		stop, err = try(l.backend)
	}
	return err
}

// retryTransport repeats a GET or HEAD that got no response, or a request none
// of whose body was sent: the body waits for 100 Continue (docs-internal#550).
type retryTransport struct {
	p *backendProxy
	l leg
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body *heldBody
	if req.Body != nil && req.Body != http.NoBody {
		body = &heldBody{rc: req.Body}
		req.Body = body
	}
	idempotent := req.Method == http.MethodGet || req.Method == http.MethodHead
	var resp *http.Response
	tries, reached := 0, false
	err := t.p.attempts(req.Context(), t.p.timing.RetryWindow, &t.l, func(backend string) (bool, error) {
		tries++
		out := req.Clone(req.Context())
		out.URL.Host, out.Host = backend, backend
		if body != nil {
			out.Body = body
			out.Header.Set("Expect", "100-continue")
		}
		var err error
		resp, err = t.p.transport.RoundTrip(out) //nolint:bodyclose // returned to the caller, which closes it
		if err == nil {
			if tries > 1 {
				metricRetries.WithLabelValues("answered").Inc()
			}
			return true, nil
		}
		reached = !idempotent && (body == nil || body.read.Load() > 0)
		if tries > 1 {
			metricRetries.WithLabelValues("failed").Inc()
		}
		return reached, err
	})
	if err != nil && tries > 1 && !reached && req.Context().Err() == nil {
		metricRetries.WithLabelValues("gave_up").Inc()
	}
	return resp, err
}

// heldBody counts the bytes sent and survives a failed attempt's Close; the
// server closes the client's body when the handler returns.
type heldBody struct {
	rc   io.ReadCloser
	read atomic.Int64
}

func (b *heldBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	b.read.Add(int64(n))
	return n, err
}

// Close is the transport's; the body stays open for the next attempt.
func (b *heldBody) Close() error { return nil }
