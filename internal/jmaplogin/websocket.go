package jmaplogin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

const wsSubprotocol = "jmap"

func isUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// wsMsg is one client message on its way to the backend.
type wsMsg struct {
	typ websocket.MessageType
	b   []byte
	// id and calls are set for a Request: what a serverUnavailable answer
	// for it names.
	id    string
	calls []string
}

// wsRelay keeps one client WebSocket open over successive backend legs
// (docs-internal#550, §1 b).
type wsRelay struct {
	p      *backendProxy
	l      leg
	r      *http.Request
	client *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	queue  chan wsMsg

	mu sync.Mutex
	// inflight are the requests written to the current leg and not yet
	// answered, by id, with their call ids.
	inflight     map[string][]string
	pushOn       bool
	dataTypes    json.RawMessage
	pushState    string
	sessionState string
}

func (p *backendProxy) serveWebSocket(w http.ResponseWriter, r *http.Request, l leg) {
	// The server's deadlines would cut the hijacked connection.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	var bc *websocket.Conn
	var refused *http.Response
	err := p.attempts(r.Context(), p.timing.RetryWindow, &l, func(backend string) (bool, error) {
		l.backend = backend
		c, resp, err := p.dialWebSocket(r.Context(), r, l) //nolint:bodyclose // the library owns the handshake response and nils its body
		if err == nil {
			bc = c
			return true, nil
		}
		// The backend answered: its refusal is the client's answer.
		if resp != nil {
			refused = resp
			return true, err
		}
		return false, err
	})
	if err != nil {
		if refused != nil {
			jmapcore.WriteProblem(w, refused.StatusCode, http.StatusText(refused.StatusCode))
			return
		}
		writeBackendError(w, l, err)
		return
	}
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{wsSubprotocol},
		// The origin was checked before authentication.
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		_ = bc.CloseNow()
		slog.Debug("jmap-login: websocket refused", "user", l.username, "err", err)
		return
	}
	defer client.CloseNow() //nolint:errcheck
	client.SetReadLimit(-1)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ws := &wsRelay{p: p, l: l, r: r, client: client, ctx: ctx, cancel: cancel,
		queue: make(chan wsMsg, p.timing.MaxConcurrentRequests), inflight: map[string][]string{}}
	go ws.readClient()
	if p.timing.WebSocketTimeout > 0 {
		go ws.keepAlive(p.timing.WebSocketTimeout)
	}
	ws.run(bc)
}

func (p *backendProxy) dialWebSocket(ctx context.Context, r *http.Request, l leg) (*websocket.Conn, *http.Response, error) {
	h := r.Header.Clone()
	for _, k := range []string{"Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version",
		"Sec-Websocket-Extensions", "Sec-Websocket-Protocol"} {
		h.Del(k)
	}
	p.setHeaders(h, l)
	var protos []string
	for _, v := range r.Header.Values("Sec-Websocket-Protocol") {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				protos = append(protos, s)
			}
		}
	}
	c, resp, err := websocket.Dial(ctx, p.scheme+"://"+l.backend+r.URL.RequestURI(), &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: p.transport},
		HTTPHeader:   h,
		Subprotocols: protos,
		// Inside the cluster: compressing this leg too costs CPU for nothing.
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return nil, resp, err
	}
	c.SetReadLimit(-1)
	return c, nil, nil
}

// run carries legs until the client goes or no backend takes a new one.
func (ws *wsRelay) run(bc *websocket.Conn) {
	for {
		lost := ws.leg(bc)
		_ = bc.CloseNow()
		if ws.ctx.Err() != nil {
			return
		}
		ws.failInflight()
		if lost != nil {
			// The backend closed the socket on purpose: the client gets the same.
			_ = ws.client.Close(*lost, "")
			return
		}
		p := ws.p
		if p.password || p.timing.PushWindow <= 0 {
			metricPushReconnects.WithLabelValues("websocket", "not_tried").Inc()
			ws.failQueued()
			_ = ws.client.Close(websocket.StatusServiceRestart, "backend unavailable")
			return
		}
		bc = ws.redial()
		if bc == nil {
			metricPushReconnects.WithLabelValues("websocket", "gave_up").Inc()
			slog.Info("jmap-login: push stream closed, no backend within the window", "kind", "websocket", "user", ws.l.username)
			ws.failQueued()
			_ = ws.client.Close(websocket.StatusServiceRestart, "backend unavailable")
			return
		}
		metricPushReconnects.WithLabelValues("websocket", "reconnected").Inc()
		if err := ws.reenablePush(bc); err != nil {
			slog.Debug("jmap-login: push enable on the new leg failed", "user", ws.l.username, "err", err)
		}
	}
}

