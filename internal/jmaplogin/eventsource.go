package jmaplogin

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// serveEventSource relays a push stream whole event by whole event and reopens
// it with Last-Event-ID when the backend ends it (docs-internal#550, §1 b).
func (p *backendProxy) serveEventSource(w http.ResponseWriter, r *http.Request, l leg) {
	pg := newPings(r.URL, p.timing.PushBackendPing)
	req, err := p.eventSourceRequest(r.Context(), r, l, r.Header.Get("Last-Event-ID"), pg)
	if err != nil {
		writeBackendError(w, l, err)
		return
	}
	resp, err := (&retryTransport{p: p, l: l}).RoundTrip(req)
	if err != nil {
		writeBackendError(w, l, err)
		return
	}
	if resp.StatusCode != http.StatusOK {
		copyResponse(w, resp)
		return
	}
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	lastID := r.Header.Get("Last-Event-ID")
	closeAfterState := r.URL.Query().Get("closeafter") == "state"
	for {
		body := newSilentBody(resp.Body, p.timing.PushBackendSilence)
		id, clientGone := relayEvents(body, w, rc, pg)
		_ = body.Close()
		if id != "" {
			lastID = id
		}
		if body.silent.Load() {
			metricPushBackendSilent.WithLabelValues("eventsource").Inc()
			slog.Debug("jmap-login: push backend leg silent, taken as lost", "kind", "eventsource", "user", l.username, "backend", l.backend)
		}
		switch {
		case clientGone || r.Context().Err() != nil:
			return
		case closeAfterState:
			// The backend ends such a stream itself once it sent the state.
			return
		case p.password:
			metricPushReconnects.WithLabelValues("eventsource", "not_tried").Inc()
			return
		case p.timing.PushWindow <= 0:
			metricPushReconnects.WithLabelValues("eventsource", "not_tried").Inc()
			return
		}
		resp = p.reopenEventSource(r, &l, lastID, pg) //nolint:bodyclose // closed through silentBody at the top of the loop
		if resp == nil {
			metricPushReconnects.WithLabelValues("eventsource", "gave_up").Inc()
			slog.Info("jmap-login: push stream closed, no backend within the window", "kind", "eventsource", "user", l.username)
			return
		}
		metricPushReconnects.WithLabelValues("eventsource", "reconnected").Inc()
	}
}

// reopenEventSource opens the stream on the backend the director names now,
// on the retry clock, for up to the push window; nil when none answered.
func (p *backendProxy) reopenEventSource(r *http.Request, l *leg, lastID string, pg *pings) *http.Response {
	var resp *http.Response
	if addr, err := p.router.Backend(l.username, l.sessionID); err == nil {
		l.backend = addr
	}
	err := p.attempts(r.Context(), p.timing.PushWindow, l, func(backend string) (bool, error) {
		l.backend = backend
		req, err := p.eventSourceRequest(r.Context(), r, *l, lastID, pg)
		if err != nil {
			return true, err
		}
		out, err := p.transport.RoundTrip(req)
		if err != nil {
			slog.Debug("jmap-login: push reconnect attempt", "kind", "eventsource", "user", l.username, "backend", backend, "err", err)
			return false, err
		}
		if out.StatusCode != http.StatusOK {
			_ = out.Body.Close()
			slog.Debug("jmap-login: push reconnect attempt", "kind", "eventsource", "user", l.username, "backend", backend, "status", out.StatusCode)
			return false, errors.New("jmap-login: push stream reopen: " + out.Status)
		}
		slog.Debug("jmap-login: push reconnect attempt", "kind", "eventsource", "user", l.username, "backend", backend, "status", out.StatusCode)
		resp = out
		return true, nil
	})
	if err != nil {
		return nil
	}
	return resp
}

func (p *backendProxy) eventSourceRequest(ctx context.Context, r *http.Request, l leg, lastID string, pg *pings) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.scheme+"://"+l.backend+pg.query(r.URL), nil)
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	req.Header.Del("Last-Event-ID")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	p.setHeaders(req.Header, l)
	return req, nil
}

// relayEvents returns the id of the last whole event passed and whether the
// client went away; an event cut by the end is dropped, the reopen resends it.
// Pings pass only as the client asked for them.
func relayEvents(body io.Reader, w io.Writer, rc *http.ResponseController, pg *pings) (lastID string, clientGone bool) {
	br := bufio.NewReader(body)
	var ev strings.Builder
	id, ping := "", false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return lastID, false
		}
		ev.WriteString(line)
		field := strings.TrimRight(line, "\r\n")
		if v, ok := strings.CutPrefix(field, "id:"); ok {
			id = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(field, "event:"); ok {
			ping = strings.TrimSpace(v) == "ping"
		}
		if field != "" {
			continue
		}
		out := ev.String()
		ev.Reset()
		if ping {
			ping = false
			now := time.Now()
			if !pg.pass(now) {
				continue
			}
			out = pg.pingEvent()
		}
		if _, err := io.WriteString(w, out); err != nil {
			return lastID, true
		}
		if err := rc.Flush(); err != nil {
			return lastID, true
		}
		pg.last = time.Now()
		if id != "" {
			lastID = id
		}
	}
}

func writeBackendError(w http.ResponseWriter, l leg, err error) {
	// A client that went away ended the attempt; the backend did nothing wrong.
	if l.r.Context().Err() != nil {
		slog.Debug("jmap-login: client went away before the backend answered", "backend", l.backend, "user", l.username, "err", err)
		return
	}
	slog.Warn("jmap-login: backend unreachable", "backend", l.backend, "user", l.username, "err", err)
	jmapcore.WriteProblem(w, http.StatusBadGateway, "Backend unavailable")
}

func copyResponse(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close() //nolint:errcheck
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
