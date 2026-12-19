package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/pkg/authtoken"
)

// roundTrips counts the exchanges a client has with Redis: one per command
// sent alone, one per pipeline. A new connection's handshake (HELLO, CLIENT
// SETINFO) is the pool's, not the cache's, and is not counted.
type roundTrips struct{ n atomic.Int64 }

func handshake(cmds ...redis.Cmder) bool {
	for _, c := range cmds {
		if c.Name() != "hello" && c.Name() != "client" {
			return false
		}
	}
	return true
}

func (r *roundTrips) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r *roundTrips) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if !handshake(cmd) {
			r.n.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (r *roundTrips) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if !handshake(cmds...) {
			r.n.Add(1)
		}
		return next(ctx, cmds)
	}
}

func redisCacheOn(t *testing.T, m *miniredis.Miniredis, key string) (*Cache, *roundTrips, redis.UniversalClient) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr(), MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
	t.Cleanup(func() { rdb.Close() }) //nolint:errcheck
	rt := &roundTrips{}
	rdb.AddHook(rt)
	return NewRedisCache(rdb, "t:", []byte(key), time.Hour, 0, 500*time.Millisecond), rt, rdb
}

func ui(name string) *UserInfo { return &UserInfo{Username: name, Home: "/h/" + name} }

// Two replicas on one Redis share one cache: what one stored the other
// answers, a login and a user record alike.
func TestRedisCacheIsSharedByReplicas(t *testing.T) {
	m := miniredis.RunT(t)
	a, _, _ := redisCacheOn(t, m, "k")
	b, _, _ := redisCacheOn(t, m, "k")
	a.Insert("imap\talice", "alice", "pw", ResultOK, nil)
	if _, ok := b.Lookup("imap\talice", "pw"); !ok {
		t.Error("a login stored by one replica is a miss on the other")
	}
	key := userdbCacheKey(&askedUserdb{}, "alice", lmtpVars)
	a.insertUserdb(key, "alice", ui("alice"))
	if got, hit := b.lookupUserdbEntry(key, false); !hit || got == nil || got.Home != "/h/alice" {
		t.Errorf("a user record stored by one replica: %+v %v on the other", got, hit)
	}
}

// A cache write is one exchange with Redis: value, the user's index and the
// users set in one pipeline.
func TestRedisCacheWriteIsOneRoundTrip(t *testing.T) {
	m := miniredis.RunT(t)
	c, rt, rdb := redisCacheOn(t, m, "k")
	// A new connection's own handshake is not a cache write.
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	before := rt.n.Load()
	c.Insert("imap\talice", "alice", "pw", ResultOK, nil)
	if n := rt.n.Load() - before; n != 1 {
		t.Errorf("a login write took %d round trips, want 1", n)
	}
	before = rt.n.Load()
	c.insertUserdb(userdbCacheKey(&askedUserdb{}, "alice", lmtpVars), "alice", ui("alice"))
	if n := rt.n.Load() - before; n != 1 {
		t.Errorf("a user record write took %d round trips, want 1", n)
	}
}

// Every key expires, the indexes no earlier than what they list, and the
// users set drops users whose keys have all expired: nothing grows without
// bound.
func TestRedisCacheIndexesDoNotGrowWithoutBound(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	c.SetOutageTTL(time.Hour)
	c.Insert("imap\talice", "alice", "pw", ResultOK, nil)
	c.insertUserdb(userdbCacheKey(&askedUserdb{}, "alice", lmtpVars), "alice", ui("alice"))
	for _, k := range m.Keys() {
		if k == "t:users" {
			continue
		}
		if m.TTL(k) <= 0 {
			t.Errorf("key %q has no expiry", k)
		}
	}
	// Both live two hours (lifetime plus the outage window): the index must
	// cover them.
	if ttl := m.TTL("t:i:alice"); ttl < 2*time.Hour-time.Minute {
		t.Errorf("the index expires in %v, before the record it lists", ttl)
	}
	// The users set is scored by real time: put alice's last expiry in the
	// past, as it is once her keys are gone, and let the next write trim.
	m.ZAdd("t:users", float64(time.Now().Add(-time.Minute).Unix()), "alice") //nolint:errcheck
	c.Insert("imap\tbob", "bob", "pw", ResultOK, nil)
	members, _ := m.ZMembers("t:users")
	for _, u := range members {
		if u == "alice" {
			t.Error("a user whose keys all expired stays in the users set")
		}
	}
}