// leg returns the backend's close status when a new leg would not change it,
// nil when the leg was lost or the client went.
func (ws *wsRelay) leg(bc *websocket.Conn) *websocket.StatusCode {
	ctx, cancel := context.WithCancel(ws.ctx)
	defer cancel()
	ended := make(chan error, 4)
	// The leg is lost push_backend_silence after its last sign of life: a
	// message or a pong from the backend.
	silent := make(chan struct{})
	var once sync.Once
	life := time.AfterFunc(ws.p.timing.PushBackendSilence, func() { once.Do(func() { close(silent) }) })
	defer life.Stop()
	touch := func() { life.Reset(ws.p.timing.PushBackendSilence) }
	var wg sync.WaitGroup
	wg.Go(func() { ended <- ws.writeBackend(ctx, bc) })
	wg.Go(func() { ended <- ws.readBackend(ctx, bc, touch) })
	wg.Go(func() { ws.pingBackend(ctx, bc, touch) })
	wg.Go(func() {
		select {
		case <-ctx.Done():
		case <-silent:
			metricPushBackendSilent.WithLabelValues("websocket").Inc()
			slog.Debug("jmap-login: push backend leg silent, taken as lost", "kind", "websocket", "user", ws.l.username, "backend", ws.l.backend)
			ended <- errBackendSilent
		}
	})
	var err error
	select {
	case <-ws.ctx.Done():
	case err = <-ended:
	}
	cancel()
	_ = bc.CloseNow()
	wg.Wait()
	if err == nil {
		return nil
	}
	switch st := websocket.CloseStatus(err); st {
	case -1, websocket.StatusGoingAway, websocket.StatusAbnormalClosure, websocket.StatusInternalError,
		websocket.StatusServiceRestart, websocket.StatusTryAgainLater, websocket.StatusBadGateway:
		return nil
	default:
		return &st
	}
}

func (ws *wsRelay) writeBackend(ctx context.Context, bc *websocket.Conn) error {
	for {
		var m wsMsg
		select {
		case <-ctx.Done():
			return nil
		case m = <-ws.queue:
		}
		if m.id != "" {
			ws.mu.Lock()
			ws.inflight[m.id] = m.calls
			ws.mu.Unlock()
		}
		if err := bc.Write(ctx, m.typ, m.b); err != nil {
			return err
		}
	}
}

// readBackend streams each backend message to the client as it arrives, and
// reads its top-level fields on the way.
func (ws *wsRelay) readBackend(ctx context.Context, bc *websocket.Conn, touch func()) error {
	for {
		typ, rd, err := bc.Reader(ctx)
		if err != nil {
			return err
		}
		touch()
		wr, err := ws.client.Writer(ws.ctx, typ)
		if err != nil {
			ws.cancel()
			return nil
		}
		sn := newSniffer()
		_, err = io.Copy(wr, io.TeeReader(rd, sn))
		if err != nil {
			// A message cut half way cannot be finished for the client.
			_ = ws.client.Close(websocket.StatusServiceRestart, "backend unavailable")
			ws.cancel()
			return nil
		}
		if err := wr.Close(); err != nil {
			ws.cancel()
			return nil
		}
		ws.mu.Lock()
		switch sn.out["@type"] {
		case "Response", "RequestError":
			delete(ws.inflight, sn.out["requestId"])
		case "StateChange":
			if v := sn.out["pushState"]; v != "" {
				ws.pushState = v
			}
		}
		if v := sn.out["sessionState"]; v != "" {
			ws.sessionState = v
		}
		ws.mu.Unlock()
	}
}

