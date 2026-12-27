package jmaplogin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// wsBackend is a JMAP WebSocket backend. It answers a Request unless its id
// starts with "hold", records every message and the password of each leg,
// and drop ends its current leg as a restart does.
type wsBackend struct {
	addr string
	mu   sync.Mutex
	got  []map[string]any
	pwds []string
	legs []*websocket.Conn
	// state is sent as a StateChange in answer to a push enable.
	state string
}

func newWSBackend(t *testing.T, state string) *wsBackend {
	t.Helper()
	b := &wsBackend{state: state}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{wsSubprotocol}})
		if err != nil {
			return
		}
		defer c.CloseNow() //nolint:errcheck
		b.mu.Lock()
		b.legs = append(b.legs, c)
		b.pwds = append(b.pwds, r.Header.Get(jmapcore.HdrPassword))
		b.mu.Unlock()
		for {
			_, raw, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			b.mu.Lock()
			b.got = append(b.got, m)
			b.mu.Unlock()
			switch m["@type"] {
			case "Request":
				if id, _ := m["id"].(string); !strings.HasPrefix(id, "hold") {
					_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"@type":"Response","requestId":"`+id+`","methodResponses":[],"sessionState":"s1"}`))
				}
			case "WebSocketPushEnable":
				_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"@type":"StateChange","changed":{"a":{"Mailbox":"m2"}},"pushState":"`+b.state+`"}`))
			}
		}
	}))
	t.Cleanup(s.Close)
	b.addr = s.Listener.Addr().String()
	return b
}

func (b *wsBackend) drop(status websocket.StatusCode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.legs {
		if status == 0 {
			_ = c.CloseNow()
		} else {
			_ = c.Close(status, "")
		}
	}
	b.legs = nil
}

func (b *wsBackend) messages() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.got...)
}

func (b *wsBackend) legCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pwds)
}

func (b *wsBackend) waitFor(t *testing.T, n int) {
	t.Helper()
	if !eventually(func() bool { return len(b.messages()) >= n }) {
		t.Fatalf("the backend got %d messages, want %d", len(b.messages()), n)
	}
}

func wsSend(t *testing.T, c *websocket.Conn, s string) {
	t.Helper()
	if err := c.Write(t.Context(), websocket.MessageText, []byte(s)); err != nil {
		t.Fatal(err)
	}
}

func wsRead(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, raw, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return m
}

func request(id string, calls ...string) string {
	cs := make([]string, 0, len(calls))
	for _, c := range calls {
		cs = append(cs, `["Core/echo",{},"`+c+`"]`)
	}
	return `{"@type":"Request","id":"` + id + `","using":["urn:ietf:params:jmap:core"],"methodCalls":[` + strings.Join(cs, ",") + `]}`
}

func wsProxy(t *testing.T, tm Timing, password bool, addrs ...string) string {
	t.Helper()
	_, base := startServer(t, Options{Router: &seqRouter{addrs: addrs}, Timing: tm, PasswordToBackend: password, MaxSizeRequest: 4096})
	return base
}

// The backend leg is lost: a request in flight gets serverUnavailable for each
// call and is never sent again; push is enabled on the new leg with the last
// pushState, and what moved in the gap arrives; a request sent in the gap
// reaches the new backend.
func TestAWebSocketOutlivesItsBackend(t *testing.T) {
	a, b := newWSBackend(t, "p1"), newWSBackend(t, "p2")
	tm := pushTiming(2 * time.Second)
	c := openUpgrade(t, wsProxy(t, tm, false, a.addr, b.addr), nil)
	reconnected := counterDelta(metricPushReconnects, "websocket", "reconnected")

	wsSend(t, c, `{"@type":"WebSocketPushEnable","dataTypes":["Mailbox"]}`)
	if m := wsRead(t, c); m["pushState"] != "p1" {
		t.Fatalf("first state change %v", m)
	}
	wsSend(t, c, request("hold1", "c1", "c2"))
	a.waitFor(t, 2)
	a.drop(0)

	m := wsRead(t, c)
	if m["@type"] != "Response" || m["requestId"] != "hold1" {
		t.Fatalf("got %v, want the held request answered", m)
	}
	resps, _ := m["methodResponses"].([]any)
	if len(resps) != 2 {
		t.Fatalf("%d method responses, want one per call", len(resps))
	}
	for i, want := range []string{"c1", "c2"} {
		r, _ := resps[i].([]any)
		args, _ := r[1].(map[string]any)
		if r[0] != "error" || args["type"] != "serverUnavailable" || r[2] != want {
			t.Errorf("response %d = %v, want serverUnavailable for %s", i, r, want)
		}
	}
	wsSend(t, c, request("r2", "c3"))

	if m := wsRead(t, c); m["@type"] != "StateChange" || m["pushState"] != "p2" {
		t.Fatalf("after the gap %v, want the new backend's state change", m)
	}
	if m := wsRead(t, c); m["requestId"] != "r2" {
		t.Fatalf("got %v, want the request sent in the gap answered", m)
	}
	got := b.messages()
	if len(got) != 2 || got[0]["@type"] != "WebSocketPushEnable" || got[0]["pushState"] != "p1" {
		t.Fatalf("the new backend got %v, want push enabled from p1 first", got)
	}
	if got[1]["id"] != "r2" {
		t.Errorf("the new backend got %v, want r2 and not the held request", got[1])
	}
	if types, _ := got[0]["dataTypes"].([]any); len(types) != 1 || types[0] != "Mailbox" {
		t.Errorf("push enabled again with dataTypes %v, want [Mailbox]", got[0]["dataTypes"])
	}
	if d := reconnected(); d != 1 {
		t.Errorf("reconnected counted %v, want 1", d)
	}
}