// A user record answers within its lifetime, answers only a failing userdb
// for one lifetime more, and is gone after that.
func TestRedisCacheFallbackWindow(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	key := userdbCacheKey(&askedUserdb{}, "alice", lmtpVars)
	c.insertUserdb(key, "alice", ui("alice"))
	if _, hit := c.lookupUserdbEntry(key, false); !hit {
		t.Fatal("fresh record missed")
	}
	// Past its lifetime: miniredis' clock moves the expiry, the record's own
	// fresh_until is real time, so step both.
	c.rds.rdb.Set(context.Background(), c.rds.recordKey(key), mustRaw(t, c, key, -time.Minute), time.Hour)
	if _, hit := c.lookupUserdbEntry(key, false); hit {
		t.Error("a record past its lifetime answered a normal lookup")
	}
	if _, hit := c.lookupUserdbEntry(key, true); !hit {
		t.Error("a record past its lifetime did not answer a failing userdb")
	}
	m.FastForward(2 * time.Hour)
	if _, hit := c.lookupUserdbEntry(key, true); hit {
		t.Error("a record two lifetimes old still answers")
	}
}

// mustRaw re-encodes key's record with fresh_until moved by d from now.
func mustRaw(t *testing.T, c *Cache, key string, d time.Duration) string {
	t.Helper()
	e, ok := c.rds.get(c.rds.recordKey(key))
	if !ok {
		t.Fatal("no record")
	}
	e.FreshUntil = time.Now().Add(d).UnixMilli()
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Flush by user, by mask and of everything removes exactly those users' keys.
func TestRedisCacheFlush(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	fill := func() {
		for _, u := range []string{"alice@a.test", "bob@a.test", "carol@b.test", "x[1]@b.test"} {
			c.Insert("imap\t"+u, u, "pw", ResultOK, nil)
			c.insertUserdb(userdbCacheKey(&askedUserdb{}, u, lmtpVars), u, ui(u))
		}
	}
	cached := func(u string) bool { _, ok := c.Lookup("imap\t"+u, "pw"); return ok }

	fill()
	if n := c.ClearByUserMask([]string{"alice@a.test"}); n != 2 {
		t.Errorf("flush of one user removed %d keys, want 2", n)
	}
	if cached("alice@a.test") || !cached("bob@a.test") {
		t.Error("flush by user removed the wrong entries")
	}
	if n := c.ClearByUserMask([]string{"*@b.test"}); n != 4 {
		t.Errorf("flush by mask removed %d keys, want 4", n)
	}
	if cached("carol@b.test") || cached("x[1]@b.test") || !cached("bob@a.test") {
		t.Error("flush by mask removed the wrong entries")
	}
	fill()
	c.Clear()
	for _, k := range m.Keys() {
		t.Errorf("key %q left after a full flush", k)
	}
}

// A Redis that does not answer is a miss and a dropped write: the login still
// goes through the passdb, and both are counted.
func TestRedisDownIsAMiss(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	db := &countPassdb{}
	s := serveVars(t, NewServer([]Passdb{db}, WithCache(c)))
	errs := testutil.ToFloat64(cacheLookups.WithLabelValues("error"))
	writeErrs := testutil.ToFloat64(cacheWrites.WithLabelValues("error"))
	m.Close()
	for range 2 {
		if got := s.plain("", "alice", "pw", "service=imap"); got != "OK" {
			t.Fatalf("login with Redis down: %s", got)
		}
	}
	if n := db.n.Load(); n != 2 {
		t.Errorf("passdb asked %d times, want 2", n)
	}
	if testutil.ToFloat64(cacheLookups.WithLabelValues("error")) <= errs {
		t.Error("failed reads not counted")
	}
	if testutil.ToFloat64(cacheWrites.WithLabelValues("error")) <= writeErrs {
		t.Error("failed writes not counted")
	}
}

// A changed digest key turns every cached login into a miss, nothing more.
func TestRedisCacheRotatedDigestKeyIsAMiss(t *testing.T) {
	m := miniredis.RunT(t)
	old, _, _ := redisCacheOn(t, m, "old-key")
	old.Insert("imap\talice", "alice", "pw", ResultOK, nil)
	rotated, _, _ := redisCacheOn(t, m, "new-key")
	if _, ok := rotated.Lookup("imap\talice", "pw"); ok {
		t.Error("an entry digested with the old key answered")
	}
}

// A delivery's VERIFY reads the token and the recipient's record in one
// round trip to Redis, and a record from the cache is the answer.
func TestVerifyReadsTokenAndRecordInOneRoundTrip(t *testing.T) {
	m := miniredis.RunT(t)
	cache, rt, rdb := redisCacheOn(t, m, "k")
	store := authtoken.NewRedis(rdb, time.Minute)
	udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": ui("alice@example.com")}}
	srv := NewServer(nil, WithTokenStore(store), WithUserdb(udb), WithCache(cache))
	s := serveVars(t, srv)
	verify := func() []string {
		tok, err := store.Issue("alice@example.com", "s", "lmtp")
		if err != nil {
			t.Fatal(err)
		}
		return s.send("VERIFY\t%d\t%s\tuser=alice@example.com\tsession=\tuserdb=lmtp", tok)
	}
	if f := verify(); f[0] != "OK" {
		t.Fatalf("first: %q", f)
	}
	before := rt.n.Load()
	if f := verify(); f[0] != "OK" {
		t.Fatalf("second: %q", f)
	}
	// Issue is one round trip; the VERIFY must add exactly one.
	if n := rt.n.Load() - before; n != 2 {
		t.Errorf("issue + verify took %d round trips, want 2 (the verify one)", n)
	}
	if udb.times() != 1 {
		t.Errorf("userdb asked %d times, want 1: the second came from the cache", udb.times())
	}
}

// countPassdb accepts alice/pw and counts what reached it.
type countPassdb struct{ n atomic.Int32 }

func (p *countPassdb) Authenticate(req *Request) (Result, error) {
	p.n.Add(1)
	if req.Username != "alice" || req.Password != "pw" {
		return ResultNext, nil
	}
	req.Fields.Set("user", "alice")
	return ResultOK, nil
}

// An entry with no positive lifetime is never written: Redis reads a zero
// expiry as none, and such a key would never go. A failed login with the
// negative lifetime at its default 0 leaves nothing.
func TestRedisCacheWritesNothingWithoutALifetime(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	c.rds.put("t:l:x", []string{"alice"}, &redisEntry{}, 0)
	c.rds.put("t:l:y", []string{"alice"}, &redisEntry{}, -time.Second)
	for _, r := range []Result{ResultFail, ResultNext, ResultTempFail} {
		c.Insert("imap\talice", "alice", "bad", r, nil)
	}
	c.insertUserdb(userdbCacheKey(&askedUserdb{}, "ghost", lmtpVars), "ghost", nil)
	if keys := m.Keys(); len(keys) != 0 {
		t.Errorf("keys written without a lifetime: %v", keys)
	}
}

// A full flush of more users than one batch removes them all.
func TestRedisCacheFlushInBatches(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	const users = 2*flushBatch + 50
	for i := range users {
		u := fmt.Sprintf("u%d@example.com", i)
		c.Insert("imap\t"+u, u, "pw", ResultOK, nil)
	}
	n, err := c.Flush(nil)
	if err != nil || n != users {
		t.Fatalf("flush: %d, %v; want %d, nil", n, err, users)
	}
	if keys := m.Keys(); len(keys) != 0 {
		t.Errorf("%d keys left after a full flush", len(keys))
	}
}

// A flush Redis fails part way answers FAIL, never OK with a count: the
// operator's yarctl exits with the error.
func TestRedisCacheFlushThatFailsSaysSo(t *testing.T) {
	m := miniredis.RunT(t)
	c, _, _ := redisCacheOn(t, m, "k")
	c.Insert("imap\talice", "alice", "pw", ResultOK, nil)
	addr := serveMasterServer(t, NewMasterServer(nil, WithMasterCache(c)))
	conn, rd := dialMaster(t, addr)
	drainHandshake(t, rd)
	m.SetError("LOADING redis is loading the dataset")
	fmt.Fprintf(conn, "CACHE-FLUSH\t1\n")
	line, err := rd.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "FAIL\t1\t") || !strings.Contains(line, "flush incomplete") {
		t.Errorf("answer %q, want FAIL naming an incomplete flush", strings.TrimSpace(line))
	}
}

