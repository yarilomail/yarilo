package jmaplogin

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// stepClock moves only when slept on, so a window is checked exactly.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) sleep(_ context.Context, d time.Duration) bool {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return true
}

// seqRouter answers each LOOKUP with the next address, then the last one
// again; it counts the lookups.
type seqRouter struct {
	mu    sync.Mutex
	addrs []string
	n     int
}

func (r *seqRouter) Backend(string, string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.addrs[min(r.n, len(r.addrs)-1)]
	r.n++
	return a, nil
}

func (r *seqRouter) lookups() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// One attempt at once, then one per pause, none at or after the end of the
// window; each after the first follows a new LOOKUP.
func TestAttemptsKeepTheClock(t *testing.T) {
	for _, tc := range []struct {
		name          string
		window, pause time.Duration
		okAt          int
		want          []time.Duration
	}{
		{"off", 0, 5 * time.Second, 0, []time.Duration{0}},
		{"whole window", 30 * time.Second, 5 * time.Second, 0, []time.Duration{0, 0, 5e9, 10e9, 15e9, 20e9, 25e9}},
		{"window not a multiple of the pause", 12 * time.Second, 5 * time.Second, 0, []time.Duration{0, 0, 5e9, 10e9}},
		{"answered on the third", 30 * time.Second, 5 * time.Second, 3, []time.Duration{0, 0, 5e9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &stepClock{t: time.Unix(1000, 0)}
			rt := &seqRouter{addrs: []string{"b"}}
			p := &backendProxy{timing: Timing{RetryPause: tc.pause}, router: rt, clock: clk}
			start := clk.now()
			var at []time.Duration
			_ = p.attempts(context.Background(), tc.window, &leg{backend: "a"}, func(string) (bool, error) {
				at = append(at, clk.now().Sub(start))
				if len(at) == tc.okAt {
					return true, nil
				}
				return false, errors.New("gone")
			})
			if len(at) != len(tc.want) {
				t.Fatalf("attempts at %v, want %v", at, tc.want)
			}
			for i := range at {
				if at[i] != tc.want[i] {
					t.Fatalf("attempts at %v, want %v", at, tc.want)
				}
			}
			if rt.lookups() != len(tc.want)-1 {
				t.Errorf("%d lookups, want %d", rt.lookups(), len(tc.want)-1)
			}
		})
	}
}

// liveBackend answers every request and counts them.
func liveBackend(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n.Add(1)
		_, _ = io.WriteString(w, "answered")
	}))
	t.Cleanup(b.Close)
	return b.Listener.Addr().String(), &n
}

// vanishingBackend takes connections and runs gone on each, a backend that
// goes away at one point of an exchange; it counts the requests it read whole.
func vanishingBackend(t *testing.T, gone func(c net.Conn, br *bufio.Reader, whole *atomic.Int32)) (string, *atomic.Int32) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	var whole atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close() //nolint:errcheck
				gone(c, bufio.NewReader(c), &whole)
			}()
		}
	}()
	return ln.Addr().String(), &whole
}

func readHead(br *bufio.Reader) (int, bool) {
	n := 0
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return 0, false
		}
		if v, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			n, _ = strconv.Atoi(strings.TrimSpace(v))
		}
		if line == "\r\n" {
			return n, true
		}
	}
}

func refusedAddr(t *testing.T) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().String()
	_ = ln.Close()
	return a
}

func retryTiming(window time.Duration) Timing {
	tm := TimingFrom(config.Defaults())
	tm.RetryWindow, tm.RetryPause = window, 10*time.Millisecond
	return tm
}

const retryBody = `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Core/echo",{},"c1"]]}`

// The backend vanishes at each point of one exchange (docs-internal#550, §3):
// a request none of which reached it is answered by the next one, any other
// ends with 502 and runs nowhere twice.
func TestARequestIsRepeatedOnlyIfItNeverReachedTheBackend(t *testing.T) {
	for _, tc := range []struct {
		name      string
		method    string
		gone      func(c net.Conn, br *bufio.Reader, whole *atomic.Int32)
		refused   bool
		want      int
		wantLive  int32
		wantWhole int32
	}{
		{name: "dial refused", method: http.MethodPost, refused: true, want: 200, wantLive: 1},
		{name: "accepts, closes before reading", method: http.MethodPost,
			gone: func(net.Conn, *bufio.Reader, *atomic.Int32) {}, want: 200, wantLive: 1},
		{name: "closes after the headers, before any body byte", method: http.MethodPost,
			gone: func(_ net.Conn, br *bufio.Reader, _ *atomic.Int32) { readHead(br) }, want: 200, wantLive: 1},
		{name: "a GET, closes after the headers", method: http.MethodGet,
			gone: func(_ net.Conn, br *bufio.Reader, _ *atomic.Int32) { readHead(br) }, want: 200, wantLive: 1},
		{name: "closes after part of the body", method: http.MethodPost,
			gone: func(c net.Conn, br *bufio.Reader, _ *atomic.Int32) {
				readHead(br)
				_, _ = io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\n")
				_, _ = br.Read(make([]byte, 8))
			}, want: 502},
		{name: "closes after the whole request, before the response", method: http.MethodPost,
			gone: func(c net.Conn, br *bufio.Reader, whole *atomic.Int32) {
				n, _ := readHead(br)
				_, _ = io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\n")
				if _, err := io.ReadFull(br, make([]byte, n)); err == nil {
					whole.Add(1)
				}
			}, want: 502, wantWhole: 1},
		{name: "closes in the middle of the response", method: http.MethodPost,
			gone: func(c net.Conn, br *bufio.Reader, whole *atomic.Int32) {
				n, _ := readHead(br)
				_, _ = io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\n")
				if _, err := io.ReadFull(br, make([]byte, n)); err == nil {
					whole.Add(1)
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npart")
			}, want: 200, wantWhole: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live, served := liveBackend(t)
			first := refusedAddr(t)
			var whole *atomic.Int32
			if !tc.refused {
				first, whole = vanishingBackend(t, tc.gone)
			}
			rt := &seqRouter{addrs: []string{first, live}}
			_, base := startServer(t, Options{Router: rt, Timing: retryTiming(2 * time.Second)})
			answered := counterDelta(metricRetries, "", "answered")
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(retryBody)
			}
			req, _ := http.NewRequestWithContext(t.Context(), tc.method, base+"/jmap/api", body)
			req.Header.Set("Authorization", basic("u1", "pw"))
			resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
			cut := tc.name == "closes in the middle of the response"
			switch {
			case err != nil && !cut:
				t.Fatal(err)
			case err == nil:
				got, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != tc.want {
					t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
				}
				if tc.wantLive == 1 && string(got) != "answered" {
					t.Errorf("body %q, want the next backend's answer", got)
				}
				if cut && rerr == nil {
					t.Error("a response cut at the backend reached the client whole")
				}
			}
			if n := served.Load(); n != tc.wantLive {
				t.Errorf("the next backend served %d, want %d", n, tc.wantLive)
			}
			if d := answered(); d != float64(tc.wantLive) {
				t.Errorf("answered after a retry counted %v, want %d", d, tc.wantLive)
			}
			if whole != nil && whole.Load() != tc.wantWhole {
				t.Errorf("the vanishing backend read %d whole requests, want %d", whole.Load(), tc.wantWhole)
			}
		})
	}
}

