package locks_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// storeTrips counts the exchanges with Redis, a pipeline as one, the client's
// own connection setup aside.
type storeTrips struct{ n atomic.Int64 }

func (h *storeTrips) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *storeTrips) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "hello", "client", "ping":
		default:
			h.n.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (h *storeTrips) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.n.Add(1)
		return next(ctx, cmds)
	}
}

func emitServer(t *testing.T, backend locks.Backend) (context.Context, *locks.Client) {
	t.Helper()
	srv := locks.NewServer(backend, slog.New(slog.NewTextHandler(os.Stderr, nil)), newTestMetrics(t, "remote"))
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { srv.Close(); cancel(); <-done; _ = backend.Close() })
	addr := ln.Addr().String()
	if !waitDial(t, "tcp", addr) {
		t.Fatal("server did not start")
	}
	client, err := locks.NewClient(ctx, func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return locks.WithSite(ctx, "test"), client
}

// heard waits for one event on ch and fails on anything else, or on a second
// one arriving within a short while.
func heard(t *testing.T, ch <-chan locks.Event, resource string, typ locks.EventType, payload string) {
	t.Helper()
	select {
	case e := <-ch:
		if e.Resource != resource || e.Type != typ || e.Payload != payload {
			t.Fatalf("heard %+v, want %s %s %q", e, resource, typ, payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("heard nothing on %s", resource)
	}
	select {
	case e := <-ch:
		t.Fatalf("heard a second event %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// A lock and a release carry the event that goes with them (#2787): the event
// is published whatever the lock answers, before it is taken and after it is
// released, on the resource's and the account's channels, and each request is
// one exchange with Redis.
func TestLockAndUnlockCarryAnEvent(t *testing.T) {
	for name, mk := range map[string]func(*testing.T) (locks.Backend, *storeTrips){
		"memory": func(*testing.T) (locks.Backend, *storeTrips) { return locks.NewMemoryBackend(), nil },
		"redis": func(t *testing.T) (locks.Backend, *storeTrips) {
			rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			trips := &storeTrips{}
			rdb.AddHook(trips)
			return locks.NewRedisBackend(rdb), trips
		},
	} {
		t.Run(name, func(t *testing.T) {
			backend, trips := mk(t)
			ctx, c := emitServer(t, backend)
			const folder = "mbox:alice@example.com:INBOX"
			const thr = "threads:alice@example.com"
			onFolder, err := c.Subscribe(ctx, folder)
			if err != nil {
				t.Fatal(err)
			}
			onAccount, err := c.Subscribe(ctx, locks.AccountKey("alice@example.com"))
			if err != nil {
				t.Fatal(err)
			}
			onThreads, err := c.Subscribe(ctx, thr)
			if err != nil {
				t.Fatal(err)
			}
			delivered := locks.Event{Resource: folder, Type: locks.EventDelivered, Payload: "7"}
			mark := func() {
				if trips != nil {
					trips.n.Store(0)
				}
			}
			oneTrip := func(what string) {
				t.Helper()
				if trips != nil {
					if got := trips.n.Load(); got != 1 {
						t.Errorf("%s took %d exchanges with Redis, want 1", what, got)
					}
				}
			}

			// The first run of a script loads it into Redis: not counted.
			warm, err := c.LockEmit(ctx, "threads:warm@example.com", locks.Owner("warm@example.com", "1"), time.Minute, locks.Event{Resource: "x", Type: locks.EventChanged})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.UnlockEmit(ctx, warm.ID, locks.Event{Resource: "x", Type: locks.EventChanged}); err != nil {
				t.Fatal(err)
			}

			// Held by another: the lock is refused, the event still goes out.
			other, err := c.Lock(ctx, thr, locks.Owner("bob@example.com", "1"), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			mark()
			if _, err := c.LockEmit(ctx, thr, locks.Owner("alice@example.com", "1"), time.Minute, delivered); !errors.Is(err, locks.ErrBusy) {
				t.Fatalf("lock held by another: %v, want ErrBusy", err)
			}
			oneTrip("a refused LOCK-EMIT")
			heard(t, onFolder, folder, locks.EventDelivered, "7")
			heard(t, onAccount, folder, locks.EventDelivered, "7")
			if err := c.Unlock(ctx, other.ID); err != nil {
				t.Fatal(err)
			}

			// Free: taken, the event out once.
			mark()
			l, err := c.LockEmit(ctx, thr, locks.Owner("alice@example.com", "1"), time.Minute, delivered)
			if err != nil {
				t.Fatalf("free lock: %v", err)
			}
			oneTrip("a granted LOCK-EMIT")
			heard(t, onFolder, folder, locks.EventDelivered, "7")
			heard(t, onAccount, folder, locks.EventDelivered, "7")

			// The release carries the threads event, and the lock is free after it.
			mark()
			if err := c.UnlockEmit(ctx, l.ID, locks.Event{Resource: thr, Type: locks.EventThreads}); err != nil {
				t.Fatalf("unlock: %v", err)
			}
			oneTrip("UNLOCK-EMIT")
			heard(t, onThreads, thr, locks.EventThreads, "")
			again, err := c.Lock(ctx, thr, locks.Owner("carol@example.com", "1"), time.Minute)
			if err != nil {
				t.Fatalf("lock after the release: %v", err)
			}

			// A lock already gone: NOT_FOUND, and the event still goes out.
			if err := c.Unlock(ctx, again.ID); err != nil {
				t.Fatal(err)
			}
			if err := c.UnlockEmit(ctx, again.ID, locks.Event{Resource: thr, Type: locks.EventThreads}); !errors.Is(err, locks.ErrNotFound) {
				t.Fatalf("release of a released lock: %v, want ErrNotFound", err)
			}
			heard(t, onThreads, thr, locks.EventThreads, "")
		})
	}
}