// readClient reads client messages for whichever leg is current, and keeps
// reading while a new one is made.
func (ws *wsRelay) readClient() {
	defer ws.cancel()
	max := ws.p.maxSizeRequest
	for {
		typ, rd, err := ws.client.Reader(ws.ctx)
		if err != nil {
			return
		}
		var b []byte
		if max > 0 {
			b, err = io.ReadAll(io.LimitReader(rd, max+1))
			if err == nil && int64(len(b)) > max {
				_, _ = io.Copy(io.Discard, rd)
				ws.sendClient(requestError("", "maxSizeRequest", "The request exceeds maxSizeRequest."))
				continue
			}
		} else {
			b, err = io.ReadAll(rd)
		}
		if err != nil {
			return
		}
		m := wsMsg{typ: typ, b: b}
		var hdr struct {
			Type        string            `json:"@type"`
			ID          string            `json:"id"`
			MethodCalls []json.RawMessage `json:"methodCalls"`
			DataTypes   json.RawMessage   `json:"dataTypes"`
			PushState   string            `json:"pushState"`
		}
		_ = json.Unmarshal(b, &hdr)
		ws.mu.Lock()
		switch hdr.Type {
		case "Request":
			m.id = hdr.ID
			for _, c := range hdr.MethodCalls {
				var call []json.RawMessage
				var id string
				if json.Unmarshal(c, &call) == nil && len(call) == 3 && json.Unmarshal(call[2], &id) == nil {
					m.calls = append(m.calls, id)
				}
			}
		case "WebSocketPushEnable":
			ws.pushOn, ws.dataTypes = true, hdr.DataTypes
			if hdr.PushState != "" {
				ws.pushState = hdr.PushState
			}
		case "WebSocketPushDisable":
			ws.pushOn = false
		}
		busy := len(ws.inflight) + len(ws.queue)
		ws.mu.Unlock()
		if m.id != "" && busy >= cap(ws.queue) {
			ws.sendClient(requestError(m.id, "maxConcurrentRequests", "Too many requests in progress."))
			continue
		}
		select {
		case ws.queue <- m:
		case <-ws.ctx.Done():
			return
		}
	}
}

// keepAlive pings the client as the backend does, during a reconnect too.
func (ws *wsRelay) keepAlive(timeout time.Duration) {
	interval := timeout / 2
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ws.ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ws.ctx, interval)
		err := ws.client.Ping(pctx)
		cancel()
		if err != nil {
			_ = ws.client.CloseNow()
			ws.cancel()
			return
		}
	}
}

// redial opens a leg to the backend the director names now, on the retry
// clock, for up to the push window; nil when none took it.
func (ws *wsRelay) redial() *websocket.Conn {
	p := ws.p
	if addr, err := p.router.Backend(ws.l.username, ws.l.sessionID); err == nil {
		ws.l.backend = addr
	}
	var bc *websocket.Conn
	err := p.attempts(ws.ctx, p.timing.PushWindow, &ws.l, func(backend string) (bool, error) {
		ws.l.backend = backend
		c, _, err := p.dialWebSocket(ws.ctx, ws.r, ws.l) //nolint:bodyclose // the library owns the handshake response and nils its body
		slog.Debug("jmap-login: push reconnect attempt", "kind", "websocket", "user", ws.l.username, "backend", backend, "err", err)
		if err != nil {
			return false, err
		}
		bc = c
		return true, nil
	})
	if err != nil {
		return nil
	}
	return bc
}

