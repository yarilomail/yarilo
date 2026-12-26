package protocol

import (
	"errors"
	"fmt"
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
		return NewRedisCache(rdb, "t:", []byte("digest-key"), ttl, neg, 500*time.Millisecond)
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

// A userdb that cannot be reached is answered from an expired entry within
// the outage window; any other failure, a user with no entry, and an entry
// past the window are not.
func TestUserdbCacheExpiredEntryAnswersAnOutage(t *testing.T) {
	unreachable := fmt.Errorf("dial: %w", ErrUnreachable)
	for _, tc := range []struct {
		name   string
		err    error
		outage time.Duration
		want   bool
	}{
		{"unreachable, inside the window", unreachable, time.Hour, true},
		{"a failure the backend answered", errors.New("syntax error in query"), time.Hour, false},
		{"unreachable, window off", unreachable, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
				udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com", Home: "/h/a"}}}
				c := mk(time.Millisecond, 0)
				c.SetOutageTTL(tc.outage)
				if _, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err != nil {
					t.Fatal(err)
				}
				time.Sleep(5 * time.Millisecond)
				udb.mu.Lock()
				udb.err = tc.err
				udb.mu.Unlock()
				ui, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars)
				if got := err == nil && ui != nil && ui.Home == "/h/a"; got != tc.want {
					t.Errorf("expired entry answered %v (%+v %v), want %v", got, ui, err, tc.want)
				}
				if _, err := lookupUserdbCached(c, udb, "bob@example.com", lmtpVars); err == nil {
					t.Error("failure without an entry answered")
				}
			})
		})
	}
}

// Past the outage window an entry is gone: an unreachable userdb fails.
func TestUserdbCacheOutageWindowEnds(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com", Home: "/h/a"}}}
		c := mk(time.Millisecond, 0)
		c.SetOutageTTL(time.Millisecond)
		if _, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1100 * time.Millisecond) // the redis driver keeps a key at least a second
		udb.mu.Lock()
		udb.err = fmt.Errorf("dial: %w", ErrUnreachable)
		udb.mu.Unlock()
		if ui, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err == nil {
			t.Errorf("past the window: %+v, want the failure", ui)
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

// A lifetime of 0 neither stores nor reads: an entry written while the
// lifetime was longer does not answer once it is 0. In Redis such an entry
// outlives the redeploy that changed the setting (docs-internal#373).
func TestAZeroLifetimeReadsNothingWrittenBefore(t *testing.T) {
	type setup struct {
		name      string
		writer    func(t *testing.T) *Cache
		readerFor func(t *testing.T, w *Cache, ttl, neg time.Duration) *Cache
	}
	setups := []setup{
		{"memory", func(*testing.T) *Cache { return newUserdbCache(time.Hour, time.Hour) },
			func(_ *testing.T, w *Cache, ttl, neg time.Duration) *Cache { w.ttl, w.negTTL = ttl, neg; return w }},
		{"redis", func(t *testing.T) *Cache {
			m := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
			t.Cleanup(func() { rdb.Close() }) //nolint:errcheck
			return NewRedisCache(rdb, "t:", []byte("k"), time.Hour, time.Hour, 500*time.Millisecond)
		}, func(_ *testing.T, w *Cache, ttl, neg time.Duration) *Cache {
			return NewRedisCache(w.rds.rdb, "t:", []byte("k"), ttl, neg, 500*time.Millisecond)
		}},
	}
	for _, s := range setups {
		t.Run(s.name, func(t *testing.T) {
			w := s.writer(t)
			unknown := userdbCacheKey(&askedUserdb{}, "ghost", lmtpVars)
			known := userdbCacheKey(&askedUserdb{}, "alice", lmtpVars)
			w.insertUserdb(unknown, "ghost", nil)
			w.insertUserdb(known, "alice", ui("alice"))
			w.Insert("imap\tbob", "bob", "bad", ResultFail, nil)
			w.Insert("imap\tcarol", "carol", "pw", ResultOK, nil)

			r := s.readerFor(t, w, time.Hour, 0)
			if _, hit := r.lookupUserdbEntry(unknown, false); hit {
				t.Error("negative lifetime 0: a negative user record written before answered")
			}
			if _, ok := r.Lookup("imap\tbob", "bad"); ok {
				t.Error("negative lifetime 0: a failed login written before answered")
			}
			if _, hit := r.lookupUserdbEntry(known, false); !hit {
				t.Error("negative lifetime 0 hid a found user")
			}

			r = s.readerFor(t, w, 0, time.Hour)
			if _, hit := r.lookupUserdbEntry(known, false); hit {
				t.Error("lifetime 0: a user record written before answered")
			}
			if _, hit := r.lookupUserdbEntry(known, true); hit {
				t.Error("lifetime 0: a user record written before answered a failing userdb")
			}
			if _, ok := r.Lookup("imap\tcarol", "pw"); ok {
				t.Error("lifetime 0: a login written before answered")
			}
		})
	}
}
