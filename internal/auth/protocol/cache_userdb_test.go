package protocol

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

var lmtpVars = sqlvars.Vars{Service: "lmtp"}

func newUserdbCache(ttl, neg time.Duration) *Cache { return NewCache(1<<20, ttl, neg) }

// cacheDriver makes a cache of one driver; every shared row runs on both, so
// an installation behaves the same on either (#2789).
type cacheDriver struct {
	name string
	make func(t *testing.T, ttl, neg time.Duration) *Cache
}

var cacheDrivers = []cacheDriver{
	{"memory", func(_ *testing.T, ttl, neg time.Duration) *Cache { return newUserdbCache(ttl, neg) }},
	{"redis", func(t *testing.T, ttl, neg time.Duration) *Cache {
		m := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
		t.Cleanup(func() { rdb.Close() }) //nolint:errcheck
		return NewRedisCache(rdb, "t:", []byte("digest-key"), ttl, neg)
	}},
}

func eachDriver(t *testing.T, run func(t *testing.T, mk func(ttl, neg time.Duration) *Cache)) {
	for _, d := range cacheDrivers {
		t.Run(d.name, func(t *testing.T) {
			run(t, func(ttl, neg time.Duration) *Cache { return d.make(t, ttl, neg) })
		})
	}
}

func (u *askedUserdb) set(name string, ui *UserInfo) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if ui == nil {
		delete(u.users, name)
		return
	}
	u.users[name] = ui
}

// A found user is answered from the cache within auth_cache_ttl; zero neither
// stores nor reads it.
func TestUserdbCacheFoundUser(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		for _, tc := range []struct {
			name string
			ttl  time.Duration
			want int
		}{{"ttl 1h", time.Hour, 1}, {"ttl 0", 0, 2}} {
			t.Run(tc.name, func(t *testing.T) {
				udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com", Home: "/h/a"}}}
				c := mk(tc.ttl, time.Hour)
				for range 2 {
					ui, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars)
					if err != nil || ui == nil || ui.Home != "/h/a" {
						t.Fatalf("lookup: %+v %v", ui, err)
					}
				}
				if udb.times() != tc.want {
					t.Errorf("userdb asked %d times, want %d", udb.times(), tc.want)
				}
			})
		}
	})
}

// An unknown user is remembered for auth_cache_negative_ttl; with the default
// 0 a user created after a refused delivery is found by the next lookup.
func TestUserdbCacheUnknownUser(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		for _, tc := range []struct {
			name      string
			neg       time.Duration
			foundNext bool
		}{{"negative ttl 0 (default)", 0, true}, {"negative ttl 1h", time.Hour, false}} {
			t.Run(tc.name, func(t *testing.T) {
				udb := &askedUserdb{users: map[string]*UserInfo{}}
				c := mk(time.Hour, tc.neg)
				if ui, err := lookupUserdbCached(c, udb, "new@example.com", lmtpVars); ui != nil || err != nil {
					t.Fatalf("before the user exists: %+v %v", ui, err)
				}
				udb.set("new@example.com", &UserInfo{Username: "new@example.com"})
				ui, err := lookupUserdbCached(c, udb, "new@example.com", lmtpVars)
				if err != nil {
					t.Fatal(err)
				}
				if (ui != nil) != tc.foundNext {
					t.Errorf("after the user was created: found=%v, want %v", ui != nil, tc.foundNext)
				}
			})
		}
	})
}

// A user removed from the userdb is still answered from the cache until a
// flush; after it, the next delivery's VERIFY is refused as unknown.
func TestUserdbCacheRemovedUserAfterFlush(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		udb := &askedUserdb{users: map[string]*UserInfo{"gone@example.com": {Username: "gone@example.com"}}}
		cache := mk(time.Hour, 0)
		s, ts := verifyServer(t, udb, WithCache(cache))
		verify := func() string {
			tok, _ := ts.Issue("gone@example.com", "s", "lmtp")
			return s.send("VERIFY\t%d\t%s\tuser=gone@example.com\tsession=\tuserdb=lmtp", tok)[0]
		}
		if r := verify(); r != "OK" {
			t.Fatalf("first delivery: %s", r)
		}
		udb.set("gone@example.com", nil)
		if r := verify(); r != "OK" {
			t.Fatalf("removed, before the flush: %s, want the cached OK", r)
		}
		cache.ClearByUserMask([]string{"gone@example.com"})
		if r := verify(); r != "NOTFOUND" {
			t.Errorf("after the flush: %s, want NOTFOUND", r)
		}
	})
}

// A userdb that fails is answered from an expired entry when there is one,
// and fails when there is none.
func TestUserdbCacheExpiredEntryAnswersAFailure(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com", Home: "/h/a"}}}
		c := mk(time.Millisecond, 0)
		if _, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		udb.mu.Lock()
		udb.err = errors.New("db down")
		udb.mu.Unlock()
		ui, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars)
		if err != nil || ui == nil || ui.Home != "/h/a" {
			t.Errorf("failure with an expired entry: %+v %v, want the entry", ui, err)
		}
		if _, err := lookupUserdbCached(c, udb, "bob@example.com", lmtpVars); err == nil {
			t.Error("failure without an entry answered")
		}
	})
}

// A userdb entry never answers a passdb lookup: the keys differ.
func TestUserdbCacheKeyIsApartFromPassdb(t *testing.T) {
	k := userdbCacheKey(&askedUserdb{}, "alice@example.com", lmtpVars)
	if !strings.HasPrefix(k, "U\t") {
		t.Errorf("key %q", k)
	}
}