// slowRedis delays every command by d, or until its context ends.
type slowRedis struct{ d time.Duration }

func (s slowRedis) DialHook(next redis.DialHook) redis.DialHook { return next }
func (s slowRedis) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		select {
		case <-time.After(s.d):
		case <-ctx.Done():
			return ctx.Err()
		}
		return next(ctx, cmd)
	}
}
func (s slowRedis) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		select {
		case <-time.After(s.d):
		case <-ctx.Done():
			return ctx.Err()
		}
		return next(ctx, cmds)
	}
}

// The redis operation timeout follows its setting: with Redis taking 100 ms a
// command, a 30 ms timeout makes the lookup a miss and a 2 s one finds the
// entry.
func TestRedisOpTimeoutFollowsTheSetting(t *testing.T) {
	m := miniredis.RunT(t)
	for _, c := range []struct {
		timeout time.Duration
		hit     bool
	}{{2 * time.Second, true}, {30 * time.Millisecond, false}} {
		rdb := redis.NewClient(&redis.Options{Addr: m.Addr(), MaxRetries: -1})
		t.Cleanup(func() { rdb.Close() }) //nolint:errcheck
		cache := NewRedisCache(rdb, "op:", []byte("k"), time.Hour, 0, 2*time.Second)
		cache.Insert("alice", "alice", "secret", ResultOK, nil)
		rdb.AddHook(slowRedis{100 * time.Millisecond})
		cache.rds.opTimeout = c.timeout
		if _, hit := cache.Lookup("alice", "secret"); hit != c.hit {
			t.Errorf("timeout %v: hit %v, want %v", c.timeout, hit, c.hit)
		}
	}
}

// The redis driver's entries are shared: status gives this pod's own hits
// and misses, marks the entries as shared, and a reset zeroes the counters.
func TestRedisCacheStatusCountsThisPodOnly(t *testing.T) {
	m := miniredis.RunT(t)
	a, _, _ := redisCacheOn(t, m, "k")
	b, _, _ := redisCacheOn(t, m, "k")
	a.Insert("imap\talice", "alice", "pw", ResultOK, nil)
	a.Lookup("imap\talice", "pw")
	a.Lookup("imap\tbob", "pw")
	b.Lookup("imap\talice", "pw")
	st, err := a.Status(true)
	if err != nil || !st.EntriesShared || st.Hits != 1 || st.Misses != 1 || st.PosEntries != 0 || st.MaxSize != 0 {
		t.Fatalf("a: %+v %v", st, err)
	}
	if st, _ := a.Status(false); st.Hits != 0 || st.Misses != 0 {
		t.Errorf("a after reset: %+v", st)
	}
	if st, _ := b.Status(false); st.Hits != 1 || st.Misses != 0 {
		t.Errorf("b counts its own: %+v", st)
	}
}
