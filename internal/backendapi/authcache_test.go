package backendapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

func authCacheServer(t *testing.T, cache *protocol.Cache) *httptest.Server {
	t.Helper()
	var opts []protocol.MasterServerOption
	if cache != nil {
		opts = append(opts, protocol.WithMasterCache(cache))
	}
	s := New(Options{AuthClient: spawnAuthMaster(t, &stubIteratorUserdb{}, opts...)})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func filledCache() *protocol.Cache {
	c := protocol.NewCache(1<<20, time.Minute, time.Minute)
	for _, u := range []string{"alice@a.test", "bob@a.test", "carol@b.test"} {
		c.Insert(protocol.MakeCacheKey("imap", u), u, "p", protocol.ResultOK, protocol.NewFields())
	}
	return c
}

func entries(c *protocol.Cache) int64 {
	_, _, _, n := c.Stats()
	return n
}

func TestAuthCacheFlush(t *testing.T) {
	cases := []struct {
		name   string
		body   map[string]any
		status int
		want   string
		left   int64
	}{
		{"one user", map[string]any{"masks": []string{"alice@a.test"}}, 200, `"flushed":1`, 2},
		{"mask", map[string]any{"masks": []string{"*@a.test"}}, 200, `"flushed":2`, 1},
		{"all", map[string]any{"all": true}, 200, `"flushed":3`, 0},
		{"no masks", map[string]any{}, 400, "set all for a full flush", 3},
		{"empty masks", map[string]any{"masks": []string{"", " "}}, 400, "set all for a full flush", 3},
		{"all and masks", map[string]any{"all": true, "masks": []string{"alice@a.test"}}, 400, "exclusive", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := filledCache()
			ts := authCacheServer(t, c)
			status, body := doJSON(t, ts, http.MethodPost, "/api/backend/auth/cache/flush", "", tc.body)
			if status != tc.status || !strings.Contains(string(body), tc.want) {
				t.Fatalf("status=%d body=%s, want %d with %q", status, body, tc.status, tc.want)
			}
			if got := entries(c); got != tc.left {
				t.Fatalf("%d entries left, want %d", got, tc.left)
			}
		})
	}
}

// A FAIL from yarilo-auth is not a flush done: 502 with its reason.
func TestAuthCacheFlushFailPassesReason(t *testing.T) {
	ts := authCacheServer(t, nil)
	status, body := doJSON(t, ts, http.MethodPost, "/api/backend/auth/cache/flush", "", map[string]any{"all": true})
	if status != http.StatusBadGateway || !strings.Contains(string(body), "no cache configured") {
		t.Fatalf("status=%d body=%s", status, body)
	}
}

func TestAuthCacheFlushWithoutAuthClient(t *testing.T) {
	ts := httptest.NewServer(New(Options{}).Handler())
	t.Cleanup(ts.Close)
	status, body := doJSON(t, ts, http.MethodPost, "/api/backend/auth/cache/flush", "", map[string]any{"all": true})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", status, body)
	}
}
