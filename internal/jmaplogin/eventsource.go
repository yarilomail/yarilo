package jmaplogin

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// serveEventSource relays a push stream whole event by whole event and reopens
// it with Last-Event-ID when the backend ends it (docs-internal#550, §1 b).
func (p *backendProxy) serveEventSource(w http.ResponseWriter, r *http.Request, l leg) {
	req, err := p.eventSourceRequest(r.Context(), r, l, r.Header.Get("Last-Event-ID"))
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
		id, clientGone := relayEvents(resp.Body, w, rc)
		_ = resp.Body.Close()
		if id != "" {
			lastID = id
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
		resp = p.reopenEventSource(r, &l, lastID)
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
func (p *backendProxy) reopenEventSource(r *http.Request, l *leg, lastID string) *http.Response {
	var resp *http.Response
	if addr, err := p.router.Backend(l.username, l.sessionID); err == nil {
		l.backend = addr
	}
	err := p.attempts(r.Context(), p.timing.PushWindow, l, func(backend string) (bool, error) {
		l.backend = backend
		req, err := p.eventSourceRequest(r.Context(), r, *l, lastID)
		if err != nil {
			return true, err
		}
		out, err := p.transport.RoundTrip(req)
		if err != nil {
			return false, err
		}
		if out.StatusCode != http.StatusOK {
			_ = out.Body.Close()
			return false, errors.New("jmap-login: push stream reopen: " + out.Status)
		}
		resp = out
		return true, nil
	})
	if err != nil {
		return nil
	}
	return resp
}

func (p *backendProxy) eventSourceRequest(ctx context.Context, r *http.Request, l leg, lastID string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.scheme+"://"+l.backend+r.URL.RequestURI(), nil)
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
func relayEvents(body io.Reader, w io.Writer, rc *http.ResponseController) (lastID string, clientGone bool) {
	br := bufio.NewReader(body)
	var ev strings.Builder
	id := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return lastID, false
		}
		ev.WriteString(line)
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "id:"); ok {
			id = strings.TrimSpace(v)
		}
		if strings.TrimRight(line, "\r\n") != "" {
			continue
		}
		if _, err := io.WriteString(w, ev.String()); err != nil {
			return lastID, true
		}
		if err := rc.Flush(); err != nil {
			return lastID, true
		}
		ev.Reset()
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
