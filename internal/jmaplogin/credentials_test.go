package jmaplogin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// credBackend records the Authorization each request reaches it with. Its
// first push stream and its first WebSocket end after one exchange, so both
// are reconnected.
type credBackend struct {
	addr string
	mu   sync.Mutex
	seen []string // "<what> <Authorization>"
	es   int
	ws   int
}

func newCredBackend(t *testing.T) *credBackend {
	t.Helper()
	b := &credBackend{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := "request"
		switch {
		case strings.HasPrefix(r.URL.Path, eventSourcePath):
			what = "eventsource"
		case isUpgrade(r):
			what = "websocket"
		}
		b.mu.Lock()
		b.seen = append(b.seen, what+" "+r.Header.Get("Authorization"))
		n := 0
		switch what {
		case "eventsource":
			b.es++
			n = b.es
		case "websocket":
			b.ws++
			n = b.ws
		}
		b.mu.Unlock()
		switch what {
		case "eventsource":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "id: %d\nevent: state\ndata: {}\n\n", n)
			_ = http.NewResponseController(w).Flush()
			if n > 1 {
				<-r.Context().Done()
			}
		case "websocket":
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{wsSubprotocol}})
			if err != nil {
				return
			}
			defer c.CloseNow() //nolint:errcheck
			for {
				_, raw, err := c.Read(r.Context())
				if err != nil {
					return
				}
				_ = c.Write(r.Context(), websocket.MessageText, raw)
				if n == 1 {
					return
				}
			}
		default:
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(s.Close)
	b.addr = s.Listener.Addr().String()
	return b
}

func (b *credBackend) kinds() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := map[string]int{}
	for _, s := range b.seen {
		n[strings.SplitN(s, " ", 2)[0]]++
	}
	return n
}

// The client's credentials stay at the proxy: no request it sends a backend
// carries Authorization, whether first, repeated, a reopened push stream or
// either leg of a WebSocket, for a Basic and a Bearer login.
func TestTheClientCredentialsNeverReachABackend(t *testing.T) {
	svc := authService(t, oauthChain(t)...)
	for _, tc := range []struct {
		name, authz string
		opts        Options
	}{
		{"basic", basic("u1", "pw"), Options{}},
		{"bearer", "Bearer good-token", Options{Auth: svc, Tokens: svc}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newCredBackend(t)
			rt := &seqRouter{addrs: []string{refusedAddr(t), b.addr}}
			opts := tc.opts
			opts.Router, opts.Timing = rt, pushTiming(2*time.Second)
			_, base := startServer(t, opts)
			client := &http.Client{Transport: &http.Transport{}}

			// The first request is refused and repeated; the second goes at once.
			for range 2 {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/jmap/api", strings.NewReader(retryBody))
				req.Header.Set("Authorization", tc.authz)
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status %d", resp.StatusCode)
				}
			}

			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+eventSourcePath+"?types=*", nil)
			req.Header.Set("Authorization", tc.authz)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck
			if !eventually(func() bool { return b.kinds()["eventsource"] == 2 }) {
				t.Fatalf("push opens %d, want the stream reopened", b.kinds()["eventsource"])
			}

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			c, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(base, "http://")+"/jmap/ws/", &websocket.DialOptions{ //nolint:bodyclose // the library owns the handshake response and nils its body
				HTTPHeader:   http.Header{"Authorization": {tc.authz}},
				Subprotocols: []string{wsSubprotocol},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow() //nolint:errcheck
			wsSend(t, c, request("r1", "c1"))
			_ = wsRead(t, c)
			if !eventually(func() bool { return b.kinds()["websocket"] == 2 }) {
				t.Fatalf("websocket legs %d, want a second one", b.kinds()["websocket"])
			}

			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.seen) != 6 {
				t.Errorf("the backend saw %d requests, want 6: %q", len(b.seen), b.seen)
			}
			for _, s := range b.seen {
				if what, authz, _ := strings.Cut(s, " "); authz != "" {
					t.Errorf("%s reached the backend with Authorization %q", what, authz)
				}
			}
		})
	}
}
