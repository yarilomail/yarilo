package jmaplogin

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuf is a log sink the server's goroutines may write while a test reads.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A client that gives up before the backend answers is not a backend failure:
// it is logged at Debug and leaves the retry counters alone; a backend that
// refuses the connection is still a WARN.
func TestAClientThatWentAwayIsNotABackendFailure(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)
	for _, tc := range []struct {
		name      string
		addrs     func(t *testing.T) []string
		window    time.Duration
		wantWarn  bool
		wantDebug bool
	}{
		{"client gives up on a slow backend", func(*testing.T) []string { return []string{slow.Listener.Addr().String()} }, 0, false, true},
		{"client gives up during the retries", func(t *testing.T) []string { return []string{refusedAddr(t)} }, 5 * time.Second, false, true},
		{"backend refuses, the client waits", func(t *testing.T) []string { return []string{refusedAddr(t)} }, 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := &lockedBuf{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })
			_, base := startServer(t, Options{Router: &seqRouter{addrs: tc.addrs(t)}, Timing: retryTiming(tc.window)})
			gaveUp := counterDelta(metricRetries, "", "gave_up")

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/jmap/session", nil)
			req.Header.Set("Authorization", basic("u1", "pw"))
			if resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req); err == nil {
				_ = resp.Body.Close()
			}
			done := func() bool {
				s := buf.String()
				return strings.Contains(s, "backend unreachable") || strings.Contains(s, "client went away")
			}
			if !eventually(done) {
				t.Fatalf("no line about the request: %s", buf.String())
			}
			s := buf.String()
			if got := strings.Contains(s, "level=WARN msg=\"jmap-login: backend unreachable\""); got != tc.wantWarn {
				t.Errorf("backend unreachable WARN = %v, want %v: %s", got, tc.wantWarn, s)
			}
			if got := strings.Contains(s, "level=DEBUG msg=\"jmap-login: client went away"); got != tc.wantDebug {
				t.Errorf("client went away DEBUG = %v, want %v: %s", got, tc.wantDebug, s)
			}
			if d := gaveUp(); d != 0 {
				t.Errorf("gave_up counted %v for a request nobody waited for", d)
			}
		})
	}
}
