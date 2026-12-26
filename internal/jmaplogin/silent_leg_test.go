package jmaplogin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// liveESBackend sends an event every interval on every stream, as a backend
// that answers its pings, and counts the streams it opened.
type liveESBackend struct {
	addr  string
	opens atomic.Int32
}

func newLiveESBackend(t *testing.T, interval time.Duration) *liveESBackend {
	t.Helper()
	b := &liveESBackend{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.opens.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for i := 100; ; i++ {
			if _, err := fmt.Fprintf(w, "id: %d\nevent: state\ndata: {}\n\n", i); err != nil || rc.Flush() != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(interval):
			}
		}
	}))
	t.Cleanup(s.Close)
	b.addr = s.Listener.Addr().String()
	return b
}

func silenceTiming() Timing {
	tm := pushTiming(3 * time.Second)
	tm.PushBackendPing, tm.PushBackendSilence = 100*time.Millisecond, 300*time.Millisecond
	return tm
}

// countAfter counts the events on ids for d, from now.
func countAfter(ids <-chan string, d time.Duration) (int, bool) {
	n, deadline := 0, time.After(d)
	for {
		select {
		case _, ok := <-ids:
			if !ok {
				return n, false
			}
			n++
		case <-deadline:
			return n, true
		}
	}
}

// The backend leg of an EventSource dies without a close: the proxy takes it
// as lost after push_backend_silence and reopens it on the next backend
// inside push_reconnect_window. Under the password mode the client's stream
// is closed instead, and the next backend is never asked.
func TestAnEventSourceLegThatGoesSilentIsReopened(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password bool
	}{
		{"reopened", false},
		{"password mode, closed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newBlackhole(t, streamBackend(t, 50*time.Millisecond))
			b := newLiveESBackend(t, 50*time.Millisecond)
			rt := &seqRouter{addrs: []string{a.addr()}}
			_, base := startServer(t, Options{Router: rt, Timing: silenceTiming(), PasswordToBackend: tc.password})
			silent := counterDelta(metricPushBackendSilent, "", "eventsource")
			reconnected := counterDelta(metricPushReconnects, "eventsource", "reconnected")
			ids := openStream(t, base)
			if _, ok := nextID(ids, 2*time.Second); !ok {
				t.Fatal("no first event")
			}
			a.kill()
			rt.mu.Lock()
			rt.addrs = append(rt.addrs, b.addr)
			rt.mu.Unlock()
			// What was in flight before the kill drains first.
			_, _ = countAfter(ids, 100*time.Millisecond)
			n, open := countAfter(ids, 2*time.Second)
			if tc.password {
				if open || b.opens.Load() != 0 {
					t.Fatalf("open %v, next backend asked %d times: want the stream closed, no second leg", open, b.opens.Load())
				}
			} else if n == 0 || b.opens.Load() != 1 || reconnected() != 1 {
				t.Fatalf("%d events after the kill, next backend asked %d times, reconnected %v: want the stream reopened once",
					n, b.opens.Load(), reconnected())
			}
			if d := silent(); d != 1 {
				t.Errorf("silent legs counted %v, want 1", d)
			}
		})
	}
}

// The backend leg of a WebSocket dies without a close: the unanswered ping
// ends it after push_backend_silence, and a request sent once it is lost is
// answered by the next backend. Under the password mode the client is closed
// with 1012 instead.
func TestAWebSocketLegThatGoesSilentIsReconnected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password bool
	}{
		{"reconnected", false},
		{"password mode, closed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wa := newWSBackend(t, "p1")
			a := newBlackhole(t, wa.addr)
			b := newWSBackend(t, "p2")
			rt := &seqRouter{addrs: []string{a.addr()}}
			_, base := startServer(t, Options{Router: rt, Timing: silenceTiming(), PasswordToBackend: tc.password})
			silent := counterDelta(metricPushBackendSilent, "", "websocket")
			c := openUpgrade(t, base, nil)
			wsSend(t, c, request("r1", "c1"))
			_ = wsRead(t, c)
			a.kill()
			rt.mu.Lock()
			rt.addrs = append(rt.addrs, b.addr)
			rt.mu.Unlock()
			if !eventually(func() bool { return silent() == 1 }) {
				t.Fatalf("silent legs counted %v, want 1", silent())
			}
			if tc.password {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				_, _, err := c.Read(ctx)
				if st := websocket.CloseStatus(err); st != websocket.StatusServiceRestart {
					t.Fatalf("closed with %v (%v), want 1012", st, err)
				}
				if b.legCount() != 0 {
					t.Error("a second leg was made under the password mode")
				}
				return
			}
			wsSend(t, c, request("r2", "c2"))
			if m := wsRead(t, c); m["requestId"] != "r2" {
				t.Fatalf("got %v, want r2 answered by the next backend", m)
			}
			if b.legCount() != 1 {
				t.Errorf("the next backend got %d legs, want 1", b.legCount())
			}
		})
	}
}