// reenablePush asks the new leg for push from the last pushState the client
// was given, so it sends at once what moved during the gap.
func (ws *wsRelay) reenablePush(bc *websocket.Conn) error {
	ws.mu.Lock()
	on, types, state := ws.pushOn, ws.dataTypes, ws.pushState
	ws.mu.Unlock()
	if !on {
		return nil
	}
	m := map[string]any{"@type": "WebSocketPushEnable", "dataTypes": types}
	if len(types) == 0 {
		m["dataTypes"] = nil
	}
	if state != "" {
		m["pushState"] = state
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return bc.Write(ws.ctx, websocket.MessageText, b)
}

// failInflight answers every request the lost leg had taken with
// serverUnavailable for each call (RFC 8620 §3.6.2); none is sent again.
func (ws *wsRelay) failInflight() {
	ws.mu.Lock()
	in := ws.inflight
	ws.inflight = map[string][]string{}
	state := ws.sessionState
	ws.mu.Unlock()
	for id, calls := range in {
		ws.sendClient(unavailable(id, calls, state))
	}
}

// failQueued answers the requests still waiting for a leg.
func (ws *wsRelay) failQueued() {
	ws.mu.Lock()
	state := ws.sessionState
	ws.mu.Unlock()
	for {
		select {
		case m := <-ws.queue:
			if m.id != "" {
				ws.sendClient(unavailable(m.id, m.calls, state))
			}
		default:
			return
		}
	}
}

func (ws *wsRelay) sendClient(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_ = ws.client.Write(ws.ctx, websocket.MessageText, b)
}

func unavailable(id string, calls []string, sessionState string) map[string]any {
	resps := make([]any, 0, len(calls))
	for _, c := range calls {
		resps = append(resps, []any{"error", map[string]string{"type": "serverUnavailable"}, c})
	}
	return map[string]any{"@type": "Response", "requestId": id, "methodResponses": resps, "sessionState": sessionState}
}

func requestError(id, limit, detail string) map[string]any {
	out := map[string]any{"@type": "RequestError", "type": "urn:ietf:params:jmap:error:limit",
		"status": http.StatusBadRequest, "limit": limit, "detail": detail}
	if id != "" {
		out["requestId"] = id
	}
	return out
}

// sniffer reads the top-level string fields a relay needs from a JSON
// message as it streams past, without holding the message.
type sniffer struct {
	depth                 int
	inStr, esc, collect   bool
	expectKey, afterColon bool
	key                   string
	buf                   []byte
	out                   map[string]string
}

var snifferWanted = map[string]bool{"@type": true, "requestId": true, "pushState": true, "sessionState": true}

func newSniffer() *sniffer { return &sniffer{out: map[string]string{}} }

func (s *sniffer) Write(p []byte) (int, error) {
	for _, c := range p {
		if s.inStr {
			switch {
			case s.esc:
				s.esc = false
			case c == '\\':
				s.esc = true
			case c == '"':
				s.inStr = false
				if s.collect {
					v := unquote(s.buf)
					if s.expectKey {
						s.key, s.expectKey = v, false
					} else {
						s.out[s.key] = v
					}
				}
				s.collect = false
				continue
			}
			if s.collect {
				s.buf = append(s.buf, c)
			}
			continue
		}
		switch c {
		case '"':
			s.inStr, s.buf = true, s.buf[:0]
			s.collect = s.depth == 1 && (s.expectKey || (s.afterColon && snifferWanted[s.key]))
			s.afterColon = false
		case '{', '[':
			s.depth++
			s.expectKey = s.depth == 1 && c == '{'
			s.afterColon = false
		case '}', ']':
			s.depth--
		case ':':
			s.afterColon = s.depth == 1
		case ',':
			if s.depth == 1 {
				s.expectKey, s.afterColon = true, false
			}
		default:
			if s.depth == 1 && c > ' ' {
				s.afterColon = false
			}
		}
	}
	return len(p), nil
}

// unquote decodes the inside of a JSON string, escapes included.
func unquote(raw []byte) string {
	var v string
	if json.Unmarshal(append(append([]byte{'"'}, raw...), '"'), &v) != nil {
		return string(raw)
	}
	return v
}

// pingBackend asks the backend leg for a pong every push_backend_ping, and a
// pong counts as a sign of life. A failed ping decides nothing: a leg the
// backend closed is ended by its read side, with the backend's close status.
func (ws *wsRelay) pingBackend(ctx context.Context, bc *websocket.Conn, touch func()) {
	t := time.NewTicker(ws.p.timing.PushBackendPing)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := bc.Ping(ctx); err != nil {
			<-ctx.Done()
			return
		}
		touch()
	}
}

var errBackendSilent = errors.New("jmap-login: push backend leg silent")