// Legs that are not made again: no backend within the window, the window
// off, session survival off with the window on, the password mode. The
// client is closed with 1012 and a request held for the new leg is answered;
// the backend sees no second leg.
func TestAWebSocketThatCannotGoOnClosesWith1012(t *testing.T) {
	for _, tc := range []struct {
		name     string
		window   time.Duration
		password bool
		refuse   bool
		result   string
		off      bool // session survival switched off, the windows left on
	}{
		{"no backend within the window", 300 * time.Millisecond, false, true, "gave_up", false},
		{"window off", 0, false, false, "not_tried", false},
		{"password mode", 2 * time.Second, true, false, "not_tried", false},
		{"session survival off", 0, false, false, "not_tried", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newWSBackend(t, "p1"), newWSBackend(t, "p2")
			next := b.addr
			if tc.refuse {
				next = refusedAddr(t)
			}
			rt := &seqRouter{addrs: []string{a.addr, next}}
			tm := pushTiming(tc.window)
			if tc.off {
				tm = survivalOffTiming()
			}
			_, base := startServer(t, Options{Router: rt, Timing: tm, PasswordToBackend: tc.password})
			c := openUpgrade(t, base, nil)
			moved := counterDelta(metricPushReconnects, "websocket", tc.result)
			wsSend(t, c, request("r1", "c1"))
			_ = wsRead(t, c)
			start := time.Now()
			a.drop(0)
			if tc.refuse {
				// Sent once the proxy looks for a new leg, so it waits in the queue.
				if !eventually(func() bool { return rt.lookups() > 1 }) {
					t.Fatal("the proxy never looked for a new leg")
				}
				wsSend(t, c, request("q1", "c9"))
				if m := wsRead(t, c); m["requestId"] != "q1" {
					t.Fatalf("got %v, want the queued request answered before the close", m)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.window+3*time.Second)
			defer cancel()
			for {
				_, _, err := c.Read(ctx)
				if err == nil {
					continue
				}
				if st := websocket.CloseStatus(err); st != websocket.StatusServiceRestart {
					t.Fatalf("closed with %v (%v), want 1012", st, err)
				}
				break
			}
			if tc.refuse && time.Since(start) < tc.window {
				t.Errorf("closed after %v, before the %v window ended", time.Since(start), tc.window)
			}
			if n := b.legCount(); n != 0 {
				t.Errorf("the next backend got %d legs, want none", n)
			}
			if !eventually(func() bool { return moved() == 1 }) {
				t.Errorf("%s counted %v, want 1", tc.result, moved())
			}
		})
	}
}

// A backend closing its socket for a reason a new leg does not change is
// passed to the client, not reconnected.
func TestABackendCloseIsPassedOn(t *testing.T) {
	a, b := newWSBackend(t, "p1"), newWSBackend(t, "p2")
	c := openUpgrade(t, wsProxy(t, pushTiming(2*time.Second), false, a.addr, b.addr), nil)
	wsSend(t, c, request("r1", "c1"))
	_ = wsRead(t, c)
	a.drop(websocket.StatusPolicyViolation)
	_, _, err := c.Read(t.Context())
	if st := websocket.CloseStatus(err); st != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %v, want the backend's 1008", st)
	}
	if b.legCount() != 0 {
		t.Error("a backend close was reconnected")
	}
}

// Under the password mode a request is still retried: its password goes to
// the backend that answers, once.
func TestThePasswordModeStillRetriesARequest(t *testing.T) {
	live, served := liveBackend(t)
	_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{refusedAddr(t), live}},
		Timing: retryTiming(2 * time.Second), PasswordToBackend: true})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/jmap/api", strings.NewReader(retryBody))
	req.Header.Set("Authorization", basic("u1", "pw"))
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || served.Load() != 1 {
		t.Fatalf("status %d, served %d; want 200 from one backend", resp.StatusCode, served.Load())
	}
}