// No backend takes the request: 502 at the end of the window, and with the
// window off at once, after one LOOKUP.
func TestNoBackendWithinTheWindowIs502(t *testing.T) {
	for _, tc := range []struct {
		name        string
		window      time.Duration
		wantLookups func(int) bool
		wantGaveUp  float64
	}{
		{"off", 0, func(n int) bool { return n == 1 }, 0},
		{"300 ms", 300 * time.Millisecond, func(n int) bool { return n > 2 }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &seqRouter{addrs: []string{refusedAddr(t)}}
			_, base := startServer(t, Options{Router: rt, Timing: retryTiming(tc.window)})
			gaveUp := counterDelta(metricRetries, "", "gave_up")
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/jmap/api", strings.NewReader(retryBody))
			req.Header.Set("Authorization", basic("u1", "pw"))
			start := time.Now()
			resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			took := time.Since(start)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status %d, want 502", resp.StatusCode)
			}
			if took < tc.window || took > tc.window+time.Second {
				t.Errorf("answered after %v, want the end of a %v window", took, tc.window)
			}
			if d := gaveUp(); d != tc.wantGaveUp {
				t.Errorf("gave_up counted %v, want %v", d, tc.wantGaveUp)
			}
			if !tc.wantLookups(rt.lookups()) {
				t.Errorf("%d lookups", rt.lookups())
			}
		})
	}
}

// Session survival off with the retry window on: a request is sent once, with
// no 100 Continue hold, and a backend that refuses it is a 502 after one
// LOOKUP; the next backend sees nothing.
func TestARequestIsSentOnceWithSessionSurvivalOff(t *testing.T) {
	for _, tc := range []struct {
		name        string
		off         bool
		wantStatus  int
		wantExpect  string
		wantLookups int
	}{
		{"survival on", false, 200, "100-continue", 2},
		{"survival off", true, 502, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var expect atomic.Value
			expect.Store("unset")
			live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				expect.Store(r.Header.Get("Expect"))
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = io.WriteString(w, "answered")
			}))
			t.Cleanup(live.Close)
			rt := &seqRouter{addrs: []string{refusedAddr(t), live.Listener.Addr().String()}}
			tm := retryTiming(2 * time.Second)
			if tc.off {
				tm = survivalOffTiming()
			}
			_, base := startServer(t, Options{Router: rt, Timing: tm})
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/jmap/api", strings.NewReader(retryBody))
			req.Header.Set("Authorization", basic("u1", "pw"))
			resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if n := rt.lookups(); n != tc.wantLookups {
				t.Errorf("%d LOOKUPs, want %d", n, tc.wantLookups)
			}
			if tc.off {
				if got := expect.Load(); got != "unset" {
					t.Errorf("the next backend got a request (Expect %q), want none", got)
				}
				return
			}
			if got := expect.Load(); got != tc.wantExpect {
				t.Errorf("Expect %q, want %q", got, tc.wantExpect)
			}
		})
	}
}

// Session survival off: a request a live backend answers carries no
// Expect header, the way it went before the retry.
func TestNoContinueHoldWithSessionSurvivalOff(t *testing.T) {
	var expect atomic.Value
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expect.Store(r.Header.Get("Expect"))
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "answered")
	}))
	t.Cleanup(live.Close)
	_, base := startServer(t, Options{Router: &seqRouter{addrs: []string{live.Listener.Addr().String()}}, Timing: survivalOffTiming()})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/jmap/api", strings.NewReader(retryBody))
	req.Header.Set("Authorization", basic("u1", "pw"))
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got, _ := expect.Load().(string); got != "" {
		t.Errorf("Expect %q, want none", got)
	}
}
