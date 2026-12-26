package warden

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// reconcileRedis is a Valkey at YARILO_TEST_VALKEY when set, else miniredis.
// Either way the client talks to a server over TCP that runs each script as
// one step, so the race between CONNECT and Maintain is a real one.
func reconcileRedis(t *testing.T) (*redis.Client, string) {
	t.Helper()
	addr := os.Getenv("YARILO_TEST_VALKEY")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, PoolSize: 64})
	t.Cleanup(func() { rdb.Close() })
	prefix := fmt.Sprintf("test:reconcile:%d:", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx := context.Background()
		for key := range rdb.Scan(ctx, 0, prefix+"*", 1000).Iterator().Vals(ctx) {
			rdb.Del(ctx, key)
		}
	})
	return rdb, prefix
}

// CONNECTs racing the leak reconciler never hold more sessions at once than
// the limit allows, for the per-address counter and for the user's counter
// from every address (#2817). Sessions come and go all the time, so the counter
// moves under every reconciler pass.
func TestReconcileNeverFreesALiveSlot(t *testing.T) {
	const limit, workers = 8, 24
	userCap := limit
	for _, tc := range []struct {
		name   string
		perIP  int
		limits UserLimits
		ip     func(w int) string
	}{
		{name: "per address", perIP: limit, ip: func(int) string { return "10.0.0.1" }},
		{name: "per user", limits: UserLimits{User: &userCap}, ip: func(w int) string { return fmt.Sprintf("10.0.1.%d", w) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb, prefix := reconcileRedis(t)
			b := NewRedisBackend(rdb, prefix, prefix+"events:", tuning(time.Minute, time.Minute), ConnLimits{Default: tc.perIP}).(*redisBackend)
			var held, most atomic.Int32
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						b.Maintain(time.Now())
					}
				}
			}()
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					for i := 0; ; i++ {
						select {
						case <-stop:
							return
						default:
						}
						id := fmt.Sprintf("w%d-%d", w, i)
						ok, err := b.SessionConnectLimits(id, "u@d.test", tc.ip(w), "jmap", tc.limits)
						if err != nil {
							t.Errorf("connect: %v", err)
							return
						}
						if !ok {
							continue
						}
						// Counted after the slot is taken and released before
						// it is given back, so held never runs ahead of the
						// server's own count.
						n := held.Add(1)
						for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
						}
						time.Sleep(time.Duration(i%3) * time.Millisecond)
						held.Add(-1)
						b.SessionDisconnect(id, "u@d.test", tc.ip(w))
					}
				}(w)
			}
			time.Sleep(2 * time.Second)
			close(stop)
			wg.Wait()
			if m := most.Load(); m > limit {
				t.Fatalf("%d sessions held at once under a limit of %d", m, limit)
			}
		})
	}
}

// A real leak, a counter above the live sessions with nothing running beside
// it, is still taken down to the live count; a counter whose user has no live
// session left goes altogether.
func TestReconcileTakesDownARealLeak(t *testing.T) {
	rdb, prefix := reconcileRedis(t)
	b := NewRedisBackend(rdb, prefix, prefix+"events:", tuning(time.Minute, time.Minute), ConnLimits{}).(*redisBackend)
	ctx := context.Background()
	if ok, err := b.SessionConnect("s1", "u@d.test", "10.0.0.1", "imap"); !ok || err != nil {
		t.Fatalf("connect: %v %v", ok, err)
	}
	// Two sessions of a crashed login pod: counted, never disconnected, gone.
	rdb.IncrBy(ctx, b.cntKey("imap", "u@d.test", "10.0.0.1"), 2)
	rdb.IncrBy(ctx, b.userCntKey("imap", "u@d.test"), 2)
	// A user whose every session expired.
	rdb.Set(ctx, b.cntKey("imap", "gone@d.test", "10.0.0.2"), 3, 0)
	rdb.Set(ctx, b.userCntKey("imap", "gone@d.test"), 3, 0)

	b.Maintain(time.Now())

	for key, want := range map[string]int{
		b.cntKey("imap", "u@d.test", "10.0.0.1"): 1,
		b.userCntKey("imap", "u@d.test"):         1,
	} {
		if got, _ := rdb.Get(ctx, key).Int(); got != want {
			t.Errorf("%s = %d, want %d", key, got, want)
		}
	}
	for _, key := range []string{b.cntKey("imap", "gone@d.test", "10.0.0.2"), b.userCntKey("imap", "gone@d.test")} {
		if n, _ := rdb.Exists(ctx, key).Result(); n != 0 {
			t.Errorf("%s still exists with no live session", key)
		}
	}
}
