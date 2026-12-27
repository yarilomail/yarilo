package jmaplogin

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// esBackend is a push backend: it sends events, then ends the stream unless
// hold is set, and records the Last-Event-ID and password of each open.
type esBackend struct {
	addr   string
	mu     sync.Mutex
	opens  []string
	pwds   []string
	events []string
	hold   bool
}

func newESBackend(t *testing.T, hold bool, events ...string) *esBackend {
	t.Helper()
	b := &esBackend{events: events, hold: hold}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.opens = append(b.opens, r.Header.Get("Last-Event-ID"))
		b.pwds = append(b.pwds, r.Header.Get(jmapcore.HdrPassword))
		b.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for _, e := range b.events {
			_, _ = fmt.Fprint(w, e)
			_ = rc.Flush()
		}
		if b.hold {
			<-r.Context().Done()
		}
	}))
	t.Cleanup(s.Close)
	b.addr = s.Listener.Addr().String()
	return b
}

func (b *esBackend) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.opens...)
}

func pushTiming(window time.Duration) Timing {
	tm := retryTiming(time.Second)
	tm.PushWindow = window
	return tm
}

// survivalOffTiming is jmap_login_service.session_survival.enabled false with
// both windows at their defaults, read the way the service reads it.
func survivalOffTiming() Timing {
	c := config.Defaults()
	c.JMAPLoginService.SessionSurvival.Enabled = false
	tm := TimingFrom(c)
	tm.RetryPause = 10 * time.Millisecond
	return tm
}

// The backend ends the stream: the proxy reopens it on the backend the
// director names now with the last event id, and the client's stream goes on
// with the new backend's state event. An event cut by the end is dropped.
func TestAnEventSourceStreamOutlivesItsBackend(t *testing.T) {
	a := newESBackend(t, false, "id: 1\nevent: state\ndata: {}\n\n", "id: 2\nevent: state\ndata: {}\n\n", "id: 3\nevent: state\n")
	b := newESBackend(t, true, "id: 9\nevent: state\ndata: {\"changed\":{}}\n\n")
	_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{a.addr, b.addr}}, Timing: pushTiming(2 * time.Second)})
	reconnected := counterDelta(metricPushReconnects, "eventsource", "reconnected")
	ids := openStream(t, base)
	for _, want := range []string{"1", "2", "9"} {
		if got, ok := nextID(ids, 2*time.Second); !ok || got != want {
			t.Fatalf("event %q (open %v), want %q", got, ok, want)
		}
	}
	if got := b.seen(); len(got) != 1 || got[0] != "2" {
		t.Errorf("the new backend was opened with Last-Event-ID %q, want [2]", got)
	}
	if d := reconnected(); d != 1 {
		t.Errorf("reconnected counted %v, want 1", d)
	}
}

