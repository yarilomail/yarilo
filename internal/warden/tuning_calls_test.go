package warden

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// deadlineHook records how long each Redis command had left when it was sent,
// and hands SCAN results out one key a step, as a large keyspace would.
type deadlineHook struct {
	mu   sync.Mutex
	cmds []sentCmd
	rest []string // keys of the SCAN in progress not yet handed out
}

type sentCmd struct {
	name     string
	deadline time.Time
	left     time.Duration
}

func (h *deadlineHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *deadlineHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		dl, _ := ctx.Deadline()
		h.mu.Lock()
		h.cmds = append(h.cmds, sentCmd{strings.ToLower(cmd.Name()), dl, time.Until(dl)})
		h.mu.Unlock()
		sc, ok := cmd.(*redis.ScanCmd)
		if !ok {
			return next(ctx, cmd)
		}
		if fmt.Sprint(sc.Args()[1]) == "0" {
			if err := next(ctx, cmd); err != nil {
				return err
			}
			keys, _ := sc.Val()
			h.rest = keys
		}
		if len(h.rest) == 0 {
			sc.SetVal(nil, 0)
			return nil
		}
		page := h.rest[:1]
		h.rest = h.rest[1:]
		cursor := uint64(1)
		if len(h.rest) == 0 {
			cursor = 0
		}
		sc.SetVal(page, cursor)
		return nil
	}
}

func (h *deadlineHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *deadlineHook) take() []sentCmd {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.cmds
	h.cmds = nil
	return out
}

// Every Redis call of a walk, each SCAN step included, has redis_op_timeout to
// itself: no call gets more, and no two calls share one deadline (a script's
// EVAL after a NOSCRIPT EVALSHA is the same call).
func TestEveryRedisCallOfAWalkHasItsOwnOpTimeout(t *testing.T) {
	const op = time.Hour
	hook := &deadlineHook{}
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { rdb.Close() })
	rdb.AddHook(hook)
	tu := tuning(time.Minute, time.Minute)
	tu.RedisOpTimeout, tu.ScanCount = op, 1
	b := NewRedisBackend(rdb, "t:", "t:events:", tu, ConnLimits{}).(*redisBackend)
	for i, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		if _, err := b.SessionConnect(string(rune('a'+i)), "u", ip, "imap"); err != nil {
			t.Fatal(err)
		}
		b.PenaltyUpdate(ip, 1)
	}
	hook.take()

	walks := []struct {
		name string
		run  func()
	}{
		{"reconcile user", func() { _, _ = b.ReconcileUser("u") }},
		{"session list", func() { b.SessionList() }},
		{"maintain", func() { b.Maintain(time.Now()) }},
		{"dump", func() { _, _ = b.Dump() }},
	}
	for _, w := range walks {
		w.run()
		cmds := hook.take()
		deadlines := map[time.Time]bool{}
		calls, steps := 0, 0
		for _, c := range cmds {
			if c.deadline.IsZero() || c.left > op {
				t.Errorf("%s: %s had %v left, want at most %v", w.name, c.name, c.left, op)
			}
			if c.name == "scan" {
				steps++
			}
			if c.name != "eval" {
				calls++
				deadlines[c.deadline] = true
			}
		}
		if steps < 3 || len(deadlines) != calls {
			t.Errorf("%s: %d calls (%d SCAN steps) under %d deadlines, want three or more steps and each call its own", w.name, calls, steps, len(deadlines))
		}
	}
}

// A call is tried client_attempts times, each after the first on a new
// connection.
func TestPoolTriesACallClientAttemptsTimes(t *testing.T) {
	for _, attempts := range []int{1, 2, 3} {
		srv, addr := startTestServer(t, 0)
		p := NewPool(addr, nil, 1, PoolOptions{DialTimeout: time.Second, Attempts: attempts, SessionTTL: time.Minute})
		calls := 0
		err := p.do(func(*Conn) error { calls++; return errors.New("broken") })
		if err == nil || calls != attempts || srv.acceptCount() != attempts {
			t.Errorf("attempts %d: %d calls on %d connections, err %v", attempts, calls, srv.acceptCount(), err)
		}
		p.Close()
	}
}

// A TTL the warden did not name starts no renewal; its Stop is still safe.
func TestARenewalWithoutATTLRenewsNothing(t *testing.T) {
	beats := 0
	r := Renew(0, func() (bool, error) { beats++; return true, nil }, func() error { return nil })
	if r != nil {
		t.Fatal("a renewal started without a TTL")
	}
	r.Stop()
	if beats != 0 {
		t.Fatalf("%d heartbeats", beats)
	}
}