// pingBackend serves an EventSource that pings at the ping its query asks for,
// in seconds, and records what it was asked.
type pingBackend struct {
	addr  string
	mu    sync.Mutex
	asked []string
}

func newPingBackend(t *testing.T) *pingBackend {
	t.Helper()
	b := &pingBackend{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query().Get("ping")
		b.mu.Lock()
		b.asked = append(b.asked, v)
		b.mu.Unlock()
		var n int
		_, _ = fmt.Sscan(v, &n)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "id: 1\nevent: state\ndata: {}\n\n")
		_ = http.NewResponseController(w).Flush()
		if n <= 0 {
			<-r.Context().Done()
			return
		}
		tick := time.NewTicker(time.Duration(n) * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
				_, _ = fmt.Fprintf(w, "event: ping\ndata: {\"interval\":%d}\n\n", n)
				_ = http.NewResponseController(w).Flush()
			}
		}
	}))
	t.Cleanup(s.Close)
	b.addr = s.Listener.Addr().String()
	return b
}

// The backend is asked for a ping at push_backend_ping, or at the client's own
// when that is shorter. The client gets pings only as it asked: none without a
// ping, and at its own interval, with that interval in the data, when it asked
// for a longer one than the proxy's.
func TestTheClientGetsOnlyThePingsItAskedFor(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		wantAsked   string
		wantPings   func(n int) bool
		wantData    string
	}{
		{"no ping asked", "", "1", func(n int) bool { return n == 0 }, ""},
		{"a longer ping than the proxy's", "&ping=2", "1", func(n int) bool { return n >= 1 && n <= 2 }, `data: {"interval":2}`},
		{"a ping the proxy's own", "&ping=1", "1", func(n int) bool { return n >= 3 }, `data: {"interval":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newPingBackend(t)
			tm := pushTiming(3 * time.Second)
			tm.PushBackendPing, tm.PushBackendSilence = time.Second, 3*time.Second
			_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{b.addr}}, Timing: tm})
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+eventSourcePath+"?types=*"+tc.query, nil)
			req.Header.Set("Authorization", basic("u1", "pw"))
			resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req) //nolint:bodyclose // closed by the defer below
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck
			lines := make(chan string, 64)
			go func() {
				defer close(lines)
				buf := make([]byte, 4096)
				var acc strings.Builder
				for {
					n, err := resp.Body.Read(buf)
					acc.Write(buf[:n])
					for {
						s := acc.String()
						i := strings.Index(s, "\n")
						if i < 0 {
							break
						}
						lines <- s[:i]
						acc.Reset()
						acc.WriteString(s[i+1:])
					}
					if err != nil {
						return
					}
				}
			}()
			pings, datas := 0, map[string]bool{}
			deadline := time.After(3500 * time.Millisecond)
		read:
			for {
				select {
				case l, ok := <-lines:
					if !ok {
						break read
					}
					if l == "event: ping" {
						pings++
					}
					if strings.HasPrefix(l, `data: {"interval"`) {
						datas[l] = true
					}
				case <-deadline:
					break read
				}
			}
			_ = resp.Body.Close()
			if !tc.wantPings(pings) {
				t.Errorf("%d pings to the client in 3.5 s", pings)
			}
			if tc.wantData != "" && (len(datas) != 1 || !datas[tc.wantData]) {
				t.Errorf("ping data %v, want only %s", datas, tc.wantData)
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.asked) != 1 || b.asked[0] != tc.wantAsked {
				t.Errorf("the backend was asked ping=%q, want %q", b.asked, tc.wantAsked)
			}
		})
	}
}

// The ping that reaches the client is the tick closest to its interval: a
// tick a little late on a multiple of the proxy's ping does not pass early.
func TestAPingPassesAtTheClientsInterval(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, tc := range []struct {
		name    string
		client  time.Duration
		elapsed time.Duration
		want    bool
	}{
		{"first tick, a little late", 2 * time.Second, 1001 * time.Millisecond, false},
		{"first tick, a little early", 2 * time.Second, 999 * time.Millisecond, false},
		{"second tick, a little early", 2 * time.Second, 1999 * time.Millisecond, true},
		{"second tick, a little late", 2 * time.Second, 2001 * time.Millisecond, true},
		{"third tick of a 3 s client, early", 3 * time.Second, 2999 * time.Millisecond, true},
		{"second tick of a 3 s client, late", 3 * time.Second, 2001 * time.Millisecond, false},
	} {
		p := &pings{client: tc.client, ask: time.Second, last: start}
		if got := p.pass(start.Add(tc.elapsed)); got != tc.want {
			t.Errorf("%s: pass after %v = %v, want %v", tc.name, tc.elapsed, got, tc.want)
		}
	}
}

// A WebSocket leg is lost push_backend_silence after its last sign of life,
// not a ping period later: killed right after a pong, the next backend gets
// its leg within the silence and the redial.
func TestAWebSocketLegIsLostAtTheSilenceAfterItsLastPong(t *testing.T) {
	wa := newWSBackend(t, "p1")
	a := newBlackhole(t, wa.addr)
	b := newWSBackend(t, "p2")
	rt := &seqRouter{addrs: []string{a.addr(), b.addr}}
	tm := pushTiming(3 * time.Second)
	tm.PushBackendPing, tm.PushBackendSilence = 250*time.Millisecond, 300*time.Millisecond
	_, base := startServer(t, Options{Router: rt, Timing: tm})
	c := openUpgrade(t, base, nil)
	wsSend(t, c, request("r1", "c1"))
	_ = wsRead(t, c)
	// An idle leg lives on its pongs: no message for over two silences.
	time.Sleep(2 * tm.PushBackendSilence)
	if b.legCount() != 0 {
		t.Fatal("an idle leg that answers its pings was taken as lost")
	}
	for len(a.pongs) > 0 {
		<-a.pongs
	}
	select {
	case <-a.pongs:
	case <-time.After(2 * time.Second):
		t.Fatal("no pong seen from the backend")
	}
	a.kill()
	killed := time.Now()
	if !eventually(func() bool { return b.legCount() == 1 }) {
		t.Fatal("no leg to the next backend")
	}
	if took := time.Since(killed); took > tm.PushBackendSilence+150*time.Millisecond {
		t.Errorf("the next leg came %v after the last pong, want within the %v silence", took, tm.PushBackendSilence)
	}
}

// A backend that closes its leg while a ping waits for its pong ended the leg;
// it was not silent, so the silent counter stays as it was.
func TestALegClosedDuringAPingIsNotCountedSilent(t *testing.T) {
	closing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{wsSubprotocol}})
		if err != nil {
			return
		}
		_, raw, err := c.Read(r.Context())
		if err != nil {
			return
		}
		_ = c.Write(r.Context(), websocket.MessageText, raw)
		// Not reading leaves the proxy's pings without a pong; then the
		// connection goes, with no close frame.
		time.Sleep(300 * time.Millisecond)
		_ = c.CloseNow()
	}))
	t.Cleanup(closing.Close)
	b := newWSBackend(t, "p2")
	rt := &seqRouter{addrs: []string{closing.Listener.Addr().String(), b.addr}}
	tm := pushTiming(3 * time.Second)
	tm.PushBackendPing, tm.PushBackendSilence = 50*time.Millisecond, 2*time.Second
	_, base := startServer(t, Options{Router: rt, Timing: tm})
	silent := counterDelta(metricPushBackendSilent, "", "websocket")
	c := openUpgrade(t, base, nil)
	wsSend(t, c, request("r1", "c1"))
	_ = wsRead(t, c)
	if !eventually(func() bool { return b.legCount() == 1 }) {
		t.Fatal("no leg to the next backend after the close")
	}
	if d := silent(); d != 0 {
		t.Errorf("silent legs counted %v for a leg the backend closed, want 0", d)
	}
}

// A backend that keeps sending but answers no ping is alive: its messages are
// a sign of life, so the leg is neither counted silent nor torn down.
func TestALegThatKeepsSendingIsNotSilentWithoutPongs(t *testing.T) {
	var legs atomic.Int32
	talking := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{wsSubprotocol}})
		if err != nil {
			return
		}
		defer c.CloseNow() //nolint:errcheck
		legs.Add(1)
		// Never reading means no pong is ever sent.
		for i := 0; ; i++ {
			msg := fmt.Sprintf(`{"@type":"StateChange","changed":{},"pushState":"s%d"}`, i)
			if c.Write(r.Context(), websocket.MessageText, []byte(msg)) != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(talking.Close)
	tm := pushTiming(3 * time.Second)
	tm.PushBackendPing, tm.PushBackendSilence = 50*time.Millisecond, 300*time.Millisecond
	_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{talking.Listener.Addr().String()}}, Timing: tm})
	silent := counterDelta(metricPushBackendSilent, "", "websocket")
	c := openUpgrade(t, base, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			break
		}
	}
	if d := silent(); d != 0 {
		t.Errorf("silent legs counted %v on a backend that kept sending", d)
	}
	if n := legs.Load(); n != 1 {
		t.Errorf("%d legs in a second, want the first kept", n)
	}
}