// A client message over the size cap is answered with maxSizeRequest and not
// sent; a request past the concurrency cap is answered with
// maxConcurrentRequests.
func TestAWebSocketMessageOverACapIsRefused(t *testing.T) {
	a := newWSBackend(t, "p1")
	tm := pushTiming(2 * time.Second)
	tm.MaxConcurrentRequests = 1
	c := openUpgrade(t, wsProxy(t, tm, false, a.addr), nil)

	wsSend(t, c, request("big", strings.Repeat("x", 5000)))
	if m := wsRead(t, c); m["@type"] != "RequestError" || m["limit"] != "maxSizeRequest" {
		t.Fatalf("got %v, want a maxSizeRequest RequestError", m)
	}
	wsSend(t, c, request("hold1", "c1"))
	a.waitFor(t, 1)
	wsSend(t, c, request("r2", "c2"))
	if m := wsRead(t, c); m["limit"] != "maxConcurrentRequests" || m["requestId"] != "r2" {
		t.Fatalf("got %v, want maxConcurrentRequests for r2", m)
	}
	for _, m := range a.messages() {
		if m["id"] == "big" || m["id"] == "r2" {
			t.Errorf("a refused message reached the backend: %v", m["id"])
		}
	}
}

// The client leg is pinged while a new backend leg is made, and the client
// goes on on the new leg.
func TestTheClientIsPingedDuringAReconnect(t *testing.T) {
	a, b := newWSBackend(t, "p1"), newWSBackend(t, "p2")
	tm := pushTiming(3 * time.Second)
	tm.WebSocketTimeout = 200 * time.Millisecond
	rt := &seqRouter{addrs: []string{a.addr, refusedAddr(t)}}
	_, base := startServer(t, Options{Router: rt, Timing: tm})
	var pings atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(base, "http://")+"/jmap/ws/", &websocket.DialOptions{ //nolint:bodyclose // the library owns the handshake response and nils its body
		HTTPHeader:     http.Header{"Authorization": {basic("u1", "pw")}},
		Subprotocols:   []string{wsSubprotocol},
		OnPingReceived: func(context.Context, []byte) bool { pings.Add(1); return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow() //nolint:errcheck
	wsSend(t, c, request("r1", "c1"))
	_ = wsRead(t, c)
	a.drop(0)
	read := make(chan map[string]any, 1)
	go func() {
		_, raw, err := c.Read(ctx)
		if err != nil {
			close(read)
			return
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		read <- m
	}()
	time.Sleep(time.Second)
	before := pings.Load()
	rt.mu.Lock()
	rt.addrs = append(rt.addrs, b.addr)
	rt.mu.Unlock()
	wsSend(t, c, request("r2", "c2"))
	m, ok := <-read
	if !ok || m["requestId"] != "r2" {
		t.Fatalf("got %v (open %v), want r2 answered on the new leg", m, ok)
	}
	if before < 3 {
		t.Errorf("%d pings in a second of reconnecting, want one per 100 ms", before)
	}
}

// A backend that refuses the upgrade has answered: the client gets its
// status, and no other backend is asked.
func TestABackendRefusalOfTheUpgradeIsPassedOn(t *testing.T) {
	var n atomic.Int32
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		http.Error(w, "no", http.StatusForbidden)
	}))
	t.Cleanup(refusing.Close)
	b := newWSBackend(t, "p2")
	_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{refusing.Listener.Addr().String(), b.addr}}, Timing: pushTiming(2 * time.Second)})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(base, "http://")+"/jmap/ws/", &websocket.DialOptions{ //nolint:bodyclose // the library owns the handshake response and nils its body
		HTTPHeader: http.Header{"Authorization": {basic("u1", "pw")}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("dial: %v, want the backend's 403", err)
	}
	if n.Load() != 1 || b.legCount() != 0 {
		t.Errorf("the refusing backend was asked %d times and the next %d, want 1 and 0", n.Load(), b.legCount())
	}
}

// Only the message's own top-level fields are read, decoded; a nested one or
// a string value naming a key is not taken.
func TestTheSnifferReadsTopLevelFieldsOnly(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     map[string]string
	}{
		{"response", `{"@type":"Response","methodResponses":[["x",{"requestId":"inner"},"c"]],"requestId":"r1","sessionState":"s"}`,
			map[string]string{"@type": "Response", "requestId": "r1", "sessionState": "s"}},
		{"state change", `{"@type":"StateChange","changed":{"a":{"pushState":"no"}},"pushState":"p\"1"}`,
			map[string]string{"@type": "StateChange", "pushState": `p"1`}},
		{"escaped key", `{"push\u0053tate":"p2"}`, map[string]string{"pushState": "p2"}},
		{"value naming a key", `{"detail":"requestId","@type":"RequestError"}`, map[string]string{"@type": "RequestError"}},
		{"number before a key", `{"status":400,"requestId":"r2"}`, map[string]string{"requestId": "r2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sn := newSniffer()
			// Fed a byte at a time, as a stream may split it anywhere.
			for i := range len(tc.in) {
				_, _ = sn.Write([]byte{tc.in[i]})
			}
			if len(sn.out) != len(tc.want) {
				t.Fatalf("got %v, want %v", sn.out, tc.want)
			}
			for k, v := range tc.want {
				if sn.out[k] != v {
					t.Errorf("%s = %q, want %q", k, sn.out[k], v)
				}
			}
		})
	}
}
