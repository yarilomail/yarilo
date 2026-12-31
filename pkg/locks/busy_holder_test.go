package locks_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// tcpLockServer serves backend on a loopback port, so a holder has an address.
func tcpLockServer(t *testing.T, backend locks.Backend) string {
	t.Helper()
	srv := locks.NewServer(backend, slog.New(slog.NewTextHandler(os.Stderr, nil)), newTestMetrics(t, "remote"))
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { srv.Close(); cancel(); <-done })
	return ln.Addr().String()
}

func tcpLockClient(t *testing.T, addr string) *locks.Client {
	t.Helper()
	c, err := locks.NewClient(context.Background(), func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// A wait that runs out names who holds the lock, from where and for how long,
// and is classified as before: unavailable and a deadline, not ErrBusy (#3092).
func TestARefusedWaitNamesItsHolder(t *testing.T) {
	const (
		resource = "fts:u27@d00001.test:"
		holder   = "test.bin/1/u27@d00001.test/holder"
		waiter   = "test.bin/2/u27@d00001.test/waiter"
		wait     = 300 * time.Millisecond
	)
	rows := []struct {
		name    string
		backend func(t *testing.T) locks.Backend
	}{
		{"memory", func(*testing.T) locks.Backend { return locks.NewMemoryBackend() }},
		{"redis", func(t *testing.T) locks.Backend {
			return locks.NewRedisBackend(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			addr := tcpLockServer(t, r.backend(t))
			held := tcpLockClient(t, addr)
			if _, err := held.Lock(locks.WithSite(context.Background(), "fts-index"), resource, holder, time.Minute); err != nil {
				t.Fatalf("holder: %v", err)
			}
			err := locks.WithLockWaiting(locks.WithSite(context.Background(), "fts-index"), tcpLockClient(t, addr),
				resource, waiter, time.Minute, 20*time.Second, wait, func(context.Context) error { return nil })
			h, ok := locks.BusyHolder(err)
			if !ok {
				t.Fatalf("err %v names no holder", err)
			}
			if h.Owner != holder || h.Site != "fts-index" || !strings.HasPrefix(h.Peer, "127.0.0.1:") {
				t.Errorf("holder %+v, want %s at fts-index from 127.0.0.1", h, holder)
			}
			if !h.HeldKnown || h.Held < wait {
				t.Errorf("held %v (known %v), want at least the %v wait", h.Held, h.HeldKnown, wait)
			}
			if !errors.Is(err, locks.ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, locks.ErrBusy) {
				t.Errorf("err %v: want unavailable and a deadline, not ErrBusy", err)
			}
		})
	}
}

// When the client cuts the wait itself, no answer named the holder, and the
// waiter does not stand in for it.
func TestAWaitTheClientCutNamesNoHolder(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.WaitDeadlineMargin = 100 * time.Millisecond })
	const waiter = "test.bin/2/u27@d00001.test/waiter"
	c := tcpLockClient(t, muteAfterHandshake(t))
	err := locks.WithLockWaiting(locks.WithSite(context.Background(), "fts-index"), c,
		"fts:u27@d00001.test:", waiter, time.Minute, 20*time.Second, 200*time.Millisecond, func(context.Context) error { return nil })
	if h, ok := locks.BusyHolder(err); ok {
		t.Errorf("holder %+v named on a cut wait", h)
	}
	if err == nil || !strings.Contains(err.Error(), "holder unknown") || strings.Contains(err.Error(), waiter) {
		t.Errorf("err %v: want holder unknown, and not the waiter", err)
	}
}

// A try with no wait that finds the lock held names the holder as a refused
// wait does, and stays ErrBusy for the caller that defers on it (#3109).
func TestABusyTryNamesItsHolder(t *testing.T) {
	const (
		resource = "fts:u26@d00001.test:"
		holder   = "test.bin/1/u26@d00001.test/holder"
		trier    = "test.bin/2/u26@d00001.test/expunge"
	)
	rows := []struct {
		name    string
		backend func(t *testing.T) locks.Backend
	}{
		{"memory", func(*testing.T) locks.Backend { return locks.NewMemoryBackend() }},
		{"redis", func(t *testing.T) locks.Backend {
			return locks.NewRedisBackend(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			addr := tcpLockServer(t, r.backend(t))
			held := tcpLockClient(t, addr)
			if _, err := held.Lock(locks.WithSite(context.Background(), "fts-index"), resource, holder, time.Minute); err != nil {
				t.Fatalf("holder: %v", err)
			}
			err := locks.WithLock(locks.WithSite(context.Background(), "fts-expunge"), tcpLockClient(t, addr),
				resource, trier, time.Minute, 20*time.Second, func(context.Context) error { return nil })
			if !errors.Is(err, locks.ErrBusy) {
				t.Fatalf("err %v, want ErrBusy", err)
			}
			h, ok := locks.BusyHolder(err)
			if !ok {
				t.Fatalf("err %v names no holder", err)
			}
			if h.Owner != holder || h.Site != "fts-index" || !strings.HasPrefix(h.Peer, "127.0.0.1:") || !h.HeldKnown {
				t.Errorf("holder %+v, want %s at fts-index from 127.0.0.1 with its age", h, holder)
			}
		})
	}
}
