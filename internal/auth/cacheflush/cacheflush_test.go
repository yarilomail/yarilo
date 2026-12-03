package cacheflush

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// fakeCache records what was flushed and whether it is marked stale.
type fakeCache struct {
	mu      sync.Mutex
	users   map[string]bool // cached users
	stale   bool
	cleared int
}

func newFakeCache(users ...string) *fakeCache {
	c := &fakeCache{users: map[string]bool{}}
	for _, u := range users {
		c.users[u] = true
	}
	return c
}

func (c *fakeCache) Clear() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := uint32(len(c.users))
	c.users = map[string]bool{}
	c.cleared++
	return n
}

func (c *fakeCache) ClearByUserMask(masks []string) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var n uint32
	for _, m := range masks {
		if c.users[m] {
			delete(c.users, m)
			n++
		}
	}
	return n
}

func (c *fakeCache) SetStale(s bool) {
	c.mu.Lock()
	c.stale = s
	c.mu.Unlock()
}

func (c *fakeCache) has(u string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.users[u]
}

func (c *fakeCache) isStale() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stale
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type replica struct {
	ch     *Channel
	cache  *fakeCache
	cancel context.CancelFunc
	done   chan struct{}
}

func start(t *testing.T, addr, pod string, cache *fakeCache) *replica {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { rdb.Close() }) //nolint:errcheck
	r := &replica{ch: New(rdb, "test:", pod, cache, time.Hour), cache: cache}
	r.ch.block = 100 * time.Millisecond
	r.run(t)
	return r
}

func (r *replica) run(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go func() { r.ch.Run(ctx); close(r.done) }()
	t.Cleanup(r.stop)
	// Running once its presence is in and its reader holds a position.
	eventually(t, "replica started", func() bool { return r.ch.position() != "" })
}

func (r *replica) stop() {
	r.cancel()
	<-r.done
}

// A flush sent to one replica reaches the other: once for a user's password
// entry, once for its userdb entry (here both are "a user the cache holds").
// The answer counts both replicas.
func TestAFlushReachesTheOtherReplica(t *testing.T) {
	m := miniredis.RunT(t)
	a := start(t, m.Addr(), "auth-a", newFakeCache("pw:alice", "pw:bob"))
	b := start(t, m.Addr(), "auth-b", newFakeCache("pw:alice", "U:alice", "pw:bob"))
	eventually(t, "both present", func() bool { n, _ := a.ch.known(context.Background()); return n == 2 })

	for _, user := range []string{"pw:alice", "U:alice"} {
		removed := a.cache.ClearByUserMask([]string{user})
		applied, known, err := a.ch.Broadcast(context.Background(), []string{user}, removed)
		if err != nil {
			t.Fatal(err)
		}
		if applied != 2 || known != 2 {
			t.Errorf("%s: applied %d of %d, want 2 of 2", user, applied, known)
		}
		if b.cache.has(user) {
			t.Errorf("%s still cached on the other replica", user)
		}
	}
	if !b.cache.has("pw:bob") {
		t.Error("a masked flush removed another user")
	}
}

// A replica that cannot read the stream answers nothing from its cache; when
// it reads again it applies what it missed and lifts the mark.
func TestADisconnectedReplicaCatchesUp(t *testing.T) {
	m := miniredis.RunT(t)
	a := start(t, m.Addr(), "auth-a", newFakeCache())
	b := start(t, m.Addr(), "auth-b", newFakeCache("pw:alice"))

	b.stop()
	if _, _, err := a.ch.Broadcast(context.Background(), []string{"pw:alice"}, 0); err != nil {
		t.Fatal(err)
	}
	if !b.cache.has("pw:alice") {
		t.Fatal("the stopped replica applied a flush")
	}
	b.run(t)
	eventually(t, "missed flush applied", func() bool { return !b.cache.has("pw:alice") })
	eventually(t, "stale mark lifted", func() bool { return !b.cache.isStale() })
}

// When what a replica missed has been trimmed away, it clears everything.
func TestAReplicaThatMissedTrimmedFlushesClearsAll(t *testing.T) {
	m := miniredis.RunT(t)
	a := start(t, m.Addr(), "auth-a", newFakeCache())
	b := start(t, m.Addr(), "auth-b", newFakeCache("pw:alice", "pw:bob"))

	b.stop()
	for range 3 {
		if _, _, err := a.ch.Broadcast(context.Background(), []string{"pw:carol"}, 0); err != nil {
			t.Fatal(err)
		}
	}
	trim := redis.NewClient(&redis.Options{Addr: m.Addr()})
	defer trim.Close() //nolint:errcheck
	if err := trim.XTrimMaxLen(context.Background(), "test:cache-flush", 1).Err(); err != nil {
		t.Fatal(err)
	}
	b.run(t)
	eventually(t, "cache cleared", func() bool { return !b.cache.has("pw:bob") })
	if b.cache.cleared == 0 {
		t.Error("cleared without Clear")
	}
	eventually(t, "stale mark lifted", func() bool { return !b.cache.isStale() })
}

// A reader that loses Redis marks the cache stale, and never fails anything
// else: Run keeps going until Redis is back.
func TestLosingRedisMarksTheCacheStale(t *testing.T) {
	m := miniredis.RunT(t)
	b := start(t, m.Addr(), "auth-b", newFakeCache("pw:alice"))
	m.Close()
	eventually(t, "marked stale", b.cache.isStale)
	if err := m.Restart(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "mark lifted", func() bool { return !b.cache.isStale() })
}

// A flush not every known replica confirms reports the shortfall.
func TestAFlushCountsAReplicaThatDidNotConfirm(t *testing.T) {
	m := miniredis.RunT(t)
	a := start(t, m.Addr(), "auth-a", newFakeCache())
	// A replica that is known but reads nothing.
	m.ZAdd("test:auth-replicas", float64(time.Now().Unix()), "auth-gone") //nolint:errcheck
	a.ch.wait = 200 * time.Millisecond
	applied, known, err := a.ch.Broadcast(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if applied != 1 || known != 2 {
		t.Errorf("applied %d of %d, want 1 of 2", applied, known)
	}
}
