package backendapi

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// unblockWarden serves a warden holding a penalty for 2001:db8::7 and
// returns its address.
func unblockWarden(t *testing.T) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = warden.NewServer(0).Serve(ctx, ln)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	c, err := warden.Dial(ln.Addr().String(), nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.PenaltyUpdate("2001:db8::7", 2); err != nil {
		t.Fatal(err)
	}
	return ln.Addr().String()
}

func postUnblock(t *testing.T, base, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/backend/warden/unblock", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The address is read in any spelling and cleared in the one auth records;
// the answer says what was cleared, and nothing left to clear is still a 200.
func TestWardenUnblockClearsAndSaysWhat(t *testing.T) {
	ts := httptest.NewServer(New(Options{WardenAddr: unblockWarden(t), WardenDialTimeout: time.Second}).Handler())
	defer ts.Close()

	for _, tc := range []struct {
		body    string
		penalty int
	}{
		{`{"ip":"2001:DB8:0::7","user":"u1@d00001.test"}`, 2},
		{`{"ip":"2001:db8::7"}`, 0},
	} {
		code, body := postUnblock(t, ts.URL, tc.body)
		if code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", tc.body, code, body)
		}
		var r wardenUnblockResponse
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		if r.IP != "2001:db8::7" || r.Penalty != tc.penalty || r.Counters != 0 {
			t.Errorf("%s: answer %+v, want ip 2001:db8::7, penalty %d, counters 0", tc.body, r, tc.penalty)
		}
	}
}

// What the route refuses, and with which status, before or instead of
// reaching warden.
func TestWardenUnblockRefusals(t *testing.T) {
	withWarden := httptest.NewServer(New(Options{WardenAddr: unblockWarden(t), WardenDialTimeout: time.Second}).Handler())
	defer withWarden.Close()
	without := httptest.NewServer(New(Options{}).Handler())
	defer without.Close()
	gone := httptest.NewServer(New(Options{WardenAddr: "127.0.0.1:1", WardenDialTimeout: time.Second}).Handler())
	defer gone.Close()

	for _, tc := range []struct {
		name, base, body string
		want             int
	}{
		{"neither", withWarden.URL, `{}`, http.StatusBadRequest},
		{"blank both", withWarden.URL, `{"ip":" ","user":" "}`, http.StatusBadRequest},
		{"not an address", withWarden.URL, `{"ip":"203.0.113"}`, http.StatusBadRequest},
		{"address with a port", withWarden.URL, `{"ip":"203.0.113.7:993"}`, http.StatusBadRequest},
		{"user with a tab", withWarden.URL, `{"user":"u1\t@d00001.test"}`, http.StatusBadRequest},
		{"user with a line break", withWarden.URL, `{"user":"u1\n@d00001.test"}`, http.StatusBadRequest},
		{"no warden configured", without.URL, `{"ip":"203.0.113.7"}`, http.StatusServiceUnavailable},
		{"warden unreachable", gone.URL, `{"ip":"203.0.113.7"}`, http.StatusBadGateway},
	} {
		if code, body := postUnblock(t, tc.base, tc.body); code != tc.want {
			t.Errorf("%s: HTTP %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
}
