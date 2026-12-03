package protocol

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

var lmtpVars = sqlvars.Vars{Service: "lmtp"}

func newUserdbCache(ttl, neg time.Duration) *Cache { return NewCache(1<<20, ttl, neg) }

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
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		want int
	}{{"ttl 1h", time.Hour, 1}, {"ttl 0", 0, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com", Home: "/h/a"}}}
			c := newUserdbCache(tc.ttl, time.Hour)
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
}

// An unknown user is remembered for auth_cache_negative_ttl; with the default
// 0 a user created after a refused delivery is found by the next lookup.
func TestUserdbCacheUnknownUser(t *testing.T) {
	for _, tc := range []struct {
		name      string
		neg       time.Duration
		foundNext bool
	}{{"negative ttl 0 (default)", 0, true}, {"negative ttl 1h", time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			udb := &askedUserdb{users: map[string]*UserInfo{}}
			c := newUserdbCache(time.Hour, tc.neg)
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
}

// A user removed from the userdb is still answered from the cache until a
// flush; after it, the next delivery's VERIFY is refused as unknown.
func TestUserdbCacheRemovedUserAfterFlush(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{"gone@example.com": {Username: "gone@example.com"}}}
	cache := newUserdbCache(time.Hour, 0)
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
}

// A userdb that fails is answered from an expired entry when there is one,
// and fails when there is none.
func TestUserdbCacheExpiredEntryAnswersAFailure(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com", Home: "/h/a"}}}
	c := newUserdbCache(time.Millisecond, 0)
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
}

// A stale cache answers nothing and stores nothing, and counts it.
func TestUserdbCacheStaleIsBypassed(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com"}}}
	c := newUserdbCache(time.Hour, 0)
	if _, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(cacheLookups.WithLabelValues("bypassed"))
	c.SetStale(true)
	for range 2 {
		if _, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err != nil {
			t.Fatal(err)
		}
	}
	if udb.times() != 3 {
		t.Errorf("userdb asked %d times, want 3: a stale cache answered", udb.times())
	}
	if d := testutil.ToFloat64(cacheLookups.WithLabelValues("bypassed")) - before; d != 2 {
		t.Errorf("bypassed counted %v, want 2", d)
	}
	c.SetStale(false)
	if _, err := lookupUserdbCached(c, udb, "alice@example.com", lmtpVars); err != nil {
		t.Fatal(err)
	}
	if udb.times() != 3 {
		t.Error("caught up, the cache no longer answers")
	}
}

// A userdb entry never answers a passdb lookup: the keys differ.
func TestUserdbCacheKeyIsApartFromPassdb(t *testing.T) {
	k := userdbCacheKey(&askedUserdb{}, "alice@example.com", lmtpVars)
	if !strings.HasPrefix(k, "U\t") {
		t.Errorf("key %q", k)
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

// A login whose answer is cached still goes to the passdb, and still succeeds,
// while the cache is stale: a replica that may have missed a flush answers no
// login from it (#2789).
func TestALoginBypassesAStaleCache(t *testing.T) {
	db := &countPassdb{}
	cache := newUserdbCache(time.Hour, 0)
	s := serveVars(t, NewServer([]Passdb{db}, WithCache(cache)))
	for range 2 {
		if got := s.plain("", "alice", "pw", "service=imap"); got != "OK" {
			t.Fatalf("login: %s", got)
		}
	}
	if n := db.n.Load(); n != 1 {
		t.Fatalf("passdb asked %d times for two logins, want 1: the cache did not answer the second", n)
	}
	cache.SetStale(true)
	if got := s.plain("", "alice", "pw", "service=imap"); got != "OK" {
		t.Fatalf("login with a stale cache: %s, want OK", got)
	}
	if n := db.n.Load(); n != 2 {
		t.Errorf("passdb asked %d times, want 2: a stale cache answered the login", n)
	}
}