// Streams that are not reopened: one the client asked to close after the
// state, one under the password mode, one with the window off, one with
// session survival off and the window on; and one no
// backend takes within the window, which closes when it ends.
func TestAnEventSourceStreamIsNotReopened(t *testing.T) {
	for _, tc := range []struct {
		name     string
		query    string
		password bool
		window   time.Duration
		next     string // "" is a backend that refuses
		result   string // the reconnect counter that moves, "" none
		off      bool   // session survival switched off, the windows left on
	}{
		{"closeafter=state", "&closeafter=state", false, 2 * time.Second, "live", "", false},
		{"password mode", "", true, 2 * time.Second, "live", "not_tried", false},
		{"window off", "", false, 0, "live", "not_tried", false},
		{"no backend within the window", "", false, 300 * time.Millisecond, "", "gave_up", false},
		{"session survival off", "", false, 0, "live", "not_tried", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newESBackend(t, false, "id: 1\nevent: state\ndata: {}\n\n")
			b := newESBackend(t, true, "id: 9\nevent: state\ndata: {}\n\n")
			next := b.addr
			if tc.next == "" {
				next = refusedAddr(t)
			}
			tm := pushTiming(tc.window)
			if tc.off {
				tm = survivalOffTiming()
			}
			_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{a.addr, next}},
				Timing: tm, PasswordToBackend: tc.password})
			counted := map[string]func() float64{}
			for _, r := range []string{"reconnected", "gave_up", "not_tried"} {
				counted[r] = counterDelta(metricPushReconnects, "eventsource", r)
			}
			// Before the stream opens, so before the break the window counts from.
			start := time.Now()
			ids := openStreamQuery(t, base, tc.query)
			if got, ok := nextID(ids, 2*time.Second); !ok || got != "1" {
				t.Fatalf("first event %q, want 1", got)
			}
			if !ended(ids, tc.window+2*time.Second) {
				t.Fatal("the stream stayed open")
			}
			if took := time.Since(start); tc.next == "" && took < tc.window {
				t.Errorf("closed after %v, before the %v window ended", took, tc.window)
			}
			if got := b.seen(); len(got) != 0 {
				t.Errorf("the next backend was opened %d times, want none", len(got))
			}
			for r, d := range counted {
				want := 0.0
				if r == tc.result {
					want = 1
				}
				if got := d(); got != want {
					t.Errorf("%s counted %v, want %v", r, got, want)
				}
			}
		})
	}
}

// A kicked stream is not reopened.
func TestAKickedEventSourceStreamIsNotReopened(t *testing.T) {
	a := newESBackend(t, true, "id: 1\nevent: state\ndata: {}\n\n")
	b := newESBackend(t, true, "id: 9\nevent: state\ndata: {}\n\n")
	s, base := startServer(t, Options{Router: &seqRouter{addrs: []string{a.addr, b.addr}}, Timing: pushTiming(2 * time.Second), Warden: &fakeWarden{}})
	ids := openStream(t, base)
	if _, ok := nextID(ids, 2*time.Second); !ok {
		t.Fatal("no first event")
	}
	moved := counterDelta(metricPushReconnects, "eventsource", "reconnected", "gave_up", "not_tried")
	if s.kickUser("u1", "admin") != 1 {
		t.Fatal("the kick found no stream")
	}
	if !ended(ids, 2*time.Second) {
		t.Fatal("the kicked stream stayed open")
	}
	time.Sleep(100 * time.Millisecond)
	if got := b.seen(); len(got) != 0 {
		t.Errorf("the next backend was opened %d times after a kick, want none", len(got))
	}
	if d := moved(); d != 0 {
		t.Errorf("a kick moved the reconnect counter by %v, want 0", d)
	}
}

// counterDelta returns how far the counters with kind and these results moved
// since the call.
func counterDelta(v *prometheus.CounterVec, kind string, results ...string) func() float64 {
	sum := func() float64 {
		n := 0.0
		for _, r := range results {
			if kind == "" {
				n += testutil.ToFloat64(v.WithLabelValues(r))
			} else {
				n += testutil.ToFloat64(v.WithLabelValues(kind, r))
			}
		}
		return n
	}
	start := sum()
	return func() float64 { return sum() - start }
}

// A backend that refuses the stream has answered: the client gets its status
// and body, and the stream is not reopened elsewhere.
func TestABackendRefusalOfTheStreamIsPassedOn(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unknown type", http.StatusBadRequest)
	}))
	t.Cleanup(refusing.Close)
	b := newESBackend(t, true, "id: 9\nevent: state\ndata: {}\n\n")
	_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{refusing.Listener.Addr().String(), b.addr}}, Timing: pushTiming(2 * time.Second)})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+eventSourcePath+"?types=*", nil)
	req.Header.Set("Authorization", basic("u1", "pw"))
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "unknown type") {
		t.Fatalf("status %d body %q, want the backend's 400", resp.StatusCode, body)
	}
	if len(b.seen()) != 0 {
		t.Error("a refused stream was opened on another backend")
	}
}
